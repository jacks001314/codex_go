package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

type mcpRequirementsMockServer struct {
	server *httptest.Server

	mu                 sync.Mutex
	holdNextInitialize bool
	reconnectStarted   chan struct{}
	reconnectRelease   chan struct{}
	reconnectOnce      sync.Once
	toolName           string
}

func newMCPRequirementsMockServer(t *testing.T, toolName string) *mcpRequirementsMockServer {
	t.Helper()
	m := &mcpRequirementsMockServer{
		toolName:         toolName,
		reconnectStarted: make(chan struct{}),
		reconnectRelease: make(chan struct{}),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(rpc.ID) == 0 || string(rpc.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch rpc.Method {
		case "initialize":
			m.mu.Lock()
			hold := m.holdNextInitialize
			if hold {
				m.holdNextInitialize = false
			}
			m.mu.Unlock()
			if hold {
				m.reconnectOnce.Do(func() { close(m.reconnectStarted) })
				<-m.reconnectRelease
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "mcp-req-test")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "requirements", "version": "test"},
				},
			})
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc.ID,
				"result": map[string]any{
					"tools": []any{map[string]any{
						"name":        m.toolName,
						"description": "test tool",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{},
			})
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mcpRequirementsMockServer) holdInitialize() {
	m.mu.Lock()
	m.holdNextInitialize = true
	m.mu.Unlock()
}

func (m *mcpRequirementsMockServer) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.reconnectRelease:
	default:
		close(m.reconnectRelease)
	}
}

type mcpRequirementsAgent struct {
	mu        sync.Mutex
	requests  []*model.AgentRequest
	onRequest func(int)
	resultCh  chan int
}

func (a *mcpRequirementsAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.mu.Lock()
	index := len(a.requests) + 1
	a.requests = append(a.requests, request)
	a.mu.Unlock()
	if a.resultCh != nil {
		select {
		case a.resultCh <- index:
		default:
		}
	}
	if a.onRequest != nil {
		a.onRequest(index)
	}
	return &model.AgentResponse{
		ResponseID: fmt.Sprintf("resp-%d", index),
		Message:    fmt.Sprintf("answer %d", index),
		Items: []model.AgentItem{{
			ID:   fmt.Sprintf("msg-%d", index),
			Type: "message",
			Text: fmt.Sprintf("answer %d", index),
		}},
	}, nil
}

func (a *mcpRequirementsAgent) snapshot() []*model.AgentRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*model.AgentRequest(nil), a.requests...)
}

func mcpToolNamesFromRequest(request *model.AgentRequest) []string {
	if request == nil {
		return nil
	}
	out := []string{}
	for _, raw := range request.Tools {
		toolDef, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name := strings.TrimSpace(stringFromAny(toolDef["name"])); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func rememberedMCPToolNames(inputs rememberedTurnToolInputs) []string {
	if inputs.options == nil {
		return nil
	}
	out := make([]string, 0, len(inputs.options.MCPTools))
	for _, info := range inputs.options.MCPTools {
		out = append(out, info.Tool.Name)
	}
	return out
}

func rememberedMCPToolsContain(inputs rememberedTurnToolInputs, want string) bool {
	for _, name := range rememberedMCPToolNames(inputs) {
		if strings.Contains(name, want) {
			return true
		}
	}
	return false
}

func mcpRequirementsTestModelService() *model.ModelService {
	info := model.ModelInfo{
		Slug:           "gpt-test",
		DisplayName:    "gpt-test",
		Visibility:     model.VisibilityVisible,
		SupportedInAPI: true,
		ToolMode:       model.ToolModeDirect,
		ContextWindow:  200000,
	}
	return model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{
		Models: []model.ModelInfo{info},
	}))
}

func configWithMCPRequirements(t *testing.T, serverURLs map[string]string) map[string]any {
	t.Helper()
	servers := map[string]any{}
	for name, rawURL := range serverURLs {
		servers[name] = map[string]any{
			"url":     rawURL,
			"enabled": true,
		}
	}
	return map[string]any{
		"mcp_optional_startup_grace_ms": int64(50),
		"mcp_servers":                   servers,
		"features":                      map[string]any{"tool_search": false},
	}
}

