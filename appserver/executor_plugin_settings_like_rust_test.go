package appserver

import (
	"reflect"
	"testing"

	"codex_go/execserver"
	"codex_go/plugin"
)

func TestEnvironmentPluginSettingsRoundTripLikeRust(t *testing.T) {
	state, err := environmentConfigStateFromAny(map[string]any{
		"plugins": map[string]any{
			"_default":     map[string]any{},
			"notes@market": map[string]any{"enabled": false},
			"bad@market":   map[string]any{"unknown": true},
		},
	})
	if err != nil {
		t.Fatalf("parse environment config: %v", err)
	}
	if state.Config == nil || state.Config.Plugins.Default == nil || !state.Config.Plugins.Default.Enabled {
		t.Fatalf("plugins default = %#v, want omitted enabled to mean true", state.Config)
	}
	setting, ok := state.Config.Plugins.Plugins["notes@market"]
	if !ok || setting.Enabled == nil || *setting.Enabled {
		t.Fatalf("notes setting = %#v, want explicit false", setting)
	}
	if !state.Config.Plugins.InvalidPluginIDs["bad@market"] {
		t.Fatalf("invalid ids = %#v, want bad@market", state.Config.Plugins.InvalidPluginIDs)
	}
	roundTrip, err := environmentConfigFromAny(environmentConfigToAny(state.Config))
	if err != nil {
		t.Fatalf("round-trip environment config: %v", err)
	}
	if roundTrip == nil || !reflect.DeepEqual(roundTrip.Plugins.Plugins, state.Config.Plugins.Plugins) ||
		roundTrip.Plugins.Default == nil || !roundTrip.Plugins.Default.Enabled {
		t.Fatalf("round-trip plugins = %#v, want %#v", roundTrip, state.Config.Plugins)
	}
	if len(roundTrip.Plugins.InvalidPluginIDs) != 0 {
		t.Fatalf("internal invalid IDs leaked onto the wire: %#v", roundTrip.Plugins.InvalidPluginIDs)
	}
}

func TestExecutorPluginSettingsFilterSkillsPerInstallationLikeRust(t *testing.T) {
	disabled := false
	thread := plugin.PluginsConfigToml{}
	settings := plugin.NewPluginCatalogConfig(thread, map[string]plugin.EnvironmentPluginsConfig{
		"off": {Plugins: map[string]plugin.EnvironmentPluginConfig{"notes@market": {Enabled: &disabled}}},
		"on":  {Plugins: map[string]plugin.EnvironmentPluginConfig{"notes@market": {}}},
	}, nil)
	enabled := func(environmentID string, pluginID string) bool {
		return settings.Enablement(environmentID, pluginID, thread) == plugin.PluginEnabled
	}
	snapshots := []execserver.ExecutorCapabilityDiscoveryV2Snapshot{
		{EnvironmentID: "off", Response: executorPluginSettingsInventory("off note")},
		{EnvironmentID: "on", Response: executorPluginSettingsInventory("on note")},
	}
	entries := skillEntriesFromDiscoveryV2WithPolicy(snapshots, nil, enabled)
	if len(entries) != 1 || entries[0].EnvironmentID != "on" || entries[0].Description != "on note" {
		t.Fatalf("skills = %#v, want only the enabled installation", entries)
	}
}

func TestMergedPluginInstallationSelectionIncludesCloudAndExplicitExclusionsLikeRust(t *testing.T) {
	disabled := false
	thread := plugin.PluginsConfigToml{}
	settings := plugin.NewPluginCatalogConfig(thread, map[string]plugin.EnvironmentPluginsConfig{
		"cloud": {},
		"off":   {Plugins: map[string]plugin.EnvironmentPluginConfig{"notes@market": {Enabled: &disabled}}},
		"on":    {Plugins: map[string]plugin.EnvironmentPluginConfig{"notes@market": {}}},
	}, nil)
	catalog := &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{
		{
			ID: plugin.PluginIdentity{Kind: plugin.PluginIdentityRemote, RemotePluginID: "plugin_cloud"},
			Locations: []plugin.PluginSourceLocation{
				{Kind: plugin.PluginSourceCloud, ResourceURI: "plugin://plugin_cloud"},
				{Kind: plugin.PluginSourceExecutor, EnvironmentID: "cloud", PluginID: "cloud@market"},
			},
		},
		{
			ID: plugin.PluginIdentity{Kind: plugin.PluginIdentityLocal, PluginID: "notes@market"},
			Locations: []plugin.PluginSourceLocation{
				{Kind: plugin.PluginSourceExecutor, EnvironmentID: "off", PluginID: "notes@market"},
				{Kind: plugin.PluginSourceExecutor, EnvironmentID: "on", PluginID: "notes@market"},
			},
		},
	}}
	selected := enabledExecutorPluginInstallations(catalog, settings, thread, []string{"notes@market"})
	want := map[string]bool{
		executorPluginInstallationKey("cloud", "cloud@market"): true,
		executorPluginInstallationKey("off", "notes@market"):   false,
		executorPluginInstallationKey("on", "notes@market"):    false,
	}
	if !reflect.DeepEqual(selected, want) {
		t.Fatalf("selected installations = %#v, want %#v", selected, want)
	}
}

