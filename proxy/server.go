// Package proxy serves a fixed catalog over MCP Streamable HTTP.
package proxy

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/gucodero/mcpman/internal/generate"
	"github.com/gucodero/mcpman/internal/listcursor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const protocolVersion = "2025-11-25"
const requestTimeout = 15 * time.Second
const maxSessionAge = 8 * time.Hour
const idleSessionAge = 15 * time.Minute

var implementation = &mcp.Implementation{Name: "mcpman"}

type server struct {
	projects            []*routing
	byPrefix            map[string]*routing
	mu                  sync.Mutex
	closed              bool
	clients             map[*mcp.ServerSession]*clientLinks
	watchers            sync.WaitGroup
	requests            sync.Map
	oauth               *oauthMount
	bindings            map[string]sessionBinding
	cursors             listcursor.Codec
	sessionAge, idleAge time.Duration
}

type sessionBinding struct {
	principal principal
	links     *clientLinks
}

func newServer(projects []Project, endpoints map[string]string) (*server, error) {
	if len(projects) != len(endpoints) {
		return nil, fmt.Errorf("MP005: los proyectos del manifiesto difieren del lock")
	}
	cursors, err := listcursor.New()
	if err != nil {
		return nil, err
	}
	s := &server{
		cursors: cursors, sessionAge: maxSessionAge, idleAge: idleSessionAge,
		byPrefix: make(map[string]*routing), clients: make(map[*mcp.ServerSession]*clientLinks),
		bindings: make(map[string]sessionBinding),
	}
	for _, project := range projects {
		endpoint := endpoints[project.Prefix]
		if endpoint == "" {
			return nil, fmt.Errorf("MP005: falta el proyecto %q en el manifiesto", project.Prefix)
		}
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("MP001: proyecto %q: url inválida", project.Prefix)
		}
		p, err := index(project, parsed.String())
		if err != nil {
			return nil, err
		}
		p.slots = make(chan struct{}, 8)
		p.streamSlots = make(chan struct{}, 32)
		s.projects = append(s.projects, p)
		s.byPrefix[p.Prefix] = p
	}
	return s, nil
}

func (s *server) newProtocol(*http.Request) *mcp.Server {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	protocol := mcp.NewServer(implementation, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{protocolVersion, "2025-06-18"},
		Capabilities: &mcp.ServerCapabilities{
			Tools:     &mcp.ToolCapabilities{ListChanged: true},
			Prompts:   &mcp.PromptCapabilities{ListChanged: true},
			Resources: &mcp.ResourceCapabilities{ListChanged: true},
		},
	})
	protocol.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return s.dispatch(protocol, next)
	})
	protocol.AddSendingMiddleware(s.filterListChanges)
	return protocol
}

func (s *server) filterListChanges(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if class := listChangeClass(method); class != 0 {
			ss := req.GetSession().(*mcp.ServerSession)
			s.mu.Lock()
			links := s.clients[ss]
			s.mu.Unlock()
			if links == nil || !links.takeListChange(class) {
				return nil, nil
			}
		}
		return next(ctx, method, req)
	}
}

func (s *server) handler() http.Handler {
	mount := "/mcp"
	if s.oauth != nil {
		mount = s.oauth.path
	}
	transport := mcp.NewStreamableHTTPHandler(s.newProtocol, &mcp.StreamableHTTPOptions{
		JSONResponse:               true,
		DisableLocalhostProtection: s.oauth != nil,
	})
	var mcpHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cred credential
		var links *clientLinks
		if s.oauth != nil {
			cred = requestCredential(r)
			ctx, cancel := context.WithDeadline(r.Context(), cred.expires)
			defer cancel()
			r = r.WithContext(ctx)
			r.Header.Del("Authorization")
		}
		if id := r.Header.Get("Mcp-Session-Id"); id != "" {
			s.mu.Lock()
			binding, exists := s.bindings[id]
			s.mu.Unlock()
			if !exists || binding.principal != cred.principal || !binding.links.touch() {
				http.NotFound(w, r)
				return
			}
			links = binding.links
		}
		if links != nil {
			ctx, cancel := links.requestContext(r.Context(), cred, r.Method == http.MethodGet)
			defer cancel()
			r = r.WithContext(ctx)
		}
		if r.Method == http.MethodPost {
			s.servePost(w, r, transport, cred)
			return
		}
		if r.Method == http.MethodDelete && links != nil {
			links.serveDelete(w, r, transport, cred)
			return
		}
		transport.ServeHTTP(w, r)
	})
	if s.oauth != nil {
		mcpHandler = s.oauth.protect(mcpHandler)
	}
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case s.oauth != nil && r.URL.Path == s.oauth.metadataURL.Path:
			s.oauth.metadata.ServeHTTP(w, r)
		case r.URL.Path == mount:
			if !s.validOrigin(r) {
				http.Error(w, "origen MCP inválido", http.StatusForbidden)
				return
			}
			mcpHandler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
}

