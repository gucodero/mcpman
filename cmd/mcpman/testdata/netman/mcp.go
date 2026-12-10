//netman:mcp /mcp
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gucodero/netman"
	"github.com/gucodero/netman/mcp"
)

func NetmanConfig() netman.Config {
	return netman.Config{Addr: "127.0.0.1:0"}
}

func NetmanMCP(cfg *mcp.Config) error {
	issuer := os.Getenv("TEST_ISSUER")
	key, err := jwt.ParseRSAPublicKeyFromPEM([]byte(os.Getenv("TEST_PUBLIC_KEY")))
	if err != nil {
		return err
	}
	type accessClaims struct {
		jwt.RegisteredClaims
		Scope string `json:"scope"`
	}
	cfg.OAuth = &mcp.OAuthConfig{
		Resource:             os.Getenv("TEST_RESOURCE"),
		AuthorizationServers: []string{issuer},
		Scopes:               []string{"tools"},
		VerifyToken: func(_ context.Context, raw, resource string) (mcp.VerifiedToken, error) {
			claims := new(accessClaims)
			_, err := jwt.ParseWithClaims(raw, claims, func(token *jwt.Token) (any, error) {
				if token.Header["typ"] != "at+jwt" || token.Header["kid"] != "integration" {
					return nil, errors.New("invalid access token header")
				}
				return key, nil
			}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer),
				jwt.WithAudience(resource), jwt.WithExpirationRequired())
			if err != nil {
				return mcp.VerifiedToken{}, err
			}
			return mcp.VerifiedToken{
				Principal:  mcp.Principal{Actor: claims.Subject},
				Audiences:  claims.Audience,
				Scopes:     strings.Fields(claims.Scope),
				Expiration: claims.ExpiresAt.Time,
			}, nil
		},
	}
	// OAuth verifies the bearer before this hook runs. The embedded API
	// receives the verified principal through its context.
	cfg.Authenticate = func(r *http.Request) (mcp.Principal, string, error) {
		p, ok := mcp.PrincipalFromContext(r.Context())
		if !ok {
			return mcp.Principal{}, "", errors.New("missing verified OAuth principal")
		}
		return p, "", nil
	}
	deniedActor := os.Getenv("TEST_DENIED_ACTOR")
	cfg.Authorize = func(_ context.Context, p mcp.Principal, op mcp.Operation) bool {
		return op.Name != "extra_read" || p.Actor != deniedActor
	}
	return nil
}
