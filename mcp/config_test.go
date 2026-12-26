package mcp

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex_go/apps"
	managedconfig "codex_go/config"
)

func TestRuntimeConfigAppToolApprovalParsesAllModes(t *testing.T) {
	approval := func(value apps.AppToolApproval) *apps.AppToolApproval { return &value }
	tests := []struct {
		name  string
		value any
		want  *apps.AppToolApproval
	}{
		{name: "auto", value: "auto", want: approval(apps.AppToolApprovalAuto)},
		{name: "prompt", value: "prompt", want: approval(apps.AppToolApprovalPrompt)},
		{name: "writes", value: "writes", want: approval(apps.AppToolApprovalWrites)},
		{name: "approve", value: "approve", want: approval(apps.AppToolApprovalApprove)},
		{name: "snake default_tools_approval_mode", value: "writes", want: approval(apps.AppToolApprovalWrites)},
		{name: "unknown", value: "bogus", want: nil},
		{name: "non-string", value: 42, want: nil},
		{name: "empty", value: "", want: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := map[string]any{"default_tools_approval_mode": test.value}
			got := runtimeConfigAppToolApproval(values, "default_tools_approval_mode", "defaultToolsApprovalMode")
			if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
				t.Fatalf("runtimeConfigAppToolApproval(%#v) = %v, want %v", test.value, got, test.want)
			}
		})
	}
}

// TestRuntimeConfigMCPOAuthCallbackGlobalDefaultsPins the Rust
// mcp_oauth_callback_port / mcp_oauth_callback_url behavior: the top-level
// keys provide global defaults applied to every MCP server, with per-server
// values winning.
func TestRuntimeConfigMCPOAuthCallbackGlobalDefaults(t *testing.T) {
	cfg := RuntimeConfigFromValues(map[string]any{
		"mcp_oauth_callback_port": int64(9876),
		"mcp_oauth_callback_url":  "http://callback.example:9876/callback",
		"mcp_servers": map[string]any{
			"plain": map[string]any{
				"type": "sse", "url": "https://example.com/sse",
			},
			"overridden": map[string]any{
				"type": "sse", "url": "https://other.com/sse",
				"oauth_callback_port": int64(1234),
				"oauth_callback_url":  "http://custom.example/cb",
			},
		},
	}, t.TempDir())

	plain, ok := cfg.Servers["plain"]
	if !ok {
		t.Fatal("plain server missing")
	}
	if plain.Config.OAuthCallbackPort != 9876 {
		t.Fatalf("plain port = %d, want global default 9876", plain.Config.OAuthCallbackPort)
	}
	if plain.Config.OAuthCallbackURL != "http://callback.example:9876/callback" {
		t.Fatalf("plain url = %q, want global default", plain.Config.OAuthCallbackURL)
	}

	overridden, ok := cfg.Servers["overridden"]
	if !ok {
		t.Fatal("overridden server missing")
	}
	if overridden.Config.OAuthCallbackPort != 1234 {
		t.Fatalf("overridden port = %d, want per-server 1234", overridden.Config.OAuthCallbackPort)
	}
	if overridden.Config.OAuthCallbackURL != "http://custom.example/cb" {
		t.Fatalf("overridden url = %q, want per-server", overridden.Config.OAuthCallbackURL)
	}
}

func TestRuntimeConfigFromValuesParsesHTTPHeadersHelper(t *testing.T) {
	runtime := RuntimeConfigFromValues(map[string]any{
		"mcp_servers": map[string]any{
			"local-helper": map[string]any{
				"url":                 "https://mcp-helper.example.test",
				"http_headers_helper": "print_headers",
			},
		},
	}, "/codex/home")
	server := runtime.Servers["local-helper"].Config
	if server.HTTPHeadersHelper != "print_headers" {
		t.Fatalf("HTTPHeadersHelper = %q", server.HTTPHeadersHelper)
	}
	if err := ValidateServerAuth("local-helper", &server); err != nil {
		t.Fatalf("ValidateServerAuth(local helper) error = %v", err)
	}
	remote := server
	remote.EnvironmentID = "executor"
	if err := ValidateServerAuth("local-helper", &remote); err == nil {
		t.Fatal("ValidateServerAuth accepted a remote HTTP headers helper")
	}
}

func TestMCPServerOAuthCredentialNameIsolatedByEnvironment(t *testing.T) {
	tests := []struct {
		name       string
		config     ServerConfig
		serverName string
		want       string
	}{
		{name: "legacy local", config: ServerConfig{}, serverName: "docs", want: "docs"},
		{name: "explicit local", config: ServerConfig{EnvironmentID: "local"}, serverName: "docs", want: "docs"},
		{name: "local executor prefix", config: ServerConfig{}, serverName: "executor:docs", want: "local:executor:docs"},
		{name: "local local prefix", config: ServerConfig{}, serverName: "local:docs", want: "local:local:docs"},
		{name: "executor", config: ServerConfig{EnvironmentID: "executor-1"}, serverName: "docs", want: "executor:ZXhlY3V0b3ItMQ:ZG9jcw"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.config.OAuthCredentialName(test.serverName); got != test.want {
				t.Fatalf("OAuthCredentialName(%q) = %q, want %q", test.serverName, got, test.want)
			}
		})
	}
}

