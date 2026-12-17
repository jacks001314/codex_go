package turn

// Mirrors Rust #68087: when a client already defines `tool_search`, the built-in
// search function is not installed over it and deferral is turned off so the
// affected tools stay directly visible.

import (
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

func clientToolSearchSpecs() []DynamicToolSpec {
	return []DynamicToolSpec{
		{
			Type: "function",
			Function: &DynamicToolFunctionSpec{
				Name:        tool.ToolSearchName,
				Description: "Client search.",
				InputSchema: map[string]any{"type": "object"},
			},
		},
		{
			Type: "namespace",
			Namespace: &DynamicToolNamespaceSpec{
				Name:        "client",
				Description: "Client tools.",
				Tools: []DynamicToolFunctionSpec{{
					Name:         "lookup",
					Description:  "Deferred lookup.",
					InputSchema:  map[string]any{"type": "object"},
					DeferLoading: true,
				}},
			},
		},
	}
}

func clientToolSearchOptions(t *testing.T) *ToolRegistryOptions {
	t.Helper()
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableCore = false
	options.EnableShell = false
	options.EnableApplyPatch = false
	options.EnableMCP = false
	options.EnableAgents = false
	options.EnableCodeMode = false
	options.EnableToolSearch = true
	options.SupportsSearchTool = true
	options.DynamicToolCaller = &fakeDynamicToolCaller{result: &DynamicToolCallResponse{Success: true}}
	return options
}

func TestClientToolSearchIsPreservedLikeRust(t *testing.T) {
	withClient := clientToolSearchOptions(t)
	withClient.DynamicTools = clientToolSearchSpecs()
	registry, err := BuildToolRegistry(withClient)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok := registry.Spec(tool.PlainName(tool.ToolSearchName))
	if !ok {
		t.Fatal("the client tool_search was removed")
	}
	if spec.Description != "Client search." {
		t.Fatalf("tool_search description = %q, want the client function", spec.Description)
	}
	deferred, ok := registry.Spec(tool.NamespacedName("client", "lookup"))
	if !ok || deferred.Exposure != tool.ExposureDiscoverable {
		t.Fatalf("client deferred tool = %+v, want discoverable", deferred)
	}

	native := clientToolSearchOptions(t)
	native.DynamicTools = clientToolSearchSpecs()[1:]
	nativeRegistry, err := BuildToolRegistry(native)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	nativeSpec, ok := nativeRegistry.Spec(tool.PlainName(tool.ToolSearchName))
	if !ok {
		t.Fatal("tool_search is missing without a client collision")
	}
	if nativeSpec.Description == "Client search." {
		t.Fatal("tool_search was not replaced by the built-in search function")
	}
}

func TestClientToolSearchKeepsSkillToolsDirectLikeRust(t *testing.T) {
	deferTools := true
	options := skillToolOptionsForTest(t)
	options.DeferSkillTools = &deferTools
	options.SupportsSearchTool = true
	options.DynamicTools = clientToolSearchSpecs()
	spec := skillToolSpec(t, options, "read")
	if spec.Exposure == tool.ExposureDiscoverable {
		t.Fatal("a client tool_search must keep skills.read directly exposed")
	}

	control := skillToolOptionsForTest(t)
	control.DeferSkillTools = &deferTools
	control.SupportsSearchTool = true
	if deferred := skillToolSpec(t, control, "read"); deferred.Exposure != tool.ExposureDiscoverable {
		t.Fatalf("skills.read exposure = %q, want %q", deferred.Exposure, tool.ExposureDiscoverable)
	}

	codeMode := skillToolOptionsForTest(t)
	codeMode.DeferSkillTools = &deferTools
	codeMode.ToolMode = model.ToolModeCodeMode
	codeMode.DynamicTools = clientToolSearchSpecs()
	if spec := skillToolSpec(t, codeMode, "read"); spec.Exposure != tool.ExposureDiscoverable {
		t.Fatal("Code Mode deferral must not depend on the client tool_search collision")
	}
}
