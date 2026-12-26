package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"codex_go/rollout"
)

// Rust #66364 (`thread-store/src/local/thread_history.rs`) publishes every
// committed history batch, in writer order, to a single subscriber so a derived
// turn-metadata cache can be filled without rereading item bodies. These tests
// pin the three behaviours upstream added tests for: a complete turn arrives as
// one ordered batch, a skipped rollout line suppresses delivery, and a batch
// after a gap is never published.

func TestCommittedProjectionDeliversOneOrderedBatchLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := initTurnChangeRuntime(t, home)

	items := make([]historyFixtureItem, 0, 41)
	for n := 0; n < 40; n++ {
		items = append(items, historyFixtureItem{ID: "commentary-" + strconv.Itoa(n), Type: "agentMessage", Text: strconv.Itoa(n)})
	}
	items = append(items, historyFixtureItem{ID: "answer", Type: "agentMessage", Text: "answer", Phase: "final_answer"})
	path := writePaginatedHistoryFixture(t, home, "thread-batch", nil, []historyFixtureTurn{{ID: "turn", Items: items}})
	flushed := rolloutFileLength(t, path)

	changes := make(chan TurnChange, 4)
	if !runtime.SubscribeTurnChanges(func(change TurnChange) { changes <- change }) {
		t.Fatal("SubscribeTurnChanges() rejected the first subscriber")
	}
	if second := runtime.SubscribeTurnChanges(func(TurnChange) {}); second {
		t.Fatal("SubscribeTurnChanges() accepted a second subscriber")
	}

	db := materializeHistoryForTest(t, ctx, runtime, "thread-batch", path, flushed)
	_ = db

	change := receiveTurnChange(t, changes)
	if change.Deleted || change.Rollout != "thread-batch" {
		t.Fatalf("change = %+v, want an update for thread-batch", change)
	}
	if change.StartByteOffset != 0 || change.EndByteOffset != flushed {
		t.Fatalf("change range = %d..%d, want 0..%d", change.StartByteOffset, change.EndByteOffset, flushed)
	}
	// The session-meta line contributes nothing, so the turn's own lines are the
	// ordinals 1..43 the recorder assigned.
	if len(change.Changes) != 43 {
		t.Fatalf("delivered %d ordinals, want 43", len(change.Changes))
	}
	for index, at := range change.Changes {
		if want := uint64(index + 1); at.Ordinal != want {
			t.Fatalf("ordinal[%d] = %d, want %d", index, at.Ordinal, want)
		}
	}
	if first := change.Changes[0]; len(first.Turns) != 1 || first.Turns[0].TurnID != "turn" || first.Turns[0].Status != "inProgress" {
		t.Fatalf("first ordinal turns = %+v, want the in-progress turn", first.Turns)
	}
	last := change.Changes[len(change.Changes)-1]
	if len(last.Turns) != 1 || last.Turns[0].TurnID != "turn" || last.Turns[0].Status != "completed" {
		t.Fatalf("last ordinal turns = %+v, want the completed turn", last.Turns)
	}
	itemCount := 0
	for _, at := range change.Changes {
		for _, item := range at.Items {
			if item.TurnID != "turn" || item.ItemID == "" || item.ItemType == "" {
				t.Fatalf("delivered item = %+v, want a turn-attributed item", item)
			}
			itemCount++
		}
	}
	if itemCount != 41 {
		t.Fatalf("delivered %d items, want 41", itemCount)
	}

	// The completion boundaries the cache publishes come from this same batch.
	historyDB, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatalf("ThreadHistoryDB() error = %v", err)
	}
	var storedPrompt sql.NullString
	if err := historyDB.QueryRow(`SELECT first_user_item_id FROM thread_turns WHERE thread_id = ? AND turn_id = ?`, "thread-batch", "turn").Scan(&storedPrompt); err != nil {
		t.Fatalf("read first_user_item_id: %v", err)
	}
	var promptID *string
	if storedPrompt.Valid {
		value := storedPrompt.String
		promptID = &value
	}
	end, finalAgentOrdinal, found, err := runtime.CompletedTurnMetadata(ctx, "thread-batch", "turn", 1, 43, 41, promptID)
	if err != nil {
		t.Fatalf("CompletedTurnMetadata() error = %v", err)
	}
	if !found || end != 43 {
		t.Fatalf("CompletedTurnMetadata() = (%d, found=%t), want (43, true)", end, found)
	}
	if finalAgentOrdinal == nil || *finalAgentOrdinal != 42 {
		t.Fatalf("CompletedTurnMetadata() final agent ordinal = %v, want 42", finalAgentOrdinal)
	}
	// Rust #67995: the published completion must confirm the opening prompt the
	// history writer stored, so a different prompt ID never publishes.
	wrongPrompt := "not-the-prompt"
	if _, _, found, err := runtime.CompletedTurnMetadata(ctx, "thread-batch", "turn", 1, 43, 41, &wrongPrompt); err != nil || found {
		t.Fatalf("CompletedTurnMetadata() with a different prompt = (found=%t, err=%v), want not found", found, err)
	}
	// A count that does not match indexed history never publishes.
	if _, _, found, err := runtime.CompletedTurnMetadata(ctx, "thread-batch", "turn", 1, 43, 40, promptID); err != nil || found {
		t.Fatalf("CompletedTurnMetadata() with a short count = (found=%t, err=%v), want not found", found, err)
	}
}

