package appserver

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestLegacyDynamicToolOutputSchemaSurvivesNormalizationLikeRust pins Rust
// #66371's legacy passthrough: normalizing the pre-canonical dynamic tool shape
// keeps the declared outputSchema instead of dropping it.
func TestLegacyDynamicToolOutputSchemaSurvivesNormalizationLikeRust(t *testing.T) {
	raw := []json.RawMessage{json.RawMessage(`{
		"namespace": "legacy_app",
		"name": "legacy_tool",
		"description": "Legacy tool",
		"inputSchema": {"type": "object"},
		"outputSchema": {"type": "object", "properties": {"value": {"type": "string"}}},
		"exposeToContext": false
	}`)}
	tools, err := normalizeThreadStartDynamicTools(raw)
	if err != nil {
		t.Fatalf("normalizeThreadStartDynamicTools() error = %v", err)
	}
	payload, err := json.Marshal(tools)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(payload), `"outputSchema"`) {
		t.Fatalf("normalized legacy tools = %s, want the outputSchema preserved", payload)
	}

	omitted := []json.RawMessage{json.RawMessage(`{
		"namespace": "legacy_app",
		"name": "plain_tool",
		"description": "Legacy tool",
		"inputSchema": {"type": "object"},
		"exposeToContext": false
	}`)}
	plain, err := normalizeThreadStartDynamicTools(omitted)
	if err != nil {
		t.Fatalf("normalizeThreadStartDynamicTools(omitted) error = %v", err)
	}
	plainPayload, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("Marshal(omitted) error = %v", err)
	}
	if strings.Contains(string(plainPayload), `"outputSchema"`) {
		t.Fatalf("normalized tools = %s, want no outputSchema", plainPayload)
	}
}
