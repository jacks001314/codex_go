package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Rust #65254 (rmcp-client `Elicitation::take_traceparent`): a callback's
// transport tracing fields are stripped before the metadata reaches approval
// handling or a user prompt, and the parent is kept separately for verification.
func TestMCPElicitationTakesTraceparentLikeRust(t *testing.T) {
	ctx := context.Background()
	var seen *MCPElicitationRequest
	handler := MCPElicitationHandlerFunc(func(_ context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error) {
		seen = request
		return &MCPElicitationResponse{Action: MCPElicitationActionAccept, Content: map[string]any{}}, nil
	})

	const traceparent = "00-00000000000000000000000000000001-0000000000000002-01"
	params := json.RawMessage(`{"mode":"form","message":"Approve?","requestedSchema":{"type":"object"},` +
		`"_meta":{"traceparent":"` + traceparent + `","tracestate":"vendor=callback","connector":"keep-me"}}`)
	if _, rpcErr := mcpClientRequestResult(ctx, "docs", handler, "openai/elicitation/create", json.RawMessage(`1`), params); rpcErr != nil {
		t.Fatalf("elicitation error = %+v", rpcErr)
	}
	if seen == nil {
		t.Fatal("handler did not see the elicitation")
	}
	if seen.Traceparent != traceparent {
		t.Fatalf("traceparent = %q, want the callback parent", seen.Traceparent)
	}
	meta, ok := seen.Meta.(map[string]any)
	if !ok {
		t.Fatalf("meta = %#v", seen.Meta)
	}
	if _, found := meta["traceparent"]; found {
		t.Fatalf("traceparent reached the approval metadata: %#v", meta)
	}
	if _, found := meta["tracestate"]; found {
		t.Fatalf("tracestate reached the approval metadata: %#v", meta)
	}
	if meta["connector"] != "keep-me" {
		t.Fatalf("unrelated metadata was dropped: %#v", meta)
	}
	// The parent stays out of the payload the client answers with.
	encoded, err := json.Marshal(seen)
	if err != nil {
		t.Fatalf("marshal = %v", err)
	}
	if strings.Contains(string(encoded), traceparent) || strings.Contains(string(encoded), "vendor=callback") {
		t.Fatalf("trace fields leaked into the serialized request: %s", encoded)
	}
}

// Non-object metadata carries no transport fields, and the handler still runs.
func TestMCPElicitationIgnoresNonObjectMetaLikeRust(t *testing.T) {
	ctx := context.Background()
	var seen *MCPElicitationRequest
	handler := MCPElicitationHandlerFunc(func(_ context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error) {
		seen = request
		return &MCPElicitationResponse{Action: MCPElicitationActionAccept, Content: map[string]any{}}, nil
	})
	params := json.RawMessage(`{"mode":"form","message":"Approve?","requestedSchema":{"type":"object"},"_meta":"not-an-object"}`)
	if _, rpcErr := mcpClientRequestResult(ctx, "docs", handler, "openai/elicitation/create", json.RawMessage(`2`), params); rpcErr != nil {
		t.Fatalf("elicitation error = %+v", rpcErr)
	}
	if seen == nil || seen.Traceparent != "" || seen.Meta != "not-an-object" {
		t.Fatalf("request = %#v", seen)
	}
}
