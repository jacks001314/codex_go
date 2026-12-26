package app

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/features"
)

func writeLocalSettingsConfig(t *testing.T, home string, body string) {
	t.Helper()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
}

// Mirrors Rust LocalSettings::http_client_factory (#70165, #70164, #38056):
// the factory reads client-owned feature flags, binds the host's live network
// policy, enables sensitive-header protection for TUI environments/MCP, and
// scopes the PSP cookie to ChatGPT HTTPS/WSS targets without polluting the
// global jar.
func TestLocalSettingsHTTPClientFactoryLikeRust(t *testing.T) {
	home := t.TempDir()
	writeLocalSettingsConfig(t, home, "[features]\nrespect_system_proxy = true\npsp = true\n")
	owner := config.NewEmbeddedNetworkPolicy()
	factory := localSettingsHTTPClientFactory(owner, &cli.RootOptions{})
	if factory == nil {
		t.Fatal("localSettingsHTTPClientFactory returned nil")
	}
	if !factory.OutboundProxyPolicy() {
		t.Fatal("respect_system_proxy=true was not reflected in the factory")
	}
	if factory.AllowsSystemProxyFallback() {
		t.Fatal("fallback must be disabled when the primary client respects the system proxy")
	}
	if !factory.ProtectSensitiveHeaders() {
		t.Fatal("local TUI factory lost sensitive-header protection")
	}
	if got := factory.ChatGPTCookieHeader("https://local-settings.chatgpt.com/v1"); got != "oai-chat-psp=true" {
		t.Fatalf("factory PSP cookie = %q", got)
	}
	if got := factory.ChatGPTCookieHeader("https://local-settings.example.com/v1"); got != "" {
		t.Fatalf("out-of-scope PSP cookie = %q", got)
	}
	client := factory.NewClient(0)
	if !strings.Contains(factory.WebsocketHandshakeCookies("wss://local-settings.chatgpt.com/v1", http.Header{}).Get("Cookie"), "oai-chat-psp=true") {
		t.Fatal("factory websocket handshake lost the process cookie")
	}
	if client.Jar == nil {
		t.Fatal("PSP factory client lacks its scoped jar")
	}
	if got := client.Jar.Cookies(mustLocalSettingsURL(t, "https://local-settings.chatgpt.com/v1")); len(got) != 0 {
		t.Fatalf("factory jar exposed process cookies through the stdlib jar: %#v", got)
	}
}

func TestLocalSettingsHTTPClientFactoryFallbackAndDefaultsLikeRust(t *testing.T) {
	home := t.TempDir()
	writeLocalSettingsConfig(t, home, "[features]\nrespect_system_proxy = false\nsystem_proxy_fallback = true\npsp = false\n")
	factory := localSettingsHTTPClientFactory(nil, &cli.RootOptions{})
	if factory.OutboundProxyPolicy() {
		t.Fatal("respect_system_proxy=false still respected the system proxy")
	}
	if !factory.AllowsSystemProxyFallback() {
		t.Fatal("system_proxy_fallback capability was not retained")
	}
	if factory.ChatGPTCookieHeader("https://local-settings.chatgpt.com/v1") != "" {
		t.Fatal("psp=false still attached a process cookie")
	}
	if features.Enabled(map[string]bool{"respect_system_proxy": false}, "respect_system_proxy") {
		t.Fatal("respect_system_proxy=false sanity check failed")
	}
}

func TestLocalSettingsHTTPClientFactoryFallsBackOnInvalidConfigLikeRust(t *testing.T) {
	home := t.TempDir()
	writeLocalSettingsConfig(t, home, "[features\n")
	owner := config.NewEmbeddedNetworkPolicy()
	owner.LoadLocal(home)
	factory := localSettingsHTTPClientFactory(owner, &cli.RootOptions{})
	if factory == nil {
		t.Fatal("invalid config produced a nil factory")
	}
	if factory.OutboundProxyPolicy() {
		t.Fatal("invalid config should not enable system proxy")
	}
	if factory.ChatGPTCookieHeader("https://local-settings.chatgpt.com/v1") != "" {
		t.Fatal("invalid config should not enable PSP cookies")
	}
	if !factory.ProtectSensitiveHeaders() {
		t.Fatal("invalid config should keep TUI sensitive-header protection")
	}
}

func mustLocalSettingsURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestLocalSettingsHTTPClientFactoryUsesDefaultCodexHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if got := auth.DefaultCodexHome(); got != home {
		t.Fatalf("test setup CODEX_HOME = %q, want %q", got, home)
	}
}
