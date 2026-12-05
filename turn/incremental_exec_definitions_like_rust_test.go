package turn

import (
	"context"
	"strings"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

func TestRuntimeBuildsIncrementalExecDefinitionsOnlyForCodeModeOnlyLikeRust(t *testing.T) {
	registry, err := BuildToolRegistry(&ToolRegistryOptions{
		EnableCodeMode:  true,
		CodeModeRuntime: tool.NewCodeModeRuntime(nil, false),
		ExtraTools: []tool.Executor{tool.NewExecutorFunc(tool.Spec{
			Name:                 tool.NamespacedName("demo", "echo"),
			Description:          "Echo a value.",
			NamespaceDescription: "Demo tools.",
			Exposure:             tool.ExposureCodeModeOnly,
		}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
			return &tool.Output{Success: true, Body: "ok"}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(&RuntimeOptions{Router: tool.NewRouter(registry)})
	definitions := runtime.IncrementalExecDefinitions(model.ToolModeCodeModeOnly, false)
	if definitions == nil || definitions.HelperSignatures == "" {
		t.Fatalf("definitions = %#v, want helper comparison state", definitions)
	}
	joined := ""
	for _, entry := range definitions.Entries {
		joined += entry.Key + "\n" + entry.Description + "\n"
	}
	if !strings.Contains(joined, "Namespace instructions: demo") || !strings.Contains(joined, "Tool: tools.demo__echo") {
		t.Fatalf("definitions = %#v", definitions.Entries)
	}
	if got := runtime.IncrementalExecDefinitions(model.ToolModeCodeMode, false); got != nil {
		t.Fatalf("mixed mode definitions = %#v, want nil", got)
	}
}
