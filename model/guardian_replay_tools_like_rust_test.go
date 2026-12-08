package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// guardianReplayNamespace builds the declaration shape Go emits for a
// namespace tool, so the replay filter is exercised against the real form.
func guardianReplayNamespace() map[string]any {
	return map[string]any{
		"type":        "namespace",
		"name":        "mcp__alpha",
		"description": "",
		"tools": []map[string]any{
			{
				"type":          "function",
				"name":          "spawn",
				"strict":        false,
				"description":   "Spawn a child task.",
				"parameters":    map[string]any{"type": "object", "properties": map[string]any{}},
				"output_schema": map[string]any{"type": "object"},
			},
			{
				"type":        "function",
				"name":        "send",
				"strict":      false,
				"description": "Send a message.",
				"parameters": map[string]any{
					"type":                       "object",
					"properties":                 map[string]any{},
					"mcp_input_schema_max_bytes": 4096,
				},
			},
			{
				"type":        "custom",
				"name":        "freeform",
				"description": "A custom tool.",
			},
		},
	}
}

// Rust #66308 `guardian_replay_tools`: only the functions the retained history
// actually called are declared, every declaration is deferred, and the
// namespace keeps a usable description.
func TestGuardianReplayToolsDeclaresOnlyCalledFunctionsLikeRust(t *testing.T) {
	input := []any{
		map[string]any{"type": "function_call", "namespace": "mcp__alpha", "name": "spawn", "arguments": "{}"},
		map[string]any{"type": "function_call", "namespace": "mcp__beta", "name": "send", "arguments": "{}"},
		map[string]any{"type": "function_call", "name": "send", "arguments": "{}"},
		map[string]any{"type": "message", "role": "user"},
	}
	tools := GuardianReplayTools(guardianReplayNamespace(), input)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want one namespace", tools)
	}
	namespace, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("namespace = %#v", tools[0])
	}
	if namespace["name"] != "mcp__alpha" || namespace["type"] != "namespace" {
		t.Fatalf("namespace identity = %#v", namespace)
	}
	if namespace["description"] != "Tools in the mcp__alpha namespace." {
		t.Fatalf("namespace description = %v", namespace["description"])
	}
	children, ok := namespace["tools"].([]map[string]any)
	if !ok || len(children) != 1 {
		t.Fatalf("children = %#v, want only the called function", namespace["tools"])
	}
	spawn := children[0]
	if spawn["name"] != "spawn" {
		t.Fatalf("declared tool = %v, want spawn", spawn["name"])
	}
	if spawn["defer_loading"] != true {
		t.Fatalf("defer_loading = %v, want true", spawn["defer_loading"])
	}
	if _, present := spawn["output_schema"]; present {
		t.Fatalf("output_schema survived the deferred replay: %#v", spawn)
	}
	original := guardianReplayNamespace()["tools"].([]map[string]any)[0]
	if _, present := original["output_schema"]; !present {
		t.Fatal("source declaration lost its output_schema")
	}
	if _, present := original["defer_loading"]; present {
		t.Fatal("declaration was mutated in place")
	}
}

// A namespace declared without a description names itself, except for the
// default functions namespace, which upstream leaves undescribed.
func TestGuardianReplayToolsNamespaceDescriptionsLikeRust(t *testing.T) {
	declaration := guardianReplayNamespace()
	declaration["name"] = "functions"
	input := []any{map[string]any{"type": "function_call", "namespace": "functions", "name": "spawn"}}
	tools := GuardianReplayTools(declaration, input)
	namespace := tools[0].(map[string]any)
	if namespace["description"] != "" {
		t.Fatalf("functions namespace description = %v, want empty", namespace["description"])
	}
	if DefaultResponsesNamespaceDescription("mcp__alpha") != "Tools in the mcp__alpha namespace." {
		t.Fatalf("default description = %q", DefaultResponsesNamespaceDescription("mcp__alpha"))
	}
}

// The replay declaration drops the MCP schema byte hint, which only applies to
// inline declarations that still need to be measured.
func TestGuardianReplayToolsDropsSchemaByteHintLikeRust(t *testing.T) {
	input := []any{map[string]any{"type": "function_call", "namespace": "mcp__alpha", "name": "send"}}
	tools := GuardianReplayTools(guardianReplayNamespace(), input)
	children := tools[0].(map[string]any)["tools"].([]map[string]any)
	if len(children) != 1 || children[0]["name"] != "send" {
		t.Fatalf("children = %#v, want send", children)
	}
	if children[0]["defer_loading"] != true {
		t.Fatalf("send defer_loading = %v, want true", children[0]["defer_loading"])
	}
	parameters := children[0]["parameters"].(map[string]any)
	if _, present := parameters["mcp_input_schema_max_bytes"]; present {
		t.Fatalf("parameters kept the schema byte hint: %#v", parameters)
	}
}

