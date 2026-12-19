package appserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/plugin"
)

func TestRuntimeRouterRemotePluginInstallMaterializesBeforeMutationAndUsesCanonicalMarketplace(t *testing.T) {
	t.Setenv("CODEX_TEST_ALLOW_HTTP_REMOTE_PLUGIN_BUNDLE_DOWNLOADS", "1")
	home := canonicalTempDir(t)
	cwd := canonicalTempDir(t)
	bundle := remotePluginBundleForTest(t, "linear", "triage-issues")
	var installRequests int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ps/plugins/remote~Plugin_linear":
			if r.URL.Query().Get("includeDownloadUrls") != "true" {
				t.Errorf("detail query = %q", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{"id":"remote~Plugin_linear","name":"linear","scope":"GLOBAL","installation_policy":"AVAILABLE","authentication_policy":"ON_INSTALL","status":"AVAILABLE","release":{"version":"1.2.3","display_name":"Linear","description":"Track work","bundle_download_url":%q,"app_ids":["calendar"],"interface":{"short_description":"Track work"}}}`, server.URL+"/bundle.tar.gz")
		case "/bundle.tar.gz":
			_, _ = w.Write(bundle)
		case "/ps/plugins/remote~Plugin_linear/install":
			installRequests++
			if r.Method != http.MethodPost || r.URL.Query().Get("includeAppsNeedingAuth") != "true" {
				t.Errorf("install request = %s %q", r.Method, r.URL.RawQuery)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode install body: %v", err)
			}
			if body["install_attempt_id"] != "attempt-7" {
				t.Errorf("install attempt = %q", body["install_attempt_id"])
			}
			if _, err := os.Stat(filepath.Join(home, "plugins", "cache", remoteInstalledGlobalMarketplace, "linear", "1.2.3", ".codex-plugin", "plugin.json")); err != nil {
				t.Errorf("bundle was not materialized before install mutation: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"remote~Plugin_linear","enabled":true,"app_ids_needing_auth":["calendar"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := os.WriteFile(config.ConfigPath(home), []byte(fmt.Sprintf("chatgpt_base_url = %q\n\n[features]\nplugins = true\napps = true\n", server.URL)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	account := auth.NewAccountManager()
	if _, err := account.Login(&auth.LoginAccountParams{Type: "chatgptAuthTokens", AccessToken: "token", ChatGPTAccountID: "account-1"}); err != nil {
		t.Fatalf("login: %v", err)
	}
	plugins := plugin.NewPluginService()
	plugins.SetCodexHome(home)
	router := NewRuntimeRouter(RuntimeServices{DefaultCWD: cwd, Config: config.NewConfigService(home), Account: account, AccountHTTP: server.Client(), Plugins: plugins, Skills: NewSkillsService(nil)})
	t.Cleanup(func() { _ = router.Close() })
	response := router.Handle(requestWithParams(t, IntID(1), MethodPluginInstall, plugin.PluginInstallParams{
		RemoteMarketplaceName: "caller-marketplace-is-ignored", PluginName: "remote~Plugin_linear", InstallAttemptID: "attempt-7",
	}))
	if response.Error != nil {
		t.Fatalf("plugin/install error = %+v", response.Error)
	}
	result, ok := response.Result.(*plugin.PluginInstallResponse)
	if !ok || result.AuthPolicy != plugin.AuthOnInstall || len(result.AppsNeedingAuth) != 1 || result.AppsNeedingAuth[0].ID != "calendar" {
		t.Fatalf("plugin/install response = %#v", response.Result)
	}
	if installRequests != 1 {
		t.Fatalf("install requests = %d, want 1", installRequests)
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", "cache", remoteInstalledWorkspaceSharedMarketplace, "linear")); !os.IsNotExist(err) {
		t.Fatalf("caller marketplace was used for cache: %v", err)
	}
}

func TestRuntimeRouterRemotePluginInstallBackendFailureKeepsMaterializedCache(t *testing.T) {
	t.Setenv("CODEX_TEST_ALLOW_HTTP_REMOTE_PLUGIN_BUNDLE_DOWNLOADS", "1")
	home := canonicalTempDir(t)
	cwd := canonicalTempDir(t)
	bundle := remotePluginBundleForTest(t, "linear", "triage-issues")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ps/plugins/remote-backend":
			fmt.Fprintf(w, `{"id":"remote-backend","name":"linear","scope":"GLOBAL","installation_policy":"AVAILABLE","authentication_policy":"ON_USE","status":"AVAILABLE","release":{"version":"1.2.3","display_name":"Linear","bundle_download_url":%q}}`, server.URL+"/bundle.tar.gz")
		case "/bundle.tar.gz":
			_, _ = w.Write(bundle)
		case "/ps/plugins/remote-backend/install":
			http.Error(w, "temporarily unavailable", http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := os.WriteFile(config.ConfigPath(home), []byte(fmt.Sprintf("chatgpt_base_url = %q\n\n[features]\nplugins = true\n", server.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	account := auth.NewAccountManager()
	if _, err := account.Login(&auth.LoginAccountParams{Type: "chatgptAuthTokens", AccessToken: "token", ChatGPTAccountID: "account-1"}); err != nil {
		t.Fatal(err)
	}
	plugins := plugin.NewPluginService()
	plugins.SetCodexHome(home)
	router := NewRuntimeRouter(RuntimeServices{DefaultCWD: cwd, Config: config.NewConfigService(home), Account: account, AccountHTTP: server.Client(), Plugins: plugins})
	response := router.Handle(requestWithParams(t, IntID(1), MethodPluginInstall, plugin.PluginInstallParams{RemoteMarketplaceName: "openai-curated-remote", PluginName: "remote-backend"}))
	if response.Error == nil {
		t.Fatal("backend failure unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", "cache", remoteInstalledGlobalMarketplace, "linear", "1.2.3", ".codex-plugin", "plugin.json")); err != nil {
		t.Fatalf("materialized cache was removed after backend failure: %v", err)
	}
}

func TestRuntimeRouterRemotePluginInstallDownloadFailureNeverCallsBackend(t *testing.T) {
	t.Setenv("CODEX_TEST_ALLOW_HTTP_REMOTE_PLUGIN_BUNDLE_DOWNLOADS", "1")
	home := canonicalTempDir(t)
	cwd := canonicalTempDir(t)
	var installCalls int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ps/plugins/remote-missing":
			fmt.Fprintf(w, `{"id":"remote-missing","name":"linear","scope":"GLOBAL","installation_policy":"AVAILABLE","authentication_policy":"ON_USE","status":"AVAILABLE","release":{"version":"1.2.3","display_name":"Linear","bundle_download_url":%q}}`, server.URL+"/missing.tar.gz")
		case "/missing.tar.gz":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case "/ps/plugins/remote-missing/install":
			installCalls++
			_, _ = w.Write([]byte(`{"id":"remote-missing","enabled":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := os.WriteFile(config.ConfigPath(home), []byte(fmt.Sprintf("chatgpt_base_url = %q\n\n[features]\nplugins = true\n", server.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	account := auth.NewAccountManager()
	if _, err := account.Login(&auth.LoginAccountParams{Type: "chatgptAuthTokens", AccessToken: "token", ChatGPTAccountID: "account-1"}); err != nil {
		t.Fatal(err)
	}
	plugins := plugin.NewPluginService()
	plugins.SetCodexHome(home)
	router := NewRuntimeRouter(RuntimeServices{DefaultCWD: cwd, Config: config.NewConfigService(home), Account: account, AccountHTTP: server.Client(), Plugins: plugins})
	response := router.Handle(requestWithParams(t, IntID(1), MethodPluginInstall, plugin.PluginInstallParams{RemoteMarketplaceName: "openai-curated-remote", PluginName: "remote-missing"}))
	if response.Error == nil {
		t.Fatal("download failure unexpectedly succeeded")
	}
	if installCalls != 0 {
		t.Fatalf("backend install calls = %d, want 0", installCalls)
	}
}
