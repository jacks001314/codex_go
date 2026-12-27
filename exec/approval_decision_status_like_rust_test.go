package exec

import (
	"testing"

	"codex_go/tool"
	"codex_go/turn"
)

// Mirrors Rust #70397: approval-decision metadata owns the command status and
// declined commands carry no process exit code, even if a server supplied one.
func TestCommandExecutionApprovalDecisionStatusesLikeRust(t *testing.T) {
	exitCode := 7
	cases := []struct {
		name       string
		decision   string
		success    bool
		wantStatus string
	}{
		{name: "deny", decision: "deny", success: false, wantStatus: "declined"},
		{name: "decline", decision: "decline", success: false, wantStatus: "declined"},
		{name: "cancel", decision: "cancel", success: false, wantStatus: "declined"},
		{name: "turn transition", decision: "turnTransition", success: false, wantStatus: "declined"},
		{name: "error", decision: "error", success: false, wantStatus: "failed"},
		{name: "failed", decision: "failed", success: false, wantStatus: "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output := &tool.Output{
				Success: tc.success,
				Body:    "out",
				Data: map[string]any{
					"approval_decision": tc.decision,
					"exit_code":         exitCode,
					"hook_command":      "printf demo",
				},
			}
			if got := commandExecutionStatusFromOutput(output); got != tc.wantStatus {
				t.Fatalf("status = %q, want %q", got, tc.wantStatus)
			}
			item := commandExecutionProtocolItemFromOutput(output, commandExecutionStatusFromOutput(output))
			if tc.wantStatus == "declined" && item.ExitCode != nil {
				t.Fatalf("declined item retained exit code: %#v", item)
			}
			if tc.wantStatus == "failed" && (item.ExitCode == nil || *item.ExitCode != exitCode) {
				t.Fatalf("failed item exit code = %#v, want %d", item.ExitCode, exitCode)
			}
		})
	}
}

func TestCodeModeNestedDeclinedCommandDropsExitCodeLikeRust(t *testing.T) {
	collector := &execStreamEventCollector{liveTurnID: "turn-1"}
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "nested-declined",
			ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
			Source:   "code_mode",
			Context:  map[string]any{tool.CodeModeOutputCallIDContextKey: "outer-call"},
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"printf demo"}`},
		},
		Output: &tool.Output{
			Success: false,
			Body:    "exec command rejected by user",
			Data: map[string]any{
				"approval_decision": "deny",
				"exit_code":         -1,
				"hook_command":      "printf demo",
				"hook_response":     "exec command rejected by user",
			},
		},
	}
	collector.recordNestedCommandExecution(execution)
	if len(collector.nestedCommandItems) != 1 {
		t.Fatalf("nested declined items = %#v", collector.nestedCommandItems)
	}
	item := collector.nestedCommandItems[0]
	if item.Data["status"] != "declined" || item.Text != "exec command rejected by user" {
		t.Fatalf("nested declined item = %#v", item)
	}
	if _, ok := item.Data["exitCode"]; ok {
		t.Fatalf("nested declined item retained exit code: %#v", item.Data)
	}
}
