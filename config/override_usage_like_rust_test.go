package config

import (
	"reflect"
	"testing"
)

// TestOverrideUsageRedactsDynamicNamesAndDeduplicatesKeysLikeRust ports
// override_usage_tests::launch_counts_redact_dynamic_names_and_deduplicate_keys.
func TestOverrideUsageRedactsDynamicNamesAndDeduplicatesKeysLikeRust(t *testing.T) {
	usage, err := CaptureOverrideUsage([]string{
		"model=private-model",
		"model=another-model",
		"mcp_servers.private-server.env.SECRET=private-value",
	})
	if err != nil {
		t.Fatalf("CaptureOverrideUsage() error = %v", err)
	}
	var keys []string
	launches := 0
	usage.Record(nil, "resume", "auto_start", func(name string, tags map[string]string) {
		if tags["sole_daemon_exclusion"] != "auto_start" || tags["command"] != "resume" {
			t.Fatalf("tags = %#v", tags)
		}
		if key, ok := tags["key"]; ok {
			if name != OverrideUsageKeyMetric {
				t.Fatalf("key counter name = %q", name)
			}
			keys = append(keys, key)
			return
		}
		if name != OverrideUsageLaunchMetric {
			t.Fatalf("launch counter name = %q", name)
		}
		if tags["keys"] != "multiple" {
			t.Fatalf("cardinality = %q", tags["keys"])
		}
		launches++
	})
	if launches != 1 {
		t.Fatalf("launch counters = %d, want 1", launches)
	}
	if want := []string{"mcp_servers._.env._", "model"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %#v, want %#v", keys, want)
	}
	if usage.ExplicitEntries() != 3 {
		t.Fatalf("ExplicitEntries() = %d, want 3", usage.ExplicitEntries())
	}

	disabled := false
	usage.Record(&disabled, "resume", "auto_start", func(string, map[string]string) {
		t.Fatal("analytics opt-out must suppress every override metric")
	})
}

// TestOverrideUsageCoalescesAliasesLikeRust ports
// override_usage_tests::aliases_count_as_one_canonical_field.
func TestOverrideUsageCoalescesAliasesLikeRust(t *testing.T) {
	const key = "agents.max_concurrent_threads_per_session"
	usage, err := CaptureOverrideUsage([]string{
		"agents={max_threads=4}",
		key + "=4",
	})
	if err != nil {
		t.Fatalf("CaptureOverrideUsage() error = %v", err)
	}
	if usage.ExplicitEntries() != 2 {
		t.Fatalf("ExplicitEntries() = %d, want 2", usage.ExplicitEntries())
	}
	if got := usage.Keys(); !reflect.DeepEqual(got, []string{key}) {
		t.Fatalf("Keys() = %#v, want the canonical alias only", got)
	}
}

// TestOverrideUsageRejectsUnknownFieldsLikeRust keeps an unresolvable override
// path from being counted, matching the dedicated-flag guidance callers surface.
func TestOverrideUsageRejectsUnknownFieldsLikeRust(t *testing.T) {
	if _, err := CaptureOverrideUsage([]string{"not_a_real_field=1"}); err == nil {
		t.Fatal("CaptureOverrideUsage() error = nil, want the unknown-field rejection")
	}
}

// TestOverrideUsageRecordsNothingWithoutExplicitOverridesLikeRust keeps a plain
// launch out of the counters entirely.
func TestOverrideUsageRecordsNothingWithoutExplicitOverridesLikeRust(t *testing.T) {
	usage, err := CaptureOverrideUsage(nil)
	if err != nil {
		t.Fatalf("CaptureOverrideUsage() error = %v", err)
	}
	if usage.ExplicitEntries() != 0 {
		t.Fatalf("ExplicitEntries() = %d, want 0", usage.ExplicitEntries())
	}
	usage.Record(nil, "tui", "none", func(string, map[string]string) {
		t.Fatal("a launch without explicit overrides must not record")
	})
}

// TestOverrideUsageLeavesMalformedEntriesToTheCommandLikeRust ports Rust
// `CliConfigOverrides::entries(validating)`: validation skips an entry without
// `=` or with an empty key, so a launch that also passed a well-formed override
// still reports that key and the command's own diagnostics stay authoritative.
func TestOverrideUsageLeavesMalformedEntriesToTheCommandLikeRust(t *testing.T) {
	usage, err := CaptureOverrideUsage([]string{"model=o3", "missing_equals", "=orphan_value"})
	if err != nil {
		t.Fatalf("CaptureOverrideUsage() error = %v", err)
	}
	if got := usage.Keys(); !reflect.DeepEqual(got, []string{"model"}) {
		t.Fatalf("Keys() = %#v, want the well-formed entry only", got)
	}
	if usage.ExplicitEntries() != 3 {
		t.Fatalf("ExplicitEntries() = %d, want every raw entry counted", usage.ExplicitEntries())
	}
}
