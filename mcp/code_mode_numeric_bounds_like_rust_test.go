package mcp

import (
	"strings"
	"testing"

	"codex_go/codemode"
)

// TestMCPToolNumericBoundsReachCodeModeSignatureLikeRust exercises the MCP
// normalization and executor spec path from Rust #68753.
func TestMCPToolNumericBoundsReachCodeModeSignatureLikeRust(t *testing.T) {
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName: "demo",
		ToolInfo: &MCPToolInfo{
			Name:        "search",
			Description: "Search values.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				},
			},
		},
	})
	spec := executor.Spec()
	if len(spec.CodeModeSchemaHints) != 1 {
		t.Fatalf("CodeModeSchemaHints = %#v", spec.CodeModeSchemaHints)
	}
	if _, exists := spec.InputSchema["properties"].(map[string]any)["limit"].(map[string]any)["minimum"]; exists {
		t.Fatalf("Responses schema retained minimum: %#v", spec.InputSchema)
	}
	signature := codemode.RenderSignatureForSpec(spec)
	if !strings.Contains(signature, "limit?: number /* minimum: 1, maximum: 100 */;") {
		t.Fatalf("MCP signature is missing bounds: %s", signature)
	}
}