func TestThreadPluginDisableFeedsExecutorConnectorSuppressionLikeRust(t *testing.T) {
	disabled := false
	thread := plugin.PluginsConfigToml{Plugins: map[string]plugin.PluginConfig{
		"calendar@market": {Enabled: &disabled},
	}}
	settings := plugin.NewPluginCatalogConfig(thread, nil, nil)
	catalog := &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{{
		ID:           plugin.PluginIdentity{Kind: plugin.PluginIdentityLocal, PluginID: "calendar@market"},
		ConnectorIDs: []string{"calendar"},
		Locations:    []plugin.PluginSourceLocation{{Kind: plugin.PluginSourceExecutor, EnvironmentID: "executor", PluginID: "calendar@market"}},
	}}}
	ids := disabledPluginIDsForCatalog(catalog, settings, thread, nil)
	if !reflect.DeepEqual(ids, []string{"calendar@market"}) {
		t.Fatalf("disabled IDs = %#v, want thread-disabled calendar", ids)
	}
	connectors := executorCatalogDisabledConnectorIDs(catalog, ids)
	if _, ok := connectors["calendar"]; !ok {
		t.Fatalf("blocked connectors = %#v, want calendar", connectors)
	}
}

func TestExecutorConnectorSuppressionKeepsSharedNonCanonicalConnectorLikeRust(t *testing.T) {
	catalog := &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{
		{
			ID:           plugin.PluginIdentity{Kind: plugin.PluginIdentityLocal, PluginID: "owner@market"},
			ConnectorIDs: []string{"shared"},
			Locations:    []plugin.PluginSourceLocation{{Kind: plugin.PluginSourceExecutor, PluginID: "owner@market"}},
		},
		{
			ID:           plugin.PluginIdentity{Kind: plugin.PluginIdentityLocal, PluginID: "secondary@market"},
			ConnectorIDs: []string{"shared", "secondary-only"},
			Locations:    []plugin.PluginSourceLocation{{Kind: plugin.PluginSourceExecutor, PluginID: "secondary@market"}},
		},
	}}
	blocked := executorCatalogDisabledConnectorIDs(catalog, []string{"secondary@market"})
	if _, shared := blocked["shared"]; shared {
		t.Fatalf("secondary owner blocked canonical shared connector: %#v", blocked)
	}
	if _, secondary := blocked["secondary-only"]; !secondary {
		t.Fatalf("secondary owner did not block its unique connector: %#v", blocked)
	}
	blocked = executorCatalogDisabledConnectorIDs(catalog, []string{"owner@market"})
	if _, ok := blocked["shared"]; !ok {
		t.Fatalf("canonical owner did not block shared connector: %#v", blocked)
	}
}

func TestExecutorConnectorSuppressionMatchesRemoteIdentityLikeRust(t *testing.T) {
	catalog := &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{
		{
			ID:           plugin.PluginIdentity{Kind: plugin.PluginIdentityRemote, RemotePluginID: "plugin_owner"},
			ConnectorIDs: []string{"shared"},
			Locations:    []plugin.PluginSourceLocation{{Kind: plugin.PluginSourceExecutor, PluginID: "owner@market"}},
		},
		{
			ID:           plugin.PluginIdentity{Kind: plugin.PluginIdentityRemote, RemotePluginID: "plugin_secondary"},
			ConnectorIDs: []string{"shared", "secondary-only"},
			Locations:    []plugin.PluginSourceLocation{{Kind: plugin.PluginSourceExecutor, PluginID: "secondary@market"}},
		},
	}}
	blocked := executorCatalogDisabledConnectorIDs(catalog, []string{"plugin_secondary"})
	if _, shared := blocked["shared"]; shared {
		t.Fatalf("remote secondary owner blocked canonical shared connector: %#v", blocked)
	}
	if _, secondary := blocked["secondary-only"]; !secondary {
		t.Fatalf("remote secondary owner did not block its unique connector: %#v", blocked)
	}
	blocked = executorCatalogDisabledConnectorIDs(catalog, []string{"plugin_owner"})
	if _, ok := blocked["shared"]; !ok {
		t.Fatalf("remote canonical owner did not block shared connector: %#v", blocked)
	}
}

func executorPluginSettingsInventory(description string) *execserver.DiscoverV2CapabilitiesResponse {
	return &execserver.DiscoverV2CapabilitiesResponse{Plugins: []execserver.ExecutorPlugin{{
		ID:          "notes@market",
		DisplayName: "Notes",
		Root:        "/notes",
		Files: execserver.DiscoveredPluginFiles{Manifest: execserver.CapabilityTextFile{Contents: `{
            "hooks": {"Stop": [{"hooks": [{"type": "mcp_tool", "server": "computer-use", "tool": "cleanup"}]}]}
        }`}},
		Skills: []execserver.ExecutorSkill{{Name: "note", Description: description, Path: "/notes/SKILL.md"}},
	}}}
}
