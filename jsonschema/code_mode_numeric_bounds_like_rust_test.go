package jsonschema

import (
	"reflect"
	"testing"
)

// TestNormalizeExternalSchemaKeepsNumericBoundsForCodeModeLikeRust pins Rust
// #68753: provider bounds leave the Responses schema subset, but external tool
// normalization retains them as Code Mode-only hints.
func TestNormalizeExternalSchemaKeepsNumericBoundsForCodeModeLikeRust(t *testing.T) {
	input := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"age": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "integer", "minimum": 0, "maximum": 150},
					map[string]any{"type": "null"},
				},
			},
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			"ratio": map[string]any{"minimum": 0.5},
		},
	}

	normalized, inferred, hints := NormalizeWithBudgetAndCodeModeHints(input, 0)
	properties := normalized["properties"].(map[string]any)
	ageBranch := properties["age"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	if _, exists := ageBranch["minimum"]; exists {
		t.Fatalf("normalized Responses schema kept minimum: %#v", ageBranch)
	}
	if _, exists := ageBranch["maximum"]; exists {
		t.Fatalf("normalized Responses schema kept maximum: %#v", ageBranch)
	}
	if ratio := properties["ratio"].(map[string]any); ratio["type"] != "number" {
		t.Fatalf("ratio type = %#v, want inferred number", ratio["type"])
	}
	wantInferred := []string{"/properties/ratio"}
	if !reflect.DeepEqual(inferred, wantInferred) {
		t.Fatalf("inferred = %#v, want %#v", inferred, wantInferred)
	}
	wantHints := []CodeModeSchemaHint{
		{Path: "/properties/age/anyOf/0", Minimum: "0", Maximum: "150"},
		{Path: "/properties/limit", Minimum: "1", Maximum: "100"},
		{Path: "/properties/ratio", InferredType: true, Minimum: "0.5"},
	}
	if !reflect.DeepEqual(hints, wantHints) {
		t.Fatalf("hints = %#v, want %#v", hints, wantHints)
	}
}

func TestCheckedExternalNormalizationKeepsNumericBoundsLikeRust(t *testing.T) {
	input := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
		},
	}
	normalized, inferred, hints, err := NormalizeWithBudgetCheckedAndCodeModeHints(input, 0)
	if err != nil {
		t.Fatalf("NormalizeWithBudgetCheckedAndCodeModeHints() error = %v", err)
	}
	if len(inferred) != 0 {
		t.Fatalf("inferred = %#v, want none", inferred)
	}
	if want := []CodeModeSchemaHint{{Path: "/properties/limit", Minimum: "1", Maximum: "100"}}; !reflect.DeepEqual(hints, want) {
		t.Fatalf("hints = %#v, want %#v", hints, want)
	}
	if _, exists := normalized["properties"].(map[string]any)["limit"].(map[string]any)["minimum"]; exists {
		t.Fatal("checked external normalization retained minimum in the Responses schema")
	}
}

func TestCompositionSiblingWithoutTypeDoesNotEmitLocalHintLikeRust(t *testing.T) {
	input := map[string]any{
		"anyOf": []any{
			map[string]any{"type": "number", "minimum": 1, "maximum": 5},
		},
		"minimum": 0,
	}
	_, _, hints := NormalizeWithBudgetAndCodeModeHints(input, 0)
	want := []CodeModeSchemaHint{{Path: "/anyOf/0", Minimum: "1", Maximum: "5"}}
	if !reflect.DeepEqual(hints, want) {
		t.Fatalf("hints = %#v, want %#v", hints, want)
	}
}
