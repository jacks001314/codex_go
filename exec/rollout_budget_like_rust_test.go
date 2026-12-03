package exec

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/runtimeutil"
	"codex_go/turn"
)

// execRolloutBudgetConfig builds the config view wired by features.rollout_budget.
func execRolloutBudgetConfig(t *testing.T, rolloutBudget map[string]any) *config.Config {
	t.Helper()
	return &config.Config{Values: map[string]any{
		"features": map[string]any{"rollout_budget": rolloutBudget},
	}}
}

func execRolloutBudgetSettle(t *testing.T, budget *runtimeutil.Budget, outputTokens int64) {
	t.Helper()
	settle := execRolloutBudgetSettlement(budget)
	if settle == nil {
		t.Fatal("execRolloutBudgetSettlement() = nil, want the exec bill posted")
	}
	if err := settle(&turn.SamplingFollowUpContext{Response: &model.AgentResponse{
		Usage: model.AgentUsage{OutputTokens: outputTokens},
	}}); err != nil {
		t.Fatalf("settlement error = %v, want the bill posted without failing the turn", err)
	}
}

// TestExecRolloutBudgetPostsBillThenGateRefusesLikeRust covers the exec/SDK
// wiring of Rust's native rollout budget: record_rollout_budget_usage posts the
// bill and returns Ok, so this response keeps its output; the refusal then
// surfaces from the work gate as SessionBudgetExceeded ("budget reached").
func TestExecRolloutBudgetPostsBillThenGateRefusesLikeRust(t *testing.T) {
	budget := execRolloutBudgetFromConfig(execRolloutBudgetConfig(t, map[string]any{
		"enabled":                      true,
		"limit_tokens":                 int64(10),
		"reminder_at_remaining_tokens": []any{int64(5)},
	}))
	if budget == nil {
		t.Fatal("execRolloutBudgetFromConfig() = nil, want a configured budget")
	}
	gate := execRolloutBudgetCheck(budget)
	if gate == nil {
		t.Fatal("execRolloutBudgetCheck() = nil, want a work gate")
	}
	if err := gate(); err != nil {
		t.Fatalf("gate before any charge = %v, want nil", err)
	}

	execRolloutBudgetSettle(t, budget, 20)

	if err := gate(); !errors.Is(err, ErrExecSessionBudgetExceeded) {
		t.Fatalf("gate after a 20-token bill against a 10-token limit = %v, want budget reached", err)
	}
	if got := ErrExecSessionBudgetExceeded.Error(); got != "budget reached" {
		t.Fatalf("ErrExecSessionBudgetExceeded = %q, want budget reached", got)
	}
}

// TestExecRolloutBudgetAdvisoryKeepsGateOpenLikeRust covers enforce_limit
// false: the bill is still posted and reminders still fire, but new work is
// never refused.
func TestExecRolloutBudgetAdvisoryKeepsGateOpenLikeRust(t *testing.T) {
	budget := execRolloutBudgetFromConfig(execRolloutBudgetConfig(t, map[string]any{
		"enabled":                      true,
		"limit_tokens":                 int64(10),
		"enforce_limit":                false,
		"reminder_at_remaining_tokens": []any{int64(5)},
	}))
	if budget == nil {
		t.Fatal("execRolloutBudgetFromConfig() = nil, want a configured budget")
	}

	execRolloutBudgetSettle(t, budget, 20)

	if err := execRolloutBudgetCheck(budget)(); err != nil {
		t.Fatalf("advisory gate after overspend = %v, want nil", err)
	}
}

// TestExecRolloutBudgetDisabledInstallsNothingLikeRust keeps the feature off
// unless features.rollout_budget is enabled in config.
func TestExecRolloutBudgetDisabledInstallsNothingLikeRust(t *testing.T) {
	for name, cfg := range map[string]*config.Config{
		"nil config": nil,
		"disabled":   execRolloutBudgetConfig(t, map[string]any{"enabled": false, "limit_tokens": int64(10)}),
		"absent":     &config.Config{Values: map[string]any{}},
	} {
		if budget := execRolloutBudgetFromConfig(cfg); budget != nil {
			t.Fatalf("%s: execRolloutBudgetFromConfig() = %#v, want nil", name, budget)
		}
	}
}

// TestExecRolloutBudgetReminderMatchesRustContext covers the injected
// reminder: Rust core/src/context/rollout_budget.rs wraps the remaining balance
// in <rollout_budget> markers as a developer message, delivered once per
// crossed threshold.
func TestExecRolloutBudgetReminderMatchesRustContext(t *testing.T) {
	budget := execRolloutBudgetFromConfig(execRolloutBudgetConfig(t, map[string]any{
		"enabled":                      true,
		"limit_tokens":                 int64(100),
		"reminder_at_context_start":    false,
		"reminder_at_remaining_tokens": []any{int64(75)},
	}))
	if budget == nil {
		t.Fatal("execRolloutBudgetFromConfig() = nil, want a configured budget")
	}
	followUp := execRolloutBudgetFollowUp(budget, "thread-reminder")
	if followUp == nil {
		t.Fatal("execRolloutBudgetFollowUp() = nil, want the reminder hook")
	}
	if items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{OutputTokens: 30}}); len(items) != 0 {
		t.Fatalf("follow-up before any charge = %d items, want none", len(items))
	}

	execRolloutBudgetSettle(t, budget, 30)

	items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{OutputTokens: 30}})
	if len(items) != 1 {
		t.Fatalf("follow-up items = %d, want one reminder", len(items))
	}
	encoded, err := json.Marshal(items[0])
	if err != nil {
		t.Fatalf("marshal reminder item: %v", err)
	}
	var item struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(encoded, &item); err != nil {
		t.Fatalf("unmarshal reminder item: %v", err)
	}
	if !strings.HasPrefix(item.Role, "developer") {
		t.Fatalf("reminder role = %q, want developer", item.Role)
	}
	want := "<rollout_budget>\nYou have 70 weighted tokens left in the shared session token budget.\n</rollout_budget>"
	if len(item.Content) != 1 || item.Content[0].Text != want {
		t.Fatalf("reminder text = %#v, want %q", item.Content, want)
	}
	if again := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{OutputTokens: 30}}); len(again) != 0 {
		t.Fatalf("second follow-up = %d items, want the threshold delivered once", len(again))
	}
}

// TestExecComposeSamplingFollowUpsKeepsBothHooks guards the reminder's
// coexistence with the automatic-compaction fallback prompt.
func TestExecComposeSamplingFollowUpsKeepsBothHooks(t *testing.T) {
	first := func(*turn.SamplingFollowUpContext) []any { return []any{"budget"} }
	second := func(*turn.SamplingFollowUpContext) []any { return []any{"fallback"} }
	combined := execComposeSamplingFollowUps(first, second)
	if items := combined(&turn.SamplingFollowUpContext{}); len(items) != 2 || items[0] != "budget" || items[1] != "fallback" {
		t.Fatalf("combined follow-up = %#v, want both hooks in order", items)
	}
	if got := execComposeSamplingFollowUps(nil, second); got == nil {
		t.Fatal("execComposeSamplingFollowUps(nil, second) = nil, want second")
	}
	if got := execComposeSamplingFollowUps(first, nil); got == nil {
		t.Fatal("execComposeSamplingFollowUps(first, nil) = nil, want first")
	}
}
