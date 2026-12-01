package appserver

import (
	"sync"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/state"
)

type guardianShadowMetricSample struct {
	name     string
	tags     map[string]string
	duration time.Duration
	isCount  bool
}

type guardianShadowMetricRecorder struct {
	mu      sync.Mutex
	samples []guardianShadowMetricSample
}

func (r *guardianShadowMetricRecorder) Counter(name string, inc int, tags map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples = append(r.samples, guardianShadowMetricSample{name: name, tags: cloneGuardianShadowTags(tags), isCount: true})
}

func (r *guardianShadowMetricRecorder) RecordDuration(name string, duration time.Duration, tags map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples = append(r.samples, guardianShadowMetricSample{name: name, tags: cloneGuardianShadowTags(tags), duration: duration})
}

func (r *guardianShadowMetricRecorder) Histogram(name string, value int, tags map[string]string) {}

func (r *guardianShadowMetricRecorder) snapshot() []guardianShadowMetricSample {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]guardianShadowMetricSample(nil), r.samples...)
}

func cloneGuardianShadowTags(tags map[string]string) map[string]string {
	if tags == nil {
		return nil
	}
	cloned := make(map[string]string, len(tags))
	for key, value := range tags {
		cloned[key] = value
	}
	return cloned
}

func guardianShadowMetricsNamed(samples []guardianShadowMetricSample, name string) []guardianShadowMetricSample {
	matched := make([]guardianShadowMetricSample, 0, len(samples))
	for _, sample := range samples {
		if sample.name == name {
			matched = append(matched, sample)
		}
	}
	return matched
}

func guardianShadowReviewCount(t *testing.T, samples []guardianShadowMetricSample, reviewer, outcome, reason string) int {
	t.Helper()
	count := 0
	for _, sample := range guardianShadowMetricsNamed(samples, guardianShadowReviewMetric) {
		if sample.tags["reviewer"] == reviewer && sample.tags["outcome"] == outcome && sample.tags["reason"] == reason {
			count++
		}
	}
	return count
}

// Rust #64783/#64836: each reviewer reports its own outcome exactly once, and
// the pair is emitted only after both validated verdicts arrive, tagged with
// whether the v3 verdict was ready by the live v2 verdict.
func TestGuardianShadowComparisonReportsPairedVerdictsLikeRust(t *testing.T) {
	started := time.Now()
	tests := []struct {
		name      string
		liveAt    time.Duration
		shadowAt  time.Duration
		wantReady string
		live      state.Outcome
		shadow    state.Outcome
	}{
		{name: "v3 ready before v2", liveAt: 200 * time.Millisecond, shadowAt: 100 * time.Millisecond, wantReady: "true", live: state.OutcomeDeny, shadow: state.OutcomeAllow},
		{name: "v3 ready at the same time", liveAt: 150 * time.Millisecond, shadowAt: 150 * time.Millisecond, wantReady: "true", live: state.OutcomeAllow, shadow: state.OutcomeAllow},
		{name: "v3 ready after v2", liveAt: 100 * time.Millisecond, shadowAt: 250 * time.Millisecond, wantReady: "false", live: state.OutcomeAllow, shadow: state.OutcomeDeny},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := &guardianShadowMetricRecorder{}
			samples := startGuardianShadowComparison(recorder, model.GuardianScopeShell, started)
			samples[0].finishVerdict(&state.Assessment{Outcome: testCase.live}, started.Add(testCase.liveAt), false)
			samples[1].finishVerdict(&state.Assessment{Outcome: testCase.shadow}, started.Add(testCase.shadowAt), true)
			// A late duplicate, such as a dropped sample, must not report again.
			samples[0].finishVerdict(&state.Assessment{Outcome: testCase.live}, started, false)
			samples[1].release()

			all := recorder.snapshot()
			if got := guardianShadowReviewCount(t, all, guardianShadowReviewerV2, string(testCase.live), "none"); got != 1 {
				t.Fatalf("v2 review samples = %d, want 1: %#v", got, all)
			}
			if got := guardianShadowReviewCount(t, all, guardianShadowReviewerV3, string(testCase.shadow), "none"); got != 1 {
				t.Fatalf("v3 review samples = %d, want 1: %#v", got, all)
			}
			pairs := guardianShadowMetricsNamed(all, guardianShadowPairMetric)
			if len(pairs) != 1 {
				t.Fatalf("pair samples = %d, want 1: %#v", len(pairs), all)
			}
			tags := pairs[0].tags
			if tags["scope"] != "shell" || tags["v2_outcome"] != string(testCase.live) ||
				tags["v3_outcome"] != string(testCase.shadow) || tags["v3_ready"] != testCase.wantReady ||
				tags["context_changed"] != "false" {
				t.Fatalf("pair tags = %#v", tags)
			}
			durations := guardianShadowMetricsNamed(all, guardianShadowPairDurationMetric)
			if len(durations) != 2 || durations[0].tags["reviewer"] != guardianShadowReviewerV2 ||
				durations[1].tags["reviewer"] != guardianShadowReviewerV3 {
				t.Fatalf("pair durations = %#v", durations)
			}
		})
	}
}

// A failed or cancelled sample reports once and never contributes to a pair.
func TestGuardianShadowComparisonReportsFailuresOnceLikeRust(t *testing.T) {
	started := time.Now()
	recorder := &guardianShadowMetricRecorder{}
	samples := startGuardianShadowComparison(recorder, model.GuardianScopeMCP, started)
	samples[0].finishCached()
	samples[0].release()
	samples[1].finishError("timeout", 50*time.Millisecond)
	samples[1].finishCancelled()

	all := recorder.snapshot()
	if got := guardianShadowReviewCount(t, all, guardianShadowReviewerV2, "cached", "none"); got != 1 {
		t.Fatalf("cached v2 samples = %d, want 1: %#v", got, all)
	}
	if got := guardianShadowReviewCount(t, all, guardianShadowReviewerV3, "error", "timeout"); got != 1 {
		t.Fatalf("v3 error samples = %d, want 1: %#v", got, all)
	}
	if pairs := guardianShadowMetricsNamed(all, guardianShadowPairMetric); len(pairs) != 0 {
		t.Fatalf("pair samples = %#v, want none", pairs)
	}

	cancelled := &guardianShadowMetricRecorder{}
	samples = startGuardianShadowComparison(cancelled, model.GuardianScopeMCP, started)
	samples[1].release()
	if got := guardianShadowReviewCount(t, cancelled.snapshot(), guardianShadowReviewerV3, "cancelled", "cancelled"); got != 1 {
		t.Fatalf("released v3 samples = %d, want 1", got)
	}
}

// A skipped shadow reports only its own side, because there is no live verdict
// to compare against (Rust #64783).
func TestGuardianShadowSkipReportsOnlyTheShadowSideLikeRust(t *testing.T) {
	recorder := &guardianShadowMetricRecorder{}
	reportGuardianShadowSkip(recorder, model.GuardianScopeMCP, "busy")
	all := recorder.snapshot()
	if len(all) != 1 || all[0].name != guardianShadowReviewMetric {
		t.Fatalf("skip samples = %#v", all)
	}
	if all[0].tags["reviewer"] != guardianShadowReviewerV3 || all[0].tags["outcome"] != "skipped" || all[0].tags["reason"] != "busy" {
		t.Fatalf("skip tags = %#v", all[0].tags)
	}
}
