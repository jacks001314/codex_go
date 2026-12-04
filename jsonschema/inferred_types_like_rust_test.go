package jsonschema

import (
	"reflect"
	"testing"
)

// TestNormalizeWithBudgetAndInferredTypesReportsInferredPathsLikeRust pins Rust
// #65597: the policy reports the JSON pointers whose `type` it inferred, so Code
// Mode can omit them from a composed signature.
func TestNormalizeWithBudgetAndInferredTypesReportsInferredPathsLikeRust(t *testing.T) {
	input := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"explicit": map[string]any{"type": "string"},
			"inferred": map[string]any{"properties": map[string]any{"name": map[string]any{"type": "string"}}},
			"items":    map[string]any{"items": map[string]any{"properties": map[string]any{"id": map[string]any{}}}},
		},
		"anyOf": []any{map[string]any{"required": []any{"name"}}},
	}
	schema, inferred := NormalizeWithBudgetAndInferredTypes(input, 0)
	want := []string{"/anyOf/0", "/properties/inferred", "/properties/items", "/properties/items/items"}
	if !reflect.DeepEqual(inferred, want) {
		t.Fatalf("inferred = %#v, want %#v", inferred, want)
	}
	for _, pointer := range inferred {
		node, ok := schemaPointer(schema, pointer)
		if !ok {
			t.Fatalf("pointer %q does not resolve in the normalized schema", pointer)
		}
		if object, ok := node.(map[string]any); !ok || object["type"] == nil {
			t.Fatalf("pointer %q node = %#v, want an inferred type", pointer, node)
		}
	}
	if _, exists := schema["properties"].(map[string]any)["explicit"].(map[string]any); !exists {
		t.Fatalf("explicit property was dropped: %#v", schema)
	}
	// The plain normalization returns the same schema without the pointers.
	if plain := NormalizeWithBudget(input, 0); !reflect.DeepEqual(plain, schema) {
		t.Fatalf("NormalizeWithBudget = %#v, want %#v", plain, schema)
	}
}
