package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const testResource = "https://public.example/proxy/mcp"

type testIssuer struct {
	url      string
	key      *rsa.PrivateKey
	client   *http.Client
	revoked  atomic.Bool
	inactive atomic.Bool
}

func oauthIssuer(t *testing.T, listener bool) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &testIssuer{key: key, url: "https://issuer.example"}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jwks":
			if r.Header.Get("Authorization") != "" {
				t.Error("JWKS recibió una credencial")
			}
			keys := []map[string]string{}
			if !i.revoked.Load() {
				keys = append(keys, map[string]string{
					"kid": "test", "kty": "RSA", "use": "sig", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
		case "/introspect":
			id, secret, ok := r.BasicAuth()
			if !ok || id != "proxy" || secret != "clave-de-prueba" || r.FormValue("token_type_hint") != "access_token" {
				t.Error("introspección sin autenticación o sin tipo de token")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"active":     r.FormValue("token") == "another" || r.FormValue("token") == "opaque" && !i.inactive.Load(),
				"token_type": "Bearer", "iss": i.url, "aud": testResource,
				"sub": "alice", "tenant": "north", "scope": "tools", "exp": time.Now().Add(time.Hour).Unix(),
			})
		default:
			http.NotFound(w, r)
		}
	})
	if listener {
		server := oauthTLSServer(t, handler)
		i.url = server.URL
		i.client = restrictedHTTP(server.Client().Transport)
	} else {
		i.client = restrictedHTTP(inProcess(handler))
	}
	return i
}

func oauthTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listener HTTPS loopback: %v", err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func (i *testIssuer) mount(t *testing.T) *oauthMount {
	t.Helper()
	oauth, err := buildOAuth(oauthConfig{
		Resource: testResource, AuthorizationServers: []string{i.url}, Scopes: []string{"tools"},
		RequireTenant: true, VerifyToken: jwtVerifier(i.client, i.url, i.url+"/jwks", []string{"RS256"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return oauth
}

func (i *testIssuer) claims() tokenClaims {
	return tokenClaims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer: i.url, Subject: "alice", Audience: jwt.ClaimStrings{testResource},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}, Tenant: "north", Scope: "tools"}
}

func (i *testIssuer) sign(t *testing.T, claims tokenClaims, typ string, alg jwt.SigningMethod, key any) string {
	t.Helper()
	token := jwt.NewWithClaims(alg, claims)
	token.Header["typ"], token.Header["kid"] = typ, "test"
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestOAuthMetadataAndValidation(t *testing.T) {
	i := oauthIssuer(t, false)
	s, err := newServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.oauth = i.mount(t)
	h := s.handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, metadataRoot+"/proxy/mcp", nil))
	var metadata oauthex.ProtectedResourceMetadata
	if err := json.Unmarshal(w.Body.Bytes(), &metadata); err != nil || w.Code != 200 ||
		metadata.Resource != testResource || !slices.Equal(metadata.AuthorizationServers, []string{i.url}) ||
		!slices.Equal(metadata.BearerMethodsSupported, []string{"header"}) || !slices.Equal(metadata.ScopesSupported, []string{"tools"}) {
		t.Fatalf("metadatos inesperados: %d %+v (%v)", w.Code, metadata, err)
	}

	check := func(t *testing.T, values []string, status int, reason string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, testResource, nil)
		r.Header["Authorization"] = values
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if status == http.StatusBadRequest {
			if w.Code != status || w.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("respuesta a cabecera malformada: %d", w.Code)
			}
			return
		}
		challenges, err := oauthex.ParseWWWAuthenticate(w.Header().Values("WWW-Authenticate"))
		if err != nil || w.Code != status || len(challenges) != 1 ||
			challenges[0].Params["scope"] != "tools" || challenges[0].Params["error"] != reason ||
			challenges[0].Params["resource_metadata"] != "https://public.example"+metadataRoot+"/proxy/mcp" {
			t.Fatalf("respuesta OAuth inesperada: %d %v (%v)", w.Code, challenges, err)
		}
	}
	check(t, nil, 401, "")
	check(t, []string{"Basic abcd"}, 401, "")
	for _, headers := range [][]string{{"Bearer"}, {"Bearer\ttoken"}, {"Bearer one, Bearer two"}, {"Bearer one", "Bearer two"}} {
		check(t, headers, 400, "")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*tokenClaims)
	}{
		{"emisor", func(c *tokenClaims) { c.Issuer += "/other" }},
		{"audiencia", func(c *tokenClaims) { c.Audience[0] += "/" }},
		{"varias audiencias", func(c *tokenClaims) { c.Audience = append(c.Audience, "https://other.example") }},
		{"expirado", func(c *tokenClaims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour)) }},
		{"sin expiración", func(c *tokenClaims) { c.ExpiresAt = nil }},
		{"futuro", func(c *tokenClaims) { c.NotBefore = jwt.NewNumericDate(time.Now().Add(time.Minute)) }},
		{"sin actor", func(c *tokenClaims) { c.Subject = "" }},
		{"sin tenant", func(c *tokenClaims) { c.Tenant = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := i.claims()
			tc.mutate(&c)
			check(t, []string{"Bearer " + i.sign(t, c, "at+jwt", jwt.SigningMethodRS256, i.key)}, 401, "invalid_token")
		})
	}
	c := i.claims()
	check(t, []string{"Bearer " + i.sign(t, c, "at+jwt", jwt.SigningMethodRS384, i.key)}, 401, "invalid_token")
	check(t, []string{"Bearer " + i.sign(t, c, "JWT", jwt.SigningMethodRS256, i.key)}, 401, "invalid_token")
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	check(t, []string{"Bearer " + i.sign(t, c, "at+jwt", jwt.SigningMethodRS256, otherKey)}, 401, "invalid_token")
	c.Scope = "read"
	check(t, []string{"Bearer " + i.sign(t, c, "at+jwt", jwt.SigningMethodRS256, i.key)}, 403, "insufficient_scope")
}

