package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/codexapi"
)

// These tests mirror Rust #65608: codex-rs/rmcp-client/src/request_hook_tests.rs
// and the request-hook cases in core/tests/suite/mcp_extension_protocol.rs.

func TestMcpRequestHookCannotRemoveExistingMetadataLikeRust(t *testing.T) {
	meta := map[string]any{"progressToken": float64(1)}
	edits := &McpRequestEdits{Meta: []McpMetadataEdit{{Path: []string{"progressToken"}, Remove: true}}}
	if _, err := edits.ApplyMeta(meta); err == nil {
		t.Fatal("ApplyMeta() accepted removing existing metadata")
	}
	if _, exists := meta["progressToken"]; !exists {
		t.Fatal("ApplyMeta() mutated the rejected request metadata")
	}
}

func TestMcpRequestHookPathsAreOrderedLiteralKeysAndFailAtomicallyLikeRust(t *testing.T) {
	path := []string{"example/context", "a/b"}
	edits := &McpRequestEdits{Meta: []McpMetadataEdit{
		{Path: path, Value: float64(1)},
		{Path: path, Value: float64(2)},
	}}
	applied, err := edits.ApplyMeta(nil)
	if err != nil {
		t.Fatalf("ApplyMeta() error = %v", err)
	}
	contextValue, _ := applied.(map[string]any)["example/context"].(map[string]any)
	if contextValue["a/b"] != float64(2) {
		t.Fatalf("ordered edits produced %#v", applied)
	}
	for _, invalid := range [][]string{{}, {""}, {"example/context", "a/b", "child"}} {
		rejected := &McpRequestEdits{Meta: []McpMetadataEdit{
			{Path: path, Value: float64(1)},
			{Path: path, Value: float64(2)},
			{Path: invalid, Value: false},
		}}
		empty, err := rejected.ApplyMeta(nil)
		if err == nil {
			t.Fatalf("ApplyMeta(%#v) accepted an invalid path", invalid)
		}
		if empty != nil {
			t.Fatalf("ApplyMeta(%#v) returned metadata for a rejected edit", invalid)
		}
	}
	remove := &McpRequestEdits{Meta: []McpMetadataEdit{{Path: path, Remove: true}}}
	applied, err = remove.ApplyMeta(applied)
	if err != nil {
		t.Fatalf("ApplyMeta() remove error = %v", err)
	}
	contextValue, _ = applied.(map[string]any)["example/context"].(map[string]any)
	if len(contextValue) != 0 {
		t.Fatalf("remove produced %#v", contextValue)
	}
	if _, err := remove.ApplyMeta(applied); err == nil {
		t.Fatal("ApplyMeta() removed a missing metadata target")
	}
}

