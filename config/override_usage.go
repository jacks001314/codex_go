package config

import "strings"

// Rust parity: codex-rs/utils/cli/src/override_usage.rs (#65578). A launch's
// explicit `-c`/`--config` entries are captured once, at the command boundary
// and before dedicated flags expand into configuration entries, so the reported
// keys are the ones the caller actually passed.
const (
	// OverrideUsageLaunchMetric counts launches that passed explicit overrides.
	OverrideUsageLaunchMetric = "codex.cli.config_override.launch"
	// OverrideUsageKeyMetric counts each distinct canonical key a launch set.
	OverrideUsageKeyMetric = "codex.cli.config_override.key"
)

// OverrideUsage is the frozen-schema view of one launch's explicit overrides.
type OverrideUsage struct {
	keys            []string
	explicitEntries int
}

// CaptureOverrideUsage resolves the frozen schema keys this launch's explicit
// entries set and remembers how many entries were explicit. An override path the
// frozen schema does not know is rejected with Rust's dedicated-flag guidance.
func CaptureOverrideUsage(raw []string) (OverrideUsage, error) {
	keys, err := LegacyOverrideKeys(raw)
	if err != nil {
		return OverrideUsage{}, err
	}
	return OverrideUsage{keys: keys, explicitEntries: len(raw)}, nil
}

// ExplicitEntries reports how many raw entries the launch passed explicitly. A
// TUI launch drops them before re-checking the daemon exclusion.
func (u OverrideUsage) ExplicitEntries() int {
	return u.explicitEntries
}

// Keys returns the sorted canonical keys this launch set.
func (u OverrideUsage) Keys() []string {
	return append([]string(nil), u.keys...)
}

// Record emits one launch counter and one counter per distinct canonical key. It
// records nothing when analytics are explicitly disabled or the launch passed no
// legacy keys, and it never reports configuration values.
func (u OverrideUsage) Record(analyticsEnabled *bool, command string, soleExclusion string, counter func(name string, tags map[string]string)) {
	if counter == nil || (analyticsEnabled != nil && !*analyticsEnabled) || len(u.keys) == 0 {
		return
	}
	cardinality := "multiple"
	if len(u.keys) == 1 {
		cardinality = "single"
	}
	tags := map[string]string{
		"command":               command,
		"sole_daemon_exclusion": soleExclusion,
		"keys":                  cardinality,
	}
	counter(OverrideUsageLaunchMetric, tags)
	for _, key := range u.keys {
		keyTags := map[string]string{
			"command":               command,
			"sole_daemon_exclusion": soleExclusion,
			"keys":                  cardinality,
			// OTel tag values do not accept the schema wildcard.
			"key": strings.ReplaceAll(key, "*", "_"),
		}
		counter(OverrideUsageKeyMetric, keyTags)
	}
}
