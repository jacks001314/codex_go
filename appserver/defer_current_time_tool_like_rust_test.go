package appserver

import (
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/tool"
)

// TestCurrentTimeToolExposureLikeRust covers Rust #66580's exposure decision:
// the opt-in `defer_current_time_tool` flag only defers the clock when Code Mode
// is available to discover it.
func TestCurrentTimeToolExposureLikeRust(t *testing.T) {
	cfgWith := func(t *testing.T, deferClock bool) *config.Config {
		t.Helper()
		return &config.Config{Values: map[string]any{
			"features": map[string]any{"defer_current_time_tool": deferClock},
		}}
	}
	for _, testCase := range []struct {
		name     string
		cfg      *config.Config
		toolMode string
		want     tool.Exposure
	}{
		{name: "feature off", cfg: cfgWith(t, false), toolMode: model.ToolModeCodeMode},
		{name: "nil config", cfg: nil, toolMode: model.ToolModeCodeMode},
		{name: "default tool mode", cfg: cfgWith(t, true), toolMode: ""},
		{name: "direct tool mode", cfg: cfgWith(t, true), toolMode: model.ToolModeDirect},
		{name: "code mode", cfg: cfgWith(t, true), toolMode: model.ToolModeCodeMode, want: tool.ExposureDiscoverable},
		{name: "code mode only", cfg: cfgWith(t, true), toolMode: model.ToolModeCodeModeOnly, want: tool.ExposureDiscoverable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := currentTimeToolExposure(testCase.cfg, testCase.toolMode); got != testCase.want {
				t.Fatalf("currentTimeToolExposure(%q) = %q, want %q", testCase.toolMode, got, testCase.want)
			}
		})
	}
}