func TestMcpRequestHookRetriesReusePreparationButKeepFreshSessionMetadataLikeRust(t *testing.T) {
	var preparations atomic.Int64
	provider := NewMcpRequestHookProvider(func(_ context.Context, request McpRequestLike) (McpRequestEdits, error) {
		preparations.Add(1)
		return McpRequestEdits{
			Meta: []McpMetadataEdit{{
				Path:  []string{codexapi.TurnMetadataHeader, "extra"},
				Value: map[string]any{"test": true},
			}},
			Headers: http.Header{"X-Test": []string{request.Method}},
		}, nil
	})
	cache := &mcpRequestEditsCache{}
	for attempt := 1; attempt <= 2; attempt++ {
		meta := map[string]any{
			"progressToken":             float64(attempt),
			codexapi.TurnMetadataHeader: map[string]any{"turn_id": "one"},
		}
		edits, err := cache.editsFor(context.Background(), provider, "tools/call", "test", meta)
		if err != nil {
			t.Fatalf("editsFor() error = %v", err)
		}
		applied, err := edits.ApplyMeta(meta)
		if err != nil {
			t.Fatalf("ApplyMeta() error = %v", err)
		}
		headers := http.Header{}
		if err := edits.ApplyHeaders(headers); err != nil {
			t.Fatalf("ApplyHeaders() error = %v", err)
		}
		if headers.Get("X-Test") != "tools/call" {
			t.Fatalf("hook headers = %#v", headers)
		}
		if err := edits.ApplyHeaders(headers); err == nil {
			t.Fatal("ApplyHeaders() overwrote a header that already exists")
		}
		object, _ := applied.(map[string]any)
		if object["progressToken"] != float64(attempt) {
			t.Fatalf("attempt %d lost its fresh metadata: %#v", attempt, object)
		}
		turn, _ := object[codexapi.TurnMetadataHeader].(map[string]any)
		extra, _ := turn["extra"].(map[string]any)
		if extra["test"] != true {
			t.Fatalf("attempt %d missing prepared edits: %#v", attempt, object)
		}
	}
	if preparations.Load() != 1 {
		t.Fatalf("preparations = %d, want one preparation shared by both attempts", preparations.Load())
	}
	conflicting := map[string]any{
		codexapi.TurnMetadataHeader: map[string]any{"turn_id": "one", "extra": "core-owned"},
	}
	edits, err := cache.editsFor(context.Background(), provider, "tools/call", "test", nil)
	if err != nil {
		t.Fatalf("editsFor() error = %v", err)
	}
	if _, err := edits.ApplyMeta(conflicting); err == nil {
		t.Fatal("ApplyMeta() overwrote a Core-owned turn field")
	}
}

func TestMcpRequestHookNestedReadOnlyMarkerSurvivesContextRefreshLikeRust(t *testing.T) {
	turn := codexapi.TurnMetadataHeader
	path := []string{turn, "mcp_request_meta"}
	edits := &McpRequestEdits{}
	for _, marker := range []any{true, false, nil} {
		fields := map[string]any{mcpReadOnlyToolsMetaKey: marker}
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		original, _ := json.Marshal(map[string]any{"mcp_request_meta": string(encoded)})
		meta := map[string]any{turn: string(original)}
		enriched := map[string]any{mcpReadOnlyToolsMetaKey: marker, "openai/library_access_restricted": true}
		edits.Meta = []McpMetadataEdit{{Path: path, Value: enriched}}
		applied, err := edits.ApplyMeta(meta)
		if err != nil {
			t.Fatalf("ApplyMeta() error = %v", err)
		}
		appliedTurn, _ := applied.(map[string]any)[turn].(map[string]any)
		appliedMeta, _ := appliedTurn["mcp_request_meta"].(map[string]any)
		if appliedMeta["openai/library_access_restricted"] != true {
			t.Fatalf("enriched metadata = %#v", applied)
		}
		leaf := append(append([]string{}, path...), mcpReadOnlyToolsMetaKey)
		for _, edit := range []McpMetadataEdit{
			{Path: leaf, Value: marker != true},
			{Path: leaf, Remove: true},
		} {
			edits.Meta = []McpMetadataEdit{edit}
			if _, err := edits.ApplyMeta(applied); err == nil {
				t.Fatalf("ApplyMeta(%#v) changed the read-only marker", edit)
			}
		}
	}
	edits.Meta = []McpMetadataEdit{{Path: path, Remove: true}}
	for _, invalid := range []any{"broken", "[]", nil} {
		meta := map[string]any{turn: map[string]any{"mcp_request_meta": invalid}}
		before := cloneJSONValue(meta)
		if _, err := edits.ApplyMeta(meta); err == nil {
			t.Fatalf("ApplyMeta() accepted invalid mcp_request_meta %#v", invalid)
		}
		if got, want := mustJSON(t, meta), mustJSON(t, before); got != want {
			t.Fatalf("rejected edit mutated metadata: %s != %s", got, want)
		}
	}
}