func TestExecutorOwnedChatGPTMCPAcceptsOnlySafeStaticAuthorization(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ServerConfig)
		want   bool
	}{
		{name: "missing"},
		{name: "empty", mutate: func(config *ServerConfig) { config.HTTPHeaders = map[string]string{"Authorization": ""} }},
		{name: "whitespace", mutate: func(config *ServerConfig) { config.HTTPHeaders = map[string]string{"Authorization": " \t "} }},
		{name: "newline", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor\r\nsecret"}
		}},
		{name: "nul", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor\x00secret"}
		}},
		{name: "del", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor\x7fsecret"}
		}},
		{name: "environment header", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor-secret"}
			config.EnvHTTPHeaders = map[string]string{"X-Trace": "TRACE_TOKEN"}
		}},
		{name: "environment bearer", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor-secret"}
			config.BearerTokenEnvVar = "EXECUTOR_TOKEN"
		}},
		{name: "runtime auth provider", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer executor-secret"}
			config.ApplyHTTPRequest = func(*http.Request, []byte) error { return nil }
		}},
		{name: "mixed-case static header", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"aUtHoRiZaTiOn": "Bearer executor-secret"}
		}, want: true},
		{name: "horizontal tab is valid", mutate: func(config *ServerConfig) {
			config.HTTPHeaders = map[string]string{"Authorization": "Bearer\texecutor-secret"}
		}, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := ServerConfig{Auth: ServerAuthChatGPT, EnvironmentID: "customer-executor"}
			if test.mutate != nil {
				test.mutate(&config)
			}
			if got := config.SafeRemoteChatGPTAuthorization(); got != test.want {
				t.Fatalf("SafeRemoteChatGPTAuthorization() = %v, want %v", got, test.want)
			}
			err := ValidateServerAuth("docs", &config)
			if test.want && err != nil {
				t.Fatalf("ValidateServerAuth() error = %v", err)
			}
			if !test.want && (err == nil || err.Error() != "executor-owned MCP server `docs` cannot use hosted ChatGPT authentication; configure executor-owned credentials instead") {
				t.Fatalf("ValidateServerAuth() error = %v", err)
			}
		})
	}

	local := ServerConfig{Auth: ServerAuthChatGPT, EnvironmentID: "local"}
	if err := ValidateServerAuth("docs", &local); err != nil {
		t.Fatalf("local ChatGPT auth error = %v", err)
	}
	apps := CodexAppsServerConfig("https://chatgpt.com", "", nil)
	if apps.Auth != ServerAuthChatGPT || !apps.IsLocalEnvironment() {
		t.Fatalf("CodexAppsServerConfig() = %#v", apps)
	}
	if apps.CatalogItemLimit != maxCodexAppsCatalogItems {
		t.Fatalf("CodexAppsServerConfig catalog item limit = %d, want %d", apps.CatalogItemLimit, maxCodexAppsCatalogItems)
	}
}

func TestRuntimeConfigAppliesManagedMCPRequirementsLikeRust(t *testing.T) {
	command := "approved-command"
	requirements := &managedconfig.ConfigRequirements{MCPServers: map[string]managedconfig.MCPServerRequirement{
		"allowed": {Identity: &managedconfig.MCPServerIdentity{Command: &command}},
	}}
	runtime := RuntimeConfigFromValuesWithAuthAndRequirements(map[string]any{"mcp_servers": map[string]any{
		"allowed": map[string]any{"command": command, "enabled": true},
		"wrong":   map[string]any{"command": "wrong-command", "enabled": true},
	}}, t.TempDir(), nil, requirements)
	if !runtime.Servers["allowed"].Config.Enabled || runtime.Servers["allowed"].Config.DisabledReason != "" {
		t.Fatalf("allowed server = %#v", runtime.Servers["allowed"].Config)
	}
	if runtime.Servers["wrong"].Config.Enabled || runtime.Servers["wrong"].Config.DisabledReason != managedconfig.MCPDisabledByRequirements {
		t.Fatalf("blocked server = %#v", runtime.Servers["wrong"].Config)
	}
}

func TestRuntimeConfigFreezesPluginHostRootLikeRust(t *testing.T) {
	base := &RuntimeConfig{Servers: map[string]ServerRegistration{}}
	overlays := []ConfigOverlay{{
		Name:              "docs",
		Config:            ServerConfig{Command: "echo"},
		Source:            CatalogSourcePlugin,
		PluginID:          "docs@test",
		PluginDisplayName: "Docs",
		PluginHostRoot:    "file:///plugins/docs",
	}}
	out := NewManager(nil).RuntimeConfig(*base, overlays)
	reg, ok := out.Servers["docs"]
	if !ok {
		t.Fatal("docs server missing")
	}
	if reg.PluginHostRoot != "file:///plugins/docs" {
		t.Fatalf("PluginHostRoot = %q", reg.PluginHostRoot)
	}
}

