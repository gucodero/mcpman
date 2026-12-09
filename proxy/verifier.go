package proxy

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var invalidToken = errors.New("token OAuth inválido")

func oauthFromEnv() (*oauthConfig, error) {
	resource := os.Getenv("MCPMAN_OAUTH_RESOURCE")
	issuer := os.Getenv("MCPMAN_OAUTH_ISSUER")
	jwks := os.Getenv("MCPMAN_OAUTH_JWKS_URL")
	algorithms := strings.Fields(os.Getenv("MCPMAN_OAUTH_ALGORITHMS"))
	introspection := os.Getenv("MCPMAN_OAUTH_INTROSPECTION_URL")
	id := os.Getenv("MCPMAN_OAUTH_CLIENT_ID")
	secret := os.Getenv("MCPMAN_OAUTH_CLIENT_SECRET")
	scopes := os.Getenv("MCPMAN_OAUTH_SCOPES")
	tenant := os.Getenv("MCPMAN_OAUTH_REQUIRE_TENANT")
	if resource == "" && issuer == "" && jwks == "" && len(algorithms) == 0 &&
		introspection == "" && id == "" && secret == "" && scopes == "" && tenant == "" {
		return nil, nil
	}
	cfg := &oauthConfig{Resource: resource, AuthorizationServers: []string{issuer}, Scopes: strings.Fields(scopes)}
	if tenant != "" {
		var err error
		cfg.RequireTenant, err = strconv.ParseBool(tenant)
		if err != nil {
			return nil, fmt.Errorf("MP001: MCPMAN_OAUTH_REQUIRE_TENANT requiere un booleano")
		}
	}
	client := restrictedHTTP(newHTTPTransport())
	switch {
	case httpsURL(jwks) != nil && introspection == "" && id == "" && secret == "" && len(algorithms) != 0:
		for _, alg := range algorithms {
			if !slices.Contains([]string{"RS256", "RS384", "RS512"}, alg) {
				return nil, fmt.Errorf("MP001: MCPMAN_OAUTH_ALGORITHMS admite RS256, RS384 y RS512")
			}
		}
		cfg.VerifyToken = jwtVerifier(client, issuer, jwks, algorithms)
	case httpsURL(introspection) != nil && jwks == "" && len(algorithms) == 0 && id != "" && secret != "":
		cfg.VerifyToken = introspectionVerifier(client, introspection, id, secret)
	default:
		return nil, fmt.Errorf("MP001: configure JWKS HTTPS y algoritmos o introspección HTTPS con credenciales")
	}
	return cfg, nil
}

type tokenClaims struct {
	jwt.RegisteredClaims
	Tenant string `json:"tenant"`
	Scope  string `json:"scope"`
}

func (c tokenClaims) verified() verifiedToken {
	v := verifiedToken{Issuer: c.Issuer, Actor: c.Subject, Tenant: c.Tenant, Audiences: c.Audience, Scopes: strings.Fields(c.Scope)}
	if c.ExpiresAt != nil {
		v.Expiration = c.ExpiresAt.Time
	}
	if c.NotBefore != nil {
		v.NotBefore = c.NotBefore.Time
	}
	return v
}

func issuerJSON(client *http.Client, req *http.Request, value any) error {
	resp, err := client.Do(req)
	if err != nil {
		return invalidToken
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return invalidToken
	}
	const maxBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(body) > maxBytes || json.Unmarshal(body, value) != nil {
		return invalidToken
	}
	return nil
}

func jwtVerifier(client *http.Client, issuer, jwks string, algorithms []string) tokenVerifier {
	parser := jwt.NewParser(jwt.WithValidMethods(algorithms), jwt.WithIssuer(issuer), jwt.WithExpirationRequired(), jwt.WithStrictDecoding())
	return func(ctx context.Context, raw, _ string) (verifiedToken, error) {
		var claims tokenClaims
		_, err := parser.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
			typ, _ := token.Header["typ"].(string)
			kid, _ := token.Header["kid"].(string)
			if !(strings.EqualFold(typ, "at+jwt") || strings.EqualFold(typ, "application/at+jwt")) || kid == "" {
				return nil, invalidToken
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwks, nil)
			if err != nil {
				return nil, invalidToken
			}
			// Decode only RSA keys, the sole key type accepted by the configured algorithms.
			var set struct {
				Keys []struct {
					Kid, Kty, Use, Alg, N, E string
					KeyOps                   []string `json:"key_ops"`
				}
			}
			if err := issuerJSON(client, req, &set); err != nil {
				return nil, err
			}
			var key *rsa.PublicKey
			for _, candidate := range set.Keys {
				if candidate.Kid != kid {
					continue
				}
				if key != nil || candidate.Kty != "RSA" || candidate.Use != "" && candidate.Use != "sig" ||
					candidate.Alg != "" && candidate.Alg != token.Method.Alg() ||
					candidate.KeyOps != nil && !slices.Contains(candidate.KeyOps, "verify") {
					return nil, invalidToken
				}
				n, nErr := base64.RawURLEncoding.Strict().DecodeString(candidate.N)
				e, eErr := base64.RawURLEncoding.Strict().DecodeString(candidate.E)
				modulus, exponent := new(big.Int).SetBytes(n), new(big.Int).SetBytes(e)
				if nErr != nil || eErr != nil || modulus.BitLen() < 2048 || modulus.BitLen() > 8192 ||
					exponent.BitLen() > 31 || exponent.Int64() < 3 || exponent.Bit(0) == 0 {
					return nil, invalidToken
				}
				key = &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}
			}
			if key == nil {
				return nil, invalidToken
			}
			return key, nil
		})
		if err != nil {
			return verifiedToken{}, invalidToken
		}
		return claims.verified(), nil
	}
}

func introspectionVerifier(client *http.Client, endpoint, id, secret string) tokenVerifier {
	return func(ctx context.Context, token, _ string) (verifiedToken, error) {
		form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return verifiedToken{}, invalidToken
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
		var response struct {
			tokenClaims
			Active    bool
			TokenType string `json:"token_type"`
		}
		if err := issuerJSON(client, req, &response); err != nil || !response.Active || !strings.EqualFold(response.TokenType, "Bearer") {
			return verifiedToken{}, invalidToken
		}
		return response.verified(), nil
	}
}

func newHTTPTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 10 * time.Second
	return transport
}

func restrictedHTTP(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
