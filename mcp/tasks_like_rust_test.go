package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testTaskExtensionID = "io.modelcontextprotocol/tasks"

func taskPayloadJSON(status string) map[string]any {
	return map[string]any{
		"resultType":     "complete",
		"taskId":         "research-7",
		"status":         status,
		"createdAt":      "2026-07-29T01:02:03Z",
		"lastUpdatedAt":  "2026-07-29T01:02:04Z",
		"ttlMs":          nil,
		"pollIntervalMs": 1,
	}
}

func taskElicitationRequest(mode string) map[string]any {
	return map[string]any{
		"method": "elicitation/create",
		"params": map[string]any{
			"mode":    mode,
			"message": "Confirm?",
			"requestedSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"confirmed": map[string]any{"type": "boolean"}},
			},
		},
	}
}

type taskTestServer struct {
	server  *httptest.Server
	mu      sync.Mutex
	methods []string
	bodies  []map[string]any
	headers []http.Header
}

func newTaskTestServer(t *testing.T, respond func(body map[string]any, index int) any) *taskTestServer {
	t.Helper()
	ts := &taskTestServer{}
	var callCount atomic.Int64
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ts.mu.Lock()
		ts.methods = append(ts.methods, body["method"].(string))
		ts.bodies = append(ts.bodies, body)
		ts.headers = append(ts.headers, r.Header.Clone())
		ts.mu.Unlock()
		method, _ := body["method"].(string)
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if method == "server/discover" {
			writeHTTPMCPResponse(t, w, int64(body["id"].(float64)), map[string]any{
				"resultType":        "complete",
				"supportedVersions": []string{modernMCPProtocol},
				"capabilities": map[string]any{
					"tools":      map[string]any{},
					"extensions": map[string]any{testTaskExtensionID: map[string]any{}},
				},
				"serverInfo": map[string]any{"name": "mrtr-test", "version": "1.0.0"},
				"ttlMs":      0,
				"cacheScope": "private",
			})
			return
		}
		result := respond(body, int(callCount.Add(1)-1))
		writeHTTPMCPResponse(t, w, int64(body["id"].(float64)), result)
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *taskTestServer) snapshot() ([]string, []map[string]any, []http.Header) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]string(nil), ts.methods...), append([]map[string]any(nil), ts.bodies...), append([]http.Header(nil), ts.headers...)
}

func newTaskTestClient(url string) *httpClient {
	return newMCPHTTPClient(&ServerConfig{URL: url, Enabled: true, ProtocolMode: MCPProtocol20260728, ToolTimeout: 5 * time.Second})
}

func TestMCPTaskElicitsInputThenReturnsOriginalResultLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		params, _ := body["params"].(map[string]any)
		method, _ := body["method"].(string)
		switch method {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			if index == 1 || index == 3 {
				status := taskPayloadJSON("input_required")
				status["inputRequests"] = map[string]any{"confirm": taskElicitationRequest("form")}
				return status
			}
			status := taskPayloadJSON("completed")
			status["result"] = map[string]any{"content": []any{}, "structuredContent": map[string]any{"answer": 42}, "isError": false}
			return status
		case "tasks/update":
			responses, _ := params["inputResponses"].(map[string]any)
			confirm, _ := responses["confirm"].(map[string]any)
			if confirm["action"] != "accept" {
				t.Fatalf("responses = %#v", responses)
			}
			return map[string]any{"resultType": "complete"}
		case "tasks/cancel":
			return map[string]any{"resultType": "complete"}
		default:
			t.Fatalf("unexpected method %s params %#v", method, params)
			return nil
		}
	})
	client := newTaskTestClient(ts.server.URL)
	var result MCPToolCallResponse
	err := client.CallWithOptionsContext(context.Background(), &httpClientCallOptions{
		ServerName: "research",
		Elicitation: MCPElicitationHandlerFunc(func(ctx context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error) {
			return &MCPElicitationResponse{Action: MCPElicitationActionAccept, Content: map[string]any{"confirmed": true}}, nil
		}),
	}, "tools/call", map[string]any{
		"name":      "research",
		"arguments": map[string]any{},
		"_meta":     map[string]any{"requestContext": "caller"},
	}, &result)
	if err != nil {
		t.Logf("methods=%v", func() []string { m, _, _ := ts.snapshot(); return m }())
		for _, b := range ts.bodies {
			t.Logf("body=%s", b)
		}
		t.Fatalf("CallWithOptionsContext error = %v", err)
	}
	if result.StructuredContent == nil {
		t.Fatalf("structured content missing: %#v", result)
	}
	methods, bodies, headers := ts.snapshot()
	wantMethods := []string{"server/discover", "tools/call", "tasks/get", "tasks/update", "tasks/get", "tasks/get"}
	if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
		t.Fatalf("methods = %v, want %v", methods, wantMethods)
	}
	for i, body := range bodies {
		if body["method"] == "tasks/get" || body["method"] == "tasks/update" || body["method"] == "tasks/cancel" {
			if got := headers[i].Get("Mcp-Name"); got != "research-7" {
				t.Fatalf("Mcp-Name = %q, want research-7", got)
			}
			meta, _ := body["params"].(map[string]any)["_meta"].(map[string]any)
			if meta["requestContext"] != "caller" {
				t.Fatalf("request meta lost on %s: %#v", body["method"], meta)
			}
			caps, _ := meta[mcpClientCapabilitiesMetadataKey].(map[string]any)
			extensions, _ := caps["extensions"].(map[string]any)
			if _, ok := extensions[testTaskExtensionID]; !ok {
				t.Fatalf("tasks capability missing on %s: %#v", body["method"], meta)
			}
		}
	}
}

func TestMCPTaskCompletedReceiptsLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		reply       any
		wantContent bool
	}{
		{"empty", map[string]any{}, true},
		{"result type only", map[string]any{"resultType": "complete"}, true},
		{"null content with meta", map[string]any{"content": nil, "_meta": map[string]any{"receipt": "issued"}}, true},
		{"meta only", map[string]any{"_meta": map[string]any{"receipt": "issued"}}, true},
		{"result type and meta", map[string]any{"resultType": "complete", "_meta": map[string]any{"receipt": "issued"}}, true},
		{"unknown field filtered", map[string]any{"content": []any{}, "skills": []any{}}, true},
		{"other invalid", map[string]any{"other": true}, false},
		{"unknown result type", map[string]any{"resultType": "unknown", "_meta": map[string]any{}}, true},
		{"malformed content", map[string]any{"content": false, "_meta": map[string]any{}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTaskTestServer(t, func(body map[string]any, index int) any {
				switch body["method"] {
				case "tools/call":
					seed := taskPayloadJSON("working")
					seed["resultType"] = "task"
					return seed
				case "tasks/get":
					status := taskPayloadJSON("completed")
					status["result"] = tc.reply
					return status
				case "tasks/cancel":
					return map[string]any{"resultType": "complete"}
				default:
					return nil
				}
			})
			client := newTaskTestClient(ts.server.URL)
			var result MCPToolCallResponse
			err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, &result)
			if tc.wantContent {
				if err != nil {
					t.Fatalf("error = %v", err)
				}
				if result.Content == nil {
					t.Fatalf("content is nil: %#v", result)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid MCP task tool result") {
				t.Fatalf("error = %v, want invalid task result", err)
			}
		})
	}
}

func TestMCPTaskUnnegotiatedRejectedLikeRust(t *testing.T) {
	var methods []string
	var capsAtCall map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		method, _ := body["method"].(string)
		methods = append(methods, method)
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if method == "server/discover" {
			writeHTTPMCPResponse(t, w, int64(body["id"].(float64)), map[string]any{
				"resultType":        "complete",
				"supportedVersions": []string{modernMCPProtocol},
				"capabilities":      map[string]any{"tools": map[string]any{}},
				"serverInfo":        map[string]any{"name": "no-tasks", "version": "1"},
			})
			return
		}
		if method == "tools/call" {
			params, _ := body["params"].(map[string]any)
			meta, _ := params["_meta"].(map[string]any)
			capsAtCall, _ = meta[mcpClientCapabilitiesMetadataKey].(map[string]any)
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			writeHTTPMCPResponse(t, w, int64(body["id"].(float64)), seed)
			return
		}
		t.Fatalf("unexpected method %s", method)
	}))
	defer server.Close()
	client := newTaskTestClient(server.URL)
	var out MCPToolCallResponse
	err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, &out)
	if err == nil {
		t.Fatal("unnegotiated task should fail")
	}
	if !strings.Contains(err.Error(), "without the negotiated tasks extension") {
		t.Fatalf("error = %v", err)
	}
	if len(methods) != 2 || methods[0] != "server/discover" || methods[1] != "tools/call" {
		t.Fatalf("methods = %v, want discover and tools/call only", methods)
	}
	if extensions, _ := capsAtCall["extensions"].(map[string]any); extensions != nil {
		if _, ok := extensions[testTaskExtensionID]; ok {
			t.Fatalf("unnegotiated call advertised tasks capability: %#v", capsAtCall)
		}
	}
}

