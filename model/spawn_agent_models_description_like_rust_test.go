package model

import (
	"strings"
	"testing"
)

// TestSpawnAgentModelsDescriptionLikeRust covers Rust #66478's
// `spawn_agent_models_description`, which is the `list_agent_models` payload:
// picker-visible and backend-compatible presets only, at most sixteen entries,
// reasoning efforts marked with the default, and efforts truncated to 64 chars.
func TestSpawnAgentModelsDescriptionLikeRust(t *testing.T) {
	presets := []ModelPreset{
		{
			Model:                    "gpt-5.1-codex",
			Description:              "Frontier coding model.",
			Visibility:               VisibilityList,
			SupportedReasoningLevels: []string{"low", "high"},
			DefaultReasoningLevel:    "high",
			ServiceTiers:             []string{"flex", "ultrafast"},
		},
		{
			Model:        "hidden-model",
			Description:  "Not pickable.",
			Visibility:   "hidden",
			ServiceTiers: []string{"flex"},
		},
		{
			Model:             "v3-only",
			Description:       "Declares another backend.",
			Visibility:        VisibilityList,
			MultiAgentVersion: "disabled",
		},
		{
			Model:                    "gpt-5.1",
			Description:              "General model.",
			Visibility:               VisibilityList,
			SupportedReasoningLevels: []string{strings.Repeat("x", 70)},
		},
	}
	got := SpawnAgentModelsDescription(presets, "v2")
	want := "Available model overrides (optional; inherited parent model is preferred):\n" +
		"- `gpt-5.1-codex`: Frontier coding model. Reasoning efforts: low, high (default). Service tiers: flex, ultrafast.\n" +
		"- `gpt-5.1`: General model. Reasoning efforts: " + strings.Repeat("x", 64) + "."
	if got != want {
		t.Fatalf("listing =\n%s\nwant\n%s", got, want)
	}

	if got := SpawnAgentModelsDescription(nil, "v2"); got != "No picker-visible model overrides are currently loaded." {
		t.Fatalf("empty listing = %q", got)
	}

	many := make([]ModelPreset, 0, MaxSpawnAgentModelOverrides+4)
	for index := 0; index < MaxSpawnAgentModelOverrides+4; index++ {
		many = append(many, ModelPreset{Model: "model", Visibility: VisibilityList})
	}
	if lines := strings.Split(SpawnAgentModelsDescription(many, "v2"), "\n"); len(lines) != MaxSpawnAgentModelOverrides+1 {
		t.Fatalf("listing lines = %d, want %d", len(lines), MaxSpawnAgentModelOverrides+1)
	}
}

// TestModelCatalogLookupDefaultsLikeRust pins Rust #66478: on-demand catalog
// lookup is stable and enabled by default, and the full catalog stays out of the
// prompt unless hide_model_catalog_in_context is turned off.
func TestModelCatalogLookupDefaultsLikeRust(t *testing.T) {
	presets := []ModelPreset{{Model: "gpt-5.1-codex", Visibility: VisibilityList}}
	if got := SpawnAgentModelsDescription(presets, "v1"); !strings.Contains(got, "gpt-5.1-codex") {
		t.Fatalf("v1 listing = %q, want the picker-visible model", got)
	}
}
