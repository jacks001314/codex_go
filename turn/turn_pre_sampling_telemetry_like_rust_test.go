package turn

import (
	"testing"
	"time"

	"codex_go/metrics"
)

// samplingDurationRecorder captures the pre-sampling duration histogram
// samples (Rust #64799 `codex.turn.pre_sampling.duration_ms`).
type samplingDurationRecorder struct {
	names     []string
	durations []time.Duration
	tags      []map[string]string
}

func (r *samplingDurationRecorder) RecordDuration(name string, duration time.Duration, tags map[string]string) {
	r.names = append(r.names, name)
	r.durations = append(r.durations, duration)
	copied := make(map[string]string, len(tags))
	for key, value := range tags {
		copied[key] = value
	}
	r.tags = append(r.tags, copied)
}

// Rust #64799 (core/src/turn_timing_tests.rs
// `turn_profile_breaks_down_sampling_blocking_and_retry_overhead`): the first
// sampling request reports the wait before it, later requests report the idle
// overhead accumulated since the previous request, and tool blocking or
// compaction between requests is not counted as pre-sampling wait.
func TestTurnPreSamplingDurationTelemetryLikeRust(t *testing.T) {
	timing := NewTimingState()
	start := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	timing.MarkTurnStarted(start)
	sink := &samplingDurationRecorder{}

	endPhase := func(at time.Time, phase profilePhase) {
		t.Helper()
		timing.mu.Lock()
		timing.profile.endPhase(at, phase)
		timing.mu.Unlock()
	}

	first := timing.BeginSampling(start.Add(100*time.Millisecond), sink)
	endPhase(start.Add(600*time.Millisecond), phaseSampling)
	_ = first

	tool := timing.BeginToolBlocking(start.Add(600*time.Millisecond), nil)
	endPhase(start.Add(900*time.Millisecond), phaseToolBlocking)
	_ = tool

	// 100ms of idle overhead before the retried request; the 300ms tool block
	// stays with the tool phase.
	second := timing.BeginSampling(start.Add(time.Second), sink)
	endPhase(start.Add(1200*time.Millisecond), phaseSampling)
	_ = second

	compaction := timing.BeginCompaction(start.Add(1200 * time.Millisecond))
	endPhase(start.Add(1400*time.Millisecond), phaseCompaction)
	_ = compaction

	third := timing.BeginSampling(start.Add(1450*time.Millisecond), sink)
	endPhase(start.Add(1500*time.Millisecond), phaseSampling)
	_ = third

	if len(sink.durations) != 3 {
		t.Fatalf("pre-sampling samples = %d, want one per sampling request", len(sink.durations))
	}
	for _, name := range sink.names {
		if name != metrics.TurnPreSamplingDurationMetric {
			t.Fatalf("metric name = %q, want %q", name, metrics.TurnPreSamplingDurationMetric)
		}
	}
	wantDurations := []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 50 * time.Millisecond}
	wantFirst := []string{"true", "false", "false"}
	for index, want := range wantDurations {
		if sink.durations[index] != want {
			t.Fatalf("sample %d duration = %v, want %v (all = %v)", index, sink.durations[index], want, sink.durations)
		}
		if got := sink.tags[index]["is_first_sampling_request"]; got != wantFirst[index] {
			t.Fatalf("sample %d is_first_sampling_request = %q, want %q", index, got, wantFirst[index])
		}
	}

	// The profile totals stay the exclusive-phase breakdown the metric is
	// derived from: 100 + 150 overhead, 500 + 200 + 50 sampling, 300 tool, 200
	// compaction.
	profile := timing.CompleteProfile(start.Add(1600 * time.Millisecond))
	if profile.BeforeFirstSamplingMS != 100 || profile.BetweenSamplingOverheadMS != 150 ||
		profile.SamplingMS != 750 || profile.ToolBlockingMS != 300 || profile.CompactionMS != 200 {
		t.Fatalf("profile = %#v", profile)
	}
}

// A sampling request that arrives while another phase is open (or after the
// profile completed) records nothing, so the histogram never reports a wait it
// could not attribute.
func TestTurnPreSamplingDurationSkipsInactiveProfileLikeRust(t *testing.T) {
	timing := NewTimingState()
	sink := &samplingDurationRecorder{}
	guard := timing.BeginSampling(time.Now(), sink)
	if guard != nil && guard.active {
		t.Fatal("a sampling request before the turn started marked the profile active")
	}
	if len(sink.durations) != 0 {
		t.Fatalf("samples before the turn started = %v, want none", sink.durations)
	}
}