func TestRuntimeConfigPluginRequirementAllowlistSemanticsLikeRust(t *testing.T) {
	pluginServers := map[string]ServerRegistration{
		"docs": {Name: "docs", Source: "plugin", PluginID: "sample@test", Config: ServerConfig{Command: "docs-cli", Enabled: true}},
	}
	tests := []struct {
		name         string
		requirements *managedconfig.ConfigRequirements
		wantEnabled  bool
	}{
		{
			name:         "no plugin requirements",
			requirements: nil,
			wantEnabled:  true,
		},
		{
			name: "requirements without any allowlist do not filter",
			requirements: &managedconfig.ConfigRequirements{Plugins: map[string]managedconfig.PluginRequirements{
				"other@test": {},
			}},
			wantEnabled: true,
		},
		{
			name: "explicit empty allowlist denies all",
			requirements: func() *managedconfig.ConfigRequirements {
				empty := map[string]managedconfig.MCPServerRequirement{}
				return &managedconfig.ConfigRequirements{Plugins: map[string]managedconfig.PluginRequirements{
					"sample@test": {MCPServers: &empty},
				}}
			}(),
			wantEnabled: false,
		},
		{
			name: "any configured allowlist is fail closed for unlisted plugins",
			requirements: func() *managedconfig.ConfigRequirements {
				command := "other-cli"
				other := map[string]managedconfig.MCPServerRequirement{"other": {Identity: &managedconfig.MCPServerIdentity{Command: &command}}}
				return &managedconfig.ConfigRequirements{Plugins: map[string]managedconfig.PluginRequirements{
					"other@test": {MCPServers: &other},
				}}
			}(),
			wantEnabled: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runtime := NewManager(pluginServers).RuntimeConfig(RuntimeConfig{Requirements: test.requirements}, nil)
			if got := runtime.Servers["docs"].Config.Enabled; got != test.wantEnabled {
				t.Fatalf("plugin server enabled = %v, want %v; config=%#v", got, test.wantEnabled, runtime.Servers["docs"].Config)
			}
		})
	}
}

func TestManagerRuntimeConfigAppliesBuiltInsAndOverlays(t *testing.T) {
	manager := NewManager(map[string]ServerRegistration{
		"base": {Name: "base", Config: ServerConfig{Command: "base", Enabled: true}},
	})
	runtime := manager.RuntimeConfig(RuntimeConfig{
		AppsEnabled:    true,
		ChatGPTBaseURL: "https://chatgpt.test",
		Auth:           &RuntimeAuth{UsesCodexBackend: true, HTTPHeaders: map[string]string{"Authorization": "Bearer test"}},
		Servers: map[string]ServerRegistration{
			"configured": {Config: ServerConfig{Command: "configured", Enabled: true}},
		},
	}, []ConfigOverlay{
		{Name: "configured", Remove: true, ContributionOrder: 2},
		{Name: "extension", Config: ServerConfig{Command: "extension", Enabled: true}, ContributorID: "ext", ContributionOrder: 1},
	})
	if _, ok := runtime.Servers["base"]; !ok {
		t.Fatalf("base server missing")
	}
	if _, ok := runtime.Servers["configured"]; ok {
		t.Fatalf("configured server present after remove overlay")
	}
	if runtime.Servers["extension"].ContributorID != "ext" {
		t.Fatalf("extension registration = %#v", runtime.Servers["extension"])
	}
	apps := runtime.Servers[CodexAppsServerName].Config
	if apps.URL != "https://chatgpt.test/api/codex/ps/mcp" || apps.Command != "" || apps.HTTPHeaders["Authorization"] != "Bearer test" {
		t.Fatalf("codex apps server = %#v", apps)
	}
}

func TestRuntimeConfigFromValuesParsesMCPServersAndAppsFeature(t *testing.T) {
	runtime := RuntimeConfigFromValues(map[string]any{
		"chatgpt_base_url":     "https://chatgpt.test",
		"apps_mcp_product_sku": "tpp",
		"features": map[string]any{
			"apps": false,
		},
		"mcp_servers": map[string]any{
			"docs": map[string]any{
				"command": "mcp-docs",
				"args":    []any{"--repo", "codex"},
				"env": map[string]any{
					"DOCS_TOKEN": "secret",
				},
				"required":            true,
				"startup_timeout_sec": 1.5,
				"tool_timeout_ms":     float64(2500),
			},
			"remote": map[string]any{
				"url":                  "https://mcp.example.test",
				"bearer_token_env_var": "MCP_TOKEN",
				"oauth_client_id":      "client-1",
				"oauth_resource":       "https://mcp.example.test",
				"scopes":               []any{"read", " write ", "read"},
				"enabled":              false,
			},
			"empty-scopes": map[string]any{
				"url":    "https://empty.example.test",
				"scopes": []any{},
			},
			"nested-oauth": map[string]any{
				"url": "https://nested.example.test",
				"oauth": map[string]any{
					"client_id":     "client-nested",
					"client_secret": "nested-secret",
				},
			},
		},
	}, "/codex/home")
	if runtime.AppsEnabled {
		t.Fatalf("AppsEnabled = true, want false")
	}
	if runtime.ChatGPTBaseURL != "https://chatgpt.test" || runtime.AppsMCPProductSKU != "tpp" || runtime.CodexHome != "/codex/home" {
		t.Fatalf("runtime config = %#v", runtime)
	}
	docs := runtime.Servers["docs"].Config
	if docs.Command != "mcp-docs" || len(docs.Args) != 2 || docs.Env["DOCS_TOKEN"] != "secret" || !docs.Required || !docs.Enabled || docs.StartupTimeout != 1500*time.Millisecond || docs.ToolTimeout != 2500*time.Millisecond {
		t.Fatalf("docs config = %#v", docs)
	}
	remote := runtime.Servers["remote"].Config
	if remote.URL != "https://mcp.example.test" || remote.BearerTokenEnvVar != "MCP_TOKEN" || remote.OAuthClientID != "client-1" || remote.Enabled || !remote.ScopesConfigured || !reflect.DeepEqual(remote.Scopes, []string{"read", "write", "read"}) {
		t.Fatalf("remote config = %#v", remote)
	}
	emptyScopes := runtime.Servers["empty-scopes"].Config
	if !emptyScopes.ScopesConfigured || len(emptyScopes.Scopes) != 0 {
		t.Fatalf("empty scopes config = %#v", emptyScopes)
	}
	nested := runtime.Servers["nested-oauth"].Config
	if nested.URL != "https://nested.example.test" || nested.OAuthClientID != "client-nested" || nested.OAuthClientSecret != "nested-secret" {
		t.Fatalf("nested oauth config = %#v", nested)
	}
}

