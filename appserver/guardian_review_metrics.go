package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"codex_go/model"
	"codex_go/state"
	"codex_go/telemetry"
)

// Rust parity: codex-rs/ext/guardian-reviewer/src/metrics.rs
// (emit_guardian_review_metrics + guardian_review_metric_tags). The review
// counter, duration, time-to-first-token, and token-usage histograms all carry
// the review attribution tags.

// guardianCodexAppsMCPServer mirrors Rust's codex_mcp::CODEX_APPS_MCP_SERVER_NAME
// gate for the optional tool tag: custom MCP tool names may contain user data,
// so only OpenAI Apps tools are attributed.
const guardianCodexAppsMCPServer = "codex_apps"

// guardianReviewMetricAttribution carries the attribution for one review
// attempt. The zero value mirrors GuardianReviewAnalyticsResult::without_session
// (decision denied, terminal failed_closed, no failure reason) with Go's
// additional per-review values filled in.
type guardianReviewMetricAttribution struct {
	// Decision is Go's review decision; timed_out maps onto Rust's denied
	// decision (Rust reports a timeout as decision denied + terminal timed_out).
	Decision state.ReviewDecision
	// TerminalStatus is the explicit terminal status: approved, denied, aborted,
	// timed_out, or failed_closed.
	TerminalStatus  string
	FailureReason   string
	ApprovalSource  string
	ReviewedAction  state.Action
	SessionKind     string
	HadPriorContext *bool
	// ReviewedActionTruncated mirrors Rust's GuardianReviewAnalyticsResult field
	// (#65577): some attempt replaced the reviewed MCP arguments with a preview.
	// Unlike ContextChanged it is part of every metric's tags.
	ReviewedActionTruncated bool
	RiskLevel               *state.RiskLevel
	UserAuthorization       *state.UserAuthorization
	Outcome                 *state.Outcome
	GuardianModel           string
	// ContextMode is the conversation-history policy captured before reviewer
	// preparation. An empty value is reported as `unknown` (#49294).
	ContextMode state.GuardianContextMode
	// ContextChanged mirrors Rust's GuardianReviewAnalyticsResult field, kept
	// across retries and exposed as the counter-only `context_changed` tag.
	ContextChanged   bool
	TokenUsage       *model.AgentUsage
	TimeToFirstToken *time.Duration
	// AttemptCount is the number of model attempts made for this review.
	AttemptCount int
	// TurnTrigger is the trigger recorded when the reviewed turn started.
	// Missing or empty reports `unknown`; only a bounded set of automation
	// triggers becomes `automation` and every other value `other` (Rust #62225).
	TurnTrigger *string
}

// emitGuardianReviewMetrics mirrors emit_guardian_review_metrics.
func (r *modelGuardianReviewer) emitGuardianReviewMetrics(attribution guardianReviewMetricAttribution, durationMS int64) {
	if r == nil || r.metrics == nil {
		return
	}
	tags := guardianReviewMetricTags(attribution)
	sink := r.metrics
	counterTags := make(map[string]string, len(tags)+2)
	for key, value := range tags {
		counterTags[key] = value
	}
	if toolTag, ok := guardianReviewMCPToolTag(attribution.ReviewedAction); ok {
		counterTags["tool"] = toolTag
	}
	// Rust's guardian_review_count carries context_changed and turn_origin; the
	// duration and token histograms do not.
	counterTags["context_changed"] = guardianBoolTag(attribution.ContextChanged)
	counterTags["turn_origin"] = guardianTurnOriginTag(attribution.TurnTrigger)
	if durationMS < 0 {
		durationMS = 0
	}
	sink.Counter(telemetry.GuardianReviewCountMetric, 1, counterTags)
	sink.HistogramWithBounds(telemetry.GuardianReviewAttemptCountMetric, attribution.AttemptCount, []float64{0, 1, 2, 3}, tags)
	retryTags := make(map[string]string, len(tags)+1)
	for key, value := range tags {
		retryTags[key] = value
	}
	retryTags["retried"] = guardianBoolTag(attribution.AttemptCount > 1)
	sink.Counter(telemetry.GuardianReviewRetryOutcomeMetric, 1, retryTags)
	sink.RecordDuration(telemetry.GuardianReviewDurationMetric, time.Duration(durationMS)*time.Millisecond, tags)
	if attribution.TimeToFirstToken != nil {
		ttft := *attribution.TimeToFirstToken
		if ttft < 0 {
			ttft = 0
		}
		sink.RecordDuration(telemetry.GuardianReviewTTFTDurationMetric, ttft, tags)
	}
	if attribution.TokenUsage != nil {
		for _, sample := range guardianReviewTokenSamples(*attribution.TokenUsage) {
			tokenTags := make(map[string]string, len(tags)+1)
			for key, value := range tags {
				tokenTags[key] = value
			}
			tokenTags["token_type"] = sample.tokenType
			sink.Histogram(telemetry.GuardianReviewTokenUsageMetric, sample.value, tokenTags)
		}
	}
}

