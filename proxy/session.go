package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type clientLinks struct {
	mu     sync.Mutex
	closed bool
	links  map[string]*upstream

	deleteMu      sync.Mutex
	deleteRequest *deleteRequest
}

type upstream struct {
	gate      chan struct{}
	session   *mcp.ClientSession
	transport *upstreamHTTP
}

// upstreamHTTP tracks status without exposing upstream bodies or session IDs.
type correlationKey struct{}

type upstreamHTTP struct {
	endpoint          string
	credential        atomic.Pointer[credential]
	cleanupCredential atomic.Pointer[credential]
	base              http.RoundTripper
	expired           atomic.Bool
	deadline          atomic.Pointer[time.Time]
}

type denied struct{}

func (denied) Error() string { return "acceso denegado" }

func (t *upstreamHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != t.endpoint {
		return nil, errors.New("destino MCP inesperado")
	}
	cred := t.credential.Load()
	if req.Method == http.MethodDelete {
		if cleanup := t.cleanupCredential.Load(); cleanup != nil {
			cred = cleanup
		}
	}
	if cred.token != "" {
		if !time.Now().Before(cred.expires) {
			return nil, denied{}
		}
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+cred.token)
	}
	if args, ok := req.Context().Value(promptArgsKey{}).(json.RawMessage); ok && req.Method == http.MethodPost {
		req = req.Clone(req.Context())
		if err := restorePromptArguments(req, args); err != nil {
			return nil, err
		}
	}
	// The SDK detaches session cleanup from the context used for calls.
	// A DELETE during setup or a failed call must still fit its budget.
	if deadline := t.deadline.Load(); req.Method == http.MethodDelete && deadline != nil {
		ctx, cancel := context.WithDeadline(req.Context(), *deadline)
		defer cancel()
		req = req.Clone(ctx)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		if req.Header.Get("Mcp-Session-Id") != "" {
			t.expired.Store(true)
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		_ = resp.Body.Close()
		return nil, denied{}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, errors.New("redirección MCP rechazada")
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, 8<<20)
	return resp, nil
}

func (l *clientLinks) link(prefix string) *upstream {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	link := l.links[prefix]
	if link == nil {
		link = &upstream{gate: make(chan struct{}, 1)}
		l.links[prefix] = link
	}
	return link
}

func (u *upstream) reset() {
	if u.session != nil {
		_ = u.session.Close()
		u.session = nil
	}
	if u.transport != nil {
		if base, ok := u.transport.base.(*http.Transport); ok {
			base.CloseIdleConnections()
		}
		u.transport = nil
	}
}

func (l *clientLinks) close() {
	l.deleteMu.Lock()
	request := l.deleteRequest
	l.deleteRequest = nil
	l.deleteMu.Unlock()

	l.mu.Lock()
	l.closed = true
	links := l.links
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, link := range links {
		wg.Go(func() {
			link.gate <- struct{}{}
			defer func() { <-link.gate }()
			if request != nil && link.transport != nil {
				link.transport.cleanupCredential.Store(&request.credential)
				link.transport.deadline.Store(&request.deadline)
			}
			link.reset()
		})
	}
	wg.Wait()
}

func useUpstream[T any](ctx context.Context, l *clientLinks, p *routing, method string, f func(*mcp.ClientSession) (T, error)) (out T, err error) {
	start := time.Now()
	defer func() {
		outcome := "éxito"
		if err != nil {
			outcome = "fallo"
			var denial denied
			var wire *jsonrpc.Error
			if errors.As(err, &denial) || errors.As(err, &wire) && wire.Code == -32003 {
				outcome = "denegado"
			}
		}
		correlation, _ := ctx.Value(correlationKey{}).(string)
		slog.InfoContext(ctx, "salto MCP", "proyecto", p.Prefix, "método", method,
			"duración", time.Since(start), "correlación", correlation, "resultado", outcome)
	}()
	u := l.link(p.Prefix)
	if u == nil {
		return out, context.Canceled
	}
	select {
	case u.gate <- struct{}{}:
		defer func() { <-u.gate }()
	case <-ctx.Done():
		return out, ctx.Err()
	}
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return out, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	cred, _ := ctx.Value(credentialKey{}).(credential)
	if u.transport != nil {
		if u.transport.credential.Load().digest != cred.digest {
			// The session belongs to the same principal. Use the current
			// bearer for the SDK's DELETE before negotiating a new link.
			u.transport.cleanupCredential.Store(&cred)
			if deadline, ok := ctx.Deadline(); ok {
				u.transport.deadline.Store(&deadline)
			}
			u.reset()
		} else {
			u.transport.credential.Store(&cred)
		}
	}
	if u.transport == nil {
		base := p.transport
		if base == nil {
			base = newHTTPTransport()
		}
		u.transport = &upstreamHTTP{base: base, endpoint: p.endpoint}
		u.transport.credential.Store(&cred)
	}
	if deadline, ok := ctx.Deadline(); ok {
		transport := u.transport
		transport.deadline.Store(&deadline)
		defer transport.deadline.Store(nil)
	}
	if u.session == nil {
		client := mcp.NewClient(implementation, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
		httpClient := restrictedHTTP(u.transport)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: p.endpoint, HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true,
		}, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
		if err != nil {
			u.reset()
			return out, err
		}
		if session.InitializeResult().ProtocolVersion > protocolVersion {
			_ = session.Close()
			u.reset()
			return out, fmt.Errorf("versión MCP incompatible")
		}
		u.session = session
	}
	out, err = f(u.session)
	if u.transport.expired.Load() || errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed) {
		u.reset()
	}
	return out, err
}

func upstreamError(prefix, method string, err error) error {
	var deniedErr denied
	if errors.As(err, &deniedErr) {
		return &jsonrpc.Error{Code: -32003, Message: fmt.Sprintf("acceso denegado por el proyecto %q", prefix)}
	}
	var wire *jsonrpc.Error
	if errors.As(err, &wire) {
		// The pinned SDK uses InvalidParams for ResourceNotFound as well.
		if method == "resources/read" && wire.Code == mcp.CodeResourceNotFound {
			return &jsonrpc.Error{Code: wire.Code, Message: fmt.Sprintf("recurso MCP no disponible en el proyecto %q", prefix)}
		}
		switch wire.Code {
		case jsonrpc.CodeInvalidParams:
			return &jsonrpc.Error{Code: wire.Code, Message: fmt.Sprintf("operación MCP no disponible en el proyecto %q", prefix)}
		case -32003:
			return &jsonrpc.Error{Code: wire.Code, Message: fmt.Sprintf("acceso denegado por el proyecto %q", prefix)}
		}
	}
	return &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("falló la operación MCP del proyecto %q", prefix)}
}
