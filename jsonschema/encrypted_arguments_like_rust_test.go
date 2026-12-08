package jsonschema

import (
	"errors"
	"strconv"
	"testing"
)

// TestHasEncryptedArgumentsFollowsPropertiesAndItemsLikeRust mirrors Rust
// has_encrypted_arguments: only properties and items are followed, because
// those are the shapes Responses uses to select values for encryption.
func TestHasEncryptedArgumentsFollowsPropertiesAndItemsLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		schema map[string]any
		want   bool
	}{
		{"root marker", map[string]any{"encrypted": true}, true},
		{"items marker", map[string]any{"type": "array", "items": map[string]any{"encrypted": true}}, true},
		{"property marker", map[string]any{"properties": map[string]any{"text": map[string]any{"encrypted": true}}}, true},
		{"nested property marker", map[string]any{"properties": map[string]any{"outer": map[string]any{"properties": map[string]any{"inner": map[string]any{"encrypted": true}}}}}, true},
		{"explicit false", map[string]any{"properties": map[string]any{"text": map[string]any{"encrypted": false}}}, false},
		{"composition is not followed", map[string]any{"anyOf": []any{map[string]any{"encrypted": true}}}, false},
		{"definitions are not followed", map[string]any{"type": "object", "$defs": map[string]any{"x": map[string]any{"encrypted": true}}}, false},
		{"plain schema", map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}, false},
	}
	for _, testCase := range cases {
		if got := HasEncryptedArguments(testCase.schema); got != testCase.want {
			t.Fatalf("%s: HasEncryptedArguments = %t, want %t", testCase.name, got, testCase.want)
		}
	}
}

// TestNormalizeWithBudgetCheckedRejectsDroppedEncryptionMarkerLikeRust mirrors
// Rust parse_large_tool_input_schema_compacts_descriptions_only_on_default_path:
// compaction drops the definition, so the property loses the marker that told
// Responses to encrypt it.
func TestNormalizeWithBudgetCheckedRejectsDroppedEncryptionMarkerLikeRust(t *testing.T) {
	build := func(encrypted bool) map[string]any {
		metadata := map[string]any{"$ref": "#/$defs/metadata"}
		if encrypted {
			metadata["encrypted"] = true
		}
		return map[string]any{
			"type":        "object",
			"description": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			"properties":  map[string]any{"metadata": metadata},
			"$defs": map[string]any{
				"metadata": map[string]any{
					"type":        "object",
					"description": "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
					"properties":  map[string]any{"value": map[string]any{"type": "string"}},
				},
			},
		}
	}
	if _, _, err := NormalizeWithBudgetChecked(build(true), 100); !errors.Is(err, ErrDiscardedEncryptionMarkers) {
		t.Fatalf("normalize of encrypted schema err = %v, want %v", err, ErrDiscardedEncryptionMarkers)
	}
	if _, _, err := NormalizeWithBudgetChecked(build(false), 100); err != nil {
		t.Fatalf("normalize of unencrypted schema err = %v, want nil", err)
	}
}

// TestNormalizeWithBudgetCheckedRejectsOversizedEncryptedSchemaLikeRust covers
// Rust's rejection of an encrypted declaration that normalization cannot shrink
// below the applicable size limit.
func TestNormalizeWithBudgetCheckedRejectsOversizedEncryptedSchemaLikeRust(t *testing.T) {
	enum := make([]any, 0, 4_000)
	for index := 0; index < 4_000; index++ {
		enum = append(enum, "value-"+strconv.Itoa(index))
	}
	build := func(encrypted bool) map[string]any {
		parameter := map[string]any{"type": "string", "enum": enum}
		if encrypted {
			parameter["encrypted"] = true
		}
		return map[string]any{"type": "object", "properties": map[string]any{"choice": parameter}}
	}
	_, _, err := NormalizeWithBudgetChecked(build(true), DefaultCompactToolSchemaBytes)
	if !errors.Is(err, ErrEncryptedSchemaTooLarge) {
		t.Fatalf("normalize of oversized encrypted schema err = %v, want %v", err, ErrEncryptedSchemaTooLarge)
	}
	normalized, _, err := NormalizeWithBudgetChecked(build(false), DefaultCompactToolSchemaBytes)
	if err != nil {
		t.Fatalf("normalize of oversized unencrypted schema err = %v, want nil", err)
	}
	if _, ok := normalized["properties"]; !ok {
		t.Fatalf("unencrypted schema lost its properties: %#v", normalized)
	}
}

// TestSanitizeKeepsEncryptionMarkerWhenDroppingUnsupportedNodeLikeRust mirrors
// Rust sanitize_json_schema's retain: the unsupported descriptor is dropped but
// the marker that drives encryption survives.
func TestSanitizeKeepsEncryptionMarkerWhenDroppingUnsupportedNodeLikeRust(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"encrypted": true, "pattern": "^a+$"},
			"note": map[string]any{"pattern": "^b+$"},
		},
	}
	normalized := Normalize(schema)
	properties, _ := normalized["properties"].(map[string]any)
	text, _ := properties["text"].(map[string]any)
	if encrypted, ok := text["encrypted"].(bool); !ok || !encrypted {
		t.Fatalf("encrypted argument lost its marker: %#v", text)
	}
	note, _ := properties["note"].(map[string]any)
	if len(note) != 0 {
		t.Fatalf("unencrypted unsupported node = %#v, want empty", note)
	}
}
