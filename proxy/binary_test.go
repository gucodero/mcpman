package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gucodero/mcpman/internal/generate"
)

func fixedProxy(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if err := generate.Init(t.Context(), dir, "example.com/proxy"); err != nil {
		t.Fatal(err)
	}
	file := func(name, data string) {
		target := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// Go on macOS uses the system keychain by default. Install the test root
	// only in this fixture binary, without modifying system trust.
	file("cmd/mcp/test_trust.go", `package main
import (
	"crypto/x509"
	"os"
)
func init() {
	path := os.Getenv("MCPMAN_TEST_ROOT")
	if path == "" {
		return
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		panic("certificado de prueba inválido")
	}
	x509.SetFallbackRoots(roots)
}
`)
	file("app/go.mod", `module example.com/app
go 1.26.0
require github.com/gucodero/netman v0.13.0
replace github.com/gucodero/netman => ./netman
`)
	file("app/cmd/mcp/main.go", "package main\nfunc main(){}\n")
	file("app/netman/go.mod", "module github.com/gucodero/netman\ngo 1.26.0\n")
	operations := make([]map[string]any, 0, 4)
	for _, op := range project("alpha").Operations {
		item := map[string]any{"kind": op.Kind, "id": op.ID}
		if op.Name != "" {
			item["name"] = op.Name
		}
		if op.URI != "" {
			item["uri"], item["mime"] = op.URI, "text/plain"
		}
		if op.Kind == "tool" {
			item["inputSchema"] = map[string]string{"type": "object"}
		}
		if op.Kind == "resource_template" {
			item["arguments"] = []map[string]any{{"name": "id", "required": true}}
		}
		operations = append(operations, item)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "module": "example.com/app", "package": "example.com/app/cmd/mcp", "mount": "/mcp", "operations": operations})
	if err != nil {
		t.Fatal(err)
	}
	file("app/netman/cmd/netman/main.go", fmt.Sprintf("package main\nimport \"fmt\"\nfunc main(){fmt.Print(%q)}\n", data))
	file("mcpman.yaml", `version: 1
projects:
  - prefix: beta
    path: app
    url: ${BETA_MCP_URL}
  - prefix: alpha
    path: app
    url: ${ALPHA_MCP_URL}
`)
	t.Setenv("GOWORK", "off")
	goCommand := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
	}
	goCommand("mod", "edit", "-replace=github.com/gucodero/mcpman="+root)
	var output bytes.Buffer
	if err := generate.Build(t.Context(), dir, false, &output); err != nil {
		t.Fatalf("mcpman build: %v\n%s", err, &output)
	}
	if err := generate.Run(t.Context(), dir, true, false, &output); err != nil {
		t.Fatalf("mcpman generate -check: %v\n%s", err, &output)
	}
	goCommand("build", "./cmd/mcp")
	return dir, filepath.Join(dir, "mcp")
}

func localServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listener TCP loopback: %v", err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func TestGeneratedBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go module and uses loopback listeners")
	}
	clearOAuthEnv(t)
	t.Setenv("MCPMAN_TEST_ROOT", "")
	dir, binary := fixedProxy(t)
	for _, bad := range [][]string{nil, {"-pruebas-locales", "-listen", "0.0.0.0:0"}, {"-pruebas-locales"}} {
		cmd := exec.CommandContext(t.Context(), binary, bad...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "ALPHA_MCP_URL=", "BETA_MCP_URL=")
		out, err := cmd.CombinedOutput()
		if failure, ok := err.(*exec.ExitError); !ok || failure.ExitCode() != 2 || !bytes.Contains(out, []byte("MP001")) {
			t.Fatalf("validación previa a la escucha %v: %v, %s", bad, err, out)
		}
	}
	t.Run("StreamableHTTP", func(t *testing.T) {
		alpha, beta := testUpstream("alpha"), testUpstream("beta")
		a, b := localServer(t, alpha.handler), localServer(t, beta.handler)
		base, stop := startGenerated(t, dir, binary, []string{"ALPHA_MCP_URL=" + a.URL, "BETA_MCP_URL=" + b.URL}, "-pruebas-locales")
		assertDispatch(t, connect(t, base+"/mcp", nil))
		stop()
		if alpha.deletes.Load() != 1 || beta.deletes.Load() != 1 {
			t.Fatalf("cierre de sesiones upstream: %d, %d", alpha.deletes.Load(), beta.deletes.Load())
		}
	})
	t.Run("OAuth", func(t *testing.T) {
		i := oauthIssuer(t, true)
		token := i.sign(t, i.claims(), "at+jwt", jwt.SigningMethodRS256, i.key)
		alpha, beta := testUpstream("alpha"), testUpstream("beta")
		verifier := i.mount(t)
		a := oauthTLSServer(t, verifier.protect(alpha.handler))
		b := oauthTLSServer(t, verifier.protect(beta.handler))
		root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.Certificate().Raw})
		rootFile := filepath.Join(dir, "test-root.pem")
		if err := os.WriteFile(rootFile, root, 0600); err != nil {
			t.Fatal(err)
		}
		base, stop := startGenerated(t, dir, binary, []string{
			"GODEBUG=x509usefallbackroots=1", "MCPMAN_TEST_ROOT=" + rootFile,
			"ALPHA_MCP_URL=" + a.URL + "/mcp", "BETA_MCP_URL=" + b.URL + "/mcp",
			"MCPMAN_OAUTH_RESOURCE=" + testResource, "MCPMAN_OAUTH_ISSUER=" + i.url,
			"MCPMAN_OAUTH_JWKS_URL=" + i.url + "/jwks", "MCPMAN_OAUTH_ALGORITHMS=RS256",
			"MCPMAN_OAUTH_SCOPES=tools", "MCPMAN_OAUTH_REQUIRE_TENANT=true",
		})
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Get(base + "/proxy/mcp")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), metadataRoot+"/proxy/mcp") {
			t.Fatalf("desafío OAuth del binario: HTTP %d", resp.StatusCode)
		}
		client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+token)
			return http.DefaultTransport.RoundTrip(r)
		})
		cs := connect(t, base+"/proxy/mcp", client)
		tools, err := cs.ListTools(t.Context(), nil)
		if err != nil || len(tools.Tools) != 2 {
			t.Fatalf("listado OAuth del binario: %v, %v", tools, err)
		}
		stop()
	})
}

func startGenerated(t *testing.T, dir, binary string, env []string, args ...string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, binary, append(args, "-listen", "127.0.0.1:0")...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	endpoint := make(chan string, 1)
	go func() {
		defer close(endpoint)
		scan := bufio.NewScanner(stderr)
		for scan.Scan() {
			if _, after, ok := strings.Cut(scan.Text(), "dirección="); ok {
				addr, _, _ := strings.Cut(after, " ")
				endpoint <- "http://" + addr
			}
		}
	}()
	select {
	case base := <-endpoint:
		if base == "" {
			t.Fatal("el binario terminó antes de abrir el listener")
		}
		return base, func() {
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("apagado del proxy: %v", err)
			}
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return "", nil
	}
}
