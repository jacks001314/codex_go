package plugin

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
)

// marketplaceManifestFallback mirrors Rust's MarketplacePluginManifestFallback
// (#28789): a marketplace entry may carry plugin.json fields inline, and those
// fields become a legacy-format manifest when the plugin source has none of its
// own. `hasMetadata` stays false for an entry that declares nothing beyond its
// name and source, so such an entry has no fallback at all.
type marketplaceManifestFallback struct {
	contents    []byte
	hasMetadata bool
}

func newMarketplaceManifestFallback(pluginName string, entry marketplaceManifestPlugin) *marketplaceManifestFallback {
	fields := make(map[string]json.RawMessage, len(entry.manifestFields)+3)
	for key, value := range entry.manifestFields {
		fields[key] = value
	}
	fields["name"] = marshalManifestField(pluginName)
	category := strings.TrimSpace(entry.Category)
	if category != "" {
		fields["category"] = marshalManifestField(category)
	}
	if iface := manifestInterfaceForFields(fields, category); iface != nil {
		fields["interface"] = iface
	}
	contents, err := json.Marshal(fields)
	if err != nil {
		contents = []byte(`{"name":` + string(marshalManifestField(pluginName)) + `}`)
	}
	return &marketplaceManifestFallback{
		contents:    contents,
		hasMetadata: len(entry.manifestFields) > 0 || category != "",
	}
}

// manifestInterfaceForFields mirrors Rust's plugin_manifest_interface: the
// entry's own interface object wins, and displayName, developerName, websiteUrl
// and category only fill fields the entry did not set.
func manifestInterfaceForFields(fields map[string]json.RawMessage, category string) json.RawMessage {
	iface := map[string]json.RawMessage{}
	if raw, ok := fields["interface"]; ok {
		var declared map[string]json.RawMessage
		if err := json.Unmarshal(raw, &declared); err == nil && declared != nil {
			iface = declared
		}
	}
	if _, ok := iface["displayName"]; !ok {
		if value, ok := manifestStringField(fields, "displayName"); ok {
			iface["displayName"] = marshalManifestField(value)
		}
	}
	if _, ok := iface["developerName"]; !ok {
		if value, ok := manifestAuthorName(fields); ok {
			iface["developerName"] = marshalManifestField(value)
		}
	}
	if _, ok := iface["websiteUrl"]; !ok {
		if _, snake := iface["websiteURL"]; !snake {
			if value, ok := manifestStringField(fields, "homepage"); ok {
				iface["websiteUrl"] = marshalManifestField(value)
			}
		}
	}
	if category != "" {
		iface["category"] = marshalManifestField(category)
	}
	if len(iface) == 0 {
		return nil
	}
	encoded, err := json.Marshal(iface)
	if err != nil {
		return nil
	}
	return encoded
}

func manifestStringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func manifestAuthorName(fields map[string]json.RawMessage) (string, bool) {
	raw, ok := fields["author"]
	if !ok {
		return "", false
	}
	var author struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &author); err != nil {
		return "", false
	}
	name := strings.TrimSpace(author.Name)
	if name == "" {
		return "", false
	}
	return name, true
}

func marshalManifestField(value string) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return encoded
}

// loadLocalMarketplaceManifest mirrors Rust's load_local_manifest (#66312): one
// loader serves both marketplace listings and plugin detail reads, the manifest
// is located once, and entry metadata only fills in when the source has no
// on-disk manifest. A manifest that exists but cannot be parsed yields no
// manifest and never falls back.
func loadLocalMarketplaceManifest(pluginRoot string, cache *manifestCache, fallback *marketplaceManifestFallback) *pluginManifestFile {
	path, err := findPluginManifestPath(pluginRoot)
	if err != nil || path != "" {
		if err != nil {
			return nil
		}
		resolved, parseErr := parsePluginManifestAtRoot(pluginRoot, cache)
		if parseErr != nil || resolved == nil {
			return nil
		}
		manifest := resolved.Manifest
		return &manifest
	}
	if fallback == nil || !fallback.hasMetadata {
		return nil
	}
	return parseMarketplaceFallbackManifest(pluginRoot, fallback.contents, cache)
}

// listingManifest mirrors Rust's parse_for_listing: materialized sources have no
// plugin root before install, so the fallback is parsed against a host-native
// synthetic root and every path-bearing field is dropped.
func (f *marketplaceManifestFallback) listingManifest() *pluginManifestFile {
	root := "/"
	if runtime.GOOS == "windows" {
		root = `C:\`
	}
	manifest := parseMarketplaceFallbackManifest(root, f.contents, disabledManifestCache())
	if manifest == nil {
		return nil
	}
	manifest.SkillsPath = ""
	manifest.MCPServersPath = ""
	manifest.OnboardingSkill = ""
	manifest.Hooks = nil
	manifest.hookPaths = nil
	manifest.inlineHooks = nil
	if manifest.Interface != nil {
		iface := *manifest.Interface
		iface.ComposerIcon = nil
		iface.Logo = nil
		iface.LogoDark = nil
		iface.Screenshots = nil
		manifest.Interface = &iface
	}
	return manifest
}

func parseMarketplaceFallbackManifest(pluginRoot string, contents []byte, cache *manifestCache) *pluginManifestFile {
	if len(contents) == 0 {
		return nil
	}
	path := filepath.Join(pluginRoot, filepath.FromSlash(".codex-plugin/plugin.json"))
	parse := func() (*resolvedPluginManifest, error) {
		return parseResolvedPluginManifest(pluginRoot, path, contents, "", nil, false)
	}
	resolved, err := cache.parse(pluginRoot, path, contents, "", nil, parse)
	if err != nil || resolved == nil {
		return nil
	}
	manifest := resolved.Manifest
	return &manifest
}
