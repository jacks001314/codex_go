package state

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/rollout"
)

func TestThreadHistorySearchMatchesRustVisibilityPaginationAndUTF16Ranges(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	path := writePaginatedHistoryFixture(t, home, "thread-search", nil, []historyFixtureTurn{{
		ID: "turn-1",
		Items: []historyFixtureItem{
			{ID: "user-1", Type: "userMessage", Text: "context ## My request for Codex: 😀 Needle one NEEDLE"},
			{ID: "commentary-1", Type: "agentMessage", Text: "needle hidden", Phase: "commentary"},
			{ID: "final-1", Type: "agentMessage", Text: "# Answer\n\n**Needle** `code`", Phase: "final_answer"},
		},
	}})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}

	first, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-search", SearchTerm: "needle", PageSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 1 || first.Items[0].ItemID != "user-1" || first.Items[0].Snippet != "😀 Needle one NEEDLE" {
		t.Fatalf("first search page = %#v", first)
	}
	if got := first.Items[0].SnippetMatchRange; got.Start != 3 || got.End != 9 {
		t.Fatalf("first UTF-16 range = %#v", got)
	}
	assertSearchCursor(t, first.NextCursor, "thread-search", "needle", 1)
	assertHistoryCursor(t, first.Items[0].TurnCursor, "thread-search", historyCursorTurns, true)

	second, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-search", SearchTerm: "needle", Cursor: first.NextCursor, PageSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.Items[0].ItemID != "user-1" {
		t.Fatalf("second search page = %#v", second)
	}
	if got := second.Items[0].SnippetMatchRange; got.Start != 14 || got.End != 20 {
		t.Fatalf("second UTF-16 range = %#v", got)
	}
	assertSearchCursor(t, second.NextCursor, "thread-search", "needle", 0)

	third, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-search", SearchTerm: "needle", Cursor: second.NextCursor, PageSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(third.Items) != 1 || third.Items[0].ItemID != "final-1" || third.Items[0].Snippet != "Answer Needle code" || third.NextCursor != nil {
		t.Fatalf("third search page = %#v", third)
	}

	wrongTerm := *first.NextCursor
	if _, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-search", SearchTerm: "Needle", Cursor: &wrongTerm, PageSize: 1,
	}); !isInvalidHistoryError(err) {
		t.Fatalf("wrong-term cursor error = %v", err)
	}
}

func TestThreadHistorySearchUsesVisibleForkTurnForNavigation(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	rootPath := writePaginatedHistoryFixture(t, home, "search-root", nil, []historyFixtureTurn{{
		ID: "shared", Items: []historyFixtureItem{{ID: "root-user", Type: "userMessage", Text: "inherited needle"}},
	}})
	if err := runtime.ReconcileRollout(ctx, rootPath, false); err != nil {
		t.Fatal(err)
	}
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := MaterializeThreadHistory(ctx, db, "search-root", rootPath, 0, nil); err != nil {
		t.Fatal(err)
	}
	var endOrdinal, endOffset int64
	if err := db.QueryRowContext(ctx, `SELECT rollout_end_ordinal, rollout_end_byte_offset FROM thread_turns WHERE thread_id = ? AND turn_id = ?`, "search-root", "shared").Scan(&endOrdinal, &endOffset); err != nil {
		t.Fatal(err)
	}
	base := &rollout.HistoryPosition{ThreadID: "search-root", EndOrdinalExclusive: uint64(endOrdinal + 1), EndByteOffset: uint64(endOffset)}
	childPath := writePaginatedHistoryFixture(t, home, "search-child", base, []historyFixtureTurn{{ID: "shared"}})
	if err := runtime.ReconcileRollout(ctx, childPath, false); err != nil {
		t.Fatal(err)
	}

	page, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "search-child", SearchTerm: "needle", PageSize: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ItemID != "root-user" {
		t.Fatalf("inherited search page = %#v", page)
	}
	var cursor historyCursor
	if err := json.Unmarshal([]byte(page.Items[0].TurnCursor), &cursor); err != nil {
		t.Fatal(err)
	}
	var childTurnOrdinal int64
	if err := db.QueryRowContext(ctx, `SELECT rollout_ordinal FROM thread_turns WHERE thread_id = ? AND turn_id = ?`, "search-child", "shared").Scan(&childTurnOrdinal); err != nil {
		t.Fatal(err)
	}
	if cursor.RolloutOrdinal != uint64(childTurnOrdinal) {
		t.Fatalf("visible turn cursor ordinal = %d, want %d", cursor.RolloutOrdinal, childTurnOrdinal)
	}
}

