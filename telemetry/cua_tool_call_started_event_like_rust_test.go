package telemetry

import (
	"encoding/json"
	"strings"
	"testing"
)

// Rust analytics/src/events.rs::CodexCuaToolCallStartedEventParams is a
// start-only event. turn_trigger is the first field and is skipped when absent;
// every other Option serializes as null. This pins the order because a drifted
// field order changes the recorded payloads the Rust and Go clients emit.
func TestCuaToolCallStartedEventWireShapeLikeRust(t *testing.T) {
	params := CodexCuaToolCallStartedEventParams{
		ThreadID:        "thread-1",
		SessionID:       "session-1",
		TurnID:          "turn-1",
		ItemID:          "item-1",
		StartedAtMS:     1500,
		MCPServerName:   "node_repl",
		MCPToolName:     "js",
		AppServerClient: CodexAppServerClientMetadata{ProductClientID: "codex_cli_go"},
	}
	encoded, err := json.Marshal(NewCodexCuaToolCallStartedEvent(params))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(encoded)
	if !strings.HasPrefix(wire, `{"event_type":"codex_cua_tool_call_started","event_params":{`) {
		t.Fatalf("event header = %s", wire)
	}
	if strings.Contains(wire, `"turn_trigger"`) {
		t.Fatalf("absent turn_trigger must stay off the wire: %s", wire)
	}
	for _, null := range []string{`"root_turn_id":null`, `"cell_id":null`, `"parent_call_id":null`, `"originating_response_id":null`, `"thread_source":null`, `"subagent_source":null`, `"parent_thread_id":null`, `"tool_event_type":null`, `"plugin_id":null`, `"connector_id":null`} {
		if !strings.Contains(wire, null) {
			t.Fatalf("missing %s in %s", null, wire)
		}
	}
	order := []string{
		`"thread_id"`, `"session_id"`, `"turn_id"`, `"root_turn_id"`, `"item_id"`,
		`"cell_id"`, `"parent_call_id"`, `"originating_response_id"`,
		`"app_server_client"`, `"runtime"`, `"thread_source"`, `"subagent_source"`,
		`"parent_thread_id"`, `"tool_event_type"`, `"started_at_ms"`,
		`"mcp_server_name"`, `"mcp_tool_name"`, `"plugin_id"`, `"connector_id"`,
	}
	previous := -1
	for _, key := range order {
		index := strings.Index(wire, key)
		if index < 0 {
			t.Fatalf("missing %s in %s", key, wire)
		}
		if index <= previous {
			t.Fatalf("%s is out of Rust field order in %s", key, wire)
		}
		previous = index
	}
}

func TestCuaToolCallStartedEventCarriesTurnTriggerFirstLikeRust(t *testing.T) {
	trigger := "queue"
	encoded, err := json.Marshal(NewCodexCuaToolCallStartedEvent(CodexCuaToolCallStartedEventParams{
		TurnTrigger:   &trigger,
		ThreadID:      "thread-1",
		SessionID:     "session-1",
		TurnID:        "turn-1",
		ItemID:        "item-1",
		StartedAtMS:   1500,
		MCPServerName: "node_repl",
		MCPToolName:   "js",
	}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(encoded)
	if !strings.Contains(wire, `"turn_trigger":"queue"`) {
		t.Fatalf("turn_trigger missing: %s", wire)
	}
	if strings.Index(wire, `"turn_trigger"`) > strings.Index(wire, `"thread_id"`) {
		t.Fatalf("turn_trigger must be the first event_params field, got %s", wire)
	}
}
