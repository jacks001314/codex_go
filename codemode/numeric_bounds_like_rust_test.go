package codemode

import (
	"strings"
	"testing"

	"codex_go/jsonschema"
	"codex_go/tool"
)

// TestInputSignatureShowsNumericBoundsLikeRust pins Rust #68753: numeric input
// bounds render as TypeScript comments, including through composition, while
// output types keep the pre-#68753 rendering.
func TestInputSignatureShowsNumericBoundsLikeRust(t *testing.T) {
	definition := ToolDefinition{
		Name: "lookup",
		Kind: ToolKindFunction,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"page":  map[string]any{"type": "number", "minimum": 0},
			},
		},
		OutputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"score": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
			},
		},
	}
	signature := RenderSignature(definition)
	if !strings.Contains(signature, "limit?: number /* minimum: 1, maximum: 100 */;") {
		t.Fatalf("signature is missing bounded limit: %s", signature)
	}
	if !strings.Contains(signature, "page?: number /* minimum: 0 */;") {
		t.Fatalf("signature is missing bounded page: %s", signature)
	}
	if strings.Contains(signature, "score?: number /*") {
		t.Fatalf("output signature unexpectedly shows numeric bounds: %s", signature)
	}
}

// TestCodeModeHintsRestoreBoundsWithoutMutatingResponsesSchemaLikeRust checks
// the external-tool path: subsetFilter removes minimum/maximum for Responses,
// the hints restore them for Code Mode, and the registered schema stays clean.
func TestCodeModeHintsRestoreBoundsWithoutMutatingResponsesSchemaLikeRust(t *testing.T) {
	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"count": map[string]any{"type": "integer", "minimum": 2, "maximum": 8},
		},
	}
	normalized, _, hints := jsonschema.NormalizeWithBudgetAndCodeModeHints(raw, 0)
	spec := tool.Spec{
		Name:                tool.PlainName("lookup"),
		Description:         "Look up values.",
		InputSchema:         normalized,
		CodeModeSchemaHints: hints,
	}
	signature := RenderSignatureForSpec(spec)
	if !strings.Contains(signature, "count?: number /* minimum: 2, maximum: 8 */;") {
		t.Fatalf("signature is missing restored bounds: %s", signature)
	}
	if _, exists := normalized["properties"].(map[string]any)["count"].(map[string]any)["minimum"]; exists {
		t.Fatalf("rendering mutated the Responses schema: %#v", normalized)
	}
}

func TestAnnotatedNumberDoesNotDuplicatePlainCompositionBaseLikeRust(t *testing.T) {
	got := RenderJSONSchemaToTypeScriptWithOptions(
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{
					"type":    "integer",
					"minimum": 1,
					"allOf":   []any{map[string]any{"type": "number", "maximum": 10}},
				},
			},
		},
		SchemaRenderOptions{Composition: SchemaCompositionIntersectSiblings, ShowNumericBounds: true},
	)
	if strings.Count(got, "number") != 2 {
		t.Fatalf("rendered type = %q, want one annotated base and one constraint", got)
	}
	if !strings.Contains(got, "number /* minimum: 1 */") || !strings.Contains(got, "number /* maximum: 10 */") {
		t.Fatalf("rendered type = %q", got)
	}
}

func TestLegacyCompositionKeepsInferredTypesWhenRestoringBoundsLikeRust(t *testing.T) {
	raw := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"profile": map[string]any{
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			},
			"ratio": map[string]any{"minimum": 0.5},
		},
	}
	normalized, inferred, hints := jsonschema.NormalizeWithBudgetAndCodeModeHints(raw, 0)
	if len(inferred) != 2 || len(hints) != 2 {
		t.Fatalf("inferred = %#v, hints = %#v", inferred, hints)
	}
	signature := RenderSignatureForSpec(tool.Spec{
		Name:                     tool.PlainName("lookup"),
		InputSchema:              normalized,
		InputSchemaInferredTypes: inferred,
		CodeModeSchemaHints:      hints,
	})
	if !strings.Contains(signature, "profile?: { name?: string; };") {
		t.Fatalf("legacy composition dropped the inferred object type: %s", signature)
	}
	if !strings.Contains(signature, "ratio?: number /* minimum: 0.5 */;") {
		t.Fatalf("legacy composition did not restore bounds: %s", signature)
	}
}
