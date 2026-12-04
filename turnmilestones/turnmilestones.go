// Package turnmilestones carries one optional host watch per milestone source
// on a turn. The caller evaluates a predicate before taking its timing lock,
// claims the watch while freezing the snapshot, and delivers the owned
// observation after releasing the lock (Rust's `turn-milestones` crate).
package turnmilestones

import (
	"sync"
	"sync/atomic"
	"time"
)

// SourceKind identifies the milestone source that produced an observation.
type SourceKind string

const (
	// SourceAssistantText marks a published assistant message.
	SourceAssistantText SourceKind = "assistant_text"
	// SourceDirectToolStart marks a direct Apps tool call leaving for its peer.
	SourceDirectToolStart SourceKind = "direct_tool_start"
)

// AssistantTextCandidate is assistant text at publication, with its stream or
// finalized item identity (Rust `AssistantTextCandidate`). ResponseID is empty
// when the model response identity is not known yet.
type AssistantTextCandidate struct {
	Text       string
	ResponseID string
	ItemID     string
}

// MilestoneWatches declares at most one watch per milestone source. Predicates
// must be fast and side-effect free; concurrent candidates may both pass a
// predicate before one claims the watch.
type MilestoneWatches struct {
	AssistantText       func(AssistantTextCandidate) bool
	DirectAppsToolStart func(resourceURI string) bool
}

// MilestoneSourceID identifies the event that produced an observation
// (Rust `MilestoneSourceId`).
type MilestoneSourceID struct {
	Kind SourceKind
	// ResponseID and ItemID identify an assistant text source.
	ResponseID string
	ItemID     string
	// CallID and ResourceURI identify a direct Apps tool start source.
	CallID      string
	ResourceURI string
}

// MilestoneObservation is the timing through the source cutoff, owned
// independently of the running turn (Rust `MilestoneObservation`).
type MilestoneObservation[T any] struct {
	ThreadID string
	TurnID   string
	Source   MilestoneSourceID
	// Cutoff is monotonic within the process and marks the frozen snapshot.
	Cutoff       time.Time
	Elapsed      time.Duration
	CriticalPath T
}

// Watch pairs a configured predicate with its independent one-shot latch.
type Watch[P any] struct {
	matches func(P) bool
	pending atomic.Bool
}

func newWatch[P any](matches func(P) bool) *Watch[P] {
	watch := &Watch[P]{matches: matches}
	watch.pending.Store(true)
	return watch
}

// Pending reports whether the watch has not been claimed yet.
func (w *Watch[P]) Pending() bool {
	return w != nil && w.pending.Load()
}

// Matches evaluates the host predicate. A nil watch matches nothing.
func (w *Watch[P]) Matches(candidate P) bool {
	if w == nil || w.matches == nil {
		return false
	}
	return w.matches(candidate)
}

// TryClaim takes the latch. Callers hold their timing lock and have already
// validated the cutoff, so the latch only arbitrates ownership between
// concurrent candidates.
func (w *Watch[P]) TryClaim() bool {
	if w == nil {
		return false
	}
	return w.pending.CompareAndSwap(true, false)
}

// ActiveMilestoneWatches holds the watches and the observer owned by the turn
// that took the registration (Rust `ActiveMilestoneWatches`).
type ActiveMilestoneWatches[T any] struct {
	assistantText       *Watch[AssistantTextCandidate]
	directAppsToolStart *Watch[string]
	observer            func(MilestoneObservation[T])
}

// AssistantText returns the pending assistant-text watch, if any.
func (a *ActiveMilestoneWatches[T]) AssistantText() *Watch[AssistantTextCandidate] {
	if a == nil || !a.assistantText.Pending() {
		return nil
	}
	return a.assistantText
}

// DirectAppsToolStart returns the pending direct Apps tool start watch, if any.
func (a *ActiveMilestoneWatches[T]) DirectAppsToolStart() *Watch[string] {
	if a == nil || !a.directAppsToolStart.Pending() {
		return nil
	}
	return a.directAppsToolStart
}

// Deliver runs the host observer synchronously outside the timing locks. The
// observer should return promptly and queue any asynchronous work.
func (a *ActiveMilestoneWatches[T]) Deliver(observation MilestoneObservation[T]) {
	if a == nil || a.observer == nil {
		return
	}
	a.observer(observation)
}

// Registration attaches a fresh watch set to one opted-in turn. Only the first
// regular turn to take it uses its watches.
type Registration[T any] struct {
	mu      sync.Mutex
	watches *ActiveMilestoneWatches[T]
}

// NewRegistration builds a single-use registration for one turn's input.
func NewRegistration[T any](watches MilestoneWatches, observer func(MilestoneObservation[T])) *Registration[T] {
	active := &ActiveMilestoneWatches[T]{observer: observer}
	if watches.AssistantText != nil {
		active.assistantText = newWatch(watches.AssistantText)
	}
	if watches.DirectAppsToolStart != nil {
		active.directAppsToolStart = newWatch(watches.DirectAppsToolStart)
	}
	return &Registration[T]{watches: active}
}

// Take transfers this registration to at most one turn.
func (r *Registration[T]) Take() *ActiveMilestoneWatches[T] {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	watches := r.watches
	r.watches = nil
	return watches
}