// The SDK's CrossOriginProtection relies on net/http, which exempts GET.
func (s *server) validOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if s.oauth != nil {
		scheme, host = s.oauth.metadataURL.Scheme, s.oauth.metadataURL.Host
	}
	return len(origins) == 1 && origins[0] == scheme+"://"+host
}

func (s *server) links(protocol *mcp.Server, ss *mcp.ServerSession, cred credential) *clientLinks {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if links := s.clients[ss]; links != nil {
		return links
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.sessionAge)
	links := &clientLinks{
		links: make(map[string]*upstream), session: ss, ctx: ctx, cancel: cancel,
		idleAge: s.idleAge, activity: make(chan struct{}, 1), protocol: protocol, done: make(chan struct{}),
	}
	links.noticeCtx, links.stopNotices = context.WithCancel(ctx)
	links.noticeDigest = cred.digest
	links.touch()
	s.clients[ss] = links
	s.bindings[ss.ID()] = sessionBinding{principal: cred.principal, links: links}
	s.watchers.Add(1)
	go func() {
		defer s.watchers.Done()
		defer close(links.done)
		done := make(chan struct{})
		go func() {
			_ = ss.Wait()
			close(done)
		}()
		links.wait(done)
		cancel()
		s.mu.Lock()
		delete(s.bindings, ss.ID())
		s.mu.Unlock()
		_ = ss.Close()
		<-done
		links.close()
		s.mu.Lock()
		delete(s.clients, ss)
		s.mu.Unlock()
	}()
	return links
}

func (s *server) close() {
	s.mu.Lock()
	s.closed = true
	for _, links := range s.clients {
		links.cancel()
	}
	s.mu.Unlock()
	s.watchers.Wait()
}

// Main runs the generated proxy and returns its exit status.
func Main(args []string, files fs.FS, projects []Project) int {
	flags := flag.NewFlagSet("proxy MCP", flag.ContinueOnError)
	local := flags.Bool("pruebas-locales", false, "limita la escucha a loopback y permite pruebas sin OAuth")
	addr := flags.String("listen", "127.0.0.1:8080", "dirección de escucha")
	dir := flags.String("dir", ".", "directorio de mcpman.yaml")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(code int, err error) int { fmt.Fprintln(os.Stderr, err); return code }
	if flags.NArg() != 0 {
		return fail(2, fmt.Errorf("MP001: argumentos inesperados"))
	}
	host, port, err := net.SplitHostPort(*addr)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || *local && !generate.IsLoopback(host) {
		return fail(2, fmt.Errorf("MP001: -listen requiere una dirección con puerto (IP loopback en pruebas locales)"))
	}
	endpoints, err := generate.Endpoints(*dir)
	if err != nil {
		return fail(2, err)
	}
	var oauth *oauthMount
	cfg, err := oauthFromEnv()
	if err != nil {
		return fail(2, err)
	}
	if cfg != nil {
		oauth, err = buildOAuth(*cfg)
		if err != nil {
			return fail(2, err)
		}
	} else if !*local {
		return fail(2, fmt.Errorf("MP001: se requiere OAuth fuera del modo de pruebas locales"))
	}
	if !*local {
		for prefix, endpoint := range endpoints {
			if parsed, _ := url.Parse(endpoint); parsed.Scheme != "https" {
				return fail(2, fmt.Errorf("MP001: proyecto %q: url requiere HTTPS", prefix))
			}
		}
	}
	if err := verify(files, projects); err != nil {
		return fail(1, err)
	}
	s, err := newServer(projects, endpoints)
	if err != nil {
		return fail(1, err)
	}
	s.oauth = oauth
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return fail(1, fmt.Errorf("no se pudo abrir el listener: %w", err))
	}
	slog.Info("proxy MCP en escucha", "dirección", listener.Addr().String(), "pruebas locales", *local)
	httpServer := &http.Server{
		Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() { stopped <- httpServer.Serve(listener) }()
	select {
	case err = <-stopped:
		cancel()
	case <-ctx.Done():
		_ = httpServer.Close()
		err = <-stopped
	}
	s.close()
	if !errors.Is(err, http.ErrServerClosed) {
		return fail(1, err)
	}
	return 0
}
