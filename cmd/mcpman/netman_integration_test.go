package main

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gucodero/mcpman/internal/goprocess"
	"github.com/gucodero/mcpman/internal/mcptest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const integrationResource = "https://proxy.example.test/mcp"

func TestNetmanIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("descarga netman v0.13.1, compila binarios y abre puertos locales")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	t.Cleanup(cancel)
	t.Setenv("GOWORK", "off")
	t.Setenv("NETMAN_LISTENER_FD", "")
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	proxyDir := filepath.Join(dir, "proxy")
	prefixes := []string{"almacen", "pedidos"}
	for _, prefix := range prefixes {
		project := filepath.Join(dir, prefix)
		goIntegration(t, ctx, dir, "run", "github.com/gucodero/netman/cmd/netman@v0.13.1", "init", "-dir", project, "example.test/"+prefix)
		goIntegration(t, ctx, project, "mod", "edit", "-require=github.com/gucodero/netman@v0.13.1")
		for _, file := range []string{"mcp.go", "compose_test.go"} {
			write(t, filepath.Join(project, "cmd/mcp", file), string(read(t, filepath.Join("testdata/netman", file))))
		}
		write(t, filepath.Join(project, "internal/hello/api/extra_mcp.go"), string(read(t, "testdata/netman/extra_mcp.go")))
		goIntegration(t, ctx, project, "mod", "tidy")
		goIntegration(t, ctx, project, "generate", "./cmd/mcp")
		goIntegration(t, ctx, project, "test", "-count=1", "./cmd/mcp")
		goIntegration(t, ctx, project, "build", "-o", "upstream", "./cmd/mcp")
		if got := goIntegration(t, ctx, project, "list", "-m", "github.com/gucodero/netman"); got != "github.com/gucodero/netman v0.13.1" {
			t.Fatalf("%s: dependencia netman = %q", prefix, got)
		}
	}

	if err := os.Mkdir(proxyDir, 0755); err != nil {
		t.Fatal(err)
	}
	runWantContext(t, ctx, dir, 0, "", "init", "-dir", proxyDir, "example.test/proxy")
	goIntegration(t, ctx, proxyDir, "mod", "edit", "-replace=github.com/gucodero/mcpman="+root)
	write(t, filepath.Join(proxyDir, "cmd/mcp/test_trust.go"), string(read(t, "testdata/netman/trust.go")))
	write(t, filepath.Join(proxyDir, "mcpman.yaml"), `version: 1
projects:
  - prefix: almacen
    path: ../almacen
    url: ${TEST_ALMACEN_URL}
  - prefix: pedidos
    path: ../pedidos
    url: ${TEST_PEDIDOS_URL}
`)
	runWantContext(t, ctx, proxyDir, 0, "", "build")

	key := mcptest.NewRSAKey(t)
	issuer := mcptest.StartTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jwks" {
			http.NotFound(w, r)
			return
		}
		mcptest.ServeJWKS(t, w, r, key, "integration", false)
	}))
	publicKey, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		"TEST_ISSUER=" + issuer.URL,
		"TEST_RESOURCE=" + integrationResource,
		"TEST_PUBLIC_KEY=" + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicKey})),
	}
	endpoints := make(map[string]string)
	stops := make(map[string]func())
	for _, prefix := range prefixes {
		deniedActor := "ana"
		if prefix == "pedidos" {
			deniedActor = "bruno"
		}
		project := filepath.Join(dir, prefix)
		endpoints[prefix], stops[prefix] = startIntegration(t, ctx, project, "upstream", "netman: listening", "addr=",
			append(slices.Clone(env), "TEST_PROJECT="+prefix, "TEST_DENIED_ACTOR="+deniedActor))
	}
	endpoint, _ := startIntegration(t, ctx, proxyDir, "mcp", "proxy MCP en escucha", "dirección=", []string{
		"TEST_ALMACEN_URL=" + endpoints["almacen"], "TEST_PEDIDOS_URL=" + endpoints["pedidos"],
		"GODEBUG=x509usefallbackroots=1",
		"TEST_ISSUER_CERT=" + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.Certificate().Raw})),
		"MCPMAN_OAUTH_RESOURCE=" + integrationResource,
		"MCPMAN_OAUTH_ISSUER=" + issuer.URL,
		"MCPMAN_OAUTH_JWKS_URL=" + issuer.URL + "/jwks",
		"MCPMAN_OAUTH_ALGORITHMS=RS256",
		"MCPMAN_OAUTH_SCOPES=tools",
		"MCPMAN_OAUTH_REQUIRE_TENANT=false",
		"MCPMAN_OAUTH_INTROSPECTION_URL=", "MCPMAN_OAUTH_CLIENT_ID=", "MCPMAN_OAUTH_CLIENT_SECRET=",
	}, "-pruebas-locales", "-listen", "127.0.0.1:0")

	assertIntegrationOAuth(t, ctx, endpoint, issuer.URL)

	anaToken := integrationToken(t, key, issuer.URL, "ana")
	ana := integrationConnect(t, ctx, endpoint, anaToken)
	bruno := integrationConnect(t, ctx, endpoint, integrationToken(t, key, issuer.URL, "bruno"))
	assertIntegrationTools(t, ctx, ana, "almacen__hello_greet", "pedidos__extra_read", "pedidos__hello_greet")
	assertIntegrationTools(t, ctx, bruno, "almacen__extra_read", "almacen__hello_greet", "pedidos__hello_greet")
	assertIntegrationDiscovery(t, ctx, ana, prefixes...)
	assertIntegrationDiscovery(t, ctx, bruno, prefixes...)
	greet := map[string]any{"path": map[string]string{"name": "Mundo"}}
	extra := map[string]string{"name": "Mundo"}
	assertIntegrationTool(t, ctx, ana, "pedidos__hello_greet", greet, map[string]any{"message": "Hello, Mundo!"})
	assertIntegrationTool(t, ctx, bruno, "almacen__hello_greet", greet, map[string]any{"message": "Hello, Mundo!"})
	assertIntegrationTool(t, ctx, ana, "pedidos__extra_read", extra, "pedidos:ana:Mundo")
	assertIntegrationTool(t, ctx, bruno, "almacen__extra_read", extra, "almacen:bruno:Mundo")
	assertIntegrationContent(t, ctx, ana, "pedidos", "ana")
	assertIntegrationContent(t, ctx, bruno, "almacen", "bruno")

	direct := integrationConnect(t, ctx, endpoints["almacen"], anaToken)
	_, directErr := direct.CallTool(ctx, &mcp.CallToolParams{Name: "extra_read", Arguments: extra})
	_, proxyErr := ana.CallTool(ctx, &mcp.CallToolParams{Name: "almacen__extra_read", Arguments: extra})
	var upstream, forwarded *jsonrpc.Error
	// Netman oculta el elemento denegado con el mismo error que uno desconocido.
	if !errors.As(directErr, &upstream) || upstream.Code != jsonrpc.CodeInvalidParams || upstream.Message != "item is unavailable" ||
		!errors.As(proxyErr, &forwarded) || forwarded.Code != upstream.Code ||
		forwarded.Message != `operación MCP no disponible en el proyecto "almacen"` {
		t.Fatalf("denegación de almacen: directa=%v, proxy=%v", directErr, proxyErr)
	}
	if err := direct.Close(); err != nil {
		t.Fatal(err)
	}

	stops["almacen"]()
	assertIntegrationTools(t, ctx, ana, "pedidos__extra_read", "pedidos__hello_greet")
	assertIntegrationDiscovery(t, ctx, ana, "pedidos")
	assertIntegrationTool(t, ctx, ana, "pedidos__hello_greet", greet, map[string]any{"message": "Hello, Mundo!"})
	assertIntegrationTool(t, ctx, ana, "pedidos__extra_read", extra, "pedidos:ana:Mundo")
	assertIntegrationContent(t, ctx, ana, "pedidos", "ana")
}

