package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
)

// The app-server emits the tool-result record pair beside the tool-call metrics:
// the diagnostic log record reaches a configured OTLP logs endpoint with the
// scope = target shape, and the trace-safe event lands on the span the call ran
// inside.
func TestToolResultRecordsReachThePipelines(t *testing.T) {
	logBodies := make(chan map[string]any, 1)
	traceBodies := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		target := logBodies
		if strings.HasSuffix(request.URL.Path, "/v1/traces") {
			target = traceBodies
		}
		select {
		case target <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	home := t.TempDir()
	configToml := fmt.Sprintf(
		"[otel.exporter.otlp-http]\nendpoint = %q\nprotocol = \"json\"\n\n[otel.trace_exporter.otlp-http]\nendpoint = %q\nprotocol = \"json\"\n",
		server.URL+"/v1/logs",
		server.URL+"/v1/traces",
	)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("WriteFile config.toml error = %v", err)
	}

	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
	provider := router.currentOtelProvider()
	if provider == nil || provider.Logs() == nil || provider.Tracer() == nil {
		t.Fatal("the OTLP provider was not built with both pipelines")
	}

	started := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	span := provider.Tracer().StartSpan("run_turn", nil)
	router.emitToolResultRecords(telemetry.WithSpan(context.Background(), span), "thread-1", &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-1",
			ToolName: tool.NamespacedName("mcp__example", "shell"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"ls"}`},
		},
		Output: &tool.Output{Success: true, Body: "out"},
		TelemetryTags: map[string]string{
			"mcp_server":        "internal-mcp",
			"mcp_server_origin": "stdio",
		},
		StartedAt:  started,
		FinishedAt: started.Add(42 * time.Millisecond),
	})
	span.End()
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	select {
	case payload := <-logBodies:
		scopeLogs := payload["resourceLogs"].([]any)[0].(map[string]any)["scopeLogs"].([]any)
		if len(scopeLogs) != 1 {
			t.Fatalf("scope logs = %#v", scopeLogs)
		}
		scoped := scopeLogs[0].(map[string]any)
		if name := scoped["scope"].(map[string]any)["name"]; name != "codex_otel.log_only" {
			t.Fatalf("scope = %#v", name)
		}
		records := scoped["logRecords"].([]any)
		if len(records) != 1 {
			t.Fatalf("log records = %#v", records)
		}
		record := records[0].(map[string]any)
		attributes := map[string]string{}
		for _, entry := range record["attributes"].([]any) {
			attribute := entry.(map[string]any)
			attributes[attribute["key"].(string)] = attribute["value"].(map[string]any)["stringValue"].(string)
		}
		for key, want := range map[string]string{
			"event.name":        "codex.tool_result",
			"tool_name":         "shell",
			"tool_namespace":    "mcp__example",
			"call_id":           "call-1",
			"duration_ms":       "42",
			"success":           "true",
			"output_truncated":  "false",
			"arguments":         `{"cmd":"ls"}`,
			"output":            "out",
			"mcp_server":        "internal-mcp",
			"mcp_server_origin": "stdio",
			"conversation.id":   "thread-1",
		} {
			if got := attributes[key]; got != want {
				t.Fatalf("log attribute %s = %q, want %q", key, got, want)
			}
		}
		if attributes["app.version"] == "" {
			t.Fatalf("log record has no app.version: %#v", attributes)
		}
		if _, ok := record["body"]; ok {
			t.Fatalf("record body = %#v", record["body"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the OTLP logs endpoint did not receive the tool-result record")
	}

	select {
	case payload := <-traceBodies:
		spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
		if len(spans) != 1 || spans[0].(map[string]any)["name"] != "run_turn" {
			t.Fatalf("spans = %#v", spans)
		}
		events := spans[0].(map[string]any)["events"].([]any)
		if len(events) != 1 {
			t.Fatalf("span events = %#v", events)
		}
		event := events[0].(map[string]any)
		if event["name"] != "codex.tool_result" {
			t.Fatalf("span event = %#v", event)
		}
		attributes := map[string]string{}
		for _, entry := range event["attributes"].([]any) {
			attribute := entry.(map[string]any)
			attributes[attribute["key"].(string)] = attribute["value"].(map[string]any)["stringValue"].(string)
		}
		for key, want := range map[string]string{
			"event.name":        "codex.tool_result",
			"target":            "codex_otel.trace_safe",
			"tool_name":         "shell",
			"tool_namespace":    "mcp__example",
			"arguments_length":  "12",
			"output_length":     "3",
			"output_line_count": "1",
			"tool_origin":       "mcp",
			"mcp_tool":          "true",
		} {
			if got := attributes[key]; got != want {
				t.Fatalf("span event attribute %s = %q, want %q", key, got, want)
			}
		}
		if _, ok := attributes["arguments"]; ok {
			t.Fatalf("span event leaked the arguments: %#v", attributes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the OTLP traces endpoint did not receive the span")
	}
}

// The session metadata carries the conversation identity and the model the
// session runs, and falls back to the root agent path like Rust's agent_name
// metadata.
func TestSessionTelemetryMetadataForThread(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	metadata := router.sessionTelemetryMetadataForThread("thread-1")
	if metadata.ConversationID != "thread-1" {
		t.Fatalf("metadata = %#v", metadata)
	}
	if metadata.AppVersion == "" {
		t.Fatalf("metadata = %#v", metadata)
	}
	if metadata.AgentName != "/root" {
		t.Fatalf("agent name = %q", metadata.AgentName)
	}
	if metadata.Slug != metadata.Model {
		t.Fatalf("slug = %q model = %q", metadata.Slug, metadata.Model)
	}
	if metadata.SessionSource != string(SessionSourceVsCode) {
		t.Fatalf("session source = %q, want %q", metadata.SessionSource, SessionSourceVsCode)
	}
}

func TestSessionTelemetryServiceNameAndSourceFromThreadRecordLikeRust(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		Config:       config.NewConfigService(home),
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(home, "sessions"))),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	serviceName := "codex_work_desktop"
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:         cwd,
		Model:       "gpt-5.4",
		ServiceName: &serviceName,
	}))
	if start.Error != nil {
		t.Fatalf("thread/start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	metadata := router.sessionTelemetryMetadataForThread(threadID)
	if metadata.ServiceName != serviceName {
		t.Fatalf("service name = %q, want %q (metadata=%#v)", metadata.ServiceName, serviceName, metadata)
	}
	if metadata.SessionSource != string(SessionSourceVsCode) {
		t.Fatalf("session source = %q, want %q", metadata.SessionSource, SessionSourceVsCode)
	}
	if metadata.Model != "gpt-5.4" || metadata.Slug != "gpt-5.4" {
		t.Fatalf("model metadata = %#v", metadata)
	}
	withoutServiceName := router.sessionTelemetryMetadataForThread("missing-thread")
	if withoutServiceName.ServiceName != "" {
		t.Fatalf("unset service name derived from originator: %q", withoutServiceName.ServiceName)
	}
}

// encodedAttributes flattens the string attributes of one encoded span or span
// event.
func encodedAttributes(container map[string]any) map[string]string {
	attributes := map[string]string{}
	entries, _ := container["attributes"].([]any)
	for _, entry := range entries {
		attribute, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		value, _ := attribute["value"].(map[string]any)
		text, _ := value["stringValue"].(string)
		attributes[attribute["key"].(string)] = text
	}
	return attributes
}

// A turn's model request runs inside Rust's `run_sampling_request` span, which
// carries the turn id, the model, and the working directory.
func TestTurnStartOpensSamplingRequestSpanLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	agent := newRecordingRuntimeAgent("ok")
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(sink)
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "inspect",
		CWD:      home,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	found := false
	for {
		select {
		case payload := <-traceBodies:
			spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
			for _, entry := range spans {
				span := entry.(map[string]any)
				if span["name"] != "run_sampling_request" {
					continue
				}
				attributes := encodedAttributes(span)
				if attributes["turn_id"] != turnID {
					t.Fatalf("span attributes = %#v, want turn %q", attributes, turnID)
				}
				if attributes["model"] == "" || attributes["cwd"] == "" {
					t.Fatalf("span attributes = %#v", attributes)
				}
				found = true
			}
		case <-time.After(500 * time.Millisecond):
			if !found {
				t.Fatal("the exported spans do not include the sampling-request span")
			}
			return
		}
	}
}

// Rust #49262: the session's turn-input handler is instrumented with
// `codex.turn_input`, whose span carries `conversation.id` and the accepted
// `turn.id` and lives in the trace of the request that carried the input
// (started, steered and recovered turns alike).
func TestTurnInputSpanCarriesAcceptedTurnLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 16)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil || provider.Tracer() == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(sink)
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID

	runInput := func(id int64, connectionID string, method Method, params any, handle func(*Request) (string, error)) (string, string) {
		t.Helper()
		request := requestWithParams(t, IntID(id), method, params)
		request.ConnectionID = connectionID
		requestSpan := startRequestSpan(router.requestTracer(), request, "stdio")
		if requestSpan == nil {
			t.Fatal("the request span was not started")
		}
		router.registerRequestSpan(request, requestSpan)
		turnID, err := handle(request)
		router.unregisterRequestSpan(request)
		requestSpan.End()
		if err != nil {
			t.Fatalf("%s error: %v", method, err)
		}
		return requestSpan.SpanID, turnID
	}

	startParent, startedTurnID := runInput(2, "conn-turn-start", MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "inspect",
		CWD:      home,
	}, func(request *Request) (string, error) {
		response, err := router.handleTurnStart(request)
		if err != nil || response == nil {
			return "", err
		}
		return response.Turn.ID, nil
	})
	waitForTurnCompletedStatus(t, sink, startedTurnID, TurnStatusCompleted)

	seeded, err := router.requireTurns().Start(&turn.TurnStartParams{ThreadID: threadID, Prompt: "seeded"})
	if err != nil {
		t.Fatalf("seed active turn error = %v", err)
	}
	steerParent, steeredTurnID := runInput(3, "conn-turn-steer", MethodTurnSteer, turn.TurnSteerParams{
		ThreadID:       threadID,
		ExpectedTurnID: seeded.Turn.ID,
		Prompt:         "steer",
	}, func(request *Request) (string, error) {
		response, err := router.handleTurnSteer(request)
		if err != nil || response == nil {
			return "", err
		}
		return response.TurnID, nil
	})
	if steeredTurnID != seeded.Turn.ID {
		t.Fatalf("steered turn = %q, want %q", steeredTurnID, seeded.Turn.ID)
	}

	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	want := map[string]string{startParent: startedTurnID, steerParent: steeredTurnID}
	found := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(found) < len(want) {
		select {
		case payload := <-traceBodies:
			spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
			for _, entry := range spans {
				span := entry.(map[string]any)
				if span["name"] != TurnInputSpanName {
					continue
				}
				parent, _ := span["parentSpanId"].(string)
				turnID, ok := want[parent]
				if !ok {
					t.Fatalf("turn_input span parent = %q, want one of %#v", parent, want)
				}
				attributes := encodedAttributes(span)
				if attributes[turnInputConversationIDAttribute] != threadID || attributes[turnInputTurnIDAttribute] != turnID {
					t.Fatalf("turn_input attributes = %#v, want thread %q turn %q", attributes, threadID, turnID)
				}
				found[parent] = true
			}
		case <-deadline:
			t.Fatalf("codex.turn_input spans exported for %#v, want both %#v", found, want)
		}
	}
	if !found[startParent] || !found[steerParent] {
		t.Fatalf("found = %#v, want both request traces", found)
	}
}

// Rust spawns every session inside a `thread_spawn` span (parented to the
// spawning request's W3C carrier) and runs the thread's whole life inside a
// `session_loop` span, so the turn's sampling request nests under it
// (core/src/session/mod.rs).
func TestThreadLifetimeSpansLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(sink)
	router.installOtelProvider(provider, state.NewTaskMetrics())

	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "inspect",
		CWD:      home,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	// The session loop closes with the router (Rust ends it when the session's
	// submission loop terminates), so close before flushing the exporter.
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	spans := map[string]map[string]any{}
	deadline := time.After(3 * time.Second)
	for len(spans) < 3 {
		select {
		case payload := <-traceBodies:
			resourceSpans, _ := payload["resourceSpans"].([]any)
			if len(resourceSpans) == 0 {
				continue
			}
			scopeSpans, _ := resourceSpans[0].(map[string]any)["scopeSpans"].([]any)
			if len(scopeSpans) == 0 {
				continue
			}
			entries, _ := scopeSpans[0].(map[string]any)["spans"].([]any)
			for _, entry := range entries {
				span, _ := entry.(map[string]any)
				switch span["name"] {
				case ThreadSpawnSpanName, SessionLoopSpanName, "run_sampling_request":
					spans[span["name"].(string)] = span
				}
			}
		case <-deadline:
			t.Fatalf("exported spans = %#v", spans)
		}
	}
	spawn := spans[ThreadSpawnSpanName]
	session := spans[SessionLoopSpanName]
	sampling := spans["run_sampling_request"]
	if attributes := encodedAttributes(session); attributes["thread_id"] != threadID {
		t.Fatalf("session span attributes = %#v, want thread %q", attributes, threadID)
	}
	if session["parentSpanId"] != spawn["spanId"] || session["traceId"] != spawn["traceId"] {
		t.Fatalf("session span = %#v, spawn span = %#v", session, spawn)
	}
	if sampling["parentSpanId"] != session["spanId"] || sampling["traceId"] != session["traceId"] {
		t.Fatalf("sampling span = %#v, session span = %#v", sampling, session)
	}
}

// stubMCPExecutor registers one MCP tool so the router reports its server tags.
type stubMCPExecutor struct {
	name          tool.ToolName
	server        string
	serverType    string
	connector     string
	connectorName string
}

func (e stubMCPExecutor) Spec() tool.Spec { return tool.Spec{Name: e.name} }

func (e stubMCPExecutor) Execute(context.Context, *tool.Invocation) (*tool.Output, error) {
	return &tool.Output{Success: true}, nil
}

func (e stubMCPExecutor) TelemetryTags(*tool.Invocation) map[string]string {
	return map[string]string{"mcp_server": e.server, "mcp_server_origin": e.serverType}
}

func (e stubMCPExecutor) MCPConnectorInfo(*tool.Invocation) (string, string) {
	return e.connector, e.connectorName
}

// An MCP tool call is bracketed by Rust's `mcp.tools.call` span (client kind,
// rpc/tool/server attributes), and the call's trace-safe records attach to it.
func TestMCPToolCallSpanLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	registry := tool.NewRegistry()
	toolName := tool.NamespacedName("mcp__example", "shell")
	if err := registry.Register(stubMCPExecutor{name: toolName, server: "example", serverType: "stdio"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ToolRouter: tool.NewRouter(registry)})
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	invocation := &tool.Invocation{CallID: "call-1", ToolName: toolName}
	started := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	router.runtimeToolStartedNotifier("thread-1", "turn-1", "", false)(context.Background(), invocation, started)
	router.runtimeToolCompletedNotifier("thread-1", "turn-1", "", false)(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		// A successful MCP result carries the tool-call marker and no isError flag
		// (the executor's tool.Output shape), so the call reports status ok.
		Output: &tool.Output{Success: true, Body: "out", Data: map[string]any{
			"mcpToolCall": true,
			"isError":     false,
			"server":      "example",
			"tool":        "shell",
		}},
		TelemetryTags: map[string]string{
			"mcp_server":        "example",
			"mcp_server_origin": "stdio",
		},
		StartedAt:  started,
		FinishedAt: started.Add(25 * time.Millisecond),
	})
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	select {
	case payload := <-traceBodies:
		spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
		var call map[string]any
		for _, entry := range spans {
			span := entry.(map[string]any)
			if span["name"] == "mcp.tools.call" {
				call = span
			}
		}
		if call == nil {
			t.Fatalf("spans = %#v", spans)
		}
		if call["kind"] != float64(telemetry.SpanKindClient) {
			t.Fatalf("span kind = %#v", call["kind"])
		}
		attributes := encodedAttributes(call)
		for key, want := range map[string]string{
			"rpc.system":        "jsonrpc",
			"rpc.method":        "tools/call",
			"mcp.server.name":   "example",
			"mcp.server.origin": "stdio",
			"mcp.transport":     "stdio",
			"tool.name":         "shell",
			"tool.call_id":      "call-1",
			"conversation.id":   "thread-1",
			"session.id":        "thread-1",
			"turn.id":           "turn-1",
		} {
			if got := attributes[key]; got != want {
				t.Fatalf("span attribute %s = %q, want %q", key, got, want)
			}
		}
		for _, connectorKey := range []string{"mcp.connector.id", "mcp.connector.name"} {
			if _, ok := attributes[connectorKey]; !ok {
				t.Fatalf("span attributes = %#v", attributes)
			}
		}
		// The call's tool-result record lands on this span (Rust instruments the
		// call body, so the record's trace half attaches to it).
		events, _ := call["events"].([]any)
		if len(events) != 1 {
			t.Fatalf("span events = %#v", events)
		}
		eventAttributes := encodedAttributes(events[0].(map[string]any))
		if eventAttributes["event.name"] != "codex.tool_result" || eventAttributes["tool_name"] != "shell" {
			t.Fatalf("span event attributes = %#v", eventAttributes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the traces endpoint did not receive the MCP call span")
	}
}

// The MCP tool call's span nests under the step's sampling request span, which
// the turn loop keeps open while it dispatches the step's tools (Rust drains the
// step's in-flight tool futures inside run_sampling_request).
func TestMCPToolCallSpanNestsUnderSamplingRequestLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	registry := tool.NewRegistry()
	toolName := tool.NamespacedName("mcp__example", "shell")
	if err := registry.Register(stubMCPExecutor{name: toolName, server: "example", serverType: "stdio"}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ToolRouter: tool.NewRouter(registry)})
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	tracer := router.requestTracer()
	if tracer == nil {
		t.Fatal("request tracer is nil")
	}
	parent := tracer.StartSpan("run_sampling_request", map[string]string{"turn_id": "turn-1", "model": "gpt-test"})
	if parent == nil {
		t.Fatal("sampling request span is nil")
	}
	// The loop hands the dispatch the span-carrying context, so the call's span
	// parents to the sampling request implicitly.
	ctx := telemetry.WithSpan(context.Background(), parent)
	invocation := &tool.Invocation{CallID: "call-1", ToolName: toolName}
	started := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	router.runtimeToolStartedNotifier("thread-1", "turn-1", "", false)(ctx, invocation, started)
	router.runtimeToolCompletedNotifier("thread-1", "turn-1", "", false)(ctx, &turn.ToolExecutionResult{
		Invocation:    invocation,
		Output:        &tool.Output{Success: true, Body: "out"},
		TelemetryTags: map[string]string{"mcp_server": "example", "mcp_server_origin": "stdio"},
		StartedAt:     started,
		FinishedAt:    started.Add(25 * time.Millisecond),
	})
	parent.End()
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	select {
	case payload := <-traceBodies:
		spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
		var call, sampling map[string]any
		for _, entry := range spans {
			span := entry.(map[string]any)
			switch span["name"] {
			case "mcp.tools.call":
				call = span
			case "run_sampling_request":
				sampling = span
			}
		}
		if call == nil || sampling == nil {
			t.Fatalf("spans = %#v", spans)
		}
		if call["parentSpanId"] != sampling["spanId"] {
			t.Fatalf("call parentSpanId = %#v, sampling spanId = %#v", call["parentSpanId"], sampling["spanId"])
		}
		if call["traceId"] != sampling["traceId"] {
			t.Fatalf("call traceId = %#v, sampling traceId = %#v", call["traceId"], sampling["traceId"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the traces endpoint did not receive the nested spans")
	}
}

// An MCP call reports its outcome and result telemetry: the connector on the
// span, the error classification from the result, the result's own span
// telemetry, and the codex.mcp.call metric triple (Rust's
// record_mcp_result_span_telemetry plus emit_mcp_call_metrics).
func TestMCPToolCallOutcomeTelemetryLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	registry := tool.NewRegistry()
	toolName := tool.NamespacedName("mcp__example", "shell")
	if err := registry.Register(stubMCPExecutor{
		name:          toolName,
		server:        "example",
		serverType:    "stdio",
		connector:     "connector-1",
		connectorName: "Calendar",
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	metrics := state.NewTaskMetrics()
	router := NewRuntimeRouter(RuntimeServices{ToolRouter: tool.NewRouter(registry), TurnMetrics: metrics})
	router.installOtelProvider(provider, metrics)
	defer router.Close()

	invocation := &tool.Invocation{CallID: "call-1", ToolName: toolName}
	started := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	router.runtimeToolStartedNotifier("thread-1", "turn-1", "", false)(context.Background(), invocation, started)
	router.runtimeToolCompletedNotifier("thread-1", "turn-1", "", false)(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			Success: false,
			Data: map[string]any{
				"mcpToolCall":       true,
				"isError":           true,
				"structuredContent": map[string]any{"error_code": "rate_limited"},
				"server":            "example",
				"tool":              "shell",
				"_meta": map[string]any{
					"codex/telemetry": map[string]any{
						"span": map[string]any{
							"target_id":                    "target-1",
							"did_trigger_server_user_flow": true,
						},
					},
				},
			},
		},
		TelemetryTags: map[string]string{"mcp_server": "example", "mcp_server_origin": "stdio"},
		StartedAt:     started,
		FinishedAt:    started.Add(25 * time.Millisecond),
	})
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	select {
	case payload := <-traceBodies:
		spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
		var call map[string]any
		for _, entry := range spans {
			span := entry.(map[string]any)
			if span["name"] == "mcp.tools.call" {
				call = span
			}
		}
		if call == nil {
			t.Fatalf("spans = %#v", spans)
		}
		attributes := encodedAttributes(call)
		for key, want := range map[string]string{
			"mcp.connector.id":                     "connector-1",
			"mcp.connector.name":                   "Calendar",
			"error.type":                           telemetry.MCPCallErrorTypeToolResult,
			"codex.mcp.error.code":                 "rate_limited",
			"codex.mcp.target.id":                  "target-1",
			"codex.mcp.server_user_flow.triggered": "true",
		} {
			if got := attributes[key]; got != want {
				t.Fatalf("span attribute %s = %q, want %q (%#v)", key, got, want, attributes)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the traces endpoint did not receive the MCP call span")
	}

	callCounts := mcpCallMetricRecords(metrics, telemetry.MCPCallCountMetric)
	if len(callCounts) != 1 {
		t.Fatalf("call counters = %#v", metrics.Records())
	}
	for key, want := range map[string]string{
		"status":         "error",
		"server":         "example",
		"tool":           "shell",
		"connector_id":   "connector-1",
		"connector_name": "Calendar",
	} {
		if got := callCounts[0].Tags[key]; got != want {
			t.Fatalf("call counter tag %s = %q, want %q (%#v)", key, got, want, callCounts[0].Tags)
		}
	}
	if durations := mcpCallMetricRecords(metrics, telemetry.MCPCallDurationMetric); len(durations) != 1 {
		t.Fatalf("duration records = %#v", metrics.Records())
	}
	failures := mcpCallMetricRecords(metrics, telemetry.MCPCallErrorCountMetric)
	if len(failures) != 1 {
		t.Fatalf("error counters = %#v", metrics.Records())
	}
	if failures[0].Tags["error_type"] != telemetry.MCPCallErrorTypeToolResult || failures[0].Tags["error_code"] != "rate_limited" {
		t.Fatalf("error counter = %#v", failures[0])
	}
}

// mcpCallMetricRecords selects one metric's records.
func mcpCallMetricRecords(metrics *state.TaskMetrics, name string) []*state.TaskMetric {
	var out []*state.TaskMetric
	for _, record := range metrics.Records() {
		if record.Name == name {
			out = append(out, record)
		}
	}
	return out
}

// An approval resolution reports who decided what: the Guardian-resolved
// approvals carry the automated-reviewer source and the opaque decision
// (Rust's SessionTelemetry::tool_decision via approvals::record_resolution).
func TestApprovalDecisionsReportToolDecisionLikeRust(t *testing.T) {
	received := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case received <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	home := t.TempDir()
	cwd := t.TempDir()
	configBody := fmt.Sprintf("model = \"gpt-5.4\"\napprovals_reviewer = \"auto_review\"\n\n[otel.exporter.otlp-http]\nendpoint = %q\nprotocol = \"json\"\n",
		server.URL+"/v1/logs")
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config error = %v", err)
	}
	decisions := []state.ReviewDecision{state.DecisionApproved, state.DecisionDenied, state.DecisionAborted}
	reasons := []string{"", "too destructive", "turn aborted"}
	for index, decision := range decisions {
		router := NewRuntimeRouter(RuntimeServices{
			DefaultCWD:       cwd,
			Config:           config.NewConfigService(home),
			GuardianReviewer: &fakeGuardianReviewer{decision: decision, reason: reasons[index]},
		})
		router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
		params := &turn.TurnStartParams{ThreadID: "thread-1", CWD: cwd, Model: "gpt-5.4"}
		if err := router.threads.RegisterTurn("thread-1", "turn-1", nil, 0, params); err != nil {
			t.Fatalf("RegisterTurn() error = %v", err)
		}
		approval := router.shellApprovalForTurn("thread-1", "turn-1", false)
		_, _ = approval(context.Background(), &tool.ShellApprovalRequest{
			Request: &tool.ShellRequest{HookCommand: "rm -rf build", CWD: cwd},
			Invocation: &tool.Invocation{
				CallID:   fmt.Sprintf("call-%d", index+1),
				ToolName: tool.PlainName("shell"),
			},
		})
		if err := router.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}

	want := []map[string]string{
		{"decision": "approved", "source": "automated_reviewer", "call_id": "call-1"},
		{"decision": "denied", "source": "automated_reviewer", "call_id": "call-2"},
		{"decision": "abort", "source": "automated_reviewer", "call_id": "call-3"},
	}
	records := []map[string]string{}
	deadline := time.After(3 * time.Second)
	for len(records) < len(want) {
		select {
		case payload := <-received:
			for _, attributes := range toolDecisionRecords(t, payload) {
				records = append(records, attributes)
			}
		case <-deadline:
			t.Fatalf("records = %#v, want %d", records, len(want))
		}
	}
	for index, expected := range want {
		attributes := records[index]
		for key, value := range expected {
			if got := attributes[key]; got != value {
				t.Fatalf("record %d attribute %s = %q, want %q", index, key, got, value)
			}
		}
		if attributes["tool_name"] != "shell" || attributes["tool_namespace"] != "functions" {
			t.Fatalf("record %d = %#v", index, attributes)
		}
		if attributes["conversation.id"] != "thread-1" {
			t.Fatalf("record %d = %#v", index, attributes)
		}
	}
}

// toolDecisionRecords returns the codex.tool_decision records of one captured
// OTLP logs payload.
func toolDecisionRecords(t *testing.T, payload map[string]any) []map[string]string {
	t.Helper()
	records := []map[string]string{}
	resourceLogs, _ := payload["resourceLogs"].([]any)
	for _, resourceEntry := range resourceLogs {
		scopeLogs, _ := resourceEntry.(map[string]any)["scopeLogs"].([]any)
		for _, scopeEntry := range scopeLogs {
			logRecords, _ := scopeEntry.(map[string]any)["logRecords"].([]any)
			for _, recordEntry := range logRecords {
				record, ok := recordEntry.(map[string]any)
				if !ok {
					continue
				}
				attributes := map[string]string{}
				for _, entry := range record["attributes"].([]any) {
					attribute := entry.(map[string]any)
					attributes[attribute["key"].(string)] = attribute["value"].(map[string]any)["stringValue"].(string)
				}
				if attributes["event.name"] == "codex.tool_decision" {
					records = append(records, attributes)
				}
			}
		}
	}
	return records
}

// The user's approval answers map onto Rust's opaque decision strings.
func TestApprovalDecisionStringsLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		decision any
		want     string
	}{
		{CommandExecutionApprovalAccept, "approved"},
		{CommandExecutionApprovalAcceptForSession, "approved_for_session"},
		{CommandExecutionApprovalAcceptWithExecpolicyAmendment, "approved_with_amendment"},
		{CommandExecutionApprovalDecline, "denied"},
		{CommandExecutionApprovalCancel, "abort"},
		{map[string]any{"applyNetworkPolicyAmendment": map[string]any{"network_policy_amendment": map[string]any{"action": "allow"}}}, "approved_with_network_policy_allow"},
		{map[string]any{"applyNetworkPolicyAmendment": map[string]any{"network_policy_amendment": map[string]any{"action": "deny"}}}, "denied_with_network_policy_deny"},
		{"unknown", ""},
	} {
		if got := commandExecutionApprovalToolDecision(testCase.decision); got != testCase.want {
			t.Fatalf("command decision %#v = %q, want %q", testCase.decision, got, testCase.want)
		}
	}
	for _, testCase := range []struct {
		decision any
		want     string
	}{
		{FileChangeApprovalAccept, "approved"},
		{FileChangeApprovalAcceptForSession, "approved_for_session"},
		{FileChangeApprovalDecline, "denied"},
		{FileChangeApprovalCancel, "abort"},
		{"unknown", ""},
	} {
		if got := fileChangeApprovalToolDecision(testCase.decision); got != testCase.want {
			t.Fatalf("file change decision %#v = %q, want %q", testCase.decision, got, testCase.want)
		}
	}
}

// The request span is reachable while its request is dispatched, and its W3C
// trace context is what a started turn carries into the model request (Rust's
// OutgoingMessageSender::register_request_context +
// TurnInputRequest::with_trace).
func TestRequestSpanTraceFollowsTheTurnLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
		Tracestate:    map[string]map[string]string{"example": {"alpha": "one"}},
	})
	if err != nil || provider == nil || provider.Tracer() == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	router := NewRuntimeRouter(RuntimeServices{})
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	request := requestWithParams(t, IntID(7), MethodThreadList, ThreadListParams{})
	request.ConnectionID = "conn-1"
	span := startRequestSpan(router.requestTracer(), request, "stdio")
	if span == nil {
		t.Fatal("the request span was not started")
	}
	router.registerRequestSpan(request, span)
	trace := router.requestSpanTrace(request)
	router.unregisterRequestSpan(request)
	span.End()
	if trace == nil {
		t.Fatal("the request span produced no trace context")
	}
	if !strings.HasPrefix(trace.Traceparent, "00-") || len(trace.Traceparent) != 55 {
		t.Fatalf("traceparent = %q", trace.Traceparent)
	}
	if trace.Tracestate != "example=alpha:one" {
		t.Fatalf("tracestate = %q", trace.Tracestate)
	}
	if got := router.requestSpanTrace(request); got != nil {
		t.Fatalf("an unregistered request still reports a trace: %#v", got)
	}

	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case payload := <-traceBodies:
		spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
		if len(spans) != 1 {
			t.Fatalf("spans = %#v", spans)
		}
		// The carrier the turn carries names the very span the exporter received.
		if !strings.Contains(trace.Traceparent, spans[0].(map[string]any)["spanId"].(string)) {
			t.Fatalf("traceparent = %q span = %#v", trace.Traceparent, spans[0])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the traces endpoint did not receive the request span")
	}
}

// A thread start reports the session-start telemetry: the provider, model and
// permission settings, the auth environment, and the enabled MCP servers
// (Rust's SessionTelemetry::conversation_starts, emitted when the core session
// starts).
func TestThreadStartEmitsConversationStartsLikeRust(t *testing.T) {
	received := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case received <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OPENAI_API_KEY", "sk-test")
	home := t.TempDir()
	configToml := fmt.Sprintf(`[otel.exporter.otlp-http]
endpoint = %q
protocol = "json"

[features]
multi_agent = false

[mcp_servers.docs]
command = "npx"

[mcp_servers.disabled_server]
command = "npx"
enabled = false
`, server.URL+"/v1/logs")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("WriteFile config.toml error = %v", err)
	}

	store := session.NewStore(filepath.Join(home, "sessions"))
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
	})
	router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    home,
		Config: map[string]any{"features.multi_agent": true},
	}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case payload := <-received:
			resourceLogs, _ := payload["resourceLogs"].([]any)
			if len(resourceLogs) == 0 {
				continue
			}
			for _, scopeEntry := range resourceLogs[0].(map[string]any)["scopeLogs"].([]any) {
				for _, recordEntry := range scopeEntry.(map[string]any)["logRecords"].([]any) {
					record := recordEntry.(map[string]any)
					attributes := map[string]string{}
					for _, entry := range record["attributes"].([]any) {
						attribute := entry.(map[string]any)
						attributes[attribute["key"].(string)] = attribute["value"].(map[string]any)["stringValue"].(string)
					}
					if attributes["event.name"] != "codex.conversation_starts" {
						continue
					}
					if attributes["conversation.id"] != threadID {
						t.Fatalf("conversation.id = %q, want %q", attributes["conversation.id"], threadID)
					}
					if attributes["provider_name"] == "" {
						t.Fatalf("record = %#v", attributes)
					}
					// Only the enabled MCP servers are reported.
					if attributes["mcp_servers"] != "docs" {
						t.Fatalf("mcp_servers = %q", attributes["mcp_servers"])
					}
					if attributes["reasoning_summary"] != "auto" {
						t.Fatalf("reasoning_summary = %q", attributes["reasoning_summary"])
					}
					// A saved user opt-out remains visible after the session enables it.
					if attributes["config.legacy_multi_agent_disabled_sources"] != "user" {
						t.Fatalf("legacy multi-agent sources = %q", attributes["config.legacy_multi_agent_disabled_sources"])
					}
					if attributes["auth.env_openai_api_key_present"] != "true" ||
						attributes["auth.env_codex_api_key_enabled"] != "false" {
						t.Fatalf("auth env = %#v", attributes)
					}
					if attributes["sandbox_policy"] == "" || attributes["approval_policy"] == "" {
						t.Fatalf("permission settings = %#v", attributes)
					}
					return
				}
			}
		case <-deadline:
			t.Fatal("the OTLP logs endpoint did not receive the session-start record")
		}
	}
}

// A turn start reports its user prompt through the logs pipeline, and the
// `otel.log_user_prompt` setting decides whether the text or the redaction
// marker reaches the record (Rust's SessionTelemetry::user_prompt).
func TestTurnStartEmitsUserPromptRecordLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		configOtel string
		wantPrompt string
	}{
		{name: "logs the prompt", configOtel: "[otel]\nlog_user_prompt = true\n", wantPrompt: "secret prompt"},
		{name: "redacts the prompt", configOtel: "", wantPrompt: "[REDACTED]"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			received := make(chan map[string]any, 8)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				payload := map[string]any{}
				_ = json.NewDecoder(request.Body).Decode(&payload)
				select {
				case received <- payload:
				default:
				}
				writer.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			home := t.TempDir()
			configToml := fmt.Sprintf("%s[otel.exporter.otlp-http]\nendpoint = %q\nprotocol = \"json\"\n",
				testCase.configOtel, server.URL+"/v1/logs")
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configToml), 0o600); err != nil {
				t.Fatalf("WriteFile config.toml error = %v", err)
			}
			store := session.NewStore(filepath.Join(home, "sessions"))
			sink := NewNotificationBuffer()
			agent := newRecordingRuntimeAgent("ok")
			router := NewRuntimeRouter(RuntimeServices{
				ThreadRouter: NewRouter(store),
				Turns:        turn.NewTurnService(),
				Agent:        agent,
				ThreadStatus: NewThreadStatusManager(),
				Config:       config.NewConfigService(home),
			})
			router.SetNotificationSink(sink)
			router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
			defer router.Close()

			start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
			if start.Error != nil {
				t.Fatalf("thread start error: %+v", start.Error)
			}
			threadID := start.Result.(*ThreadStartResponse).Thread.ID
			turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
				ThreadID: threadID,
				Prompt:   "secret prompt",
				Input:    []turn.TurnUserInput{{Type: "image", URL: "data:image/png;base64,iVBORw0KGgo="}},
			}))
			if turnStart.Error != nil {
				t.Fatalf("turn start error: %+v", turnStart.Error)
			}
			turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
			waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
			if err := router.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}

			deadline := time.After(3 * time.Second)
			for {
				select {
				case payload := <-received:
					resourceLogs, _ := payload["resourceLogs"].([]any)
					if len(resourceLogs) == 0 {
						continue
					}
					for _, scopeEntry := range resourceLogs[0].(map[string]any)["scopeLogs"].([]any) {
						for _, recordEntry := range scopeEntry.(map[string]any)["logRecords"].([]any) {
							record := recordEntry.(map[string]any)
							attributes := map[string]string{}
							for _, entry := range record["attributes"].([]any) {
								attribute := entry.(map[string]any)
								attributes[attribute["key"].(string)] = attribute["value"].(map[string]any)["stringValue"].(string)
							}
							if attributes["event.name"] != "codex.user_prompt" {
								continue
							}
							if attributes["prompt"] != testCase.wantPrompt {
								t.Fatalf("prompt = %q, want %q", attributes["prompt"], testCase.wantPrompt)
							}
							// The prompt's rune length counts the text only, and the
							// image input is still counted separately.
							if attributes["prompt_length"] != "13" {
								t.Fatalf("prompt_length = %q", attributes["prompt_length"])
							}
							if attributes["conversation.id"] != threadID {
								t.Fatalf("conversation.id = %q", attributes["conversation.id"])
							}
							return
						}
					}
				case <-deadline:
					t.Fatal("the OTLP logs endpoint did not receive the prompt record")
				}
			}
		})
	}
}

// The `turn/start` request span's trace context follows the turn into the model
// request, so the exported span and the model call share one trace (Rust's
// OutgoingMessageSender::request_trace_context -> TurnInputRequest::with_trace).
func TestTurnStartTraceReachesTheModelRequestLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	agent := newRecordingRuntimeAgent("ok")
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(sink)
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()

	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "inspect",
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	agentRequest := waitForRuntimeAgentRequest(t, agent)
	if agentRequest.Trace == nil {
		t.Fatal("the model request did not carry the turn trace")
	}
	if !strings.HasPrefix(agentRequest.Trace.Traceparent, "00-") || len(agentRequest.Trace.Traceparent) != 55 {
		t.Fatalf("traceparent = %q", agentRequest.Trace.Traceparent)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	// The carrier must name the exported `turn/start` request span, so the model
	// call continues the very trace the client started.
	carrierSpanID := strings.Split(agentRequest.Trace.Traceparent, "-")[2]
	found := false
	for {
		select {
		case payload := <-traceBodies:
			spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
			for _, entry := range spans {
				span := entry.(map[string]any)
				if span["name"] == string(MethodTurnStart) && span["spanId"] == carrierSpanID {
					found = true
				}
			}
		case <-time.After(500 * time.Millisecond):
			if !found {
				t.Fatalf("the exported spans do not carry the turn trace %q", agentRequest.Trace.Traceparent)
			}
			return
		}
	}
}

// The app-server binds the session telemetry to the model runner it builds, and
// the sink carries the provider's logs client so the client's records reach the
// log pipeline.
func TestInstallSessionTelemetryBindsTheLogsClient(t *testing.T) {
	home := t.TempDir()
	configToml := "[otel.exporter.otlp-http]\nendpoint = \"http://127.0.0.1:1/v1/logs\"\nprotocol = \"json\"\n\n" +
		"[otel.trace_exporter.otlp-http]\nendpoint = \"http://127.0.0.1:1/v1/traces\"\nprotocol = \"json\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("WriteFile config.toml error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
	defer router.Close()

	agent := &model.ResponsesAgentRunner{}
	router.installSessionTelemetry(agent, "thread-1")
	if agent.Telemetry == nil {
		t.Fatal("the model runner has no session telemetry sink")
	}
	session, ok := agent.Telemetry.(*telemetry.SessionTelemetry)
	if !ok {
		t.Fatalf("sink = %T", agent.Telemetry)
	}
	if session.Logs == nil {
		t.Fatal("the session telemetry has no logs client")
	}
	if session.Tracer == nil {
		t.Fatal("the session telemetry has no tracer for the client spans")
	}
	if session.Metadata.ConversationID != "thread-1" {
		t.Fatalf("metadata = %#v", session.Metadata)
	}
}

// A completed call without a payload logs an empty argument string, the way
// Rust's Function payload carries an empty arguments string when the model sent
// none.
func TestToolResultEventForExecutionDefaults(t *testing.T) {
	event := toolResultEventForExecution(&turn.ToolExecutionResult{
		Invocation: &tool.Invocation{ToolName: tool.PlainName("shell")},
	})
	if event.ToolName != "shell" || event.ToolNamespace != "" || event.Arguments != "" {
		t.Fatalf("event = %#v", event)
	}
	if event.Success {
		t.Fatalf("event = %#v", event)
	}

	// A direct plaintext collaboration call hides its arguments, like Rust's
	// tool_log_payload.
	plaintext := toolResultEventForExecution(&turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			ToolName: tool.NamespacedName("collaboration", "spawn_agent"),
			Source:   "direct_plaintext_message",
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: "secret"},
		},
	})
	if plaintext.Arguments != "[plaintext arguments]" {
		t.Fatalf("arguments = %q", plaintext.Arguments)
	}
}

// Loading the global user instructions opens Rust's `instructions.load` span with
// the `provider` field (#45496). The thread-start path is the one that loads them.
func TestInstructionsLoadSpanLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(home, "sessions"))),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	router.installOtelProvider(provider, state.NewTaskMetrics())

	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: home}))
	if start.Error != nil {
		t.Fatalf("thread start error: %+v", start.Error)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	var loadSpan map[string]any
	deadline := time.After(3 * time.Second)
	for loadSpan == nil {
		select {
		case payload := <-traceBodies:
			resourceSpans, _ := payload["resourceSpans"].([]any)
			if len(resourceSpans) == 0 {
				continue
			}
			scopeSpans, _ := resourceSpans[0].(map[string]any)["scopeSpans"].([]any)
			if len(scopeSpans) == 0 {
				continue
			}
			entries, _ := scopeSpans[0].(map[string]any)["spans"].([]any)
			for _, entry := range entries {
				span, _ := entry.(map[string]any)
				if span["name"] == InstructionsLoadSpanName {
					loadSpan = span
				}
			}
		case <-deadline:
			t.Fatalf("no %s span was exported", InstructionsLoadSpanName)
		}
	}
	if attributes := encodedAttributes(loadSpan); attributes[InstructionsLoadProviderAttribute] != "global" {
		t.Fatalf("instructions.load attributes = %#v", attributes)
	}
}

// The unified-exec pipeline reports through the session tracer: the router
// installs a span sink on its manager and hands the same sink to the turn's
// command executor (Rust #45505).
func TestUnifiedExecSpansExportThroughTheRouterLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}
	home := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(home, "sessions"))),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(home),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	router.installOtelProvider(provider, state.NewTaskMetrics())

	sink := router.services.UnifiedExec.SpanSink()
	if sink == nil {
		t.Fatal("the router did not install a span sink on the unified-exec manager")
	}
	span := sink(tool.UnifiedExecExecCommandSpanName, map[string]string{
		tool.UnifiedExecSpanMode:   tool.UnifiedExecModeResumable,
		tool.UnifiedExecSpanCallID: "call-spans",
	})
	if span == nil {
		t.Fatal("the sink did not open a span")
	}
	span.SetAttribute(tool.UnifiedExecSpanOutcome, tool.UnifiedExecOutcomeYielded)
	span.End()

	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case payload := <-traceBodies:
			resourceSpans, _ := payload["resourceSpans"].([]any)
			if len(resourceSpans) == 0 {
				continue
			}
			scopeSpans, _ := resourceSpans[0].(map[string]any)["scopeSpans"].([]any)
			if len(scopeSpans) == 0 {
				continue
			}
			entries, _ := scopeSpans[0].(map[string]any)["spans"].([]any)
			for _, entry := range entries {
				exported, _ := entry.(map[string]any)
				if exported["name"] != tool.UnifiedExecExecCommandSpanName {
					continue
				}
				attributes := encodedAttributes(exported)
				if attributes[tool.UnifiedExecSpanMode] != tool.UnifiedExecModeResumable ||
					attributes[tool.UnifiedExecSpanCallID] != "call-spans" ||
					attributes[tool.UnifiedExecSpanOutcome] != tool.UnifiedExecOutcomeYielded {
					t.Fatalf("exported attributes = %#v", attributes)
				}
				return
			}
		case <-deadline:
			t.Fatal("no unified_exec.exec_command span was exported")
		}
	}
}

// Rust #49262 also brackets a manual compaction task (`thread/compact/start`,
// the Go analogue of `CompactTask::run`) with a `codex.compaction` span carrying
// `codex.turn.phase = "compaction"` and the conversation and turn ids.
func uuidV7Like(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	if value[14] != '7' {
		return false
	}
	for i, ch := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func TestCompactionSpanExportedLikeRust(t *testing.T) {
	traceBodies := make(chan map[string]any, 16)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		select {
		case traceBodies <- payload:
		default:
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		ServiceName:   otelAppServerServiceName,
		TraceExporter: telemetry.OtelExporter{Kind: telemetry.OtelExporterOtlpHTTP, Endpoint: server.URL + "/v1/traces"},
	})
	if err != nil || provider == nil || provider.Tracer() == nil {
		t.Fatalf("provider = %#v error = %v", provider, err)
	}

	store := session.NewStore(t.TempDir())
	const threadID = "thread-compaction-phase"
	now := time.Now().UTC()
	if err := store.Save(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4", Extra: map[string]any{}},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "first request", CreatedAt: now},
			{ID: "a1", Type: "agent_message", Role: "assistant", Text: "first answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Turns: turn.NewTurnService()})
	router.SetNotificationSink(NewNotificationBuffer())
	router.installOtelProvider(provider, state.NewTaskMetrics())
	defer router.Close()
	router.requireThreadStatus().UpsertThread(threadID, false)

	response := router.Handle(requestWithParams(t, IntID(1), MethodThreadCompactStart, ThreadCompactStartParams{ThreadID: threadID}))
	if response.Error != nil {
		t.Fatalf("compact error: %+v", response.Error)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case payload := <-traceBodies:
			spans := payload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
			for _, entry := range spans {
				span := entry.(map[string]any)
				if span["name"] != CompactionSpanName {
					continue
				}
				attributes := encodedAttributes(span)
				turnID := attributes[turn.TurnIDAttribute]
				if attributes[turn.TurnPhaseAttribute] != turn.TurnPhaseCompaction ||
					attributes[turn.ConversationIDAttribute] != threadID ||
					!uuidV7Like(turnID) {
					t.Fatalf("compaction span attributes = %#v", attributes)
				}
				return
			}
		case <-deadline:
			t.Fatal("no codex.compaction span was exported")
		}
	}
}
