package appserver

import (
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/turn"
)

// TestAppServiceTierOverrideSharpenedLikeRust covers Rust #65708's sharpened
// service-tier override cases: an explicit null clears a configured priority
// tier back to the standard request, an explicit default stays standard, and
// legacy fast overrides a configured default as priority.
func TestAppServiceTierOverrideSharpenedLikeRust(t *testing.T) {
	models := model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug:           "gpt-test",
		DisplayName:    "GPT Test",
		Visibility:     model.VisibilityVisible,
		SupportedInAPI: true,
		ServiceTiers:   []string{"priority"},
	}}}))
	router := NewRuntimeRouter(RuntimeServices{Models: models})
	tier := func(value string) *string { return &value }
	cleared := func() *turn.TurnStartParams {
		return &turn.TurnStartParams{ServiceTierSet: true}
	}
	explicit := func(value string) *turn.TurnStartParams {
		return &turn.TurnStartParams{ServiceTierSet: true, ServiceTier: tier(value)}
	}

	cases := []struct {
		name       string
		configured string
		params     *turn.TurnStartParams
		want       string
	}{
		{name: "explicit null clears priority", configured: "priority", params: cleared(), want: ""},
		{name: "explicit default", configured: "priority", params: explicit("default"), want: ""},
		{name: "legacy fast overrides default", configured: "default", params: explicit("fast"), want: "priority"},
		{name: "configured priority is kept without an override", configured: "priority", params: &turn.TurnStartParams{}, want: "priority"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := &config.Config{Values: map[string]any{"service_tier": testCase.configured}}
			if got := router.appServiceTierForTurn(cfg, testCase.params, "gpt-test"); got != testCase.want {
				t.Fatalf("service tier = %q, want %q", got, testCase.want)
			}
		})
	}
}
