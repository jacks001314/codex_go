package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// These tests mirror Rust core/src/config/config_tests.rs
// (load_config_resolves_rollout_budget /
// load_config_rejects_enabled_rollout_budget_without_limit).

func TestRolloutBudgetConfigResolvesLikeRust(t *testing.T) {
	cfg := &Config{Values: map[string]any{
		"features": map[string]any{
			"rollout_budget": map[string]any{
				"enabled":                      true,
				"limit_tokens":                 int64(100000),
				"reminder_at_remaining_tokens": []any{int64(50000), int64(25000), int64(10000)},
				"sampling_token_weight":        1.0,
				"prefill_token_weight":         0.1,
			},
		},
	}}
	got, err := cfg.RolloutBudgetConfig()
	if err != nil {
		t.Fatalf("RolloutBudgetConfig() error = %v", err)
	}
	want := &RolloutBudgetConfig{
		EnforceLimit:              true,
		LimitBudget:               100000,
		ReminderAtContextStart:    true,
		ReminderAtRemainingTokens: []int64{50000, 25000, 10000},
		SamplingTokenWeight:       1.0,
		PrefillTokenWeight:        0.1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RolloutBudgetConfig() = %#v, want %#v", got, want)
	}
}

func TestRolloutBudgetConfigDefaultsWeightsLikeRust(t *testing.T) {
	cfg := &Config{Values: map[string]any{
		"features": map[string]any{
			"rollout_budget": map[string]any{
				"enabled":                      true,
				"limit_tokens":                 int64(1000),
				"reminder_at_remaining_tokens": []any{int64(500)},
			},
		},
	}}
	got, err := cfg.RolloutBudgetConfig()
	if err != nil {
		t.Fatalf("RolloutBudgetConfig() error = %v", err)
	}
	if got.SamplingTokenWeight != 1.0 || got.PrefillTokenWeight != 1.0 {
		t.Fatalf("weights = %v/%v, want 1.0/1.0 defaults", got.SamplingTokenWeight, got.PrefillTokenWeight)
	}
}

func TestRolloutBudgetConfigEnforceLimitLikeRust(t *testing.T) {
	for _, test := range []struct {
		name string
		toml map[string]any
		want bool
	}{
		{name: "default enforces", toml: map[string]any{}, want: true},
		{name: "explicit enforce", toml: map[string]any{"enforce_limit": true}, want: true},
		{name: "advisory", toml: map[string]any{"enforce_limit": false}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			toml := map[string]any{
				"enabled":                      true,
				"limit_tokens":                 int64(1000),
				"reminder_at_remaining_tokens": []any{int64(500)},
			}
			for key, value := range test.toml {
				toml[key] = value
			}
			got, err := (&Config{Values: map[string]any{"features": map[string]any{"rollout_budget": toml}}}).RolloutBudgetConfig()
			if err != nil {
				t.Fatalf("RolloutBudgetConfig() error = %v", err)
			}
			if got.EnforceLimit != test.want {
				t.Fatalf("EnforceLimit = %v, want %v", got.EnforceLimit, test.want)
			}
		})
	}
	if _, err := (&Config{Values: map[string]any{"features": map[string]any{"rollout_budget": map[string]any{
		"enabled":                      true,
		"limit_tokens":                 int64(1000),
		"reminder_at_remaining_tokens": []any{int64(500)},
		"enforce_limit":                "yes",
	}}}}).RolloutBudgetConfig(); err == nil || !strings.Contains(err.Error(), "enforce_limit must be a boolean") {
		t.Fatalf("non-bool enforce_limit error = %v", err)
	}
}

func TestRolloutBudgetConfigDisabledReturnsNilLikeRust(t *testing.T) {
	cfg := &Config{Values: map[string]any{
		"features": map[string]any{
			"rollout_budget": map[string]any{
				"enabled":                      false,
				"limit_tokens":                 int64(1000),
				"reminder_at_remaining_tokens": []any{int64(500)},
			},
		},
	}}
	got, err := cfg.RolloutBudgetConfig()
	if err != nil || got != nil {
		t.Fatalf("disabled RolloutBudgetConfig() = %#v, %v; want nil, nil", got, err)
	}
	if cfg, err := (&Config{Values: map[string]any{}}).RolloutBudgetConfig(); cfg != nil || err != nil {
		t.Fatalf("absent section RolloutBudgetConfig() = %#v, %v; want nil, nil", cfg, err)
	}
}

func TestRolloutBudgetConfigRejectsEnabledWithoutLimitLikeRust(t *testing.T) {
	for _, features := range []map[string]any{
		{"rollout_budget": true},
		{"rollout_budget": map[string]any{"enabled": true}},
	} {
		cfg := &Config{Values: map[string]any{"features": features}}
		_, err := cfg.RolloutBudgetConfig()
		if err == nil || !strings.Contains(err.Error(), "features.rollout_budget requires limit_tokens or limit_budget") {
			t.Fatalf("enabled without limit error = %v, want limit_tokens required", err)
		}
	}
}

