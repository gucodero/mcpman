package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func inProcess(handler http.Handler) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.Header.Get("Accept") == "text/event-stream" {
			// A recorder cannot expose headers before an SSE handler returns.
			return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: http.NoBody}, nil
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})
}

type fixture struct {
	handler                     http.Handler
	initialized, deletes, calls atomic.Int32
	offline, expire             atomic.Bool
}

func testUpstream(label string) *fixture {
	f := new(fixture)
	server := mcp.NewServer(&mcp.Implementation{Name: label}, &mcp.ServerOptions{
		PageSize: 1,
	})
	tool := &mcp.Tool{Name: "echo", Description: label, InputSchema: map[string]any{"type": "object"}}
	server.AddTool(tool, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		f.calls.Add(1)
		return &mcp.CallToolResult{
			IsError: true, StructuredContent: map[string]any{"args": r.Params.Arguments, "value": json.Number("9007199254740993")},
			Content: []mcp.Content{
				&mcp.TextContent{Text: label},
				&mcp.ResourceLink{URI: fixedURI, Name: "fixed", MIMEType: "text/plain"},
				&mcp.ResourceLink{URI: "https://example.com/external", Name: "external"},
			},
		}, nil
	})
	server.AddTool(&mcp.Tool{Name: "added", InputSchema: tool.InputSchema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	})
	server.AddPrompt(&mcp.Prompt{Name: "echo", Description: label}, func(_ context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{
			Role: "user", Content: &mcp.TextContent{Text: label + ":" + r.Params.Arguments["name"]},
		}}}, nil
	})
	read := func(_ context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: r.Params.URI, Text: label + ":" + r.Params.URI, MIMEType: "text/plain",
		}}}, nil
	}
	server.AddResource(&mcp.Resource{URI: fixedURI, Name: "fixed", Description: label}, read)
	server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: templateURI, Name: "template", Description: label}, read)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.offline.Load() {
			http.Error(w, "detalle privado", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodDelete {
			f.deletes.Add(1)
		}
		if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") == "" {
			f.initialized.Add(1)
		}
		if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") != "" && f.expire.Swap(false) {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	return f
}

func connect(t *testing.T, endpoint string, client *http.Client) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "prueba"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1},
		&mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func assertDispatch(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	ctx := t.Context()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	prompts, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	resources, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 || len(prompts.Prompts) != 2 || len(resources.Resources) != 2 || len(templates.ResourceTemplates) != 2 ||
		tools.NextCursor != "" || prompts.NextCursor != "" || resources.NextCursor != "" || templates.NextCursor != "" {
		t.Fatalf("listados inesperados: %+v %+v %+v %+v", tools, prompts, resources, templates)
	}
	for i, want := range []struct{ prefix, name, fixed, template, concrete string }{
		{"alpha", "alpha__echo", "mcpman+alpha+demo+data://HOST/fixed",
			"mcpman+alpha+demo+data://HOST/items/{id}?view=short", "mcpman+alpha+demo+data://HOST/items/caf%C3%A9%25?view=short"},
		{"beta", "beta__echo", "mcpman+beta+demo+data://HOST/fixed",
			"mcpman+beta+demo+data://HOST/items/{id}?view=short", "mcpman+beta+demo+data://HOST/items/caf%C3%A9%25?view=short"},
	} {
		prefix, name := want.prefix, want.name
		if tools.Tools[i].Name != name || tools.Tools[i].Description != prefix ||
			prompts.Prompts[i].Name != name || prompts.Prompts[i].Description != prefix ||
			resources.Resources[i].URI != want.fixed || resources.Resources[i].Description != prefix ||
			templates.ResourceTemplates[i].URITemplate != want.template || templates.ResourceTemplates[i].Description != prefix {
			t.Fatalf("listados de %s: %+v %+v %+v %+v", prefix, tools.Tools[i], prompts.Prompts[i], resources.Resources[i], templates.ResourceTemplates[i])
		}
		args := json.RawMessage(`{"name":"café","number":9007199254740993}`)
		tool, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if !tool.IsError || len(tool.Content) != 3 || tool.Content[0].(*mcp.TextContent).Text != prefix ||
			tool.Content[1].(*mcp.ResourceLink).URI != want.fixed ||
			tool.Content[1].(*mcp.ResourceLink).MIMEType != "text/plain" ||
			tool.Content[2].(*mcp.ResourceLink).URI != "https://example.com/external" {
			t.Fatalf("resultado tool: %+v", tool)
		}
		structured, err := json.Marshal(tool.StructuredContent)
		if err != nil || string(structured) != `{"args":{"name":"café","number":9007199254740993},"value":9007199254740993}` {
			t.Fatalf("contenido estructurado: %s, %v", structured, err)
		}
		prompt, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: map[string]string{"name": "café"}})
		if err != nil || len(prompt.Messages) != 1 || prompt.Messages[0].Content.(*mcp.TextContent).Text != prefix+":café" {
			t.Fatalf("resultado prompt: %+v %v", prompt, err)
		}
		for _, pair := range []struct{ raw, public string }{{fixedURI, want.fixed}, {concreteURI, want.concrete}} {
			raw, uri := pair.raw, pair.public
			resource, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
			if err != nil || len(resource.Contents) != 1 || resource.Contents[0].URI != uri ||
				resource.Contents[0].MIMEType != "text/plain" || resource.Contents[0].Text != prefix+":"+raw {
				t.Fatalf("resultado recurso: %+v %v", resource, err)
			}
		}
	}
}

