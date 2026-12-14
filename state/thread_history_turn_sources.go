package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Ordered, committed projections without rereading item bodies (Rust #66364
// `thread-store/src/local/thread_history/turn_sources.rs`). A single subscriber
// observes each committed history batch, plus thread deletions, so a derived
// cache can be filled from the writer's own ordering instead of rescanning the
// rollout.

// ThreadHistoryTurnChange is one projected turn fact inside a committed batch
// (Rust `ThreadHistoryTurnMetadata`).
type ThreadHistoryTurnChange = threadHistoryTurnChange

// ThreadHistoryItemChange is one projected item fact inside a committed batch
// (Rust `ThreadHistoryItemChange`).
type ThreadHistoryItemChange = threadHistoryItemChange

// TurnChangeOrdinal is the change set that one rollout ordinal committed.
type TurnChangeOrdinal struct {
	Ordinal uint64
	Turns   []ThreadHistoryTurnChange
	Items   []ThreadHistoryItemChange
}

// TurnChange reports one committed history change. `Deleted` carries a thread
// deletion instead of a batch, exactly like Rust's `TurnChange` enum.
type TurnChange struct {
	Rollout         string
	Deleted         bool
	StartByteOffset uint64
	EndByteOffset   uint64
	Changes         []TurnChangeOrdinal
}

// SubscribeTurnChanges installs the single history subscriber and reports
// whether it was installed. Like Rust's `OnceLock::set`, a second subscriber is
// rejected instead of silently replacing the first, so a duplicate can never
// hide missing history. The callback runs in writer order after the commit and
// must never block.
func (r *StateRuntime) SubscribeTurnChanges(send func(TurnChange)) bool {
	if r == nil || send == nil {
		return false
	}
	r.turnChangeMu.Lock()
	defer r.turnChangeMu.Unlock()
	if r.turnChangeSend != nil {
		return false
	}
	r.turnChangeSend = send
	return true
}

// AddCloseHook registers work that must run before this runtime closes its
// databases. A derived cache uses it to release its own database with the
// history it observes.
func (r *StateRuntime) AddCloseHook(hook func() error) {
	if r == nil || hook == nil {
		return
	}
	r.closeHooksMu.Lock()
	defer r.closeHooksMu.Unlock()
	r.closeHooks = append(r.closeHooks, hook)
}

// takeCloseHooks hands the registered hooks to Close exactly once.
func (r *StateRuntime) takeCloseHooks() []func() error {
	r.closeHooksMu.Lock()
	defer r.closeHooksMu.Unlock()
	hooks := r.closeHooks
	r.closeHooks = nil
	return hooks
}

// turnChangeSinkFor returns the notified sink for one thread's batch, or nil
// when nothing observes this store, the batch has no rollout to index, or a
// previous batch already broke the thread's continuity (Rust's
// `turn_change_notifications_stopped`).
func (r *StateRuntime) turnChangeSinkFor(threadID string, rolloutPath string) *turnChangeSink {
	if r == nil || strings.TrimSpace(rolloutPath) == "" {
		return nil
	}
	r.turnChangeMu.Lock()
	defer r.turnChangeMu.Unlock()
	if r.turnChangeSend == nil || r.turnChangeStopped[threadID] {
		return nil
	}
	return &turnChangeSink{runtime: r, rollout: threadID}
}

// turnChangeSink is the per-batch handle that publishes a committed change or
// records that this thread can no longer be published.
type turnChangeSink struct {
	runtime *StateRuntime
	rollout string
}

func (s *turnChangeSink) publish(change TurnChange) {
	if s == nil || s.runtime == nil {
		return
	}
	s.runtime.turnChangeMu.Lock()
	send := s.runtime.turnChangeSend
	s.runtime.turnChangeMu.Unlock()
	if send != nil {
		send(change)
	}
}

// stop records that a later batch for this thread must not be published: a
// skipped line may belong to a later turn, so a subscriber could otherwise
// mistake a partial turn for a complete one.
func (s *turnChangeSink) stop() {
	if s == nil || s.runtime == nil {
		return
	}
	s.runtime.turnChangeMu.Lock()
	defer s.runtime.turnChangeMu.Unlock()
	if s.runtime.turnChangeStopped == nil {
		s.runtime.turnChangeStopped = map[string]bool{}
	}
	s.runtime.turnChangeStopped[s.rollout] = true
}

// publishTurnDeletion reports a deleted thread to the subscriber, if any.
func (r *StateRuntime) publishTurnDeletion(threadID string) {
	if r == nil {
		return
	}
	r.turnChangeMu.Lock()
	send := r.turnChangeSend
	r.turnChangeMu.Unlock()
	if send != nil {
		send(TurnChange{Rollout: threadID, Deleted: true})
	}
}

// ErrCompletedTurnMetadataUnavailable reports a runtime without a history
// database.
var ErrCompletedTurnMetadataUnavailable = errors.New("thread history database is unavailable")

// CompletedTurnMetadata re-reads the turn's boundaries from indexed history
// before its metadata may be published. Matching the original start is
// deliberate: the indexed item checks reject pre-start items and replacements
// (fewer stored rows than observed completions) without reading item bodies.
// The returned rollout-end ordinal and final agent item ordinal are only
// meaningful when found is true.
func (r *StateRuntime) CompletedTurnMetadata(ctx context.Context, rollout string, turnID string, start int64, end int64, count int64, promptID *string) (int64, *int64, bool, error) {
	if r == nil {
		return 0, nil, false, errors.New("state runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	db, err := r.ThreadHistoryDB(ctx)
	if err != nil {
		return 0, nil, false, fmt.Errorf("completed turn metadata: %w", ErrCompletedTurnMetadataUnavailable)
	}
	var rolloutEnd int64
	var finalAgentOrdinal sql.NullInt64
	err = db.QueryRowContext(ctx, `
SELECT t.rollout_end_ordinal, f.rollout_ordinal
FROM thread_turns t
LEFT JOIN thread_items f
       ON f.thread_id = t.thread_id AND f.turn_id = t.turn_id
      AND f.item_id = t.final_agent_item_id AND f.item_type = 'agentMessage'
WHERE t.thread_id = ? AND t.turn_id = ? AND t.status = 'completed'
  AND t.rollout_ordinal = ? AND t.rollout_end_ordinal = ?
  AND t.first_user_item_id IS ?
  AND NOT EXISTS (SELECT 1 FROM thread_items WHERE thread_id = t.thread_id AND turn_id = t.turn_id AND rollout_ordinal < ?)
  AND (SELECT count(*) FROM thread_items WHERE thread_id = t.thread_id AND turn_id = t.turn_id AND rollout_ordinal < ?) = ?`,
		rollout, turnID, start, end, promptID, start, end, count).Scan(&rolloutEnd, &finalAgentOrdinal)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, fmt.Errorf("completed turn metadata: %w", err)
	}
	if !finalAgentOrdinal.Valid {
		return rolloutEnd, nil, true, nil
	}
	ordinal := finalAgentOrdinal.Int64
	return rolloutEnd, &ordinal, true, nil
}