func TestOAuthSessionsAndForwarding(t *testing.T) {
	t.Run("en memoria", func(t *testing.T) { oauthSessions(t, false) })
	t.Run("HTTPS local", func(t *testing.T) {
		if testing.Short() {
			t.Skip("requiere puertos loopback para JWKS y dos proyectos HTTPS")
		}
		oauthSessions(t, true)
	})
}

func oauthSessions(t *testing.T, listener bool) {
	i := oauthIssuer(t, listener)
	verifier := i.mount(t)
	makeToken := func(actor, tenant, id string) string {
		c := i.claims()
		c.Subject, c.Tenant, c.ID = actor, tenant, id
		return i.sign(t, c, "at+jwt", jwt.SigningMethodRS256, i.key)
	}
	alice, bob := makeToken("alice", "north", "1"), makeToken("bob", "north", "2")
	south, renewal := makeToken("alice", "south", "3"), makeToken("alice", "north", "4")
	bobRenewal := makeToken("bob", "north", "5")
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	a, b := testUpstream("alpha"), testUpstream("beta")
	var redirect atomic.Bool
	var outside atomic.Int32
	outsideHandler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { outside.Add(1) })
	outsideURL := "https://outside.example"
	if listener {
		server := oauthTLSServer(t, outsideHandler)
		outsideURL = server.URL
	}
	type handshake struct {
		initialize, initialized atomic.Int32
	}
	handshakes := map[string]*handshake{"alpha": {}, "beta": {}}
	var expected atomic.Value
	expected.Store("")
	var visits atomic.Int32
	endpoints := map[string]string{}
	transports := map[string]http.RoundTripper{}
	for prefix, f := range map[string]*fixture{"alpha": a, "beta": b} {
		handler := verifier.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Private") != "" || r.Header.Get(requestHeader) != "" {
				t.Error("cabecera del cliente reenviada")
			}
			cred := requestCredential(r)

			if prefix == "beta" && redirect.Load() {
				http.Redirect(w, r, outsideURL, http.StatusTemporaryRedirect)
				return
			}
			if r.Method == http.MethodPost {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				setBody(r, body)
				msg, _ := jsonrpc.DecodeMessage(body)
				call, ok := msg.(*jsonrpc.Request)
				if !ok {
					t.Error("mensaje upstream inesperado")
					http.Error(w, "mensaje inesperado", http.StatusBadRequest)
					return
				}
				switch call.Method {
				case "initialize":
					handshakes[prefix].initialize.Add(1)
				case "notifications/initialized":
					handshakes[prefix].initialized.Add(1)
				}
				if call.Method == "tools/call" && prefix == "alpha" && cred.principal.actor == "bob" {
					w.Header().Set("WWW-Authenticate", "Bearer realm=privado")
					http.Error(w, "detalle privado", http.StatusForbidden)
					return
				}
			}
			f.handler.ServeHTTP(w, r)
		}))
		checked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			visits.Add(1)
			if !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer " + expected.Load().(string)}) {
				t.Errorf("%s: bearer inesperado en %s", prefix, r.Method)
			}
			handler.ServeHTTP(w, r)
		})
		if listener {
			upstream := oauthTLSServer(t, checked)
			endpoints[prefix] = upstream.URL + "/mcp"
			transports[prefix] = upstream.Client().Transport
		} else {
			endpoints[prefix] = "https://" + prefix + ".example/mcp"
			transports[prefix] = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == outsideURL {
					return inProcess(outsideHandler).RoundTrip(r)
				}
				return inProcess(checked).RoundTrip(r)
			})
		}
	}

	s, err := newServer([]Project{project("alpha"), project("beta")}, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.oauth = i.mount(t)
	for prefix, transport := range transports {
		s.byPrefix[prefix].transport = transport
	}
	h := s.handler()
	clientFor := func(token *string) *mcp.ClientSession {
		return connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer "+*token)
			r.Header.Set("X-Private", "cabecera-privada")
			return inProcess(h).RoundTrip(r)
		})})
	}
	token := alice
	expected.Store(alice)
	first := clientFor(&token)
	id := first.ID()
	listTools := func(client *mcp.ClientSession) {
		t.Helper()
		list, err := client.ListTools(t.Context(), nil)
		if err != nil || len(list.Tools) != 2 {
			t.Fatalf("listado OAuth: %v, %v", list, err)
		}
	}
	checkHandshakes := func(count int32) {
		t.Helper()
		for prefix, counts := range handshakes {
			if counts.initialize.Load() != count || counts.initialized.Load() != count {
				t.Fatalf("%s: initialize=%d initialized=%d, se esperaban %d de cada uno",
					prefix, counts.initialize.Load(), counts.initialized.Load(), count)
			}
		}
	}
	listTools(first)
	checkHandshakes(1)
	before := visits.Load()
	for _, token := range []string{bob, south} {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
			r := httptest.NewRequest(method, testResource, strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Mcp-Session-Id", id)
			r.Header.Set("Accept", "application/json, text/event-stream")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("sesión compartida en %s: %d", method, w.Code)
			}
		}
	}
	if visits.Load() != before {
		t.Fatal("una petición de otro principal alcanzó un proyecto")
	}
	token = renewal
	expected.Store(renewal)
	listTools(first)
	if first.ID() != id {
		t.Fatal("la renovación cambió el ID de sesión")
	}
	checkHandshakes(2)
	listTools(first)
	checkHandshakes(2)
	if _, err := first.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo", Arguments: map[string]string{"dato": "argumento-privado"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.CallTool(t.Context(), &mcp.CallToolParams{Name: "outside__echo"}); err == nil {
		t.Fatal("operación fuera del manifiesto aceptada")
	}
	redirect.Store(true)
	if _, err := first.CallTool(t.Context(), &mcp.CallToolParams{Name: "beta__echo"}); err == nil || outside.Load() != 0 {
		t.Fatal("redirección aceptada o destino externo contactado")
	}
	redirect.Store(false)
	i.revoked.Store(true)
	if w := oauthList(h, id, renewal); w.Code != http.StatusUnauthorized {
		t.Fatalf("listado tras retirar la clave: HTTP %d", w.Code)
	}
	i.revoked.Store(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	s.watchers.Wait()
	expected.Store(bob)
	otherToken := bob
	other := clientFor(&otherToken)
	listTools(other)
	checkHandshakes(3)
	_, err = other.CallTool(t.Context(), &mcp.CallToolParams{Name: "alpha__echo"})
	var wire *jsonrpc.Error
	if !errors.As(err, &wire) || wire.Code != -32003 || strings.Contains(err.Error(), "privado") {
		t.Fatalf("denegación del proyecto: %v", err)
	}
	deletesA, deletesB := a.deletes.Load(), b.deletes.Load()
	otherToken = bobRenewal
	expected.Store(bobRenewal)
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	s.watchers.Wait()
	if a.deletes.Load() != deletesA+1 || b.deletes.Load() != deletesB+1 {
		t.Fatal("el cierre con el token renovado debe alcanzar ambos proyectos")
	}
	checkHandshakes(3)
	s.close()
	content := logs.String()
	for _, secret := range []string{alice, bob, renewal, bobRenewal, first.ID(), "Authorization", "cabecera-privada", "argumento-privado", "detalle privado", outsideURL} {
		if strings.Contains(content, secret) {
			t.Fatal("los logs contienen datos privados")
		}
	}
	for _, field := range []string{"proyecto=alpha", "método=tools/call", "duración=", "correlación=", "resultado=denegado"} {
		if !strings.Contains(content, field) {
			t.Fatalf("falta un campo de auditoría: %s", field)
		}
	}
}

func TestOAuthStreamExpiresWithItsToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := newServer(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		expires := time.Now().Add(500 * time.Millisecond)
		s.oauth, err = buildOAuth(oauthConfig{
			Resource: testResource, AuthorizationServers: []string{"https://issuer.example"},
			VerifyToken: func(_ context.Context, token, resource string) (verifiedToken, error) {
				claims := verifiedToken{
					Issuer: "https://issuer.example", Actor: "alice", Audiences: []string{resource},
					Expiration: expires,
				}
				if token == "renewed" {
					claims.Expiration = expires.Add(time.Hour)
				}
				return claims, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		h := s.handler()
		client := connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("Authorization", "Bearer original")
			if r.Method == http.MethodDelete {
				r.Header.Set("Authorization", "Bearer renewed")
			}
			return inProcess(h).RoundTrip(r)
		})})
		ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, testResource, nil)
		r.Header.Set("Authorization", "Bearer original")
		r.Header.Set("Mcp-Session-Id", client.ID())
		r.Header.Set("Mcp-Protocol-Version", protocolVersion)
		r.Header.Set("Accept", "text/event-stream")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if ctx.Err() != nil || time.Now().Before(expires) || w.Code != http.StatusOK ||
			w.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatalf("duración o respuesta del stream inesperada: HTTP %d, contexto %v", w.Code, ctx.Err())
		}
		if w := oauthList(h, client.ID(), "original"); w.Code != http.StatusUnauthorized {
			t.Fatalf("listado con token expirado: HTTP %d", w.Code)
		}
		if w := oauthList(h, client.ID(), "renewed"); w.Code != http.StatusOK {
			t.Fatalf("listado con token renovado: HTTP %d", w.Code)
		}
	})
}

