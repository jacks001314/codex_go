package model

import (
	"encoding/json"
	"testing"
)

// TestModelInfoCompressSkillPathsLikeRust pins Rust #66369's optional metadata
// field: `true` enables host skill path abbreviation, `false` disables it, and
// an omitted field defers to the runtime `compress_skill_paths` feature.
func TestModelInfoCompressSkillPathsLikeRust(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want *bool
	}{
		{"omitted", `{}`, nil},
		{"null", `{"compress_skill_paths":null}`, nil},
		{"true", `{"compress_skill_paths":true}`, boolPointerLikeRust(true)},
		{"false", `{"compress_skill_paths":false}`, boolPointerLikeRust(false)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var info ModelInfo
			if err := json.Unmarshal([]byte(testCase.raw), &info); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if testCase.want == nil {
				if info.CompressSkillPaths != nil {
					t.Fatalf("CompressSkillPaths = %v, want nil", *info.CompressSkillPaths)
				}
				return
			}
			if info.CompressSkillPaths == nil || *info.CompressSkillPaths != *testCase.want {
				t.Fatalf("CompressSkillPaths = %v, want %v", info.CompressSkillPaths, *testCase.want)
			}
		})
	}
}
