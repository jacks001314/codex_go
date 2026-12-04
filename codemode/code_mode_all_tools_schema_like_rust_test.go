package codemode

import (
	"strings"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

// signupProbeSpec is Rust's `code_mode_catalog_formats_render_the_same_composed_arguments`
// spec (#65597/#64939): a composable object with an anyOf sibling.
func signupProbeSpec() tool.Spec {
	return tool.Spec{
		Name:        tool.PlainName("signup"),
		Description: "Sign up.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
			"required": []any{"name"},
			"anyOf": []any{
				map[string]any{"properties": map[string]any{"email": map[string]any{"type": "string"}}, "required": []any{"email"}},
				map[string]any{"properties": map[string]any{"phone": map[string]any{"type": "string"}}, "required": []any{"phone"}},
			},
		},
	}
}

// TestCodeModeCatalogFormatsRenderTheSameSignatureLikeRust pins Rust #64939's
// two ALL_TOOLS entry shapes: the legacy format embeds the declaration in the
// description, while the structured format leaves the description untouched and
// exposes the same declaration as a separate signature.
func TestCodeModeCatalogFormatsRenderTheSameSignatureLikeRust(t *testing.T) {
	spec := signupProbeSpec()
	for _, composition := range []bool{false, true} {
		spec.CodeModeSchemaComposition = composition
		legacy := CollectDefinitionsWithFormat([]tool.Spec{spec}, ToolCatalogFormatLegacy)
		structured := CollectDefinitionsWithFormat([]tool.Spec{spec}, ToolCatalogFormatStructured)
		if len(legacy) != 1 || len(structured) != 1 {
			t.Fatalf("definitions = %d legacy, %d structured", len(legacy), len(structured))
		}
		if structured[0].Signature == "" {
			t.Fatalf("structured signature is empty")
		}
		if structured[0].Description != "Sign up." {
			t.Fatalf("structured description = %q, want the untouched description", structured[0].Description)
		}
		want := snippetDeclaration(structured[0].Signature)
		if legacy[0].Description != "Sign up.\n\n"+want {
			t.Fatalf("legacy description = %q, want %q", legacy[0].Description, "Sign up.\n\n"+want)
		}
	}
}

// snippetDeclaration renders the declaration block a legacy description embeds.
func snippetDeclaration(signature string) string {
	return "exec tool declaration:\n```ts\ndeclare const tools: { " + signature + " };\n```"
}

// TestCodeModeCatalogFormatBundledDescriptionLikeRust pins the two catalog text
// variants in the bundled `exec` description: only the structured format
// documents the `signature` field and the shorter nested-tool explanation.
func TestCodeModeCatalogFormatBundledDescriptionLikeRust(t *testing.T) {
	render := func(format ToolCatalogFormat) string {
		return BuildExecToolDescriptionWithCatalogFormat(
			[]ToolDefinition{{Name: "signup", Description: "Sign up.", InputSchema: signupProbeSpec().InputSchema}},
			nil,
			nil,
			true,
			false,
			nil,
			10000,
			false,
			false,
			format,
		)
	}
	legacy := render(ToolCatalogFormatLegacy)
	structured := render(ToolCatalogFormatStructured)
	if !strings.Contains(legacy, legacyNestedToolTypes) || !strings.Contains(legacy, legacyAllTools) {
		t.Fatalf("legacy description is missing the legacy catalog text:\n%s", legacy)
	}
	if strings.Contains(legacy, signatureAllTools) {
		t.Fatalf("legacy description carries the structured catalog text:\n%s", legacy)
	}
	if !strings.Contains(structured, signatureNestedToolTypes) || !strings.Contains(structured, signatureAllTools) {
		t.Fatalf("structured description is missing the structured catalog text:\n%s", structured)
	}
	// The structured catalog only rewords the metadata note; the tool section is
	// rendered identically in both formats.
	if !strings.Contains(structured, snippetDeclaration(RenderSignature(ToolDefinition{Name: "signup", InputSchema: signupProbeSpec().InputSchema}))) {
		t.Fatalf("structured description lost the nested tool declaration:\n%s", structured)
	}
}

// TestCodeModeCatalogFormatCustomDescriptionLikeRust pins
// description_override_tests.rs#catalog_format_refreshes_custom_exec_descriptions:
// a catalog-provided exec template keeps its own text, and the structured format
// appends the ALL_TOOLS shape note as a separate section.
func TestCodeModeCatalogFormatCustomDescriptionLikeRust(t *testing.T) {
	template := "Run JavaScript {{ image_helper }}"
	messages := &model.CodeModeToolMessages{Exec: &model.CodeModeToolMessage{Description: &template}}
	render := func(format ToolCatalogFormat) string {
		return BuildExecToolDescriptionWithCatalogFormat(nil, nil, nil, true, false, messages, 10000, false, false, format)
	}
	legacy := render(ToolCatalogFormatLegacy)
	structured := render(ToolCatalogFormatStructured)
	if strings.Contains(legacy, signatureAllTools) {
		t.Fatalf("legacy custom description carries the structured note:\n%s", legacy)
	}
	if !strings.HasPrefix(structured, "Run JavaScript "+tool.CodeModeLegacyImageHelperDescription+"\n\n") {
		t.Fatalf("structured custom description = %q", structured)
	}
	if !strings.Contains(structured, signatureAllTools) {
		t.Fatalf("structured custom description is missing the catalog note:\n%s", structured)
	}
	// The override keeps the bundled deferred-tool guidance after the note.
	if !strings.Contains(structured, deferredNestedToolsGuidance) {
		t.Fatalf("structured custom description lost the deferred-tool guidance:\n%s", structured)
	}
}
