package codemode

import (
	"strings"
	"testing"

	"codex_go/jsonschema"
)

// mcpSchemaCompositionDeclarationFixture is the MCP tools/list input schema from
// Rust's code_mode_catalog_messages scenario (#65597): a composed union with a
// sibling `required`, a nullable union constrained by an allOf without an
// explicit type, and one constrained by an allOf that declares its own type.
func mcpSchemaCompositionDeclarationFixture() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"timezone": map[string]any{
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
				"required":   []any{"name"},
				"anyOf":      []any{map[string]any{"type": "string"}, map[string]any{"type": "object"}},
			},
			"filter": map[string]any{
				"anyOf": []any{map[string]any{"type": "null"}, map[string]any{"type": "object"}},
				"allOf": []any{map[string]any{"properties": map[string]any{"name": map[string]any{"type": "string"}}}},
			},
			"objectFilter": map[string]any{
				"anyOf": []any{map[string]any{"type": "null"}, map[string]any{"type": "object"}},
				"allOf": []any{map[string]any{
					"type":       "object",
					"properties": map[string]any{"name": map[string]any{"type": "string"}},
				}},
			},
		},
		"additionalProperties": false,
	}
}

// TestMCPInputSchemaDeclarationMatchesRustSnapshots pins both rendering modes to
// the declarations Rust records for the same MCP schema
// (core/tests/suite/snapshots/*mcp_input_schema_*).
func TestMCPInputSchemaDeclarationMatchesRustSnapshots(t *testing.T) {
	schema, inferredTypes := jsonschema.NormalizeWithBudgetAndInferredTypes(mcpSchemaCompositionDeclarationFixture(), 0)
	definition := ToolDefinition{
		Name:                     "mcp__codex_apps__calendar_timezone_option_99",
		Kind:                     ToolKindFunction,
		InputSchema:              schema,
		InputSchemaInferredTypes: inferredTypes,
	}
	legacy := declarationLineForTest(t, RenderSample(definition))
	want := "declare const tools: { mcp__codex_apps__calendar_timezone_option_99(args: " +
		"{ filter?: null | { [key: string]: unknown; }; " +
		"objectFilter?: null | { [key: string]: unknown; }; " +
		"timezone?: string | { [key: string]: unknown; }; }): Promise<unknown>; };"
	if legacy != want {
		t.Fatalf("legacy declaration = %q, want %q", legacy, want)
	}

	definition.Composition = SchemaCompositionIntersectSiblings
	composed := declarationLineForTest(t, RenderSample(definition))
	want = "declare const tools: { mcp__codex_apps__calendar_timezone_option_99(args: " +
		"{ filter?: null | ({ [key: string]: unknown } | object & { [Symbol.iterator]?: never }) & { name?: string; }; " +
		"objectFilter?: null & { name?: string; } | ({ [key: string]: unknown } | object & { [Symbol.iterator]?: never }) & { name?: string; }; " +
		"timezone?: string | { name: string; }; }): Promise<unknown>; };"
	if composed != want {
		t.Fatalf("composed declaration = %q, want %q", composed, want)
	}
}

func declarationLineForTest(t *testing.T, rendered string) string {
	t.Helper()
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "declare const tools:") {
			return line
		}
	}
	t.Fatalf("rendered sample has no declaration:\n%s", rendered)
	return ""
}

// TestComposedSignatureOmitsInferredTypesLikeRust checks that the types the
// schema policy inferred for Responses compatibility are dropped from a composed
// signature, that dropping them restores the nullable branch, and that rendering
// never mutates the tool schema.
func TestComposedSignatureOmitsInferredTypesLikeRust(t *testing.T) {
	schema, inferredTypes := jsonschema.NormalizeWithBudgetAndInferredTypes(mcpSchemaCompositionDeclarationFixture(), 0)
	if len(inferredTypes) != 1 || inferredTypes[0] != "/properties/filter/allOf/0" {
		t.Fatalf("inferred types = %#v", inferredTypes)
	}
	definition := ToolDefinition{
		Name:                     "tool",
		Kind:                     ToolKindFunction,
		InputSchema:              schema,
		InputSchemaInferredTypes: inferredTypes,
		Composition:              SchemaCompositionIntersectSiblings,
	}
	composed := declarationLineForTest(t, RenderSample(definition))
	if !strings.Contains(composed, "filter?: null | ({ [key: string]: unknown }") {
		t.Fatalf("composed declaration = %q", composed)
	}

	// Keeping the inferred `type: object` narrows the nullable branch, which is
	// exactly the constraint loss Rust #65597 fixes.
	definition.InputSchemaInferredTypes = nil
	narrowed := declarationLineForTest(t, RenderSample(definition))
	if !strings.Contains(narrowed, "filter?: null & { name?: string; } |") {
		t.Fatalf("declaration without omitted types = %q", narrowed)
	}

	filter, _ := schema["properties"].(map[string]any)["filter"].(map[string]any)
	branch, _ := filter["allOf"].([]any)[0].(map[string]any)
	if branch["type"] != "object" {
		t.Fatalf("rendering mutated the input schema: %#v", branch)
	}
}
