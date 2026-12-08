package config

import "testing"

// Rust #66319: a local gateway may serve plain HTTP on loopback, so enrollment
// with http://127.0.0.1 keeps that base URL instead of demanding HTTPS.
func TestGatewayAcceptsLoopbackHTTPLikeRust(t *testing.T) {
	requirements, err := ParseRequirementsTOML([]byte(`
[gateway]
base_url = "http://127.0.0.1:8887"

[gateway.auth]
authorization_url = "https://gateway.example.com/authorize"
token_url = "https://gateway.example.com/token"
client_id = "codex"
`))
	if err != nil {
		t.Fatalf("ParseRequirementsTOML() error = %v", err)
	}
	if requirements == nil || requirements.ConfigServer == nil {
		t.Fatalf("config server = %#v", requirements)
	}
	if got := requirements.ConfigServer.BaseURL; got != "http://127.0.0.1:8887" {
		t.Fatalf("config server base = %q, want the loopback gateway", got)
	}
	if _, err := requirements.ConfigServer.ValidatedBaseURL(); err != nil {
		t.Fatalf("ValidatedBaseURL() error = %v", err)
	}

	// A non-loopback plain HTTP gateway keeps the HTTPS requirement.
	if _, err := ParseRequirementsTOML([]byte(`
[gateway]
base_url = "http://gateway.example.com"

[gateway.auth]
authorization_url = "https://gateway.example.com/authorize"
token_url = "https://gateway.example.com/token"
client_id = "codex"
`)); err == nil {
		t.Fatal("non-loopback plain HTTP gateway must be rejected")
	}

	// OAuth endpoints stay HTTPS-only even when the base URL is loopback.
	loopbackOAuth := &ConfigServer{
		BaseURL: "http://localhost:8887",
		OAuth: &ConfigServerOAuth{
			AuthorizationURL: "http://localhost:8887/authorize",
			TokenURL:         "https://localhost:8887/token",
			ClientID:         "codex",
		},
	}
	if _, err := loopbackOAuth.ValidatedBaseURL(); err == nil {
		t.Fatal("plain HTTP OAuth endpoints must stay rejected")
	}
}
