package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"codex_go/rollout"
)

func (r *StateRuntime) MarkThreadArchived(ctx context.Context, threadID, rolloutPath string, archivedAt time.Time) error {
	if archivedAt.IsZero() {
		archivedAt = time.Now().UTC()
	}
	return r.updateThreadArchiveState(ctx, threadID, rolloutPath, true, archivedAt.Unix())
}

func (r *StateRuntime) FindRolloutPathByID(ctx context.Context, threadID string, archivedOnly *bool) (string, bool, error) {
	if r == nil || r.stateDB == nil {
		return "", false, errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	query := `SELECT rollout_path FROM threads WHERE id = ?`
	args := []any{threadID}
	if archivedOnly != nil {
		query += ` AND archived = ?`
		args = append(args, *archivedOnly)
	}
	var path string
	err := r.stateDB.QueryRowContext(ctx, query, args...).Scan(&path)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find rollout path for thread %s: %w", threadID, err)
	}
	return filepath.Clean(path), true, nil
}

// SelectedRolloutPath returns the rollout path a thread's state row selects and
// reports whether such a row exists.
func (r *StateRuntime) SelectedRolloutPath(ctx context.Context, threadID string) (string, bool, error) {
	if r == nil || r.stateDB == nil {
		return "", false, errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var path string
	err := r.stateDB.QueryRowContext(ctx, `SELECT rollout_path FROM threads WHERE id = ?`, threadID).Scan(&path)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("selected rollout path for thread %s: %w", threadID, err)
	}
	return filepath.Clean(path), true, nil
}

