package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gucodero/mcpman/internal/listcursor"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProxyPagination(t *testing.T) {
	p := Project{Prefix: "alpha"}
	up := mcp.NewServer(implementation, &mcp.ServerOptions{PageSize: 9})
	var changed atomic.Bool
	for i := range pageSize + 3 {
		name := fmt.Sprintf("tool-%03d", i)
		p.Operations = append(p.Operations, Operation{Kind: "tool", ID: name, Name: name})
		up.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
		uri := "demo://host/" + name
		template := uri + "/{id}"
		p.Operations = append(p.Operations,
			Operation{Kind: "prompt", ID: name, Name: name},
			Operation{Kind: "resource", ID: name, URI: uri},
			Operation{Kind: "resource_template", ID: name, URI: template},
		)
		up.AddPrompt(&mcp.Prompt{Name: name}, nil)
		up.AddResource(&mcp.Resource{URI: uri}, nil)
		up.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: template}, nil)
	}
	up.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if method == "tools/list" && changed.Load() && err == nil {
				page := result.(*mcp.ListToolsResult)
				page.Tools = page.Tools[1:]
			}
			return result, err
		}
	})
	s, err := newServer([]Project{p}, map[string]string{"alpha": "http://127.0.0.1/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.byPrefix["alpha"].transport = inProcess(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{JSONResponse: true}))
	operationOAuth(t, s)
	h := s.handler()
	client := func(token string) *mcp.ClientSession {
		return connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer "+token)
			return inProcess(h).RoundTrip(r)
		})})
	}
	a, b := client("alice"), client("bob")
	first, err := a.ListTools(t.Context(), nil)
	if err != nil || len(first.Tools) != pageSize || first.NextCursor == "" {
		t.Fatalf("primera página: %+v, %v", first, err)
	}
	next := &mcp.ListToolsParams{Cursor: first.NextCursor}
	last, err := a.ListTools(t.Context(), next)
	if err != nil || len(last.Tools) != 3 || last.NextCursor != "" || last.Tools[0].Name != "alpha__tool-064" {
		t.Fatalf("segunda página: %+v, %v", last, err)
	}
	for _, other := range []*mcp.ClientSession{b, client("alice")} {
		_, err := other.ListTools(t.Context(), next)
		requireParamsError(t, err, "cursor")
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": next})
	request := httptest.NewRequest(http.MethodPost, testResource, strings.NewReader(string(body)))
	request.Header.Set("Authorization", "Bearer alice-renovado")
	request.Header.Set("Mcp-Session-Id", a.ID())
	request.Header.Set("Mcp-Protocol-Version", protocolVersion)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	reply := httptest.NewRecorder()
	h.ServeHTTP(reply, request)
	message, _ := jsonrpc.DecodeMessage(reply.Body.Bytes())
	if response, ok := message.(*jsonrpc.Response); ok {
		requireParamsError(t, response.Error, "cursor")
	} else {
		t.Fatalf("respuesta a cursor con credencial renovada: %d %s", reply.Code, reply.Body)
	}
	cred := sha256.Sum256([]byte("alice"))
	binding, _ := json.Marshal([]any{a.ID(), "https://issuer.example", "alice", "", cred, "tools/list"})
	stale := s.cursors.Seal(binding, time.Now().Add(-listcursor.Lifetime), pageSize, [32]byte{})
	change := byte('a')
	if first.NextCursor[4] == change {
		change = 'b'
	}
	for _, bad := range []string{"inválido", stale, first.NextCursor[:4] + string(change) + first.NextCursor[5:]} {
		_, err := a.ListTools(t.Context(), &mcp.ListToolsParams{Cursor: bad})
		requireParamsError(t, err, "cursor")
	}
	_, err = a.ListPrompts(t.Context(), &mcp.ListPromptsParams{Cursor: first.NextCursor})
	requireParamsError(t, err, "cursor")
	checkPages := func(method string, list func(string) (int, string, error)) {
		t.Helper()
		count, cursor, err := list("")
		if err != nil || count != pageSize || cursor == "" {
			t.Fatalf("%s primera página: %d, %q, %v", method, count, cursor, err)
		}
		count, cursor, err = list(cursor)
		if err != nil || count != 3 || cursor != "" {
			t.Fatalf("%s última página: %d, %q, %v", method, count, cursor, err)
		}
		_, _, err = list(first.NextCursor)
		requireParamsError(t, err, "cursor")
	}
	checkPages("prompts/list", func(cursor string) (int, string, error) {
		result, err := a.ListPrompts(t.Context(), &mcp.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return 0, "", err
		}
		return len(result.Prompts), result.NextCursor, nil
	})
	checkPages("resources/list", func(cursor string) (int, string, error) {
		result, err := a.ListResources(t.Context(), &mcp.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return 0, "", err
		}
		return len(result.Resources), result.NextCursor, nil
	})
	checkPages("resources/templates/list", func(cursor string) (int, string, error) {
		result, err := a.ListResourceTemplates(t.Context(), &mcp.ListResourceTemplatesParams{Cursor: cursor})
		if err != nil {
			return 0, "", err
		}
		return len(result.ResourceTemplates), result.NextCursor, nil
	})
	changed.Store(true)
	_, err = a.ListTools(t.Context(), next)
	requireParamsError(t, err, "reinicie")
}

