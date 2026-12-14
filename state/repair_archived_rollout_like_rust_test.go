package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"codex_go/rollout"
)

// Rust #68009: an archive interrupted after the file moved leaves the row pointing
// at the missing active rollout; the scan repairs it to the archived copy.
func TestRepairArchivedRolloutFinishesInterruptedArchiveLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := newBackfillTestRuntimeAt(t, home)
	active := writeBackfillRollout(t, home, "repair-archived", time.Date(2026, 7, 31, 3, 4, 5, 0, time.UTC), false)
	if err := runtime.ReconcileRollout(ctx, active, false); err != nil {
		t.Fatal(err)
	}
	archivedPath, err := rollout.Archive(active, home)
	if err != nil {
		t.Fatal(err)
	}
	selected, found, err := runtime.SelectedRolloutPath(ctx, "repair-archived")
	if err != nil || !found || selected != filepath.Clean(active) {
		t.Fatalf("selected path before repair = %q found=%v error=%v, want %q", selected, found, err, active)
	}

	repaired, err := runtime.RepairArchivedRollout(ctx, "repair-archived", selected, archivedPath)
	if err != nil || !repaired {
		t.Fatalf("RepairArchivedRollout() repaired=%v error=%v", repaired, err)
	}
	var path string
	var archived bool
	var archivedAt sql.NullInt64
	if err := runtime.StateDB().QueryRowContext(ctx, `SELECT rollout_path, archived, archived_at FROM threads WHERE id = ?`, "repair-archived").Scan(&path, &archived, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if path != filepath.Clean(archivedPath) || !archived || !archivedAt.Valid {
		t.Fatalf("repaired row = path:%q archived:%v archived_at:%v", path, archived, archivedAt)
	}

	// A second scan finds the row already selecting the archived copy.
	again, err := runtime.RepairArchivedRollout(ctx, "repair-archived", selected, archivedPath)
	if err != nil || again {
		t.Fatalf("second RepairArchivedRollout() repaired=%v error=%v", again, err)
	}
}

// A newer selection wins: the conditional update matches neither the old selected
// path nor an unarchived row.
func TestRepairArchivedRolloutKeepsNewerSelectionLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := newBackfillTestRuntimeAt(t, home)
	active := writeBackfillRollout(t, home, "repair-selection", time.Date(2026, 7, 31, 3, 4, 5, 0, time.UTC), false)
	if err := runtime.ReconcileRollout(ctx, active, false); err != nil {
		t.Fatal(err)
	}
	archivedPath, err := rollout.Archive(active, home)
	if err != nil {
		t.Fatal(err)
	}
	newer := filepath.Join(home, rollout.SessionsSubdir, "2026", "07", "31", "rollout-2026-07-31T03-04-05-repair-selection_revert.jsonl")
	if _, err := runtime.StateDB().ExecContext(ctx, `UPDATE threads SET rollout_path = ? WHERE id = ?`, newer, "repair-selection"); err != nil {
		t.Fatal(err)
	}

	repaired, err := runtime.RepairArchivedRollout(ctx, "repair-selection", active, archivedPath)
	if err != nil {
		t.Fatal(err)
	}
	if repaired {
		t.Fatal("repair overwrote a newer rollout selection")
	}
	selected, found, err := runtime.SelectedRolloutPath(ctx, "repair-selection")
	if err != nil || !found || selected != filepath.Clean(newer) {
		t.Fatalf("selected path after refused repair = %q found=%v error=%v, want %q", selected, found, err, newer)
	}
}

// Read-repair seeds missing rows but never reassigns an existing selection.
func TestReadRepairKeepsExistingRolloutSelectionLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := newBackfillTestRuntimeAt(t, home)
	active := writeBackfillRollout(t, home, "repair-guard", time.Date(2026, 7, 31, 3, 4, 5, 0, time.UTC), false)
	other := writeBackfillRollout(t, home, "repair-guard-other", time.Date(2026, 7, 31, 4, 5, 6, 0, time.UTC), false)
	if err := runtime.ReconcileRollout(ctx, active, false); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReadRepairRolloutPath(ctx, "repair-guard", other, false); err != nil {
		t.Fatal(err)
	}
	selected, found, err := runtime.SelectedRolloutPath(ctx, "repair-guard")
	if err != nil || !found || selected != filepath.Clean(active) {
		t.Fatalf("selected path after read-repair = %q found=%v error=%v, want %q", selected, found, err, active)
	}
}
