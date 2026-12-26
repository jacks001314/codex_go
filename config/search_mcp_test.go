package config

import "testing"

func TestOrchestratorMCPEnabledMatchesRustDefaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *Config
		want bool
	}{
		{name: "nil", cfg: nil, want: true},
		{name: "default", cfg: &Config{}, want: true},
		{name: "explicit true", cfg: &Config{Values: map[string]any{"orchestrator": map[string]any{"mcp": map[string]any{"enabled": true}}}}, want: true},
		{name: "explicit false", cfg: &Config{Values: map[string]any{"orchestrator": map[string]any{"mcp": map[string]any{"enabled": false}}}}, want: false},
		{name: "host-only false", cfg: &Config{Values: map[string]any{"orchestrator_mcp_enabled": false}}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.OrchestratorMCPEnabled(); got != tc.want {
				t.Fatalf("OrchestratorMCPEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}
