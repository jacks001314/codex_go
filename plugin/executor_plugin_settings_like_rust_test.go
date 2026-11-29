package plugin

import "testing"

// Rust 963d4f5717: naming a plugin in an executor config lists only that
// installation. Thread enablement applies across installations, while an
// executor opt-out remains installation-scoped.
func TestExecutorPluginSettingsAreScopedAndThreadOverridableLikeRust(t *testing.T) {
	enabled := true
	disabled := false
	executors := map[string]EnvironmentPluginsConfig{
		"opt-in": {
			Default: &PluginsDefaultConfig{Enabled: false},
			Plugins: map[string]EnvironmentPluginConfig{"notes@market": {Enabled: &enabled}},
		},
		"opt-out": {
			Default: &PluginsDefaultConfig{Enabled: true},
			Plugins: map[string]EnvironmentPluginConfig{"notes@market": {Enabled: &disabled}},
		},
		"default-only": {
			Default: &PluginsDefaultConfig{Enabled: true},
		},
		"empty-entry": {
			Default: &PluginsDefaultConfig{Enabled: true},
			Plugins: map[string]EnvironmentPluginConfig{"notes@market": {}},
		},
		"inherit-off": {
			Default: &PluginsDefaultConfig{Enabled: false},
			Plugins: map[string]EnvironmentPluginConfig{"notes@market": {}},
		},
		"no-default": {
			Plugins: map[string]EnvironmentPluginConfig{"notes@market": {}},
		},
		"invalid": {
			Plugins:          map[string]EnvironmentPluginConfig{"notes@market": {}},
			InvalidPluginIDs: map[string]bool{"notes@market": true},
		},
	}
	cases := []struct {
		name   string
		thread PluginsConfigToml
		want   map[string]PluginEnablement
	}{
		{
			name:   "executor settings",
			thread: PluginsConfigToml{},
			want: map[string]PluginEnablement{
				"opt-in": PluginEnabled, "opt-out": PluginDisabledForInstallation,
				"default-only": PluginDisabledForInstallation, "empty-entry": PluginEnabled,
				"inherit-off": PluginDisabledForInstallation, "no-default": PluginEnabled,
				"invalid": PluginDisabledForInstallation,
			},
		},
		{
			name: "thread enable",
			thread: PluginsConfigToml{Plugins: map[string]PluginConfig{
				"notes@market": {Enabled: &enabled},
			}},
			want: map[string]PluginEnablement{
				"opt-in": PluginEnabled, "opt-out": PluginEnabled, "default-only": PluginEnabled,
				"empty-entry": PluginEnabled, "inherit-off": PluginEnabled, "no-default": PluginEnabled,
				"invalid": PluginDisabledForInstallation,
			},
		},
		{
			name: "thread disable",
			thread: PluginsConfigToml{Plugins: map[string]PluginConfig{
				"notes@market": {Enabled: &disabled},
			}},
			want: map[string]PluginEnablement{
				"opt-in": PluginDisabledForThread, "opt-out": PluginDisabledForThread,
				"default-only": PluginDisabledForThread, "empty-entry": PluginDisabledForThread,
				"inherit-off": PluginDisabledForThread, "no-default": PluginDisabledForThread,
				"invalid": PluginDisabledForThread,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			catalog := NewPluginCatalogConfig(tc.thread, executors, nil)
			for environmentID, want := range tc.want {
				got := catalog.Enablement(environmentID, "notes@market", tc.thread)
				if got != want {
					t.Errorf("Enablement(%q) = %v, want %v", environmentID, got, want)
				}
			}
		})
	}
}

