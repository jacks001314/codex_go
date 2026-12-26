package features

import "testing"

// Rust #66907: features.prefer_search_mcp is under development, off by default,
// and can be enabled explicitly for local CLI/exec launch defaults.
func TestPreferSearchMCPFeatureRegistrationLikeRust(t *testing.T) {
	const key = "prefer_search_mcp"
	if !Known(key) {
		t.Fatalf("%s should be a registered feature", key)
	}
	if got := StageFor(key); got != StageUnderDevelopment {
		t.Fatalf("StageFor(%s) = %q, want %q", key, got, StageUnderDevelopment)
	}
	if Defaults()[key] {
		t.Fatalf("%s default = true, want false", key)
	}
	if Enabled(nil, key) {
		t.Fatalf("Enabled(nil, %s) = true, want false", key)
	}
	if !Enabled(map[string]bool{key: true}, key) {
		t.Fatalf("Enabled(explicit true, %s) = false, want true", key)
	}
}
