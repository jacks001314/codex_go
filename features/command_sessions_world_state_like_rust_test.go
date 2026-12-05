package features

import "testing"

// Rust #65746 restored command_sessions_world_state as a stable, default-on
// feature while preserving an explicit false override.
func TestCommandSessionsWorldStateFeatureDefaultsAndOverridesLikeRust(t *testing.T) {
	const key = "command_sessions_world_state"
	if got := StageFor(key); got != StageStable {
		t.Fatalf("StageFor(%s) = %q, want %q", key, got, StageStable)
	}
	if !Enabled(nil, key) {
		t.Fatal("command sessions world state is disabled by default")
	}
	if Enabled(map[string]bool{key: false}, key) {
		t.Fatal("explicit false did not disable command sessions world state")
	}
}
