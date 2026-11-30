package model

import "testing"

// Rust #64735 `From<CoreMultiAgentVersion> for app-server MultiAgentVersion`
// reports both V2 and V3 as `v2` because they share one runtime; the catalog
// must accept a `v3` model entry and project it back onto the app-server enum.
func TestListModelsProjectsV3OntoV2LikeRust(t *testing.T) {
	manager := NewStaticModelsManager(ModelsResponse{Models: []ModelInfo{
		{Slug: "v3", DisplayName: "V3", Visibility: VisibilityVisible, SupportedInAPI: true, Priority: 0, MultiAgentVersion: "v3"},
		{Slug: "v3-upper", DisplayName: "V3 upper", Visibility: VisibilityVisible, SupportedInAPI: true, Priority: 1, MultiAgentVersion: "V3"},
	}})
	response, err := NewModelService(manager).List(&ModelListParams{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	byID := make(map[string]ModelSummary, len(response.Data))
	for _, summary := range response.Data {
		byID[summary.ID] = summary
	}
	for _, id := range []string{"v3", "v3-upper"} {
		got := byID[id].MultiAgentVersion
		if got == nil || *got != "v2" {
			t.Fatalf("%s multi-agent version = %#v, want the shared runtime label v2", id, got)
		}
	}
	payload := marshalObjectForTest(t, response)
	for _, raw := range payload["data"].([]any) {
		model := raw.(map[string]any)
		if model["multiAgentVersion"] != "v2" {
			t.Fatalf("wire model = %#v, want multiAgentVersion v2", model)
		}
	}
}

// The catalog keeps `v3` as a known model version instead of dropping it, so the
// runtime selector can still resolve the model's declared tool set.
func TestKnownMultiAgentVersionKeepsV3LikeRust(t *testing.T) {
	if got := knownMultiAgentVersion(" V3 "); got != "v3" {
		t.Fatalf("knownMultiAgentVersion(V3) = %q, want v3", got)
	}
}

// Rust #64735 `model_supports_multi_agent_backend` takes the V2 arm for V3,
// because V3 only changes the tool set the shared runtime exposes.
func TestModelPresetSupportsMultiAgentBackendTreatsV3LikeV2LikeRust(t *testing.T) {
	disabled := ModelPreset{Model: "child", MultiAgentVersion: "disabled"}
	supported := ModelPreset{Model: "other", MultiAgentVersion: "v2"}
	for _, version := range []string{"v2", "v3", "V3"} {
		if ModelPresetSupportsMultiAgentBackend(disabled, version) {
			t.Fatalf("disabled preset accepted for %q, want the shared runtime to reject it", version)
		}
		if !ModelPresetSupportsMultiAgentBackend(supported, version) {
			t.Fatalf("v2 preset rejected for %q, want the shared runtime to accept it", version)
		}
	}
	for _, version := range []string{"", "v1", "disabled"} {
		if !ModelPresetSupportsMultiAgentBackend(disabled, version) {
			t.Fatalf("disabled preset rejected for %q, want the collab runtime to accept it", version)
		}
	}
}

// A spawn request resolved for a V3 parent filters candidates with the V2 rules,
// so a `disabled` preset is not offered as an alternative.
func TestSpawnAgentModelNameUsesV2CandidatesForV3LikeRust(t *testing.T) {
	available := []ModelPreset{
		{Model: "child", Visibility: VisibilityList, MultiAgentVersion: "disabled"},
		{Model: "sibling", Visibility: VisibilityList, MultiAgentVersion: "v2"},
	}
	if _, err := SpawnAgentModelName(available, "child", "v3"); err == nil {
		t.Fatal("SpawnAgentModelName() accepted a disabled preset on the shared runtime")
	}
	_, err := SpawnAgentModelName(available, "child", "v3")
	if err == nil {
		t.Fatal("expected an unknown-model error")
	}
	if got := err.Error(); got != "Unknown model `child` for spawn_agent. Available models: sibling" {
		t.Fatalf("error = %q", got)
	}
}
