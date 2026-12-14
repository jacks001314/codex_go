package turn

import (
	"strings"
	"testing"

	"codex_go/mcp"
	"codex_go/model"
	"codex_go/tool"
)

// namespaceTestOptions builds the registry options the MCP resource plan reads.
func namespaceTestOptions(optIn bool, tools ...mcp.RuntimeToolInfo) *ToolRegistryOptions {
	options := &ToolRegistryOptions{MCPService: mcp.NewMCPService(nil), MCPTools: tools}
	if optIn {
		options.ExperimentalSupportedTools = []string{DeferredMCPResourceToolsCapability}
	}
	return options
}

func registerNamespaceTestHandlers(t *testing.T, options *ToolRegistryOptions) *tool.Registry {
	t.Helper()
	registry := tool.NewRegistry()
	if err := registerMCPResourceHandlersWithNamespace(registry, options.MCPService, options.MCPResourceMessages, mcpResourceToolNamespaceFor(options)); err != nil {
		t.Fatalf("registerMCPResourceHandlersWithNamespace() error = %v", err)
	}
	return registry
}

// Rust #67955: a model that opts in gets the helpers grouped under mcp_utils,
// discoverable instead of direct, and keeps the catalog overrides.
func TestMCPResourceToolsGroupUnderMcpUtilsLikeRust(t *testing.T) {
	options := namespaceTestOptions(true)
	options.MCPResourceMessages = &model.McpResourceToolMessages{
		ReadMCPResource: &model.ToolMessage{Description: stringPtrForTest("Read one resource.")},
	}
	if got := mcpResourceToolNamespaceFor(options); got != mcpResourceToolNamespaceMcpUtils {
		t.Fatalf("namespace = %v, want mcp_utils", got)
	}
	registry := registerNamespaceTestHandlers(t, options)
	for _, base := range []string{listMCPResourcesToolName, listMCPResourceTemplatesToolName, readMCPResourceToolName} {
		if _, ok := registry.Spec(tool.PlainName(base)); ok {
			t.Fatalf("%s is still a direct function for an opted-in model", base)
		}
		spec, ok := registry.Spec(tool.NamespacedName(mcpResourceToolsNamespace, base))
		if !ok {
			t.Fatalf("missing namespaced MCP resource tool %q", base)
		}
		if spec.Exposure != tool.ExposureDiscoverable {
			t.Fatalf("%s exposure = %q, want discoverable", base, spec.Exposure)
		}
		if spec.NamespaceDescription != mcpResourceToolsNamespaceDescription {
			t.Fatalf("%s namespace description = %q", base, spec.NamespaceDescription)
		}
	}
	read, _ := registry.Spec(tool.NamespacedName(mcpResourceToolsNamespace, readMCPResourceToolName))
	if read.Description != "Read one resource." {
		t.Fatalf("catalog description override lost: %q", read.Description)
	}
}

// A model without the opt-in keeps the helpers as direct functions.
func TestMCPResourceToolsStayDirectWithoutOptInLikeRust(t *testing.T) {
	options := namespaceTestOptions(false)
	if got := mcpResourceToolNamespaceFor(options); got != mcpResourceToolNamespaceFunctions {
		t.Fatalf("namespace = %v, want functions", got)
	}
	registry := registerNamespaceTestHandlers(t, options)
	for _, base := range []string{listMCPResourcesToolName, listMCPResourceTemplatesToolName, readMCPResourceToolName} {
		spec, ok := registry.Spec(tool.PlainName(base))
		if !ok {
			t.Fatalf("missing direct MCP resource tool %q", base)
		}
		if spec.Exposure == tool.ExposureDiscoverable {
			t.Fatalf("%s became discoverable without the model opt-in", base)
		}
	}
}

// An MCP server that already claims mcp_utils keeps the built-ins out of the
// namespace so a third-party tool can never be shadowed.
func TestMCPResourceToolsStayDirectWhenServerClaimsNamespaceLikeRust(t *testing.T) {
	options := namespaceTestOptions(true, mcp.RuntimeToolInfo{ServerName: "utils", CallableNamespace: mcpResourceToolsNamespace, CallableName: "helper"})
	if got := mcpResourceToolNamespaceFor(options); got != mcpResourceToolNamespaceFunctions {
		t.Fatalf("namespace = %v, want functions on a namespace collision", got)
	}
	registry := registerNamespaceTestHandlers(t, options)
	if _, ok := registry.Spec(tool.PlainName(readMCPResourceToolName)); !ok {
		t.Fatal("read_mcp_resource is missing after the namespace collision")
	}
	if _, ok := registry.Spec(tool.NamespacedName(mcpResourceToolsNamespace, readMCPResourceToolName)); ok {
		t.Fatal("the built-in shadowed an MCP server's mcp_utils namespace")
	}
}

// Rust #67955 resolves calls across both naming conventions, because a model
// switch can leave a call referring to the other shape.
func TestMCPResourceToolCallsResolveAcrossNamespacesLikeRust(t *testing.T) {
	namespaced := tool.NewRouter(registerNamespaceTestHandlers(t, namespaceTestOptions(true)))
	plainCall := tool.ResponseItem{Type: "function_call", CallID: "call-1", Name: readMCPResourceToolName}
	invocation, _, err := namespaced.BuildToolCall(plainCall)
	if err != nil {
		t.Fatalf("BuildToolCall(plain) error = %v", err)
	}
	if invocation == nil || invocation.ToolName != tool.NamespacedName(mcpResourceToolsNamespace, readMCPResourceToolName) {
		t.Fatalf("plain call resolved to %#v, want the namespaced helper", invocation)
	}

	direct := tool.NewRouter(registerNamespaceTestHandlers(t, namespaceTestOptions(false)))
	namespacedCall := tool.ResponseItem{Type: "function_call", CallID: "call-2", Namespace: mcpResourceToolsNamespace, Name: readMCPResourceToolName}
	invocation, _, err = direct.BuildToolCall(namespacedCall)
	if err != nil {
		t.Fatalf("BuildToolCall(namespaced) error = %v", err)
	}
	if invocation == nil || strings.TrimSpace(invocation.ToolName.Namespace) != "" || invocation.ToolName.Name != readMCPResourceToolName {
		t.Fatalf("namespaced call resolved to %#v, want the direct helper", invocation)
	}
}
