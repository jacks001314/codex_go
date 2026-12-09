package appserver

import (
	"testing"

	"codex_go/model"
)

// TestSpawnAgentServiceTierFilteringLikeRust covers Rust #66478's
// `agent_model_listing` tier filter: a service tier reaches the
// `list_agent_models` listing only when the spawn argument exposes tiers and the
// session's feature settings allow that tier.
func TestSpawnAgentServiceTierFilteringLikeRust(t *testing.T) {
	preset := model.ModelPreset{Model: "gpt-5.1-codex", ServiceTiers: []string{"flex", "ultrafast", "priority"}}
	settings := map[string]bool{"fast_mode": false, "ultrafast_mode": true}

	if got := filterSpawnAgentServiceTiers(preset, false, settings); len(got.ServiceTiers) != 0 {
		t.Fatalf("hidden tiers = %#v, want none", got.ServiceTiers)
	}
	got := filterSpawnAgentServiceTiers(preset, true, settings)
	want := []string{"flex", "ultrafast"}
	if len(got.ServiceTiers) != len(want) {
		t.Fatalf("tiers = %#v, want %#v", got.ServiceTiers, want)
	}
	for index, tier := range want {
		if got.ServiceTiers[index] != tier {
			t.Fatalf("tiers = %#v, want %#v", got.ServiceTiers, want)
		}
	}
	if preset.ServiceTiers[1] != "ultrafast" {
		t.Fatalf("filtering mutated the source preset: %#v", preset.ServiceTiers)
	}
}
