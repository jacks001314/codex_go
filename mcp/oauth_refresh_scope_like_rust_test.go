package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

// scopedRefreshServer answers scoped refreshes with the given rejection and
// scope-free refreshes with fresh tokens.
func scopedRefreshServer(t *testing.T, rejection map[string]any) (*httptest.Server, *int64, *int64) {
	t.Helper()
	var scopedCalls, unscopedCalls int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if r.Form.Get("scope") != "" {
			atomic.AddInt64(&scopedCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(rejection)
			return
		}
		atomic.AddInt64(&unscopedCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "renewed",
			"token_type":    "Bearer",
			"refresh_token": "rotated",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(server.Close)
	return server, &scopedCalls, &unscopedCalls
}

func refreshOptionsForTokenServer(server *httptest.Server) *OAuthRefreshOptions {
	return &OAuthRefreshOptions{
		ServerName:    "docs",
		ServerURL:     "https://mcp.example.test/mcp",
		ClientID:      "client-id",
		TokenEndpoint: server.URL,
		AccessToken:   "stale",
		RefreshToken:  "refresh-token",
		Scopes:        []string{"scope-a", "scope-b"},
	}
}

// Rust #67359: Salesforce rejects scoped refreshes, so the one explicit
// refusal retries without the scope parameter and keeps the previous grant.
func TestMCPRefreshRetriesWithoutScopeLikeRust(t *testing.T) {
	server, scopedCalls, unscopedCalls := scopedRefreshServer(t, map[string]any{
		"error":             "invalid_request",
		"error_description": "scope parameter not supported",
	})
	tokens, err := NewOAuthTokenClient(server.Client()).RefreshToken(context.Background(), refreshOptionsForTokenServer(server))
	if err != nil {
		t.Fatalf("RefreshToken() error = %v", err)
	}
	if got := atomic.LoadInt64(scopedCalls); got != 1 {
		t.Fatalf("scoped attempts = %d, want 1", got)
	}
	if got := atomic.LoadInt64(unscopedCalls); got != 1 {
		t.Fatalf("unscoped attempts = %d, want 1", got)
	}
	if tokens.AccessToken != "renewed" || tokens.RefreshToken != "rotated" {
		t.Fatalf("tokens = %#v", tokens)
	}
	// The response omitted scope, so the previous grant stays recorded.
	if !reflect.DeepEqual(tokens.Scopes, []string{"scope-a", "scope-b"}) {
		t.Fatalf("scopes = %#v, want the previous grant", tokens.Scopes)
	}
}

// The retry is limited to that exact refusal: any other failure may have
// rotated the refresh token, so it is reported instead of replayed.
func TestMCPRefreshDoesNotRetryOtherRejectionsLikeRust(t *testing.T) {
	cases := map[string]map[string]any{
		"different description": {"error": "invalid_request", "error_description": "unsupported parameter"},
		"different error":       {"error": "invalid_scope", "error_description": "scope parameter not supported"},
		"no description":        {"error": "invalid_request"},
	}
	for name, rejection := range cases {
		server, scopedCalls, unscopedCalls := scopedRefreshServer(t, rejection)
		if _, err := NewOAuthTokenClient(server.Client()).RefreshToken(context.Background(), refreshOptionsForTokenServer(server)); err == nil {
			t.Fatalf("%s: RefreshToken() error = nil, want the provider rejection", name)
		}
		if got := atomic.LoadInt64(scopedCalls); got != 1 {
			t.Fatalf("%s: scoped attempts = %d, want 1", name, got)
		}
		if got := atomic.LoadInt64(unscopedCalls); got != 0 {
			t.Fatalf("%s: unscoped attempts = %d, want none", name, got)
		}
	}
}

// A refresh without scopes keeps the previous grant when the provider omits
// scope from the response (Rust #67359).
func TestMCPRefreshRetainsScopesWhenResponseOmitsThemLikeRust(t *testing.T) {
	server, _, _ := scopedRefreshServer(t, map[string]any{"error": "invalid_request", "error_description": "scope parameter not supported"})
	options := refreshOptionsForTokenServer(server)
	options.Scopes = nil
	tokens, err := NewOAuthTokenClient(server.Client()).RefreshToken(context.Background(), options)
	if err != nil {
		t.Fatalf("RefreshToken() error = %v", err)
	}
	if len(tokens.Scopes) != 0 {
		t.Fatalf("scopes = %#v, want none recorded", tokens.Scopes)
	}
}
