package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/mcp"
	"codex_go/plugin"
)

// TestPluginMCPServerExplicitEnablementOverridesBundledValueLikeRust mirrors
// Rust #65775: true and false override the plugin manifest, while absent
// enablement (including a policy that only changes approvals) preserves it.
func TestPluginMCPServerExplicitEnablementOverridesBundledValueLikeRust(t *testing.T) {
	root := t.TempDir()
	manifest := `{"mcpServers":{"bundled_off":{"type":"http","url":"https://off.example/mcp","enabled":false},"bundled_on":{"type":"http","url":"https://on.example/mcp","enabled":true}}}`
	if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	plugins := plugin.NewPluginService()
	plugins.AddPlugin(plugin.PluginDetail{Summary: plugin.PluginSummary{
		ID:              "sample@local",
		Name:            "sample",
		MarketplaceName: "local",
		Installed:       true,
		Enabled:         true,
		Source:          plugin.PluginSource{Type: "local", Path: root},
	}})
	router := NewRuntimeRouter(RuntimeServices{Plugins: plugins})
	t.Cleanup(func() { _ = router.Close() })

	tests := []struct {
		name    string
		config  string
		wantOff bool
		wantOn  bool
	}{
		{name: "no policy", wantOff: false, wantOn: true},
		{name: "empty policy", config: "[plugins.\"sample@local\".mcp_servers.bundled_off]\n[plugins.\"sample@local\".mcp_servers.bundled_on]\n", wantOff: false, wantOn: true},
		{name: "approval only preserves bundled values", config: "[plugins.\"sample@local\".mcp_servers.bundled_off]\ndefault_tools_approval_mode = \"approve\"\n", wantOff: false, wantOn: true},
		{name: "explicit true and false override", config: "[plugins.\"sample@local\".mcp_servers.bundled_off]\nenabled = true\n[plugins.\"sample@local\".mcp_servers.bundled_on]\nenabled = false\n", wantOff: true, wantOn: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values, err := config.ParseConfigDocumentValues([]byte(test.config))
			if err != nil {
				t.Fatalf("ParseConfigDocumentValues() error = %v", err)
			}
			runtime := router.runtimeMCPConfigForThread(mcp.NewMCPServerContributionContext("thread", nil), values, t.TempDir(), nil, nil)
			if got := runtime.Servers["bundled_off"].Config.Enabled; got != test.wantOff {
				t.Fatalf("bundled_off enabled = %v, want %v", got, test.wantOff)
			}
			if got := runtime.Servers["bundled_on"].Config.Enabled; got != test.wantOn {
				t.Fatalf("bundled_on enabled = %v, want %v", got, test.wantOn)
			}
		})
	}
}