func TestMcpRequestHookHeadersCannotChangeCredentialsOrTransportControlsLikeRust(t *testing.T) {
	headers := http.Header{}
	headers.Set("X-Configured", "keep")
	headers.Set("X-Credential", "secret")
	before := headers.Clone()
	for _, name := range []string{
		"authorization",
		"cookie",
		"host",
		"mcp-session-id",
		"x-openai-actor-authorization",
		"x-openai-agent-assertion",
		"x-openai-fedramp",
		"x-forwarded-host",
		"x-api-key",
		"x-envoy-retry-on",
		"x-configured",
		"x-credential",
		"x-codex-agent-scope",
		"x-openai-trusted-request-country",
		"x-openai-internal-caller",
		"chatgpt-account-id",
		"x-openai-product-sku",
		"x-openai-connectors-authorization-schema",
		"x-real-ip",
		"x-original-forwarded-for",
		"x-original-url",
		"x-original-uri",
		"x-rewrite-url",
		"x-http-method",
		"x-http-method-override",
		"x-method-override",
		"x-auth-token",
		"x-pagination-token",
	} {
		edits := &McpRequestEdits{Headers: http.Header{"X-Example": []string{"valid"}}}
		edits.Headers.Set(name, "root")
		if err := edits.ApplyHeaders(headers); err == nil {
			t.Fatalf("ApplyHeaders() accepted protected header %q", name)
		}
		if got, want := mustJSON(t, headers), mustJSON(t, before); got != want {
			t.Fatalf("rejected header %q mutated headers: %s != %s", name, got, want)
		}
	}
	duplicate := &McpRequestEdits{Headers: http.Header{
		"X-Openai-External-Mcp-Route": []string{"example"},
		"X-Example":                   []string{"one", "two"},
	}}
	if err := duplicate.ApplyHeaders(headers); err == nil {
		t.Fatal("ApplyHeaders() accepted a multi-valued header")
	}
	if got, want := mustJSON(t, headers), mustJSON(t, before); got != want {
		t.Fatalf("multi-valued header mutated headers: %s != %s", got, want)
	}
	duplicate.Headers.Del("X-Example")
	if err := duplicate.ApplyHeaders(headers); err != nil {
		t.Fatalf("ApplyHeaders() error = %v", err)
	}
	if headers.Get("X-Openai-External-Mcp-Route") != "example" || headers.Get("X-Credential") != "secret" {
		t.Fatalf("headers = %#v", headers)
	}
}

func TestMcpRequestHookCustomHeadersOutsideReservedNamesAreAddOnlyLikeRust(t *testing.T) {
	edits := &McpRequestEdits{Headers: http.Header{}}
	for _, name := range []string{"x-credential", "x-auth-user", "x-original-label", "x-rewrite-note", "x-http-trace"} {
		edits.Headers.Set(name, "value")
	}
	headers := http.Header{}
	if err := edits.ApplyHeaders(headers); err != nil {
		t.Fatalf("ApplyHeaders() error = %v", err)
	}
	if got, want := mustJSON(t, headers), mustJSON(t, edits.Headers); got != want {
		t.Fatalf("headers = %s, want %s", got, want)
	}
	if err := edits.ApplyHeaders(headers); err == nil {
		t.Fatal("ApplyHeaders() added a header twice")
	}
}