func TestOAuthIntrospectionRevocation(t *testing.T) {
	i := oauthIssuer(t, false)
	s, err := newServer([]Project{project("alpha"), project("beta")},
		map[string]string{"alpha": "https://alpha.example/mcp", "beta": "https://beta.example/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	s.oauth, err = buildOAuth(oauthConfig{
		Resource: testResource, AuthorizationServers: []string{i.url}, Scopes: []string{"tools"},
		RequireTenant: true, VerifyToken: introspectionVerifier(i.client, i.url+"/introspect", "proxy", "clave-de-prueba"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var visits atomic.Int32
	for _, prefix := range []string{"alpha", "beta"} {
		f := testUpstream(prefix)
		s.byPrefix[prefix].transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			visits.Add(1)
			return inProcess(f.handler).RoundTrip(r)
		})
	}
	h := s.handler()
	client := connect(t, testResource, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Authorization", "Bearer opaque")
		return inProcess(h).RoundTrip(r)
	})})
	first, err := client.ListTools(t.Context(), nil)
	if err != nil || len(first.Tools) != 2 {
		t.Fatalf("listado antes de revocar: %v, %v", first, err)
	}
	before := visits.Load()
	i.inactive.Store(true)
	listStatus := oauthList(h, client.ID(), "opaque").Code
	if listStatus != http.StatusUnauthorized || visits.Load() != before {
		t.Fatalf("listado con token revocado: HTTP %d, %d consultas a proyectos", listStatus, visits.Load()-before)
	}
	if w := oauthList(h, client.ID(), "another"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "beta__echo") {
		t.Fatalf("listado con otro token activo del mismo principal: HTTP %d", w.Code)
	}
}

