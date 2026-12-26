package appserver

import (
	"testing"

	"codex_go/model"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func TestAppInvocationForToolSearchFallsBackToArgumentsJSON(t *testing.T) {
	item := &model.AgentItem{
		ID:        "search-1",
		Type:      "tool_search_call",
		CallID:    "search-1",
		Execution: "client",
		Arguments: `{"query":"oversized deferred tool","limit":5}`,
	}
	invocation := appInvocationForAgentItem(item)
	if invocation == nil {
		t.Fatal("appInvocationForAgentItem() = nil")
	}
	if invocation.Payload.Kind != tool.PayloadToolSearch {
		t.Fatalf("payload kind = %q, want %q", invocation.Payload.Kind, tool.PayloadToolSearch)
	}
	if invocation.Payload.Search["query"] != "oversized deferred tool" {
		t.Fatalf("payload search = %#v, want parsed Arguments JSON", invocation.Payload.Search)
	}
	if got := limitFromAnyForTest(invocation.Payload.Search["limit"]); got != 5 {
		t.Fatalf("payload search limit = %#v, want 5", invocation.Payload.Search["limit"])
	}

	// An explicit Search map still wins over Arguments.
	decoded := &model.AgentItem{
		ID: "search-2", Type: "tool_search_call", CallID: "search-2",
		Search: map[string]any{"query": "decoded"}, Arguments: `{"query":"raw"}`,
	}
	if got := appInvocationForAgentItem(decoded); got == nil || got.Payload.Search["query"] != "decoded" {
		t.Fatalf("explicit Search was not preferred: %#v", got)
	}
}

func limitFromAnyForTest(value any) int {
	switch typed := value.(type) {
	case int:
		return typed
	case float64:
		return int(typed)
	default:
		return 0
	}
}

func TestAppCallItemExistsFindsFallbackCallIDInData(t *testing.T) {
	store := session.NewStore(t.TempDir())
	createRecord(t, store, "thread-call-identity", fixedTime())
	now := fixedTime()
	record, err := store.Read("thread-call-identity", true, true)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	record.Items = append(record.Items, session.Item{
		ID:        "tool-call-turn-1-call-data",
		Type:      "function_call",
		CallID:    "", // identity lives only in Data, like legacy/raw projections
		Text:      `{"command":"git status"}`,
		Data:      map[string]any{"call_id": "call-data", "name": "shell"},
		Metadata:  map[string]any{"turnId": "turn-1"},
		CreatedAt: now,
	})
	if err := store.Save(record); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	rec := router.newAppTurnItemRecorder("thread-call-identity", "turn-1", now)
	if rec == nil {
		t.Fatal("newAppTurnItemRecorder() = nil")
	}
	if !rec.callItemExists("call-data", "function_call") {
		t.Fatal("callItemExists() did not find the fallback Data call_id")
	}

	// Recording the same call at dispatch must backfill rather than append.
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-data",
			ToolName: tool.PlainName("shell"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"command":"git status"}`},
		},
		StartedAt: now,
	}
	rec.recordToolCallRecorded(execution.Invocation, now)
	stored, err := store.Read("thread-call-identity", true, true)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	calls := 0
	for i := range stored.Items {
		item := stored.Items[i]
		if item.Type != "function_call" {
			continue
		}
		calls++
	}
	if calls != 1 {
		t.Fatalf("function_call items = %d, want 1 (backfilled in place): %#v", calls, stored.Items)
	}
}
