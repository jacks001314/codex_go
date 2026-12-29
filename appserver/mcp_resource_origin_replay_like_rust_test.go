package appserver

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/mcp"
	"codex_go/rollout"
)

func stringPtrReplay(value string) *string { return &value }

func replayLine(t *testing.T, typ string, payload any) rollout.Line {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", typ, err)
	}
	return rollout.Line{Type: typ, Payload: raw}
}

// TestMcpResourceOriginReplayFollowsRolloutOrderLikeRust covers Rust #39192 /
// #70172 cold resume: compaction checkpoints restore when present, later
// events are observed in order, legacy mcp_tool_call_end uses the current turn
// id, failed calls are ignored, and thread rollback drops rolled-back origins.
func TestMcpResourceOriginReplayFollowsRolloutOrderLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	threadID := "thread-replay"

	lines := []rollout.Line{
		replayLine(t, "event_msg", map[string]any{"type": "task_started", "turn_id": "turn-1"}),
		replayLine(t, "event_msg", map[string]any{"type": "item_completed", "turn_id": "turn-1", "item": map[string]any{
			"type": "McpToolCall", "id": "call-widget", "server": "codex_apps", "tool": "show",
			"status": "completed", "arguments": map[string]any{"link_id": "work"},
			"connectorId": "app", "linkId": "work", "mcpAppResourceUri": "ui://widget",
			"result": map[string]any{"content": []any{
				map[string]any{"type": "resource_link", "uri": "package://one", "name": "one"},
			}},
		}}),
		replayLine(t, "compacted", map[string]any{
			"message": "compact",
			"mcp_resource_origins": map[string]any{
				"origins": []any{map[string]any{
					"call_id": "call-checkpoint", "turn_id": "turn-0", "tool": "show",
					"connector_id": "app", "link_id": "work", "uri": "ui://checkpoint",
				}},
				"turns":           []string{"turn-0"},
				"current_turn_id": "turn-0",
			},
		}),
		replayLine(t, "event_msg", map[string]any{"type": "task_started", "turn_id": "turn-2"}),
		// Legacy event: successful, turn id comes from current_turn_id (turn-2).
		replayLine(t, "event_msg", map[string]any{
			"type": "mcp_tool_call_end", "call_id": "call-legacy", "turn_id": "ignored-event-turn",
			"invocation":   map[string]any{"server": "codex_apps", "tool": "show", "arguments": map[string]any{"link_id": "personal"}},
			"connector_id": "app", "link_id": "personal", "mcp_app_resource_uri": "ui://legacy",
			"result": map[string]any{"Ok": map[string]any{"content": []any{map[string]any{"type": "resource_link", "uri": "package://two"}}}},
		}),
		// Failed legacy event must not record anything.
		replayLine(t, "event_msg", map[string]any{
			"type": "mcp_tool_call_end", "call_id": "call-failed",
			"invocation":   map[string]any{"server": "codex_apps", "tool": "show"},
			"connector_id": "app", "link_id": "work", "mcp_app_resource_uri": "ui://failed",
			"result": map[string]any{"Err": "boom"},
		}),
		replayLine(t, "event_msg", map[string]any{"type": "thread_rolled_back", "num_turns": 1}),
	}
	replayMcpResourceOriginsLines(service, threadID, lines)

	checkpoint := service.ResourceOriginCheckpointForThread(threadID)
	if checkpoint == nil {
		t.Fatal("replay produced no origins")
	}
	byCall := map[string]*mcp.McpResourceOrigin{}
	for i := range checkpoint.Origins {
		origin := checkpoint.Origins[i]
		byCall[origin.CallID] = &origin
	}
	if _, ok := byCall["call-widget"]; ok {
		t.Fatal("turn-1 origin should be dropped by rolling back turn-2 (checkpoint turn stack)")
	}
	if origin := byCall["call-checkpoint"]; origin == nil || origin.URI != "ui://checkpoint" {
		t.Fatalf("checkpoint origin = %#v", origin)
	}
	// Legacy event used current_turn_id (turn-2), so rollback removes it too.
	if _, ok := byCall["call-legacy"]; ok {
		t.Fatalf("legacy current-turn origin should be dropped by turn-2 rollback: %#v", byCall)
	}
	// Verify the legacy event assigned the current turn before rollback using a
	// separate reducer run without rollback.
	legacyService := mcp.NewMCPService(nil)
	legacyThread := "thread-legacy-turn"
	legacyLines := []rollout.Line{
		replayLine(t, "event_msg", map[string]any{"type": "task_started", "turn_id": "current-1"}),
		replayLine(t, "event_msg", map[string]any{
			"type": "mcp_tool_call_end", "call_id": "legacy-keep", "turn_id": "ignored-event-turn",
			"invocation":   map[string]any{"server": "codex_apps", "tool": "show"},
			"connector_id": "app", "link_id": "work", "mcp_app_resource_uri": "ui://legacy-keep",
			"result": map[string]any{"Ok": map[string]any{"content": []any{}}},
		}),
	}
	replayMcpResourceOriginsLines(legacyService, legacyThread, legacyLines)
	legacyCheckpoint := legacyService.ResourceOriginCheckpointForThread(legacyThread)
	if legacyCheckpoint == nil || len(legacyCheckpoint.Origins) != 1 || legacyCheckpoint.Origins[0].TurnID == nil || *legacyCheckpoint.Origins[0].TurnID != "current-1" {
		t.Fatalf("legacy current turn origin = %#v", legacyCheckpoint)
	}
	if _, ok := byCall["call-failed"]; ok {
		t.Fatal("failed legacy call must not be remembered")
	}
	if checkpoint.CurrentTurnID == nil || *checkpoint.CurrentTurnID != "turn-0" {
		t.Fatalf("current turn after rollback = %v, want turn-0", checkpoint.CurrentTurnID)
	}
}

