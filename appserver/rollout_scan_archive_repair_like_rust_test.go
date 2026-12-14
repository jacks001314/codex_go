package appserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/state"
)

// Rust #68009: a rollout scan that only sees the archived copy finishes the
// interrupted archive instead of leaving the row pointing at a missing file.
func TestRolloutScanRepairsInterruptedThreadArchiveLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := session.NewStore(home)
	router := NewRouter(store)
	sqliteConfig, err := state.NewSqliteConfig(home)
	if err != nil {
		t.Fatalf("NewSqliteConfig() error = %v", err)
	}
	runtime, _, err := initStateRuntimeWithFreshStartOnCorruption(ctx, sqliteConfig, "openai")
	if err != nil {
		t.Fatalf("initStateRuntimeWithFreshStartOnCorruption() error = %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	router.SetStateRuntime(runtime)

	active := filepath.Join(home, rollout.SessionsSubdir, "2026", "07", "31", "rollout-2026-07-31T03-04-05-scan-repair.jsonl")
	writeRolloutCompressTestRollout(t, active, "scan-repair")
	if err := runtime.ReconcileRollout(ctx, active, false); err != nil {
		t.Fatalf("ReconcileRollout() error = %v", err)
	}
	archivedPath, err := rollout.Archive(active, home)
	if err != nil {
		t.Fatalf("rollout.Archive() error = %v", err)
	}

	router.repairStateThreadListing(false)

	selected, found, err := runtime.SelectedRolloutPath(ctx, "scan-repair")
	if err != nil || !found {
		t.Fatalf("SelectedRolloutPath() found=%v error=%v", found, err)
	}
	if selected != filepath.Clean(archivedPath) {
		t.Fatalf("selected path after scan = %q, want the archived copy %q", selected, archivedPath)
	}
	var archived bool
	if err := runtime.StateDB().QueryRowContext(ctx, `SELECT archived FROM threads WHERE id = ?`, "scan-repair").Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if !archived {
		t.Fatal("repaired thread is not marked archived")
	}
}

// A selected rollout that is still present is never replaced by an archived copy.
func TestRolloutScanKeepsPresentActiveRolloutLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := session.NewStore(home)
	router := NewRouter(store)
	sqliteConfig, err := state.NewSqliteConfig(home)
	if err != nil {
		t.Fatalf("NewSqliteConfig() error = %v", err)
	}
	runtime, _, err := initStateRuntimeWithFreshStartOnCorruption(ctx, sqliteConfig, "openai")
	if err != nil {
		t.Fatalf("initStateRuntimeWithFreshStartOnCorruption() error = %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	router.SetStateRuntime(runtime)

	active := filepath.Join(home, rollout.SessionsSubdir, "2026", "07", "31", "rollout-2026-07-31T03-04-05-scan-present.jsonl")
	writeRolloutCompressTestRollout(t, active, "scan-present")
	if err := runtime.ReconcileRollout(ctx, active, false); err != nil {
		t.Fatalf("ReconcileRollout() error = %v", err)
	}
	archivedCopy := filepath.Join(home, rollout.ArchivedSessionsSubdir, filepath.Base(active))
	if err := os.MkdirAll(filepath.Dir(archivedCopy), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRolloutCompressTestRollout(t, archivedCopy, "scan-present")

	router.repairStateThreadListing(false)

	selected, found, err := runtime.SelectedRolloutPath(ctx, "scan-present")
	if err != nil || !found || selected != filepath.Clean(active) {
		t.Fatalf("selected path after scan = %q found=%v error=%v, want %q", selected, found, err, active)
	}
}
