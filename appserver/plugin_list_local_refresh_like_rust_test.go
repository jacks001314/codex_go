package appserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/plugin"
)

func writeJSONFileForPluginRefreshTest(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeLocalPluginSourceForRefreshTest(t *testing.T, root, pluginName, version string) {
	t.Helper()
	writeJSONFileForPluginRefreshTest(t, filepath.Join(root, pluginName, ".codex-plugin", "plugin.json"), map[string]string{
		"name":    pluginName,
		"version": version,
	})
}

func writeLocalMarketplaceForRefreshTest(t *testing.T, root, marketplaceName, pluginName string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSONFileForPluginRefreshTest(t, filepath.Join(root, ".agents", "plugins", "marketplace.json"), map[string]any{
		"name": marketplaceName,
		"plugins": []map[string]any{{
			"name": pluginName,
			"source": map[string]string{
				"source": "local",
				"path":   "./" + pluginName,
			},
		}},
	})
}

func writeInstalledPluginCacheForRefreshTest(t *testing.T, home, marketplaceName, pluginName, version string) string {
	t.Helper()
	root := filepath.Join(home, "plugins", "cache", marketplaceName, pluginName, version)
	writeJSONFileForPluginRefreshTest(t, filepath.Join(root, ".codex-plugin", "plugin.json"), map[string]string{
		"name": pluginName,
	})
	return root
}

func trustProjectForPluginRefreshTest(t *testing.T, home, repo string) {
	t.Helper()
	canonical := filepath.Clean(repo)
	escaped := strings.ReplaceAll(canonical, `\`, `\\`)
	path := config.ConfigPath(home)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, `[projects."`+escaped+`"]`) {
		body += "\n[projects.\"" + escaped + "\"]\ntrust_level = \"trusted\"\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func findMarketplacePluginForRefreshTest(t *testing.T, response *plugin.PluginListResponse, marketplaceName, pluginName string) plugin.PluginSummary {
	t.Helper()
	for _, marketplace := range response.Marketplaces {
		if marketplace.Name != marketplaceName {
			continue
		}
		for _, candidate := range marketplace.Plugins {
			if candidate.Name == pluginName {
				return candidate
			}
		}
	}
	t.Fatalf("marketplace %q plugin %q not found in %#v", marketplaceName, pluginName, response.Marketplaces)
	return plugin.PluginSummary{}
}

func TestPluginListForceRefetchWaitsForSamePathLocalPluginUpgradeLikeRust(t *testing.T) {
	home := t.TempDir()
	marketplaceRoot := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeLocalMarketplaceForRefreshTest(t, marketplaceRoot, "sample-marketplace", "sample-plugin")
	writeLocalPluginSourceForRefreshTest(t, marketplaceRoot, "sample-plugin", "1.0.0")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`[features]
plugins = true
remote_plugin = false

[plugins."sample-plugin@sample-marketplace"]
enabled = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeInstalledPluginCacheForRefreshTest(t, home, "sample-marketplace", "sample-plugin", "1.0.0")

	router := NewRuntimeRouter(RuntimeServices{
		Config:  config.NewConfigService(home),
		Plugins: plugin.NewPluginService(),
	})
	defer closeNotificationTestRouter(t, router)

	list := func(force bool) *plugin.PluginListResponse {
		t.Helper()
		response := router.Handle(requestWithParams(t, IntID(1), MethodPluginList, plugin.PluginListParams{
			CWDs:             []string{marketplaceRoot},
			MarketplaceKinds: []string{"local"},
			ForceRefetch:     force,
		}))
		if response.Error != nil {
			t.Fatalf("plugin/list error = %+v", response.Error)
		}
		return response.Result.(*plugin.PluginListResponse)
	}

	initial := list(true)
	initialPlugin := findMarketplacePluginForRefreshTest(t, initial, "sample-marketplace", "sample-plugin")
	if !initialPlugin.Installed || !initialPlugin.Enabled || stringValueForRefreshTest(initialPlugin.LocalVersion) != "1.0.0" {
		t.Fatalf("initial plugin = %#v", initialPlugin)
	}

	writeLocalPluginSourceForRefreshTest(t, marketplaceRoot, "sample-plugin", "1.1.0")
	upgraded := list(true)
	upgradedPlugin := findMarketplacePluginForRefreshTest(t, upgraded, "sample-marketplace", "sample-plugin")
	if !upgradedPlugin.Installed || !upgradedPlugin.Enabled || stringValueForRefreshTest(upgradedPlugin.LocalVersion) != "1.1.0" {
		t.Fatalf("upgraded plugin = %#v", upgradedPlugin)
	}
	cachedRoot := filepath.Join(home, "plugins", "cache", "sample-marketplace", "sample-plugin")
	manifestPath := filepath.Join(cachedRoot, "1.1.0", ".codex-plugin", "plugin.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("force refetch did not install newer version before responding: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil || manifest["version"] != "1.1.0" {
		t.Fatalf("cached manifest = %s, err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(cachedRoot, "1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("superseded 1.0.0 cache still exists: %v", err)
	}
}

func stringValueForRefreshTest(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func TestPluginListBackgroundRefreshNotifiesAndUpdatesInstalledLikeRust(t *testing.T) {
	home := t.TempDir()
	marketplaceRoot := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeLocalMarketplaceForRefreshTest(t, marketplaceRoot, "sample-marketplace", "sample-plugin")
	writeLocalPluginSourceForRefreshTest(t, marketplaceRoot, "sample-plugin", "1.0.0")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`[features]
plugins = true
remote_plugin = false

[plugins."sample-plugin@sample-marketplace"]
enabled = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeInstalledPluginCacheForRefreshTest(t, home, "sample-marketplace", "sample-plugin", "1.0.0")
	router := NewRuntimeRouter(RuntimeServices{
		Config:  config.NewConfigService(home),
		Plugins: plugin.NewPluginService(),
	})
	defer closeNotificationTestRouter(t, router)
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)

	response := router.Handle(requestWithParams(t, IntID(1), MethodPluginList, plugin.PluginListParams{
		CWDs:             []string{marketplaceRoot},
		MarketplaceKinds: []string{"local"},
	}))
	if response.Error != nil {
		t.Fatalf("plugin/list error = %+v", response.Error)
	}
	initial := response.Result.(*plugin.PluginListResponse)
	pluginSummary := findMarketplacePluginForRefreshTest(t, initial, "sample-marketplace", "sample-plugin")
	if stringValueForRefreshTest(pluginSummary.LocalVersion) != "1.0.0" {
		t.Fatalf("background response should be the old snapshot, got %#v", pluginSummary)
	}

	writeLocalPluginSourceForRefreshTest(t, marketplaceRoot, "sample-plugin", "1.1.0")
	response = router.Handle(requestWithParams(t, IntID(2), MethodPluginList, plugin.PluginListParams{
		CWDs:             []string{marketplaceRoot},
		MarketplaceKinds: []string{"local"},
	}))
	if response.Error != nil {
		t.Fatalf("plugin/list refresh error = %+v", response.Error)
	}
	waitForNotificationMethod(t, sink, NotificationSkillsChanged)
	manifestPath := filepath.Join(home, "plugins", "cache", "sample-marketplace", "sample-plugin", "1.1.0", ".codex-plugin", "plugin.json")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(manifestPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh did not install 1.1.0 after skills/changed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	installed := router.Handle(requestWithParams(t, IntID(3), MethodPluginInstalled, plugin.PluginInstalledParams{
		CWDs: []string{marketplaceRoot},
	}))
	if installed.Error != nil {
		t.Fatalf("plugin/installed error = %+v", installed.Error)
	}
	found := false
	for _, marketplace := range installed.Result.(*plugin.PluginInstalledResponse).Marketplaces {
		for _, candidate := range marketplace.Plugins {
			if candidate.ID == "sample-plugin@sample-marketplace" {
				found = true
				if stringValueForRefreshTest(candidate.LocalVersion) != "1.1.0" {
					t.Fatalf("installed plugin version = %#v, want 1.1.0", candidate)
				}
			}
		}
	}
	if !found {
		t.Fatalf("installed plugin missing: %#v", installed.Result)
	}
}

func TestPluginListRefreshesPluginsFromEachCWDLikeRust(t *testing.T) {
	type scenario string
	const (
		distinct             scenario = "distinct"
		duplicate            scenario = "duplicate"
		duplicateLaterConfig scenario = "duplicate-later-config"
	)
	cases := []struct {
		force      bool
		homeEnable bool
		scenario   scenario
	}{
		{true, true, distinct},
		{false, true, distinct},
		{true, false, distinct},
		{false, false, distinct},
		{true, true, duplicate},
		{false, true, duplicate},
		{true, true, duplicateLaterConfig},
		{false, true, duplicateLaterConfig},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("force=%v/home=%v/%s", tc.force, tc.homeEnable, tc.scenario)
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			workspace := t.TempDir()
			repos := []string{filepath.Join(workspace, "z_repo"), filepath.Join(workspace, "a_repo")}
			names := []string{"first", "second"}
			if tc.scenario != distinct {
				names = []string{"first", "first"}
			}
			versions := []string{"1.1.0", "2.0.0"}
			var userConfig strings.Builder
			userConfig.WriteString(fmt.Sprintf("[features]\nplugins = %v\n", tc.homeEnable))
			for i, repo := range repos {
				writeLocalMarketplaceForRefreshTest(t, repo, names[i], "sample")
				writeLocalPluginSourceForRefreshTest(t, repo, "sample", versions[i])
				if err := os.MkdirAll(filepath.Join(repo, ".gcode"), 0o755); err != nil {
					t.Fatal(err)
				}
				pluginConfig := fmt.Sprintf("[plugins.\"sample@%s\"]\nenabled = true\n", names[i])
				if tc.scenario == duplicateLaterConfig && i == 0 {
					pluginConfig = ""
				}
				if err := os.WriteFile(filepath.Join(repo, ".gcode", "config.toml"), []byte("[features]\nplugins = true\n"+pluginConfig), 0o600); err != nil {
					t.Fatal(err)
				}
				escaped := strings.ReplaceAll(filepath.Clean(repo), `\`, `\\`)
				userConfig.WriteString("\n[projects.\"" + escaped + "\"]\ntrust_level = \"trusted\"\n")
				writeInstalledPluginCacheForRefreshTest(t, home, names[i], "sample", "1.0.0")
			}
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(userConfig.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			router := NewRuntimeRouter(RuntimeServices{
				Config:  config.NewConfigService(home),
				Plugins: plugin.NewPluginService(),
			})
			defer closeNotificationTestRouter(t, router)
			sink := NewNotificationBuffer()
			router.SetNotificationSink(sink)
			list := router.Handle(requestWithParams(t, IntID(1), MethodPluginList, plugin.PluginListParams{
				CWDs:             repos,
				MarketplaceKinds: []string{"local"},
				ForceRefetch:     tc.force,
			}))
			if list.Error != nil {
				t.Fatalf("plugin/list error = %+v", list.Error)
			}
			response := list.Result.(*plugin.PluginListResponse)
			if len(response.MarketplaceLoadErrors) != 0 {
				t.Fatalf("load errors = %#v", response.MarketplaceLoadErrors)
			}
			if !tc.force {
				waitForNotificationMethod(t, sink, NotificationSkillsChanged)
			}
			expected := 2
			if tc.scenario != distinct {
				expected = 1
			}
			for i := 0; i < expected; i++ {
				marketplaceName := names[i]
				summary := findMarketplacePluginForRefreshTest(t, response, marketplaceName, "sample")
				if !summary.Installed || !summary.Enabled {
					t.Fatalf("marketplace %s summary = %#v, want installed+enabled", marketplaceName, summary)
				}
				wantVersion := versions[i]
				if !tc.force {
					wantVersion = "1.0.0"
				}
				if stringValueForRefreshTest(summary.LocalVersion) != wantVersion {
					t.Fatalf("marketplace %s localVersion = %q, want %q", marketplaceName, stringValueForRefreshTest(summary.LocalVersion), wantVersion)
				}
				if summary.InstalledPath == nil || !strings.HasSuffix(filepath.ToSlash(*summary.InstalledPath), "/"+wantVersion) {
					t.Fatalf("marketplace %s installedPath = %v, want version suffix %s", marketplaceName, summary.InstalledPath, wantVersion)
				}
				manifestPath := filepath.Join(home, "plugins", "cache", marketplaceName, "sample", versions[i], ".codex-plugin", "plugin.json")
				deadline := time.Now().Add(5 * time.Second)
				for {
					if _, err := os.Stat(manifestPath); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("cache manifest missing: %s", manifestPath)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			installed := router.Handle(requestWithParams(t, IntID(2), MethodPluginInstalled, plugin.PluginInstalledParams{CWDs: repos}))
			if installed.Error != nil {
				t.Fatalf("plugin/installed error = %+v", installed.Error)
			}
			installedDetails := map[string]plugin.PluginSummary{}
			for _, marketplace := range installed.Result.(*plugin.PluginInstalledResponse).Marketplaces {
				for _, pluginSummary := range marketplace.Plugins {
					if strings.HasPrefix(pluginSummary.ID, "sample@") {
						installedDetails[pluginSummary.ID] = pluginSummary
					}
				}
			}
			for i := 0; i < expected; i++ {
				id := "sample@" + names[i]
				detail, ok := installedDetails[id]
				if !ok {
					t.Fatalf("plugin/installed missing %q in %#v", id, installedDetails)
				}
				if !detail.Enabled || stringValueForRefreshTest(detail.LocalVersion) != versions[i] {
					t.Fatalf("plugin/installed %q = %#v, want enabled version %s", id, detail, versions[i])
				}
				if detail.InstalledPath == nil || !strings.HasSuffix(filepath.ToSlash(*detail.InstalledPath), "/"+versions[i]) {
					t.Fatalf("plugin/installed %q path = %v, want version suffix %s", id, detail.InstalledPath, versions[i])
				}
			}
		})
	}
}
