package execserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"codex_go/utils"
)

func TestDiscoverCapabilitiesV2MetadataOnlyLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	writeV2File(t, filepath.Join(codexHome, "skills", "demo", "SKILL.md"), `---
name: demo
description: Standalone demo skill
---
PRIVATE INSTRUCTION BODY
`)
	pluginRoot := filepath.Join(codexHome, "plugins", "cache", "test", "mail", "1.0.0")
	writeV2File(t, filepath.Join(pluginRoot, ".codex-plugin", "plugin.json"), `{"name":"mail","interface":{"displayName":"Mail"}}`)
	writeV2File(t, filepath.Join(pluginRoot, "skills", "search", "SKILL.md"), `---
name: search
description: Search mail
---
PRIVATE PLUGIN BODY
`)
	cwd, err := utils.FromHostNativePath(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	response, err := discoverCapabilitiesV2(&DiscoverV2CapabilitiesParams{CWD: cwd.String()})
	if err != nil {
		t.Fatalf("discoverCapabilitiesV2() error = %v", err)
	}
	if len(response.Skills) != 1 || response.Skills[0].Name != "demo" ||
		response.Skills[0].Description != "Standalone demo skill" ||
		response.Skills[0].DiscoveryRoot == nil || response.Skills[0].DiscoveryRoot.ID != "codex-home-skills" {
		t.Fatalf("standalone skills = %#v", response.Skills)
	}
	if len(response.Plugins) != 1 {
		t.Fatalf("plugins = %#v", response.Plugins)
	}
	plugin := response.Plugins[0]
	if plugin.ID != "mail@test" || plugin.DisplayName != "Mail" || plugin.Version != "1.0.0" ||
		len(plugin.Skills) != 1 || plugin.Skills[0].Name != "search" || plugin.Skills[0].Description != "Search mail" {
		t.Fatalf("plugin = %#v", plugin)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE") {
		t.Fatalf("discovery response leaked skill instructions: %s", encoded)
	}
}

func TestEnvironmentInfoAdvertisesCapabilityDiscoveryV2(t *testing.T) {
	info := localEnvironmentInfo()
	if !info.Capabilities.CapabilityDiscoveryV2 {
		t.Fatal("local executor did not advertise capabilityDiscoveryV2")
	}
}

func TestV2DiscoveryManagerCachesUntilDirtyLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	writeV2File(t, filepath.Join(codexHome, "skills", "demo", "SKILL.md"), "---\nname: demo\ndescription: Demo\n---\n")
	cwd, err := utils.FromHostNativePath(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	manager := newV2DiscoveryManager()
	params := &DiscoverV2CapabilitiesParams{CWD: cwd.String()}
	first, err := manager.Snapshot(params)
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Snapshot(params)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("clean V2 discovery cache was not reused")
	}
	manager.markDirty()
	third, err := manager.Snapshot(params)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("dirty V2 discovery cache was reused")
	}
}

func TestV2CapabilityLocationsIncludeSystemSkillsRootLikeRust(t *testing.T) {
	if runtime.GOOS == "windows" {
		programData := t.TempDir()
		t.Setenv("ProgramData", programData)
		if got, want := v2SystemSkillsRoot(), filepath.Join(programData, "OpenAI", "Codex", "skills"); got != want {
			t.Fatalf("system skills root = %q, want %q", got, want)
		}
	} else if got, want := v2SystemSkillsRoot(), filepath.Join(string(filepath.Separator), "etc", "codex", "skills"); got != want {
		t.Fatalf("system skills root = %q, want %q", got, want)
	}
	locations, _ := v2DefaultCapabilityLocations()
	found := false
	for _, location := range locations {
		if location.id == "system-skills" {
			found = location.root == v2SystemSkillsRoot()
		}
	}
	if !found {
		t.Fatalf("system-skills location missing: %#v", locations)
	}
}