func TestMcpRequestHookPreservesProtocolMetadataAndCoreTurnFieldsLikeRust(t *testing.T) {
	for _, key := range []string{
		"openai/readOnly",
		"traceparent",
		"progressToken",
		"codex/connectionLease",
		"io.modelcontextprotocol/clientInfo",
	} {
		if err := validateMcpMetadataEdit([]string{key}, nil); err == nil {
			t.Fatalf("validateMcpMetadataEdit(%q) accepted protected metadata", key)
		}
	}
	turn := codexapi.TurnMetadataHeader
	edits := &McpRequestEdits{}
	for _, original := range []any{map[string]any{"turn_id": "one"}, `{"turn_id":"one"}`} {
		meta := map[string]any{turn: original}
		for _, path := range [][]string{
			{turn},
			{turn, "turn_id"},
			{turn, "turn_id", "nested"},
		} {
			for _, edit := range []McpMetadataEdit{
				{Path: path, Value: "one"},
				{Path: path, Remove: true},
			} {
				edits.Meta = []McpMetadataEdit{edit}
				if _, err := edits.ApplyMeta(meta); err == nil {
					t.Fatalf("ApplyMeta(%#v) changed a Core turn field", path)
				}
			}
		}
		edits.Meta = []McpMetadataEdit{{Path: []string{turn, "plugins"}, Value: []any{}}}
		applied, err := edits.ApplyMeta(meta)
		if err != nil {
			t.Fatalf("ApplyMeta() error = %v", err)
		}
		appliedTurn, _ := applied.(map[string]any)[turn].(map[string]any)
		if appliedTurn["turn_id"] != "one" {
			t.Fatalf("turn metadata = %#v", appliedTurn)
		}
		if plugins, ok := appliedTurn["plugins"].([]any); !ok || len(plugins) != 0 {
			t.Fatalf("turn metadata plugins = %#v", appliedTurn["plugins"])
		}
	}
	edits.Meta = []McpMetadataEdit{{Path: []string{turn, "plugins"}, Value: []any{}}}
	for _, invalid := range []any{"broken", "[]", float64(42)} {
		meta := map[string]any{turn: invalid}
		if _, err := edits.ApplyMeta(meta); err == nil {
			t.Fatalf("ApplyMeta() accepted invalid turn metadata %#v", invalid)
		}
	}
}

// recordingMcpServer is a Streamable HTTP MCP server that records every message
// and the headers it arrived with.
type recordingMcpServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	methods  []string
	bodies   []map[string]any
	headers  []http.Header
	failures map[string]int
}

func newRecordingMcpServer(t *testing.T) *recordingMcpServer {
	t.Helper()
	recorder := &recordingMcpServer{failures: map[string]int{}}
	recorder.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var request struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("Decode() error = %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]any
		_ = json.Unmarshal(request.Params, &body)
		recorder.mu.Lock()
		recorder.methods = append(recorder.methods, request.Method)
		recorder.bodies = append(recorder.bodies, map[string]any{"method": request.Method, "params": body})
		recorder.headers = append(recorder.headers, r.Header.Clone())
		failures := recorder.failures[request.Method]
		if failures > 0 {
			recorder.failures[request.Method] = failures - 1
		}
		recorder.mu.Unlock()
		if failures > 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch request.Method {
		case "initialize":
			w.Header().Set(mcpHTTPSessionIDHeader, "hook-session")
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "hook-test", "version": "1"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{map[string]any{"name": "echo"}}})
		case "tools/call":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"content": []map[string]string{{"type": "text", "text": "ok"}}})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	t.Cleanup(recorder.server.Close)
	return recorder
}

func (s *recordingMcpServer) snapshot() ([]string, []map[string]any, []http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods...),
		append([]map[string]any(nil), s.bodies...),
		append([]http.Header(nil), s.headers...)
}

func (s *recordingMcpServer) failNext(method string, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method] = times
}

// preparingTurnHook mirrors Rust test PrepareTurn: it rejects one method and
// otherwise prepares a turn-envelope field, a host namespace and three headers.
func preparingTurnHook(rejected string) McpRequestHook {
	return func(_ context.Context, request McpRequestLike) (McpRequestEdits, error) {
		if rejected != "" && request.Method == rejected {
			return McpRequestEdits{}, errors.New("rejected " + request.Method)
		}
		edits := McpRequestEdits{
			Meta: []McpMetadataEdit{
				{Path: []string{codexapi.TurnMetadataHeader, "mcp_request_meta"}, Value: map[string]any{"method": request.Method}},
				{Path: []string{"example/context"}, Value: request.Method},
			},
			Headers: http.Header{
				"X-Test-Hook":           []string{rejectedOrDefault(rejected)},
				"X-Codex-Turn-Metadata": []string{request.Method},
				"X-Test-Method":         []string{request.Method},
			},
		}
		return edits, nil
	}
}

