package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex_go/config"
)

func scopeDiscoveryServer(t *testing.T, resourceScopes []string, issuerScopes []string) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/oauth-protected-resource":
			payload := map[string]any{
				"resource":              server.URL,
				"authorization_servers": []string{server.URL + "/as"},
			}
			if resourceScopes != nil {
				payload["scopes_supported"] = resourceScopes
			}
			_ = json.NewEncoder(w).Encode(payload)
		case strings.HasSuffix(r.URL.Path, "oauth-authorization-server/as"),
			r.URL.Path == "/as/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 server.URL + "/as",
				"authorization_endpoint": server.URL + "/as/authorize",
				"token_endpoint":         server.URL + "/as/token",
				"scopes_supported":       issuerScopes,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	return server
}

// Rust #66294: an omitted scopes setting signs in with the protected
// resource's scopes; the issuer catalog is not consulted.
func TestConfigServerDiscoveryUsesResourceScopesLikeRust(t *testing.T) {
	server := scopeDiscoveryServer(t,
		[]string{"read", "read", "bad scope", "admin"},
		[]string{"profile", "email"},
	)
	defer server.Close()

	resolved, err := resolveConfigServerOAuth(context.Background(), &config.ConfigServer{BaseURL: server.URL}, server.Client(), nil)
	if err != nil {
		t.Fatalf("resolveConfigServerOAuth() error = %v", err)
	}
	if resolved == nil || resolved.OAuth == nil {
		t.Fatalf("resolved = %#v, want discovered OAuth", resolved)
	}
	if got, want := strings.Join(resolved.OAuth.Scopes, ","), "read,admin"; got != want {
		t.Fatalf("scopes = %q, want %q", got, want)
	}
}

// Rust #66294: a resource that advertises no scopes signs in with none, even
// when the issuer catalog lists its own.
func TestConfigServerDiscoveryWithoutResourceScopesRequestsNoneLikeRust(t *testing.T) {
	server := scopeDiscoveryServer(t, nil, []string{"profile", "email"})
	defer server.Close()

	resolved, err := resolveConfigServerOAuth(context.Background(), &config.ConfigServer{BaseURL: server.URL}, server.Client(), nil)
	if err != nil {
		t.Fatalf("resolveConfigServerOAuth() error = %v", err)
	}
	if resolved == nil || resolved.OAuth == nil {
		t.Fatalf("resolved = %#v, want discovered OAuth", resolved)
	}
	if len(resolved.OAuth.Scopes) != 0 {
		t.Fatalf("scopes = %v, want none", resolved.OAuth.Scopes)
	}
}