func writeV2File(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestV2PluginCacheSkipsHiddenStagingDirectoriesLikeRust mirrors Rust #70157:
// each marketplace keeps its staging directory inside its own cache directory,
// and discovery must return hidden directories without traversing them.
func TestV2PluginCacheSkipsHiddenStagingDirectoriesLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	manifest := `{"name":"mail","interface":{"displayName":"Mail"}}`
	writeV2File(t, filepath.Join(codexHome, "plugins", "cache", "test", "mail", "1.0.0", ".codex-plugin", "plugin.json"), manifest)
	writeV2File(t, filepath.Join(codexHome, "plugins", "cache", "test", ".remote-plugin-install-staging", "tmp", "entry", "2.0.0", ".codex-plugin", "plugin.json"), manifest)
	// An alias whose name looks like a marketplace must not shadow a real one.
	alias := filepath.Join(codexHome, "plugins", "cache", ".hidden-alias")
	if err := os.Symlink(filepath.Join(codexHome, "plugins", "cache", "test"), alias); err != nil {
		t.Logf("skipping symlink alias check: %v", err)
	}
	cwd, err := utils.FromHostNativePath(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	response, err := discoverCapabilitiesV2(&DiscoverV2CapabilitiesParams{CWD: cwd.String()})
	if err != nil {
		t.Fatalf("discoverCapabilitiesV2() error = %v", err)
	}
	if len(response.Plugins) != 1 {
		t.Fatalf("plugins = %#v, want only the live marketplace entry", response.Plugins)
	}
	if response.Plugins[0].ID != "mail@test" || response.Plugins[0].Version != "1.0.0" {
		t.Fatalf("plugin = %#v, want mail@test 1.0.0", response.Plugins[0])
	}
}

// TestWalkPrunesHiddenDirectoriesWithoutHidingAliasesLikeRust mirrors Rust
// #70157: hidden directories are reported but not traversed, so a visible
// symlink alias still reaches its contents.
func TestWalkPrunesHiddenDirectoriesWithoutHidingAliasesLikeRust(t *testing.T) {
	root := t.TempDir()
	hidden := filepath.Join(root, ".hidden")
	hiddenNested := filepath.Join(hidden, "nested")
	visible := filepath.Join(root, "visible")
	if err := os.MkdirAll(hiddenNested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(visible, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiddenNested, "note.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(visible, "live.txt"), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	aliasAvailable := os.Symlink(hidden, filepath.Join(visible, "alias")) == nil
	response, err := walkPath(context.Background(), &FSWalkParams{
		Path: root,
		Options: FSWalkOptions{
			MaxDepth: 3, MaxDirectories: 3, MaxEntries: 6,
			FollowDirectorySymlinks: true, PruneHiddenDirectories: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(response.Entries))
	for _, entry := range response.Entries {
		paths = append(paths, entry.Path)
	}
	wantNative := []string{hidden, visible, filepath.Join(visible, "live.txt")}
	if aliasAvailable {
		wantNative = []string{hidden, visible, filepath.Join(visible, "alias"), filepath.Join(visible, "alias", "nested"), filepath.Join(visible, "alias", "nested", "note.txt"), filepath.Join(visible, "live.txt")}
	}
	want := make([]string, 0, len(wantNative))
	for _, native := range wantNative {
		uri, err := utils.FromHostNativePath(native)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, uri.String())
	}
	if len(paths) != len(want) {
		t.Fatalf("walk paths = %#v, want %#v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("walk paths = %#v, want %#v", paths, want)
		}
	}
}

// TestV2DiscoveryWatcherIgnoresStagingLikeRust verifies staging churn and a
// symlink alias of a staging directory do not invalidate discovery while real
// capability changes still do.
func TestV2DiscoveryWatcherIgnoresStagingLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	cache := filepath.Join(codexHome, "plugins", "cache")
	for _, marketplace := range []string{"openai-curated-remote", "workspace-directory"} {
		if err := os.MkdirAll(filepath.Join(cache, marketplace, ".remote-plugin-install-staging", "tmp"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	excluded := v2DiscoveryWatcherExclusions(codexHome, []string{filepath.Join(codexHome, "skills"), cache})
	staged := filepath.Join(cache, "openai-curated-remote", ".remote-plugin-install-staging", "tmp", "entry")
	if !v2DiscoveryWatcherPathExcluded(staged, excluded) {
		t.Fatalf("staging path was not excluded: %q (excluded=%#v)", staged, excluded)
	}
	live := filepath.Join(cache, "openai-curated-remote", "linear")
	if v2DiscoveryWatcherPathExcluded(live, excluded) {
		t.Fatalf("live plugin path was excluded: %q (excluded=%#v)", live, excluded)
	}
	// Another marketplace's staging directory is excluded too.
	other := filepath.Join(cache, "workspace-directory", ".remote-plugin-install-staging", "tmp")
	if !v2DiscoveryWatcherPathExcluded(other, excluded) {
		t.Fatalf("other marketplace staging path was not excluded: %q", other)
	}
	// A hidden symlink alias to a real marketplace is never traversed by the
	// walker, so it cannot shadow the marketplace or evade staging exclusions.
	alias := filepath.Join(cache, ".alias")
	if err := os.Symlink(filepath.Join(cache, "workspace-directory"), alias); err == nil {
		excluded = v2DiscoveryWatcherExclusions(codexHome, []string{cache})
		if !v2DiscoveryWatcherPathExcluded(filepath.Join(alias, ".remote-plugin-install-staging", "tmp"), excluded) {
			t.Fatalf("symlink alias staging path was not excluded: %#v", excluded)
		}
	}
}