// Rust #70088: an initial MCP requirement must survive the final flush. A steer
// accepted during the flush (without a new MCP mention) still waits for the
// server reconnect before the following sampling request is issued.
func TestFinalFlushSteerWaitsForInitialMCPRequirementReconnectLikeRust(t *testing.T) {
	calendar := newMCPRequirementsMockServer(t, "calendar_create_event")
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	agent := &mcpRequirementsAgent{resultCh: make(chan int, 4)}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		SteerMailbox: turn.NewSteerMailbox(),
		Models:       mcpRequirementsTestModelService(),
		Config:       config.NewConfigService(t.TempDir()),
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)

	config := configWithMCPRequirements(t, map[string]string{"calendar": calendar.server.URL})

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir(), Prompt: "use calendar"}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	var hookOnce sync.Once
	router.turnFinishHook = func(hookThreadID string, hookTurnID string) {
		hookOnce.Do(func() {
			calendar.holdInitialize()
			cfg, cfgErr := router.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: hookThreadID, Config: config})
			if cfgErr != nil {
				t.Errorf("effectiveConfigForTurn() error = %v", cfgErr)
			}
			service := router.mcpServiceForThread(hookThreadID, cfg)
			service.Refresh()
			response := router.Handle(requestWithParams(t, IntID(3), MethodTurnSteer, turn.TurnSteerParams{
				ThreadID:       hookThreadID,
				ExpectedTurnID: hookTurnID,
				Prompt:         "second",
			}))
			if response.Error != nil {
				t.Errorf("turn/steer during finish window failed: %+v", response.Error)
			}
		})
	}

	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "use [$calendar](mcp://calendar)",
		Model:    "gpt-test",
		Config:   config,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID

	select {
	case <-calendar.reconnectStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("calendar reconnect did not start after the finish-window steer")
	}

	time.Sleep(200 * time.Millisecond)
	if requests := agent.snapshot(); len(requests) != 1 {
		t.Fatalf("sampling attempts before reconnect = %d, want 1 (second request must wait for calendar)", len(requests))
	}

	calendar.release()
	select {
	case <-agent.resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("second sampling attempt did not start after calendar reconnected")
	}

	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	requests := agent.snapshot()
	if len(requests) != 2 {
		t.Fatalf("sampling attempts = %d, want 2", len(requests))
	}
	inputs, ok := router.rememberedTurnToolInputs(threadID, turnID)
	if !ok {
		t.Fatal("remembered tool inputs missing after turn completion")
	}
	if !rememberedMCPToolsContain(inputs, "calendar_create_event") {
		t.Fatalf("remembered MCP tools = %#v, want calendar_create_event", rememberedMCPToolNames(inputs))
	}
	// tool_search defers MCP tools; the second request must at least expose the
	// search entry that can reach the reconnected calendar tool.
	if requests[1] != nil && len(requests[1].Tools) == 0 {
		t.Fatalf("second sampling tools = %#v, want deferred tool_search entry", mcpToolNamesFromRequest(requests[1]))
	}
}

