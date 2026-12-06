package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePluginManifest(t *testing.T, root string, relativePath string, body string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(relativePath))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func installedHookPluginService(manifestPath string) *PluginService {
	service := NewPluginService()
	service.AddPlugin(PluginDetail{
		Summary:      PluginSummary{Name: "sample", MarketplaceName: "local", Installed: true, Enabled: true},
		Hooks:        []PluginHookSummary{{Key: "hook-1", Enabled: true}},
		ManifestPath: manifestPath,
	})
	return service
}

// Rust #65316: a manifest that declares hook paths replaces the conventional
// hooks/hooks.json bundle, and every declaration keeps its relative spelling.
func TestEnabledHookSourcesUsesManifestDeclaredPathsLikeRust(t *testing.T) {
	root := t.TempDir()
	manifest := writePluginManifest(t, root, ".codex-plugin/plugin.json",
		`{"name":"sample","hooks":["hooks/a.json","./hooks/b.json"]}`)
	sources := installedHookPluginService(manifest).EnabledHookSources()
	if len(sources) != 2 {
		t.Fatalf("EnabledHookSources() = %+v, want the two declared bundles", sources)
	}
	wantPaths := []string{
		filepath.Join(root, "hooks", "a.json"),
		filepath.Join(root, "hooks", "b.json"),
	}
	wantRelative := []string{"hooks/a.json", "hooks/b.json"}
	for index, source := range sources {
		if source.PluginID != "sample@local" || source.PluginRoot != root || source.PluginDataRoot != filepath.Join(root, "data") {
			t.Fatalf("source identity = %+v", source)
		}
		if source.SourcePath != wantPaths[index] || source.SourceRelativePath != wantRelative[index] {
			t.Fatalf("source[%d] = %+v, want %q / %q", index, source, wantPaths[index], wantRelative[index])
		}
		if len(source.InlineHooks) != 0 {
			t.Fatalf("source[%d] inline hooks = %d, want none", index, len(source.InlineHooks))
		}
	}
}

// Rust #65316: an agent plugin declares hooks through its Codex extension, and
// the inline documents reach discovery unchanged.
func TestEnabledHookSourcesCarriesInlineManifestHooksLikeRust(t *testing.T) {
	root := t.TempDir()
	body := `{"$schema":"` + AgentPluginSchemaURI + `","name":"acme.tools","extensions":{"com.openai":{"hooks":[{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"echo inline"}]}]}}]}}}`
	manifest := writePluginManifest(t, root, "plugin.json", body)
	sources := installedHookPluginService(manifest).EnabledHookSources()
	if len(sources) != 1 {
		t.Fatalf("EnabledHookSources() = %+v, want one inline bundle", sources)
	}
	source := sources[0]
	if source.SourcePath != manifest || source.SourceRelativePath != "plugin.json" {
		t.Fatalf("inline source = %+v", source)
	}
	if len(source.InlineHooks) != 1 || !containsBytes(source.InlineHooks[0], `"echo inline"`) {
		t.Fatalf("inline hooks = %q", source.InlineHooks)
	}
}

// Rust #65316: an explicit declaration owns the result. An empty list or a path
// that escapes the plugin root never falls back to hooks/hooks.json.
func TestEnabledHookSourcesKeepsExplicitDeclarationLikeRust(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty list", body: `{"name":"sample","hooks":[]}`},
		{name: "escaping path", body: `{"name":"sample","hooks":["../outside.json"]}`},
		{name: "absolute path", body: `{"name":"sample","hooks":["/etc/hooks.json"]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			manifest := writePluginManifest(t, root, ".codex-plugin/plugin.json", testCase.body)
			if sources := installedHookPluginService(manifest).EnabledHookSources(); len(sources) != 0 {
				t.Fatalf("EnabledHookSources() = %+v, want no sources", sources)
			}
		})
	}
}

// The conventional bundle stays in charge when the manifest declares no hooks.
func TestEnabledHookSourcesFallsBackToConventionalBundleLikeRust(t *testing.T) {
	root := t.TempDir()
	manifest := writePluginManifest(t, root, ".codex-plugin/plugin.json", `{"name":"sample"}`)
	sources := installedHookPluginService(manifest).EnabledHookSources()
	if len(sources) != 1 || sources[0].SourceRelativePath != "hooks/hooks.json" {
		t.Fatalf("EnabledHookSources() = %+v", sources)
	}
}

// A manifest that mixes paths and inline documents is rejected outright, like
// Rust's untagged enum that matches neither variant.
func TestLoadPluginManifestRejectsMixedHookDeclarationsLikeRust(t *testing.T) {
	root := t.TempDir()
	writePluginManifest(t, root, ".codex-plugin/plugin.json",
		`{"name":"sample","hooks":["hooks/a.json",{"hooks":{}}]}`)
	if _, err := loadPluginManifest(root); err == nil {
		t.Fatal("mixed hook declaration was accepted")
	}
}

func containsBytes(haystack []byte, needle string) bool {
	return len(haystack) > 0 && strings.Contains(string(haystack), needle)
}
