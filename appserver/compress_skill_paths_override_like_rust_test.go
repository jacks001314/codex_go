package appserver

import (
	"testing"

	"codex_go/config"
	"codex_go/model"
)

// TestCompressSkillPathsUsesModelOverrideBeforeRuntimeFeatureLikeRust pins Rust
// #66369 (core/src/session/mod.rs): an explicit model value enables or disables
// host skill path abbreviation, and an omitted field defers to the runtime
// `compress_skill_paths` feature.
func TestCompressSkillPathsUsesModelOverrideBeforeRuntimeFeatureLikeRust(t *testing.T) {
	enabled := true
	disabled := false
	cases := []struct {
		name     string
		override *bool
		feature  bool
		want     bool
	}{
		{"no override, feature off", nil, false, false},
		{"no override, feature on", nil, true, true},
		{"override on, feature off", &enabled, false, true},
		{"override off, feature on", &disabled, true, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := &config.Config{Values: map[string]any{
				"features": map[string]any{"compress_skill_paths": testCase.feature},
			}}
			info := &model.ModelInfo{CompressSkillPaths: testCase.override}
			if got := compressSkillPathsEnabled(cfg, info); got != testCase.want {
				t.Fatalf("compressSkillPathsEnabled() = %v, want %v", got, testCase.want)
			}
			// Without model metadata the runtime feature decides on its own.
			if got := compressSkillPathsEnabled(cfg, nil); got != testCase.feature {
				t.Fatalf("compressSkillPathsEnabled(nil model) = %v, want %v", got, testCase.feature)
			}
		})
	}
	if compressSkillPathsEnabled(nil, nil) {
		t.Fatal("missing config and model must not compress skill paths")
	}
}
