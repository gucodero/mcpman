package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type clientLinks struct {
	mu            sync.Mutex
	closed        bool
	links         map[string]*upstream
	session       *mcp.ServerSession
	ctx           context.Context
	cancel        context.CancelFunc
	idleAge       time.Duration
	lastActivity  time.Time
	activity      chan struct{}
	protocol      *mcp.Server
	done          chan struct{}
	noticeCtx     context.Context
	stopNotices   context.CancelFunc
	noticeDigest  [32]byte
	noticePending eventClass
	registered    map[catalogProjection]map[string]struct{}

	deleteMu      sync.Mutex
	deleteRequest *deleteRequest
}

const maxResponseBytes = 8 << 20

type upstream struct {
	gate        chan struct{}
	session     *mcp.ClientSession
	transport   *upstreamHTTP
	events      *upstreamEvents
	projections map[string][32]byte
	callFailed  bool
	digest      [32]byte
	noticeEpoch context.Context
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
	connectDeadline   atomic.Pointer[time.Time]
	events            *upstreamEvents
	streamCtx         context.Context
	stopStream        context.CancelFunc
	project           *routing
	advertised        atomic.Uint32
	waiting           atomic.Bool
	retryStream       atomic.Bool
}

type deadlineBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b deadlineBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

var errSaturated = errors.New("proyecto MCP saturado")

type denied struct{}

func (denied) Error() string { return "acceso denegado" }

func (t *upstreamHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != t.endpoint {
		return nil, errors.New("destino MCP inesperado")
	}
	if req.Method == http.MethodGet {
		return t.stream(req)
	}
	return t.send(req)
}