// ReplaceRolloutPathIfCurrent atomically switches a thread's selected rollout
// path only while SQLite still names expectedPath, mirroring Rust
// StateRuntime::replace_rollout_path_if_current. Logical thread metadata stays
// attached to the stable thread id.
func (r *StateRuntime) ReplaceRolloutPathIfCurrent(ctx context.Context, threadID, expectedPath, replacementPath string) (bool, error) {
	if r == nil || r.stateDB == nil {
		return false, errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	expectedPath = filepath.Clean(strings.TrimSpace(expectedPath))
	replacementPath = filepath.Clean(strings.TrimSpace(replacementPath))
	if threadID == "" || expectedPath == "." || replacementPath == "." {
		return false, errors.New("thread id and rollout paths are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := ExecWrite(ctx, r.stateDB, `
UPDATE threads
SET rollout_path = ?
WHERE id = ? AND rollout_path = ?`, replacementPath, threadID, expectedPath)
	if err != nil {
		return false, fmt.Errorf("replace rollout path for %s: %w", threadID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// RepairArchivedRollout finishes an archive interrupted after the rollout file
// moved: the row still selects the missing active path, so point it at the
// archived copy without overwriting a newer selection or chat metadata
// (Rust #68009 repair_archived_rollout).
func (r *StateRuntime) RepairArchivedRollout(ctx context.Context, threadID, selectedPath, archivedPath string) (bool, error) {
	if r == nil || r.stateDB == nil {
		return false, errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	selectedPath = filepath.Clean(strings.TrimSpace(selectedPath))
	archivedPath = filepath.Clean(strings.TrimSpace(archivedPath))
	if threadID == "" || selectedPath == "." || archivedPath == "." {
		return false, errors.New("thread id and rollout paths are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := ExecWrite(ctx, r.stateDB, `
UPDATE threads
SET rollout_path = ?, archived = 1, archived_at = updated_at
WHERE id = ? AND rollout_path = ? AND archived = 0`, archivedPath, threadID, selectedPath)
	if err != nil {
		return false, fmt.Errorf("repair archived rollout %s: %w", threadID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// ReadRepairRolloutPath updates only SQLite-owned lookup fields when a row
// exists, and rebuilds the row from JSONL only when it is absent.
func (r *StateRuntime) ReadRepairRolloutPath(ctx context.Context, threadID, rolloutPath string, archived bool) error {
	if r == nil || r.stateDB == nil {
		return errors.New("state runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	sourcePath := filepath.Clean(strings.TrimSpace(rolloutPath))
	canonicalPath := filepath.Clean(strings.TrimSpace(rollout.PlainRolloutPath(sourcePath)))
	if threadID == "" || sourcePath == "." || sourcePath == "" || canonicalPath == "." || canonicalPath == "" {
		return errors.New("thread id and rollout path are required")
	}
	selected, found, err := r.SelectedRolloutPath(ctx, threadID)
	if err != nil {
		return err
	}
	if found && selected != canonicalPath {
		// SQLite's selection is authoritative: a scan can see several immutable
		// rollouts for one thread after thread/revert (Rust #68009).
		return nil
	}
	result, err := ExecWrite(ctx, r.stateDB, `
UPDATE threads
SET rollout_path = ?,
    archived = ?,
    archived_at = CASE
        WHEN ? AND archived_at IS NULL THEN updated_at
        WHEN NOT ? THEN NULL
        ELSE archived_at
    END
WHERE id = ?`, canonicalPath, archived, archived, archived, threadID)
	if err != nil {
		return fmt.Errorf("read-repair thread %s: %w", threadID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows > 0 {
		return nil
	}
	return r.ReconcileRollout(ctx, sourcePath, archived)
}

func (r *StateRuntime) MarkThreadUnarchived(ctx context.Context, threadID, rolloutPath string) error {
	return r.updateThreadArchiveState(ctx, threadID, rolloutPath, false, nil)
}

func (r *StateRuntime) updateThreadArchiveState(ctx context.Context, threadID, rolloutPath string, archived bool, archivedAt any) error {
	if r == nil || r.stateDB == nil {
		return errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	rolloutPath = strings.TrimSpace(rolloutPath)
	if threadID == "" || rolloutPath == "" {
		return errors.New("thread id and rollout path are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	updatedAt := time.Now().UTC()
	if info, err := os.Stat(rolloutPath); err == nil {
		updatedAt = info.ModTime().UTC()
	}
	updatedMillis := r.allocateThreadTimestamp(&r.threadUpdatedAt, updatedAt.UnixMilli())
	_, err := ExecWrite(ctx, r.stateDB, `
UPDATE threads
SET rollout_path = ?, archived = ?, archived_at = ?, updated_at = ?, updated_at_ms = ?
WHERE id = ?`, rolloutPath, archived, archivedAt, updatedAt.Unix(), updatedMillis, threadID)
	if err != nil {
		return fmt.Errorf("update thread archive state %s: %w", threadID, err)
	}
	return nil
}

// DeleteThreadHistory removes the rebuildable history projection without
// creating the lazy database solely for deletion.
func (r *StateRuntime) DeleteThreadHistory(ctx context.Context, threadID string) error {
	if r == nil {
		return errors.New("state runtime is nil")
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return errors.New("thread id is required")
	}
	if _, err := os.Stat(r.sqlite.ThreadHistoryDBPath()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat thread history database: %w", err)
	}
	db, err := r.ThreadHistoryDB(ctx)
	if err != nil {
		return err
	}
	if err := deleteThreadHistoryRows(ctx, db, threadID); err != nil {
		return err
	}
	// Rust #66364 notifies the committed-history subscriber after the delete
	// commits, so a derived cache drops the thread it can no longer verify.
	r.publishTurnDeletion(threadID)
	return nil
}

// EnsureThreadHistoryDB opens an existing history database without changing it.
// Deletion checks this before removing rollout files, so a database that cannot
// be opened leaves the canonical history in place (Rust #63456
// `history_db_for_delete`).
func (r *StateRuntime) EnsureThreadHistoryDB(ctx context.Context) error {
	if r == nil {
		return errors.New("state runtime is nil")
	}
	if _, err := os.Stat(r.sqlite.ThreadHistoryDBPath()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat thread history database: %w", err)
	}
	_, err := r.ThreadHistoryDB(ctx)
	return err
}

func deleteThreadHistoryRows(ctx context.Context, db *sql.DB, threadID string) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Writer admission retries a busy slot before any read snapshot is taken
	// (Rust #54369 `7ae8319917`).
	conn, err := BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin thread history delete: %w", err)
	}
	defer conn.Close()
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()
	// thread_realtime_items has no foreign-key cascade and must be cleared
	// explicitly; deletion otherwise leaves rebuildable rows for the physical
	// rollout id behind (Rust thread_history::delete_thread deletes all four
	// tables).
	for _, table := range []string{"thread_items", "thread_realtime_items", "thread_turns", "thread_history_projection_state"} {
		if _, err = conn.ExecContext(ctx, `DELETE FROM `+table+` WHERE thread_id = ?`, threadID); err != nil {
			return fmt.Errorf("delete %s for thread %s: %w", table, threadID, err)
		}
	}
	if _, err = conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit thread history delete: %w", err)
	}
	return nil
}

// DeleteThreadsStrict mirrors Rust cleanup ordering: auxiliary databases are
// cleaned first, then spawn edges and primary thread rows are deleted last.
func (r *StateRuntime) DeleteThreadsStrict(ctx context.Context, threadIDs []string) (int64, error) {
	if r == nil || r.stateDB == nil {
		return 0, errors.New("state runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Rust #60466: deletion is rejected before any destructive cleanup while
	// the diagnostic logs database is unavailable, so the saved conversation
	// is never removed by a partial delete.
	if err := r.requireLogsDB(); err != nil {
		return 0, fmt.Errorf("delete threads: %w", err)
	}
	ids := compactThreadIDs(threadIDs)
	for _, threadID := range ids {
		if _, err := ExecWrite(ctx, r.logsDB, `DELETE FROM logs WHERE thread_id = ?`, threadID); err != nil {
			return 0, fmt.Errorf("delete logs for thread %s: %w", threadID, err)
		}
		if err := r.DeleteVersionedThreadMemory(ctx, threadID); err != nil {
			return 0, err
		}
		if _, err := ExecWrite(ctx, r.goalsDB, `DELETE FROM thread_goals WHERE thread_id = ?`, threadID); err != nil {
			return 0, fmt.Errorf("delete goal for thread %s: %w", threadID, err)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := BeginImmediateTx(ctx, r.stateDB)
	if err != nil {
		return 0, fmt.Errorf("begin thread state delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, threadID := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_dynamic_tools WHERE thread_id = ?`, threadID); err != nil {
			return 0, fmt.Errorf("delete dynamic tools for thread %s: %w", threadID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_read_receipts WHERE thread_id = ?`, threadID); err != nil {
			return 0, fmt.Errorf("delete read receipt for thread %s: %w", threadID, err)
		}
		// Rust #61339 removes a session's model-facing aliases in the same
		// delete transaction as the rest of its state.
		if err := deleteSessionModelIDs(ctx, tx, threadID); err != nil {
			return 0, err
		}
	}
	for _, threadID := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_spawn_edges WHERE parent_thread_id = ? OR child_thread_id = ?`, threadID, threadID); err != nil {
			return 0, fmt.Errorf("delete spawn edges for thread %s: %w", threadID, err)
		}
	}
	var deleted int64
	for _, threadID := range ids {
		result, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE id = ?`, threadID)
		if err != nil {
			return 0, fmt.Errorf("delete thread %s: %w", threadID, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		deleted += rows
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit thread state delete: %w", err)
	}
	return deleted, nil
}

func (r *StateRuntime) deleteThreadMemory(ctx context.Context, threadID string) error {
	tx, err := BeginImmediateTx(ctx, r.memoriesDB)
	if err != nil {
		return fmt.Errorf("begin memory delete for thread %s: %w", threadID, err)
	}
	defer func() { _ = tx.Rollback() }()
	var selected int
	err = tx.QueryRowContext(ctx, `SELECT selected_for_phase2 FROM stage1_outputs WHERE thread_id = ?`, threadID).Scan(&selected)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read memory output for thread %s: %w", threadID, err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM stage1_outputs WHERE thread_id = ?`, threadID)
	if err != nil {
		return fmt.Errorf("delete memory output for thread %s: %w", threadID, err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE kind = 'memory_stage1' AND job_key = ?`, threadID); err != nil {
		return fmt.Errorf("delete memory job for thread %s: %w", threadID, err)
	}
	if deleted > 0 && selected != 0 {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `
INSERT INTO jobs (
    kind, job_key, status, worker_id, ownership_token, started_at, finished_at,
    lease_until, retry_at, retry_remaining, last_error, input_watermark, last_success_watermark
) VALUES ('memory_consolidate_global', 'global', 'pending', NULL, NULL, NULL, NULL, NULL, NULL, 3, NULL, ?, 0)
ON CONFLICT(kind, job_key) DO UPDATE SET
    status = CASE WHEN jobs.status = 'running' THEN 'running' ELSE 'pending' END,
    retry_at = CASE WHEN jobs.status = 'running' THEN jobs.retry_at ELSE NULL END,
    retry_remaining = max(jobs.retry_remaining, excluded.retry_remaining),
    input_watermark = CASE
        WHEN excluded.input_watermark > COALESCE(jobs.input_watermark, 0)
            THEN excluded.input_watermark
        ELSE COALESCE(jobs.input_watermark, 0) + 1
    END`, now); err != nil {
			return fmt.Errorf("enqueue memory consolidation after deleting thread %s: %w", threadID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory delete for thread %s: %w", threadID, err)
	}
	return nil
}

func compactThreadIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
