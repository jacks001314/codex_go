package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/state"
)

// Rust #66420 exposes a completed turn's saved facts through the app server: the
// first page is embedded in thread/turns/list summaries for connections that
// enabled experimentalApi, and thread/metadata/list browses the records across a
// thread or continues one turn's embedded page.
func TestThreadMetadataListExposesSavedFactsLikeRust(t *testing.T) {
	harness := newTurnMetadataHistoryHarness(t,
		turnMetadataHistoryTurn{id: "turn-1", queries: metadataQueries("turn-1", 20)},
		turnMetadataHistoryTurn{id: "turn-2", queries: metadataQueries("turn-2", 3)},
	)
	harness.waitForMetadata(t, "turn-1", "turn-2")

	list := harness.turnsList(t, 2, ThreadTurnsListParams{ThreadID: harness.threadID})
	if list.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", list.Error)
	}
	page := list.Result.(*TurnsPage)
	if len(page.Data) != 2 || page.Data[0].ID != "turn-2" || page.Data[1].ID != "turn-1" {
		t.Fatalf("turn order = %+v, want turn-2 then turn-1", page.Data)
	}
	newest := page.Metadata[0]
	if newest == nil || len(newest.Data) != 3 || newest.NextCursor != nil {
		t.Fatalf("turn-2 embedded metadata = %+v, want 3 records and no continuation", newest)
	}
	for i, query := range []string{"turn-2 query 0", "turn-2 query 1", "turn-2 query 2"} {
		entry := newest.Data[i]
		if entry.TurnID != "turn-2" || entry.SourceItemID == nil || *entry.SourceItemID != "search-turn-2" {
			t.Fatalf("turn-2 entry %d = %+v", i, entry)
		}
		if entry.FirstSeenOrdinal <= 0 {
			t.Fatalf("turn-2 entry %d ordinal = %d, want the source item ordinal", i, entry.FirstSeenOrdinal)
		}
		if got := entry.Record.Queries; len(got) != 1 || got[0] != query {
			t.Fatalf("turn-2 entry %d queries = %v, want %q", i, got, query)
		}
	}
	older := page.Metadata[1]
	if older == nil || len(older.Data) != turnMetadataEmbeddedRecords || older.NextCursor == nil {
		t.Fatalf("turn-1 embedded metadata = %+v, want %d records and a continuation", older, turnMetadataEmbeddedRecords)
	}

	embeddedNext := *older.NextCursor
	turnID := "turn-1"
	remaining := harness.metadataList(t, 3, ThreadMetadataListParams{
		ThreadID: harness.threadID,
		TurnID:   &turnID,
		Cursor:   &embeddedNext,
	})
	if remaining.Error != nil {
		t.Fatalf("thread/metadata/list continuation error = %+v", remaining.Error)
	}
	continued := remaining.Result.(*ThreadMetadataListResponse)
	if len(continued.Data) != 4 || continued.NextCursor != nil || len(continued.UnavailableTurnIDs) != 0 {
		t.Fatalf("turn-1 continuation = %+v, want the last 4 records", continued)
	}
	if got := continued.Data[0].Record.Queries; len(got) != 1 || got[0] != "turn-1 query 16" {
		t.Fatalf("first continued query = %v, want turn-1 query 16", got)
	}

	across := harness.metadataList(t, 4, ThreadMetadataListParams{ThreadID: harness.threadID})
	if across.Error != nil {
		t.Fatalf("thread/metadata/list error = %+v", across.Error)
	}
	all := across.Result.(*ThreadMetadataListResponse)
	if len(all.Data) != 23 || all.NextCursor != nil || len(all.UnavailableTurnIDs) != 0 {
		t.Fatalf("cross-turn page = %d records, nextCursor=%v, unavailable=%v", len(all.Data), all.NextCursor, all.UnavailableTurnIDs)
	}
	if all.Data[0].TurnID != "turn-2" || all.Data[3].TurnID != "turn-1" {
		t.Fatalf("cross-turn order = %q then %q, want newest turn first", all.Data[0].TurnID, all.Data[3].TurnID)
	}
}