func assertSearchCursor(t *testing.T, raw *string, threadID, searchTerm string, occurrenceIndex int) {
	t.Helper()
	if raw == nil {
		t.Fatal("search cursor is nil")
	}
	var cursor threadHistorySearchCursor
	if err := json.Unmarshal([]byte(*raw), &cursor); err != nil {
		t.Fatal(err)
	}
	if cursor.ThreadID != threadID || cursor.SearchTerm != searchTerm || cursor.NextVisibleOccurrenceIndex != occurrenceIndex {
		t.Fatalf("search cursor = %#v", cursor)
	}
}

func TestThreadHistorySearchUsesVisibleUserLinkLabelsLikeRust(t *testing.T) {
	item := "{\"type\":\"userMessage\",\"content\":[{\"type\":\"text\",\"text\":\"Needle [label](https://example.com/hidden-needle)  end\\n\\n```\\na  b\\n```\"}]}"
	text, ok, err := searchableThreadHistoryItemText(item)
	if err != nil || !ok {
		t.Fatalf("searchable text ok=%v err=%v", ok, err)
	}
	want := "Needle label  end\n\n```\na  b\n```"
	if text != want {
		t.Fatalf("searchable text = %q, want %q", text, want)
	}
	if matches := newThreadHistoryLiteralMatcher("hidden-needle").findRanges(text, 1); len(matches) != 0 {
		t.Fatalf("hidden link destination remained searchable: %#v", matches)
	}
	if matches := newThreadHistoryLiteralMatcher("label").findRanges(text, 1); len(matches) != 1 {
		t.Fatalf("visible link label matches = %#v", matches)
	}
}

func TestThreadHistorySearchRejectsLegacyRawOccurrenceCursorLikeRust(t *testing.T) {
	legacy := `{"threadId":"thread-1","searchTerm":"needle","nextRolloutOrdinal":2,"nextOccurrenceIndex":1}`
	if _, err := parseThreadHistorySearchCursor(&legacy, "thread-1", "needle"); err == nil || !strings.Contains(err.Error(), "invalid cursor") {
		t.Fatalf("legacy cursor error = %v", err)
	}
}

// Rust #51260 (822e58cc3d666166c7446c5b1ea2e52f5d09594c,
// thread-store/src/local/thread_history/search.rs): thread occurrence search
// keeps partial answers searchable alongside the final answer, while commentary
// and other non-answer phases stay hidden. Mirrors the Rust test
// search_occurrences_includes_partial_answers
// (thread_history_materialization_tests).
func TestThreadHistorySearchIncludesPartialAnswersLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	path := writePaginatedHistoryFixture(t, home, "thread-partial-search", nil, []historyFixtureTurn{{
		ID: "turn-1",
		Items: []historyFixtureItem{
			{ID: "user-1", Type: "userMessage", Text: "context ## My request for Codex: unrelated"},
			{ID: "commentary-1", Type: "agentMessage", Text: "Needle in commentary", Phase: "commentary"},
			{ID: "partial-1", Type: "agentMessage", Text: "Needle while still working", Phase: "partial_answer"},
			{ID: "final-1", Type: "agentMessage", Text: "Needle in the final answer", Phase: "final_answer"},
		},
	}})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}

	page, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-partial-search", SearchTerm: "needle", PageSize: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.ItemID)
	}
	// Rollout order, commentary excluded: the partial answer precedes the final
	// answer in the turn and both are searchable.
	if len(ids) != 2 || ids[0] != "partial-1" || ids[1] != "final-1" {
		t.Fatalf("search occurrence ids = %v, want [partial-1 final-1]", ids)
	}
}

// Rust #65662: the candidate query admits the selected final answer even when
// an older writer omitted its item type.
func TestThreadHistorySearchIncludesLegacyFinalAnswerWithoutItemTypeLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	path := writePaginatedHistoryFixture(t, home, "thread-legacy-final-search", nil, []historyFixtureTurn{{
		ID: "turn-1",
		Items: []historyFixtureItem{
			{ID: "user-1", Type: "userMessage", Text: "unrelated"},
			{ID: "final-1", Type: "agentMessage", Text: "legacy needle", Phase: "final_answer"},
		},
	}})
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE thread_items SET item_type = '' WHERE thread_id = ? AND item_id = ?`, "thread-legacy-final-search", "final-1"); err != nil {
		t.Fatal(err)
	}

	page, err := runtime.SearchThreadHistoryOccurrences(ctx, ThreadHistorySearchOccurrencesParams{
		ThreadID: "thread-legacy-final-search", SearchTerm: "needle", PageSize: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ItemID != "final-1" {
		t.Fatalf("legacy final search page = %#v, want final-1", page)
	}
}
