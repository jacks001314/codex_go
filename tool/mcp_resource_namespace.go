package tool

// Rust parity: codex-rs/core/src/tools/handlers/mcp_resource_spec.rs (#67955).
// Models that advertise `deferred_mcp_resource_tools` receive the three MCP
// resource helpers grouped under the `mcp_utils` namespace instead of as direct
// functions, so tool search and Code Mode can discover them.

// MCPResourceToolsNamespace is the built-in namespace Rust uses for the MCP
// resource helpers when a model opts into deferring them.
const MCPResourceToolsNamespace = "mcp_utils"

// mcpResourceToolBaseNames are the built-ins that can move into the namespace.
var mcpResourceToolBaseNames = []string{
	"list_mcp_resources",
	"list_mcp_resource_templates",
	"read_mcp_resource",
}

// MCPResourceToolNamespace reports the namespace a built-in MCP resource helper
// moves into, or an empty string for every other tool
// (Rust mcp_resource_tool_namespace).
func MCPResourceToolNamespace(name string) string {
	for _, base := range mcpResourceToolBaseNames {
		if name == base {
			return MCPResourceToolsNamespace
		}
	}
	return ""
}

// IsNamespacedMCPResourceTool reports whether the name is an MCP resource helper
// that has already moved into the built-in namespace.
func IsNamespacedMCPResourceTool(name ToolName) bool {
	return name.Namespace == MCPResourceToolsNamespace && MCPResourceToolNamespace(name.Name) != ""
}