func (t *upstreamHTTP) send(req *http.Request) (*http.Response, error) {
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
	// Detached SDK cancellation and cleanup must honor the bearer deadline.
	deadline := cred.expires
	if req.Method == http.MethodPost && deadline.IsZero() {
		deadline = time.Now().Add(requestTimeout)
	}
	if req.Method == http.MethodDelete {
		cleanup := time.Now().Add(2 * time.Second)
		if configured := t.deadline.Load(); configured != nil && !configured.IsZero() {
			cleanup = minTime(cleanup, *configured)
		}
		if deadline.IsZero() || cleanup.Before(deadline) {
			deadline = cleanup
		}
	}
	var cancel context.CancelFunc
	current, bounded := req.Context().Deadline()
	if !deadline.IsZero() && (!bounded || deadline.Before(current)) {
		var ctx context.Context
		ctx, cancel = context.WithDeadline(req.Context(), deadline)
		req = req.Clone(ctx)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	if cancel != nil {
		resp.Body = deadlineBody{ReadCloser: resp.Body, cancel: cancel}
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
	if req.Method != http.MethodGet || resp.StatusCode != http.StatusOK {
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxResponseBytes)
	}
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
	if u.transport != nil {
		u.transport.stopStream()
	}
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
	queue := make(chan *upstream, len(links))
	for _, link := range links {
		queue <- link
	}
	close(queue)
	for range min(maxFanOut, len(links)) {
		wg.Go(func() {
			for link := range queue {
				link.gate <- struct{}{}
				if request != nil && link.transport != nil {
					link.transport.cleanupCredential.Store(&request.credential)
					link.transport.deadline.Store(&request.deadline)
				}
				if link.events != nil {
					link.events.stop()
				}
				link.reset()
				<-link.gate
			}
		})
	}
	wg.Wait()
}

func useUpstream[T any](ctx context.Context, l *clientLinks, p *routing, method string, f func(context.Context, *mcp.ClientSession) (T, error)) (out T, err error) {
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
	ctx, cancel := sessionContext(ctx, l)
	defer cancel()
	if listClasses[method] == 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, 10*time.Second)
		defer stop()
	}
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
	noticeEpoch := l.noticeCtx
	l.mu.Unlock()
	if closed {
		return out, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	cred, _ := ctx.Value(credentialKey{}).(credential)
	expected, _ := ctx.Value(refreshKey{}).(*upstreamEvents)
	if expected != nil {
		if u.events != expected || u.noticeEpoch != noticeEpoch || ctx.Err() != nil {
			return out, context.Canceled
		}
		if method == reopenStream {
			if u.transport == nil || !u.transport.retryStream.Load() {
				return out, nil
			}
		} else if _, observed := u.projections[method]; !observed {
			return out, nil
		}
	}
	if p.slots != nil {
		if expected != nil {
			select {
			case p.slots <- struct{}{}:
			case <-ctx.Done():
				return out, ctx.Err()
			}
		} else {
			select {
			case p.slots <- struct{}{}:
			default:
				return out, errSaturated
			}
		}
		defer func() { <-p.slots }()
	}
	if u.events == nil || u.digest != cred.digest || u.noticeEpoch != noticeEpoch {
		if u.events != nil {
			u.events.stop()
		}
		u.events = newUpstreamEvents(l, p, cred)
		u.digest = cred.digest
		u.noticeEpoch = noticeEpoch
		u.projections = nil
		u.callFailed = false
	}
	defer func() {
		if method != reopenStream && !errors.Is(ctx.Err(), context.Canceled) {
			u.observe(l, p.Prefix, method, cred, out, err)
		}
	}()
	if u.transport != nil && (u.transport.expired.Load() || u.transport.retryStream.Load()) {
		u.reset()
	}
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
		streamCtx, stopStream := context.WithCancel(u.events.ctx)
		u.transport = &upstreamHTTP{base: base, endpoint: p.endpoint, events: u.events, project: p,
			streamCtx: streamCtx, stopStream: stopStream}
		u.transport.credential.Store(&cred)
	}
	if deadline, ok := ctx.Deadline(); ok {
		transport := u.transport
		transport.deadline.Store(&deadline)
		defer transport.deadline.Store(nil)
	}
	if u.session == nil {
		events := u.events
		transport := u.transport
		mark := func(class eventClass) {
			if eventClass(transport.advertised.Load())&class != 0 {
				events.mark(class)
			}
		}
		client := mcp.NewClient(implementation, &mcp.ClientOptions{
			Capabilities:               &mcp.ClientCapabilities{},
			ToolListChangedHandler:     func(context.Context, *mcp.ToolListChangedRequest) { mark(toolsChanged) },
			PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) { mark(promptsChanged) },
			ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) { mark(resourcesChanged) },
		})
		client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				result, err := next(ctx, method, req)
				if init, ok := result.(*mcp.InitializeResult); ok && init != nil && err == nil {
					transport.advertised.Store(uint32(advertisedChanges(init.Capabilities)))
				}
				return result, err
			}
		})
		httpClient := restrictedHTTP(transport)
		// Per-POST and credential deadlines stay in upstreamHTTP. A client-wide
		// timeout would also terminate the SDK's standalone SSE response body.
		httpClient.Timeout = 0
		connectCtx, finishConnect := context.WithTimeout(ctx, 3*time.Second)
		deadline, _ := connectCtx.Deadline()
		transport.connectDeadline.Store(&deadline)
		session, err := client.Connect(connectCtx, &mcp.StreamableClientTransport{
			Endpoint: p.endpoint, HTTPClient: httpClient, MaxRetries: -1,
		}, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
		transport.connectDeadline.Store(nil)
		finishConnect()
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
	out, err = f(ctx, u.session)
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
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, errSaturated):
		return &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("proyecto MCP %q saturado", prefix)}
	case errors.Is(err, context.DeadlineExceeded):
		return &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("plazo agotado en el proyecto MCP %q", prefix)}
	case errors.As(err, &tooLarge):
		return &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("respuesta MCP demasiado grande del proyecto %q", prefix)}
	}

	return &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("falló la operación MCP del proyecto %q", prefix)}
}
