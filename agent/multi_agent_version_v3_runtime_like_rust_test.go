package agent

import "testing"

// Mirrors Rust #64731/#64735 `MultiAgentVersion::uses_v2_runtime`: V3 selects a
// different tool set on the same path-addressed runtime, so every runtime gate
// that used to compare against V2 must accept both.
func TestMultiAgentVersionUsesV2RuntimeLikeRust(t *testing.T) {
	cases := []struct {
		version MultiAgentVersion
		want    bool
	}{
		{version: VersionV1, want: false},
		{version: VersionV2, want: true},
		{version: VersionV3, want: true},
		{version: "", want: false},
		{version: "V2", want: false},
	}
	for _, tc := range cases {
		t.Run(string(tc.version), func(t *testing.T) {
			if got := tc.version.UsesV2Runtime(); got != tc.want {
				t.Fatalf("%q.UsesV2Runtime() = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}

// Execution limits belong to the shared runtime, so a V3 subagent is limited
// exactly like a V2 subagent while a V1 subagent is not.
func TestExecutionLimitsApplyToV3SubagentsLikeRust(t *testing.T) {
	for _, version := range []MultiAgentVersion{VersionV2, VersionV3} {
		if !IsExecutionLimited(version, SourceSubAgent) {
			t.Fatalf("IsExecutionLimited(%q, subagent) = false, want the shared runtime limit", version)
		}
		if IsExecutionLimited(version, SourceCli) {
			t.Fatalf("IsExecutionLimited(%q, cli) = true, want a root without limits", version)
		}
	}
	if IsExecutionLimited(VersionV1, SourceSubAgent) {
		t.Fatal("IsExecutionLimited(v1, subagent) = true, want no limit on the collab runtime")
	}
}