func TestRolloutBudgetConfigRejectsInvalidValuesLikeRust(t *testing.T) {
	cases := []struct {
		name string
		toml map[string]any
		want string
	}{
		{"limit zero", map[string]any{"enabled": true, "limit_tokens": int64(0), "reminder_at_remaining_tokens": []any{int64(500)}}, "allowance must be finite and positive"},
		{"reminder missing", map[string]any{"enabled": true, "limit_tokens": int64(1000)}, "reminder_at_remaining_tokens is required"},
		{"reminder above limit", map[string]any{"enabled": true, "limit_tokens": int64(1000), "reminder_at_remaining_tokens": []any{int64(2000)}}, "positive values below the rollout allowance"},
		{"negative weight", map[string]any{"enabled": true, "limit_tokens": int64(1000), "reminder_at_remaining_tokens": []any{int64(500)}, "sampling_token_weight": -1.0}, "finite and non-negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Values: map[string]any{"features": map[string]any{"rollout_budget": tc.toml}}}
			_, err := cfg.RolloutBudgetConfig()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// TestShowRawAgentReasoningAccessor pins the Rust show_raw_agent_reasoning
// default (false): absent or non-bool values hide raw reasoning; an explicit
// true surfaces it.
func TestShowRawAgentReasoningAccessor(t *testing.T) {
	absent := &Config{Values: map[string]any{}}
	if absent.ShowRawAgentReasoning() {
		t.Fatal("absent show_raw_agent_reasoning should default false like Rust")
	}
	enabled := &Config{Values: map[string]any{"show_raw_agent_reasoning": true}}
	if !enabled.ShowRawAgentReasoning() {
		t.Fatal("show_raw_agent_reasoning=true should report true")
	}
	disabled := &Config{Values: map[string]any{"show_raw_agent_reasoning": false}}
	if disabled.ShowRawAgentReasoning() {
		t.Fatal("show_raw_agent_reasoning=false should report false")
	}
}

// TestMarketplacesSubFieldValidation pins the Rust MarketplaceConfig surface:
// valid marketplace entries pass strict validation and unknown sub-fields are
// rejected (deny_unknown_fields).
func TestMarketplacesSubFieldValidation(t *testing.T) {
	valid := map[string]any{
		"marketplaces": map[string]any{
			"my-market": map[string]any{
				"source_type":  "git",
				"source":       "https://example.com/repo.git",
				"ref":          "main",
				"sparse_paths": []any{"plugins"},
			},
		},
	}
	if err := validateKnownTopLevelConfigFields(valid); err != nil {
		t.Fatalf("valid marketplaces rejected: %v", err)
	}

	invalid := map[string]any{
		"marketplaces": map[string]any{
			"my-market": map[string]any{"bogus_field": true},
		},
	}
	if err := validateKnownTopLevelConfigFields(invalid); err == nil || !strings.Contains(err.Error(), "marketplaces.my-market.bogus_field") {
		t.Fatalf("invalid marketplaces error = %v, want unknown field rejection", err)
	}
}

// TestLoadEffectiveStrictConfigAcceptsRustRolloutBudgetKeysLikeRust mirrors
// Rust's load_config_resolves_rollout_budget: RolloutBudgetConfigToml
// (features/src/feature_configs.rs) accepts limit_budget and
// reminder_at_context_start, so strict loading must not reject a config that a
// Rust client writes.
func TestLoadEffectiveStrictConfigAcceptsRustRolloutBudgetKeysLikeRust(t *testing.T) {
	home := t.TempDir()
	body := "[features.rollout_budget]\nenabled = true\nlimit_budget = 100000.5\n" +
		"reminder_at_remaining_tokens = [50000, 25000, 10000]\n" +
		"reminder_at_context_start = false\nsampling_token_weight = 1.0\nprefill_token_weight = 0.1\n"
	if err := os.WriteFile(ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	cfg, err := LoadEffectiveWithOptions(home, &EffectiveOptions{StrictConfig: true})
	if err != nil {
		t.Fatalf("LoadEffectiveWithOptions returned error: %v", err)
	}
	got, err := cfg.RolloutBudgetConfig()
	if err != nil {
		t.Fatalf("RolloutBudgetConfig() error = %v", err)
	}
	want := &RolloutBudgetConfig{
		EnforceLimit:              true,
		LimitBudget:               100000.5,
		ReminderAtContextStart:    false,
		ReminderAtRemainingTokens: []int64{50000, 25000, 10000},
		SamplingTokenWeight:       1.0,
		PrefillTokenWeight:        0.1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RolloutBudgetConfig() = %#v, want %#v", got, want)
	}
}
