package turn

import (
	"context"
	"strings"
	"testing"

	"codex_go/codemode"
	"codex_go/model"
	"codex_go/tool"
)

// Rust #65223: mixed Code Mode can call MCP tools excluded from both direct and
// deferred exposure, so the `exec` description carries their signatures and
// server instructions. Direct tools keep their own declarations, and an
// oversized namespace is dropped whole in favour of the ALL_TOOLS guidance.
func TestMixedCodeModeDescribesExecOnlyToolsLikeRust(t *testing.T) {
	options := &ToolRegistryOptions{
		EnableCodeMode:  true,
		CodeModeRuntime: tool.NewCodeModeRuntime(nil, false),
		ExtraTools: []tool.Executor{
			codeModeProbeSpec("small", "Small server instructions.", tool.ExposureCodeModeOnly),
			codeModeProbeSpec("big", strings.Repeat("x", 70_000), tool.ExposureCodeModeOnly),
			codeModeProbeSpec("direct", "Direct server instructions.", tool.ExposureModelVisible),
		},
	}
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	router := tool.NewRouter(registry)
	execSpec, ok := registry.Spec(tool.PlainName(tool.CodeModeExecToolName))
	if !ok {
		t.Fatal("code-mode exec spec is missing")
	}

	mixed := codeModeExecPromptSpecsWithOptions([]tool.Spec{execSpec}, router.CodeModeToolSpecs(), nil, nil, 0, false, false, codemode.ToolCatalogFormatLegacy)
	description := mixed[0].Description
	if !strings.Contains(description, "## small\nSmall server instructions.") {
		t.Fatalf("mixed description is missing the exec-only namespace instructions:\n%s", description)
	}
	if !strings.Contains(description, "### `small__probe`") {
		t.Fatalf("mixed description is missing the exec-only signature:\n%s", description)
	}
	if strings.Contains(description, "big__probe") {
		t.Fatalf("oversized namespace must be omitted from the mixed description:\n%s", description)
	}
	if !strings.Contains(description, "Check `ALL_TOOLS` for the signatures and instructions of exec-only tools omitted here.") {
		t.Fatalf("mixed description is missing the omitted-tools guidance:\n%s", description)
	}
	if strings.Contains(description, "direct__probe") {
		t.Fatalf("direct tools must keep their own declarations, not the exec description:\n%s", description)
	}

	only := codeModeOnlyExecPromptSpecsWithOptions([]tool.Spec{execSpec}, router.CodeModeToolSpecs(), nil, nil, 0, false)
	onlyDescription := only[0].Description
	if !strings.Contains(onlyDescription, "big__probe") || !strings.Contains(onlyDescription, "direct__probe") {
		t.Fatalf("code-mode-only must render every declaration:\n%s", onlyDescription)
	}
	if strings.Contains(onlyDescription, "Check `ALL_TOOLS` for the signatures") {
		t.Fatalf("code-mode-only must not omit declarations:\n%s", onlyDescription)
	}

	// The request path reaches the same description through the runtime.
	runtime := &Runtime{router: router}
	var wired string
	for _, spec := range runtime.modelVisibleSpecsForRequest(model.ToolModeCodeMode) {
		if spec.Name.Key() == tool.CodeModeExecToolName {
			wired = spec.Description
		}
	}
	if !strings.Contains(wired, "### `small__probe`") || strings.Contains(wired, "### `direct__probe`") {
		t.Fatalf("runtime mixed-mode exec description = %q", wired)
	}
}

func codeModeProbeSpec(namespace string, namespaceDescription string, exposure tool.Exposure) tool.Executor {
	return tool.NewExecutorFunc(tool.Spec{
		Name:                 tool.NamespacedName(namespace, "probe"),
		Description:          "Probe tool.",
		NamespaceDescription: namespaceDescription,
		Exposure:             exposure,
	}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})
}
