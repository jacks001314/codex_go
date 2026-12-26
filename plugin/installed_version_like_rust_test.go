package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

// Rust #70386/#70388/#70617: marketplace entries resolve installation from the
// plugin store, read rechecks the active version, and curated installs take
// their version from the curated marketplace SHA.
func TestConfiguredMarketplaceListReportsStoreInstallationLikeRust(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	writeTestRemoteMarketplacePlugin(t, root, "remote-sample", "plugin")
	service := NewPluginService()
	service.SetCodexHome(home)
	service.SetMarketplacePluginMaterializer(MarketplacePluginMaterializerFunc(func(source *ParsedMarketplaceSource, destination string) error {
		writeMaterializedTestPlugin(t, filepath.Join(destination, "plugin"), "remote-sample")
		return nil
	}))
	values := map[string]any{
		"marketplaces": map[string]any{
			"debug": map[string]any{"source_type": "local", "source": root},
		},
		"plugins": map[string]any{"remote-sample@debug": map[string]any{"enabled": true}},
	}
	// Before anything is installed, the entry is not installed and points at no
	// cache path even when a store directory already exists on disk.
	entries, loadErrors := service.ResolveConfigMarketplaces(values)
	if len(loadErrors) != 0 {
		t.Fatalf("ResolveConfigMarketplaces() load errors = %#v", loadErrors)
	}
	if len(entries) != 1 || len(entries[0].Plugins) != 1 {
		t.Fatalf("ResolveConfigMarketplaces() entries = %#v", entries)
	}
	if got := entries[0].Plugins[0]; got.Installed || got.LocalVersion != nil || got.InstalledPath != nil || !got.Enabled {
		t.Fatalf("uninstalled configured entry = %#v", got)
	}

	// Installation that completes after config was read is reflected by the one
	// store version lookup used while building the entry.
	store, err := NewPluginStore(home)
	if err != nil {
		t.Fatalf("NewPluginStore() error = %v", err)
	}
	pid, err := NewPluginId("remote-sample", "debug")
	if err != nil {
		t.Fatalf("NewPluginId() error = %v", err)
	}
	version := "2.0.0"
	cachedRoot := store.PluginRoot(pid, version)
	if err := os.MkdirAll(filepath.Join(cachedRoot, ".codex-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cachedRoot, ".codex-plugin", "plugin.json"), []byte(`{"name":"remote-sample","version":"2.0.0","description":"Cached remote plugin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, _ = service.ResolveConfigMarketplaces(values)
	if len(entries) != 1 || len(entries[0].Plugins) != 1 {
		t.Fatalf("ResolveConfigMarketplaces() entries = %#v", entries)
	}
	got := entries[0].Plugins[0]
	if !got.Installed || !got.Enabled || stringPtrValue(got.LocalVersion) != version {
		t.Fatalf("installed configured entry = %#v", got)
	}
	if stringPtrValue(got.InstalledPath) != cachedRoot {
		t.Fatalf("installed path = %q, want %q", stringPtrValue(got.InstalledPath), cachedRoot)
	}
	if got.Source.Path != "plugin" {
		t.Fatalf("cached manifest metadata = %#v", got)
	}
	// With the plugin configured in the service config, Read resolves the
	// active cached version instead of returning the install prompt.
	if err := os.WriteFile(filepath.Join(home, ConfigTOMLFilename), []byte("[plugins.\"remote-sample@debug\"]\nenabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := service.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig() error = %v", err)
	}

	// Read rechecks the active version: a newer cached version becomes active.
	newVersion := "3.0.0"
	newRoot := store.PluginRoot(pid, newVersion)
	if err := os.MkdirAll(filepath.Join(newRoot, ".codex-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newRoot, ".codex-plugin", "plugin.json"), []byte(`{"name":"remote-sample","version":"3.0.0","description":"Upgraded remote plugin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := service.Read(&PluginReadParams{MarketplaceName: "debug", PluginName: "remote-sample"})
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if !read.Plugin.Summary.Installed || stringPtrValue(read.Plugin.Summary.LocalVersion) != newVersion {
		t.Fatalf("read summary = %#v", read.Plugin.Summary)
	}
	if stringPtrValue(read.Plugin.Summary.InstalledPath) != newRoot {
		t.Fatalf("read installed path = %q, want %q", stringPtrValue(read.Plugin.Summary.InstalledPath), newRoot)
	}
	// List still reports the newest active version and its cache path.
	entries, _ = service.ResolveConfigMarketplaces(values)
	if len(entries) != 1 || len(entries[0].Plugins) != 1 || stringPtrValue(entries[0].Plugins[0].LocalVersion) != newVersion || stringPtrValue(entries[0].Plugins[0].InstalledPath) != newRoot {
		t.Fatalf("upgraded listing = %#v", entries)
	}
}

func TestCuratedPluginCacheVersionLikeRust(t *testing.T) {
	tests := map[string]string{
		"0123456789abcdef0123456789abcdef01234567":  "01234567",
		"0123456789ABCDEF0123456789abcdef01234567":  "01234567",
		"0123456789abcdef0123456789abcdef0123456":   "0123456789abcdef0123456789abcdef0123456",
		"0123456789abcdef0123456789abcdef012345678": "0123456789abcdef0123456789abcdef012345678",
		"0123456789abcdef0123456789abcdef0123456g":  "0123456789abcdef0123456789abcdef0123456g",
		"main": "main",
	}
	for input, want := range tests {
		if got := curatedPluginCacheVersion(input); got != want {
			t.Fatalf("curatedPluginCacheVersion(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCuratedInstallUsesCuratedShaVersionLikeRust(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	writeTestMarketplacePlugin(t, root, "sample")
	service := NewPluginService()
	service.SetCodexHome(home)
	service.AddPlugin(PluginDetail{
		Summary: PluginSummary{
			ID:              "sample@openai-curated",
			Name:            "sample",
			MarketplaceName: OpenAICuratedMarketplaceName,
			Installed:       true,
			Enabled:         true,
			Version:         stringPtrForInstalledVersionTest("9.9.9"),
			Source:          PluginSource{Type: "local", Path: filepath.Join(root, "plugins", "sample")},
		},
		ManifestPath: filepath.Join(root, "plugins", "sample", ".codex-plugin", "plugin.json"),
	})
	// No curated SHA yet: installation reports the same error as Rust.
	if _, err := service.Install(&PluginInstallParams{PluginID: "sample@openai-curated"}); err == nil {
		t.Fatal("Install() without plugins.sha succeeded, want curated sha error")
	}
	sha := "0123456789abcdef0123456789abcdef01234567"
	if err := os.MkdirAll(filepath.Join(home, ".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".tmp", "plugins.sha"), []byte(sha+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Install(&PluginInstallParams{PluginID: "sample@openai-curated"}); err != nil {
		t.Fatalf("Install() with curated sha error = %v", err)
	}
	store, err := NewPluginStore(home)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := NewPluginId("sample", OpenAICuratedMarketplaceName)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := store.ActivePluginVersion(pid); !ok || got != sha[:8] {
		t.Fatalf("active curated plugin version = %q, ok=%v, want %q", got, ok, sha[:8])
	}
}

func stringPtrForInstalledVersionTest(value string) *string {
	return &value
}