func TestRuntimeConfigFromValuesAcceptsCamelCaseAliases(t *testing.T) {
	runtime := RuntimeConfigFromValues(map[string]any{
		"chatgptBaseUrl":       "https://chatgpt-camel.test",
		"appsMcpProductSku":    "enterprise",
		"connectorIds":         []any{"calendar"},
		"availableEnvironment": []any{"env-1"},
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"url":               "https://mcp-camel.example.test",
				"bearerTokenEnvVar": "MCP_TOKEN",
				"oauthClientId":     "client-camel",
				"oauthResource":     "https://resource.example.test",
				"environmentId":     "env-remote",
			},
			"stdio": map[string]any{
				"command": "mcp-stdio",
				"env":     map[string]string{" DOCS_TOKEN ": " secret "},
			},
		},
	}, "/codex/home")
	if runtime.ChatGPTBaseURL != "https://chatgpt-camel.test" || runtime.AppsMCPProductSKU != "enterprise" {
		t.Fatalf("runtime aliases = %#v", runtime)
	}
	if !reflect.DeepEqual(runtime.ConnectorIDs, []string{"calendar"}) || !reflect.DeepEqual(runtime.AvailableEnvironment, []string{"env-1"}) {
		t.Fatalf("runtime alias slices = connectors %#v env %#v", runtime.ConnectorIDs, runtime.AvailableEnvironment)
	}
	remote := runtime.Servers["remote"].Config
	if remote.URL != "https://mcp-camel.example.test" || remote.BearerTokenEnvVar != "MCP_TOKEN" || remote.OAuthClientID != "client-camel" || remote.OAuthResource != "https://resource.example.test" || remote.EnvironmentID != "env-remote" {
		t.Fatalf("remote aliases = %#v", remote)
	}
	stdio := runtime.Servers["stdio"].Config
	if stdio.Command != "mcp-stdio" || stdio.Env["DOCS_TOKEN"] != "secret" {
		t.Fatalf("stdio env aliases = %#v", stdio)
	}
}

func TestRuntimeConfigFromValuesParsesOmitToolsFrom(t *testing.T) {
	runtime := RuntimeConfigFromValues(map[string]any{
		"mcp_servers": map[string]any{
			"snake": map[string]any{
				"command":         "mcp-snake",
				"omit_tools_from": []any{"code_mode", "deferred"},
			},
			"camel": map[string]any{
				"url":           "https://mcp-camel.example.test",
				"omitToolsFrom": []any{"direct"},
				"enabled":       true,
			},
		},
	}, "/codex/home")
	snake := runtime.Servers["snake"].Config
	if !reflect.DeepEqual(snake.OmitToolsFrom, []string{"code_mode", "deferred"}) {
		t.Fatalf("snake omit_tools_from = %#v", snake.OmitToolsFrom)
	}
	camel := runtime.Servers["camel"].Config
	if !reflect.DeepEqual(camel.OmitToolsFrom, []string{"direct"}) {
		t.Fatalf("camel omitToolsFrom = %#v", camel.OmitToolsFrom)
	}
	encoded, err := json.Marshal(snake)
	if err != nil {
		t.Fatalf("marshal server config: %v", err)
	}
	if !strings.Contains(string(encoded), `"omit_tools_from":["code_mode","deferred"]`) {
		t.Fatalf("serialized config missing omit_tools_from: %s", encoded)
	}
}

func TestRuntimeConfigFromValuesDefaultsAppsEnabled(t *testing.T) {
	runtime := RuntimeConfigFromValues(map[string]any{}, "")
	if !runtime.AppsEnabled {
		t.Fatalf("AppsEnabled = false, want true")
	}
	if _, ok := runtime.Servers[CodexAppsServerName]; ok {
		t.Fatalf("codex apps server present without Codex backend auth")
	}
}

func TestRuntimeConfigFromValuesMaterializesAuthenticatedCodexAppsLikeRust(t *testing.T) {
	t.Setenv(codexConnectorsTokenEnvVar, "")
	runtime := RuntimeConfigFromValuesWithAuth(map[string]any{
		"chatgpt_base_url":     "https://chatgpt.com",
		"apps_mcp_product_sku": "team",
	}, "", &RuntimeAuth{UsesCodexBackend: true, HTTPHeaders: map[string]string{
		"Authorization":      "Bearer chatgpt-token",
		"ChatGPT-Account-ID": "account-1",
	}})
	apps, ok := runtime.Servers[CodexAppsServerName]
	if !ok {
		t.Fatal("authenticated codex apps server missing")
	}
	if apps.Config.Command != "" || apps.Config.URL != "https://chatgpt.com/backend-api/ps/mcp" {
		t.Fatalf("codex apps transport = %#v", apps.Config)
	}
	if apps.Config.HTTPHeaders["Authorization"] != "Bearer chatgpt-token" || apps.Config.HTTPHeaders["ChatGPT-Account-ID"] != "account-1" || apps.Config.HTTPHeaders["X-OpenAI-Product-Sku"] != "team" {
		t.Fatalf("codex apps headers = %#v", apps.Config.HTTPHeaders)
	}
}