func TestDispatchStreamableHTTP(t *testing.T) {
	a, b := testUpstream("alpha"), testUpstream("beta")
	s, err := newServer([]Project{project("alpha"), project("beta")}, map[string]string{"alpha": "http://127.0.0.1/alpha", "beta": "http://127.0.0.1/beta"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.byPrefix["alpha"].transport = inProcess(a.handler)
	s.byPrefix["beta"].transport = inProcess(b.handler)
	client := &http.Client{Transport: inProcess(s.handler())}
	cs := connect(t, "http://127.0.0.1/mcp", client)
	if result := cs.InitializeResult(); !result.Capabilities.Tools.ListChanged ||
		!result.Capabilities.Prompts.ListChanged || !result.Capabilities.Resources.ListChanged ||
		result.Capabilities.Resources.Subscribe {
		t.Fatalf("capacidades inesperadas: %+v", result.Capabilities)
	}
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__added"}); err == nil || a.initialized.Load() != 0 {
		t.Fatalf("operación fuera del catálogo abrió sesión: %v", err)
	}
	assertDispatch(t, cs)
	if a.initialized.Load() != 1 || b.initialized.Load() != 1 {
		t.Fatal("cada proyecto debe reutilizar una sesión")
	}
	a.expire.Store(true)
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"}); err == nil || a.calls.Load() != 1 || a.initialized.Load() != 1 {
		t.Fatalf("404 de sesión no debe ejecutar ni repetir llamadas: %v", err)
	}
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"}); err != nil || a.initialized.Load() != 2 {
		t.Fatalf("siguiente llamada debe negociar otra sesión: %v", err)
	}
	a.offline.Store(true)
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "beta__echo" {
		t.Fatalf("listado degradado: %+v %v", list, err)
	}
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"}); err == nil ||
		!strings.Contains(err.Error(), "alpha") || strings.Contains(err.Error(), "detalle privado") {
		t.Fatalf("error upstream: %v", err)
	}
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "beta__echo"}); err != nil {
		t.Fatal(err)
	}
	a.offline.Store(false)
	s.mu.Lock()
	closed := s.bindings[cs.ID()].links
	s.mu.Unlock()
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	<-closed.done
	s.mu.Lock()
	_, bound := s.bindings[cs.ID()]
	_, retained := s.clients[closed.session]
	s.mu.Unlock()
	if bound || retained {
		t.Fatal("el proxy retuvo la sesión cerrada")
	}
	for range closed.protocol.Sessions() {
		t.Fatal("el SDK retuvo la sesión cerrada")
	}
	if a.deletes.Load() != 1 || b.deletes.Load() != 1 {
		t.Fatalf("DELETE upstream: %d, %d", a.deletes.Load(), b.deletes.Load())
	}

	active := connect(t, "http://127.0.0.1/mcp", client)
	if list, err := active.ListTools(t.Context(), nil); err != nil || len(list.Tools) != 2 {
		t.Fatalf("listado de la sesión activa: %+v %v", list, err)
	}
	s.close()
	if a.deletes.Load() != 2 || b.deletes.Load() != 2 {
		t.Fatalf("DELETE upstream tras apagar el proxy: %d, %d", a.deletes.Load(), b.deletes.Load())
	}
}

func TestPagesRejectsPartialResults(t *testing.T) {
	_, err := pages(func(string) ([]int, string, error) { return []int{1}, "again", nil })
	if err == nil {
		t.Fatal("aceptó un cursor repetido")
	}
	got, err := pages(func(cursor string) ([]int, string, error) {
		if cursor == "" {
			return []int{1}, "next", nil
		}
		return []int{2}, "", nil
	})
	if err != nil || !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("páginas: %v, %v", got, err)
	}
	got, err = pages(func(cursor string) ([]int, string, error) {
		if cursor == "" {
			return []int{1}, "next", nil
		}
		return nil, "", io.ErrUnexpectedEOF
	})
	if err == nil || got != nil {
		t.Fatalf("conservó un listado incompleto: %v, %v", got, err)
	}
	got, err = pages(func(cursor string) ([]int, string, error) {
		return []int{1}, cursor + "x", nil
	})
	if err == nil || got != nil {
		t.Fatalf("aceptó más de %d páginas: %v, %v", maxPages, got, err)
	}
	got, err = pages(func(string) ([]int, string, error) {
		return make([]int, maxItems+1), "", nil
	})
	if err == nil || got != nil {
		t.Fatalf("aceptó más de %d elementos: %v", maxItems, err)
	}
}

