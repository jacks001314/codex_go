package state

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"codex_go/rollout"
)

// Rust #66798 (0f2f1d2c84) adds an opaque `itemsRevision` so a client can tell
// whether item pages it fetched before resuming are still current. The head read
// resolves the newest turn and item cursors independently and only reports the
// revision while the projection checkpoint still matches the offset the revision
// was recorded at, which is exactly what an older writer advancing the checkpoint
// alone breaks.
func TestReadThreadHistoryHeadTracksCursorsAndRevisionLikeRust(t *testing.T) {
	ctx := context.Background()
	home, runtime := newItemsRevisionRuntime(t)

	emptyPath := writePaginatedHistoryFixture(t, home, "revision-empty", nil, nil)
	if err := runtime.ReconcileRollout(ctx, emptyPath, false); err != nil {
		t.Fatal(err)
	}
	empty := requireHistoryHead(t, runtime, "revision-empty")
	if empty.TurnsBackwardsCursor != nil || empty.ItemsBackwardsCursor != nil || empty.ItemsRevision != nil {
		t.Fatalf("empty thread head = %#v, want no cursors and no revision", empty)
	}

	turnsOnlyPath := writePaginatedHistoryFixture(t, home, "revision-turns-only", nil, []historyFixtureTurn{
		{ID: "turn-1"},
	})
	if err := runtime.ReconcileRollout(ctx, turnsOnlyPath, false); err != nil {
		t.Fatal(err)
	}
	// Rust's turns page carries the revision whenever its first segment supplies a
	// turn, even when the thread has no items yet, so only the item cursor stays
	// empty here. `requireHistoryHead` compares the revision against the
	// descending `notLoaded` page, which is Rust's `assert_history_head_matches_pages`.
	turnsOnly := requireHistoryHead(t, runtime, "revision-turns-only")
	if turnsOnly.TurnsBackwardsCursor == nil {
		t.Fatalf("turns-only head = %#v, want a turns cursor", turnsOnly)
	}
	if turnsOnly.ItemsBackwardsCursor != nil {
		t.Fatalf("turns-only head = %#v, want no item cursor", turnsOnly)
	}

	path := writePaginatedHistoryFixture(t, home, "revision-full", nil, []historyFixtureTurn{
		{ID: "turn-1", Items: []historyFixtureItem{
			{ID: "user-1", Type: "userMessage", Text: "question"},
			{ID: "agent-1", Type: "agentMessage", Text: "answer"},
		}},
	})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	full := requireHistoryHead(t, runtime, "revision-full")
	if full.TurnsBackwardsCursor == nil || full.ItemsBackwardsCursor == nil || full.ItemsRevision == nil {
		t.Fatalf("full head = %#v, want both cursors and a revision", full)
	}

	// A stable summary page carries no metadata to reuse, so it still omits the
	// revision; Rust #67279 keeps it off ineligible pages.
	// An experimental summary page reports it so completed turns can reuse items.
	summary, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "revision-full", PageSize: 1, SortDirection: ThreadHistorySortDesc, ItemsView: ThreadHistoryItemsSummary,
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.ItemsRevision != nil {
		t.Fatalf("stable summary page revision = %v, want none", *summary.ItemsRevision)
	}
	experimentalSummary, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "revision-full", PageSize: 1, SortDirection: ThreadHistorySortDesc, ItemsView: ThreadHistoryItemsSummary, IncludeSources: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if experimentalSummary.ItemsRevision == nil || *experimentalSummary.ItemsRevision != *full.ItemsRevision {
		t.Fatalf("experimental summary revision = %v, want the head revision %q", experimentalSummary.ItemsRevision, *full.ItemsRevision)
	}
	notLoaded, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "revision-full", PageSize: 1, SortDirection: ThreadHistorySortDesc, ItemsView: ThreadHistoryItemsNotLoaded,
	})
	if err != nil {
		t.Fatal(err)
	}
	if notLoaded.ItemsRevision == nil || *notLoaded.ItemsRevision != *full.ItemsRevision {
		t.Fatalf("notLoaded page revision = %v, want the head revision %q", notLoaded.ItemsRevision, *full.ItemsRevision)
	}

	// An older writer can advance the checkpoint without rotating the revision.
	// The recorded byte offset then no longer matches, so neither read reports a
	// revision the item pages cannot be trusted against.
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE thread_history_projection_state SET items_revision_byte_offset = 0 WHERE thread_id = ?`, "revision-full"); err != nil {
		t.Fatal(err)
	}
	stale := requireHistoryHead(t, runtime, "revision-full")
	if stale.ItemsRevision != nil {
		t.Fatalf("stale checkpoint revision = %q, want none", *stale.ItemsRevision)
	}
	if !sameOptionalHistoryString(stale.TurnsBackwardsCursor, full.TurnsBackwardsCursor) {
		t.Fatalf("stale checkpoint turns cursor = %v, want %v", stale.TurnsBackwardsCursor, full.TurnsBackwardsCursor)
	}
	if !sameOptionalHistoryString(stale.ItemsBackwardsCursor, full.ItemsBackwardsCursor) {
		t.Fatalf("stale checkpoint items cursor = %v, want %v", stale.ItemsBackwardsCursor, full.ItemsBackwardsCursor)
	}
}

// A turn-only projection batch keeps the revision item pages were fetched under;
// Rust rotates it only when the batch actually changed persisted items.
func TestThreadHistoryItemsRevisionSurvivesTurnOnlyUpdateLikeRust(t *testing.T) {
	ctx := context.Background()
	home, runtime := newItemsRevisionRuntime(t)
	path := writePaginatedHistoryFixture(t, home, "revision-turn-only", nil, []historyFixtureTurn{
		{ID: "turn-1", Items: []historyFixtureItem{{ID: "user-1", Type: "userMessage", Text: "question"}}},
	})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	before := requireHistoryHead(t, runtime, "revision-turn-only")
	if before.ItemsRevision == nil {
		t.Fatalf("initial head = %#v, want a revision", before)
	}

	appendTurnOnlyRolloutLines(t, runtime, path, "revision-turn-only", "turn-2", time.Date(2026, 7, 31, 9, 0, 0, 0, time.UTC))
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	after := requireHistoryHead(t, runtime, "revision-turn-only")
	if after.ItemsRevision == nil || *after.ItemsRevision != *before.ItemsRevision {
		t.Fatalf("revision after a turn-only update = %v, want %q", after.ItemsRevision, *before.ItemsRevision)
	}
	if sameOptionalHistoryString(after.TurnsBackwardsCursor, before.TurnsBackwardsCursor) {
		t.Fatalf("turns cursor after a new turn = %v, want a newer cursor", after.TurnsBackwardsCursor)
	}
	if !sameOptionalHistoryString(after.ItemsBackwardsCursor, before.ItemsBackwardsCursor) {
		t.Fatalf("items cursor after a turn-only update = %v, want %v", after.ItemsBackwardsCursor, before.ItemsBackwardsCursor)
	}

	// A batch that adds items must rotate the revision.
	appendItemOnlyRolloutLine(t, runtime, path, "revision-turn-only", "turn-2", "agent-2", time.Date(2026, 7, 31, 9, 0, 1, 0, time.UTC))
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	rotated := requireHistoryHead(t, runtime, "revision-turn-only")
	if rotated.ItemsRevision == nil || *rotated.ItemsRevision == *before.ItemsRevision {
		t.Fatalf("revision after an item update = %v, want a new revision", rotated.ItemsRevision)
	}
}

// A fork whose leaf rollout only supplies part of its history cannot report a
// revision for the whole thread, because the parent's items are not described by
// the leaf's projection checkpoint.
func TestReadThreadHistoryHeadOmitsInheritedRevisionLikeRust(t *testing.T) {
	ctx := context.Background()
	home, runtime := newItemsRevisionRuntime(t)
	parentPath := writePaginatedHistoryFixture(t, home, "revision-parent", nil, []historyFixtureTurn{
		{ID: "parent-turn", Items: []historyFixtureItem{
			{ID: "parent-user", Type: "userMessage", Text: "parent"},
			{ID: "parent-excluded", Type: "agentMessage", Text: "excluded"},
		}},
	})
	if err := runtime.ReconcileRollout(ctx, parentPath, false); err != nil {
		t.Fatal(err)
	}
	// Freeze the parent at its own frontier so the child inherits it, the same
	// base every other paginated lineage fixture uses.
	base := paginatedHistoryBase(t, ctx, runtime, "revision-parent", parentPath)
	childPath := writePaginatedHistoryFixture(t, home, "revision-child", base, []historyFixtureTurn{
		{ID: "child-turn", Items: []historyFixtureItem{{ID: "child-user", Type: "userMessage", Text: "child"}}},
	})
	if err := runtime.ReconcileRollout(ctx, childPath, false); err != nil {
		t.Fatal(err)
	}
	inherited := requireHistoryHead(t, runtime, "revision-child")
	if inherited.TurnsBackwardsCursor == nil || inherited.ItemsBackwardsCursor == nil {
		t.Fatalf("inherited head = %#v, want both cursors", inherited)
	}
	if inherited.ItemsRevision != nil {
		t.Fatalf("inherited head revision = %q, want none", *inherited.ItemsRevision)
	}

	appendTurnOnlyRolloutLines(t, runtime, childPath, "revision-child", "child-turn-2", time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC))
	if err := runtime.ReconcileRollout(ctx, childPath, false); err != nil {
		t.Fatal(err)
	}
	split := requireHistoryHead(t, runtime, "revision-child")
	if sameOptionalHistoryString(split.TurnsBackwardsCursor, inherited.TurnsBackwardsCursor) {
		t.Fatalf("turns cursor after a child turn = %v, want a newer cursor", split.TurnsBackwardsCursor)
	}
	if !sameOptionalHistoryString(split.ItemsBackwardsCursor, inherited.ItemsBackwardsCursor) {
		t.Fatalf("items cursor after a child turn = %v, want %v", split.ItemsBackwardsCursor, inherited.ItemsBackwardsCursor)
	}
	if split.ItemsRevision != nil {
		t.Fatalf("split head revision = %q, want none", *split.ItemsRevision)
	}
}

func newItemsRevisionRuntime(t *testing.T) (string, *StateRuntime) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return home, runtime
}

// requireHistoryHead reads the head and checks it agrees with the newest
// descending turn and item pages, Rust's `assert_history_head_matches_pages`.
func requireHistoryHead(t *testing.T, runtime *StateRuntime, threadID string) *ThreadHistoryHead {
	t.Helper()
	ctx := context.Background()
	head, err := runtime.ReadThreadHistoryHead(ctx, threadID)
	if err != nil {
		t.Fatalf("ReadThreadHistoryHead(%s) error = %v", threadID, err)
	}
	turns, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: threadID, PageSize: 1, SortDirection: ThreadHistorySortDesc, ItemsView: ThreadHistoryItemsNotLoaded,
	})
	if err != nil {
		t.Fatalf("ListThreadHistoryTurns(%s) error = %v", threadID, err)
	}
	items, err := runtime.ListThreadHistoryItems(ctx, ThreadHistoryListItemsParams{
		ThreadID: threadID, PageSize: 1, SortDirection: ThreadHistorySortDesc,
	})
	if err != nil {
		t.Fatalf("ListThreadHistoryItems(%s) error = %v", threadID, err)
	}
	if !sameOptionalHistoryString(head.TurnsBackwardsCursor, turns.BackwardsCursor) {
		t.Fatalf("%s head turns cursor = %v, want newest turn page cursor %v", threadID, head.TurnsBackwardsCursor, turns.BackwardsCursor)
	}
	if !sameOptionalHistoryString(head.ItemsBackwardsCursor, items.BackwardsCursor) {
		t.Fatalf("%s head items cursor = %v, want newest item page cursor %v", threadID, head.ItemsBackwardsCursor, items.BackwardsCursor)
	}
	if !sameOptionalHistoryString(head.ItemsRevision, turns.ItemsRevision) {
		t.Fatalf("%s head revision = %v, want notLoaded page revision %v", threadID, head.ItemsRevision, turns.ItemsRevision)
	}
	return head
}

func sameOptionalHistoryString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// appendTurnOnlyRolloutLines appends a turn start/complete pair with no items, the
// batch shape that must not rotate the persisted-items revision.
func appendTurnOnlyRolloutLines(t *testing.T, runtime *StateRuntime, path, threadID, turnID string, at time.Time) {
	t.Helper()
	started := at
	appendRolloutPayloadLine(t, runtime, path, threadID, started, map[string]any{
		"type": "task_started", "turn_id": turnID, "started_at": started.Unix(),
	})
	appendRolloutPayloadLine(t, runtime, path, threadID, started, map[string]any{
		"type": "task_complete", "turn_id": turnID, "completed_at": started.Add(30 * time.Second).Unix(), "duration_ms": 30_000,
	})
}

func appendItemOnlyRolloutLine(t *testing.T, runtime *StateRuntime, path, threadID, turnID, itemID string, at time.Time) {
	t.Helper()
	appendRolloutPayloadLine(t, runtime, path, threadID, at, map[string]any{
		"type":            "item_completed",
		"thread_id":       threadID,
		"turn_id":         turnID,
		"started_at_ms":   at.UnixMilli(),
		"completed_at_ms": at.Add(time.Second).UnixMilli(),
		"item":            map[string]any{"type": "agentMessage", "id": itemID, "text": "more"},
	})
}

// appendRolloutPayloadLine writes one event line with the next paginated ordinal,
// which the projection reads as an incremental batch.
func appendRolloutPayloadLine(t *testing.T, runtime *StateRuntime, path, threadID string, at time.Time, payload map[string]any) {
	t.Helper()
	ctx := context.Background()
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var nextOrdinal int64
	if err := db.QueryRowContext(ctx, `SELECT next_rollout_ordinal FROM thread_history_projection_state WHERE thread_id = ?`, threadID).Scan(&nextOrdinal); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	ordinal := uint64(nextOrdinal)
	line, err := json.Marshal(rollout.Line{
		Type:      "event_msg",
		Timestamp: at.UTC().Format(time.RFC3339Nano),
		Ordinal:   &ordinal,
		Payload:   encoded,
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(append(line, '\n')); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