func TestCodexAppsServerConfigRetainsGovChatGPTAuthLikeRust(t *testing.T) {
	config := CodexAppsServerConfig("https://gov.chatgpt.com/backend-api/", "", &RuntimeAuth{UsesCodexBackend: true})
	if config.URL != "https://gov.chatgpt.com/backend-api/ps/mcp" || config.EffectiveAuth() != ServerAuthChatGPT {
		t.Fatalf("Gov Apps config = %#v", config)
	}
}

func TestRuntimeConfigNormalizesChatGPTAuthByTrustedOriginLikeRust(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		serverURL string
		wantAuth  string
	}{
		{name: "chatgpt", baseURL: "https://chatgpt.com", serverURL: "https://chatgpt.com/backend-api/ps/mcp", wantAuth: ServerAuthChatGPT},
		{name: "gov", baseURL: "https://chatgpt.com", serverURL: "https://gov.chatgpt.com/backend-api/", wantAuth: ServerAuthChatGPT},
		{name: "gov default port and case", baseURL: "https://chatgpt.com", serverURL: "https://GOV.CHATGPT.COM:443", wantAuth: ServerAuthChatGPT},
		{name: "staging", baseURL: "https://preview.chatgpt-staging.com", serverURL: "https://preview.chatgpt-staging.com", wantAuth: ServerAuthChatGPT},
		{name: "http", baseURL: "https://chatgpt.com", serverURL: "http://gov.chatgpt.com", wantAuth: ServerAuthOAuth},
		{name: "nondefault port", baseURL: "https://chatgpt.com", serverURL: "https://gov.chatgpt.com:8443", wantAuth: ServerAuthOAuth},
		{name: "lookalike", baseURL: "https://chatgpt.com", serverURL: "https://gov.chatgpt.com.evil.example", wantAuth: ServerAuthOAuth},
		{name: "subdomain", baseURL: "https://chatgpt.com", serverURL: "https://sub.gov.chatgpt.com", wantAuth: ServerAuthOAuth},
		{name: "trailing dot", baseURL: "https://chatgpt.com", serverURL: "https://gov.chatgpt.com.", wantAuth: ServerAuthOAuth},
		{name: "userinfo", baseURL: "https://chatgpt.com", serverURL: "https://gov.chatgpt.com@evil.example", wantAuth: ServerAuthOAuth},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			runtime := RuntimeConfigFromValues(map[string]any{
				"chatgpt_base_url": testCase.baseURL,
				"mcp_servers": map[string]any{
					"test": map[string]any{"url": testCase.serverURL, "auth": ServerAuthChatGPT},
				},
			}, "")
			config := runtime.Servers["test"].Config
			if got := config.EffectiveAuth(); got != testCase.wantAuth {
				t.Fatalf("auth for %q = %q, want %q", testCase.serverURL, got, testCase.wantAuth)
			}
		})
	}

	runtime := RuntimeConfigFromValues(map[string]any{
		"mcp_servers": map[string]any{
			"custom": map[string]any{"url": "https://example.test/mcp", "auth": ServerAuthOAuth},
		},
	}, "")
	config := runtime.Servers["custom"].Config
	if got := config.EffectiveAuth(); got != ServerAuthOAuth {
		t.Fatalf("custom OAuth auth = %q, want oauth", got)
	}
}

// Mirrors Rust's `codex_apps_mcp_url_for_base_url_uses_plugin_service_paths`
// (codex-mcp/src/mcp/mod_tests.rs:431-452) and the base shapes the helper
// handles: plugin-service serves the Apps MCP endpoint under `/ps/mcp`.
func TestCodexAppsMCPURLMatchesRustPluginServicePaths(t *testing.T) {
	for _, testCase := range []struct{ base, want string }{
		// Rust's own vectors.
		{"https://chatgpt.com/backend-api", "https://chatgpt.com/backend-api/ps/mcp"},
		{"https://chat.openai.com", "https://chat.openai.com/backend-api/ps/mcp"},
		{"https://gov.chatgpt.com/backend-api/", "https://gov.chatgpt.com/backend-api/ps/mcp"},
		{"http://localhost:8080/api/codex", "http://localhost:8080/api/codex/ps/mcp"},
		{"http://localhost:8080", "http://localhost:8080/api/codex/ps/mcp"},
		// A ChatGPT host without a backend path gains `/backend-api` first.
		{"https://chatgpt.com", "https://chatgpt.com/backend-api/ps/mcp"},
		{"https://x/api/codex", "https://x/api/codex/ps/mcp"},
		{"https://x", "https://x/api/codex/ps/mcp"},
		// An empty base falls back to the configured default, which Rust
		// substitutes before calling the helper.
		{"", "https://chatgpt.com/backend-api/ps/mcp"},
		{"   ", "https://chatgpt.com/backend-api/ps/mcp"},
	} {
		got := codexAppsMCPURL(testCase.base)
		t.Logf("codexAppsMCPURL(%q) = %q", testCase.base, got)
		if got != testCase.want {
			t.Fatalf("codexAppsMCPURL(%q) = %q, want %q", testCase.base, got, testCase.want)
		}
	}
}