func TestPromptArgumentsRemainRaw(t *testing.T) {
	f := testUpstream("alpha")
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/upstream"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	var forwarded atomic.Value
	target := inProcess(f.handler)
	s.byPrefix["alpha"].transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			return target.RoundTrip(r)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body.Close()
		var msg struct {
			Method string
			ID     json.RawMessage
			Params map[string]json.RawMessage
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			return nil, err
		}
		if msg.Method == "prompts/get" {
			forwarded.Store(msg.Params["arguments"])
			// Declared netman prompts read raw JSON through their own adapter.
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"result":{"messages":[]}}`)),
			}, nil
		}
		setBody(r, raw)
		return target.RoundTrip(r)
	})
	handler := s.handler()
	cs := connect(t, "http://127.0.0.1/mcp", &http.Client{Transport: inProcess(handler)})
	const args = `{"name":null,"amount":9007199254740993,"object":{"ok":true}}`
	body := strings.NewReader(`{"jsonrpc":"2.0","id":42,"method":"prompts/get","params":{"name":"alpha__echo","arguments":` + args + `}}`)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", body)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", cs.ID())
	req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	got, _ := forwarded.Load().(json.RawMessage)
	if string(got) != args || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result"`) {
		t.Fatalf("argumentos reenviados: %s (respuesta: %d %s)", got, rec.Code, rec.Body.String())
	}
}

func TestUpstreamDenials(t *testing.T) {
	up := mcp.NewServer(implementation, nil)
	up.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/call", "prompts/get":
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "item is unavailable", Data: json.RawMessage(`"private"`)}
			case "resources/read":
				return nil, mcp.ResourceNotFoundError(req.GetParams().(*mcp.ReadResourceParams).URI)
			default:
				return next(ctx, method, req)
			}
		}
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/upstream"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.byPrefix["alpha"].transport = inProcess(handler)
	cs := connect(t, "http://127.0.0.1/mcp", &http.Client{Transport: inProcess(s.handler())})
	for _, test := range []struct {
		method, message string
		code            int64
		call            func() error
	}{
		{"tools/call", `operación MCP no disponible en el proyecto "alpha"`, jsonrpc.CodeInvalidParams, func() error {
			_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"})
			return err
		}},
		{"prompts/get", `operación MCP no disponible en el proyecto "alpha"`, jsonrpc.CodeInvalidParams, func() error {
			_, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "alpha__echo"})
			return err
		}},
		{"resources/read", `recurso MCP no disponible en el proyecto "alpha"`, mcp.CodeResourceNotFound, func() error {
			_, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "mcpman+alpha+demo+data://HOST/fixed"})
			return err
		}},
	} {
		t.Run(test.method, func(t *testing.T) {
			err := test.call()
			var wire *jsonrpc.Error
			if !errors.As(err, &wire) || wire.Code != test.code || wire.Message != test.message || len(wire.Data) != 0 {
				t.Fatalf("error MCP incorrecto: %#v (%v)", wire, err)
			}
		})
	}
}

func TestListingReachesHealthyProjectAfterEightTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var projects []Project
		endpoints := map[string]string{}
		for i := range 8 {
			prefix := fmt.Sprintf("slow-%d", i)
			projects = append(projects, project(prefix))
			endpoints[prefix] = "http://127.0.0.1/" + prefix
		}
		projects = append(projects, project("healthy"))
		endpoints["healthy"] = "http://127.0.0.1/healthy"
		s, err := newServer(projects, endpoints)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		var timedOut atomic.Int32
		for _, route := range s.projects[:8] {
			var expired atomic.Bool
			route.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				// The SDK can also send a detached cancellation. Count
				// projects whose deadline expired, rather than HTTP requests.
				if errors.Is(r.Context().Err(), context.DeadlineExceeded) && !expired.Swap(true) {
					timedOut.Add(1)
				}
				return nil, r.Context().Err()
			})
		}
		s.byPrefix["healthy"].transport = inProcess(testUpstream("healthy").handler)
		links := &clientLinks{links: map[string]*upstream{}}
		t.Cleanup(links.close)
		ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
		defer cancel()
		got, _ := merged(ctx, s, links, "tools/list", listTools, func(tool *mcp.Tool) string { return tool.Name })
		if ctx.Err() != nil || timedOut.Load() != 8 || len(got) != 1 || got[0].Name != "healthy__echo" {
			t.Fatalf("listado: %+v, %d proyectos agotaron el plazo, error global: %v", got, timedOut.Load(), ctx.Err())
		}
	})
}
