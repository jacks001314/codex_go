package config

import (
	"strings"
	"testing"

	featureflags "codex_go/features"
)

func TestAnalyticsPlanHistoryLegacyKeysAreIgnoredLikeRust(t *testing.T) {
	base := &Config{Values: map[string]any{
		"features": map[string]any{"analytics_plan_history": false},
	}}
	if settings := base.FeatureSettings(); settings["analytics_plan_history"] {
		t.Fatalf("user analytics_plan_history=false was resolved as %v", settings["analytics_plan_history"])
	}
	required := &Config{
		Values: map[string]any{},
		Requirements: &ConfigRequirements{FeatureRequirements: map[string]bool{
			"analytics_plan_history": false,
		}},
	}
	if settings := required.FeatureSettings(); settings["analytics_plan_history"] {
		t.Fatalf("managed analytics_plan_history=false was resolved as %v", settings["analytics_plan_history"])
	}
	if !featureflags.RetiredRequirementKey("analytics_plan_history") {
		t.Fatal("analytics_plan_history must remain a retired managed requirement key")
	}
	warnings := StartupWarnings(map[string]any{}, required.Requirements)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "analytics_plan_history") || !strings.Contains(warnings[0], "availability no longer depends") {
		t.Fatalf("warnings = %#v", warnings)
	}
}