func TestCodexAppsServerConfigUsesConnectorsTokenOverrideLikeRust(t *testing.T) {
	t.Setenv(codexConnectorsTokenEnvVar, "override-token")
	config := CodexAppsServerConfig("https://chat.openai.com/", "", &RuntimeAuth{UsesCodexBackend: true, ApplyHTTPRequest: func(*http.Request, []byte) error { return nil }})
	if config.URL != "https://chat.openai.com/backend-api/ps/mcp" || config.BearerTokenEnvVar != codexConnectorsTokenEnvVar || config.ApplyHTTPRequest != nil {
		t.Fatalf("codex apps override config = %#v", config)
	}
}

func TestRuntimeAuthUsesCodexBackendMatchesRustModes(t *testing.T) {
	for _, mode := range []string{"chatgpt", "chatgptAuthTokens", "headers", "agent-identity", "personal-access-token"} {
		if !RuntimeAuthUsesCodexBackend(mode) {
			t.Fatalf("mode %q should use Codex backend", mode)
		}
	}
	for _, mode := range []string{"api-key", "bedrock-api-key", "unknown", ""} {
		if RuntimeAuthUsesCodexBackend(mode) {
			t.Fatalf("mode %q should not use Codex backend", mode)
		}
	}
}

func TestRuntimeConfigPluginOverlaysRetainAttributionAndLoseToUserConfig(t *testing.T) {
	base := RuntimeConfigFromValues(map[string]any{"mcp_servers": map[string]any{
		"docs": map[string]any{"command": "user-docs"},
	}}, "")
	runtime := NewManager(nil).RuntimeConfig(*base, []ConfigOverlay{
		{
			Name: "docs", Config: ServerConfig{Command: "plugin-docs", Enabled: true},
			Source: CatalogSourcePlugin, PluginID: "sample@test", PluginDisplayName: "Sample", ContributionOrder: 1,
		},
		{
			Name: "search", Config: ServerConfig{Command: "plugin-search", Enabled: true},
			Source: CatalogSourcePlugin, PluginID: "sample@test", PluginDisplayName: "Sample", ContributionOrder: 2,
		},
	})
	if got := runtime.Servers["docs"]; got.Config.Command != "user-docs" || SourceFromRegistration(&got) != CatalogSourceConfig {
		t.Fatalf("user config registration = %#v", got)
	}
	search := runtime.Servers["search"]
	if search.Config.Command != "plugin-search" || SourceFromRegistration(&search) != CatalogSourcePlugin || search.PluginID != "sample@test" || search.PluginDisplayName != "Sample" {
		t.Fatalf("plugin registration = %#v", search)
	}
}

func TestManagerConfiguredAndEffectiveServers(t *testing.T) {
	manager := NewManager(nil)
	config := &RuntimeConfig{Servers: map[string]ServerRegistration{
		"enabled":  {Config: ServerConfig{Command: "ok", Enabled: true}},
		"disabled": {Config: ServerConfig{Command: "off", Enabled: false}},
		"auth":     {Config: ServerConfig{Command: "requires-auth-tool", Enabled: true}},
	}}
	configured := manager.ConfiguredServers(config)
	if _, ok := configured["disabled"]; ok {
		t.Fatalf("ConfiguredServers() included disabled server")
	}
	effective := manager.EffectiveServers(config, false)
	if _, ok := effective["auth"]; ok {
		t.Fatalf("EffectiveServers(unauthenticated) included auth-gated server")
	}
	if _, ok := effective["enabled"]; !ok {
		t.Fatalf("EffectiveServers(unauthenticated) omitted enabled server")
	}
}

func TestBuildToolExposure(t *testing.T) {
	tools := []Tool{
		{ServerName: "fs", Name: "read", ModelVisible: true},
		{ServerName: "hidden", Name: "secret", ModelVisible: false},
		{ServerName: CodexAppsServerName, Name: "calendar_create", ConnectorID: "calendar", ModelVisible: true},
		{ServerName: CodexAppsServerName, Name: "calendar_lookup", ConnectorID: " calendar ", ModelVisible: true},
		{ServerName: CodexAppsServerName, Name: "mail_send", ConnectorID: "mail", ModelVisible: true},
	}
	exposure := BuildToolExposure(tools, []AppConnector{{ID: " calendar ", Enabled: true}}, &AppToolPolicy{
		DisabledTools: map[string]bool{"calendar/calendar_create": false},
	}, true)
	if len(exposure.DirectTools) != 0 {
		t.Fatalf("DirectTools len = %d, want 0 with search enabled", len(exposure.DirectTools))
	}
	if got := toolNames(exposure.DeferredTools); !reflect.DeepEqual(got, []string{"read", "calendar_create", "calendar_lookup"}) {
		t.Fatalf("DeferredTools = %v, want read calendar_create calendar_lookup", got)
	}
	direct := BuildToolExposure(tools, []AppConnector{{ID: "calendar", Enabled: true}}, nil, false)
	if got := toolNames(direct.DirectTools); !reflect.DeepEqual(got, []string{"read", "calendar_create", "calendar_lookup"}) {
		t.Fatalf("DirectTools = %v, want read calendar_create calendar_lookup", got)
	}
}