func requireParamsError(t *testing.T, err error, text string) {
	t.Helper()
	var rpc *jsonrpc.Error
	if !errors.As(err, &rpc) || rpc.Code != jsonrpc.CodeInvalidParams || !strings.Contains(rpc.Message, text) {
		t.Fatalf("se esperaba error de parámetros con %q, llegó %v", text, err)
	}
}

func operationOAuth(t *testing.T, s *server) {
	t.Helper()
	var err error
	s.oauth, err = buildOAuth(oauthConfig{
		Resource: testResource, AuthorizationServers: []string{"https://issuer.example"},
		VerifyToken: func(_ context.Context, token, resource string) (verifiedToken, error) {
			actor := strings.TrimSuffix(token, "-renovado")
			return verifiedToken{Issuer: "https://issuer.example", Actor: actor, Audiences: []string{resource},
				Expiration: time.Now().Add(time.Hour)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestClientSessionExpiry(t *testing.T) {
	for _, cause := range []string{"duración", "inactividad"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := testUpstream("alpha")
				s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/alpha"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.close)
				operationOAuth(t, s)
				switch cause {
				case "duración":
					s.sessionAge = 180 * time.Millisecond
				case "inactividad":
					s.idleAge = 180 * time.Millisecond
				}
				s.byPrefix["alpha"].transport = inProcess(f.handler)
				h := s.handler()
				cs := connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					r.Header.Set("Authorization", "Bearer alice")
					return inProcess(h).RoundTrip(r)
				})})
				result, err := cs.ListTools(t.Context(), nil)
				if err != nil || len(result.Tools) != 1 {
					t.Fatalf("listado inicial: %+v, %v", result, err)
				}
				id := cs.ID()
				s.mu.Lock()
				links := s.bindings[id].links
				s.mu.Unlock()
				if cause == "duración" {
					time.Sleep(s.sessionAge / 2) // Virtual time in the synctest bubble.
					if w := oauthList(h, id, "alice"); w.Code != http.StatusOK {
						t.Fatalf("actividad antes del vencimiento: HTTP %d", w.Code)
					}
				}
				<-links.done
				s.mu.Lock()
				_, bound := s.bindings[id]
				_, retained := s.clients[links.session]
				s.mu.Unlock()
				if bound || retained {
					t.Fatal("el proxy retuvo la sesión vencida")
				}
				for range links.protocol.Sessions() {
					t.Fatal("el SDK retuvo la sesión vencida")
				}
				if f.deletes.Load() != 1 || oauthList(h, id, "alice").Code != http.StatusNotFound {
					t.Fatalf("sesión no cerrada: %d cierres upstream", f.deletes.Load())
				}
			})
		})
	}
}