// guardianPlannedActionEntryTokens returns the elastic planned-action entry cap
// applied to the reviewed MCP action (Rust #65577). No elastic policy leaves the
// action unbounded, which mirrors Rust passing no entry limit.
func guardianPlannedActionEntryTokens(budget *state.GuardianElasticBudgetConfig) int {
	if budget == nil {
		return 0
	}
	return budget.SectionLimits(state.GuardianElasticSectionPlannedAction).MaxSectionEntryTokens
}

// emitGuardianReviewRetryMetrics mirrors Rust's retry-side telemetry in
// ext/guardian-reviewer/src/retry.rs: every wait before a possible next attempt
// is measured, while `retry` counts only waits that actually admit another
// attempt. A cancelled or deadline-bound wait is tagged with its terminal
// outcome instead.
func (r *modelGuardianReviewer) emitGuardianReviewRetryMetrics(reason string, waitStarted time.Time, waitErr error) {
	if r == nil || r.metrics == nil {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "none"
	}
	waitOutcome := "retry"
	switch {
	case waitErr == nil:
	case errors.Is(waitErr, context.DeadlineExceeded):
		waitOutcome = "deadline"
	default:
		waitOutcome = "cancelled"
	}
	tags := map[string]string{"failure_reason": reason, "outcome": waitOutcome}
	r.metrics.RecordDuration(telemetry.GuardianReviewRetryWaitMetric, time.Since(waitStarted), tags)
	if waitErr == nil {
		r.metrics.Counter(telemetry.GuardianReviewRetryMetric, 1, tags)
	}
}

// guardianReviewMetricTags mirrors guardian_review_metric_tags.
func guardianReviewMetricTags(attribution guardianReviewMetricAttribution) map[string]string {
	failureReason := strings.TrimSpace(attribution.FailureReason)
	if failureReason == "" {
		failureReason = "none"
	}
	approvalSource := strings.TrimSpace(attribution.ApprovalSource)
	if approvalSource == "" {
		approvalSource = "main_turn"
	}
	sessionKind := strings.TrimSpace(attribution.SessionKind)
	if sessionKind == "" {
		sessionKind = "none"
	}
	guardianModel := strings.TrimSpace(attribution.GuardianModel)
	if guardianModel == "" {
		guardianModel = "none"
	} else {
		guardianModel = telemetry.SanitizeMetricTagValue(guardianModel)
	}
	return map[string]string{
		"context_mode":              guardianContextModeTag(attribution.ContextMode),
		"decision":                  guardianReviewDecisionTag(attribution.Decision),
		"terminal_status":           attribution.TerminalStatus,
		"failure_reason":            failureReason,
		"approval_request_source":   approvalSource,
		"action":                    guardianReviewedActionTag(attribution.ReviewedAction),
		"session_kind":              sessionKind,
		"had_prior_review_context":  guardianOptionalBoolTag(attribution.HadPriorContext),
		"reviewed_action_truncated": guardianBoolTag(attribution.ReviewedActionTruncated),
		"risk_level":                guardianRiskLevelTag(attribution.RiskLevel),
		"user_authorization":        guardianUserAuthorizationTag(attribution.UserAuthorization),
		"outcome":                   guardianOutcomeTag(attribution.Outcome),
		// Go's review request carries no reasoning-effort override, so the tag
		// takes Rust's "none" value for an unset effort.
		"guardian_reasoning_effort": "none",
		"guardian_model":            guardianModel,
	}
}

func guardianContextModeTag(mode state.GuardianContextMode) string {
	value := strings.TrimSpace(mode.String())
	if value == "" {
		return "unknown"
	}
	return value
}