func rejectedOrDefault(rejected string) string {
	if rejected == "" {
		return "default"
	}
	return rejected
}

func checkPreparedRequestsLikeRust(t *testing.T, methods []string, bodies []map[string]any, headers []http.Header) {
	t.Helper()
	for index, method := range methods {
		params := bodies[index]["params"].(map[string]any)
		meta, _ := params["_meta"].(map[string]any)
		turn, _ := meta[codexapi.TurnMetadataHeader].(map[string]any)
		requestMeta, _ := turn["mcp_request_meta"].(map[string]any)
		if requestMeta["method"] != method {
			t.Fatalf("%s: turn metadata = %#v", method, meta)
		}
		if meta["example/context"] != method {
			t.Fatalf("%s: host metadata = %#v", method, meta)
		}
		if headers[index].Get("X-Test-Method") != method {
			t.Fatalf("%s: x-test-method = %q", method, headers[index].Get("X-Test-Method"))
		}
		if headers[index].Get("X-Codex-Turn-Metadata") != method {
			t.Fatalf("%s: x-codex-turn-metadata = %q", method, headers[index].Get("X-Codex-Turn-Metadata"))
		}
	}
}

func TestMcpRequestHookPreparesNegotiationAndToolMessagesLikeRust(t *testing.T) {
	server := newRecordingMcpServer(t)
	config, err := SetMcpRequestHook(&ServerConfig{URL: server.server.URL, Enabled: true, DisableRedirects: false}, NewMcpRequestHookProvider(preparingTurnHook("")))
	if err != nil {
		t.Fatalf("SetMcpRequestHook() error = %v", err)
	}
	if !config.DisableRedirects {
		t.Fatal("SetMcpRequestHook() left redirects enabled")
	}
	client := newMCPHTTPClient(config)
	turnMetadata, _ := json.Marshal(map[string]any{"turn_id": "turn-hook"})
	meta := map[string]any{codexapi.TurnMetadataHeader: string(turnMetadata), "source": "test-client"}
	tools, _, err := listMCPHTTPToolsWithContext(context.Background(), client, &httpClientCallOptions{ServerName: "hook", ThreadID: "thread-hook"})
	if err != nil {
		t.Fatalf("listMCPHTTPToolsWithContext() error = %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %#v", tools)
	}
	var result struct {
		Content []map[string]string `json:"content"`
	}
	params := mcpToolCallParams(config, "echo", map[string]any{"text": "hi"}, meta)
	if err := client.CallWithOptionsContext(context.Background(), &httpClientCallOptions{ServerName: "hook", ThreadID: "thread-hook"}, "tools/call", params, &result); err != nil {
		t.Fatalf("tools/call error = %v", err)
	}
	methods, bodies, headers := server.snapshot()
	want := []string{"initialize", "notifications/initialized", "tools/list", "tools/call"}
	if strings.Join(methods, ",") != strings.Join(want, ",") {
		t.Fatalf("methods = %#v, want %#v", methods, want)
	}
	checkPreparedRequestsLikeRust(t, methods, bodies, headers)
	for index, method := range methods {
		if headers[index].Get("X-Test-Hook") != "default" {
			t.Fatalf("%s: x-test-hook = %q", method, headers[index].Get("X-Test-Hook"))
		}
		if headers[index].Get("Authorization") != "" {
			t.Fatalf("%s: hook supplied an authorization header", method)
		}
	}
}

