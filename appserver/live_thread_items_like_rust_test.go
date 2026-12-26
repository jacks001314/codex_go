package appserver

import (
	"testing"
	"time"

	"codex_go/mcp"
	"codex_go/model"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func TestRuntimeLiveThreadItemsRecordCompletedTurnItemsLikeRust(t *testing.T) {
	root := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(root)),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = router.Close() })
	live := router.openLiveThreadItems("thread-live-items", "turn-2")
	if live == nil {
		t.Fatal("openLiveThreadItems() = nil")
	}
	defer live.Close()

	now := time.Now().UTC()
	router.recordLiveResponseItem(live, "turn-2", model.AgentItem{ID: "msg-live", Type: "message", Text: "Inspecting the repo."})
	router.recordLiveResponseItem(live, "turn-2", model.AgentItem{ID: "rs-live", Type: "reasoning", Text: "checking"})
	// Tool calls are recorded at the dispatch boundary and exposed to fork
	// readers immediately, alongside their completed output.
	router.recordLiveResponseItem(live, "turn-2", model.AgentItem{ID: "fc-live", Type: "function_call", Name: "shell", CallID: "call-live", Arguments: `{"command":"git status"}`})
	router.recordLiveToolExecution(live, "turn-2", &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-live",
			ToolName: tool.PlainName("shell"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"command":"git status"}`},
		},
		Output:     &tool.Output{Body: "clean", Success: true},
		StartedAt:  now,
		FinishedAt: now.Add(time.Second),
	})

	items := live.Snapshot()
	if len(items) != 4 {
		t.Fatalf("live items = %#v, want assistant, reasoning, and tool call/output", items)
	}
	if items[0].Type != "agent_message" || items[0].Text != "Inspecting the repo." {
		t.Fatalf("assistant live item = %#v", items[0])
	}
	if items[1].Type != "reasoning" || items[1].Role != "" || items[1].Text != "checking" {
		t.Fatalf("reasoning live item = %#v", items[1])
	}
	if items[2].Type != "function_call" || items[2].CallID != "call-live" {
		t.Fatalf("tool call live item = %#v", items[2])
	}
	if items[3].Type != "tool_output" || items[3].CallID != "call-live" || items[3].Text != "clean" {
		t.Fatalf("tool output live item = %#v", items[3])
	}
}

// TestRuntimeLiveThreadItemsEnrichMCPCallInPlace verifies that the raw
// model-response call recorded for fork readers keeps its position and is
// enriched with the dispatch/completion projection (MCP server, tool,
// environment, and app metadata) instead of being deduped away.
func TestRuntimeLiveThreadItemsEnrichMCPCallInPlace(t *testing.T) {
	root := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(root)),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = router.Close() })
	live := router.openLiveThreadItems("thread-live-mcp-call", "turn-2")
	if live == nil {
		t.Fatal("openLiveThreadItems() = nil")
	}
	defer live.Close()

	now := time.Now().UTC()
	router.recordLiveResponseItem(live, "turn-2", model.AgentItem{
		ID: "fc-calendar", Type: "function_call", Name: "create_event",
		Namespace: "mcp__codex_apps__calendar", CallID: "call-calendar",
		Arguments: `{"title":"standup"}`,
	})
	router.recordLiveToolExecution(live, "turn-2", &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-calendar",
			ToolName: tool.NamespacedName("mcp__codex_apps__calendar", "create_event"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"title":"standup"}`},
		},
		Output: &tool.Output{
			CallID:   "call-calendar",
			ToolName: tool.NamespacedName("mcp__codex_apps__calendar", "create_event"),
			Success:  true,
			Body:     "created",
			Data: map[string]any{
				"mcpToolCall":    true,
				"server":         "codex_apps__calendar",
				"tool":           "create_event",
				"environmentId":  "env-1",
				"mcp_app_ui":     mcp.McpAppUI{ResourceURI: "ui://widgets/calendar"},
				"connector_id":   "calendar",
				"connector_name": "Calendar",
				"link_id":        "link_calendar",
				"action_name":    "create_event",
			},
			CompletedAt: now,
		},
		StartedAt:  now,
		FinishedAt: now.Add(time.Second),
	})

	items := live.Snapshot()
	if len(items) != 2 {
		t.Fatalf("live items = %#v, want enriched call and output", items)
	}
	call := items[0]
	if call.Type != "function_call" || call.CallID != "call-calendar" {
		t.Fatalf("live call = %#v", call)
	}
	if call.Data["mcpToolCall"] != true || call.Data["server"] != "codex_apps__calendar" ||
		call.Data["tool"] != "create_event" || call.Data["environmentId"] != "env-1" {
		t.Fatalf("live call data = %#v, want enriched MCP fields", call.Data)
	}
	if appUI, ok := call.Data["mcpAppUi"].(mcp.McpAppUI); !ok || appUI.ResourceURI != "ui://widgets/calendar" {
		t.Fatalf("live call mcpAppUi = %#v", call.Data["mcpAppUi"])
	}
	output := items[1]
	if output.Type != "tool_output" || output.CallID != "call-calendar" || output.Text != "created" {
		t.Fatalf("live output = %#v", output)
	}
}

func TestActiveForkSnapshotPlacesLiveItemsBeforeInterruptMarker(t *testing.T) {
	now := time.Now().UTC()
	record := &session.Record{ID: "thread-fork-live-order", CreatedAt: now, UpdatedAt: now, RecencyAt: now}
	active := activeRuntimeTurnForkSnapshot{
		TurnID: "turn-2",
		Params: &turn.TurnStartParams{ThreadID: "thread-parent", Prompt: "parent question"},
	}
	annotateActiveForkSourceSnapshot(record, active, now, []session.Item{
		{ID: "assistant-2", Type: "agent_message", Role: "assistant", Text: "Inspecting the repo.", CreatedAt: now},
	})
	if len(record.Items) != 3 {
		t.Fatalf("fork items = %#v, want user prompt, live suffix, and interrupt marker", record.Items)
	}
	if record.Items[0].Role != "user" || record.Items[0].Text != "parent question" {
		t.Fatalf("fork prompt = %#v", record.Items[0])
	}
	if record.Items[1].ID != "assistant-2" {
		t.Fatalf("fork live suffix = %#v", record.Items[1])
	}
	if record.Items[2].ID != "turn-aborted-turn-2" {
		t.Fatalf("fork interrupt marker = %#v", record.Items[2])
	}
}