// emitGuardianContextMetrics exports the complete synchronous request estimate
// and payload-free section costs using the shared bucket families from Rust
// #44181.
func (r *modelGuardianReviewer) emitGuardianContextMetrics(
	costs []state.GuardianPromptSectionCost,
	prompt string,
	instructions string,
	inputItems []any,
) {
	if r == nil || r.metrics == nil {
		return
	}
	for _, cost := range costs {
		for _, measurement := range cost.Measurements() {
			r.metrics.HistogramWithBounds(
				telemetry.GuardianContextSectionCostMetric,
				measurement.Value,
				telemetry.GuardianContextSectionCostBoundaries,
				map[string]string{
					"target":      "sync",
					"section":     cost.Section,
					"measurement": measurement.Measurement,
				},
			)
		}
	}
	totalTokens := guardianContextRequestTokenEstimate(prompt, instructions, inputItems)
	r.metrics.HistogramWithBounds(
		telemetry.GuardianContextRequestTokensMetric,
		totalTokens,
		telemetry.GuardianContextRequestTokensBoundaries,
		map[string]string{
			"target":       "sync",
			"component":    "total",
			"token_bucket": telemetry.GuardianRequestTokenBucket(totalTokens),
		},
	)
}

// guardianReviewTruncationKey identifies one aggregation bucket of an accepted
// Guardian review input: the evidence component and how much of it survived.
type guardianReviewTruncationKey struct {
	component   string
	disposition string
}

// guardianReviewTruncations aggregates the reductions one accepted Guardian
// review input went through. Rust #65313 keeps one count per component and
// disposition for the accepted input, with byte totals across all reduction
// stages (core/src/guardian/input_budget.rs::finalize).
type guardianReviewTruncations struct {
	totals map[guardianReviewTruncationKey][2]int
}

// record accumulates one observation. A reduction that retained every byte is
// not a truncation, and an observation that retained nothing is an omission, so
// the two dispositions stay separate buckets.
func (t *guardianReviewTruncations) record(component string, originalBytes, retainedBytes int) {
	if t == nil || originalBytes <= retainedBytes {
		return
	}
	disposition := "truncated"
	if retainedBytes == 0 {
		disposition = "omitted"
	}
	key := guardianReviewTruncationKey{component: component, disposition: disposition}
	totals := t.totals[key]
	totals[0] = guardianSaturatingBytes(totals[0], originalBytes)
	totals[1] = guardianSaturatingBytes(totals[1], retainedBytes)
	if t.totals == nil {
		t.totals = make(map[guardianReviewTruncationKey][2]int)
	}
	t.totals[key] = totals
}

// recordTranscript accumulates the profile's transcript retention observations.
func (t *guardianReviewTruncations) recordTranscript(observations []state.TranscriptTruncationObservation) {
	for _, observation := range observations {
		t.record(observation.Component, observation.OriginalBytes, observation.RetainedBytes)
	}
}

// recordElastic accumulates the elastic allocation's shortening and omission
// observations.
func (t *guardianReviewTruncations) recordElastic(observations []state.GuardianElasticTruncation) {
	for _, observation := range observations {
		t.record(observation.Component, observation.OriginalBytes, observation.RetainedBytes)
	}
}

// merge folds another collector's buckets into this one.
func (t *guardianReviewTruncations) merge(other *guardianReviewTruncations) {
	if t == nil || other == nil {
		return
	}
	for key, totals := range other.totals {
		combined := t.totals[key]
		combined[0] = guardianSaturatingBytes(combined[0], totals[0])
		combined[1] = guardianSaturatingBytes(combined[1], totals[1])
		if t.totals == nil {
			t.totals = make(map[guardianReviewTruncationKey][2]int)
		}
		t.totals[key] = combined
	}
}

// reset drops the totals so a rebuilt request does not inherit the reductions
// of the composition it replaced.
func (t *guardianReviewTruncations) reset() {
	if t == nil {
		return
	}
	t.totals = nil
}

// snapshot copies the totals so an attempt that is discarded can restore the
// composition it replaced.
func (t *guardianReviewTruncations) snapshot() map[guardianReviewTruncationKey][2]int {
	if t == nil || len(t.totals) == 0 {
		return nil
	}
	copied := make(map[guardianReviewTruncationKey][2]int, len(t.totals))
	for key, totals := range t.totals {
		copied[key] = totals
	}
	return copied
}

// restore replaces the totals with a snapshot.
func (t *guardianReviewTruncations) restore(totals map[guardianReviewTruncationKey][2]int) {
	if t == nil {
		return
	}
	t.totals = totals
}

// empty reports whether the accepted input lost no evidence.
func (t *guardianReviewTruncations) empty() bool {
	return t == nil || len(t.totals) == 0
}

// guardianSaturatingBytes adds two non-negative byte totals, saturating instead
// of overflowing (Rust's usize::saturating_add).
func guardianSaturatingBytes(current, add int) int {
	if add <= 0 {
		return current
	}
	if current > math.MaxInt-add {
		return math.MaxInt
	}
	return current + add
}

