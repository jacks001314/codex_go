package config

import (
	"fmt"
	"sort"
	"strings"

	featureflags "codex_go/features"
)

func recordWrittenManagedFeature(written map[string]struct{}, segments []string, value any) {
	if len(segments) == 0 || segments[0] != "features" {
		return
	}
	if len(segments) > 1 {
		written[segments[1]] = struct{}{}
		return
	}
	table, ok := value.(map[string]any)
	if !ok {
		return
	}
	for key := range table {
		written[key] = struct{}{}
	}
}

// validateManagedFeatureSettingsForWrite mirrors the write-time half of Rust
// #65740's validate_feature_requirements_for_config_toml. The complete candidate
// is normalized against managed pins, but the explicit conflict check is limited
// to values the batch actually wrote (including no-op rewrites of stale values).
func validateManagedFeatureSettingsForWrite(
	values map[string]any,
	writtenFeatures map[string]struct{},
	writtenSegments [][]string,
	requirements *ConfigRequirements,
) error {
	if requirements == nil {
		return nil
	}
	// Rust resolves the runtime auth mode against the complete candidate before
	// checking written feature values.
	if err := validateRuntimeAuthModeForWrite(values, requirements); err != nil {
		return err
	}
	pinned := pinnedManagedFeatures(requirements.FeatureRequirements)
	if len(pinned) == 0 {
		return nil
	}
	if err := validateExplicitManagedFeatureSettings(values, writtenFeatures, writtenSegments, pinned); err != nil {
		return err
	}
	return validateNormalizedManagedFeatureSettings(values, pinned)
}

// validateRuntimeAuthModeForWrite returns Rust's ConstraintError display form,
// which differs from the startup-warning wrapper used while loading config.
func validateRuntimeAuthModeForWrite(values map[string]any, requirements *ConfigRequirements) error {
	if requirements == nil || requirements.RuntimeAuthMode == nil {
		return nil
	}
	configured, ok := runtimeAuthModeFromValues(values)
	if !ok || configured == *requirements.RuntimeAuthMode {
		return nil
	}
	return fmt.Errorf(
		"invalid value for `features.runtime_agent_instances.mode`: `%s` is not in the allowed set %s (set by %s)",
		runtimeAuthModeRustDebug(configured),
		runtimeAuthModeRustDebug(*requirements.RuntimeAuthMode),
		managedRequirementSource,
	)
}

