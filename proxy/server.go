// Package proxy serves a fixed catalog over MCP Streamable HTTP in local test mode.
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
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/gucodero/mcpman/internal/generate"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const protocolVersion = "2025-11-25"
const requestTimeout = 15 * time.Second

var implementation = &mcp.Implementation{Name: "mcpman"}

type server struct {
	projects []*routing
	byPrefix map[string]*routing
	protocol *mcp.Server
	mu       sync.Mutex
	closed   bool
	clients  map[*mcp.ServerSession]*clientLinks
	watchers sync.WaitGroup
	requests sync.Map
}

func newServer(projects []Project, endpoints map[string]string) (*server, error) {
	if len(projects) != len(endpoints) {
		return nil, fmt.Errorf("MP005: los proyectos del manifiesto difieren del lock")
	}
	s := &server{byPrefix: map[string]*routing{}, clients: map[*mcp.ServerSession]*clientLinks{}}
	for _, project := range projects {
		endpoint := endpoints[project.Prefix]
		if endpoint == "" {
			return nil, fmt.Errorf("MP005: falta el proyecto %q en el manifiesto", project.Prefix)
		}
		p, err := index(project, endpoint)
		if err != nil {
			return nil, err
		}
		s.projects = append(s.projects, p)
		s.byPrefix[p.Prefix] = p
	}
	versions := mcp.SupportedProtocolVersions()
	var legacy []string
	for _, version := range versions {
		if version >= "2025-06-18" && version <= protocolVersion {
			legacy = append(legacy, version)
		}
	}
	s.protocol = mcp.NewServer(implementation, &mcp.ServerOptions{
		SupportedProtocolVersions: legacy,
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{}, Prompts: &mcp.PromptCapabilities{}, Resources: &mcp.ResourceCapabilities{},
		},
	})
	s.protocol.AddReceivingMiddleware(s.dispatch)
	return s, nil
}

func (s *server) handler() http.Handler {
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.protocol }, &mcp.StreamableHTTPOptions{
		JSONResponse: true, SessionTimeout: 15 * time.Minute,
	})
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			s.servePost(w, r, transport)
			return
		}
		transport.ServeHTTP(w, r)
	}))
}

func (s *server) links(ss *mcp.ServerSession) *clientLinks {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if links := s.clients[ss]; links != nil {
		return links
	}
	links := &clientLinks{links: make(map[string]*upstream)}
	s.clients[ss] = links
	s.watchers.Add(1)
	go func() {
		defer s.watchers.Done()
		_ = ss.Wait()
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
	s.mu.Unlock()
	for session := range s.protocol.Sessions() {
		_ = session.Close()
	}
	s.watchers.Wait()
}

// Main runs the generated proxy and returns its exit status.
func Main(args []string, files fs.FS, projects []Project) int {
	flags := flag.NewFlagSet("proxy MCP", flag.ContinueOnError)
	local := flags.Bool("pruebas-locales", false, "habilita el modo de pruebas sin OAuth")
	addr := flags.String("listen", "127.0.0.1:8080", "dirección loopback de escucha")
	dir := flags.String("dir", ".", "directorio de mcpman.yaml")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(code int, err error) int { fmt.Fprintln(os.Stderr, err); return code }
	if !*local || flags.NArg() != 0 {
		return fail(2, fmt.Errorf("MP001: se requiere -pruebas-locales para ejecutar el proxy sin OAuth"))
	}
	host, port, err := net.SplitHostPort(*addr)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || !generate.IsLoopback(host) {
		return fail(2, fmt.Errorf("MP001: -listen requiere una dirección IP loopback con puerto"))
	}
	endpoints, err := generate.Endpoints(*dir)
	if err != nil {
		return fail(2, err)
	}
	if err := verify(files, projects); err != nil {
		return fail(1, err)
	}
	s, err := newServer(projects, endpoints)
	if err != nil {
		return fail(1, err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return fail(1, fmt.Errorf("no se pudo abrir el listener: %w", err))
	}
	slog.Info("proxy MCP en modo de pruebas", "dirección", listener.Addr().String(), "ruta", "/mcp")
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
