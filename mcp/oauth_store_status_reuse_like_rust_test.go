package mcp

import "testing"

// Rust #67978: changing `mcp_oauth_credentials_store_mode` must not rule out
// every catalog. A server whose credentials are independent of the store keeps
// its catalog reusable, while a server that resolves stored OAuth credentials
// must reconnect when the store changes.
func TestStatusCatalogReuseSurvivesOAuthStoreModeChangeLikeRust(t *testing.T) {
	home := t.TempDir()
	public := ServerConfig{
		URL:         "https://example.test/mcp",
		Enabled:     true,
		HTTPHeaders: map[string]string{"Authorization": "Bearer public-fixture"},
	}
	storedOAuth := ServerConfig{URL: "https://example.test/oauth", Enabled: true}
	for _, tc := range []struct {
		name            string
		mode            OAuthCredentialsStoreMode
		wantPublicFixed bool
		wantOAuthFixed  bool
	}{
		{name: "disabled store", mode: OAuthCredentialsStoreDisabled, wantPublicFixed: true, wantOAuthFixed: true},
		{name: "file store", mode: OAuthCredentialsStoreFile, wantPublicFixed: true, wantOAuthFixed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := NewMCPService(&RuntimeConfig{CodexHome: home, OAuthCredentialsStoreMode: tc.mode})
			publicConfig := public
			publicConfig.OAuthCredentialsStoreMode = tc.mode
			storedConfig := storedOAuth
			storedConfig.OAuthCredentialsStoreMode = tc.mode
			if got := service.mcpServerHasFixedStatusCredentials(&publicConfig); got != tc.wantPublicFixed {
				t.Fatalf("public server fixed credentials = %v, want %v", got, tc.wantPublicFixed)
			}
			if got := service.mcpServerHasFixedStatusCredentials(&storedConfig); got != tc.wantOAuthFixed {
				t.Fatalf("stored-OAuth server fixed credentials = %v, want %v", got, tc.wantOAuthFixed)
			}
		})
	}
}