func TestSkippedRolloutLineSuppressesTurnChangesLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := initTurnChangeRuntime(t, home)

	path := writePaginatedHistoryFixture(t, home, "thread-skip", nil, []historyFixtureTurn{{
		ID:    "turn-1",
		Items: []historyFixtureItem{{ID: "user-1", Type: "userMessage", Text: "question"}},
	}})
	changes := make(chan TurnChange, 4)
	if !runtime.SubscribeTurnChanges(func(change TurnChange) { changes <- change }) {
		t.Fatal("SubscribeTurnChanges() rejected the first subscriber")
	}

	// A gap in the ordinals is a skipped line, so this batch can no longer vouch
	// for a complete turn.
	appendRolloutLineForTest(t, path, 5, rollout.Line{Type: "event_msg", Payload: json.RawMessage(`{"type":"turn_started","turn_id":"turn-2"}`)})
	flushed := rolloutFileLength(t, path)
	materializeHistoryForTest(t, ctx, runtime, "thread-skip", path, flushed)
	if change, ok := drainTurnChange(changes); ok {
		t.Fatalf("skipped line still delivered %+v", change)
	}

	// The thread stays suppressed: a later continuous batch must not publish a
	// turn whose prefix was skipped.
	appendRolloutLineForTest(t, path, 6, rollout.Line{Type: "event_msg", Payload: json.RawMessage(`{"type":"turn_complete","turn_id":"turn-2"}`)})
	flushed = rolloutFileLength(t, path)
	materializeHistoryForTest(t, ctx, runtime, "thread-skip", path, flushed)
	if change, ok := drainTurnChange(changes); ok {
		t.Fatalf("later batch after a skip delivered %+v", change)
	}
}

func TestRollbackMarkerSuppressesTurnChangesLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := initTurnChangeRuntime(t, home)

	path := writePaginatedHistoryFixture(t, home, "thread-rollback", nil, []historyFixtureTurn{{
		ID:    "turn-1",
		Items: []historyFixtureItem{{ID: "user-1", Type: "userMessage", Text: "question"}},
	}})
	changes := make(chan TurnChange, 4)
	if !runtime.SubscribeTurnChanges(func(change TurnChange) { changes <- change }) {
		t.Fatal("SubscribeTurnChanges() rejected the first subscriber")
	}

	// A rollback drops whole turns, so the batch describes history it cannot
	// vouch for (Rust `verifiable`).
	appendRolloutLineForTest(t, path, 4, rollout.Line{Type: "event_msg", Payload: json.RawMessage(`{"type":"thread_rolled_back","num_turns":1}`)})
	flushed := rolloutFileLength(t, path)
	materializeHistoryForTest(t, ctx, runtime, "thread-rollback", path, flushed)
	if change, ok := drainTurnChange(changes); ok {
		t.Fatalf("rollback batch delivered %+v", change)
	}
}