// emitGuardianReviewTruncationMetrics reports the accepted input's reductions:
// one counter per component and disposition, then the original, retained and
// omitted byte totals under the shared section-cost bucket family. Rust walks a
// BTreeMap, so the records come out in ascending component and disposition
// order.
func (r *modelGuardianReviewer) emitGuardianReviewTruncationMetrics(truncations *guardianReviewTruncations) {
	if r == nil || r.metrics == nil || truncations.empty() {
		return
	}
	keys := make([]guardianReviewTruncationKey, 0, len(truncations.totals))
	for key := range truncations.totals {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].component != keys[j].component {
			return keys[i].component < keys[j].component
		}
		return keys[i].disposition < keys[j].disposition
	})
	for _, key := range keys {
		totals := truncations.totals[key]
		tags := map[string]string{"component": key.component, "disposition": key.disposition}
		r.metrics.Counter(telemetry.GuardianReviewTruncationMetric, 1, tags)
		originalBytes, retainedBytes := totals[0], totals[1]
		for _, sample := range []guardianTruncationByteSample{
			{measurement: "original", bytes: originalBytes},
			{measurement: "retained", bytes: retainedBytes},
			{measurement: "omitted", bytes: originalBytes - retainedBytes},
		} {
			measurementTags := map[string]string{
				"component":   key.component,
				"disposition": key.disposition,
				"measurement": sample.measurement,
			}
			r.metrics.HistogramWithBounds(
				telemetry.GuardianReviewTruncationBytesMetric,
				sample.bytes,
				telemetry.GuardianContextSectionCostBoundaries,
				measurementTags,
			)
		}
	}
}

// guardianTruncationByteSample is one measurement of a truncation bucket.
type guardianTruncationByteSample struct {
	measurement string
	bytes       int
}

// guardianContextRequestTokenEstimate conservatively mirrors the Rust sync
// request budget: serialized text is four bytes per token and each image
// reserves the fixed original-image token allowance.
func guardianContextRequestTokenEstimate(prompt string, instructions string, inputItems []any) int {
	textBytes := len(prompt) + len(instructions)
	imageTokens := 0
	for _, item := range inputItems {
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		imageCount := strings.Count(string(encoded), `"input_image"`)
		if imageCount > 0 {
			imageTokens += imageCount * 10_000
			if len(encoded) > 512 {
				textBytes += 512
			} else {
				textBytes += len(encoded)
			}
			continue
		}
		textBytes += len(encoded)
	}
	return (textBytes+3)/4 + imageTokens
}

func guardianReviewDecisionTag(decision state.ReviewDecision) string {
	switch decision {
	case state.DecisionApproved:
		return "approved"
	case state.DecisionAborted:
		return "aborted"
	default:
		// Rust reports both denied and timed-out reviews as the denied decision.
		return "denied"
	}
}

// guardianReviewedActionTag mirrors reviewed_action_tag for Go's action model:
// a "command" action is a shell/unified-exec launch by its source, and the other
// types carry Rust's label directly.
func guardianReviewedActionTag(action state.Action) string {
	switch strings.TrimSpace(action.Type) {
	case "command":
		if action.Source == state.CommandSourceUnifiedExec {
			return "unified_exec"
		}
		return "shell"
	case "execve":
		return "execve"
	case "apply_patch":
		return "apply_patch"
	case "network_access":
		return "network_access"
	case "mcp_tool_call":
		return "mcp_tool_call"
	case "request_permissions":
		return "request_permissions"
	default:
		typeName := strings.TrimSpace(action.Type)
		if typeName == "" {
			return "shell"
		}
		return typeName
	}
}

func guardianReviewMCPToolTag(action state.Action) (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(action.Type), "mcp_tool_call") ||
		!strings.EqualFold(strings.TrimSpace(action.Server), guardianCodexAppsMCPServer) {
		return "", false
	}
	toolName := strings.TrimSpace(action.ToolName)
	if toolName == "" {
		return "", false
	}
	return telemetry.SanitizeMetricTagValue(toolName), true
}

func guardianOptionalBoolTag(value *bool) string {
	switch {
	case value == nil:
		return "unknown"
	case *value:
		return "true"
	default:
		return "false"
	}
}

