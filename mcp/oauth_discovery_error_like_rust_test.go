package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// signedPointer is the marker a signed metadata pointer or issuer carries. No
// discovery diagnostic may repeat it (Rust #67359 keeps signed URLs out of
// discovery errors because the CLI and the auth-status logs print the chain).
const signedPointer = "sig=private-signature"

// mcpOAuthTestAbsURL builds a same-origin absolute URL for a challenge pointer.
func mcpOAuthTestAbsURL(r *http.Request, path string) string {
	return "http://" + r.Host + path
}

// mcpOAuthErrorText fails the test when a discovery error is missing or still
// carries a server-supplied URL.
func mcpOAuthErrorText(t *testing.T, err error, want string) string {
	t.Helper()
	if err == nil {
		t.Fatalf("discovery error = nil, want %q", want)
	}
	if got := err.Error(); got != want {
		t.Fatalf("discovery error = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), signedPointer) {
		t.Fatalf("discovery error leaked a signed URL: %v", err)
	}
	return err.Error()
}

// TestMCPOAuthDiscoveryRedactsMetadataStatusLikeRust pins the status-only
// diagnostic for a signed protected-resource metadata pointer that answers 400.
func TestMCPOAuthDiscoveryRedactsMetadataStatusLikeRust(t *testing.T) {
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcpOAuthTestAbsURL(r, "/resource-metadata")+`?`+signedPointer+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/resource-metadata":
			w.WriteHeader(http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer resource.Close()

	_, err := DiscoverStreamableHTTPOAuth(context.Background(), resource.URL+"/mcp", resource.Client())
	mcpOAuthErrorText(t, err, "OAuth metadata discovery failed: HTTP 400 Bad Request")
}

// TestMCPOAuthDiscoveryRedactsTransportFailureLikeRust pins the fixed transport
// diagnostic for a signed metadata pointer that cannot be fetched. net/http
// would otherwise wrap the full URL into its *url.Error text.
func TestMCPOAuthDiscoveryRedactsTransportFailureLikeRust(t *testing.T) {
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcpOAuthTestAbsURL(r, "/resource-metadata")+`?`+signedPointer+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Fatalf("test server does not support hijacking")
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Fatalf("hijack metadata request: %v", err)
		}
		_ = conn.Close()
	}))
	defer resource.Close()

	_, err := DiscoverStreamableHTTPOAuth(context.Background(), resource.URL+"/mcp", resource.Client())
	mcpOAuthErrorText(t, err, "OAuth metadata discovery failed: HTTP transport error")
}

// TestMCPOAuthDiscoveryRedactsRedirectLimitLikeRust pins the redirect verdict for
// a metadata document that redirects to itself.
func TestMCPOAuthDiscoveryRedactsRedirectLimitLikeRust(t *testing.T) {
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcpOAuthTestAbsURL(r, "/resource-metadata")+`?`+signedPointer+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/resource-metadata":
			http.Redirect(w, r, mcpOAuthTestAbsURL(r, "/resource-metadata")+`?`+signedPointer+`&again=1`, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer resource.Close()

	_, err := DiscoverStreamableHTTPOAuth(context.Background(), resource.URL+"/mcp", resource.Client())
	mcpOAuthErrorText(t, err, "OAuth metadata discovery failed: redirect limit exceeded")
}

// TestMCPOAuthDiscoveryRedactsIssuersLikeRust pins the URL-free issuer-mismatch
// diagnostic of published authorization metadata.
func TestMCPOAuthDiscoveryRedactsIssuersLikeRust(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/.well-known/oauth-authorization-server") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"` + mcpOAuthTestAbsURL(r, "/other-issuer") + `?` + signedPointer + `","authorization_endpoint":"` + mcpOAuthTestAbsURL(r, "/authorize") + `","token_endpoint":"` + mcpOAuthTestAbsURL(r, "/token") + `"}`))
	}))
	defer server.Close()

	_, err := DiscoverAuthorizationMetadata(context.Background(), server.URL, server.Client())
	mcpOAuthErrorText(t, err, "Authorization server issuer mismatch")
}

// TestMCPOAuthDiscoveryKeepsTimeoutIdentityLikeRust pins both the fixed timeout
// diagnostic and the preserved context identity shutdown paths match on.
func TestMCPOAuthDiscoveryKeepsTimeoutIdentityLikeRust(t *testing.T) {
	release := make(chan struct{})
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcpOAuthTestAbsURL(r, "/resource-metadata")+`?`+signedPointer+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		<-release
	}))
	defer resource.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := DiscoverStreamableHTTPOAuth(ctx, resource.URL+"/mcp", resource.Client())
	mcpOAuthErrorText(t, err, "OAuth metadata discovery failed: request timed out")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("discovery timeout error = %v, want context.DeadlineExceeded preserved", err)
	}
}

// TestMCPOAuthDiscoveryKeepsInputDiagnostics asserts the redaction step only
// covers server-supplied URLs: refusing an unusable configured URL still names
// it, because the caller supplied it.
func TestMCPOAuthDiscoveryKeepsInputDiagnostics(t *testing.T) {
	_, err := DiscoverStreamableHTTPOAuth(context.Background(), "file:///tmp/mcp", nil)
	if err == nil || !strings.Contains(err.Error(), "MCP OAuth discovery requires http or https URL: file:///tmp/mcp") {
		t.Fatalf("discovery input error = %v", err)
	}
}
