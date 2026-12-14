package turn

import (
	"strings"
	"testing"

	"codex_go/codemode"
	"codex_go/tool"
)

// Rust #68023: deferred tools keep their execution route and discovery
// guidance, but they no longer contribute prompt definitions to the exec
// description.
func TestCodeModeSkipsDeferredPromptDefinitionsLikeRust(t *testing.T) {
	options := &ToolRegistryOptions{
		EnableCodeMode:  true,
		CodeModeRuntime: tool.NewCodeModeRuntime(nil, false),
		ExtraTools: []tool.Executor{
			codeModeProbeSpec("small", "Small server instructions.", tool.ExposureCodeModeOnly),
			codeModeProbeSpec("mcp__sample", "Deferred server instructions.", tool.ExposureDiscoverable),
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

	enabled, deferredToolsAvailable, namespaces := codeModeExecDefinitionInputs(router.CodeModeToolSpecs(), true)
	if !deferredToolsAvailable {
		t.Fatal("deferred tools must remain available for execution")
	}
	for _, spec := range enabled {
		if spec.Name.Namespace == "mcp__sample" {
			t.Fatalf("deferred spec leaked into exec prompt definitions: %+v", spec.Name)
		}
	}
	if _, ok := namespaces["mcp__sample"]; ok {
		t.Fatal("deferred namespace instructions leaked into the exec description")
	}

	only := codeModeOnlyExecPromptSpecsWithOptions([]tool.Spec{execSpec}, router.CodeModeToolSpecs(), nil, nil, 0, false)
	description := only[0].Description
	if strings.Contains(description, "mcp__sample__probe") {
		t.Fatalf("deferred tool declaration rendered in exec description:\n%s", description)
	}
	if !strings.Contains(description, "small__probe") {
		t.Fatalf("enabled declaration missing:\n%s", description)
	}
	if !strings.Contains(description, "Some deferred nested tools may be omitted") {
		t.Fatalf("deferred discovery guidance missing:\n%s", description)
	}

	definitions := codemode.CollectExecDefinitions(codemode.CollectPromptDefinitions(enabled), namespaces, description, codemode.ToolCatalogFormatLegacy)
	for _, entry := range definitions.Entries {
		if strings.Contains(entry.Key, "mcp__sample") {
			t.Fatalf("deferred tool in exec definitions: %+v", entry)
		}
	}
}