func guardianBoolTag(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func guardianRiskLevelTag(level *state.RiskLevel) string {
	if level == nil || strings.TrimSpace(string(*level)) == "" {
		return "none"
	}
	return string(*level)
}

func guardianUserAuthorizationTag(authorization *state.UserAuthorization) string {
	if authorization == nil || strings.TrimSpace(string(*authorization)) == "" {
		return "none"
	}
	return string(*authorization)
}

func guardianOutcomeTag(outcome *state.Outcome) string {
	if outcome == nil || strings.TrimSpace(string(*outcome)) == "" {
		return "none"
	}
	return string(*outcome)
}

type guardianTokenSample struct {
	tokenType string
	value     int
}

// guardianTurnOriginTag mirrors Rust #62225's trigger classification. The tag
// describes where the turn came from, not what a later steer put into it, and
// client-supplied trigger strings never become metric labels, so the label set
// stays bounded.
func guardianTurnOriginTag(trigger *string) string {
	if trigger == nil {
		return "unknown"
	}
	switch *trigger {
	case "":
		return "unknown"
	case "automation", "mcp_event", "automation_cron_scheduled", "automation_cron_run_now",
		"automation_heartbeat_scheduled", "automation_heartbeat_run_now":
		return "automation"
	default:
		return "other"
	}
}

// newGuardianReviewAttribution builds the per-review attribution: Rust's
// GuardianReviewAnalyticsResult session half plus the reviewed action and
// approval-request source. The zero outcome mirrors
// GuardianReviewAnalyticsResult::without_session (denied / failed_closed).
func (r *modelGuardianReviewer) newGuardianReviewAttribution(threadID, turnID string, action state.Action) guardianReviewMetricAttribution {
	attribution := guardianReviewMetricAttribution{
		Decision:       state.DecisionDenied,
		TerminalStatus: "failed_closed",
		FailureReason:  "none",
		ReviewedAction: action,
		GuardianModel:  r.modelForTurn(threadID, turnID),
	}
	if r.contextMode != nil {
		attribution.ContextMode = r.contextMode(threadID, turnID)
	}
	if runner, ok := r.agent.(*guardianSessionRunner); ok {
		attribution.SessionKind, attribution.HadPriorContext = runner.reviewSessionAttribution()
	} else {
		attribution.SessionKind = "none"
	}
	if r.turnTrigger != nil {
		attribution.TurnTrigger = r.turnTrigger(threadID, turnID)
	}
	attribution.ApprovalSource = "main_turn"
	if r.subagentThread != nil && r.subagentThread(threadID) {
		attribution.ApprovalSource = "delegated_subagent"
	}
	return attribution
}

// reviewMetricsDurationMS mirrors Rust's completion latency:
// completed_at_ms - tracking.started_at_ms.
// recordGuardianDecisionDuration records Rust's total approval-decision timer
// (`codex.guardian.decision.duration_ms`, no tags), which wraps the whole
// decision rather than the model-review segment emitGuardianReviewMetrics times
// (Rust #51330, f5fa209bb0, ext/guardian-reviewer/src/routing.rs).
func (r *modelGuardianReviewer) recordGuardianDecisionDuration(startedAt time.Time) {
	if r == nil || r.metrics == nil {
		return
	}
	duration := time.Since(startedAt)
	if duration < 0 {
		duration = 0
	}
	r.metrics.RecordDuration(telemetry.GuardianDecisionDurationMetric, duration, nil)
}

// guardianReviewElapsedMS measures one review interval on the monotonic clock
// captured with startedAt (Rust #55846). Reading elapsed once keeps the metric
// independent of wall-clock changes and of how late the result is tracked; a
// non-positive or unrepresentable interval saturates at zero.
func guardianReviewElapsedMS(startedAt time.Time) int64 {
	if startedAt.IsZero() {
		return 0
	}
	elapsed := time.Since(startedAt)
	if elapsed <= 0 {
		return 0
	}
	milliseconds := elapsed.Milliseconds()
	if milliseconds < 0 {
		return 0
	}
	return milliseconds
}

// guardianReviewTokenSamples mirrors emit_guardian_token_usage_histograms,
// including Rust's non_cached_input derivative.
func guardianReviewTokenSamples(usage model.AgentUsage) []guardianTokenSample {
	nonCached := usage.InputTokens - usage.CachedInputTokens
	if nonCached < 0 {
		nonCached = 0
	}
	nonNegative := func(value int64) int {
		if value < 0 {
			return 0
		}
		return int(value)
	}
	return []guardianTokenSample{
		{tokenType: "total", value: nonNegative(usage.TotalTokens)},
		{tokenType: "input", value: nonNegative(usage.InputTokens)},
		{tokenType: "cached_input", value: nonNegative(usage.CachedInputTokens)},
		{tokenType: "cache_write_input", value: nonNegative(usage.CacheWriteInputTokens)},
		{tokenType: "non_cached_input", value: nonNegative(nonCached)},
		{tokenType: "output", value: nonNegative(usage.OutputTokens)},
		{tokenType: "reasoning_output", value: nonNegative(usage.ReasoningOutputTokens)},
	}
}
