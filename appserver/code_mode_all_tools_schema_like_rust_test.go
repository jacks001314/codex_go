package appserver

import (
	"testing"

	"codex_go/config"
	"codex_go/model"
)

// TestCodeModeAllToolsSchemaUsesModelOverrideBeforeRuntimeFeatureLikeRust pins
// Rust #65564 (spec_plan_tests.rs
// `code_mode_all_tools_schema_uses_model_override_before_runtime_feature`): the
// model's metadata selects the ALL_TOOLS entry shape when it carries the field,
// and an omitted field defers to the runtime feature setting.
func TestCodeModeAllToolsSchemaUsesModelOverrideBeforeRuntimeFeatureLikeRust(t *testing.T) {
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
				"features": map[string]any{"code_mode_all_tools_schema": testCase.feature},
			}}
			info := &model.ModelInfo{CodeModeAllToolsSchema: testCase.override}
			if got := codeModeAllToolsSchemaEnabled(cfg, info); got != testCase.want {
				t.Fatalf("codeModeAllToolsSchemaEnabled() = %v, want %v", got, testCase.want)
			}
			// Without model metadata the runtime feature decides on its own.
			if got := codeModeAllToolsSchemaEnabled(cfg, nil); got != testCase.feature {
				t.Fatalf("codeModeAllToolsSchemaEnabled(nil model) = %v, want %v", got, testCase.feature)
			}
		})
	}
	if codeModeAllToolsSchemaEnabled(nil, nil) {
		t.Fatal("missing config and model must stay legacy")
	}
}
