package app

import (
	"errors"
	"testing"
	"time"
)

// Rust #65340 keeps two regression tests over the retained-conversation
// containers. Go has no per-thread live channel: ThreadEventStore is itself
// the bounded replay buffer, so there is no sender that can block and overflow
// evicts the oldest event rather than queueing it. This pins that substitute
// for codex-rs/tui/src/app/tests/buffered_replay.rs
// enqueue_thread_event_does_not_block_when_channel_full.
func TestThreadEventNotificationEnqueueNeverBlocksAndKeepsNewestLikeRust(t *testing.T) {
	store := NewThreadEventStore(1)
	first := ServerEvent{Name: ServerNotificationThreadClosed, ThreadID: "thread-1"}
	second := ServerEvent{Name: ServerNotificationWarning}

	if err := enqueueWithinDeadline(func() { store.EnqueueNotification(first) }); err != nil {
		t.Fatalf("first enqueue did not return: %v", err)
	}
	if err := enqueueWithinDeadline(func() { store.EnqueueNotification(second) }); err != nil {
		t.Fatalf("enqueue against a full buffer blocked: %v", err)
	}

	if len(store.Buffer) != 1 {
		t.Fatalf("buffer len = %d, want the capacity bound 1", len(store.Buffer))
	}
	events := store.Snapshot().Events
	if len(events) != 1 || events[0].Notification == nil || events[0].Notification.Name != ServerNotificationWarning {
		t.Fatalf("snapshot events = %#v, want only the newest notification", events)
	}
}

func enqueueWithinDeadline(enqueue func()) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		enqueue()
	}()
	select {
	case <-done:
		return nil
	case <-time.After(2 * time.Second):
		return errors.New("enqueue blocked")
	}
}