// Rust #66308 build_responses_request: the replay declaration travels in the
// top-level tools field, the request always carries the additional_tools item
// that permits the deferral, and only OpenAI Responses may decrypt it.
func TestBuildResponsesAgentRequestReplaysGuardianNamespaceLikeRust(t *testing.T) {
	runner := connectorResultTestRunner()
	request := &AgentRequest{
		Model:    "gpt-test",
		ThreadID: "thread-1",
		InputItems: []any{
			map[string]any{"type": "function_call", "namespace": "mcp__alpha", "name": "spawn", "arguments": "{}", "call_id": "call-1"},
		},
		Tools:              []any{guardianReplayNamespace()},
		GuardianReplayTool: guardianReplayNamespace(),
	}
	apiRequest, err := runner.buildResponsesAgentRequest(request, false)
	if err != nil {
		t.Fatalf("buildResponsesAgentRequest error = %v", err)
	}
	if apiRequest.Tools == nil || len(*apiRequest.Tools) != 1 {
		t.Fatalf("top-level tools = %#v, want the replay namespace", apiRequest.Tools)
	}
	namespace := (*apiRequest.Tools)[0].(map[string]any)
	children := namespace["tools"].([]map[string]any)
	if len(children) != 1 || children[0]["name"] != "spawn" {
		t.Fatalf("replayed tools = %#v, want only the called function", children)
	}
	if !requestHasAdditionalToolsItem(apiRequest.Input) {
		t.Fatalf("input lost the additional_tools item: %#v", apiRequest.Input)
	}
	if apiRequest.Instructions != "" {
		t.Fatalf("instructions = %q, want the deferred layout", apiRequest.Instructions)
	}

	rejected := connectorResultTestRunner()
	rejected.Provider.Name = "amazon-bedrock"
	if _, err := rejected.buildResponsesAgentRequest(request, false); err == nil ||
		!strings.Contains(err.Error(), "Encrypted MCP review requires OpenAI Responses") {
		t.Fatalf("non-OpenAI replay error = %v", err)
	}
}

// Rust #66308: the replay request never rides a delta, because Responses
// validates deferred tools against the current frame and a delta can omit the
// additional_tools item that permits the replay.
func TestWebsocketContinuationForcesFullGuardianReplayLikeRust(t *testing.T) {
	replay := &AgentRequest{PreviousResponseID: "resp-1", GuardianReplayTool: map[string]any{"name": "mcp__alpha"}}
	previous, mode, reason := websocketContinuationFor(replay, true)
	if previous != "" || mode != "full" || reason != "guardian_replay" {
		t.Fatalf("replay continuation = %q/%q/%q, want empty/full/guardian_replay", previous, mode, reason)
	}
	plain := &AgentRequest{PreviousResponseID: "resp-1"}
	if previous, mode, reason := websocketContinuationFor(plain, true); previous != "resp-1" ||
		mode != "incremental" || reason != "previous_response" {
		t.Fatalf("plain continuation = %q/%q/%q, want resp-1/incremental/previous_response", previous, mode, reason)
	}
}

func requestHasAdditionalToolsItem(input []any) bool {
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if itemType, _ := item["type"].(string); itemType == "additional_tools" {
			return true
		}
	}
	return false
}

// The replay filter must not depend on map identity: the input item and the
// declaration are compared by namespace and tool name only.
func TestGuardianReplayToolsMatchesByNamesLikeRust(t *testing.T) {
	declaration := guardianReplayNamespace()
	input := []any{
		map[string]any{"type": "function_call", "namespace": " mcp__alpha ", "name": "spawn"},
	}
	if tools := GuardianReplayTools(declaration, input); len(tools) != 1 {
		t.Fatalf("tools = %#v", tools)
	} else if children := tools[0].(map[string]any)["tools"].([]map[string]any); len(children) != 0 {
		t.Fatalf("a padded namespace matched: %#v", children)
	}
	if !reflect.DeepEqual(declaration, guardianReplayNamespace()) {
		t.Fatal("declaration was mutated")
	}
}

// Rust #66308: Responses validates deferred tools against the current frame, and
// a delta can omit the `additional_tools` item that permits the replay, so an
// encrypted MCP review always sends the full request even on a warm connection.
func TestRunWebSocketSendsFullRequestForGuardianReplayLikeRust(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(w, request, nil)
		if err != nil {
			t.Errorf("Accept() error = %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		_, data, _ := conn.Read(request.Context())
		_ = json.Unmarshal(data, &received)
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"{\"outcome\":"}`))
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"\"allow\"}"}`))
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"review-1"}}`))
	}))
	defer server.Close()
	runner := NewResponsesAgentRunner(&ResponsesAgentOptions{Provider: &APIProvider{Name: OpenAIProviderName, BaseURL: server.URL}, SupportsWebsockets: true})
	_, err := runner.RunWebSocket(context.Background(), &AgentRequest{
		Model:              "gpt-test",
		Prompt:             "review",
		ThreadID:           "thread-1",
		PreviousResponseID: "warm-1",
		InputItems: []any{
			map[string]any{"type": "function_call", "namespace": "mcp__alpha", "name": "spawn", "arguments": "{}", "call_id": "call-1"},
		},
		Tools:              []any{guardianReplayNamespace()},
		GuardianReplayTool: guardianReplayNamespace(),
	})
	if err != nil {
		t.Fatalf("RunWebSocket() error = %v", err)
	}
	if _, present := received["previous_response_id"]; present {
		t.Fatalf("replay request kept previous_response_id: %#v", received["previous_response_id"])
	}
	tools, ok := received["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("payload tools = %#v, want the replay namespace", received["tools"])
	}
	namespace := tools[0].(map[string]any)
	children, _ := namespace["tools"].([]any)
	if len(children) != 1 {
		t.Fatalf("replayed children = %#v", namespace["tools"])
	}
	if child := children[0].(map[string]any); child["name"] != "spawn" || child["defer_loading"] != true {
		t.Fatalf("replayed tool = %#v", child)
	}
}
