package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
}

type upstream struct {
	gate      chan struct{}
	session   *mcp.ClientSession
	transport *upstreamHTTP
}

// upstreamHTTP tracks status without exposing upstream bodies or session IDs.
type upstreamHTTP struct {
	base     http.RoundTripper
	expired  atomic.Bool
	deadline atomic.Pointer[time.Time]
}

type denied struct{}

func (denied) Error() string { return "acceso denegado" }

func (t *upstreamHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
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
	l.mu.Lock()
	l.closed = true
	links := l.links
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, link := range links {
		wg.Go(func() {
			link.gate <- struct{}{}
			defer func() { <-link.gate }()
			link.reset()
		})
	}
	wg.Wait()
}

func useUpstream[T any](ctx context.Context, l *clientLinks, p *routing, f func(*mcp.ClientSession) (T, error)) (out T, err error) {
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
	if u.transport == nil {
		base := p.transport
		if base == nil {
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = nil
			transport.ResponseHeaderTimeout = 10 * time.Second
			base = transport
		}
		u.transport = &upstreamHTTP{base: base}
	}
	if deadline, ok := ctx.Deadline(); ok {
		transport := u.transport
		transport.deadline.Store(&deadline)
		defer transport.deadline.Store(nil)
	}
	if u.session == nil {
		client := mcp.NewClient(implementation, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
		httpClient := &http.Client{
			Transport: u.transport, Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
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
