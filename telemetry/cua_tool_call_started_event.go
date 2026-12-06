package telemetry

import (
	"context"
	"log/slog"
)

// CodexCuaToolCallStartedEventType is Rust's AnalyticsFact::CuaToolCallStarted
// event name (analytics/src/reducer.rs). It is emitted when a Node REPL-backed
// MCP call starts, before its completion event.
const CodexCuaToolCallStartedEventType = "codex_cua_tool_call_started"

// CodexCuaToolCallStartedEventParams mirrors
// analytics/src/events.rs::CodexCuaToolCallStartedEventParams. Field order is
// the serialization order, and it deliberately does not embed
// CodexToolItemEventBase: Rust's started params carry root_turn_id directly
// after turn_id and have no completion-side fields at all. Only turn_trigger is
// skipped when absent; every other Option is serialized as null, exactly like
// Rust's plain `Option` fields.
type CodexCuaToolCallStartedEventParams struct {
	TurnTrigger           *string                      `json:"turn_trigger,omitempty"`
	ThreadID              string                       `json:"thread_id"`
	SessionID             string                       `json:"session_id"`
	TurnID                string                       `json:"turn_id"`
	RootTurnID            *string                      `json:"root_turn_id"`
	ItemID                string                       `json:"item_id"`
	CellID                *string                      `json:"cell_id"`
	ParentCallID          *string                      `json:"parent_call_id"`
	OriginatingResponseID *string                      `json:"originating_response_id"`
	AppServerClient       CodexAppServerClientMetadata `json:"app_server_client"`
	Runtime               CodexRuntimeMetadata         `json:"runtime"`
	ThreadSource          *string                      `json:"thread_source"`
	SubagentSource        *string                      `json:"subagent_source"`
	ParentThreadID        *string                      `json:"parent_thread_id"`
	ToolEventType         *string                      `json:"tool_event_type"`
	StartedAtMS           uint64                       `json:"started_at_ms"`
	MCPServerName         string                       `json:"mcp_server_name"`
	MCPToolName           string                       `json:"mcp_tool_name"`
	PluginID              *string                      `json:"plugin_id"`
	ConnectorID           *string                      `json:"connector_id"`
}

// CodexCuaToolCallStartedEventRequest is the tracked request for one started
// Node REPL-backed MCP call.
type CodexCuaToolCallStartedEventRequest struct {
	EventType   string                             `json:"event_type"`
	EventParams CodexCuaToolCallStartedEventParams `json:"event_params"`
}

// CuaToolCallStartedEventSink publishes the CUA tool-call-started event. It is
// separate from MCPToolCallEventSink because a sink that reports completions
// does not have to observe starts.
type CuaToolCallStartedEventSink interface {
	TrackCodexCuaToolCallStartedEvent(context.Context, CodexCuaToolCallStartedEventRequest)
}

func NewCodexCuaToolCallStartedEvent(params CodexCuaToolCallStartedEventParams) CodexCuaToolCallStartedEventRequest {
	return CodexCuaToolCallStartedEventRequest{EventType: CodexCuaToolCallStartedEventType, EventParams: params}
}

func (c *AnalyticsEventsClient) TrackCodexCuaToolCallStartedEvent(ctx context.Context, event CodexCuaToolCallStartedEventRequest) {
	c.trackEvent(event)
}

func (e *HTTPAnalyticsExporter) TrackCodexCuaToolCallStartedEvent(ctx context.Context, event CodexCuaToolCallStartedEventRequest) {
	if e == nil {
		return
	}
	if err := e.SendTrackEvents(ctx, []any{event}); err != nil {
		slog.Warn("failed to send analytics events request", "error", err)
	}
}