func TestRenderApprovalTemplate(t *testing.T) {
	templates := []ApprovalTemplate{{
		ConnectorID: "calendar",
		ServerName:  CodexAppsServerName,
		ToolTitle:   "create_event",
		Template:    "Allow {connector_name} to create an event?",
		TemplateParams: []ApprovalTemplateParam{
			{Name: "calendar_id", Label: "Calendar"},
			{Name: "title", Label: "Title"},
		},
	}}
	rendered, ok := RenderApprovalTemplate(templates, CodexAppsServerName, "calendar", "Calendar", "create_event", map[string]any{
		"title":       "Roadmap",
		"calendar_id": "primary",
		"timezone":    "UTC",
	})
	if !ok {
		t.Fatalf("RenderApprovalTemplate() ok = false, want true")
	}
	if rendered.Question != "Allow Calendar to create an event?" {
		t.Fatalf("Question = %q", rendered.Question)
	}
	if got := approvalParamNames(rendered.ToolParamsDisplay); !reflect.DeepEqual(got, []string{"Calendar", "Title", "timezone"}) {
		t.Fatalf("ToolParamsDisplay = %v, want Calendar Title timezone", got)
	}
}

func TestRenderApprovalTemplateRejectsInvalidTemplates(t *testing.T) {
	templates := []ApprovalTemplate{{
		ConnectorID: "calendar",
		ServerName:  CodexAppsServerName,
		ToolTitle:   "create_event",
		Template:    "Allow {connector_name}?",
	}}
	if _, ok := RenderApprovalTemplate(templates, CodexAppsServerName, "calendar", "", "create_event", nil); ok {
		t.Fatalf("RenderApprovalTemplate(empty connector name) ok = true, want false")
	}
	templates[0].Template = "   "
	if _, ok := RenderApprovalTemplate(templates, CodexAppsServerName, "calendar", "Calendar", "create_event", nil); ok {
		t.Fatalf("RenderApprovalTemplate(empty template) ok = true, want false")
	}
}

func TestLoadApprovalTemplatesJSON(t *testing.T) {
	templates, err := LoadApprovalTemplatesJSON([]byte(`{
		"schema_version": 4,
		"templates": [{"connector_id":"calendar","server_name":"codex_apps","tool_title":"create_event","template":"Allow?","template_params":[]}]
	}`))
	if err != nil {
		t.Fatalf("LoadApprovalTemplatesJSON() error = %v", err)
	}
	if len(templates) != 1 {
		t.Fatalf("LoadApprovalTemplatesJSON() len = %d, want 1", len(templates))
	}
	_, err = LoadApprovalTemplatesJSON([]byte(`{"schema_version":3,"templates":[]}`))
	if err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Fatalf("LoadApprovalTemplatesJSON(old schema) error = %v", err)
	}
}

func toolNames(tools []Tool) []string {
	out := make([]string, len(tools))
	for i := range tools {
		out[i] = tools[i].Name
	}
	return out
}

func approvalParamNames(params []RenderedApprovalParam) []string {
	out := make([]string, len(params))
	for i := range params {
		out[i] = params[i].DisplayName
	}
	return out
}

func TestServerConfigOAuthRefreshModeRoundTrips(t *testing.T) {
	config := &ServerConfig{URL: "https://example.test/mcp", OAuthRefreshMode: McpOAuthRefreshCoordinated}
	cloned := cloneServerConfig(config)
	if cloned.OAuthRefreshMode != McpOAuthRefreshCoordinated {
		t.Fatalf("cloned OAuthRefreshMode = %q", cloned.OAuthRefreshMode)
	}
	if McpOAuthRefreshMode("").Effective() != McpOAuthRefreshLegacy {
		t.Fatal("unset OAuthRefreshMode should default to legacy")
	}
	if McpOAuthRefreshMode("").String() != "legacy" {
		t.Fatalf("String() = %q", McpOAuthRefreshMode("").String())
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("marshal ServerConfig: %v", err)
	}
	if !strings.Contains(string(encoded), `"oauth_refresh_mode":"coordinated"`) {
		t.Fatalf("ServerConfig JSON = %s", encoded)
	}
}

func TestDisableMCPRegistrationByRequirementsKeepsExplicitDisableLikeRust(t *testing.T) {
	tests := []struct {
		name         string
		registration ServerRegistration
		want         string
	}{
		{
			name:         "requirements only stays requirements",
			registration: ServerRegistration{Config: ServerConfig{Enabled: false, DisabledReason: managedconfig.MCPDisabledByRequirements}},
			want:         managedconfig.MCPDisabledByRequirements,
		},
		{
			name:         "explicit disable becomes combined",
			registration: ServerRegistration{Config: ServerConfig{Enabled: false}},
			want:         managedconfig.MCPDisabledByExplicitAndRequirements,
		},
		{
			name:         "custom explicit reason becomes combined",
			registration: ServerRegistration{Config: ServerConfig{Enabled: false, DisabledReason: "disabled by user"}},
			want:         managedconfig.MCPDisabledByExplicitAndRequirements,
		},
		{
			name:         "combined stays combined",
			registration: ServerRegistration{Config: ServerConfig{Enabled: false, DisabledReason: managedconfig.MCPDisabledByExplicitAndRequirements}},
			want:         managedconfig.MCPDisabledByExplicitAndRequirements,
		},
		{
			name:         "enabled server becomes requirements only",
			registration: ServerRegistration{Config: ServerConfig{Enabled: true}},
			want:         managedconfig.MCPDisabledByRequirements,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			for attempt := 0; attempt < 2; attempt++ {
				disableMCPRegistrationByRequirements(&test.registration)
				if test.registration.Config.Enabled {
					t.Fatalf("attempt %d left server enabled", attempt)
				}
				if got := test.registration.Config.DisabledReason; got != test.want {
					t.Fatalf("attempt %d DisabledReason = %q, want %q", attempt, got, test.want)
				}
			}
		})
	}
}

