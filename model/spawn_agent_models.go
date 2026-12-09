package model

import (
	"fmt"
	"strings"
)

// MaxSpawnAgentModelOverrides caps how many models an unknown-model error lists
// (Rust `MAX_SPAWN_AGENT_MODEL_OVERRIDES`, #62051).
const MaxSpawnAgentModelOverrides = 16

// ModelPresetShowInPicker mirrors Rust `ModelPreset::show_in_picker`, which is
// `visibility == ModelVisibility::List`. The Go TUI picker additionally accepts
// the Go-only "visible" value, so this stays a separate predicate.
func ModelPresetShowInPicker(preset ModelPreset) bool {
	return strings.EqualFold(strings.TrimSpace(preset.Visibility), VisibilityList)
}

// ModelPresetSupportsMultiAgentBackend mirrors Rust's
// `model_supports_multi_agent_backend`: the V2 runtime accepts every preset that
// is not explicitly disabled, and the other backends accept every preset. V3
// selects a different tool set on that same runtime (Rust #64735), so it takes
// the V2 arm.
func ModelPresetSupportsMultiAgentBackend(preset ModelPreset, multiAgentVersion string) bool {
	switch strings.ToLower(strings.TrimSpace(multiAgentVersion)) {
	case "v2", "v3":
	default:
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(preset.MultiAgentVersion), "disabled")
}

// SpawnAgentModelName resolves a requested spawn-agent model against the catalog
// presets (Rust `find_spawn_agent_model_name`): the model must be advertised for
// the active multi-agent backend, and the error lists the picker-visible
// candidates, capped at MaxSpawnAgentModelOverrides.
func SpawnAgentModelName(available []ModelPreset, requested string, multiAgentVersion string) (string, error) {
	requested = strings.TrimSpace(requested)
	for _, candidate := range available {
		if strings.TrimSpace(candidate.Model) == requested &&
			ModelPresetSupportsMultiAgentBackend(candidate, multiAgentVersion) {
			return candidate.Model, nil
		}
	}
	names := make([]string, 0, MaxSpawnAgentModelOverrides)
	for _, candidate := range available {
		if !ModelPresetShowInPicker(candidate) || !ModelPresetSupportsMultiAgentBackend(candidate, multiAgentVersion) {
			continue
		}
		names = append(names, candidate.Model)
		if len(names) == MaxSpawnAgentModelOverrides {
			break
		}
	}
	return "", fmt.Errorf("Unknown model `%s` for spawn_agent. Available models: %s", requested, strings.Join(names, ", "))
}

// MaxReasoningEffortCharsInSpawnAgentDescription mirrors Rust
// MAX_REASONING_EFFORT_CHARS_IN_SPAWN_AGENT_DESCRIPTION.
const MaxReasoningEffortCharsInSpawnAgentDescription = 64

// SpawnAgentModelsDescription mirrors Rust's `spawn_agent_models_description`
// (codex-rs/core/src/tools/handlers/multi_agents_spec.rs): the picker-visible,
// backend-compatible spawn choices rendered as the `list_agent_models` output
// (Rust #66478).
func SpawnAgentModelsDescription(available []ModelPreset, multiAgentVersion string) string {
	lines := make([]string, 0, MaxSpawnAgentModelOverrides)
	for _, preset := range available {
		if len(lines) == MaxSpawnAgentModelOverrides {
			break
		}
		if !ModelPresetShowInPicker(preset) || !ModelPresetSupportsMultiAgentBackend(preset, multiAgentVersion) {
			continue
		}
		line := "- `" + preset.Model + "`: " + preset.Description
		if efforts := spawnAgentReasoningEfforts(preset); efforts != "" {
			line += " Reasoning efforts: " + efforts + "."
		}
		if len(preset.ServiceTiers) > 0 {
			line += " Service tiers: " + strings.Join(preset.ServiceTiers, ", ") + "."
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "No picker-visible model overrides are currently loaded."
	}
	return "Available model overrides (optional; inherited parent model is preferred):\n" +
		strings.Join(lines, "\n")
}

func spawnAgentReasoningEfforts(preset ModelPreset) string {
	efforts := make([]string, 0, len(preset.SupportedReasoningLevels))
	for _, level := range preset.SupportedReasoningLevels {
		effort := truncateReasoningEffort(level)
		if level == preset.DefaultReasoningLevel {
			effort += " (default)"
		}
		efforts = append(efforts, effort)
	}
	return strings.Join(efforts, ", ")
}

func truncateReasoningEffort(value string) string {
	runes := []rune(value)
	if len(runes) > MaxReasoningEffortCharsInSpawnAgentDescription {
		return string(runes[:MaxReasoningEffortCharsInSpawnAgentDescription])
	}
	return value
}

// ValidateSpawnAgentReasoningEffort mirrors Rust's
// `validate_spawn_agent_reasoning_effort`.
func ValidateSpawnAgentReasoningEffort(model string, supported []string, requested string) error {
	requested = strings.TrimSpace(requested)
	for _, level := range supported {
		if strings.TrimSpace(level) == requested {
			return nil
		}
	}
	return fmt.Errorf(
		"Reasoning effort `%s` is not supported for model `%s`. Supported reasoning efforts: %s",
		requested,
		model,
		strings.Join(supported, ", "),
	)
}
