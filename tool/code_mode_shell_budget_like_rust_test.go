package tool_test

import (
	"reflect"
	"strings"
	"testing"

	"codex_go/codemode"
	"codex_go/tool"
)

const (
	directShellBudget   = "Output token budget. Defaults to 10000 tokens; larger requests may be capped by policy."
	codeModeShellBudget = "Output token budget. If omitted, return all captured output up to policy limits."
)

func maxOutputTokensDescription(t *testing.T, schema map[string]any) string {
	t.Helper()
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties = %#v, want an object", schema["properties"])
	}
	budget, ok := properties["max_output_tokens"].(map[string]any)
	if !ok {
		t.Fatalf("max_output_tokens = %#v, want an object", properties["max_output_tokens"])
	}
	description, _ := budget["description"].(string)
	return description
}

func shellToolSpecs(t *testing.T) []tool.Spec {
	t.Helper()
	manager := tool.NewUnifiedExecManager()
	t.Cleanup(func() { _ = manager.Close() })
	executor := tool.NewShellExecutor(&tool.ShellExecutorOptions{UnifiedExec: manager})
	return []tool.Spec{executor.Spec(), tool.NewWriteStdinExecutor(manager, nil).Spec()}
}

// Rust #67010: Code Mode returns every captured byte up to policy limits when
// `max_output_tokens` is omitted, so `exec_command` and `write_stdin` advertise
// a Code Mode-specific budget while their direct specs keep the 10,000-token
// default.
func TestShellSpecsCarryCodeModeOutputBudgetLikeRust(t *testing.T) {
	for _, spec := range shellToolSpecs(t) {
		if got := maxOutputTokensDescription(t, spec.InputSchema); got != directShellBudget {
			t.Fatalf("%s direct budget description = %q, want %q", spec.Name.Key(), got, directShellBudget)
		}
		if len(spec.CodeModeInputSchema) == 0 {
			t.Fatalf("%s has no Code Mode input schema", spec.Name.Key())
		}
		if got := maxOutputTokensDescription(t, spec.CodeModeInputSchema); got != codeModeShellBudget {
			t.Fatalf("%s Code Mode budget description = %q, want %q", spec.Name.Key(), got, codeModeShellBudget)
		}

		// Only the documented budget changes: every other rule of the schema is
		// shared with the direct tool payload.
		expected := map[string]any{}
		for field, value := range spec.InputSchema {
			expected[field] = value
		}
		properties := map[string]any{}
		for name, property := range spec.InputSchema["properties"].(map[string]any) {
			properties[name] = property
		}
		budget := map[string]any{}
		for field, value := range properties["max_output_tokens"].(map[string]any) {
			budget[field] = value
		}
		budget["description"] = codeModeShellBudget
		properties["max_output_tokens"] = budget
		expected["properties"] = properties
		if !reflect.DeepEqual(spec.CodeModeInputSchema, expected) {
			t.Fatalf("%s Code Mode schema = %#v, want the direct schema with only the budget description replaced", spec.Name.Key(), spec.CodeModeInputSchema)
		}
	}
}

// The Code Mode catalog renders the Code Mode budget in declarations embedded in
// tool descriptions, while mixed-mode direct specs keep documenting the direct
// default (Rust #67010's catalog scenario).
func TestCodeModeCatalogUsesCodeModeShellBudgetLikeRust(t *testing.T) {
	specs := shellToolSpecs(t)
	definitions := codemode.CollectDefinitions(specs)
	if len(definitions) != len(specs) {
		t.Fatalf("definitions = %d, want %d", len(definitions), len(specs))
	}
	for index, definition := range definitions {
		description := maxOutputTokensDescription(t, definition.InputSchema)
		if description != codeModeShellBudget {
			t.Fatalf("%s catalog budget description = %q, want %q", definition.Name, description, codeModeShellBudget)
		}
		sample := codemode.RenderSample(definition)
		if !strings.Contains(sample, codeModeShellBudget) {
			t.Fatalf("%s declaration missing the Code Mode budget: %s", definition.Name, sample)
		}
		if strings.Contains(sample, directShellBudget) {
			t.Fatalf("%s declaration advertised the direct budget: %s", definition.Name, sample)
		}
		if !strings.Contains(definition.Description, specs[index].Description) {
			t.Fatalf("%s catalog description dropped the tool description prefix", definition.Name)
		}

		augmented := codemode.AugmentToolSpec(specs[index])
		if !strings.Contains(augmented.Description, codeModeShellBudget) {
			t.Fatalf("%s mixed-mode description missing the Code Mode budget: %s", definition.Name, augmented.Description)
		}
		if !strings.HasPrefix(augmented.Description, specs[index].Description) {
			t.Fatalf("%s mixed-mode description dropped its prefix: %s", definition.Name, augmented.Description)
		}
		if got := maxOutputTokensDescription(t, specs[index].InputSchema); got != directShellBudget {
			t.Fatalf("%s direct spec changed while augmenting: %q", definition.Name, got)
		}
	}
}