// A turn whose input the extractors cannot describe is reported instead of
// silently dropping its facts, so clients fall back to its original items.
func TestThreadMetadataListReportsUnavailableTurnsLikeRust(t *testing.T) {
	harness := newTurnMetadataHistoryHarness(t,
		turnMetadataHistoryTurn{id: "turn-1", unsupported: true},
		turnMetadataHistoryTurn{id: "turn-2", queries: metadataQueries("turn-2", 1)},
	)
	harness.waitForMetadata(t, "turn-2")

	response := harness.metadataList(t, 2, ThreadMetadataListParams{ThreadID: harness.threadID})
	if response.Error != nil {
		t.Fatalf("thread/metadata/list error = %+v", response.Error)
	}
	page := response.Result.(*ThreadMetadataListResponse)
	if len(page.Data) != 1 || len(page.UnavailableTurnIDs) != 1 || page.UnavailableTurnIDs[0] != "turn-1" {
		t.Fatalf("page = %+v, want one record and turn-1 unavailable", page)
	}
	if page.NextCursor != nil {
		t.Fatalf("nextCursor = %v, want the end of the listing", *page.NextCursor)
	}
	listed := harness.turnsList(t, 3, ThreadTurnsListParams{ThreadID: harness.threadID})
	if listed.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", listed.Error)
	}
	if metadata := listed.Result.(*TurnsPage).Metadata[1]; metadata != nil {
		t.Fatalf("turn-1 summary metadata = %+v, want null for an unsupported turn", metadata)
	}
}

// Stable connections keep the experimental surface off: summaries carry a null
// metadata member and the listing method itself is rejected.
func TestThreadMetadataRequiresExperimentalAPILikeRust(t *testing.T) {
	harness := newTurnMetadataHistoryHarness(t,
		turnMetadataHistoryTurn{id: "turn-1", queries: metadataQueries("turn-1", 1)},
	)
	initializeConnection(t, harness.router, "conn-stable", false)

	request := requestWithParams(t, IntID(2), MethodThreadTurnsList, ThreadTurnsListParams{ThreadID: harness.threadID})
	request.ConnectionID = "conn-stable"
	response := harness.router.Handle(request)
	if response.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", response.Error)
	}
	page := response.Result.(*TurnsPage)
	if len(page.Metadata) != 0 {
		t.Fatalf("stable metadata = %+v, want none", page.Metadata)
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("marshal turns page: %v", err)
	}
	if strings.Count(string(encoded), `"metadata":null`) != len(page.Data) {
		t.Fatalf("stable turns page = %s, want a null metadata member on every entry", encoded)
	}

	gated := requestWithParams(t, IntID(3), MethodThreadMetadataList, ThreadMetadataListParams{ThreadID: harness.threadID})
	gated.ConnectionID = "conn-stable"
	if rejection := harness.router.Handle(gated); rejection.Error == nil {
		t.Fatal("thread/metadata/list without experimentalApi was accepted")
	} else if !strings.Contains(rejection.Error.Message, "thread/metadata/list requires experimentalApi capability") {
		t.Fatalf("rejection = %+v, want the experimental gate", rejection.Error)
	}
}

type turnMetadataHistoryTurn struct {
	id          string
	queries     []string
	unsupported bool
}

type turnMetadataHistoryHarness struct {
	router   *RuntimeRouter
	threadID string
}

func metadataQueries(turnID string, count int) []string {
	values := make([]string, 0, count)
	for i := 0; i < count; i++ {
		values = append(values, fmt.Sprintf("%s query %d", turnID, i))
	}
	return values
}

