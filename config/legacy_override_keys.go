package config

import (
	"sort"
	"strings"
)

// LegacyOverrideKeys reports the frozen configuration schema keys a launch's
// `-c`/`--config` overrides set (Rust CliConfigOverrides::legacy_keys). Dynamic
// map keys and profile names collapse onto `*`, lists contribute each element's
// key, and frozen loader/serde aliases coalesce onto their canonical key. An
// unknown field is rejected with Rust's dedicated-flag guidance.
func LegacyOverrideKeys(raw []string) ([]string, error) {
	overrides, err := ParseOverrides(legacyValidatingEntries(raw))
	if err != nil {
		return nil, err
	}
	keys := make(map[string]struct{}, len(overrides))
	for _, override := range overrides {
		field := ""
		for _, segment := range strings.Split(override.Path, ".") {
			field, err = legacyOverrideField(field, segment)
			if err != nil {
				return nil, err
			}
		}
		if err := collectLegacyOverrideKeys(field, override.Value, keys); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	sort.Strings(out)
	return out, nil
}

// legacyValidatingEntries keeps the entries this validation judges. Rust leaves a
// missing `=` and an empty key to each command's usual error channel, so a
// launch that also passed a well-formed override still reports its keys.
func legacyValidatingEntries(raw []string) []string {
	entries := make([]string, 0, len(raw))
	for _, entry := range raw {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		entries = append(entries, entry)
	}
	return entries
}

// legacyOverrideField resolves one override path segment against the frozen
// field table, masking a dynamic map key as `*` (Rust legacy_field).
func legacyOverrideField(parent string, segment string) (string, error) {
	fields := frozenLegacyFields(parent)
	if fields == "**" {
		return parent, nil
	}
	separator := ""
	if parent != "" {
		separator = "."
	}
	names := strings.Fields(fields)
	for _, name := range names {
		if name == segment {
			return parent + separator + name, nil
		}
	}
	for _, name := range names {
		if name == "*" {
			return parent + separator + name, nil
		}
	}
	return "", &OverrideError{Message: "unknown configuration field `" + parent + separator + segment +
		"` for -c/--config. Use a dedicated flag or set the key in config.toml."}
}

// collectLegacyOverrideKeys walks one override value the way Rust's
// collect_legacy_keys does: tables under a named field contribute their
// children, list elements contribute their own key, and everything else is a
// reported leaf.
func collectLegacyOverrideKeys(path string, value any, keys map[string]struct{}) error {
	if table, ok := value.(map[string]any); ok && len(table) > 0 && frozenLegacyFields(path) != "**" {
		for name, child := range table {
			field, err := legacyOverrideField(path, name)
			if err != nil {
				return err
			}
			if err := collectLegacyOverrideKeys(field, child, keys); err != nil {
				return err
			}
		}
		return nil
	}
	if items, ok := value.([]any); ok && len(items) > 0 {
		for _, item := range items {
			if err := collectLegacyOverrideKeys(path, item, keys); err != nil {
				return err
			}
		}
		return nil
	}
	keys[canonicalLegacyOverrideKey(path)] = struct{}{}
	return nil
}

// canonicalLegacyOverrideKey coalesces frozen loader and serde aliases only for
// key reporting (Rust collect_legacy_keys).
func canonicalLegacyOverrideKey(key string) string {
	switch key {
	case "agents.max_threads":
		return "agents.max_concurrent_threads_per_session"
	case "memories.no_memories_if_mcp_or_web_search":
		return "memories.disable_on_external_context"
	case "tui.whimsy":
		return "tui.effects.starfield"
	case "ghost_snapshot.ignore_untracked_files_over_bytes":
		return "ghost_snapshot.ignore_large_untracked_files"
	case "ghost_snapshot.large_untracked_dir_warning_threshold":
		return "ghost_snapshot.ignore_large_untracked_dirs"
	default:
		return key
	}
}