// Rust #70068: a steer that introduces a new MCP mention adds its startup
// requirement to the live turn, and the following sampling attempt waits for
// that newly required server as well.
func TestSteerAddsMCPRequirementToActiveTurnLikeRust(t *testing.T) {
	first := newMCPRequirementsMockServer(t, "first_tool")
	late := newMCPRequirementsMockServer(t, "late_tool")
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	agent := &mcpRequirementsAgent{resultCh: make(chan int, 4)}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		SteerMailbox: turn.NewSteerMailbox(),
		Models:       mcpRequirementsTestModelService(),
		Config:       config.NewConfigService(t.TempDir()),
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)

	config := configWithMCPRequirements(t, map[string]string{"first": first.server.URL, "late": late.server.URL})

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir(), Prompt: "start"}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	var hookOnce sync.Once
	router.turnFinishHook = func(hookThreadID string, hookTurnID string) {
		hookOnce.Do(func() {
			late.holdInitialize()
			cfg, cfgErr := router.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: hookThreadID, Config: config})
			if cfgErr != nil {
				t.Errorf("effectiveConfigForTurn() error = %v", cfgErr)
			}
			service := router.mcpServiceForThread(hookThreadID, cfg)
			service.Refresh()
			response := router.Handle(requestWithParams(t, IntID(3), MethodTurnSteer, turn.TurnSteerParams{
				ThreadID:       hookThreadID,
				ExpectedTurnID: hookTurnID,
				Prompt:         "also use mcp://late",
			}))
			if response.Error != nil {
				t.Errorf("turn/steer during finish window failed: %+v", response.Error)
			}
		})
	}

	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "use [$first](mcp://first)",
		Model:    "gpt-test",
		Config:   config,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID

	select {
	case <-late.reconnectStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("late MCP reconnect did not start after the steer added its requirement")
	}
	time.Sleep(200 * time.Millisecond)
	if requests := agent.snapshot(); len(requests) != 1 {
		t.Fatalf("sampling attempts before late reconnect = %d, want 1", len(requests))
	}

	late.release()
	select {
	case <-agent.resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("second sampling attempt did not start after late reconnected")
	}
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	requests := agent.snapshot()
	if len(requests) != 2 {
		t.Fatalf("sampling attempts = %d, want 2", len(requests))
	}
	inputs, ok := router.rememberedTurnToolInputs(threadID, turnID)
	if !ok {
		t.Fatal("remembered tool inputs missing after turn completion")
	}
	if !rememberedMCPToolsContain(inputs, "first_tool") || !rememberedMCPToolsContain(inputs, "late_tool") {
		t.Fatalf("remembered MCP tools = %#v, want both first_tool and late_tool", rememberedMCPToolNames(inputs))
	}
}

func TestTurnMCPRequirementsAccumulateDedupeAndClone(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	threadID := "thread-mcp-req"
	turnID := "turn-mcp-req"
	if err := router.threads.RegisterTurn(threadID, turnID, nil, time.Now().UnixMilli(), &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	router.recordTurnMCPRequirements(threadID, turnID, []string{"calendar", "first"}, []string{"plugin-b"}, false)
	router.recordTurnMCPRequirements(threadID, turnID, []string{"first", "late"}, []string{"plugin-a", "plugin-b"}, true)
	active := router.threads.ActiveTurn(threadID)
	if active == nil {
		t.Fatal("ActiveTurn() = nil")
	}
	if !reflect.DeepEqual(active.RequiredMCPServers, []string{"calendar", "first", "late"}) {
		t.Fatalf("RequiredMCPServers = %#v", active.RequiredMCPServers)
	}
	if !reflect.DeepEqual(active.RequiredPlugins, []string{"plugin-a", "plugin-b"}) {
		t.Fatalf("RequiredPlugins = %#v", active.RequiredPlugins)
	}
	if active.MCPPlanRevision != 1 {
		t.Fatalf("MCPPlanRevision = %d, want 1", active.MCPPlanRevision)
	}
	active.RequiredMCPServers[0] = "mutated"
	wanted := router.threads.ActiveTurn(threadID).RequiredMCPServers
	if wanted[0] != "calendar" {
		t.Fatalf("ActiveTurn clone aliases the active requirement slice: %#v", wanted)
	}
}

func TestTurnMCPRequirementsSkippedForGuardianTurns(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	threadID := "thread-guardian-req"
	turnID := "turn-guardian-req"
	if err := router.threads.RegisterTurn(threadID, turnID, nil, time.Now().UnixMilli(), &turn.TurnStartParams{
		ThreadID: threadID, Originator: "guardian",
	}); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	router.recordTurnMCPRequirements(threadID, turnID, []string{"calendar"}, nil, true)
	active := router.threads.ActiveTurn(threadID)
	if len(active.RequiredMCPServers) != 0 || active.MCPPlanRevision != 0 {
		t.Fatalf("guardian turn recorded MCP requirements: %#v", active)
	}
}

func TestSteerUserTextFromInputItems(t *testing.T) {
	items := []any{
		map[string]any{"type": "message", "role": "developer", "content": "mcp://developer-only"},
		map[string]any{"type": "message", "role": "user", "content": []map[string]any{
			{"type": "input_text", "text": "use mcp://late"},
		}},
	}
	if got := steerUserTextFromInputItems(items); got != "use mcp://late" {
		t.Fatalf("steerUserTextFromInputItems() = %q", got)
	}
}
