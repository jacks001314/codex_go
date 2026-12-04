package model

import (
	"encoding/json"
	"testing"
)

// TestModelInfoCodeModeAllToolsSchemaLikeRust pins Rust #65564's optional
// metadata field: `true` selects structured ALL_TOOLS entries, `false` selects
// the legacy shape, and an omitted field defers to the runtime feature.
func TestModelInfoCodeModeAllToolsSchemaLikeRust(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want *bool
	}{
		{"omitted", `{}`, nil},
		{"null", `{"code_mode_all_tools_schema":null}`, nil},
		{"true", `{"code_mode_all_tools_schema":true}`, boolPointerLikeRust(true)},
		{"false", `{"code_mode_all_tools_schema":false}`, boolPointerLikeRust(false)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var info ModelInfo
			if err := json.Unmarshal([]byte(testCase.raw), &info); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if testCase.want == nil {
				if info.CodeModeAllToolsSchema != nil {
					t.Fatalf("CodeModeAllToolsSchema = %v, want nil", *info.CodeModeAllToolsSchema)
				}
				return
			}
			if info.CodeModeAllToolsSchema == nil || *info.CodeModeAllToolsSchema != *testCase.want {
				t.Fatalf("CodeModeAllToolsSchema = %v, want %v", info.CodeModeAllToolsSchema, *testCase.want)
			}
		})
	}
}

func boolPointerLikeRust(value bool) *bool { return &value }
