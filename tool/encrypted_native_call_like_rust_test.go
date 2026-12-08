package tool

import (
	"context"
	"encoding/json"
	"testing"
)

type encryptedSchemaExecutor struct {
	spec   Spec
	schema map[string]any
}

func (e encryptedSchemaExecutor) Spec() Spec { return e.spec }

func (e encryptedSchemaExecutor) Execute(context.Context, *Invocation) (*Output, error) {
	return &Output{}, nil
}

func (e encryptedSchemaExecutor) EncryptedInputSchema() (map[string]any, bool) {
	return e.schema, true
}

// TestRouterRetainsNativeCallForEncryptedMCPToolsLikeRust mirrors Rust #66308:
// retain_native_call also covers an MCP tool whose declaration asks Responses to
// encrypt its arguments, because the plaintext only exists on the call.
func TestRouterRetainsNativeCallForEncryptedMCPToolsLikeRust(t *testing.T) {
	registry := NewRegistry()
	encryptedName := NamespacedName("mcp__encrypted", "lookup")
	if err := registry.Register(encryptedSchemaExecutor{
		spec: Spec{Name: encryptedName, ThirdParty: true},
		schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string", "encrypted": true}},
		},
	}); err != nil {
		t.Fatalf("register encrypted tool: %v", err)
	}
	plainName := NamespacedName("mcp__plain", "lookup")
	if err := registry.Register(encryptedSchemaExecutor{
		spec:   Spec{Name: plainName, ThirdParty: true},
		schema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
	}); err != nil {
		t.Fatalf("register plaintext tool: %v", err)
	}
	if !registry.EncryptedMCPArguments(encryptedName) {
		t.Fatal("encrypted MCP tool was not detected")
	}
	if registry.EncryptedMCPArguments(plainName) {
		t.Fatal("plaintext MCP tool was reported as encrypted")
	}

	router := NewRouter(registry)
	raw := json.RawMessage(`{"type":"function_call","call_id":"call-1","namespace":"mcp__encrypted","name":"lookup","arguments":"{}"}`)
	invocation, ok, err := router.BuildToolCall(ResponseItem{
		Type: "function_call", Namespace: "mcp__encrypted", Name: "lookup",
		CallID: "call-1", Arguments: "{}", Raw: raw,
	})
	if err != nil || !ok {
		t.Fatalf("BuildToolCall(encrypted) ok=%v err=%v", ok, err)
	}
	if string(invocation.NativeCall) != string(raw) {
		t.Fatalf("retained native call = %s, want the original item", invocation.NativeCall)
	}

	invocation, ok, err = router.BuildToolCall(ResponseItem{
		Type: "function_call", Namespace: "mcp__plain", Name: "lookup",
		CallID: "call-2", Arguments: "{}", Raw: raw,
	})
	if err != nil || !ok {
		t.Fatalf("BuildToolCall(plaintext) ok=%v err=%v", ok, err)
	}
	if len(invocation.NativeCall) != 0 {
		t.Fatalf("plaintext tool retained a native call: %s", invocation.NativeCall)
	}
}
