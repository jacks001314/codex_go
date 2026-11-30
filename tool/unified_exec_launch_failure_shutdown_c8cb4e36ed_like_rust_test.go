package tool

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestUnifiedExecManagerDrainsAndClosesLaunchFailureWritesLikeRust pins Rust
// c8cb4e36ed: Close waits for every admitted process-creation failure
// publication, then prevents later failed launches from publishing events.
func TestUnifiedExecManagerDrainsAndClosesLaunchFailureWritesLikeRust(t *testing.T) {
	manager := NewUnifiedExecManager()
	missingCWD := filepath.Join(t.TempDir(), "missing-work-directory")
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releasePublication := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releasePublication)

	execDone := make(chan error, 1)
	go func() {
		_, err := manager.Exec(context.Background(), &ShellRequest{
			Command: []string{os.Args[0]},
			CWD:     missingCWD,
			UnifiedExecEventSink: func(event UnifiedExecEvent) {
				if event.Kind == UnifiedExecEventBegin {
					close(entered)
					<-release
				}
			},
		}, "launch-failure-before-close")
		execDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for launch failure publication")
	}

	const closeCalls = 2
	closeDone := make(chan error, closeCalls)
	for range closeCalls {
		go func() { closeDone <- manager.Close() }()
	}
	select {
	case err := <-closeDone:
		t.Fatalf("concurrent Close() returned before launch failure publication drained: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releasePublication()
	for range closeCalls {
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent Close() did not finish after launch failure publication drained")
		}
	}
	select {
	case err := <-execDone:
		if err == nil {
			t.Fatal("failed launch returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failed launch did not return after publication drained")
	}

	postCloseEvents := 0
	if _, err := manager.Exec(context.Background(), &ShellRequest{
		Command: []string{os.Args[0]},
		CWD:     missingCWD,
		UnifiedExecEventSink: func(UnifiedExecEvent) {
			postCloseEvents++
		},
	}, "launch-failure-after-close"); err == nil {
		t.Fatal("post-close failed launch returned nil error")
	}
	if postCloseEvents != 0 {
		t.Fatalf("post-close launch failure events = %d, want 0", postCloseEvents)
	}
}
