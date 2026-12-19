package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/metrics"
)

func modelsHintTestServer(t *testing.T, headers map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(responsesSSE(
			`{"type":"response.created","response":{"id":"resp-hint"}}`,
			`{"type":"response.output_item.done","item":{"id":"msg-hint","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`,
			`{"type":"response.output_text.delta","delta":"ok"}`,
			`{"type":"response.completed","response":{"id":"resp-hint","output":[{"id":"msg-hint","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		)))
	}))
	t.Cleanup(server.Close)
	return server
}

// TestResponsesModelRefreshHintHeaderPrecedenceLikeRust mirrors Rust #69310: a
// per-model ETag response header keeps its scope, and x-models-etag wins when a
// server sends both scopes.
func TestResponsesModelRefreshHintHeaderPrecedenceLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		headers     map[string]string
		wantCatalog string
		wantModel   string
	}{
		{
			name:      "model scope only",
			headers:   map[string]string{"x-model-etag": "row-1"},
			wantModel: "row-1",
		},
		{
			name:        "catalog scope wins",
			headers:     map[string]string{"x-model-etag": "row-1", "x-models-etag": "catalog-1"},
			wantCatalog: "catalog-1",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := modelsHintTestServer(t, testCase.headers)
			var events []ResponsesStreamEvent
			runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
				Provider: &APIProvider{BaseURL: server.URL},
				Stream:   true,
				StreamHandler: func(event *ResponsesStreamEvent) {
					if event != nil {
						events = append(events, *event)
					}
				},
			})
			if _, err := runner.Run(context.Background(), &AgentRequest{Prompt: "hello", Model: "gpt-test"}); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			catalog := eventsByKind(events, ResponsesStreamEventModelsETag)
			modelEvents := eventsByKind(events, ResponsesStreamEventModelETag)
			if testCase.wantCatalog != "" {
				if len(catalog) != 1 || catalog[0].ModelsETag != testCase.wantCatalog {
					t.Fatalf("catalog etag events = %#v", catalog)
				}
				if len(modelEvents) != 0 {
					t.Fatalf("model etag events = %#v", modelEvents)
				}
				return
			}
			if len(modelEvents) != 1 || modelEvents[0].ModelETag != testCase.wantModel {
				t.Fatalf("model etag events = %#v", modelEvents)
			}
			if len(catalog) != 0 {
				t.Fatalf("catalog etag events = %#v", catalog)
			}
		})
	}
}

// TestResponsesWebSocketMetadataModelETagHintLikeRust mirrors Rust #69310: the
// WebSocket metadata frame carries the same scoped hints and the catalog hint
// keeps precedence.
func TestResponsesWebSocketMetadataModelETagHintLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		metadata    string
		wantCatalog string
		wantModel   string
	}{
		{
			name:      "model scope only",
			metadata:  `{"type":"codex.response.metadata","headers":{"x-model-etag":"row-ws"}}`,
			wantModel: "row-ws",
		},
		{
			name:        "catalog scope wins",
			metadata:    `{"type":"codex.response.metadata","headers":{"x-model-etag":"row-ws","x-models-etag":"catalog-ws"}}`,
			wantCatalog: "catalog-ws",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				conn, err := websocket.Accept(w, request, nil)
				if err != nil {
					t.Errorf("Accept() error = %v", err)
					return
				}
				defer conn.Close(websocket.StatusNormalClosure, "done")
				_, _, _ = conn.Read(request.Context())
				for _, event := range []string{
					testCase.metadata,
					`{"type":"response.created","response":{"id":"resp-ws-hint"}}`,
					`{"type":"response.output_item.done","item":{"id":"msg-ws-hint","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`,
					`{"type":"response.completed","response":{"id":"resp-ws-hint","output":[{"id":"msg-ws-hint","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				} {
					_ = conn.Write(request.Context(), websocket.MessageText, []byte(event))
				}
			}))
			t.Cleanup(server.Close)
			var events []ResponsesStreamEvent
			runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
				Provider:           &APIProvider{BaseURL: server.URL},
				SupportsWebsockets: true,
				StreamHandler: func(event *ResponsesStreamEvent) {
					if event != nil {
						events = append(events, *event)
					}
				},
			})
			if _, err := runner.RunWebSocket(context.Background(), &AgentRequest{Model: "gpt-test", Prompt: "hint"}); err != nil {
				t.Fatalf("RunWebSocket() error = %v", err)
			}
			catalog := eventsByKind(events, ResponsesStreamEventModelsETag)
			modelEvents := eventsByKind(events, ResponsesStreamEventModelETag)
			if testCase.wantCatalog != "" {
				if len(catalog) != 1 || catalog[0].ModelsETag != testCase.wantCatalog {
					t.Fatalf("catalog etag events = %#v", catalog)
				}
				if len(modelEvents) != 0 {
					t.Fatalf("model etag events = %#v", modelEvents)
				}
				return
			}
			if len(modelEvents) != 1 || modelEvents[0].ModelETag != testCase.wantModel {
				t.Fatalf("model etag events = %#v", modelEvents)
			}
			if len(catalog) != 0 {
				t.Fatalf("catalog etag events = %#v", catalog)
			}
		})
	}
}

// TestResponsesModelETagHintRefreshesWithRequestedSlugLikeRust pins that a
// per-model hint reaches the models manager with the slug the step requested.
func TestResponsesModelETagHintRefreshesWithRequestedSlugLikeRust(t *testing.T) {
	manager := &recordingModelsETagManager{StaticModelsManager: NewBundledModelsManager(), calls: make(chan ModelsETagHint, 4)}
	server := modelsHintTestServer(t, map[string]string{"x-model-etag": "row-9"})
	runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider:      &APIProvider{BaseURL: server.URL},
		Stream:        true,
		ModelsManager: manager,
	})
	if _, err := runner.Run(context.Background(), &AgentRequest{Prompt: "hello", Model: "gpt-requested"}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	select {
	case hint := <-manager.calls:
		if hint.ModelSlug != "gpt-requested" || hint.ModelETag != "row-9" || hint.Catalog != "" {
			t.Fatalf("refresh hint = %#v", hint)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the per-model ETag did not refresh the catalog")
	}
}

// TestRemoteModelsModelETagHintRefreshesOnlyOnRowMismatchLikeRust mirrors Rust
// #69310: a per-model hint compares only against the exact provider row, never
// renews the cache TTL, and ignores slugs the provider never served.
func TestRemoteModelsModelETagHintRefreshesOnlyOnRowMismatchLikeRust(t *testing.T) {
	recorder := &etagHintRecorder{}
	previous := metrics.InstallGlobal(recorder)
	t.Cleanup(func() { metrics.InstallGlobal(previous) })

	endpoint := &recordingModelsEndpoint{responses: []*ModelsEndpointResponse{
		{Models: []ModelInfo{{Slug: "remote-1", DisplayName: "Remote 1", ModelETag: "row-1"}}, ETag: "catalog-1"},
		{Models: []ModelInfo{{Slug: "remote-1", DisplayName: "Remote 2", ModelETag: "row-2"}}, ETag: "catalog-2"},
	}}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		ModelCatalog: &ModelsResponse{Models: []ModelInfo{{Slug: "bundled", DisplayName: "Bundled"}}},
		Endpoint:     endpoint,
		Identity:     "identity-1",
	})
	manager.ListModels(RefreshOnline)
	if endpoint.calls != 1 {
		t.Fatalf("calls after initial fetch = %d", endpoint.calls)
	}

	manager.RefreshIfNewETag(ModelETagHintFor("remote-1", "row-1"))
	if endpoint.calls != 1 {
		t.Fatalf("matching row hint refetched: calls = %d", endpoint.calls)
	}
	manager.RefreshIfNewETag(ModelETagHintFor("bundled", "row-x"))
	if endpoint.calls != 1 {
		t.Fatalf("non-provider slug refetched: calls = %d", endpoint.calls)
	}
	manager.RefreshIfNewETag(ModelETagHintFor("remote-1", "row-2"))
	if endpoint.calls != 2 {
		t.Fatalf("mismatched row hint did not refetch: calls = %d", endpoint.calls)
	}
	if got := manager.GetModelInfo("remote-1", nil).DisplayName; got != "Remote 2" {
		t.Fatalf("model after refresh = %q", got)
	}

	// The catalog ETag moved with the refresh, but a per-model hint can never
	// renew the cache TTL, and its comparisons are not counted as catalog hints.
	manager.RefreshIfNewETag(ModelETagHintFor("remote-1", "row-2"))
	if endpoint.calls != 2 {
		t.Fatalf("matching row hint after refresh refetched: calls = %d", endpoint.calls)
	}
	if len(recorder.counters) != 0 {
		t.Fatalf("per-model hints counted catalog metrics: %#v", recorder.counters)
	}

	// A cached row without an ETag is not a baseline: the hint refreshes.
	untaggedEndpoint := &recordingModelsEndpoint{responses: []*ModelsEndpointResponse{
		{Models: []ModelInfo{{Slug: "remote-1", DisplayName: "Remote 1"}}, ETag: "catalog-1"},
		{Models: []ModelInfo{{Slug: "remote-1", DisplayName: "Remote 2", ModelETag: "row-2"}}, ETag: "catalog-2"},
	}}
	untagged := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		ModelCatalog: &ModelsResponse{Models: []ModelInfo{{Slug: "bundled", DisplayName: "Bundled"}}},
		Endpoint:     untaggedEndpoint,
		Identity:     "identity-1",
	})
	untagged.ListModels(RefreshOnline)
	untagged.RefreshIfNewETag(ModelETagHintFor("remote-1", "row-2"))
	if untaggedEndpoint.calls != 2 {
		t.Fatalf("hint against an untagged row did not refetch: calls = %d", untaggedEndpoint.calls)
	}

	// A catalog cached for another identity has no comparable baseline.
	untagged.mu.Lock()
	untagged.identity = "identity-2"
	untagged.mu.Unlock()
	untagged.RefreshIfNewETag(ModelETagHintFor("remote-1", "row-2"))
	if untaggedEndpoint.calls != 2 {
		t.Fatalf("no-baseline row hint refetched: calls = %d", untaggedEndpoint.calls)
	}
}
