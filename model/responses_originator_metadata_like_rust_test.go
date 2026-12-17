package model

// Mirrors Rust #68053: both the HTTP body and the WebSocket response.create
// frame carry client_metadata.originator, even though the originator is also a
// transport header and does not depend on include_internal.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"codex_go/codexapi"
)

func TestResponsesClientMetadataCarriesOriginatorLikeRust(t *testing.T) {
	var recordedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&recordedBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		_, _ = w.Write([]byte(`{"id":"resp-originator","model":"gpt-test","output_text":"ok"}`))
	}))
	defer server.Close()

	requestMetadata := map[string]string{codexapi.ThreadIDKey: "thread-1"}
	runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider: &APIProvider{BaseURL: server.URL + "/v1"},
	})
	request := &AgentRequest{
		Prompt:         "hello",
		Model:          "gpt-test",
		ThreadID:       "thread-1",
		Originator:     "test_originator",
		ClientMetadata: requestMetadata,
	}
	if _, err := runner.Run(context.Background(), request); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	httpMetadata, ok := recordedBody["client_metadata"].(map[string]any)
	if !ok || httpMetadata[codexapi.OriginatorKey] != "test_originator" {
		t.Fatalf("HTTP client_metadata = %#v", recordedBody["client_metadata"])
	}

	apiRequest, err := runner.buildResponsesAgentRequest(request, false)
	if err != nil {
		t.Fatalf("buildResponsesAgentRequest error = %v", err)
	}
	websocket := websocketResponseCreatePayload(apiRequest, "", nil, nil)
	websocketMetadata, ok := websocket["client_metadata"].(map[string]string)
	if !ok || websocketMetadata[codexapi.OriginatorKey] != "test_originator" {
		t.Fatalf("WebSocket client_metadata = %#v", websocket["client_metadata"])
	}
	// The stamp must not leak back into the caller's metadata map.
	if _, ok := requestMetadata[codexapi.OriginatorKey]; ok {
		t.Fatalf("request metadata was mutated: %#v", requestMetadata)
	}
}

func TestResponsesClientMetadataOmitsEmptyOriginatorLikeRustHeaderHelper(t *testing.T) {
	metadata := responsesClientMetadataForRequest(&AgentRequest{ClientMetadata: map[string]string{"thread_id": "t"}})
	if _, ok := metadata[codexapi.OriginatorKey]; ok {
		t.Fatalf("empty originator was stamped: %#v", metadata)
	}
	invalid := responsesClientMetadataForRequest(&AgentRequest{Originator: "  \r\n "})
	if _, ok := invalid[codexapi.OriginatorKey]; ok {
		t.Fatalf("invalid originator was stamped: %#v", invalid)
	}
}
