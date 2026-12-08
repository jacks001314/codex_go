package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMarketplaceSource(t *testing.T, root string, manifest string) {
	t.Helper()
	dir := filepath.Join(root, ".agents", "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(marketplace) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marketplace.json"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("WriteFile(marketplace) error = %v", err)
	}
}

func newLocalMarketplaceService(t *testing.T, root string) *PluginService {
	t.Helper()
	service := NewPluginService()
	if _, err := service.AddMarketplace(&MarketplaceAddParams{Name: "debug", Source: root}); err != nil {
		t.Fatalf("AddMarketplace(local) error = %v", err)
	}
	return service
}

// Rust #28789 / #66312: marketplace entry metadata becomes a legacy manifest
// when the plugin source has no plugin.json of its own.
func TestLocalPluginFallsBackToMarketplaceEntryMetadataLikeRust(t *testing.T) {
	root := t.TempDir()
	writeMarketplaceSource(t, root, `{
  "name": "debug",
  "plugins": [
    {
      "name": "meta-only",
      "source": { "source": "local", "path": "./meta-only" },
      "description": "Entry metadata description",
      "version": "9.9.9",
      "category": "Productivity",
      "displayName": "Meta Only",
      "author": { "name": " Acme " },
      "homepage": "https://example.com/meta"
    }
  ]
}`)
	if err := os.MkdirAll(filepath.Join(root, "meta-only"), 0o755); err != nil {
		t.Fatalf("MkdirAll(plugin) error = %v", err)
	}
	service := newLocalMarketplaceService(t, root)

	read, err := service.Read(&PluginReadParams{MarketplaceName: "debug", PluginName: "meta-only"})
	if err != nil {
		t.Fatalf("Read(meta-only) error = %v", err)
	}
	detail := read.Plugin
	if want := filepath.Join(root, "meta-only", ".codex-plugin", "plugin.json"); detail.ManifestPath != want {
		t.Fatalf("ManifestPath = %q, want %q", detail.ManifestPath, want)
	}
	if detail.Summary.Version == nil || *detail.Summary.Version != "9.9.9" {
		t.Fatalf("Version = %#v, want 9.9.9", detail.Summary.Version)
	}
	if detail.Description == nil || *detail.Description != "Entry metadata description" {
		t.Fatalf("Description = %#v", detail.Description)
	}
	iface := detail.Summary.Interface
	if iface == nil {
		t.Fatal("Interface = nil, want entry-metadata interface")
	}
	if iface.DisplayName == nil || *iface.DisplayName != "Meta Only" {
		t.Fatalf("Interface.DisplayName = %#v", iface.DisplayName)
	}
	if iface.DeveloperName == nil || *iface.DeveloperName != "Acme" {
		t.Fatalf("Interface.DeveloperName = %#v", iface.DeveloperName)
	}
	if iface.WebsiteURL == nil || *iface.WebsiteURL != "https://example.com/meta" {
		t.Fatalf("Interface.WebsiteURL = %#v", iface.WebsiteURL)
	}
	if iface.Category != "Productivity" {
		t.Fatalf("Interface.Category = %q", iface.Category)
	}
}

// Rust #66312: an on-disk manifest that exists but cannot be parsed never falls
// back to marketplace metadata; the listing carries no manifest and the detail
// read reports the invalid manifest.
func TestInvalidLocalManifestDoesNotFallBackToMarketplaceMetadataLikeRust(t *testing.T) {
	root := t.TempDir()
	writeMarketplaceSource(t, root, `{
  "name": "debug",
  "plugins": [
    {
      "name": "broken",
      "source": { "source": "local", "path": "./broken" },
      "description": "Fallback metadata"
    }
  ]
}`)
	manifestDir := filepath.Join(root, "broken", ".codex-plugin")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(plugin) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile(plugin.json) error = %v", err)
	}
	service := newLocalMarketplaceService(t, root)

	list := service.List(&PluginListParams{})
	var listed *PluginSummary
	for index := range list.Plugins {
		if list.Plugins[index].ID == "broken@debug" {
			listed = &list.Plugins[index]
		}
	}
	if listed == nil {
		t.Fatalf("List() did not expose broken@debug: %#v", list.Plugins)
	}
	if listed.Description != "" {
		t.Fatalf("listed description = %q, want no manifest metadata", listed.Description)
	}
	if listed.Version != nil {
		t.Fatalf("listed version = %#v, want none", listed.Version)
	}

	_, err := service.Read(&PluginReadParams{MarketplaceName: "debug", PluginName: "broken"})
	if err == nil || err.Error() != "missing or invalid plugin.json" {
		t.Fatalf("Read(broken) error = %v, want missing or invalid plugin.json", err)
	}
}

// Rust #66312: without an on-disk manifest and without entry metadata the local
// plugin is not readable at all.
func TestLocalPluginWithoutManifestOrMetadataIsNotReadableLikeRust(t *testing.T) {
	root := t.TempDir()
	writeMarketplaceSource(t, root, `{
  "name": "debug",
  "plugins": [
    { "name": "empty", "source": { "source": "local", "path": "./empty" } }
  ]
}`)
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatalf("MkdirAll(plugin) error = %v", err)
	}
	service := newLocalMarketplaceService(t, root)

	_, err := service.Read(&PluginReadParams{MarketplaceName: "debug", PluginName: "empty"})
	if err == nil || !strings.Contains(err.Error(), "missing or invalid plugin.json") {
		t.Fatalf("Read(empty) error = %v, want missing or invalid plugin.json", err)
	}
}
