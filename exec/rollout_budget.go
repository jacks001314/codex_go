package exec

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"codex_go/config"
	"codex_go/model"
	"codex_go/runtimeutil"
	"codex_go/turn"
)

// ErrExecSessionBudgetExceeded surfaces Rust's SessionBudgetExceeded for the
// exec/SDK path. The app-server keeps its own protocol-level sentinel because
// exec must not import appserver; both carry Rust's "budget reached" text.
var ErrExecSessionBudgetExceeded = errors.New("budget reached")

// execRolloutBudgetFromConfig resolves `features.rollout_budget` for one exec
// session (Rust RolloutBudgetConfig). A nil result means the feature is off, in
// which case no gate, charge, or reminder is installed.
func execRolloutBudgetFromConfig(cfg *config.Config) *runtimeutil.Budget {
	if cfg == nil {
		return nil
	}
	resolved, err := cfg.RolloutBudgetConfig()
	if err != nil || resolved == nil {
		return nil
	}
	budget := runtimeutil.NewBudget()
	budget.Configure(runtimeutil.BudgetConfig{
		LimitBudget:               resolved.LimitBudget,
		Advisory:                  !resolved.EnforceLimit,
		PrefillTokenWeight:        resolved.PrefillTokenWeight,
		SamplingTokenWeight:       resolved.SamplingTokenWeight,
		ReminderAtRemainingTokens: resolved.ReminderAtRemainingTokens,
		ReminderAtContextStart:    &resolved.ReminderAtContextStart,
	})
	return budget
}

// execRolloutBudgetCheck is the work gate consulted before generation requests
// and tool handlers (Rust RolloutBudget::check_start, #61582).
func execRolloutBudgetCheck(budget *runtimeutil.Budget) func() error {
	if budget == nil {
		return nil
	}
	return func() error {
		if budget.Exhausted() {
			return ErrExecSessionBudgetExceeded
		}
		return nil
	}
}

// execRolloutBudgetSettlement charges one completed response against the shared
// budget before its tools start (Rust Session::record_rollout_budget_usage,
// #61958). A rejected bill fails the turn as usage accounting failed. Crossing
// the limit only closes the work gate: Rust's native record_usage posts the
// bill and returns Ok, so the response keeps its output and usage and the
// refusal surfaces later from execRolloutBudgetCheck ("budget reached").
func execRolloutBudgetSettlement(budget *runtimeutil.Budget) turn.SamplingSettlement {
	if budget == nil {
		return nil
	}
	return func(ctx *turn.SamplingFollowUpContext) error {
		if ctx == nil || ctx.Response == nil {
			return nil
		}
		if _, err := budget.RecordUsage(runtimeutil.TokenUsage{
			InputTokens:             ctx.Response.Usage.InputTokens,
			CachedInputTokens:       ctx.Response.Usage.CachedInputTokens,
			OutputTokens:            ctx.Response.Usage.OutputTokens,
			CodexRolloutBudgetUnits: ctx.Response.Usage.CodexRolloutBudgetUnits,
		}); err != nil {
			return fmt.Errorf("%w: %v", model.ErrUsageAccountingFailed, err)
		}
		return nil
	}
}

// execRolloutBudgetFollowUp injects the `<rollout_budget>` developer reminder
// when a remaining-tokens threshold is crossed (Rust maybe_record_reminder).
func execRolloutBudgetFollowUp(budget *runtimeutil.Budget, threadID string) turn.SamplingFollowUp {
	threadID = strings.TrimSpace(threadID)
	if budget == nil || threadID == "" {
		return nil
	}
	return func(ctx *turn.SamplingFollowUpContext) []any {
		if ctx == nil {
			return nil
		}
		reminder := budget.PendingReminder(threadID, threadID)
		if reminder == nil {
			return nil
		}
		budget.MarkReminderDelivered(threadID, threadID, *reminder)
		return []any{model.DeveloperMessageInputItem(fmt.Sprintf(
			"<rollout_budget>\nYou have %s weighted tokens left in the shared session token budget.\n</rollout_budget>",
			strconv.FormatFloat(reminder.RemainingUnits, 'f', -1, 64),
		))}
	}
}

// execComposeSamplingFollowUps keeps both follow-ups: a budget reminder never
// displaces the automatic-compaction fallback prompt, or the reverse.
func execComposeSamplingFollowUps(first turn.SamplingFollowUp, second turn.SamplingFollowUp) turn.SamplingFollowUp {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	}
	return func(ctx *turn.SamplingFollowUpContext) []any {
		items := append([]any(nil), first(ctx)...)
		return append(items, second(ctx)...)
	}
}