func goIntegration(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	goprocess.Bind(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %v en %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func startIntegration(t *testing.T, ctx context.Context, dir, binary, ready, addressKey string, env []string, args ...string) (string, func()) {
	t.Helper()
	address, stop := mcptest.StartProcess(t, ctx, dir, filepath.Join(dir, binary),
		15*time.Second, 10*time.Second, mcptest.DetectAddress(ready, addressKey), env, args...)
	return "http://" + address + "/mcp", stop
}

func assertIntegrationOAuth(t *testing.T, ctx context.Context, endpoint, issuer string) {
	t.Helper()
	client := &http.Client{Timeout: 20 * time.Second}
	request := func(method, url string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	resp := request(http.MethodPost, endpoint)
	const metadataPath = "/.well-known/oauth-protected-resource/mcp"
	challenges, err := oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
	if err != nil || resp.StatusCode != http.StatusUnauthorized || len(challenges) != 1 ||
		challenges[0].Scheme != "bearer" ||
		challenges[0].Params["resource_metadata"] != "https://proxy.example.test"+metadataPath {
		t.Fatalf("desafío OAuth inesperado: %s, %v (%v)", resp.Status, challenges, err)
	}

	metadataResp := request(http.MethodGet, strings.TrimSuffix(endpoint, "/mcp")+metadataPath)
	var metadata oauthex.ProtectedResourceMetadata
	if err := json.NewDecoder(metadataResp.Body).Decode(&metadata); err != nil ||
		metadataResp.StatusCode != http.StatusOK || metadata.Resource != integrationResource ||
		!slices.Equal(metadata.AuthorizationServers, []string{issuer}) {
		t.Fatalf("metadatos OAuth inesperados: %s, %+v (%v)", metadataResp.Status, metadata, err)
	}
}

func integrationToken(t *testing.T, key *rsa.PrivateKey, issuer, actor string) string {
	t.Helper()
	return mcptest.Sign(t, jwt.MapClaims{
		"iss": issuer, "aud": integrationResource, "sub": actor, "scope": "tools",
		"exp": time.Now().Add(5 * time.Minute).Unix(),
	}, "at+jwt", "integration", jwt.SigningMethodRS256, key)
}

type integrationBearer string

func (token integrationBearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(req)
}

func integrationConnect(t *testing.T, ctx context.Context, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	return mcptest.Connect(t, ctx, endpoint,
		&http.Client{Transport: integrationBearer(token), Timeout: 20 * time.Second},
		"mcpman-netman-test", "2025-11-25")
}

func assertIntegrationTools(t *testing.T, ctx context.Context, session *mcp.ClientSession, want ...string) {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func assertIntegrationDiscovery(t *testing.T, ctx context.Context, session *mcp.ClientSession, prefixes ...string) {
	t.Helper()
	prompts, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := session.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != len(prefixes) || len(templates.ResourceTemplates) != len(prefixes) {
		t.Fatalf("descubrimiento para %v: prompts=%v, plantillas=%v", prefixes, prompts, templates)
	}
	for i, prefix := range prefixes {
		if got := prompts.Prompts[i].Name; got != prefix+"__extra_welcome" {
			t.Errorf("prompt de %s = %q", prefix, got)
		}
		if got := templates.ResourceTemplates[i].URITemplate; got != "mcpman+"+prefix+"+hello://demo/greetings/{name}?vista=corta" {
			t.Errorf("plantilla de %s = %q", prefix, got)
		}
	}
}

func assertIntegrationTool(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args, want any) {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || result.IsError {
		t.Fatalf("%s: %v, %v", name, result, err)
	}
	content, ok := result.StructuredContent.(map[string]any)
	if !ok || !reflect.DeepEqual(content["data"], want) {
		t.Fatalf("%s: structuredContent = %#v, data esperado = %#v", name, result.StructuredContent, want)
	}
}

func assertIntegrationContent(t *testing.T, ctx context.Context, session *mcp.ClientSession, prefix, actor string) {
	t.Helper()
	prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name: prefix + "__extra_welcome", Arguments: map[string]string{"name": "Mundo"},
	})
	if err != nil || len(prompt.Messages) != 1 {
		t.Fatalf("prompt de %s: %v, %v", prefix, prompt, err)
	}
	if text, ok := prompt.Messages[0].Content.(*mcp.TextContent); !ok || text.Text != prefix+":"+actor+":Mundo" {
		t.Fatalf("contenido del prompt de %s: %#v", prefix, prompt.Messages[0].Content)
	}

	uri := "mcpman+" + prefix + "+hello://demo/greetings/caf%C3%A9?vista=corta"
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil || len(resource.Contents) != 1 {
		t.Fatalf("lectura de %s: %v, %v", uri, resource, err)
	}
	if content := resource.Contents[0]; content.URI != uri || content.MIMEType != "text/plain" || content.Text != prefix+":"+actor+":café" {
		t.Fatalf("contenido del recurso de %s: %+v", prefix, content)
	}
}
