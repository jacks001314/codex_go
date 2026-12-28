package appserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/plugin"
)

func TestActiveRemotePluginRootPrefersLocalThenRustSemverOrder(t *testing.T) {
	pluginBase := t.TempDir()
	for _, version := range []string{"1.9.0", "1.10.0", "local"} {
		if err := os.MkdirAll(filepath.Join(pluginBase, version), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", version, err)
		}
	}
	if got := activeRemotePluginRoot(pluginBase); got != filepath.Join(pluginBase, "local") {
		t.Fatalf("active root = %q, want local", got)
	}
	if err := os.RemoveAll(filepath.Join(pluginBase, "local")); err != nil {
		t.Fatalf("RemoveAll(local) error = %v", err)
	}
	if got := activeRemotePluginRoot(pluginBase); got != filepath.Join(pluginBase, "1.10.0") {
		t.Fatalf("active root = %q, want semver 1.10.0", got)
	}
}

func TestValidateCachedRemotePluginRootRequiresMatchingManifestNameLikeRust(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".codex-plugin"), 0o755); err != nil {
		t.Fatalf("MkdirAll(manifest) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".codex-plugin", "plugin.json"), []byte(`{"name":"other"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(manifest) error = %v", err)
	}
	if err := validateCachedRemotePluginRoot(root, "linear"); err == nil {
		t.Fatal("validateCachedRemotePluginRoot() error = nil, want name mismatch")
	}
	if err := os.WriteFile(filepath.Join(root, ".codex-plugin", "plugin.json"), []byte(`{"name":"linear"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(matching manifest) error = %v", err)
	}
	if err := validateCachedRemotePluginRoot(root, "linear"); err != nil {
		t.Fatalf("validateCachedRemotePluginRoot() error = %v", err)
	}
}

func TestFetchInstalledRemotePluginDetailsPaginatesAndKeepsDisabledCacheLikeRust(t *testing.T) {
	home := t.TempDir()
	writeCachedRemotePluginForTest(t, home, remoteInstalledGlobalMarketplace, "alpha")
	betaRoot := writeCachedRemotePluginForTest(t, home, remoteInstalledGlobalMarketplace, "beta")
	writeCachedRemotePluginForTest(t, home, remoteInstalledWorkspaceSharedMarketplace, "gamma")
	var requestMu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer token" || request.Header.Get("ChatGPT-Account-ID") != "account-1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if request.URL.Query().Get("includeDownloadUrls") != "true" {
			http.Error(w, "missing includeDownloadUrls", http.StatusBadRequest)
			return
		}
		scope := request.URL.Query().Get("scope")
		pageToken := request.URL.Query().Get("pageToken")
		requestMu.Lock()
		requests[scope+":"+pageToken]++
		requestMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case scope == "GLOBAL" && pageToken == "":
			_, _ = w.Write([]byte(`{"plugins":[{"id":"remote-alpha","name":"alpha","scope":"GLOBAL","enabled":true,"installed_at":"2026-07-29T01:02:03Z","status":"DISABLED_BY_ADMIN","disabled_reason":"plan_not_eligible","eligible_plan_types":["team","enterprise"],"release":{"display_name":"Alpha","description":"Alpha plugin"}}],"pagination":{"next_page_token":"next"}}`))
		case scope == "GLOBAL" && pageToken == "next":
			_, _ = w.Write([]byte(`{"plugins":[{"id":"remote-beta","name":"beta","scope":"GLOBAL","enabled":false,"release":{"display_name":"Beta","description":"Beta plugin"}}],"pagination":{"next_page_token":null}}`))
		case scope == "WORKSPACE":
			_, _ = w.Write([]byte(`{"plugins":[{"id":"remote-gamma","name":"gamma","scope":"WORKSPACE","discoverability":"PRIVATE","enabled":true,"release":{"display_name":"Gamma","description":"Gamma plugin"}}],"pagination":{"next_page_token":null}}`))
		default:
			_, _ = w.Write([]byte(`{"plugins":[],"pagination":{"next_page_token":null}}`))
		}
	}))
	defer server.Close()

	details, err := fetchInstalledRemotePluginDetails(context.Background(), server.Client(), server.URL, "token", "account-1", "tpp", home)
	if err != nil {
		t.Fatalf("fetchInstalledRemotePluginDetails() error = %v", err)
	}
	if len(details[remoteInstalledGlobalMarketplace]) != 1 || details[remoteInstalledGlobalMarketplace][0].Summary.Name != "alpha" {
		t.Fatalf("global details = %#v", details[remoteInstalledGlobalMarketplace])
	}
	alpha := details[remoteInstalledGlobalMarketplace][0].Summary
	wantInstalledAt := time.Date(2026, time.July, 29, 1, 2, 3, 0, time.UTC).Unix()
	if alpha.InstalledAt == nil || *alpha.InstalledAt != wantInstalledAt || alpha.Availability != plugin.PluginDisabledByAdmin {
		t.Fatalf("alpha install metadata = %#v", alpha)
	}
	if alpha.DisabledReason == nil || *alpha.DisabledReason != plugin.PluginPlanNotEligibleReason || alpha.EligiblePlanTypes == nil || strings.Join(*alpha.EligiblePlanTypes, ",") != "team,enterprise" {
		t.Fatalf("alpha eligibility metadata = %#v", alpha)
	}
	if len(details[remoteInstalledWorkspaceSharedMarketplace]) != 1 || details[remoteInstalledWorkspaceSharedMarketplace][0].Summary.Name != "gamma" {
		t.Fatalf("shared workspace details = %#v", details[remoteInstalledWorkspaceSharedMarketplace])
	}
	if _, err := os.Stat(betaRoot); err != nil {
		t.Fatalf("disabled installed plugin cache was removed: %v", err)
	}
	requestMu.Lock()
	defer requestMu.Unlock()
	for key, want := range map[string]int{"GLOBAL:": 1, "GLOBAL:next": 1, "USER:": 1, "WORKSPACE:": 1} {
		if requests[key] != want {
			t.Fatalf("requests = %#v, want %s=%d", requests, key, want)
		}
	}
}

func writeCachedRemotePluginForTest(t *testing.T, home string, marketplace string, name string) string {
	t.Helper()
	root := filepath.Join(home, "plugins", "cache", marketplace, name, "local")
	if err := os.MkdirAll(filepath.Join(root, ".codex-plugin"), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", name, err)
	}
	manifest := fmt.Sprintf(`{"name":%q}`, name)
	if err := os.WriteFile(filepath.Join(root, ".codex-plugin", "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("WriteFile(%s manifest) error = %v", name, err)
	}
	skillDir := filepath.Join(root, "skills", "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s skill) error = %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, SkillFilename), []byte("---\nname: demo\ndescription: Demo\n---\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%s skill) error = %v", name, err)
	}
	return root
}

// TestRemotePluginBundleStagesInsideEachMarketplaceLikeRust mirrors Rust
// #70157: staging lives inside the marketplace cache directory so activation
// renames stay on that marketplace's filesystem.
func TestRemotePluginBundleStagesInsideEachMarketplaceLikeRust(t *testing.T) {
	home := t.TempDir()
	bundle := remotePluginBundleForTest(t, "linear", "triage-issues")
	root, err := installRemotePluginBundle(home, remoteInstalledGlobalMarketplace, "linear", "1.2.3", "plugins~Plugin_linear", nil, bundle)
	if err != nil {
		t.Fatalf("installRemotePluginBundle() error = %v", err)
	}
	if root != filepath.Join(home, "plugins", "cache", remoteInstalledGlobalMarketplace, "linear", "1.2.3") {
		t.Fatalf("installed root = %q", root)
	}
	stagingRoot := filepath.Join(home, "plugins", "cache", remoteInstalledGlobalMarketplace, plugin.RemotePluginStagingDir)
	if info, err := os.Stat(stagingRoot); err != nil || !info.IsDir() {
		t.Fatalf("per-marketplace staging directory = %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", plugin.RemotePluginStagingDir)); !os.IsNotExist(err) {
		t.Fatalf("legacy shared staging directory should not be created: %v", err)
	}
	entries, err := os.ReadDir(stagingRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging directory retained temporary entries: %#v", entries)
	}
}

// TestRemotePluginBundleSymlinkedStagingOnlyBlocksItsMarketplaceLikeRust mirrors
// Rust #70157: a symlinked staging directory is rejected for its own
// marketplace while installs in another marketplace still succeed.
func TestRemotePluginBundleSymlinkedStagingOnlyBlocksItsMarketplaceLikeRust(t *testing.T) {
	home := t.TempDir()
	marketplace := filepath.Join(home, "plugins", "cache", remoteInstalledGlobalMarketplace)
	if err := os.MkdirAll(marketplace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marketplace, filepath.Join(marketplace, plugin.RemotePluginStagingDir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	bundle := remotePluginBundleForTest(t, "linear", "triage-issues")
	if _, err := installRemotePluginBundle(home, remoteInstalledGlobalMarketplace, "linear", "1.2.3", "plugins~Plugin_linear", nil, bundle); err == nil {
		t.Fatal("symlinked staging directory was accepted")
	}
	workspaceRoot, err := installRemotePluginBundle(home, remoteInstalledWorkspaceMarketplace, "linear", "1.2.3", "plugins~Plugin_linear", nil, bundle)
	if err != nil {
		t.Fatalf("workspace marketplace install error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspaceRoot, ".codex-plugin", "plugin.json")); err != nil {
		t.Fatalf("workspace plugin was not extracted: %v", err)
	}
}
