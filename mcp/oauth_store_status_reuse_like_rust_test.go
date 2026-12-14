package mcp

import "testing"

// Rust #67978: changing `mcp_oauth_credentials_store_mode` must not rule out
// every catalog. A retry or startup read reuses its own configuration, so only
// a credential source that can change between reads disqualifies it.
func TestFixedCredentialsForConfigLikeRust(t *testing.T) {
	home := t.TempDir()
	public := ServerConfig{
		URL:         "https://example.test/mcp",
		Enabled:     true,
		CodexHome:   home,
		HTTPHeaders: map[string]string{"Authorization": "Bearer public-fixture"},
	}
	storedOAuth := ServerConfig{URL: "https://example.test/oauth", Enabled: true, CodexHome: home}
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
			if got := service.mcpServerHasFixedCredentialsForConfig(&publicConfig); got != tc.wantPublicFixed {
				t.Fatalf("public server fixed credentials = %v, want %v", got, tc.wantPublicFixed)
			}
			if got := service.mcpServerHasFixedCredentialsForConfig(&storedConfig); got != tc.wantOAuthFixed {
				t.Fatalf("stored-OAuth server fixed credentials = %v, want %v", got, tc.wantOAuthFixed)
			}
		})
	}
}

// Rust #67978: a status read compares the requested OAuth store with the store
// the live connection was opened with. A server whose credentials are
// independent of the store stays reusable across a store change, while an
// OAuth-backed connection only answers while it resolves no stored credentials.
func TestStatusCredentialsFollowConnectionStoreLikeRust(t *testing.T) {
	home := t.TempDir()
	service := NewMCPService(&RuntimeConfig{CodexHome: home, OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled})
	public := ServerConfig{
		URL:                       "https://example.test/mcp",
		CodexHome:                 home,
		HTTPHeaders:               map[string]string{"Authorization": "Bearer public-fixture"},
		OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled,
	}
	stored := ServerConfig{URL: "https://example.test/oauth", CodexHome: home, OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled}
	file := stored
	file.OAuthCredentialsStoreMode = OAuthCredentialsStoreFile

	if !service.mcpServerHasFixedStatusCredentials(&file, &public) {
		t.Fatal("a public catalog stopped being reusable after the store changed")
	}
	for _, tc := range []struct {
		name       string
		connection ServerConfig
		requested  ServerConfig
		want       bool
	}{
		{name: "disabled store on both sides", connection: stored, requested: stored, want: true},
		{name: "live connection resolves stored OAuth", connection: file, requested: file, want: false},
		{name: "store changed to file", connection: stored, requested: file, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := service.mcpServerHasFixedStatusCredentials(&tc.connection, &tc.requested); got != tc.want {
				t.Fatalf("fixed status credentials = %v, want %v", got, tc.want)
			}
		})
	}
	if service.mcpServerHasFixedStatusCredentials(nil, &stored) {
		t.Fatal("an OAuth server without a live connection reported reusable credentials")
	}
}

// Rust #67978: the reuse decision reads the live connection's store, so a
// connected OAuth server keeps answering status reads until the store changes.
func TestReusableStatusCatalogReadsConnectionStoreLikeRust(t *testing.T) {
	home := t.TempDir()
	service := NewMCPService(&RuntimeConfig{CodexHome: home, OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled})
	connectionConfig := ServerConfig{
		URL:                       "https://example.test/oauth",
		CodexHome:                 home,
		OAuthCredentialsStoreMode: OAuthCredentialsStoreDisabled,
	}
	service.httpClients["oauth"] = &cachedMCPHTTPClient{
		key:    "oauth",
		client: &httpClient{config: &connectionConfig},
	}
	status := MCPServerStatus{State: MCPServerReady, Tools: []MCPToolInfo{{Name: "read"}}}
	requested := connectionConfig
	if !service.reusableThreadStatusCatalog("oauth", &requested, status) {
		t.Fatal("an unchanged OAuth store did not reuse the connected catalog")
	}
	requested.OAuthCredentialsStoreMode = OAuthCredentialsStoreFile
	if service.reusableThreadStatusCatalog("oauth", &requested, status) {
		t.Fatal("a changed OAuth store reused the connected catalog")
	}
}