func TestPluginCatalogUsesFirstEnabledExecutorInstallationLikeRust(t *testing.T) {
	disabled := false
	entry := PluginCatalogEntry{
		ID:         PluginIdentity{Kind: PluginIdentityLocal, PluginID: "notes@market"},
		MCPServers: map[string]string{"notes": `{"command":"notes-mcp"}`},
		Locations: []PluginSourceLocation{
			{Kind: PluginSourceExecutor, EnvironmentID: "off", PluginID: "notes@market", Root: "/off"},
			{Kind: PluginSourceExecutor, EnvironmentID: "on", PluginID: "notes@market", Root: "/on"},
		},
	}
	executors := map[string]EnvironmentPluginsConfig{
		"off": {Plugins: map[string]EnvironmentPluginConfig{"notes@market": {Enabled: &disabled}}},
		"on":  {Plugins: map[string]EnvironmentPluginConfig{"notes@market": {}}},
	}
	thread := PluginsConfigToml{}
	settings := NewPluginCatalogConfig(thread, executors, nil)
	contributions := (&PluginCatalog{Entries: []PluginCatalogEntry{entry}}).MCPServerContributionsWithConfig(settings, thread)
	if len(contributions) != 1 || contributions[0].PluginRoot != "/on" {
		t.Fatalf("contributions = %#v, want the first enabled installation /on", contributions)
	}
}

func TestCloudCatalogMembershipAllowsUnlistedExecutorInstallationLikeRust(t *testing.T) {
	entry := PluginCatalogEntry{
		ID:         PluginIdentity{Kind: PluginIdentityRemote, RemotePluginID: "plugin_notes"},
		MCPServers: map[string]string{"notes": `{"command":"notes-mcp"}`},
		Locations: []PluginSourceLocation{
			{Kind: PluginSourceCloud, ResourceURI: "plugin://plugin_notes"},
			{Kind: PluginSourceExecutor, EnvironmentID: "executor", PluginID: "notes@market", Root: "/notes"},
		},
	}
	thread := PluginsConfigToml{}
	settings := NewPluginCatalogConfig(thread, map[string]EnvironmentPluginsConfig{"executor": {}}, nil)
	contributions := (&PluginCatalog{Entries: []PluginCatalogEntry{entry}}).MCPServerContributionsWithConfig(settings, thread)
	if len(contributions) != 1 || contributions[0].PluginRoot != "/notes" {
		t.Fatalf("contributions = %#v, want cloud-authorized executor installation", contributions)
	}
	if contributions[0].RemotePluginID != "plugin_notes" {
		t.Fatalf("contribution remote identity = %q, want plugin_notes", contributions[0].RemotePluginID)
	}
}

func TestExecutorOnlyCatalogRequiresNamedInstallationLikeRust(t *testing.T) {
	entry := PluginCatalogEntry{
		ID:         PluginIdentity{Kind: PluginIdentityLocal, PluginID: "notes@market"},
		MCPServers: map[string]string{"notes": `{"command":"notes-mcp"}`},
		Locations:  []PluginSourceLocation{{Kind: PluginSourceExecutor, EnvironmentID: "executor", PluginID: "notes@market", Root: "/notes"}},
	}
	thread := PluginsConfigToml{}
	settings := NewPluginCatalogConfig(thread, map[string]EnvironmentPluginsConfig{
		"executor": {Default: &PluginsDefaultConfig{Enabled: true}},
	}, nil)
	if contributions := (&PluginCatalog{Entries: []PluginCatalogEntry{entry}}).MCPServerContributionsWithConfig(settings, thread); len(contributions) != 0 {
		t.Fatalf("default-only executor listed plugin: %#v", contributions)
	}
}

func TestCloudCatalogSummaryDoesNotReviveThreadDisabledInstallationLikeRust(t *testing.T) {
	disabled := false
	entry := PluginCatalogEntry{
		ID: PluginIdentity{Kind: PluginIdentityRemote, RemotePluginID: "plugin_notes"},
		Locations: []PluginSourceLocation{
			{Kind: PluginSourceCloud, ResourceURI: "plugin://plugin_notes"},
			{Kind: PluginSourceExecutor, EnvironmentID: "executor", PluginID: "notes@market", Root: "/notes"},
		},
	}
	thread := PluginsConfigToml{Plugins: map[string]PluginConfig{"notes@market": {Enabled: &disabled}}}
	settings := NewPluginCatalogConfig(thread, nil, nil)
	if summaries := (&PluginCatalog{Entries: []PluginCatalogEntry{entry}}).CapabilitySummariesWithConfig(settings, thread); len(summaries) != 0 {
		t.Fatalf("thread-disabled executor installation revived under remote identity: %#v", summaries)
	}
}
