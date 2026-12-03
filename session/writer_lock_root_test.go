package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Rust's WriterLockCoordinator::new(codex_home) keeps locks in
// <codex_home>/thread-writer-locks, beside the sessions directory.
func TestWriterLockCoordinatorUsesCodexHomeLikeRust(t *testing.T) {
	home := t.TempDir()
	coordinator := newWriterLockCoordinator(filepath.Join(home, "sessions"))
	want := filepath.Join(home, writerLockDir)
	if coordinator.directory != want {
		t.Fatalf("lock directory = %q, want %q", coordinator.directory, want)
	}
}

// Custom store roots keep the historical layout so isolated stores (including
// tests) do not share one lock namespace through the parent directory.
func TestWriterLockCoordinatorKeepsCustomStoreRoot(t *testing.T) {
	root := t.TempDir()
	coordinator := newWriterLockCoordinator(root)
	want := filepath.Join(root, writerLockDir)
	if coordinator.directory != want {
		t.Fatalf("lock directory = %q, want %q", coordinator.directory, want)
	}
}

// Stores are opened on <codex_home>/sessions, so ownership files must land in
// <codex_home>/thread-writer-locks, the path Rust's
// WriterLockCoordinator::new(codex_home) uses. Keeping the old location leaves
// the two implementations with disjoint lock namespaces for the same home.
func TestStoreWriterLockFilesLiveInCodexHomeLikeRust(t *testing.T) {
	home := t.TempDir()
	store := NewStore(filepath.Join(home, "sessions"))
	threadID := ThreadID("thread-home-lock")

	lock, err := store.AcquireWriter(threadID)
	if err != nil {
		t.Fatalf("AcquireWriter() error = %v", err)
	}
	owned := filepath.Join(home, writerLockDir, string(threadID)+".lock")
	if _, err := os.Stat(owned); err != nil {
		t.Fatalf("writer lock file %q: %v", owned, err)
	}
	legacy := filepath.Join(home, "sessions", writerLockDir)
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy lock directory stat error = %v, want not exist", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(owned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released lock file stat error = %v, want not exist", err)
	}
}
