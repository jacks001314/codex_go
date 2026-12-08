package turn

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestDynamicToolOutputSchemaReachesCodeModeLikeRust pins Rust #66371: a dynamic
// function tool's optional outputSchema types the Code Mode structuredContent
// result, an omitted schema leaves the output type unset, and both protocol
// shapes carry the field.
func TestDynamicToolOutputSchemaReachesCodeModeLikeRust(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items": map[string]any{"$ref": "#/$defs/item"},
		},
		"$defs": map[string]any{
			"item": map[string]any{"type": "string"},
		},
	}
	function := &DynamicToolFunctionSpec{
		Name:         "lookup",
		Description:  "Demo dynamic tool",
		InputSchema:  map[string]any{"type": "object", "properties": map[string]any{}},
		OutputSchema: schema,
	}
	_, spec, err := newDynamicToolExecutor(&DynamicToolRegistryOptions{}, nil, function)
	if err != nil {
		t.Fatalf("newDynamicToolExecutor() error = %v", err)
	}
	if spec.OutputSchema == nil || spec.OutputSchema["type"] != "object" {
		t.Fatalf("spec.OutputSchema = %#v, want the declared object schema", spec.OutputSchema)
	}
	if defs, ok := spec.OutputSchema["$defs"].(map[string]any); !ok || defs["item"] == nil {
		t.Fatalf("spec.OutputSchema = %#v, want the local $defs preserved", spec.OutputSchema)
	}

	_, bare, err := newDynamicToolExecutor(&DynamicToolRegistryOptions{}, nil, &DynamicToolFunctionSpec{
		Name:        "bare",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	})
	if err != nil {
		t.Fatalf("newDynamicToolExecutor(bare) error = %v", err)
	}
	if bare.OutputSchema != nil {
		t.Fatalf("bare spec.OutputSchema = %#v, want nil", bare.OutputSchema)
	}

	payload, err := json.Marshal(&DynamicToolSpec{Type: "function", Function: function})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(payload), `"outputSchema"`) {
		t.Fatalf("function payload = %s, want outputSchema", payload)
	}
	namespaced, err := json.Marshal(&DynamicToolSpec{
		Type:      "namespace",
		Namespace: &DynamicToolNamespaceSpec{Name: "demo", Tools: []DynamicToolFunctionSpec{*function}},
	})
	if err != nil {
		t.Fatalf("Marshal(namespace) error = %v", err)
	}
	if !strings.Contains(string(namespaced), `"outputSchema"`) {
		t.Fatalf("namespace payload = %s, want outputSchema on the nested tool", namespaced)
	}
	// The namespace tool's own marshaler has a pointer receiver, so a standalone
	// value marshals through it rather than through the embedded struct.
	toolPayload, err := json.Marshal(NewDynamicToolNamespaceTool(function))
	if err != nil {
		t.Fatalf("Marshal(NewDynamicToolNamespaceTool) error = %v", err)
	}
	if !strings.Contains(string(toolPayload), `"outputSchema"`) {
		t.Fatalf("namespace tool payload = %s, want outputSchema", toolPayload)
	}
}

// TestDynamicToolOutputSchemaDropsNonObjectLikeRust keeps a non-object result
// schema from failing registration: Rust accepts any JsonValue and only reads
// `properties`, so the object-typed Code Mode view simply stays unset.
func TestDynamicToolOutputSchemaDropsNonObjectLikeRust(t *testing.T) {
	if got := dynamicToolOutputSchema("not a schema"); got != nil {
		t.Fatalf("dynamicToolOutputSchema(string) = %#v, want nil", got)
	}
	if got := dynamicToolOutputSchema(nil); got != nil {
		t.Fatalf("dynamicToolOutputSchema(nil) = %#v, want nil", got)
	}
}