// pinnedManagedFeatures mirrors managed_features::parse_feature_requirements.
// Requirements are iterated in BTreeMap order so alias overrides stay
// deterministic.
func pinnedManagedFeatures(requirements map[string]bool) map[string]bool {
	if len(requirements) == 0 {
		return nil
	}
	keys := make([]string, 0, len(requirements))
	for key := range requirements {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pinned := map[string]bool{}
	for _, key := range keys {
		switch strings.TrimSpace(key) {
		case "personality", "plugin_discovery_prefetch",
			"worktrees", "realtime_conversation",
			"shell_zsh_fork", "unified_exec_zsh_fork",
			"guardianv2.thread_context":
			// Rust ignores these retired or non-pinning requirement keys.
			continue
		case "auto_review":
			pinned["guardian_approval"] = requirements[key]
			continue
		}
		canonical, _, ok := featureflags.RequirementKey(key)
		if ok {
			pinned[canonical] = requirements[key]
		}
	}
	return pinned
}

func validateExplicitManagedFeatureSettings(
	values map[string]any,
	writtenFeatures map[string]struct{},
	writtenSegments [][]string,
	pinned map[string]bool,
) error {
	features, _ := values["features"].(map[string]any)
	keys := make([]string, 0, len(writtenFeatures))
	for key := range writtenFeatures {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "daemon_updates" {
			// Rust FeaturesToml::entries removes this requirements-only gate.
			continue
		}
		value, ok := features[key]
		if !ok {
			continue
		}
		// Rust FeaturesToml::entries exposes this structured field as an
		// independent canonical feature. It does not require guardianv3.enabled
		// to be present, so check it before the generic root-toggle path below.
		if key == "guardianv3" {
			table, _ := value.(map[string]any)
			if shadow, ok := table["shadow_enabled"].(bool); ok {
				if required, pinnedFeature := pinned["guardianv3.shadow_enabled"]; pinnedFeature && required != shadow {
					return invalidManagedFeatureValue("features.guardianv3.shadow_enabled", shadow, pinned)
				}
			}
		}
		enabled, ok := configuredFeatureEnabled(key, value)
		if !ok {
			continue
		}
		canonical, _, known := featureflags.RequirementKey(key)
		if !known {
			continue
		}
		if required, pinnedFeature := pinned[canonical]; pinnedFeature && required != enabled {
			return invalidManagedFeatureValue("features."+key, enabled, pinned)
		}
	}
	if !wroteTopLevelSegment(writtenSegments, "experimental_use_unified_exec_tool") {
		return nil
	}
	if enabled, ok := values["experimental_use_unified_exec_tool"].(bool); ok {
		if required, pinnedFeature := pinned["unified_exec"]; pinnedFeature && required != enabled {
			return invalidManagedFeatureValue("experimental_use_unified_exec_tool", enabled, pinned)
		}
	}
	return nil
}

// configuredFeatureEnabled matches FeaturesToml::entries: scalar toggles and
// structured feature tables contribute only their enabled/toggle field.
func configuredFeatureEnabled(key string, value any) (bool, bool) {
	if enabled, ok := value.(bool); ok {
		return enabled, true
	}
	table, ok := value.(map[string]any)
	if !ok {
		return false, false
	}
	toggle := featureflags.ToggleField(key)
	if enabled, ok := table[toggle].(bool); ok {
		return enabled, true
	}
	if toggle != "enabled" {
		if enabled, ok := table["enabled"].(bool); ok {
			return enabled, true
		}
	}
	return false, false
}

func wroteTopLevelSegment(segments [][]string, root string) bool {
	for _, segments := range segments {
		if len(segments) > 0 && segments[0] == root {
			return true
		}
	}
	return false
}

// validateNormalizedManagedFeatureSettings mirrors
// Features::from_sources + ManagedFeatures::from_configured(normalize_candidate):
// managed pins win during normalization, then dependency normalization runs, and
// any pin changed by a dependency is rejected.
func validateNormalizedManagedFeatureSettings(values map[string]any, pinned map[string]bool) error {
	raw := map[string]any{}
	if table, ok := values["features"].(map[string]any); ok {
		for key, value := range table {
			raw[key] = value
		}
	}
	delete(raw, "daemon_updates")
	if enabled, ok := values["experimental_use_unified_exec_tool"].(bool); ok {
		raw["experimental_use_unified_exec_tool"] = enabled
	}
	settings, _ := featureflags.ResolveSettings(raw)
	for feature, enabled := range pinned {
		settings[feature] = enabled
	}
	// Features::normalize_dependencies currently has one dependency edge.
	if settings["code_mode_only"] {
		settings["code_mode"] = true
	}
	for _, feature := range managedFeatureKeysInDisplayOrder(pinned) {
		required := pinned[feature]
		actual := featureflags.Enabled(settings, feature)
		if actual != required {
			return fmt.Errorf(
				"invalid value for `features`: `%s=%t` is not in the allowed set %s (set by %s)",
				feature, actual, managedFeatureRequirementsDisplay(pinned), managedRequirementSource,
			)
		}
	}
	return nil
}

func invalidManagedFeatureValue(path string, enabled bool, pinned map[string]bool) error {
	return fmt.Errorf(
		"invalid value for `features`: `%s=%t` is not in the allowed set %s (set by %s)",
		path, enabled, managedFeatureRequirementsDisplay(pinned), managedRequirementSource,
	)
}

// managedFeatureRequirementsDisplay follows the feature registry order used by
// Go's shared source surface, falling back to key order for unknown entries.
func managedFeatureRequirementsDisplay(pinned map[string]bool) string {
	keys := managedFeatureKeysInDisplayOrder(pinned)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%t", key, pinned[key]))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func managedFeatureKeysInDisplayOrder(pinned map[string]bool) []string {
	order := map[string]int{}
	for index, spec := range featureflags.Registry {
		order[spec.Key] = index
	}
	keys := make([]string, 0, len(pinned))
	for key := range pinned {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, leftOK := order[keys[i]]
		right, rightOK := order[keys[j]]
		if leftOK && rightOK {
			return left < right
		}
		if leftOK != rightOK {
			return leftOK
		}
		return keys[i] < keys[j]
	})
	return keys
}
