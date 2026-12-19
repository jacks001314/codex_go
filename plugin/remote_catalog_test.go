package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
)

func TestRemoteCatalogScopeMarketplaceMappingLikeRust(t *testing.T) {
	cases := map[string]string{
		RemoteCatalogScopeGlobal:    RemoteGlobalMarketplaceName,
		RemoteCatalogScopeUser:      "created-by-me-remote",
		RemoteCatalogScopeWorkspace: "workspace-directory",
	}
	for scope, marketplace := range cases {
		if got := RemoteMarketplaceNameForScope(scope); got != marketplace {
			t.Fatalf("RemoteMarketplaceNameForScope(%q) = %q, want %q", scope, got, marketplace)
		}
		back, ok := RemoteCatalogScopeForMarketplace(marketplace)
		if !ok || back != scope {
			t.Fatalf("RemoteCatalogScopeForMarketplace(%q) = %q/%v", marketplace, back, ok)
		}
	}
	if _, ok := RemoteCatalogScopeForMarketplace("local"); ok {
		t.Fatal("local marketplace resolved as remote")
	}
}

func TestFetchRemoteCatalogPluginsPagesAndCachesLikeRust(t *testing.T) {
	var requests atomic.Int32
	var expectedSKU atomic.Value
	expectedSKU.Store("tpp")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("Authorization") != "Bearer token" || request.Header.Get("ChatGPT-Account-ID") != "account" {
			t.Errorf("headers = %#v", request.Header)
		}
		if got, want := request.Header.Get("OAI-Product-Sku"), expectedSKU.Load().(string); got != want {
			t.Errorf("product sku header = %q, want %q", got, want)
		}
		if request.URL.Query().Get("scope") != RemoteCatalogScopeGlobal || request.URL.Query().Get("collection") != "beta" {
			t.Errorf("query = %s", request.URL.RawQuery)
		}
		page := map[string]any{}
		if request.URL.Query().Get("pageToken") == "" {
			page = map[string]any{
				"plugins": []any{map[string]any{
					"id": "remote-1", "name": "sample", "scope": "GLOBAL",
					"installation_policy": "AVAILABLE", "authentication_policy": "ON_USE", "status": "AVAILABLE",
					"release": map[string]any{"version": "1.2.3", "display_name": "Sample", "description": "desc"},
				}},
				"pagination": map[string]any{"next_page_token": "next"},
			}
		} else {
			page = map[string]any{
				"plugins": []any{map[string]any{
					"id": "remote-2", "name": "second", "scope": "GLOBAL",
					"installation_policy": "AVAILABLE", "authentication_policy": "ON_INSTALL", "status": "DISABLED_BY_ADMIN",
					"release": map[string]any{"version": "2.0.0", "display_name": "Second", "description": "desc"},
				}},
				"pagination": map[string]any{},
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer server.Close()
	home := t.TempDir()
	options := &RemoteCatalogOptions{
		BaseURL: server.URL, AccessToken: "token", AccountID: "account",
		ProductSKU: "tpp", Scope: RemoteCatalogScopeGlobal, Collection: "beta", CodexHome: home,
	}
	plugins, err := FetchRemoteCatalogPlugins(context.Background(), options)
	if err != nil {
		t.Fatalf("FetchRemoteCatalogPlugins() error = %v", err)
	}
	if len(plugins) != 2 || plugins[0].ID != "remote-1" || plugins[1].ID != "remote-2" || plugins[1].Availability != PluginDisabledByAdmin {
		t.Fatalf("plugins = %#v", plugins)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
	if _, err := FetchRemoteCatalogPlugins(context.Background(), options); err != nil {
		t.Fatalf("cached FetchRemoteCatalogPlugins() error = %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("cached requests = %d, want 2", got)
	}
	options.ForceRefresh = true
	if _, err := FetchRemoteCatalogPlugins(context.Background(), options); err != nil {
		t.Fatalf("forced FetchRemoteCatalogPlugins() error = %v", err)
	}
	if got := requests.Load(); got != 4 {
		t.Fatalf("forced requests = %d, want 4", got)
	}
	options.ForceRefresh = false
	options.ProductSKU = "team"
	expectedSKU.Store("team")
	if _, err := FetchRemoteCatalogPlugins(context.Background(), options); err != nil {
		t.Fatalf("FetchRemoteCatalogPlugins() after SKU change error = %v", err)
	}
	if got := requests.Load(); got != 6 {
		t.Fatalf("requests after SKU change = %d, want 6", got)
	}
}

func TestRemotePluginMutationsLikeRust(t *testing.T) {
	var installed, uninstalled bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("OAI-Product-Sku") != "tpp" {
			t.Errorf("product sku header = %q", request.Header.Get("OAI-Product-Sku"))
		}
		switch request.URL.Path {
		case "/ps/plugins/remote-1/install":
			installed = true
			if request.Method != http.MethodPost || request.URL.Query().Get("includeAppsNeedingAuth") != "true" {
				t.Errorf("install request = %s %s", request.Method, request.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "remote-1", "enabled": true, "app_ids_needing_auth": []string{"app-1"}})
		case "/ps/plugins/remote-1/uninstall":
			uninstalled = true
			if request.Method != http.MethodPost {
				t.Errorf("uninstall method = %s", request.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "remote-1", "enabled": false})
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()
	options := &RemoteCatalogOptions{BaseURL: server.URL, AccessToken: "token", ProductSKU: "tpp"}
	apps, err := InstallRemotePluginMutation(context.Background(), options, "remote-1")
	if err != nil || len(apps) != 1 || apps[0] != "app-1" {
		t.Fatalf("install = %#v, %v", apps, err)
	}
	if err := UninstallRemotePluginMutation(context.Background(), options, "remote-1"); err != nil {
		t.Fatalf("uninstall error = %v", err)
	}
	if !installed || !uninstalled {
		t.Fatalf("installed=%v uninstalled=%v", installed, uninstalled)
	}
}

func TestCanonicalRemoteMarketplaceNameUsesServiceScopeAndDiscoverability(t *testing.T) {
	cases := []struct {
		name            string
		plugin          RemoteCatalogPlugin
		wantMarketplace string
		wantError       bool
	}{
		{name: "global", plugin: RemoteCatalogPlugin{Scope: "GLOBAL"}, wantMarketplace: RemoteGlobalMarketplaceName},
		{name: "user", plugin: RemoteCatalogPlugin{Scope: "USER"}, wantMarketplace: RemoteCreatedByMeMarketplaceName},
		{name: "workspace listed", plugin: RemoteCatalogPlugin{Scope: "WORKSPACE", Discoverability: "LISTED"}, wantMarketplace: RemoteWorkspaceMarketplaceName},
		{name: "workspace private", plugin: RemoteCatalogPlugin{Scope: "WORKSPACE", Discoverability: "PRIVATE"}, wantMarketplace: RemoteWorkspaceSharedWithMeMarketplace},
		{name: "workspace unlisted", plugin: RemoteCatalogPlugin{Scope: "WORKSPACE", Discoverability: "UNLISTED"}, wantMarketplace: RemoteWorkspaceSharedWithMeMarketplace},
		{name: "workspace missing discoverability", plugin: RemoteCatalogPlugin{ID: "remote-1", Scope: "WORKSPACE"}, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalRemoteMarketplaceName(tc.plugin)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil || got != tc.wantMarketplace {
				t.Fatalf("CanonicalRemoteMarketplaceName() = %q, %v; want %q", got, err, tc.wantMarketplace)
			}
		})
	}
}

func TestRemotePluginInstallMutationPreservesAttemptIDAndAppListShape(t *testing.T) {
	for _, tc := range []struct {
		name      string
		response  string
		wantNil   bool
		wantEmpty bool
		wantApps  []string
	}{
		{name: "omitted", response: `{"id":"remote-1","enabled":true}`, wantNil: true},
		{name: "empty", response: `{"id":"remote-1","enabled":true,"app_ids_needing_auth":[]}`, wantEmpty: true},
		{name: "nonempty", response: `{"id":"remote-1","enabled":true,"app_ids_needing_auth":["app-1","app-2"]}`, wantApps: []string{"app-1", "app-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Content-Type") != "application/json" {
					t.Errorf("Content-Type = %q", request.Header.Get("Content-Type"))
				}
				var body map[string]string
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				if body["install_attempt_id"] != "attempt-7" {
					t.Fatalf("install_attempt_id = %q", body["install_attempt_id"])
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			defer server.Close()
			result, err := InstallRemotePluginMutationWithResult(context.Background(), &RemoteCatalogOptions{BaseURL: server.URL, AccessToken: "token"}, "remote-1", "attempt-7")
			if err != nil {
				t.Fatalf("install error = %v", err)
			}
			if tc.wantNil && result.AppsNeedingAuth != nil {
				t.Fatalf("apps = %#v, want nil", result.AppsNeedingAuth)
			}
			if tc.wantEmpty && (result.AppsNeedingAuth == nil || len(result.AppsNeedingAuth) != 0) {
				t.Fatalf("apps = %#v, want non-nil empty", result.AppsNeedingAuth)
			}
			if tc.wantApps != nil && (len(result.AppsNeedingAuth) != len(tc.wantApps) || result.AppsNeedingAuth[0] != tc.wantApps[0] || result.AppsNeedingAuth[1] != tc.wantApps[1]) {
				t.Fatalf("apps = %#v, want %#v", result.AppsNeedingAuth, tc.wantApps)
			}
		})
	}
}

func TestRemotePluginInstallMutationRejectsMissingIdentityOrEnabled(t *testing.T) {
	for _, response := range []string{`{}`, `{"id":"remote-1"}`, `{"id":"other","enabled":true}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) { _, _ = w.Write([]byte(response)) }))
		_, err := InstallRemotePluginMutation(context.Background(), &RemoteCatalogOptions{BaseURL: server.URL, AccessToken: "token"}, "remote-1")
		server.Close()
		if err == nil {
			t.Fatalf("response %s unexpectedly succeeded", response)
		}
	}
}

func TestBuildRemoteInstalledPluginDetailLoadsManifestComponents(t *testing.T) {
	home := t.TempDir()
	root := home + "/plugins/cache/openai-curated-remote/linear/1.2.3"
	if err := os.MkdirAll(root+"/.codex-plugin", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root+"/skills/triage", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/.codex-plugin/plugin.json", []byte(`{"name":"linear","version":"1.2.3","description":"manifest desc","interface":{"short_description":"linear"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/skills/triage/SKILL.md", []byte("---\nname: triage\ndescription: Triage\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	version := "1.2.3"
	detail, err := BuildRemoteInstalledPluginDetail(RemoteCatalogPlugin{ID: "remote-linear", Name: "linear", Scope: "GLOBAL", Availability: PluginAvailable, InstallationPolicy: InstallAllowed, AuthenticationPolicy: AuthOnInstall, Release: RemoteCatalogRelease{Version: &version, DisplayName: "Linear"}}, RemoteGlobalMarketplaceName, root)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Summary.RemotePluginID != "remote-linear" || detail.Summary.MarketplaceName != RemoteGlobalMarketplaceName || !detail.Summary.Installed || !detail.Summary.Enabled || !detail.Summary.HasSkills {
		t.Fatalf("detail = %#v", detail.Summary)
	}
	if len(detail.Skills) != 1 || detail.Skills[0].Name != "triage" || detail.ManifestPath == "" {
		t.Fatalf("skills = %#v manifest=%q", detail.Skills, detail.ManifestPath)
	}
}
