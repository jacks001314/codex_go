package appserver

import (
	"testing"

	"codex_go/config"
)

// TestModelCatalogWorldStateGateLikeRust covers Rust's world-state gate after
// #66478: the in-context catalog section appears only when the feature is on and
// the hiding flag is off, so the new defaults keep the catalog out of the prompt.
func TestModelCatalogWorldStateGateLikeRust(t *testing.T) {
	cfg := func(values map[string]any) *config.Config {
		return &config.Config{Values: values}
	}
	cases := []struct {
		name   string
		cfg    *config.Config
		wanted bool
	}{
		{name: "defaults hide the catalog", cfg: cfg(map[string]any{}), wanted: false},
		{name: "showing requires disabling the hide flag", cfg: cfg(map[string]any{
			"features": map[string]any{"hide_model_catalog_in_context": false},
		}), wanted: true},
		{name: "context feature off", cfg: cfg(map[string]any{
			"features": map[string]any{"model_catalog_in_context": false, "hide_model_catalog_in_context": false},
		}), wanted: false},
		{name: "missing config", cfg: nil, wanted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelCatalogWorldStateEnabled(tc.cfg); got != tc.wanted {
				t.Fatalf("modelCatalogWorldStateEnabled() = %v, want %v", got, tc.wanted)
			}
		})
	}
}