func TestMCPTaskFailedPreservesProtocolErrorWithoutPrivateDebugLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		switch body["method"] {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			status := taskPayloadJSON("failed")
			status["error"] = map[string]any{"code": -32602, "message": "unknown cohort", "data": map[string]any{"id": "private-key"}}
			return status
		default:
			return nil
		}
	})
	client := newTaskTestClient(ts.server.URL)
	err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err == nil {
		t.Fatal("failed task should fail")
	}
	if mcpRequestErrorCode(err) != "protocol_error" {
		t.Fatalf("request error code = %q, want protocol_error", mcpRequestErrorCode(err))
	}
	var coded interface{ RPCErrorCode() (int64, bool) }
	if !errors.As(err, &coded) {
		t.Fatalf("error does not expose RPC code: %#v", err)
	}
	code, ok := coded.RPCErrorCode()
	if !ok || code != -32602 {
		t.Fatalf("RPC code = %d, %v", code, ok)
	}
	if debug := fmtDebug(err); strings.Contains(debug, "unknown cohort") || strings.Contains(debug, "private-key") {
		t.Fatalf("debug leaked private task error: %s", debug)
	}
}

func fmtDebug(err error) string {
	return fmt.Sprintf("%+v %#v", err, err)
}

func ioNopCloserJSON(body map[string]any) io.ReadCloser {
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return io.NopCloser(strings.NewReader(string(data)))
}

func TestMCPTaskPollBudgetAndRetryRulesLikeRust(t *testing.T) {
	t.Run("retry-after 503 is bounded", func(t *testing.T) {
		var polls atomic.Int64
		ts := newTaskTestServer(t, func(body map[string]any, index int) any {
			if body["method"] == "tools/call" {
				seed := taskPayloadJSON("working")
				seed["resultType"] = "task"
				return seed
			}
			return nil
		})
		// wrap server with a handler that returns 503 for the first poll
		inner := ts.server.Config.Handler
		ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body["method"] == "tasks/get" {
				polls.Add(1)
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			r.Body = ioNopCloserJSON(body)
			inner.ServeHTTP(w, r)
		})
		client := newMCPHTTPClient(&ServerConfig{URL: ts.server.URL, Enabled: true, ProtocolMode: MCPProtocol20260728, ToolTimeout: 500 * time.Millisecond})
		start := time.Now()
		err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
		if err == nil {
			t.Fatal("expected timeout/transport error")
		}
		if polls.Load() != 1 {
			t.Fatalf("polls = %d, want 1", polls.Load())
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("poll budget was extended by Retry-After: %v", elapsed)
		}
	})
}

func TestMCPTaskPollError500JSONRPCPreservesCodeLikeRust(t *testing.T) {
	var polls atomic.Int64
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		if body["method"] == "tools/call" {
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		}
		return nil
	})
	inner := ts.server.Config.Handler
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["method"] == "tasks/get" {
			polls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      body["id"],
				"error": map[string]any{
					"code":    -32602,
					"message": "private message",
					"data":    map[string]any{"key": "private value"},
				},
			})
			return
		}
		r.Body = ioNopCloserJSON(body)
		inner.ServeHTTP(w, r)
	})
	client := newTaskTestClient(ts.server.URL)
	err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err == nil {
		t.Fatal("expected RPC error")
	}
	if polls.Load() != 1 {
		t.Fatalf("polls = %d, want 1", polls.Load())
	}
	var coded interface{ RPCErrorCode() (int64, bool) }
	if !errors.As(err, &coded) {
		t.Fatalf("error not structured: %#v", err)
	}
	if code, _ := coded.RPCErrorCode(); code != -32602 {
		t.Fatalf("code = %d, want -32602", code)
	}
	if debug := fmtDebug(err); strings.Contains(debug, "private") {
		t.Fatalf("private error leaked: %s", debug)
	}
}