func TestRustTokenUsageRecordsDoNotSuppressTurnChangesLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := initTurnChangeRuntime(t, home)

	// Real Rust and Go rollouts interleave token_usage_record lines between
	// token_count events. Rust's projector recognizes the wire variant and
	// consumes its ordinal, so the completed turn still reaches subscribers.
	now := time.Date(2026, 7, 31, 1, 2, 3, 0, time.UTC)
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, SessionID: "thread-usage", ThreadID: "thread-usage",
		CWD: filepath.Join(home, "repo"), ModelProvider: "openai",
		HistoryMode: "paginated", Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnStartedWithRoot("", "turn-1", now); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTokenUsageRecord(rollout.TokenUsageRecord{
		ThreadID: "thread-usage", TurnID: "turn-1", SessionID: "thread-usage",
		RootTurnID: "turn-1", ResponseID: "resp-1",
		Usage: map[string]any{"total_tokens": 10},
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnCompleteWithRoot("", "turn-1", now.Add(2*time.Second), 2000); err != nil {
		t.Fatal(err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	changes := make(chan TurnChange, 4)
	if !runtime.SubscribeTurnChanges(func(change TurnChange) { changes <- change }) {
		t.Fatal("SubscribeTurnChanges() rejected the first subscriber")
	}
	materializeHistoryForTest(t, ctx, runtime, "thread-usage", path, rolloutFileLength(t, path))
	change := receiveTurnChange(t, changes)
	if change.Deleted || change.Rollout != "thread-usage" {
		t.Fatalf("change = %+v, want an update for thread-usage", change)
	}
	var completed bool
	for _, at := range change.Changes {
		for _, turn := range at.Turns {
			if turn.TurnID == "turn-1" && turn.Status == "completed" {
				completed = true
			}
		}
	}
	if !completed {
		t.Fatalf("published change did not include completed turn: %+v", change.Changes)
	}
}

func TestTurnDeletionReachesSubscribersLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime := initTurnChangeRuntime(t, home)

	// Deletion only reports through the history database it clears.
	path := writePaginatedHistoryFixture(t, home, "thread-delete", nil, []historyFixtureTurn{{
		ID:    "turn-1",
		Items: []historyFixtureItem{{ID: "user-1", Type: "userMessage", Text: "question"}},
	}})
	materializeHistoryForTest(t, ctx, runtime, "thread-delete", path, rolloutFileLength(t, path))
	changes := make(chan TurnChange, 4)
	if !runtime.SubscribeTurnChanges(func(change TurnChange) { changes <- change }) {
		t.Fatal("SubscribeTurnChanges() rejected the first subscriber")
	}
	if err := runtime.DeleteThreadHistory(ctx, "thread-delete"); err != nil {
		t.Fatalf("DeleteThreadHistory() error = %v", err)
	}
	change := receiveTurnChange(t, changes)
	if !change.Deleted || change.Rollout != "thread-delete" {
		t.Fatalf("change = %+v, want a deletion for thread-delete", change)
	}
}

func initTurnChangeRuntime(t *testing.T, home string) *StateRuntime {
	t.Helper()
	config, err := NewSqliteConfig(home)
	if err != nil {
		t.Fatalf("NewSqliteConfig() error = %v", err)
	}
	runtime, err := InitStateRuntime(context.Background(), config, "openai")
	if err != nil {
		t.Fatalf("InitStateRuntime() error = %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func materializeHistoryForTest(t *testing.T, ctx context.Context, runtime *StateRuntime, threadID string, path string, flushed uint64) any {
	t.Helper()
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatalf("ThreadHistoryDB() error = %v", err)
	}
	if err := runtime.MaterializeThreadHistoryDurableSuffix(ctx, db, threadID, path, &flushed); err != nil {
		t.Fatalf("MaterializeThreadHistoryDurableSuffix() error = %v", err)
	}
	return db
}

func appendRolloutLineForTest(t *testing.T, path string, ordinal uint64, line rollout.Line) {
	t.Helper()
	line.Ordinal = &ordinal
	if line.Timestamp == "" {
		line.Timestamp = time.Date(2026, 7, 31, 1, 2, 3, 0, time.UTC).Format(time.RFC3339Nano)
	}
	data, err := json.Marshal(line)
	if err != nil {
		t.Fatalf("marshal rollout line: %v", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open rollout %s: %v", path, err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		t.Fatalf("append rollout line: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close rollout %s: %v", path, err)
	}
}

func rolloutFileLength(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat rollout %s: %v", path, err)
	}
	return uint64(info.Size())
}

func receiveTurnChange(t *testing.T, changes <-chan TurnChange) TurnChange {
	t.Helper()
	select {
	case change := <-changes:
		return change
	case <-time.After(2 * time.Second):
		t.Fatal("no committed turn change was delivered")
		return TurnChange{}
	}
}

func drainTurnChange(changes <-chan TurnChange) (TurnChange, bool) {
	select {
	case change := <-changes:
		return change, true
	default:
		return TurnChange{}, false
	}
}
