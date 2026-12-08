package plugin

import "testing"

// TestConnectorSupportsEncryptedArgumentsShipsEmptyLikeRust pins Rust #66308's
// empty connector allowlist: no connector is cleared to hand encrypted tool
// arguments to Guardian, however it is configured.
func TestConnectorSupportsEncryptedArgumentsShipsEmptyLikeRust(t *testing.T) {
	enabled := true
	plugins := PluginsConfigToml{Plugins: map[string]PluginConfig{
		"connector_openai_drive@openai-curated": {Enabled: &enabled},
	}}
	if plugins.ConnectorSupportsEncryptedArguments("connector_openai_drive") {
		t.Fatal("empty allowlist reported a supported connector")
	}
	if plugins.ConnectorSupportsEncryptedArguments("") {
		t.Fatal("empty connector id reported as supported")
	}
}

// TestConnectorSupportsEncryptedArgumentsRequiresEnabledPlugin covers the
// enablement half of the allowlist check for the first connector that joins it.
func TestConnectorSupportsEncryptedArgumentsRequiresEnabledPlugin(t *testing.T) {
	original := encryptedArgumentsConnectors
	encryptedArgumentsConnectors = []struct {
		ConnectorID string
		PluginID    string
	}{{ConnectorID: "connector_openai_drive", PluginID: "drive@openai-curated"}}
	t.Cleanup(func() { encryptedArgumentsConnectors = original })

	enabled, disabled := true, false
	cases := []struct {
		name    string
		plugins PluginsConfigToml
		want    bool
	}{
		{"explicitly enabled", PluginsConfigToml{Plugins: map[string]PluginConfig{"drive@openai-curated": {Enabled: &enabled}}}, true},
		{"explicitly disabled", PluginsConfigToml{Plugins: map[string]PluginConfig{"drive@openai-curated": {Enabled: &disabled}}}, false},
		{"inherited from default", PluginsConfigToml{Default: &PluginsDefaultConfig{Enabled: true}}, false},
		{"absent plugin", PluginsConfigToml{}, false},
	}
	for _, testCase := range cases {
		if got := testCase.plugins.ConnectorSupportsEncryptedArguments("connector_openai_drive"); got != testCase.want {
			t.Fatalf("%s: ConnectorSupportsEncryptedArguments = %t, want %t", testCase.name, got, testCase.want)
		}
	}
	if (PluginsConfigToml{}).ConnectorSupportsEncryptedArguments("connector_openai_calendar") {
		t.Fatal("unlisted connector reported as supported")
	}
}
