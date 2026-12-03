package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Rust removes orphaned lock files on the first acquire
// (WriterLockCoordinator::remove_stale_thread_locks): a lock file left behind by
// a process that died without releasing must not survive, while a file a live
// writer still holds must be left alone and the sweep runs only once.
func TestWriterLockSweepsStaleFilesLikeRust(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, writerLockDir)

	live := NewStore(root)
	held, err := live.AcquireWriter("thread-live")
	if err != nil {
		t.Fatalf("AcquireWriter(thread-live) error = %v", err)
	}
	defer func() { _ = held.Close() }()

	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	stale := filepath.Join(directory, "thread-crashed.lock")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(stale): %v", err)
	}

	store := NewStore(root)
	lock, err := store.AcquireWriter("thread-next")
	if err != nil {
		t.Fatalf("AcquireWriter(thread-next) error = %v", err)
	}
	defer func() { _ = lock.Close() }()

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lock stat error = %v, want not exist", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "thread-live.lock")); err != nil {
		t.Fatalf("live writer lock was swept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, writerLockCoordinationFile)); err != nil {
		t.Fatalf("coordination lock was swept: %v", err)
	}

	// The sweep runs at most once per coordinator, so a file that appears later
	// is left for the next process instead of being deleted under a live writer.
	later := filepath.Join(directory, "thread-later.lock")
	if err := os.WriteFile(later, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(later): %v", err)
	}
	second, err := store.AcquireWriter("thread-second")
	if err != nil {
		t.Fatalf("AcquireWriter(thread-second) error = %v", err)
	}
	defer func() { _ = second.Close() }()
	if _, err := os.Stat(later); err != nil {
		t.Fatalf("sweep ran twice, later file removed: %v", err)
	}
}
