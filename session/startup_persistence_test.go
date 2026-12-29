package session

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Rust #70552: cancelling both a waiter and startup must leave the pending
// writer acquisition owned by StartupPersistence. Cleanup then waits for the
// acquisition to finish before discarding the acquired writer exactly once.
func TestStartupPersistenceCancelledWaiterKeepsPendingWriterForCleanup(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root)
	record := &Record{
		ID:        "thread-startup-handoff",
		CreatedAt: time.Now().UTC(),
		Metadata:  Metadata{HistoryMode: "paginated"},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	persistence := NewStartupPersistence()
	release := make(chan struct{})
	openStarted := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	acquireDone := make(chan error, 1)
	go func() {
		acquireDone <- persistence.Acquire(ctx, func() (*LiveThreadInitGuard, error) {
			close(openStarted)
			<-release
			return OpenLiveThread(store, record, true)
		})
	}()
	<-openStarted
	// The acquisition is pending and the waiter is cancelled; the guard remains
	// owned by startup because the acquisition itself was not cancelled.
	cancel()
	if err := <-acquireDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire() after cancel error = %v, want context.Canceled", err)
	}

	discardDone := make(chan error, 1)
	go func() { discardDone <- persistence.Discard() }()
	select {
	case err := <-discardDone:
		t.Fatalf("Discard() returned %v before the pending acquisition finished", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-discardDone:
		if err != nil {
			t.Fatalf("Discard() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Discard() did not finish after the pending acquisition completed")
	}

	writer, err := NewStore(root).AcquireWriter(record.ID)
	if err != nil {
		t.Fatalf("AcquireWriter() after cleanup error = %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close() error = %v", err)
	}
	if err := persistence.Discard(); err != nil {
		t.Fatalf("second Discard() error = %v", err)
	}
}

func TestStartupPersistenceCancelledTakeLeavesGuardAvailable(t *testing.T) {
	persistence := NewStartupPersistence()
	release := make(chan struct{})
	openStarted := make(chan struct{})
	acquireDone := make(chan error, 1)
	go func() {
		acquireDone <- persistence.Acquire(context.Background(), func() (*LiveThreadInitGuard, error) {
			close(openStarted)
			<-release
			return &LiveThreadInitGuard{}, nil
		})
	}()
	<-openStarted

	waitCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := persistence.Take(waitCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Take(cancelled) error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-acquireDone; err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	guard, err := persistence.Take(context.Background())
	if err != nil || guard == nil {
		t.Fatalf("Take() after cancelled waiter = %#v, %v", guard, err)
	}
	if err := guard.Discard(); err != nil {
		t.Fatalf("guard.Discard() error = %v", err)
	}
}

func TestStartupPersistenceWithoutAcquireReturnsDefaultGuard(t *testing.T) {
	persistence := NewStartupPersistence()
	// Ephemeral startup has no receiver: cleanup receives Rust's default guard.
	guard, err := persistence.Take(context.Background())
	if err != nil || guard == nil || guard.LiveThread() != nil {
		t.Fatalf("Take() before Acquire = %#v, %v", guard, err)
	}
	if err := persistence.Discard(); err != nil {
		t.Fatalf("Discard() error = %v", err)
	}
}

func TestStartupPersistenceTakeAfterDiscardReturnsEmptyGuard(t *testing.T) {
	persistence := NewStartupPersistence()
	if err := persistence.Acquire(context.Background(), func() (*LiveThreadInitGuard, error) {
		return &LiveThreadInitGuard{}, nil
	}); err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	if err := persistence.Discard(); err != nil {
		t.Fatalf("Discard() error = %v", err)
	}
	guard, err := persistence.Take(context.Background())
	if err != nil || guard == nil || guard.LiveThread() != nil {
		t.Fatalf("Take() after Discard = %#v, %v; want empty guard", guard, err)
	}
}
