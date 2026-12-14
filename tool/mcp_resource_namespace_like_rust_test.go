package tool

import "testing"

// Rust #67955 maps only the three resource helpers to the built-in namespace.
func TestMCPResourceToolNamespaceLikeRust(t *testing.T) {
	for _, name := range []string{"list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"} {
		if got := MCPResourceToolNamespace(name); got != MCPResourceToolsNamespace {
			t.Fatalf("MCPResourceToolNamespace(%q) = %q", name, got)
		}
	}
	for _, name := range []string{"read_mcp_resource_extra", "exec_command", "create_doc"} {
		if got := MCPResourceToolNamespace(name); got != "" {
			t.Fatalf("MCPResourceToolNamespace(%q) = %q, want no namespace", name, got)
		}
	}
}

// Rust #67955 keeps the hook identity of a built-in when it moves out of the
// default namespace, so hooks written for the direct name still match.
func TestMCPResourceHookNameKeepsBaseNameLikeRust(t *testing.T) {
	if got := hookToolName(NamespacedName(MCPResourceToolsNamespace, "read_mcp_resource")).Name; got != "read_mcp_resource" {
		t.Fatalf("namespaced hook name = %q, want the base name", got)
	}
	if got := hookToolName(PlainName("read_mcp_resource")).Name; got != "read_mcp_resource" {
		t.Fatalf("direct hook name = %q", got)
	}
	if got := hookToolName(NamespacedName(MCPResourceToolsNamespace, "create_doc")).Name; got != "mcp_utils.create_doc" {
		t.Fatalf("unrelated namespaced hook name = %q, want the qualified name", got)
	}
	if got := hookToolName(NamespacedName("mcp__drive", "read_mcp_resource")).Name; got != "mcp__drive.read_mcp_resource" {
		t.Fatalf("MCP server hook name = %q, want the qualified name", got)
	}
}
