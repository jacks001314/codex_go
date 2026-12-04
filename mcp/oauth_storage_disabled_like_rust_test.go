package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	managedconfig "codex_go/config"
)

// TestOAuthStorageDisabledModeLikeRust covers Rust #65700's enum addition and
// the refusal every local sign-in reports.
func TestOAuthStorageDisabledModeLikeRust(t *testing.T) {
	mode, ok := ParseOAuthCredentialsStoreMode(" Disabled ")
	if !ok || mode != OAuthCredentialsStoreDisabled {
		t.Fatalf("ParseOAuthCredentialsStoreMode(disabled) = %q, %v", mode, ok)
	}
	if OAuthStorageEnabled(OAuthCredentialsStoreDisabled) {
		t.Fatal("disabled storage reported as enabled")
	}
	for _, enabled := range []OAuthCredentialsStoreMode{"", OAuthCredentialsStoreAuto, OAuthCredentialsStoreFile, OAuthCredentialsStoreKeyring} {
		if !OAuthStorageEnabled(enabled) {
			t.Fatalf("OAuthStorageEnabled(%q) = false, want true", enabled)
		}
		if err := EnsureOAuthStorageEnabled(enabled); err != nil {
			t.Fatalf("EnsureOAuthStorageEnabled(%q) error = %v", enabled, err)
		}
	}
	err := EnsureOAuthStorageEnabled(OAuthCredentialsStoreDisabled)
	if err == nil || !strings.Contains(err.Error(), MCPOAuthStorageDisabledError) {
		t.Fatalf("EnsureOAuthStorageEnabled(disabled) error = %v", err)
	}
}

// TestOAuthStoreDisabledSkipsReadsWritesAndDeletesLikeRust keeps a host that
// supplies authentication from consulting or destroying saved credentials.
func TestOAuthStoreDisabledSkipsReadsWritesAndDeletesLikeRust(t *testing.T) {
	home := t.TempDir()
	fileStore := NewOAuthStoreWithMode(home, OAuthCredentialsStoreFile)
	tokens := &OAuthTokenSet{
		ServerName:   "docs",
		ServerURL:    "https://example.com/mcp",
		ClientID:     "client",
		AccessToken:  "saved-token",
		RefreshToken: "refresh",
	}
	if err := fileStore.Save(tokens); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	path := filepath.Join(home, mcpOAuthFallbackFilename)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}

	disabled := NewOAuthStoreWithMode(home, OAuthCredentialsStoreDisabled)
	loaded, err := disabled.Load("docs", "https://example.com/mcp")
	if err != nil || loaded != nil {
		t.Fatalf("disabled Load() = %#v, %v; want no credentials", loaded, err)
	}
	if err := disabled.Save(&OAuthTokenSet{ServerName: "docs", ServerURL: "https://example.com/mcp", AccessToken: "host"}); err == nil ||
		!strings.Contains(err.Error(), MCPOAuthStorageDisabledError) {
		t.Fatalf("disabled Save() error = %v", err)
	}
	removed, err := disabled.Delete("docs", "https://example.com/mcp")
	if err != nil || removed {
		t.Fatalf("disabled Delete() = %v, %v; want preserved credentials", removed, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("saved credentials changed under disabled storage: %v", err)
	}

	config := &ServerConfig{URL: "https://example.com/mcp", CodexHome: home, OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled}
	if status, err := disabled.AuthStatus("docs", config); err != nil || status != MCPAuthUnsupported {
		t.Fatalf("disabled AuthStatus() = %v, %v; want unsupported", status, err)
	}
	config.BearerTokenEnvVar = "HOST_TOKEN"
	if status, err := disabled.AuthStatus("docs", config); err != nil || status != MCPAuthBearerToken {
		t.Fatalf("host bearer AuthStatus() = %v, %v; want the host credential", status, err)
	}
}

// TestOAuthStorageDisabledBlocksLocalLoginLikeRust refuses a local sign-in
// before the callback listener binds.
func TestOAuthStorageDisabledBlocksLocalLoginLikeRust(t *testing.T) {
	store := NewOAuthStoreWithMode(t.TempDir(), OAuthCredentialsStoreDisabled)
	login, err := StartOAuthLoginServer(context.Background(), &OAuthLoginServerOptions{
		Host:       "127.0.0.1",
		Port:       0,
		ServerName: "docs",
		ServerURL:  "https://example.com/mcp",
		Store:      store,
	})
	if err == nil || login != nil || !strings.Contains(err.Error(), MCPOAuthStorageDisabledError) {
		t.Fatalf("StartOAuthLoginServer() = %#v, %v; want the storage refusal", login, err)
	}
}