func TestMcpResourceOriginReplayNullCheckpointLeavesStateLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	threadID := "thread-null"
	lines := []rollout.Line{
		replayLine(t, "event_msg", map[string]any{"type": "turn_started", "turn_id": "turn-1"}),
		replayLine(t, "event_msg", map[string]any{"type": "item_completed", "turn_id": "turn-1", "item": map[string]any{
			"type": "McpToolCall", "id": "keep", "server": "codex_apps", "tool": "show", "status": "completed",
			"connectorId": "app", "linkId": "work", "mcpAppResourceUri": "ui://widget",
		}}),
		replayLine(t, "compacted", map[string]any{"message": "empty", "mcp_resource_origins": nil}),
	}
	replayMcpResourceOriginsLines(service, threadID, lines)
	checkpoint := service.ResourceOriginCheckpointForThread(threadID)
	if checkpoint == nil || len(checkpoint.Origins) != 1 || checkpoint.Origins[0].CallID != "keep" {
		t.Fatalf("checkpoint = %#v, want preserved widget", checkpoint)
	}
}

func TestMcpResourceOriginLiveObservationAndRevertResetLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	threadID := "thread-live"
	params := map[string]any{
		"type": "mcpToolCall", "id": "live-call", "server": "codex_apps", "tool": "show",
		"status": "completed", "arguments": map[string]any{"link_id": "work"},
		"appContext": map[string]any{"connectorId": "app", "linkId": "work", "resourceUri": "ui://live"},
		"result": map[string]any{"content": []any{
			map[string]any{"type": "resource_link", "uri": "package://live", "name": "live"},
		}},
	}
	wrapped, err := json.Marshal(map[string]any{"type": "item_completed", "turn_id": "turn-live", "item": params})
	if err != nil {
		t.Fatalf("marshal live event: %v", err)
	}
	event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(wrapped)
	if !ok {
		t.Fatal("live item did not decode")
	}
	service.ObserveResourceOriginTurnStartedForThread(threadID, "turn-live")
	applyReplayMcpResourceOriginEvent(service, threadID, event)
	checkpoint := service.ResourceOriginCheckpointForThread(threadID)
	if checkpoint == nil || len(checkpoint.Origins) != 1 || checkpoint.Origins[0].CallID != "live-call" {
		t.Fatalf("live checkpoint = %#v", checkpoint)
	}
	// Reverting resets this thread's store.
	service.ResetResourceOriginsForThread(threadID)
	if got := service.ResourceOriginCheckpointForThread(threadID); got != nil {
		t.Fatalf("origins after reset = %#v", got)
	}
}

func TestDecodeReplayMcpResourceOriginsManualReason(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"type": "item_completed", "turn_id": "t",
		"item": map[string]any{"type": "McpToolCall", "id": "c", "server": "codex_apps", "tool": "x",
			"status": "completed", "result": map[string]any{"isError": true}},
	})
	event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(raw)
	if !ok || event.IsSuccess || !event.IsError {
		t.Fatalf("isError event = %#v, %v", event, ok)
	}
	if strings.TrimSpace(event.TurnID) != "t" {
		t.Fatalf("turn = %q", event.TurnID)
	}
}

func TestObserveRuntimeMcpToolCallItemUsesAppContextLikeRust(t *testing.T) {
	// This helper decodes a ThreadItem payload (camelCase appContext) into the
	// same reducer as rollout replay, preserving raw connector/link ids.
	threadID := "thread-runtime-item"
	item := ThreadItem{
		ID: "call-runtime", Type: "mcpToolCall", Status: "completed",
		Data: map[string]any{
			"server": "codex_apps", "tool": "show", "status": "completed",
			"arguments":         map[string]any{"link_id": "other"},
			"mcpAppResourceUri": "ui://runtime",
			"appContext":        map[string]any{"connectorId": "app", "linkId": "work"},
			"result": map[string]any{"content": []any{
				map[string]any{"type": "resource_link", "uri": "package://runtime"},
			}},
		},
	}
	payload := threadItemPayload(item)
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal thread item payload: %v", err)
	}
	wrapped, err := json.Marshal(map[string]any{"type": "item_completed", "turn_id": "turn-runtime", "item": json.RawMessage(encoded)})
	if err != nil {
		t.Fatalf("marshal wrapped: %v", err)
	}
	event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(wrapped)
	if !ok {
		t.Fatalf("runtime item payload did not decode: %s", encoded)
	}
	service := mcp.NewMCPService(nil)
	applyReplayMcpResourceOriginEvent(service, threadID, event)
	checkpoint := service.ResourceOriginCheckpointForThread(threadID)
	if checkpoint == nil || len(checkpoint.Origins) != 1 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}
	origin := checkpoint.Origins[0]
	if origin.CallID != "call-runtime" || origin.ConnectorID != "app" || origin.LinkID == nil || *origin.LinkID != "work" || !origin.AmbiguousAccount {
		t.Fatalf("origin = %#v", origin)
	}
}
