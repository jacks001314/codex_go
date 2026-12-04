package turn

import (
	"context"
	"strings"
	"testing"

	"codex_go/tool"
)

// composedProbeSpec is the MCP input schema from Rust's
// code_mode_catalog_messages scenario (#65597): a nullable union whose sibling
// allOf carries the object constraints.
func composedProbeSpec() tool.Executor {
	return tool.NewExecutorFunc(tool.Spec{
		Name:        tool.NamespacedName("calendar", "probe"),
		Description: "Probe tool.",
		Exposure:    tool.ExposureCodeModeOnly,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"filter": map[string]any{
					"anyOf": []any{map[string]any{"type": "null"}, map[string]any{"type": "object"}},
					"allOf": []any{map[string]any{
						"type":       "object",
						"properties": map[string]any{"name": map[string]any{"type": "string"}},
					}},
				},
			},
		},
	}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})
}

// TestCodeModeSchemaCompositionReachesTheExecDescriptionLikeRust pins Rust
// #65597's flag end to end: the registry default selects the rendering mode, and
// the Code Mode `exec` description renders the composed signature for the same
// tool schema once the flag is on.
func TestCodeModeSchemaCompositionReachesTheExecDescriptionLikeRust(t *testing.T) {
	descriptionFor := func(t *testing.T, composition bool) string {
		t.Helper()
		options := &ToolRegistryOptions{
			EnableCodeMode:            true,
			CodeModeRuntime:           tool.NewCodeModeRuntime(nil, false),
			CodeModeSchemaComposition: composition,
			ExtraTools:                []tool.Executor{composedProbeSpec()},
		}
		registry, err := BuildToolRegistry(options)
		if err != nil {
			t.Fatalf("BuildToolRegistry() error = %v", err)
		}
		execSpec, ok := registry.Spec(tool.PlainName(tool.CodeModeExecToolName))
		if !ok {
			t.Fatal("code-mode exec spec is missing")
		}
		specs := codeModeOnlyExecPromptSpecs([]tool.Spec{execSpec}, tool.NewRouter(registry).CodeModeToolSpecs(), nil)
		for _, spec := range specs {
			if spec.Name.Key() == tool.CodeModeExecToolName {
				return spec.Description
			}
		}
		t.Fatal("the exec spec lost its description")
		return ""
	}

	legacy := descriptionFor(t, false)
	if !strings.Contains(legacy, "filter?: null | { [key: string]: unknown; }") {
		t.Fatalf("legacy description = %s", legacy)
	}

	composed := descriptionFor(t, true)
	want := "filter?: null & { name?: string; } | ({ [key: string]: unknown } | object & { [Symbol.iterator]?: never }) & { name?: string; }"
	if !strings.Contains(composed, want) {
		t.Fatalf("composed description is missing %q:\n%s", want, composed)
	}
}