// newTurnMetadataHistoryHarness writes a paginated rollout whose turns carry the
// saved facts the cache extracts, then serves it through the runtime router with
// an experimental connection.
func newTurnMetadataHistoryHarness(t *testing.T, turns ...turnMetadataHistoryTurn) *turnMetadataHistoryHarness {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	config, err := state.NewSqliteConfig(home)
	if err != nil {
		t.Fatalf("NewSqliteConfig() error = %v", err)
	}
	runtime, err := state.InitStateRuntime(ctx, config, "openai")
	if err != nil {
		t.Fatalf("InitStateRuntime() error = %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	store := session.NewStore(home)
	threadID := "thread-metadata"
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:     store.Root(),
		SessionID:     "session-metadata",
		ThreadID:      threadID,
		Source:        "cli",
		ModelProvider: "openai",
		HistoryMode:   string(ThreadHistoryPaginated),
		Now:           fixedTime(),
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	for i, turn := range turns {
		at := fixedTime().Add(time.Duration(10*i) * time.Second)
		if err := recorder.AppendTurnStartedWithRoot(threadID, turn.id, at); err != nil {
			t.Fatalf("AppendTurnStarted(%s) error = %v", turn.id, err)
		}
		prompt, err := json.Marshal(map[string]any{
			"type": "userMessage",
			"id":   "user-" + turn.id,
			"content": []any{
				map[string]any{"type": "text", "text": "prompt " + turn.id},
			},
		})
		if err != nil {
			t.Fatalf("marshal %s prompt: %v", turn.id, err)
		}
		if err := recorder.AppendItemCompleted(prompt, turn.id, at, at); err != nil {
			t.Fatalf("AppendItemCompleted(%s prompt) error = %v", turn.id, err)
		}
		item := map[string]any{
			"type":    "commandExecution",
			"id":      "command-" + turn.id,
			"command": []any{"echo", turn.id},
			"status":  "completed",
		}
		if !turn.unsupported {
			item = map[string]any{
				"type":   "webSearch",
				"id":     "search-" + turn.id,
				"query":  turn.queries[0],
				"action": map[string]any{"type": "search", "query": turn.queries[0], "queries": turn.queries},
			}
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal %s item: %v", turn.id, err)
		}
		if err := recorder.AppendItemCompleted(encoded, turn.id, at.Add(time.Second), at.Add(time.Second)); err != nil {
			t.Fatalf("AppendItemCompleted(%s) error = %v", turn.id, err)
		}
		if err := recorder.AppendTurnCompleteWithRoot(threadID, turn.id, at.Add(2*time.Second), 1_000); err != nil {
			t.Fatalf("AppendTurnComplete(%s) error = %v", turn.id, err)
		}
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := runtime.ReconcileRollout(ctx, recorder.Path(), false); err != nil {
		t.Fatalf("ReconcileRollout() error = %v", err)
	}
	threadRouter := NewRouter(store)
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: threadRouter, StateRuntime: runtime})
	t.Cleanup(func() { _ = router.Close() })
	initializeConnection(t, router, "conn-metadata", true)
	harness := &turnMetadataHistoryHarness{router: router, threadID: threadID}
	// The first read projects the rollout, which is what wakes the cache worker.
	if listed := harness.turnsList(t, 1, ThreadTurnsListParams{ThreadID: threadID}); listed.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", listed.Error)
	}
	return harness
}

// waitForMetadata waits until the worker published facts for the named turns.
func (h *turnMetadataHistoryHarness) waitForMetadata(t *testing.T, turnIDs ...string) {
	t.Helper()
	pending := map[string]bool{}
	for _, turnID := range turnIDs {
		pending[turnID] = true
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		response := h.metadataList(t, 0, ThreadMetadataListParams{ThreadID: h.threadID})
		if response.Error != nil {
			t.Fatalf("thread/metadata/list error = %+v", response.Error)
		}
		page := response.Result.(*ThreadMetadataListResponse)
		unavailable := map[string]bool{}
		for _, turnID := range page.UnavailableTurnIDs {
			unavailable[turnID] = true
		}
		ready := true
		for turnID := range pending {
			if unavailable[turnID] {
				ready = false
				break
			}
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved metadata never became available: unavailable=%v", page.UnavailableTurnIDs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *turnMetadataHistoryHarness) turnsList(t *testing.T, id int64, params ThreadTurnsListParams) *Response {
	t.Helper()
	request := requestWithParams(t, IntID(id), MethodThreadTurnsList, params)
	request.ConnectionID = "conn-metadata"
	return h.router.Handle(request)
}

func (h *turnMetadataHistoryHarness) metadataList(t *testing.T, id int64, params ThreadMetadataListParams) *Response {
	t.Helper()
	request := requestWithParams(t, IntID(id), MethodThreadMetadataList, params)
	request.ConnectionID = "conn-metadata"
	return h.router.Handle(request)
}

// initializeConnection performs the handshake a client needs before any other
// request, with or without the experimentalApi capability.
func initializeConnection(t *testing.T, router *RuntimeRouter, connectionID string, experimental bool) {
	t.Helper()
	initialize := requestWithParams(t, IntID(100), MethodInitialize, InitializeParams{
		ClientInfo:   ClientInfo{Name: "codex-test", Version: "0.1.0"},
		Capabilities: &InitializeCapabilities{ExperimentalAPI: experimental},
	})
	initialize.ConnectionID = connectionID
	if response := router.Handle(initialize); response.Error != nil {
		t.Fatalf("initialize error = %+v", response.Error)
	}
}