func oauthList(h http.Handler, session, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, testResource, strings.NewReader(
		`{"jsonrpc":"2.0","id":42,"method":"tools/list"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Mcp-Session-Id", session)
	r.Header.Set("Mcp-Protocol-Version", protocolVersion)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func clearOAuthEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"RESOURCE", "ISSUER", "JWKS_URL", "ALGORITHMS", "SCOPES",
		"INTROSPECTION_URL", "CLIENT_ID", "CLIENT_SECRET", "REQUIRE_TENANT"} {
		t.Setenv("MCPMAN_OAUTH_"+name, "")
	}
}

func TestOAuthStartupValidation(t *testing.T) {
	clearOAuthEnv(t)
	dir := t.TempDir()
	manifest := []byte("version: 1\nprojects:\n  - prefix: alpha\n    path: ../alpha\n    url: ${ALPHA_MCP_URL}\n")
	if err := os.WriteFile(filepath.Join(dir, "mcpman.yaml"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALPHA_MCP_URL", "https://alpha.example/mcp")
	args := []string{"-dir", dir, "-listen", "127.0.0.1:0"}
	assertConfigError := func(args []string) {
		t.Helper()
		// A configuration error must return before it even reads the embedded lock.
		if status := Main(args, nil, nil); status != 2 {
			t.Fatalf("salida de configuración: %d", status)
		}
	}
	assertConfigError(args)
	t.Setenv("MCPMAN_OAUTH_RESOURCE", testResource)
	t.Setenv("MCPMAN_OAUTH_ISSUER", "https://issuer.example")
	t.Setenv("MCPMAN_OAUTH_JWKS_URL", "https://issuer.example/jwks")
	t.Setenv("MCPMAN_OAUTH_ALGORITHMS", "HS256")
	assertConfigError(append(args, "-pruebas-locales"))
	t.Setenv("MCPMAN_OAUTH_ALGORITHMS", "RS256")
	cfg, err := oauthFromEnv()
	if err != nil || cfg == nil {
		t.Fatalf("configuración JWKS rechazada: %v", err)
	}
	if _, err := buildOAuth(*cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALPHA_MCP_URL", "http://127.0.0.1:1234/mcp")
	assertConfigError(args)
	t.Setenv("MCPMAN_OAUTH_RESOURCE", "https://public.example:0/mcp")
	assertConfigError(append(args, "-pruebas-locales"))
}
