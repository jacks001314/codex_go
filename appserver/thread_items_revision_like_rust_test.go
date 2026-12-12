package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/state"
)

// Rust #66798 returns an opaque `itemsRevision` on a paginated `thread/resume`
// and on `thread/turns/list` pages whose items were not loaded. A client reuses
// item pages fetched before resuming only while the revision it read, the one
// resume returned, and the one read afterwards all agree; a page that carried
// the items has nothing to reuse and reports none.
func TestPaginatedHistoryItemsRevisionLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	config, err := state.NewSqliteConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := state.InitStateRuntime(ctx, config, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	router := NewRouter(session.NewStore(home))
	t.Cleanup(func() { _ = router.Close() })
	router.SetStateRuntime(runtime)

	threadID := "revision-history"
	now := fixedTime()
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, SessionID: threadID, ThreadID: threadID, Source: "cli", CWD: home,
		ModelProvider: "openai", HistoryMode: "paginated", Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnStarted("turn-1", now); err != nil {
		t.Fatal(err)
	}
	for index, item := range []map[string]any{
		{"type": "userMessage", "id": "user-1", "content": []map[string]any{{"type": "text", "text": "hello"}}},
		{"type": "agentMessage", "id": "agent-1", "text": "done", "phase": "final_answer"},
	} {
		payload, marshalErr := json.Marshal(map[string]any{
			"type": "item_completed", "thread_id": threadID, "turn_id": "turn-1",
			"started_at_ms":   now.Add(time.Duration(index) * time.Second).UnixMilli(),
			"completed_at_ms": now.Add(time.Duration(index+1) * time.Second).UnixMilli(), "item": item,
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := recorder.AppendLine(rollout.Line{Type: "event_msg", Timestamp: now.Add(time.Duration(index+1) * time.Second).Format(time.RFC3339Nano), Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.AppendTurnComplete("turn-1", now.Add(5*time.Second), 5000); err != nil {
		t.Fatal(err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}

	resume := func(t *testing.T) *ThreadResumeResponse {
		t.Helper()
		limit := 1
		response := router.Handle(requestWithParams(t, IntID(31), MethodThreadResume, ThreadResumeParams{
			ThreadID: threadID, ExcludeTurns: true,
			InitialTurnsPage: &ThreadInitialPageParams{Limit: &limit, SortDirection: SortDesc, ItemsView: TurnItemsSummary},
		}))
		if response.Error != nil {
			t.Fatalf("paginated resume error = %+v", response.Error)
		}
		return response.Result.(*ThreadResumeResponse)
	}
	turnsPage := func(t *testing.T, view TurnItemsView) *TurnsPage {
		t.Helper()
		limit := 1
		response := router.Handle(requestWithParams(t, IntID(32), MethodThreadTurnsList, ThreadTurnsListParams{
			ThreadID: threadID, Limit: &limit, SortDirection: SortDesc, ItemsView: view,
		}))
		if response.Error != nil {
			t.Fatalf("thread/turns/list error (%s) = %+v", view, response.Error)
		}
		return response.Result.(*TurnsPage)
	}

	resumed := resume(t)
	if resumed.ItemsRevision == nil {
		t.Fatalf("paginated resume revision = nil, want the persisted-items revision")
	}
	first := *resumed.ItemsRevision
	encoded, err := json.Marshal(resumed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"itemsRevision":"`+first+`"`) {
		t.Fatalf("resume wire = %s, want itemsRevision %q", encoded, first)
	}

	// The revision read before fetching item pages and the one resume returned
	// agree, and a `notLoaded` turn page repeats it for the same persisted items.
	notLoaded := turnsPage(t, TurnItemsNotLoaded)
	if notLoaded.ItemsRevision == nil || *notLoaded.ItemsRevision != first {
		t.Fatalf("notLoaded page revision = %v, want %q", notLoaded.ItemsRevision, first)
	}
	for _, view := range []TurnItemsView{TurnItemsSummary, TurnItemsFull} {
		page := turnsPage(t, view)
		if page.ItemsRevision != nil {
			t.Fatalf("%s page revision = %q, want none because the page carried the items", view, *page.ItemsRevision)
		}
		pageJSON, marshalErr := json.Marshal(page)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if strings.Contains(string(pageJSON), "itemsRevision") {
			t.Fatalf("%s page wire = %s, want no itemsRevision", view, pageJSON)
		}
	}

	// Rust #67279: an experimental summary page reports the same revision, so a
	// client can reuse completed turns' summary items and saved metadata.
	summaryLimit := 1
	experimentalSummary, err := router.buildPaginatedThreadTurnsResponse(&ThreadTurnsListParams{
		ThreadID: threadID, Limit: &summaryLimit, SortDirection: SortDesc, ItemsView: TurnItemsSummary,
	}, &turnsResponseOptions{ExperimentalAPI: true})
	if err != nil {
		t.Fatalf("experimental summary page error = %v", err)
	}
	if experimentalSummary.ItemsRevision == nil || *experimentalSummary.ItemsRevision != first {
		t.Fatalf("experimental summary revision = %v, want %q", experimentalSummary.ItemsRevision, first)
	}
	summaryJSON, marshalErr := json.Marshal(experimentalSummary)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if !strings.Contains(string(summaryJSON), `"itemsRevision":"`+first+`"`) {
		t.Fatalf("experimental summary wire = %s, want itemsRevision %q", summaryJSON, first)
	}

	loaded := resume(t)
	if loaded.ItemsRevision == nil || *loaded.ItemsRevision != first {
		t.Fatalf("revision after re-resume = %v, want %q", loaded.ItemsRevision, first)
	}

	// Appending a persisted item rotates the revision, so the pages a client kept
	// are no longer current.
	appender, err := rollout.Resume(path)
	if err != nil {
		t.Fatal(err)
	}
	// A paginated rollout records items as turn-scoped `item_completed` events;
	// the session-item helper deliberately skips paginated recorders.
	appended, err := json.Marshal(map[string]any{
		"type": "item_completed", "thread_id": threadID, "turn_id": "turn-1",
		"started_at_ms":   now.Add(6 * time.Second).UnixMilli(),
		"completed_at_ms": now.Add(7 * time.Second).UnixMilli(),
		"item":            map[string]any{"type": "agentMessage", "id": "agent-2", "text": "later", "phase": "final_answer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := appender.AppendLine(rollout.Line{Type: "event_msg", Timestamp: now.Add(7 * time.Second).Format(time.RFC3339Nano), Payload: appended}); err != nil {
		t.Fatal(err)
	}
	if err := appender.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReconcileRollout(ctx, path, false); err != nil {
		t.Fatal(err)
	}
	rotated := resume(t)
	if rotated.ItemsRevision == nil || *rotated.ItemsRevision == first {
		t.Fatalf("revision after a new item = %v, want a revision different from %q", rotated.ItemsRevision, first)
	}
}
