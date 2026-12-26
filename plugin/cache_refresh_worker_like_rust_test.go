package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitForCacheRefreshCondition(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func writeLocalMarketplaceFixture(t *testing.T, root, marketplaceName, pluginName, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	pluginRoot := filepath.Join(root, pluginName)
	if err := os.MkdirAll(filepath.Join(pluginRoot, ".codex-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]string{"name": pluginName, "version": version})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, ".codex-plugin", "plugin.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".agents", "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	marketplace := `{
  "name": "` + marketplaceName + `",
  "plugins": [{
    "name": "` + pluginName + `",
    "source": {"source": "local", "path": "./` + pluginName + `"}
  }]
}`
	if err := os.WriteFile(filepath.Join(root, ".agents", "plugins", "marketplace.json"), []byte(marketplace), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeLivePluginVersion(t *testing.T, root, pluginName, version string) {
	t.Helper()
	manifest, err := json.Marshal(map[string]string{"name": pluginName, "version": version})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, pluginName, ".codex-plugin", "plugin.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNonCuratedPluginCacheRefreshPreservesManualPriorityLikeRust(t *testing.T) {
	for _, manualFirst := range []bool{true, false} {
		name := "background_first"
		if manualFirst {
			name = "manual_first"
		}
		t.Run(name, func(t *testing.T) {
			codexHome := t.TempDir()
			marketplaceRoot := t.TempDir()
			writeLocalMarketplaceFixture(t, marketplaceRoot, "debug", "sample-plugin", "1.0.0")
			values := map[string]any{
				"plugins": map[string]any{
					"sample-plugin@debug": map[string]any{"enabled": true},
				},
			}
			reload := func() (map[string]any, error) { return values, nil }
			service := NewPluginService()
			service.SetCodexHome(codexHome)
			scopes := []MarketplaceConfigScope{{CWD: marketplaceRoot, Values: values, Reload: reload}}
			states := ConfiguredPluginStatesFromValues(values)

			state := service.cacheRefreshState()
			state.mu.Lock()
			state.inFlight = true
			state.mu.Unlock()

			var manualResult chan bool
			if manualFirst {
				manualResult = make(chan bool, 1)
				go func() {
					manualResult <- service.RefreshNonCuratedPluginCacheForScopes(scopes, states)
				}()
				waitForCacheRefreshCondition(t, 3*time.Second, func() bool {
					state.mu.Lock()
					defer state.mu.Unlock()
					return state.pendingRequest != nil
				})
			}

			var changesMu sync.Mutex
			var changes []EffectivePluginsChange
			callback := func(change EffectivePluginsChange) {
				changesMu.Lock()
				changes = append(changes, change)
				changesMu.Unlock()
			}
			service.StartNonCuratedCacheRefreshForScopes(scopes, states, callback)

			if !manualFirst {
				manualResult = make(chan bool, 1)
				go func() {
					manualResult <- service.RefreshNonCuratedPluginCacheForScopes(scopes, states)
				}()
				waitForCacheRefreshCondition(t, 3*time.Second, func() bool {
					state.mu.Lock()
					defer state.mu.Unlock()
					return state.pendingRequest != nil && len(state.completionWaiters) > 0
				})
			}

			state.mu.Lock()
			pending := state.pendingRequest
			if pending == nil || pending.GitMode != PluginGitManual {
				state.mu.Unlock()
				t.Fatalf("pending request = %#v, want manual Git mode", pending)
			}
			state.inFlight = false
			state.mu.Unlock()
			go service.runNonCuratedPluginCacheRefreshLoop()

			select {
			case changed := <-manualResult:
				if !changed {
					t.Fatal("manual refresh did not report a cache change")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("manual refresh did not complete")
			}
			waitForCacheRefreshCondition(t, 5*time.Second, func() bool {
				changesMu.Lock()
				defer changesMu.Unlock()
				return len(changes) == 1
			})
			changesMu.Lock()
			if !changes[0].ManualRefreshPending {
				t.Fatalf("change = %#v, want manual refresh pending", changes[0])
			}
			changesMu.Unlock()
			time.Sleep(100 * time.Millisecond)
			changesMu.Lock()
			if len(changes) != 1 {
				changesMu.Unlock()
				t.Fatalf("notification count = %d, want 1", len(changes))
			}
			changesMu.Unlock()

			// A following ordinary background list must reuse the successful
			// refresh instead of downloading or installing again.
			if service.StartNonCuratedCacheRefreshForScopes(scopes, states, nil) {
				t.Fatal("ordinary background list started another refresh after a successful one")
			}
			state.mu.Lock()
			if state.inFlight || state.pendingRequest != nil {
				state.mu.Unlock()
				t.Fatalf("refresh state not idle: inFlight=%v pending=%#v", state.inFlight, state.pendingRequest)
			}
			state.pendingRequest = state.lastRefreshed
			state.inFlight = true
			state.mu.Unlock()

			writeLivePluginVersion(t, marketplaceRoot, "sample-plugin", "2.0.0")
			service.StartNonCuratedCacheRefreshForScopes(scopes, states, nil)
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.pendingRequest == nil || state.pendingRequest.GitMode != PluginGitAutomatic {
				t.Fatalf("upgrade pending request = %#v, want automatic Git mode", state.pendingRequest)
			}
			if len(state.pendingRequest.ConfiguredPluginSources) != 1 ||
				stringPtrValue(state.pendingRequest.ConfiguredPluginSources[0].LocalVersion) != "2.0.0" {
				t.Fatalf("upgrade local version = %#v, want 2.0.0", state.pendingRequest.ConfiguredPluginSources)
			}
		})
	}
}

func TestRefreshNonCuratedPluginCacheInstallsMissingVersionOnceLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	repoRoot := t.TempDir()
	writeLocalMarketplaceFixture(t, repoRoot, "debug", "sample-plugin", "1.2.3")
	service := NewPluginService()
	service.SetCodexHome(codexHome)
	request := NonCuratedCacheRefreshRequest{
		Roots: []string{filepath.Join(repoRoot, ".agents", "plugins", "marketplace.json")},
		ConfiguredPluginSources: []NonCuratedPluginSource{{
			MarketplacePath: filepath.Join(repoRoot, ".agents", "plugins", "marketplace.json"),
			PluginKey:       "sample-plugin@debug",
			Source:          PluginSource{Type: "local", Path: filepath.Join(repoRoot, "sample-plugin")},
		}},
		Mode:    NonCuratedCacheRefreshIfVersionChanged,
		GitMode: PluginGitAutomatic,
	}
	if !service.RefreshNonCuratedPluginCache(request) {
		t.Fatal("first refresh did not report a cache change")
	}
	manifest := filepath.Join(codexHome, PluginsCacheDir, "debug", "sample-plugin", "1.2.3", ".codex-plugin", "plugin.json")
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("missing cached manifest %s: %v", manifest, err)
	}
	if !strings.Contains(string(data), `"version":"1.2.3"`) && !strings.Contains(string(data), `"version": "1.2.3"`) {
		t.Fatalf("cached manifest = %s, want 1.2.3", data)
	}
	if service.RefreshNonCuratedPluginCache(request) {
		t.Fatal("second refresh reported a change for the same active version")
	}
}