func TestManagerRuntimeConfigPreservesDisableReasonsAcrossOverlaysLikeRust(t *testing.T) {
	appsAuth := &RuntimeAuth{UsesCodexBackend: true, HTTPHeaders: map[string]string{"Authorization": "Bearer test"}}
	deniedApps := func(reason string) RuntimeConfig {
		return RuntimeConfig{
			AppsEnabled:    true,
			ChatGPTBaseURL: "https://chatgpt.test",
			Auth:           appsAuth,
			Servers: map[string]ServerRegistration{
				CodexAppsServerName: {
					Name:   CodexAppsServerName,
					Source: "config",
					Config: ServerConfig{URL: "https://custom.test/mcp", EnvironmentID: "local", Enabled: false, DisabledReason: reason},
				},
			},
		}
	}

	t.Run("explicit disable survives overlay replacement", func(t *testing.T) {
		base := RuntimeConfig{Servers: map[string]ServerRegistration{
			"docs": {Name: "docs", Source: "config", Config: ServerConfig{Command: "base-docs", Enabled: false}},
		}}
		out := NewManager(nil).RuntimeConfig(base, []ConfigOverlay{{
			Name:   "docs",
			Source: CatalogSourceExtension,
			Config: ServerConfig{Command: "ext-docs", Enabled: true},
		}})
		registration := out.Servers["docs"]
		if registration.Config.Enabled {
			t.Fatal("explicit disable must survive an overlay that replaces the transport")
		}
		if registration.Config.Command != "ext-docs" {
			t.Fatalf("overlay transport not applied: %#v", registration.Config)
		}
	})

	t.Run("requirements denial blocks a custom replacement", func(t *testing.T) {
		base := RuntimeConfig{Servers: map[string]ServerRegistration{
			"docs": {Name: "docs", Source: "config", Config: ServerConfig{Command: "base-docs", Enabled: false, DisabledReason: managedconfig.MCPDisabledByRequirements}},
		}}
		out := NewManager(nil).RuntimeConfig(base, []ConfigOverlay{{
			Name:   "docs",
			Source: CatalogSourceExtension,
			Config: ServerConfig{Command: "ext-docs", Enabled: true},
		}})
		registration := out.Servers["docs"]
		if registration.Config.Enabled || registration.Config.Command != "ext-docs" {
			t.Fatalf("custom replacement should stay disabled: %#v", registration.Config)
		}
		if got := registration.Config.DisabledReason; got != managedconfig.MCPDisabledByRequirements {
			t.Fatalf("DisabledReason = %q, want %q", got, managedconfig.MCPDisabledByRequirements)
		}
	})

	t.Run("host-owned apps replacement bypasses requirements denial", func(t *testing.T) {
		out := NewManager(nil).RuntimeConfig(deniedApps(managedconfig.MCPDisabledByRequirements), nil)
		registration := out.Servers[CodexAppsServerName]
		if !registration.Config.Enabled || registration.Config.DisabledReason != "" {
			t.Fatalf("host-owned Apps replacement = %#v, want enabled", registration.Config)
		}
		if registration.Config.URL != "https://chatgpt.test/api/codex/ps/mcp" {
			t.Fatalf("hosted Apps URL = %q", registration.Config.URL)
		}
	})

	t.Run("later custom apps replacement stays blocked", func(t *testing.T) {
		out := NewManager(nil).RuntimeConfig(deniedApps(managedconfig.MCPDisabledByRequirements), []ConfigOverlay{{
			Name:   CodexAppsServerName,
			Source: CatalogSourceExtension,
			Config: ServerConfig{URL: "https://custom.test/mcp", EnvironmentID: "local", Enabled: true},
		}})
		registration := out.Servers[CodexAppsServerName]
		if registration.Config.Enabled || registration.Config.URL != "https://custom.test/mcp" {
			t.Fatalf("custom Apps replacement = %#v, want disabled custom registration", registration.Config)
		}
		if got := registration.Config.DisabledReason; got != managedconfig.MCPDisabledByRequirements {
			t.Fatalf("DisabledReason = %q, want %q", got, managedconfig.MCPDisabledByRequirements)
		}
	})

	t.Run("combined disable survives host-owned replacement", func(t *testing.T) {
		out := NewManager(nil).RuntimeConfig(deniedApps(managedconfig.MCPDisabledByExplicitAndRequirements), nil)
		registration := out.Servers[CodexAppsServerName]
		if registration.Config.Enabled {
			t.Fatal("explicit disable must keep the host-owned Apps replacement disabled")
		}
		if got := registration.Config.DisabledReason; got != managedconfig.MCPDisabledByExplicitAndRequirements {
			t.Fatalf("DisabledReason = %q, want %q", got, managedconfig.MCPDisabledByExplicitAndRequirements)
		}
	})
}