// TestOAuthStorageDisabledSkipsDependencyLoginLikeRust keeps a dependency
// installation from starting a sign-in the host disabled.
func TestOAuthStorageDisabledSkipsDependencyLoginLikeRust(t *testing.T) {
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"docs": {Config: ServerConfig{
			URL:                       "https://example.com/mcp",
			Enabled:                   true,
			OAuthClientID:             "client",
			OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled,
		}},
	}})
	attempted, err := service.LoginOAuthDependency(context.Background(), &OAuthDependencyLoginOptions{Name: "docs"})
	if err != nil || attempted {
		t.Fatalf("LoginOAuthDependency() = %v, %v; want a skipped login", attempted, err)
	}
}

// TestDisabledOAuthStorageKeepsStoredEnterpriseGrantLikeRust keeps the
// credential generation a live enterprise connection already pinned, even after
// the host disables local storage (Rust #65700 EmaConnectionAuth::local_grant).
func TestDisabledOAuthStorageKeepsStoredEnterpriseGrantLikeRust(t *testing.T) {
	home := t.TempDir()
	profile := managedconfig.MCPEnterpriseManagedAuthConfig{
		IDP: managedconfig.MCPServerIdPOAuthConfig{
			Issuer:   "https://idp.example.test",
			ClientID: "ema-client",
		},
	}
	scope := EMAAuthScope{UserID: "user-1", WorkspaceID: "workspace-1"}

	fileStore := NewOAuthStoreWithMode(home, OAuthCredentialsStoreFile)
	if err := fileStore.Save(mcpEMATestStoredGrant(t, profile, scope, "idp-refresh")); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	state := NewEMAState()
	enabled := &EMAAuthManager{
		profile:   profile,
		scope:     scope,
		codexHome: home,
		storeMode: OAuthCredentialsStoreFile,
		emaState:  state,
	}
	pinned, err := enabled.storedEnterpriseCredential()
	if err != nil || pinned == nil {
		t.Fatalf("storedEnterpriseCredential() = %#v, %v", pinned, err)
	}

	disabled := &EMAAuthManager{
		profile:   profile,
		scope:     scope,
		codexHome: home,
		storeMode: OAuthCredentialsStoreDisabled,
		emaState:  state,
	}
	reused, err := disabled.storedEnterpriseCredential()
	if err != nil || reused == nil || reused != pinned {
		t.Fatalf("disabled storedEnterpriseCredential() = %#v, %v; want the pinned grant", reused, err)
	}
	fresh := &EMAAuthManager{
		profile:   profile,
		scope:     scope,
		codexHome: home,
		storeMode: OAuthCredentialsStoreDisabled,
		emaState:  NewEMAState(),
	}
	if tokens, err := fresh.storedEnterpriseCredential(); err != nil || tokens != nil {
		t.Fatalf("unpinned disabled load = %#v, %v; want no local credentials", tokens, err)
	}
}

// TestEnterpriseConnectionIdentityTracksOAuthStorageLikeRust recreates an
// admitted enterprise registration when the storage policy changes.
func TestEnterpriseConnectionIdentityTracksOAuthStorageLikeRust(t *testing.T) {
	base := ServerConfig{URL: "https://mcp.example.test", Enabled: true, Auth: ServerAuthEMAAuth}
	fileKey := mcpConnectionCacheKey(&base, false)
	disabled := base
	disabled.OAuthCredentialsStoreMode = OAuthCredentialsStoreDisabled
	if disabledKey := mcpConnectionCacheKey(&disabled, false); disabledKey == fileKey {
		t.Fatal("a storage policy change kept the enterprise connection identity")
	}
	local := base
	local.Auth = "oauth"
	local.OAuthCredentialsStoreMode = OAuthCredentialsStoreDisabled
	if localKey := mcpConnectionCacheKey(&local, false); localKey != mcpConnectionCacheKey(&local, false) {
		t.Fatal("non-enterprise identity is not stable")
	}
}
