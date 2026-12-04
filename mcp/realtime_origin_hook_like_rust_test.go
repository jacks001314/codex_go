package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/tool"
)

// Rust #65370: an MCP lifecycle hook sees the invocation that issued the call and
// the input origin its sampling step froze, and that attribution never reaches
// hook input, the model, or connector requests.
func TestMCPToolExecutorExposesRealtimeOriginToHooksLikeRust(t *testing.T) {
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName: "filesystem",
		ToolInfo:   &MCPToolInfo{Name: "read_file"},
	})
	invocation := &tool.Invocation{
		CallID:               "call-mcp",
		ToolName:             tool.NamespacedName("filesystem", "read_file"),
		Payload:              tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"path":"/tmp/notes.txt"}`},
		NativeRealtimeOrigin: tool.VoiceRealtimeOrigin("call-voice"),
	}
	pre, ok := executor.PreToolUsePayload(invocation)
	if !ok {
		t.Fatal("PreToolUsePayload() ok = false")
	}
	if pre.McpTool == nil {
		t.Fatal("pre.McpTool = nil")
	}
	if pre.McpTool.InvocationID != "call-mcp" {
		t.Fatalf("pre.McpTool.InvocationID = %q", pre.McpTool.InvocationID)
	}
	if pre.McpTool.NativeRealtimeOrigin == nil || !pre.McpTool.NativeRealtimeOrigin.IsVoice() || pre.McpTool.NativeRealtimeOrigin.MediaCallID != "call-voice" {
		t.Fatalf("pre.McpTool.NativeRealtimeOrigin = %#v", pre.McpTool.NativeRealtimeOrigin)
	}
	encoded, err := json.Marshal(pre.McpTool)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(encoded), "call-voice") || strings.Contains(string(encoded), "call-mcp") {
		t.Fatalf("hook context leaked the in-memory attribution: %s", encoded)
	}
}
