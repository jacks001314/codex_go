package model

import (
	"strings"
	"testing"
)

// Mirrors Rust's spawn-agent model resolution: the requested model must be
// advertised for the active multi-agent backend, and the error lists the
// picker-visible candidates, capped at sixteen (#62051).
func TestSpawnAgentModelNameMatchesRust(t *testing.T) {
	available := []ModelPreset{
		{Model: "v2-visible", Visibility: VisibilityList, MultiAgentVersion: "v2", DefaultReasoningLevel: "medium", SupportedReasoningLevels: []string{"low", "medium", "high"}},
		{Model: "v1-visible", Visibility: VisibilityList, MultiAgentVersion: "v1"},
		{Model: "unversioned", Visibility: VisibilityList},
		{Model: "v2-hidden", Visibility: VisibilityHide, MultiAgentVersion: "v2"},
		{Model: "v2-disabled", Visibility: VisibilityList, MultiAgentVersion: "disabled"},
	}

	// The V2 backend accepts modules that are not explicitly disabled, including
	// presets with no version or a v1 version (Rust model_supports_multi_agent_backend).
	for _, want := range []string{"v2-visible", "v1-visible", "unversioned"} {
		got, err := SpawnAgentModelName(available, want, "v2")
		if err != nil || got != want {
			t.Fatalf("SpawnAgentModelName(%q, v2) = %q/%v, want %q", want, got, err, want)
		}
	}
	// An explicitly disabled preset is rejected even though it is visible.
	_, err := SpawnAgentModelName(available, "v2-disabled", "v2")
	if err == nil || !strings.Contains(err.Error(), "Unknown model `v2-disabled`") {
		t.Fatalf("disabled preset error = %v", err)
	}
	// The available list only names picker-visible candidates for this backend.
	if !strings.Contains(err.Error(), "Available models: v2-visible, v1-visible, unversioned") {
		t.Fatalf("available models = %v", err)
	}
	// Other backends accept every preset.
	if _, err := SpawnAgentModelName(available, "v2-disabled", "v1"); err != nil {
		t.Fatalf("v1 lookup of a disabled preset = %v", err)
	}
	if ModelPresetSupportsMultiAgentBackend(ModelPreset{MultiAgentVersion: "disabled"}, "v2") {
		t.Fatal("a disabled preset must not support the V2 backend")
	}
}

func TestSpawnAgentModelNameCapsAvailableModels(t *testing.T) {
	names := make([]string, 0, 17)
	for char := 'a'; char <= 'q'; char++ {
		names = append(names, string(char))
	}
	available := make([]ModelPreset, 0, len(names))
	for _, name := range names {
		available = append(available, ModelPreset{Model: name, Visibility: VisibilityList, MultiAgentVersion: "v2"})
	}
	_, err := SpawnAgentModelName(available, "missing", "v2")
	if err == nil {
		t.Fatal("an unknown model must fail")
	}
	_, available2, found := strings.Cut(err.Error(), "Available models: ")
	if want := strings.Join(names[:MaxSpawnAgentModelOverrides], ", "); !found || available2 != want {
		t.Fatalf("available models were not capped at %d: %v", MaxSpawnAgentModelOverrides, err)
	}
}

// Mirrors Rust's validate_spawn_agent_reasoning_effort message.
func TestValidateSpawnAgentReasoningEffortMatchesRust(t *testing.T) {
	supported := []string{"low", "medium", "high"}
	if err := ValidateSpawnAgentReasoningEffort("gpt-5.4", supported, "high"); err != nil {
		t.Fatalf("supported effort rejected: %v", err)
	}
	err := ValidateSpawnAgentReasoningEffort("gpt-5.4", supported, "ultra")
	if err == nil {
		t.Fatal("an unsupported effort must fail")
	}
	want := "Reasoning effort `ultra` is not supported for model `gpt-5.4`. Supported reasoning efforts: low, medium, high"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

// Mirrors Rust #65592 `catalog_selection_tests.rs`
// (`selects_hidden_models_but_only_suggests_visible_names_in_catalog_order`):
// hidden presets stay selectable, but only visible names are suggested, in
// catalog order and capped by the caller's limit.
func TestSpawnAgentModelNameSelectsHiddenButSuggestsVisibleLikeRust(t *testing.T) {
	available := []ModelPreset{
		{Model: "hidden", Visibility: VisibilityHide, MultiAgentVersion: "v2"},
		{Model: "second", Visibility: VisibilityList, MultiAgentVersion: "v2"},
		{Model: "first", Visibility: VisibilityList, MultiAgentVersion: "v2"},
		{Model: "last", Visibility: VisibilityList, MultiAgentVersion: "v2"},
	}
	got, err := SpawnAgentModelName(available, "hidden", "v2")
	if err != nil || got != "hidden" {
		t.Fatalf("SpawnAgentModelName(hidden) = %q/%v, want the hidden preset", got, err)
	}
	_, err = SpawnAgentModelName(available, "missing", "v2")
	if err == nil {
		t.Fatal("an unknown model must fail")
	}
	_, suggestions, found := strings.Cut(err.Error(), "Available models: ")
	if want := "second, first, last"; !found || suggestions != want {
		t.Fatalf("available models = %q, want %q", suggestions, want)
	}
}

// Mirrors Rust #65592 `accepts_exactly_the_advertised_efforts`: comparison is
// exact, custom efforts count, and the refusal lists the advertised efforts -
// including the empty-list shape.
func TestValidateSpawnAgentReasoningEffortExactLikeRust(t *testing.T) {
	supported := []string{"high", "persistent", "future"}
	for _, effort := range supported {
		if err := ValidateSpawnAgentReasoningEffort("test", supported, effort); err != nil {
			t.Fatalf("advertised effort %q rejected: %v", effort, err)
		}
	}
	err := ValidateSpawnAgentReasoningEffort("test", supported, "low")
	if err == nil {
		t.Fatal("an unadvertised effort must fail")
	}
	want := "Reasoning effort `low` is not supported for model `test`. Supported reasoning efforts: high, persistent, future"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
	err = ValidateSpawnAgentReasoningEffort("test", nil, "persistent")
	if err == nil {
		t.Fatal("a model advertising no effort must reject every effort")
	}
	want = "Reasoning effort `persistent` is not supported for model `test`. Supported reasoning efforts: "
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}
