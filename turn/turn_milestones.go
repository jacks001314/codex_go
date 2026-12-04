package turn

import (
	"context"
	"time"

	"codex_go/criticalpath"
	"codex_go/turnmilestones"
)

// TurnMilestoneWatches is a host registration for one turn's milestone
// snapshots (Rust `TurnMilestoneWatches`).
type TurnMilestoneWatches = turnmilestones.Registration[CriticalPathReport]

// MilestoneObservation is a milestone snapshot carrying the turn's critical
// path at the source cutoff.
type MilestoneObservation = turnmilestones.MilestoneObservation[CriticalPathReport]

// boundMilestoneWatches is the registration this turn took at task start.
type boundMilestoneWatches struct {
	watches *turnmilestones.ActiveMilestoneWatches[CriticalPathReport]
}

// SetMilestoneClock injects the cutoff clock milestone captures read. Tests use
// it to freeze a snapshot at an exact instant; nil restores the wall clock.
func (t *TimingState) SetMilestoneClock(now func() time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.milestoneNow = now
}

func (t *TimingState) milestoneCutoff() time.Time {
	if t.milestoneNow != nil {
		return t.milestoneNow()
	}
	return time.Now()
}

// BindMilestoneWatches transfers a host registration to this turn. Only the
// first binding wins, mirroring Rust's write-once milestone binding.
func (t *TimingState) BindMilestoneWatches(registration *TurnMilestoneWatches) {
	if t == nil || registration == nil {
		return
	}
	watches := registration.Take()
	if watches == nil {
		return
	}
	t.milestones.CompareAndSwap(nil, &boundMilestoneWatches{watches: watches})
}

// HasPendingDirectAppsToolStart reports whether the bound registration still
// watches the first direct Apps tool start (Rust #65560).
func (t *TimingState) HasPendingDirectAppsToolStart() bool {
	if t == nil {
		return false
	}
	bound := t.milestones.Load()
	if bound == nil {
		return false
	}
	return bound.watches.DirectAppsToolStart() != nil
}

// milestoneCapture freezes the live turn profile for one claimed watch.
type milestoneCapture struct {
	timing    *TimingState
	watches   *turnmilestones.ActiveMilestoneWatches[CriticalPathReport]
	threadID  string
	turnID    string
	cancelled bool
}

func newMilestoneCapture(timing *TimingState, threadID string, turnID string, ctx context.Context) *milestoneCapture {
	if timing == nil {
		return nil
	}
	bound := timing.milestones.Load()
	if bound == nil {
		return nil
	}
	return &milestoneCapture{
		timing:    timing,
		watches:   bound.watches,
		threadID:  threadID,
		turnID:    turnID,
		cancelled: ctx != nil && ctx.Err() != nil,
	}
}

// capture validates the cutoff under the timing lock, claims the watch, and
// freezes the critical path through that cutoff.
func (c *milestoneCapture) capture(
	claim func() bool,
	pathAt func(*profileState, time.Time) *criticalpath.Path,
	source func() turnmilestones.MilestoneSourceID,
) (MilestoneObservation, bool) {
	if c == nil || c.timing == nil {
		return MilestoneObservation{}, false
	}
	c.timing.mu.Lock()
	state := &c.timing.profile
	cutoff := c.timing.milestoneCutoff()
	if state.startedAt.IsZero() || cutoff.Before(state.startedAt) {
		c.timing.mu.Unlock()
		return MilestoneObservation{}, false
	}
	elapsed := cutoff.Sub(state.startedAt)
	stale := state.completed != nil ||
		(!state.lastTransitionAt.IsZero() && cutoff.Before(state.lastTransitionAt)) ||
		(!state.lastMilestoneAt.IsZero() && cutoff.Before(state.lastMilestoneAt))
	if stale || c.cancelled || !claim() {
		c.timing.mu.Unlock()
		return MilestoneObservation{}, false
	}
	state.lastMilestoneAt = cutoff
	var path *criticalpath.Path
	if pathAt != nil {
		path = pathAt(state, cutoff)
	}
	report := state.criticalPathReportAt(path, cutoff)
	c.timing.mu.Unlock()
	return MilestoneObservation{
		ThreadID:     c.threadID,
		TurnID:       c.turnID,
		Source:       source(),
		Cutoff:       cutoff,
		Elapsed:      elapsed,
		CriticalPath: report,
	}, true
}

// ObserveDirectAppsToolStart claims the watch for the first direct, host-owned
// Apps call that matches the registration and delivers its critical-path
// snapshot (Rust #65560).
func (t *TimingState) ObserveDirectAppsToolStart(ctx context.Context, threadID string, turnID string, callID string, resourceURI string) {
	capture := newMilestoneCapture(t, threadID, turnID, ctx)
	if capture == nil {
		return
	}
	watch := capture.watches.DirectAppsToolStart()
	if watch == nil || !watch.Matches(resourceURI) {
		return
	}
	observation, ok := capture.capture(
		watch.TryClaim,
		func(state *profileState, cutoff time.Time) *criticalpath.Path {
			if state.path == nil || t.directTools == nil {
				return nil
			}
			guard := t.directTools.OwnerForTurn(callID, turnID)
			if guard == nil {
				return nil
			}
			return guard.SnapshotAt(cutoff)
		},
		func() turnmilestones.MilestoneSourceID {
			return turnmilestones.MilestoneSourceID{
				Kind:        turnmilestones.SourceDirectToolStart,
				CallID:      callID,
				ResourceURI: resourceURI,
			}
		},
	)
	if !ok {
		return
	}
	capture.watches.Deliver(observation)
}
