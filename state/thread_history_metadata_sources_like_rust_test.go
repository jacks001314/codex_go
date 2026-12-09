package state

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Rust #66420 reads each completed turn's verified metadata position in the same
// snapshot as its summary, and attaches the inclusive turn cursor a cross-turn
// metadata listing continues from.
func TestListThreadHistoryTurnsIncludesMetadataSourcesLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	config, err := NewSqliteConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := InitStateRuntime(ctx, config, "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	const threadID = "thread-metadata-sources"
	path := writePaginatedHistoryFixture(t, home, threadID, nil, []historyFixtureTurn{
		{ID: "turn-1", Items: []historyFixtureItem{
			{ID: "user-1", Type: "userMessage", Text: "question"},
			{ID: "agent-1", Type: "agentMessage", Text: "answer", Phase: "final_answer"},
		}},
		{ID: "turn-2", Items: []historyFixtureItem{
			{ID: "user-2", Type: "userMessage", Text: "next"},
			{ID: "agent-2", Type: "agentMessage", Text: "done", Phase: "final_answer"},
		}},
	})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}

	turns, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: threadID, PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true,
	})
	if err != nil {
		t.Fatalf("ListThreadHistoryTurns() error = %v", err)
	}
	if got := historyTurnIDs(turns.Turns); !equalStrings(got, []string{"turn-2", "turn-1"}) {
		t.Fatalf("turns = %v, want newest first", got)
	}
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatalf("ThreadHistoryDB() error = %v", err)
	}
	for _, turn := range turns.Turns {
		position := turn.MetadataPosition()
		if position == nil {
			t.Fatalf("%s metadata position = nil, want its completion ordinal", turn.TurnID)
		}
		var end int64
		if err := db.QueryRowContext(ctx,
			`SELECT rollout_end_ordinal FROM thread_turns WHERE thread_id = ? AND turn_id = ?`,
			threadID, turn.TurnID).Scan(&end); err != nil {
			t.Fatalf("read %s completion ordinal: %v", turn.TurnID, err)
		}
		if *position != end {
			t.Fatalf("%s metadata position = %d, want %d", turn.TurnID, *position, end)
		}
		// The summary cursor is inclusive, so a listing resumes at this turn.
		cursor := turn.Cursor()
		if cursor == nil {
			t.Fatalf("%s cursor = nil, want a cross-turn continuation", turn.TurnID)
		}
		parsed, err := parseHistoryCursor(cursor, threadID, historyCursorTurns)
		if err != nil {
			t.Fatalf("%s cursor %q: %v", turn.TurnID, *cursor, err)
		}
		if !parsed.IncludeAnchor || int64(parsed.RolloutOrdinal) != turn.rolloutPos {
			t.Fatalf("%s cursor = %+v against rollout position %d", turn.TurnID, parsed, turn.rolloutPos)
		}
	}

	plain, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: threadID, PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded,
	})
	if err != nil {
		t.Fatalf("ListThreadHistoryTurns() without sources error = %v", err)
	}
	for _, turn := range plain.Turns {
		if turn.MetadataPosition() != nil || turn.Cursor() != nil {
			t.Fatalf("%s carries sources without asking for them: position=%v cursor=%v",
				turn.TurnID, turn.MetadataPosition(), turn.Cursor())
		}
	}
}

// A turn-scoped read returns only that turn, publishes no cross-turn cursor and
// reports a missing turn as an invalid request (Rust #66420 list_turns).
func TestListThreadHistoryTurnsScopesToOneTurnLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	config, err := NewSqliteConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := InitStateRuntime(ctx, config, "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	const threadID = "thread-metadata-scope"
	path := writePaginatedHistoryFixture(t, home, threadID, nil, []historyFixtureTurn{
		{ID: "turn-1", Items: []historyFixtureItem{{ID: "user-1", Type: "userMessage", Text: "one"}}},
		{ID: "turn-2", Items: []historyFixtureItem{{ID: "user-2", Type: "userMessage", Text: "two"}}},
	})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}

	turnID := "turn-2"
	scoped, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: threadID, PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true, TurnID: &turnID,
	})
	if err != nil {
		t.Fatalf("scoped ListThreadHistoryTurns() error = %v", err)
	}
	if got := historyTurnIDs(scoped.Turns); !equalStrings(got, []string{"turn-2"}) {
		t.Fatalf("scoped turns = %v, want only turn-2", got)
	}
	if cursor := scoped.Turns[0].Cursor(); cursor != nil {
		t.Fatalf("scoped cursor = %q, want none for a turn-scoped page", *cursor)
	}
	if scoped.Turns[0].MetadataPosition() == nil {
		t.Fatal("scoped turn metadata position = nil, want its completion ordinal")
	}

	missing := "turn-missing"
	_, err = runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: threadID, PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true, TurnID: &missing,
	})
	if err == nil {
		t.Fatal("a missing turn did not fail the scoped read")
	}
	var historyErr *ThreadHistoryError
	if !errors.As(err, &historyErr) || historyErr.Kind != ThreadHistoryInvalidRequest ||
		!strings.Contains(historyErr.Message, "turn not found: turn-missing") {
		t.Fatalf("missing turn error = %v, want an invalid request naming the turn", err)
	}
}
