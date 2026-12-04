package turn

import (
	"context"
	"testing"
	"time"

	"codex_go/tooltiming"
	"codex_go/turnmilestones"
)

// milestoneFixture builds a turn whose profile samples first and then leaves a
// direct Apps call in flight, mirroring the shape Rust #65560 snapshots.
type milestoneFixture struct {
	timing   *TimingState
	start    time.Time
	cutoff   time.Time
	resource string
}

func newMilestoneFixture(t *testing.T) *milestoneFixture {
	t.Helper()
	start := time.Unix(1_700_000_000, 0).UTC()
	fixture := &milestoneFixture{
		timing:   NewTimingState(),
		start:    start,
		cutoff:   start.Add(30 * time.Millisecond),
		resource: "sedent://apps/calendar/create_event",
	}
	fixture.timing.EnableCriticalPath()
	fixture.timing.MarkTurnStarted(start)
	sampling := fixture.timing.BeginSampling(start, nil)
	sampling.CloseAt(start.Add(20 * time.Millisecond))
	prefix := fixture.timing.SnapshotPath(start.Add(20 * time.Millisecond))
	fixture.timing.DirectToolTimings().StartTurnDirectCall(
		"call-1", "turn-1", tooltiming.NewBatch(), start.Add(20*time.Millisecond), prefix,
	)
	fixture.timing.SetMilestoneClock(func() time.Time { return fixture.cutoff })
	return fixture
}

func (f *milestoneFixture) bind(predicate func(resourceURI string) bool) *[]MilestoneObservation {
	observations := &[]MilestoneObservation{}
	f.timing.BindMilestoneWatches(turnmilestones.NewRegistration(
		turnmilestones.MilestoneWatches{DirectAppsToolStart: predicate},
		func(observation MilestoneObservation) {
			*observations = append(*observations, observation)
		},
	))
	return observations
}

// TestDirectAppsToolStartMilestoneFreezesTheCriticalPathLikeRust covers Rust
// #65560: the first matching direct Apps call start delivers one observation
// with the in-flight tool's critical path through the cutoff.
func TestDirectAppsToolStartMilestoneFreezesTheCriticalPathLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	observations := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-1", fixture.resource)

	delivered := *observations
	if len(delivered) != 1 {
		t.Fatalf("observations = %d, want 1", len(delivered))
	}
	observation := delivered[0]
	if observation.ThreadID != "thread-1" || observation.TurnID != "turn-1" {
		t.Fatalf("identity = %s/%s", observation.ThreadID, observation.TurnID)
	}
	if observation.Source.Kind != turnmilestones.SourceDirectToolStart ||
		observation.Source.CallID != "call-1" ||
		observation.Source.ResourceURI != fixture.resource {
		t.Fatalf("source = %+v", observation.Source)
	}
	if !observation.Cutoff.Equal(fixture.cutoff) || observation.Elapsed != 30*time.Millisecond {
		t.Fatalf("cutoff/elapsed = %s/%s", observation.Cutoff, observation.Elapsed)
	}
	if observation.CriticalPath.Status != CriticalPathStatusComplete {
		t.Fatalf("critical path = %+v, want complete", observation.CriticalPath)
	}
	durations := observation.CriticalPath.Durations
	if durations == nil || durations.SamplingMS != 20 || durations.ToolsMS != 10 || durations.DurationMS != 30 {
		t.Fatalf("critical path durations = %+v, want 20ms sampling and 10ms tools", durations)
	}
	if fixture.timing.HasPendingDirectAppsToolStart() {
		t.Fatal("watch still pending after delivery")
	}

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-2", fixture.resource)
	if len(*observations) != 1 {
		t.Fatalf("observations = %d, want the first match only", len(*observations))
	}
}

// TestDirectAppsToolStartMilestoneKeepsUnmatchedWatchLikeRust covers the
// rejection half: a candidate that fails the host predicate leaves the watch
// available for a later valid call.
func TestDirectAppsToolStartMilestoneKeepsUnmatchedWatchLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	observations := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-1", "sedent://apps/mail/send")
	if len(*observations) != 0 {
		t.Fatalf("observations = %d, want nothing for an unmatched resource URI", len(*observations))
	}
	if !fixture.timing.HasPendingDirectAppsToolStart() {
		t.Fatal("unmatched candidate consumed the watch")
	}

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-2", fixture.resource)
	if len(*observations) != 1 {
		t.Fatalf("observations = %d, want the later valid call", len(*observations))
	}
}

// TestDirectAppsToolStartMilestoneSkipsCancelledTurnLikeRust covers the
// cancellation guard: a cancelled turn neither claims the watch nor reports.
func TestDirectAppsToolStartMilestoneSkipsCancelledTurnLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	observations := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fixture.timing.ObserveDirectAppsToolStart(ctx, "thread-1", "turn-1", "call-1", fixture.resource)
	if len(*observations) != 0 {
		t.Fatalf("observations = %d, want nothing for a cancelled turn", len(*observations))
	}
	if !fixture.timing.HasPendingDirectAppsToolStart() {
		t.Fatal("cancelled candidate consumed the watch")
	}
}

// TestDirectAppsToolStartMilestoneSkipsACompletedProfileLikeRust keeps a
// milestone from rewriting a turn profile that already froze.
func TestDirectAppsToolStartMilestoneSkipsACompletedProfileLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	observations := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })
	fixture.timing.CompleteProfile(fixture.cutoff)

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-1", fixture.resource)
	if len(*observations) != 0 {
		t.Fatalf("observations = %d, want nothing after the profile completed", len(*observations))
	}
}

// TestMilestoneRegistrationBindsOnlyOnceLikeRust covers the write-once
// registration: a second host registration never replaces the first one.
func TestMilestoneRegistrationBindsOnlyOnceLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	first := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })
	second := &[]MilestoneObservation{}
	fixture.timing.BindMilestoneWatches(turnmilestones.NewRegistration(
		turnmilestones.MilestoneWatches{DirectAppsToolStart: func(string) bool { return true }},
		func(observation MilestoneObservation) { *second = append(*second, observation) },
	))

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-1", fixture.resource)
	if len(*first) != 1 || len(*second) != 0 {
		t.Fatalf("observations = %d/%d, want the first registration only", len(*first), len(*second))
	}
}

// TestMilestoneObservationProjectsNoPathWhenTimingIsUnavailableLikeRust keeps a
// watched call without a direct-tool invocation from reporting a fabricated
// critical path.
func TestMilestoneObservationProjectsNoPathWhenTimingIsUnavailableLikeRust(t *testing.T) {
	fixture := newMilestoneFixture(t)
	observations := fixture.bind(func(resourceURI string) bool { return resourceURI == fixture.resource })

	fixture.timing.ObserveDirectAppsToolStart(context.Background(), "thread-1", "turn-1", "call-unowned", fixture.resource)
	if len(*observations) != 1 {
		t.Fatalf("observations = %d, want the milestone without a path", len(*observations))
	}
	if status := (*observations)[0].CriticalPath.Status; status != CriticalPathStatusIncomplete {
		t.Fatalf("critical path status = %s, want incomplete", status)
	}
}
