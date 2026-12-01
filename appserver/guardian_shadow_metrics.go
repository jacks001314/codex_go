package appserver

import (
	"strings"
	"sync"
	"time"

	"codex_go/metrics"
	"codex_go/model"
	"codex_go/state"
)

// Rust #64783/#64836 (`ext/guardian-reviewer/src/shadow_metrics.rs`): the live
// Guardian v2 review and the v3 shadow review report independently, and the
// second one to finish also reports the pair so disagreement rates can use one
// sample per action.
const (
	guardianShadowReviewMetric         = "codex.guardian_v3.shadow.review"
	guardianShadowReviewDurationMetric = "codex.guardian_v3.shadow.review.duration_ms"
	guardianShadowPairMetric           = "codex.guardian_v3.shadow.pair"
	guardianShadowPairDurationMetric   = "codex.guardian_v3.shadow.pair.duration_ms"
)

const (
	guardianShadowReviewerV2 = "v2"
	guardianShadowReviewerV3 = "v3"
)

// guardianShadowVerdict is one reviewer's validated verdict for the comparison.
type guardianShadowVerdict struct {
	version        string
	outcome        string
	elapsed        time.Duration
	contextChanged bool
}

// guardianShadowComparison is shared by the live and shadow samples of one
// action. Whichever validated verdict arrives first waits for the other.
type guardianShadowComparison struct {
	recorder metrics.Recorder
	started  time.Time
	scope    string
	mu       sync.Mutex
	first    *guardianShadowVerdict
}

// guardianShadowSample reports one side of an admitted comparison exactly once.
type guardianShadowSample struct {
	comparison *guardianShadowComparison
	version    string
	mu         sync.Mutex
	reported   bool
}

// startGuardianShadowComparison starts both clocks together after admission,
// before either reviewer prepares.
func startGuardianShadowComparison(recorder metrics.Recorder, scope model.GuardianScope, started time.Time) [2]*guardianShadowSample {
	comparison := &guardianShadowComparison{recorder: recorder, started: started, scope: guardianShadowScopeTag(scope)}
	return [2]*guardianShadowSample{
		{comparison: comparison, version: guardianShadowReviewerV2},
		{comparison: comparison, version: guardianShadowReviewerV3},
	}
}

// reportGuardianShadowSkip records a shadow review that never started. Only the
// shadow side is reported; there is no live comparison for it.
func reportGuardianShadowSkip(recorder metrics.Recorder, scope model.GuardianScope, reason string) {
	reportGuardianShadowResult(recorder, guardianShadowScopeTag(scope), guardianShadowReviewerV3, "skipped", reason, 0)
}

// finishVerdict reports a validated assessment. The elapsed time is measured
// from the shared start to verdict validation.
func (s *guardianShadowSample) finishVerdict(assessment *state.Assessment, validatedAt time.Time, contextChanged bool) {
	if s == nil {
		return
	}
	if assessment == nil {
		s.finishError("session_error", 0)
		return
	}
	elapsed := time.Duration(0)
	if validatedAt.After(s.comparison.started) {
		elapsed = validatedAt.Sub(s.comparison.started)
	}
	s.report(firstNonEmpty(string(assessment.Outcome)), "none", elapsed)
	s.comparison.recordVerdict(guardianShadowVerdict{
		version:        s.version,
		outcome:        string(assessment.Outcome),
		elapsed:        elapsed,
		contextChanged: contextChanged,
	})
}

// finishCached reports a cached approval, which has no validated verdict and so
// never contributes to a pair.
func (s *guardianShadowSample) finishCached() {
	if s == nil {
		return
	}
	s.report("cached", "none", 0)
}

// finishError reports a failed verdict, tagged with Rust's failure reasons.
func (s *guardianShadowSample) finishError(reason string, elapsed time.Duration) {
	if s == nil {
		return
	}
	s.report("error", firstNonEmpty(reason, "session_error"), elapsed)
}

// finishCancelled reports a review cancelled before a verdict was validated.
func (s *guardianShadowSample) finishCancelled() {
	if s == nil {
		return
	}
	s.report("cancelled", "cancelled", 0)
}

// preparationFailed reports a shadow preparation that never reached inference.
func (s *guardianShadowSample) preparationFailed(decision state.ReviewDecision, deadlineElapsed bool) {
	if s == nil {
		return
	}
	switch {
	case decision == state.DecisionAborted:
		s.report("cancelled", "cancelled", 0)
	case decision == state.DecisionTimedOut || deadlineElapsed:
		s.report("error", "preparation_timeout", 0)
	default:
		s.report("error", "preparation", 0)
	}
}

func (s *guardianShadowSample) report(outcome, reason string, elapsed time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.reported {
		s.mu.Unlock()
		return
	}
	s.reported = true
	s.mu.Unlock()
	reportGuardianShadowResult(s.comparison.recorder, s.comparison.scope, s.version, outcome, reason, elapsed)
}

// release reports a cancellation when the sample ends without a result, the
// equivalent of Rust's CohortSample Drop.
func (s *guardianShadowSample) release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	reported := s.reported
	s.mu.Unlock()
	if !reported {
		s.report("cancelled", "cancelled", 0)
	}
}

func (c *guardianShadowComparison) recordVerdict(verdict guardianShadowVerdict) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.first == nil {
		first := verdict
		c.first = &first
		return
	}
	first := *c.first
	if first.version == verdict.version {
		return
	}
	live, shadow := first, verdict
	if first.version == guardianShadowReviewerV3 {
		live, shadow = verdict, first
	}
	tags := map[string]string{
		"scope":           c.scope,
		"v2_outcome":      live.outcome,
		"v3_outcome":      shadow.outcome,
		"context_changed": guardianShadowBoolTag(live.contextChanged),
		"v3_ready":        guardianShadowBoolTag(shadow.elapsed <= live.elapsed),
	}
	guardianShadowCounter(c.recorder, guardianShadowPairMetric, tags)
	for _, side := range []guardianShadowVerdict{live, shadow} {
		sideTags := map[string]string{
			"scope":           tags["scope"],
			"v2_outcome":      tags["v2_outcome"],
			"v3_outcome":      tags["v3_outcome"],
			"context_changed": tags["context_changed"],
			"v3_ready":        tags["v3_ready"],
			"reviewer":        side.version,
		}
		guardianShadowDuration(c.recorder, guardianShadowPairDurationMetric, side.elapsed, sideTags)
	}
}

func reportGuardianShadowResult(recorder metrics.Recorder, scope, version, outcome, reason string, elapsed time.Duration) {
	tags := map[string]string{
		"reviewer": version,
		"scope":    scope,
		"outcome":  outcome,
		"reason":   reason,
	}
	guardianShadowCounter(recorder, guardianShadowReviewMetric, tags)
	if elapsed > 0 {
		guardianShadowDuration(recorder, guardianShadowReviewDurationMetric, elapsed, tags)
	}
}

func guardianShadowCounter(recorder metrics.Recorder, name string, tags map[string]string) {
	if recorder == nil {
		metrics.Counter(name, 1, tags)
		return
	}
	recorder.Counter(name, 1, tags)
}

func guardianShadowDuration(recorder metrics.Recorder, name string, elapsed time.Duration, tags map[string]string) {
	if recorder == nil {
		metrics.RecordDuration(name, elapsed, tags)
		return
	}
	recorder.RecordDuration(name, elapsed, tags)
}

func guardianShadowBoolTag(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func guardianShadowScopeTag(scope model.GuardianScope) string {
	if strings.TrimSpace(string(scope)) == "" {
		return string(model.GuardianScopeMCP)
	}
	return string(scope)
}
