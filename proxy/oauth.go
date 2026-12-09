package proxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const metadataRoot = "/.well-known/oauth-protected-resource"

var bearerHeader = regexp.MustCompile(`^(?i:Bearer) +[a-zA-Z0-9._~+/-]+=*$`)
var oauthScope = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

type oauthConfig struct {
	Resource             string
	AuthorizationServers []string
	Scopes               []string
	RequireTenant        bool
	VerifyToken          tokenVerifier
}

type tokenVerifier func(context.Context, string, string) (verifiedToken, error)

type verifiedToken struct {
	Issuer, Actor, Tenant string
	Audiences, Scopes     []string
	Expiration, NotBefore time.Time
}

type credential struct {
	token     string
	principal principal
	digest    [sha256.Size]byte
	expires   time.Time
}

type principal struct {
	issuer, actor, tenant string
}

type credentialKey struct{}

type oauthMount struct {
	requireBearer func(http.Handler) http.Handler
	path          string
	metadataURL   *url.URL
	metadata      http.Handler
}

func httpsURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") || u.String() != raw {
		return nil
	}
	if !strings.HasPrefix(u.Host, "[") && strings.Count(u.Host, ":") > 1 || strings.HasSuffix(u.Host, ":") {
		return nil
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return nil
		}
	}
	return u
}

func buildOAuth(cfg oauthConfig) (*oauthMount, error) {
	resource := httpsURL(cfg.Resource)
	if resource == nil || resource.Path == "" || resource.Path == "/" || path.Clean(resource.Path) != resource.Path ||
		resource.RawPath != "" || strings.Contains(resource.Path, "%") ||
		resource.Path == metadataRoot || strings.HasPrefix(resource.Path, metadataRoot+"/") {
		return nil, fmt.Errorf("MP001: OAuth Resource requiere una URL HTTPS canónica con ruta de montaje")
	}
	if cfg.VerifyToken == nil || len(cfg.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("MP001: OAuth requiere emisor y verificador")
	}
	cfg.AuthorizationServers = slices.Clone(cfg.AuthorizationServers)
	cfg.Scopes = slices.Clone(cfg.Scopes)
	for _, issuer := range cfg.AuthorizationServers {
		if httpsURL(issuer) == nil {
			return nil, fmt.Errorf("MP001: OAuth requiere emisores HTTPS")
		}
	}
	for _, scope := range cfg.Scopes {
		if !oauthScope.MatchString(scope) {
			return nil, fmt.Errorf("MP001: scope OAuth inválido")
		}
	}
	metadataURL := *resource
	metadataURL.Path = metadataRoot + resource.Path
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		claims, err := cfg.VerifyToken(ctx, token, cfg.Resource)
		now := time.Now()
		if err != nil || !slices.Contains(cfg.AuthorizationServers, claims.Issuer) ||
			len(claims.Audiences) != 1 || claims.Audiences[0] != cfg.Resource ||
			strings.TrimSpace(claims.Actor) == "" || cfg.RequireTenant && strings.TrimSpace(claims.Tenant) == "" ||
			!now.Before(claims.Expiration) || now.Before(claims.NotBefore) {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			UserID: claims.Actor, Scopes: claims.Scopes, Expiration: claims.Expiration,
			Extra: map[string]any{"principal": principal{issuer: claims.Issuer, actor: claims.Actor, tenant: claims.Tenant}},
		}, nil
	}
	return &oauthMount{requireBearer: auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL.String(), Scopes: cfg.Scopes,
	}), path: resource.Path, metadataURL: &metadataURL,
		metadata: auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource: cfg.Resource, AuthorizationServers: cfg.AuthorizationServers,
			ScopesSupported: cfg.Scopes, BearerMethodsSupported: []string{"header"},
		}),
	}, nil
}

func (o *oauthMount) protect(next http.Handler) http.Handler {
	protected := o.requireBearer(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if malformedBearer(r.Header.Values("Authorization")) {
			http.Error(w, "cabecera Authorization inválida", http.StatusBadRequest)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func malformedBearer(values []string) bool {
	if len(values) != 1 {
		return len(values) > 1
	}
	value := strings.Trim(values[0], " \t")
	fields := strings.FieldsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == ',' })
	return len(fields) != 0 && strings.EqualFold(fields[0], "Bearer") && !bearerHeader.MatchString(value)
}

func requestCredential(r *http.Request) credential {
	info := auth.TokenInfoFromContext(r.Context())
	token := strings.Fields(r.Header.Get("Authorization"))[1]
	return credential{
		token: token, expires: info.Expiration, digest: sha256.Sum256([]byte(token)),
		principal: info.Extra["principal"].(principal),
	}
}