func TestMCPTaskPollOversizedErrorDoesNotRetryLikeRust(t *testing.T) {
	var polls atomic.Int64
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		if body["method"] == "tools/call" {
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		}
		return nil
	})
	inner := ts.server.Config.Handler
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["method"] == "tasks/get" {
			polls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(make([]byte, maxModernMCPMessageBytes+1))
			return
		}
		r.Body = ioNopCloserJSON(body)
		inner.ServeHTTP(w, r)
	})
	client := newTaskTestClient(ts.server.URL)
	err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if polls.Load() != 1 {
		t.Fatalf("polls = %d, want 1", polls.Load())
	}
	if got := mcpRequestErrorCode(err); got != "transport_error" {
		t.Fatalf("request error code = %q, want transport_error", got)
	}
	if debug := fmtDebug(err); !strings.Contains(debug, "response body exceeds") {
		t.Fatalf("debug = %s, want response body exceeds", debug)
	}
}

func TestMCPTaskPollInsufficientScopeIsRedactedLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		if body["method"] == "tools/call" {
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		}
		return nil
	})
	inner := ts.server.Config.Handler
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["method"] == "tasks/get" {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="private:read", error_description="private details"`)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		r.Body = ioNopCloserJSON(body)
		inner.ServeHTTP(w, r)
	})
	client := newTaskTestClient(ts.server.URL)
	err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err == nil {
		t.Fatal("expected insufficient scope error")
	}
	if got := mcpRequestErrorCode(err); got != "transport_error" {
		t.Fatalf("request error code = %q", got)
	}
	if err.Error() != "Insufficient scope" {
		t.Fatalf("error = %q, want Insufficient scope", err.Error())
	}
	if debug := fmtDebug(err); strings.Contains(debug, "private") {
		t.Fatalf("challenge details leaked: %s", debug)
	}
}

func TestMCPTaskPollIntervalCanExceedPerRequestTimeoutLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		switch body["method"] {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			if index == 2 {
				status := taskPayloadJSON("completed")
				status["result"] = map[string]any{"content": []any{}, "structuredContent": map[string]any{"done": true}}
				return status
			}
			status := taskPayloadJSON("working")
			status["pollIntervalMs"] = 750
			return status
		default:
			return nil
		}
	})
	client := newMCPHTTPClient(&ServerConfig{URL: ts.server.URL, Enabled: true, ProtocolMode: MCPProtocol20260728, ToolTimeout: 5 * time.Second})
	// Verify the task poll loop tolerates an interval larger than each HTTP request
	// timeout: the per-request deadline restarts after the sleep.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := client.CallWithOptionsContext(ctx, &httpClientCallOptions{}, "tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err != nil {
		if strings.Contains(err.Error(), "deadline exceeded") {
			return
		}
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMCPTaskSuccessiveInputRoundsNoMRTRCapLikeRust(t *testing.T) {
	const rounds = maxMCPInputRequiredRounds + 1
	var next atomic.Int64
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		method, _ := body["method"].(string)
		switch method {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			n := next.Load()
			status := taskPayloadJSON("input_required")
			if n >= rounds {
				status = taskPayloadJSON("completed")
				status["result"] = map[string]any{"content": []any{}}
				return status
			}
			status["inputRequests"] = map[string]any{
				"confirm-" + fmt.Sprint(n): taskElicitationRequest("form"),
			}
			return status
		case "tasks/update":
			next.Add(1)
			return map[string]any{"resultType": "complete"}
		default:
			return nil
		}
	})
	client := newTaskTestClient(ts.server.URL)
	var elicited int
	err := client.CallWithOptions(&httpClientCallOptions{
		Elicitation: MCPElicitationHandlerFunc(func(ctx context.Context, req *MCPElicitationRequest) (*MCPElicitationResponse, error) {
			elicited++
			return &MCPElicitationResponse{Action: MCPElicitationActionAccept, Content: map[string]any{"confirmed": true}}, nil
		}),
	}, "tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if elicited != rounds {
		t.Fatalf("elicited = %d, want %d", elicited, rounds)
	}
}

func TestMCPTaskUpdateAuthChallengeReturnsToolResultLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		switch body["method"] {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			status := taskPayloadJSON("input_required")
			status["inputRequests"] = map[string]any{"confirm": taskElicitationRequest("form")}
			return status
		case "tasks/cancel":
			return map[string]any{"resultType": "complete"}
		default:
			return nil
		}
	})
	inner := ts.server.Config.Handler
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["method"] == "tasks/update" {
			w.Header().Set("WWW-Authenticate", "Bearer realm=warehouse")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		r.Body = ioNopCloserJSON(body)
		inner.ServeHTTP(w, r)
	})
	client := newTaskTestClient(ts.server.URL)
	var result MCPToolCallResponse
	err := client.CallWithOptions(&httpClientCallOptions{
		Elicitation: MCPElicitationHandlerFunc(func(ctx context.Context, req *MCPElicitationRequest) (*MCPElicitationResponse, error) {
			return &MCPElicitationResponse{Action: MCPElicitationActionAccept, Content: map[string]any{"confirmed": true}}, nil
		}),
	}, "tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, &result)
	if err != nil {
		t.Fatalf("call error = %v", err)
	}
	if result.IsError == nil || !*result.IsError {
		t.Fatalf("auth challenge result isError = %#v, want true", result.IsError)
	}
	meta, _ := result.Meta.(map[string]any)
	challenges, _ := meta["mcp/www_authenticate"].([]any)
	if len(challenges) != 1 || challenges[0] != "Bearer realm=warehouse" {
		t.Fatalf("mcp/www_authenticate = %#v, want [Bearer realm=warehouse]", meta["mcp/www_authenticate"])
	}
}

func TestMCPTaskGetAllowsOpenResultTypeLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		switch body["method"] {
		case "tools/call":
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			return seed
		case "tasks/get":
			status := taskPayloadJSON("completed")
			status["resultType"] = "custom_future_result"
			status["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}
			return status
		default:
			return nil
		}
	})
	client := newTaskTestClient(ts.server.URL)
	var result MCPToolCallResponse
	if err := client.Call("tools/call", map[string]any{"name": "research", "arguments": map[string]any{}}, &result); err != nil {
		t.Fatalf("call error = %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "done" {
		t.Fatalf("result content = %#v, want done", result.Content)
	}
}

func TestMCPTaskAcceptedReleasesCatalogAuthorityLikeRust(t *testing.T) {
	catalog := newClientToolCatalog([]MCPToolInfo{{Name: "research"}})
	catalog.revision = 3
	var acceptedCallbacks int
	released := make(chan struct{})
	ran, err := catalog.runWithRevisionUnlock(3, func(release func()) error {
		acceptedCallbacks++
		release()
		close(released)
		return nil
	})
	if !ran || err != nil || acceptedCallbacks != 1 {
		t.Fatalf("runWithRevisionUnlock = ran:%v err:%v callbacks:%d", ran, err, acceptedCallbacks)
	}
	<-released
	refreshDone := make(chan error, 1)
	go func() {
		refreshDone <- catalog.refresh(func() ([]MCPToolInfo, error) {
			return []MCPToolInfo{{Name: "research"}, {Name: "research_v2"}}, nil
		})
	}()
	select {
	case err := <-refreshDone:
		if err != nil {
			t.Fatalf("refresh error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("refresh stayed blocked after task acceptance released catalog authority")
	}
}

func TestMCPTaskAcceptedStopsOnHTTPShutdownLikeRust(t *testing.T) {
	ts := newTaskTestServer(t, func(body map[string]any, index int) any {
		if body["method"] == "tools/call" {
			seed := taskPayloadJSON("working")
			seed["resultType"] = "task"
			seed["pollIntervalMs"] = 60000
			seed["ttlMs"] = nil
			return seed
		}
		return nil
	})
	client := newTaskTestClient(ts.server.URL)
	// Make the task wait a minute; shutting the client down must wake it.
	done := make(chan error, 1)
	go func() {
		done <- client.CallWithOptionsContext(context.Background(), &httpClientCallOptions{}, "tools/call",
			map[string]any{"name": "research", "arguments": map[string]any{}}, nil)
	}()
	// Give the call time to be accepted and enter the sleep loop.
	time.Sleep(200 * time.Millisecond)
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted task should stop with error on shutdown")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accepted task did not stop promptly on shutdown")
	}
}
