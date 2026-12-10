package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestListChangedOverHTTP(t *testing.T) {
	if testing.Short() {
		t.Skip("requiere listeners HTTP de loopback y cinco segundos de silencio")
	}
	const accept = "text/event-stream"
	var offline atomic.Bool
	var filterBob atomic.Bool
	bobRefreshed := make(chan string, 64)
	up := mcp.NewServer(implementation, nil)
	setCatalog := func(description string) {
		up.AddTool(&mcp.Tool{Name: "echo", Description: description, InputSchema: map[string]any{"type": "object"}}, nil)
		up.AddPrompt(&mcp.Prompt{Name: "echo", Description: description}, nil)
		up.AddResource(&mcp.Resource{URI: fixedURI, Description: description}, nil)
		up.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: templateURI, Description: description}, nil)
	}
	setCatalog("original")
	up.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err != nil || !filterBob.Load() || req.GetExtra() == nil ||
				req.GetExtra().Header.Get("Authorization") != "Bearer bob" {
				return result, err
			}
			switch page := result.(type) {
			case *mcp.ListToolsResult:
				item := *page.Tools[0]
				item.Description = "en espera"
				page.Tools = []*mcp.Tool{&item}
			case *mcp.ListPromptsResult:
				// Bob sees the prompt change, which marks delivery for his session.
			case *mcp.ListResourcesResult:
				item := *page.Resources[0]
				item.Description = "original"
				page.Resources = []*mcp.Resource{&item}
			case *mcp.ListResourceTemplatesResult:
				item := *page.ResourceTemplates[0]
				item.Description = "original"
				page.ResourceTemplates = []*mcp.ResourceTemplate{&item}
			default:
				return result, err
			}
			bobRefreshed <- method
			return result, err
		}
	})
	upstream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	source := localServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "no disponible", http.StatusServiceUnavailable)
			return
		}
		upstream.ServeHTTP(w, r)
	}))
	beta := localServer(t, testUpstream("beta").handler)
	s, err := newServer([]Project{project("alpha"), project("beta")}, map[string]string{
		"alpha": source.URL, "beta": beta.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	operationOAuth(t, s)
	target := localServer(t, s.handler())
	t.Cleanup(s.close)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func(actor, version string) (*mcp.ClientSession, <-chan eventClass, *http.Client) {
		t.Helper()
		events := make(chan eventClass, 32)
		transport := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.Header.Set("Authorization", "Bearer "+actor)
			return target.Client().Transport.RoundTrip(req)
		})}
		client := mcp.NewClient(implementation, &mcp.ClientOptions{
			ToolListChangedHandler:      func(context.Context, *mcp.ToolListChangedRequest) { events <- toolsChanged },
			PromptListChangedHandler:    func(context.Context, *mcp.PromptListChangedRequest) { events <- promptsChanged },
			ResourceListChangedHandler:  func(context.Context, *mcp.ResourceListChangedRequest) { events <- resourcesChanged },
			ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { events <- 0 },
		})
		cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: target.URL + s.oauth.path, HTTPClient: transport,
		}, &mcp.ClientSessionOptions{ProtocolVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs, events, transport
	}
	listAll := func(cs *mcp.ClientSession) {
		t.Helper()
		if _, err := cs.ListTools(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.ListPrompts(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.ListResources(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.ListResourceTemplates(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	checkPhase := func(cs *mcp.ClientSession, events <-chan eventClass, want eventClass) {
		t.Helper()
		var seen eventClass
		record := func(class eventClass) {
			t.Helper()
			if class&want != class {
				t.Fatalf("aviso inesperado: %v (esperados: %v)", class, want)
			}
			seen |= class
		}
		receive := func() eventClass {
			t.Helper()
			select {
			case class := <-events:
				return class
			case <-ctx.Done():
				t.Fatalf("fase incompleta (recibidos: %v, esperados: %v): %v", seen, want, ctx.Err())
				return 0
			}
		}
		for seen != want {
			record(receive())
		}
		s.mu.Lock()
		session := s.bindings[cs.ID()].links.session
		s.mu.Unlock()
		// Progress goes through the same standalone SDK stream and callback queue.
		if err := session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: "barrera"}); err != nil {
			t.Fatal(err)
		}
		for class := receive(); class != 0; class = receive() {
			record(class)
		}
	}
	slots := s.byPrefix["alpha"].streamSlots
	for range cap(slots) {
		slots <- struct{}{}
	}
	alice, aEvents, httpClient := open("alice", protocolVersion)
	listAll(alice)
	// No client list after freeing the slots: the SDK stream's catch-up
	// must discover this update made while the upstream GET was unavailable.
	up.AddTool(&mcp.Tool{Name: "echo", Description: "en espera", InputSchema: map[string]any{"type": "object"}}, nil)
	for range cap(slots) {
		<-slots
	}
	checkPhase(alice, aEvents, toolsChanged)
	bob, bEvents, _ := open("bob", "2025-06-18")
	listAll(bob)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL+s.oauth.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://otro.example")
	req.Header.Set("Mcp-Session-Id", alice.ID())
	req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	req.Header.Set("Accept", accept)
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("origen inválido: HTTP %d", resp.StatusCode)
	}
	// Exercise the actual idle write deadline on both HTTP hops.
	silence := time.NewTimer(5200 * time.Millisecond)
	defer silence.Stop()
	select {
	case <-silence.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	filterBob.Store(true)
	setCatalog("actualizado")
	const all = toolsChanged | promptsChanged | resourcesChanged
	checkPhase(alice, aEvents, all)
	seen := make(map[string]bool)
	for len(seen) < len(listClasses) {
		select {
		case method := <-bobRefreshed:
			seen[method] = true
		case <-ctx.Done():
			t.Fatal("Bob no volvió a comprobar su proyección")
		}
	}
	// Bob's prompt is visible in this phase. Any tool or resource notice
	// received before or after the prompt fails the isolation check.
	checkPhase(bob, bEvents, promptsChanged)
	up.AddTool(&mcp.Tool{Name: "echo", Description: "visible", InputSchema: map[string]any{"type": "object"}}, nil)
	checkPhase(alice, aEvents, toolsChanged)
	checkPhase(bob, bEvents, 0)
	offline.Store(true)
	list, err := alice.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 1 || !strings.HasPrefix(list.Tools[0].Name, "beta__") {
		t.Fatalf("listado degradado: %+v, %v", list, err)
	}
	checkPhase(alice, aEvents, toolsChanged)
	checkPhase(bob, bEvents, 0)
	offline.Store(false)
	list, err = alice.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 2 {
		t.Fatalf("listado recuperado: %+v, %v", list, err)
	}
	checkPhase(alice, aEvents, toolsChanged)
	checkPhase(bob, bEvents, 0)
}

func TestUpstreamStreamReopensWithoutObservedClass(t *testing.T) {
	up := mcp.NewServer(implementation, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools:   &mcp.ToolCapabilities{ListChanged: true},
			Prompts: &mcp.PromptCapabilities{},
		},
	})
	up.AddPrompt(&mcp.Prompt{Name: "echo"}, nil)
	s, err := newServer([]Project{project("alpha")}, map[string]string{"alpha": "http://127.0.0.1/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	get := make(chan struct{}, 1)
	upstream := inProcess(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{JSONResponse: true}))
	p := s.byPrefix["alpha"]
	p.streamSlots = make(chan struct{}, 1)
	p.streamSlots <- struct{}{}
	p.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			return upstream.RoundTrip(r)
		}
		body, writer := io.Pipe()
		context.AfterFunc(r.Context(), func() { _ = writer.Close() })
		get <- struct{}{}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
	})
	cs := connect(t, "http://127.0.0.1/mcp", &http.Client{Transport: inProcess(s.handler())})
	if result, err := cs.ListPrompts(ctx, nil); err != nil || len(result.Prompts) != 1 {
		t.Fatalf("listado inicial de prompts: %+v, %v", result, err)
	}
	select {
	case <-get:
		t.Fatal("el GET upstream se abrió con el cupo ocupado")
	default:
	}
	<-p.streamSlots
	select {
	case <-get:
	case <-ctx.Done():
		t.Fatalf("el GET upstream no se abrió al liberar el cupo: %v", ctx.Err())
	}
}

func TestSDKCatalogReconcilesVisibleKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := newServer(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		protocol := mcp.NewServer(implementation, nil)
		protocol.AddSendingMiddleware(s.filterListChanges)
		clientTransport, serverTransport := mcp.NewInMemoryTransports()
		ss, err := protocol.Connect(t.Context(), serverTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		notices := make(chan struct{}, 8)
		cs, err := mcp.NewClient(implementation, &mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { notices <- struct{}{} },
		}).Connect(t.Context(), clientTransport, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		old := credential{digest: [32]byte{1}}
		renewed := credential{digest: [32]byte{2}}
		links := s.links(protocol, ss, old)
		u := upstream{noticeEpoch: links.noticeCtx}
		observe := func(cred credential, names ...string) {
			var tools []*mcp.Tool
			for _, name := range names {
				tools = append(tools, &mcp.Tool{Name: name})
			}
			u.observe(links, "alpha", "tools/list", cred, tools, nil)
		}
		check := func(want string, notified bool) {
			t.Helper()
			time.Sleep(time.Second) // Virtual time for the SDK's notification timer.
			synctest.Wait()
			select {
			case <-notices:
				if !notified {
					t.Fatal("el SDK avisó durante una sincronización silenciosa")
				}
			default:
				if notified {
					t.Fatal("el SDK no avisó del cambio en el catálogo")
				}
			}
			result, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range result.Tools {
				names = append(names, tool.Name)
			}
			if want == "" && len(names) == 0 || len(names) == 1 && names[0] == want {
				return
			}
			t.Fatalf("catálogo SDK: %v, se esperaba %q", names, want)
		}
		observe(old, "alpha__inicial")
		check("alpha__inicial", false)
		observe(old, "alpha__actual")
		check("alpha__actual", true)
		_, cancel := links.requestContext(t.Context(), renewed, false)
		defer cancel()
		check("", false)
		observe(old, "alpha__anterior")
		check("", false)
		u = upstream{noticeEpoch: links.noticeCtx}
		observe(renewed, "alpha__renovado")
		check("alpha__renovado", false)
	})
}