func TestMcpRequestHookRejectsProtectedEditsBeforeSendingLikeRust(t *testing.T) {
	server := newRecordingMcpServer(t)
	hook := func(_ context.Context, request McpRequestLike) (McpRequestEdits, error) {
		if request.Method != "tools/call" {
			return McpRequestEdits{}, nil
		}
		attempt, _ := request.Meta["test/reject"].(string)
		edits := McpRequestEdits{}
		switch attempt {
		case "header":
			edits.Headers = http.Header{"X-Openai-Agent-Assertion": []string{"fake"}}
		case "read-only":
			edits.Meta = []McpMetadataEdit{{Path: []string{mcpReadOnlyToolsMetaKey}, Value: false}}
		default:
			edits.Meta = []McpMetadataEdit{{Path: []string{codexapi.TurnMetadataHeader, "turn_id"}, Value: "rewritten"}}
		}
		return edits, nil
	}
	config, err := SetMcpRequestHook(&ServerConfig{URL: server.server.URL, Enabled: true}, NewMcpRequestHookProvider(hook))
	if err != nil {
		t.Fatalf("SetMcpRequestHook() error = %v", err)
	}
	client := newMCPHTTPClient(config)
	turnMetadata, _ := json.Marshal(map[string]any{"turn_id": "original"})
	for _, attempt := range []string{"header", "read-only", "turn"} {
		meta := map[string]any{"test/reject": attempt, codexapi.TurnMetadataHeader: string(turnMetadata)}
		params := mcpToolCallParams(config, "echo", map[string]any{"text": "hi"}, meta)
		var result struct{}
		err := client.CallWithOptionsContext(context.Background(), nil, "tools/call", params, &result)
		if err == nil {
			t.Fatalf("attempt %q reached the server with a protected edit", attempt)
		}
	}
	methods, _, _ := server.snapshot()
	for _, method := range methods {
		if method == "tools/call" {
			t.Fatalf("rejected edits reached the transport: %#v", methods)
		}
	}
}

func TestMcpRequestHookReusesPreparationAcrossToolListRetriesLikeRust(t *testing.T) {
	server := newRecordingMcpServer(t)
	var preparations atomic.Int64
	hook := func(_ context.Context, request McpRequestLike) (McpRequestEdits, error) {
		preparations.Add(1)
		return McpRequestEdits{
			Meta:    []McpMetadataEdit{{Path: []string{"example/context"}, Value: request.Method}},
			Headers: http.Header{"X-Test-Method": []string{request.Method}},
		}, nil
	}
	config, err := SetMcpRequestHook(&ServerConfig{URL: server.server.URL, Enabled: true}, NewMcpRequestHookProvider(hook))
	if err != nil {
		t.Fatalf("SetMcpRequestHook() error = %v", err)
	}
	client := newMCPHTTPClient(config)
	client.retrySleep = func(time.Duration) {}
	server.failNext("tools/list", 1)
	if _, _, err := listMCPHTTPToolsWithContext(context.Background(), client, nil); err != nil {
		t.Fatalf("listMCPHTTPToolsWithContext() error = %v", err)
	}
	methods, _, _ := server.snapshot()
	listRequests := 0
	for _, method := range methods {
		if method == "tools/list" {
			listRequests++
		}
	}
	if listRequests != 2 {
		t.Fatalf("tools/list requests = %d, want a retried call", listRequests)
	}
	if preparations.Load() != 3 {
		// initialize, notifications/initialized and one shared tools/list
		// preparation: the retry reuses it instead of asking the hook again.
		t.Fatalf("preparations = %d, want 3", preparations.Load())
	}
}

func TestMcpRequestHookRejectsHandshakeMessageAtStartupLikeRust(t *testing.T) {
	for _, method := range []string{"initialize", "notifications/initialized"} {
		t.Run(method, func(t *testing.T) {
			server := newRecordingMcpServer(t)
			config, err := SetMcpRequestHook(&ServerConfig{URL: server.server.URL, Enabled: true}, NewMcpRequestHookProvider(preparingTurnHook(method)))
			if err != nil {
				t.Fatalf("SetMcpRequestHook() error = %v", err)
			}
			client := newMCPHTTPClient(config)
			_, _, err = listMCPHTTPToolsWithContext(context.Background(), client, nil)
			if err == nil || !strings.Contains(err.Error(), "rejected "+method) {
				t.Fatalf("startup error = %v, want the hook's rejection", err)
			}
			methods, _, _ := server.snapshot()
			if method == "initialize" && len(methods) != 0 {
				t.Fatalf("a rejected initialize still sent %#v", methods)
			}
			if method == "notifications/initialized" && strings.Join(methods, ",") != "initialize" {
				t.Fatalf("methods = %#v, want only initialize", methods)
			}
		})
	}
}

