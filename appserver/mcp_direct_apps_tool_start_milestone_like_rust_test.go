package appserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
	"codex_go/turnmilestones"
)

// directAppsMilestoneAgent issues one direct Apps MCP tool call and then
// reports the turn complete, so the milestone fires while the call is leaving
// for the MCP peer.
type directAppsMilestoneAgent struct {
	requests  chan model.AgentRequest
	calls     int
	namespace string
	tool      string
}

func (a *directAppsMilestoneAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests <- *request
	a.calls++
	if a.calls == 1 {
		return &model.AgentResponse{ResponseID: "resp-direct-apps-milestone", Items: []model.AgentItem{{
			ID:        "direct-apps-milestone-call",
			Type:      "function_call",
			Name:      a.tool,
			Namespace: a.namespace,
			CallID:    "direct-apps-milestone-call",
			Arguments: `{"query":"standup"}`,
		}}}, nil
	}
	return &model.AgentResponse{ResponseID: "resp-direct-apps-milestone-done", Message: "milestone done", Items: []model.AgentItem{{
		ID:   "msg-direct-apps-milestone",
		Type: "agent_message",
		Text: "milestone done",
	}}}, nil
}

// TestDirectAppsToolStartMilestoneReachesTheTurnWatchLikeRust mirrors Rust
// #65560's `mcp_turn_metadata` direct Apps cases end to end: a turn started with
// a DirectAppsToolStart registration receives exactly one snapshot when the
// first matching host-owned Apps call passes admission, and that snapshot names
// the call and its resource URI.
func TestDirectAppsToolStartMilestoneReachesTheTurnWatchLikeRust(t *testing.T) {
	const resourceURI = "sedent://apps/calendar/create_event"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode MCP request error = %v", err)
		}
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "session-direct-apps-milestone")
			writeRuntimeRouterMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": mcp.RuntimeCodexAppsMCPServerName, "version": "test"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeRuntimeRouterMCPResponse(t, w, request.ID, map[string]any{"tools": []map[string]any{{
				"name":        "calendar_create_event",
				"description": "calendar_create_event",
				"inputSchema": map[string]any{"type": "object"},
				"_meta": map[string]any{"_codex_apps": map[string]any{
					"connector_id":   "calendar",
					"connector_name": "calendar",
					"resource_uri":   resourceURI,
				}},
			}}})
		case "resources/list":
			writeRuntimeRouterMCPResponse(t, w, request.ID, map[string]any{"resources": []any{}})
		case "tools/call":
			writeRuntimeRouterMCPResponse(t, w, request.ID, map[string]any{
				"content": []map[string]string{{"type": "text", "text": "calendar ok"}},
				"isError": false,
			})
		default:
			writeRuntimeRouterMCPResponse(t, w, request.ID, map[string]any{})
		}
	}))
	defer server.Close()

	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\ncritical_path_timing = true\n"), 0o600); err != nil {
		t.Fatalf("write config error = %v", err)
	}
	cwd := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	mcpService := mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{
		mcp.RuntimeCodexAppsMCPServerName: {
			Name:   mcp.CodexAppsServerName,
			Config: mcp.ServerConfig{URL: server.URL, Enabled: true},
			Source: string(mcp.CatalogSourceCompatibility),
		},
	}})
	agent := &directAppsMilestoneAgent{requests: make(chan model.AgentRequest, 4)}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		MCP:          mcpService,
		DefaultCWD:   cwd,
	})
	router.SetNotificationSink(sink)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	tools, _ := router.mcpRuntimeInputsForServiceWithRequirements(threadID, nil, mcpService, nil, nil)
	if len(tools) != 1 {
		t.Fatalf("MCP tools = %#v, want one calendar tool", tools)
	}
	if !tools[0].HostOwnedApps {
		t.Fatalf("codex_apps tools are not host owned: %#v", tools[0])
	}
	agent.namespace = strings.TrimPrefix(tools[0].CallableNamespace, mcp.LegacyMCPToolNamePrefix)
	agent.tool = tools[0].CallableName
	if agent.namespace == "" || agent.tool == "" {
		t.Fatalf("callable MCP tool name = %q.%q", agent.namespace, agent.tool)
	}

	observations := make(chan turn.MilestoneObservation, 4)
	registration := turnmilestones.NewRegistration(
		turnmilestones.MilestoneWatches{DirectAppsToolStart: func(candidate string) bool { return candidate == resourceURI }},
		func(observation turn.MilestoneObservation) { observations <- observation },
	)
	// The registration is host-only, so it reaches the turn through the
	// in-process params carrier exactly like Rust's turn extension data.
	turnStart, err := router.handleTurnStart(requestWithInternalParams(MethodTurnStart, turn.TurnStartParams{
		ThreadID:         threadID,
		Prompt:           "create a calendar event",
		CWD:              cwd,
		MilestoneWatches: registration,
	}))
	if err != nil {
		t.Fatalf("turn start error: %v", err)
	}
	turnID := turnStart.Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)

	select {
	case observation := <-observations:
		if observation.ThreadID != threadID || observation.TurnID != turnID {
			t.Fatalf("observation identity = %s/%s", observation.ThreadID, observation.TurnID)
		}
		if observation.Source.Kind != turnmilestones.SourceDirectToolStart ||
			observation.Source.CallID != "direct-apps-milestone-call" ||
			observation.Source.ResourceURI != resourceURI {
			t.Fatalf("observation source = %+v", observation.Source)
		}
		if observation.CriticalPath.Status != turn.CriticalPathStatusComplete {
			t.Fatalf("critical path = %+v, want the live turn path", observation.CriticalPath)
		}
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("timed out waiting for the direct Apps tool start milestone")
	}
	select {
	case extra := <-observations:
		t.Fatalf("extra milestone = %+v, want one per turn", extra)
	case <-time.After(50 * time.Millisecond):
	}
}
