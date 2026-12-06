package appserver

import (
	"context"
	"testing"

	"codex_go/model"
	"codex_go/state"
	"codex_go/telemetry"
)

// Mirrors the guardian reviewer's token_usage_delta: every field is the
// reported difference and never negative, and the rollout budget units are not
// carried into the review's usage.
func TestGuardianUsageDeltaLikeRust(t *testing.T) {
	start := model.AgentUsage{
		InputTokens:           10,
		CachedInputTokens:     40,
		CacheWriteInputTokens: 70,
		OutputTokens:          5,
		ReasoningOutputTokens: 9,
		TotalTokens:           15,
	}
	end := model.AgentUsage{
		InputTokens:             25,
		CachedInputTokens:       40,
		CacheWriteInputTokens:   60,
		OutputTokens:            8,
		ReasoningOutputTokens:   11,
		TotalTokens:             33,
		CodexRolloutBudgetUnits: "7",
	}
	delta := guardianUsageDelta(start, end)
	if delta.InputTokens != 15 || delta.OutputTokens != 3 || delta.ReasoningOutputTokens != 2 || delta.TotalTokens != 18 {
		t.Fatalf("delta = %#v, want the reported differences", delta)
	}
	// A field that did not grow is reported as zero, never as a negative.
	if delta.CachedInputTokens != 0 || delta.CacheWriteInputTokens != 0 {
		t.Fatalf("shrank fields = %#v, want zero", delta)
	}
	if delta.CodexRolloutBudgetUnits != "" {
		t.Fatalf("rollout budget units = %q, want them dropped", delta.CodexRolloutBudgetUnits)
	}

	total := guardianAccumulateUsage(model.AgentUsage{InputTokens: 4, OutputTokens: 2}, model.AgentUsage{InputTokens: 6, OutputTokens: 3, TotalTokens: 9})
	if total.InputTokens != 10 || total.OutputTokens != 5 || total.TotalTokens != 9 {
		t.Fatalf("accumulated usage = %#v", total)
	}
	if !guardianUsageReported(model.AgentUsage{TotalTokens: 3}) || guardianUsageReported(model.AgentUsage{}) {
		t.Fatal("guardianUsageReported() must distinguish an empty delta")
	}
}

func guardianUsageAssessment(usage model.AgentUsage) *model.AgentResponse {
	return &model.AgentResponse{
		Message: `{"riskLevel":"high","userAuthorization":"low","outcome":"deny","rationale":"denied"}`,
		Usage:   usage,
	}
}

// Rust #65312 counts only what the verdict thread reported since the attempt
// started, so a retried review reports the last attempt's cost rather than the
// running total.
func TestGuardianReviewReportsAttemptUsageDeltaLikeRust(t *testing.T) {
	metrics := state.NewTaskMetrics()
	attempts := 0
	reviewer := &modelGuardianReviewer{
		agent: &guardianSessionRunner{agent: guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			attempts++
			if attempts == 1 {
				// The first attempt completes a model request but returns text the
				// reviewer cannot parse, so the attempt is retried.
				return &model.AgentResponse{
					Message: "not an assessment",
					Usage:   model.AgentUsage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
				}, nil
			}
			return guardianUsageAssessment(model.AgentUsage{InputTokens: 30, OutputTokens: 7, TotalTokens: 37}), nil
		})},
		store:   state.NewReviewStore(),
		metrics: metrics,
	}
	if decision, _, err := reviewer.Review(context.Background(), "thread-usage-delta", "turn-usage-delta", "call-usage-delta",
		state.Action{Type: "command", Command: "ls", CWD: t.TempDir()}); err != nil || decision != state.DecisionDenied {
		t.Fatalf("Review() = %q (%v), want the denied assessment", decision, err)
	}
	if attempts < 2 {
		t.Fatalf("attempts = %d, want the unparseable attempt retried", attempts)
	}
	usage := guardianTokenHistogramValues(t, metrics)
	if usage["total"] != 37 || usage["input"] != 30 || usage["output"] != 7 {
		t.Fatalf("reported usage = %#v, want only the accepted attempt's delta", usage)
	}
}

// A review whose last attempt only produced unusable output still paid for that
// model request, so its usage is reported on the failed review.
func TestGuardianReviewReportsUsageOfFailedAttemptLikeRust(t *testing.T) {
	metrics := state.NewTaskMetrics()
	reviewer := &modelGuardianReviewer{
		agent: &guardianSessionRunner{agent: guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			return &model.AgentResponse{
				Message: "not an assessment",
				Usage:   model.AgentUsage{InputTokens: 12, OutputTokens: 4, TotalTokens: 16},
			}, nil
		})},
		store:   state.NewReviewStore(),
		metrics: metrics,
	}
	decision, message, err := reviewer.Review(context.Background(), "thread-usage-failed", "turn-usage-failed", "call-usage-failed",
		state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
	if err != nil || decision != state.DecisionDenied {
		t.Fatalf("Review() = %q (%v), want a failed-closed denial", decision, err)
	}
	if message == "" {
		t.Fatal("failed review reported no message")
	}
	usage := guardianTokenHistogramValues(t, metrics)
	if usage["total"] != 16 || usage["input"] != 12 || usage["output"] != 4 {
		t.Fatalf("reported usage = %#v, want the failed attempt's usage", usage)
	}
}

// guardianTokenHistogramValues reads the per-token-type values of the last
// reported review token-usage histograms.
func guardianTokenHistogramValues(t *testing.T, metrics *state.TaskMetrics) map[string]int {
	t.Helper()
	values := map[string]int{}
	for _, record := range guardianMetricRecords(metrics, telemetry.GuardianReviewTokenUsageMetric) {
		values[record.Tags["token_type"]] = record.Value
	}
	return values
}