func TestMcpRequestHookRequiresHostLocalHTTPLikeRust(t *testing.T) {
	provider := NewMcpRequestHookProvider(preparingTurnHook(""))
	if _, err := SetMcpRequestHook(&ServerConfig{Command: "server", Enabled: true}, provider); err == nil {
		t.Fatal("SetMcpRequestHook() accepted a stdio server")
	}
	remote := ServerConfig{URL: "https://example.test/mcp", Enabled: true}
	remote.EnvironmentID = "env-remote"
	if _, err := SetMcpRequestHook(&remote, provider); err == nil {
		t.Fatal("SetMcpRequestHook() accepted a remote environment server")
	}
	client := newMCPHTTPClient(&ServerConfig{Command: "server", Enabled: true, RequestHook: provider})
	if err := client.reinitialize(context.Background()); err == nil || !strings.Contains(err.Error(), "host-local HTTP") {
		t.Fatalf("reinitialize() error = %v, want a host-local HTTP rejection", err)
	}
}

func TestMcpRequestHookChangesConnectionAndCatalogIdentityLikeRust(t *testing.T) {
	first := NewMcpRequestHookProvider(preparingTurnHook(""))
	second := NewMcpRequestHookProvider(preparingTurnHook(""))
	base := ServerConfig{URL: "https://example.test/mcp", Enabled: true}
	withFirst := base
	withFirst.RequestHook = first
	withSecond := base
	withSecond.RequestHook = second
	key := mcpConnectionCacheKey(&withFirst, false)
	if key == mcpConnectionCacheKey(&withSecond, false) {
		t.Fatal("connection identity ignored a replaced request hook")
	}
	if key == mcpConnectionCacheKey(&base, false) {
		t.Fatal("connection identity ignored an attached request hook")
	}
	if _, eligible := mcpToolCatalogGraceKey("docs", &withFirst, false, false, false); eligible {
		t.Fatal("a hook-backed server joined the shared tool catalog cache")
	}
	if mcpToolCatalogCacheEligible(&withFirst, false) {
		t.Fatal("a hook-backed server joined the shared startup catalog")
	}
	if !mcpToolCatalogCacheEligible(&base, false) {
		t.Fatal("a plain HTTP server lost its shared catalog eligibility")
	}
}

func TestMcpRequestHookWinsOverACarriedRegistrationLikeRust(t *testing.T) {
	provider := NewMcpRequestHookProvider(preparingTurnHook(""))
	config, err := SetMcpRequestHook(&ServerConfig{URL: "https://example.test/mcp", Enabled: true}, provider)
	if err != nil {
		t.Fatalf("SetMcpRequestHook() error = %v", err)
	}
	resolved := ResolveCatalog([]CatalogAction{{
		Name:   "docs",
		Source: CatalogSourceConfig,
		Config: *config,
	}})
	if got := resolved.Servers["docs"]; got.RequestHook != provider {
		t.Fatalf("resolved request hook = %#v", got.RequestHook)
	}
	materialized := map[string]ServerConfig{"docs": *config}
	carried := resolved.WithMaterializedServers(materialized)
	if got := carried.Servers["docs"].Config.RequestHook; got != provider {
		t.Fatalf("materialized request hook = %#v", got)
	}
	changedTransport := *config
	changedTransport.URL = "https://example.test/other"
	disabled := resolved.WithMaterializedServers(map[string]ServerConfig{"docs": changedTransport})
	if got := disabled.Servers["docs"].Config; got.Enabled || got.RequestHook != nil {
		t.Fatalf("a changed transport kept the hook: %#v", got)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	return string(data)
}
