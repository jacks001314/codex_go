package exec

import (
	"testing"

	"codex_go/tool"
	"codex_go/turn"
)

// TestToolResultEventLogsOnlyLogResultLikeRust covers Rust #69032: hosted
// history and notes calls log their ciphertext or null, never model-facing
// plaintext.
func TestToolResultEventLogsOnlyLogResultLikeRust(t *testing.T) {
	invocation := &tool.Invocation{ToolName: tool.NamespacedName("history", "list_windows")}
	encrypted := toolResultEvent(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			Success:   true,
			Body:      `{"content":"private text"}`,
			LogResult: &tool.LogResult{Value: map[string]any{"encrypted_output": "enc_payload"}},
		},
	})
	if encrypted.Output != `{"encrypted_output":"enc_payload"}` {
		t.Fatalf("encrypted tool result log = %q, want the ciphertext", encrypted.Output)
	}
	plaintext := toolResultEvent(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			Success:   true,
			Body:      `{"content":"private text"}`,
			LogResult: &tool.LogResult{},
		},
	})
	if plaintext.Output != "null" {
		t.Fatalf("plaintext tool result log = %q, want null", plaintext.Output)
	}
	legacy := toolResultEvent(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output:     &tool.Output{Success: true, Body: "legacy output"},
	})
	if legacy.Output != "legacy output" {
		t.Fatalf("legacy tool result log = %q, want the output body", legacy.Output)
	}
}