func TestCancellationForwardedWithHopID(t *testing.T) {
	f := testUpstream("alpha")
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	started := make(chan any, 1)
	cancelled := make(chan any, 1)
	base := inProcess(f.handler)
	s.byPrefix["alpha"].transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			data, _ := io.ReadAll(r.Body)
			r.Body.Close()
			setBody(r, data)
			message, _ := jsonrpc.DecodeMessage(data)
			if req, ok := message.(*jsonrpc.Request); ok {
				switch req.Method {
				case "tools/call":
					started <- req.ID.Raw()
					<-r.Context().Done()
					return nil, r.Context().Err()
				case "notifications/cancelled":
					var params mcp.CancelledParams
					_ = json.Unmarshal(req.Params, &params)
					cancelled <- params.RequestID
				}
			}
		}
		return base.RoundTrip(r)
	})
	h := s.handler()
	cs := connect(t, "http://127.0.0.1/mcp", &http.Client{Transport: inProcess(h)})
	id := cs.ID()
	post := func(ctx context.Context, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(body))
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Mcp-Session-Id", id)
		r.Header.Set("Mcp-Protocol-Version", protocolVersion)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	ctx, stop := context.WithTimeout(t.Context(), requestTimeout)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		post(ctx, `{"jsonrpc":"2.0","id":"downstream","method":"tools/call","params":{"name":"alpha__echo"}}`)
	}()
	var upstreamID any
	select {
	case upstreamID = <-started:
	case <-ctx.Done():
		t.Fatal("no llegó tools/call")
	}
	if resp := post(ctx, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"downstream"}}`); resp.Code != http.StatusAccepted {
		t.Fatalf("cancelación del cliente: HTTP %d", resp.Code)
	}
	select {
	case got := <-cancelled:
		if fmt.Sprint(got) != fmt.Sprint(upstreamID) || got == "downstream" {
			t.Fatalf("ID de cancelación %v, se esperaba %v", got, upstreamID)
		}
	case <-ctx.Done():
		t.Fatal("no llegó la cancelación upstream")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("la llamada seguía en curso")
	}
}

func TestOperationLimitsAndLostResponse(t *testing.T) {
	a, b := testUpstream("alpha"), testUpstream("beta")
	s, err := newServer([]Project{project("alpha"), project("beta")}, map[string]string{
		"alpha": "http://127.0.0.1/alpha", "beta": "http://127.0.0.1/beta",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	alpha := s.byPrefix["alpha"]
	alpha.slots = make(chan struct{}, 1)
	s.byPrefix["beta"].transport = inProcess(b.handler)
	sent := make(chan struct{}, 1)
	release := make(chan struct{})
	oversize := atomic.Bool{}
	base := inProcess(a.handler)
	alpha.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err != nil || r.Method != http.MethodPost {
			return resp, err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(data), `"structuredContent"`) {
			if oversize.Load() {
				resp.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", maxResponseBytes) + string(data)))
				return resp, nil
			}
			sent <- struct{}{}
			select {
			case <-release:
				return nil, io.ErrUnexpectedEOF
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		resp.Body = io.NopCloser(strings.NewReader(string(data)))
		return resp, nil
	})
	client := &http.Client{Transport: inProcess(s.handler())}
	one := connect(t, "http://127.0.0.1/mcp", client)
	two := connect(t, "http://127.0.0.1/mcp", client)
	ctx, stop := context.WithTimeout(t.Context(), requestTimeout)
	defer stop()
	result := make(chan error, 1)
	args := &mcp.CallToolParams{Name: "alpha__echo"}
	go func() {
		_, err := one.CallTool(ctx, args)
		result <- err
	}()
	select {
	case <-sent:
	case <-ctx.Done():
		t.Fatal("no se ejecutó la primera llamada")
	}
	if _, err := two.CallTool(ctx, args); err == nil || a.calls.Load() != 1 {
		t.Fatalf("proyecto saturado ejecutó otra llamada: %v, %d", err, a.calls.Load())
	}
	if _, err := two.CallTool(ctx, &mcp.CallToolParams{Name: "beta__echo"}); err != nil {
		t.Fatalf("proyecto independiente falló: %v", err)
	}
	close(release)
	select {
	case err := <-result:
		if err == nil || a.calls.Load() != 1 {
			t.Fatalf("respuesta perdida: %v, %d ejecuciones", err, a.calls.Load())
		}
	case <-ctx.Done():
		t.Fatal("no terminó la llamada con respuesta perdida")
	}
	oversize.Store(true)
	if _, err := one.CallTool(ctx, args); err == nil || a.calls.Load() != 2 {
		t.Fatalf("respuesta excesiva: %v, %d ejecuciones", err, a.calls.Load())
	}
}

func TestUpstreamPhaseBudgets(t *testing.T) {
	f := testUpstream("alpha")
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	budgets := map[string]time.Duration{
		"initialize": 3 * time.Second,
		"tools/list": 5 * time.Second,
		"tools/call": 10 * time.Second,
	}
	var observed atomic.Int32
	base := inProcess(f.handler)
	s.byPrefix["alpha"].transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			data, _ := io.ReadAll(r.Body)
			r.Body.Close()
			setBody(r, data)
			message, _ := jsonrpc.DecodeMessage(data)
			if req, ok := message.(*jsonrpc.Request); ok && budgets[req.Method] != 0 {
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) > budgets[req.Method] {
					t.Errorf("plazo upstream de %s: %v", req.Method, time.Until(deadline))
				}
				observed.Add(1)
			}
		}
		return base.RoundTrip(r)
	})
	cs := connect(t, "http://127.0.0.1/mcp", &http.Client{Transport: inProcess(s.handler())})
	if _, err := cs.ListTools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"}); err != nil {
		t.Fatal(err)
	}
	if observed.Load() != 4 {
		t.Fatalf("se esperaban initialize, dos páginas y tools/call, llegaron %d", observed.Load())
	}
}

func TestUpstreamSessionMissingWithOAuth(t *testing.T) {
	f := testUpstream("alpha")
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "https://alpha.example/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	operationOAuth(t, s)
	base := inProcess(s.oauth.protect(f.handler))
	s.byPrefix["alpha"].transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer alice" {
			t.Error("el enlace no recibió la credencial OAuth")
		}
		return base.RoundTrip(r)
	})
	h := s.handler()
	cs := connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Authorization", "Bearer alice")
		return inProcess(h).RoundTrip(r)
	})})
	args := &mcp.CallToolParams{Name: "alpha__echo"}
	if _, err := cs.CallTool(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	f.expire.Store(true)
	if _, err := cs.CallTool(t.Context(), args); err == nil || f.calls.Load() != 1 || f.initialized.Load() != 1 {
		t.Fatalf("el 404 ejecutó o reintentó la llamada: %v", err)
	}
	if _, err := cs.CallTool(t.Context(), args); err != nil || f.calls.Load() != 2 || f.initialized.Load() != 2 {
		t.Fatalf("la siguiente llamada no renegoció: %v", err)
	}
	if w := oauthList(h, cs.ID(), "bob"); w.Code != http.StatusNotFound {
		t.Fatalf("se perdió el vínculo con el actor al renegociar: HTTP %d", w.Code)
	}
}
