package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/turn"
)

// Rust analytics/src/reducer.rs::cua_mcp_tool_identity emits the CUA started
// event only for an MCP call whose tool is "js" on a Node REPL-backed server or
// connector. Every other MCP call starts silently on both sides, so the gate is
// part of the contract rather than an optimization.
func TestCuaToolCallStartedEventGatesOnNodeReplJSIdentityLikeRust(t *testing.T) {
	router, sink := newModelAttributionRouter(t)
	const (
		connectionID = "conn-model-attribution"
		threadID     = "thread-cua-start"
		turnID       = "turn-cua-start"
	)
	// The trigger is recorded when the turn starts and must still be reported by
	// an event published later in the turn.
	router.recordAnalyticsTurnTrigger(threadID, turnID, "queue")

	cases := []struct {
		name string
		data map[string]any
		want bool
	}{
		{"node_repl js", map[string]any{"server": "node_repl", "tool": "js"}, true},
		{"cua_repl js", map[string]any{"server": "cua_repl", "tool": "js"}, true},
		{"codex_apps browser connector js", map[string]any{"server": "codex_apps", "tool": "js", "connectorId": "connector_openai_browser"}, true},
		{"codex_apps other connector js", map[string]any{"server": "codex_apps", "tool": "js", "connectorId": "connector_calendar"}, false},
		{"node_repl non-js tool", map[string]any{"server": "node_repl", "tool": "exec"}, false},
		{"plain mcp js", map[string]any{"server": "docs", "tool": "js"}, false},
	}
	for i, tc := range cases {
		item := &ThreadItem{
			ID:   "call-" + string(rune('a'+i)),
			Type: "mcpToolCall",
			Data: tc.data,
		}
		router.emitCUAToolCallStartedAnalyticsEvent(context.Background(), connectionID, threadID, turnID, item)
		if !tc.want {
			assertNoCUAToolCallStartedAnalyticsEvent(t, sink)
			continue
		}
		event := waitForCUAToolCallStartedAnalyticsEvent(t, sink, turnID)
		params := event.EventParams
		if event.EventType != "codex_cua_tool_call_started" {
			t.Fatalf("%s: event type = %q", tc.name, event.EventType)
		}
		if params.ItemID != item.ID {
			t.Fatalf("%s: item id = %q, want %q", tc.name, params.ItemID, item.ID)
		}
		if params.MCPServerName != tc.data["server"] || params.MCPToolName != "js" {
			t.Fatalf("%s: mcp identity = %q/%q", tc.name, params.MCPServerName, params.MCPToolName)
		}
		if params.TurnTrigger == nil || *params.TurnTrigger != "queue" {
			t.Fatalf("%s: turn_trigger = %#v, want queue", tc.name, params.TurnTrigger)
		}
	}
}

// A start event must not be published for a turn whose configuration opted out
// of analytics, matching the completion events gate.
func TestCuaToolCallStartedEventRespectsDisabledAnalyticsLikeRust(t *testing.T) {
	router, sink := newModelAttributionRouter(t)
	const (
		connectionID = "conn-model-attribution"
		threadID     = "thread-cua-disabled"
		turnID       = "turn-cua-disabled"
	)
	params := &turn.TurnStartParams{ThreadID: threadID, Config: map[string]any{"analytics_enabled": false}}
	if err := router.threads.RegisterTurn(threadID, turnID, nil, time.Now().UTC().UnixMilli(), params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	item := &ThreadItem{
		ID:   "call-disabled",
		Type: "mcpToolCall",
		Data: map[string]any{"server": "node_repl", "tool": "js"},
	}
	router.emitCUAToolCallStartedAnalyticsEvent(context.Background(), connectionID, threadID, turnID, item)
	assertNoCUAToolCallStartedAnalyticsEvent(t, sink)
}
