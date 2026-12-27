package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/tool"
	"codex_go/turn"
)

func TestRuntimeToolCompletedNotifierCodeModeDeclinedLikeRust(t *testing.T) {
	cases := []struct {
		name       string
		decision   string
		wantStatus CommandExecutionStatus
		wantExit   bool
	}{
		{name: "deny", decision: "deny", wantStatus: CommandExecutionDeclined},
		{name: "decline", decision: "decline", wantStatus: CommandExecutionDeclined},
		{name: "cancel", decision: "cancel", wantStatus: CommandExecutionDeclined},
		{name: "turn transition", decision: "turnTransition", wantStatus: CommandExecutionDeclined},
		{name: "error", decision: "error", wantStatus: CommandExecutionFailed, wantExit: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := NewNotificationBuffer()
			router := NewRuntimeRouter(RuntimeServices{})
			defer router.Close()
			router.SetNotificationSink(sink)
			startedAt := time.Now().UTC()
			invocation := &tool.Invocation{
				CallID:   "nested-command",
				ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"printf demo"}`},
				Source:   "code_mode",
			}
			router.runtimeToolStartedNotifier("thread-code", "turn-code", t.TempDir(), false)(context.Background(), invocation, startedAt)
			router.runtimeToolCompletedNotifier("thread-code", "turn-code", t.TempDir(), false)(context.Background(), &turn.ToolExecutionResult{
				Invocation: invocation,
				Output: &tool.Output{
					Success: false,
					Body:    "exec command rejected by user",
					Data: map[string]any{
						"approval_decision": tc.decision,
						"exit_code":         7,
						"hook_response":     "exec command rejected by user",
					},
				},
				StartedAt:  startedAt,
				FinishedAt: startedAt.Add(time.Second),
			})
			notifications := sink.List()
			if len(notifications) != 2 {
				t.Fatalf("notifications = %#v", notifications)
			}
			completed, ok := notifications[1].Params.(*ItemCompletedNotification)
			if !ok {
				t.Fatalf("completion = %#v", notifications[1])
			}
			if completed.Item["status"] != string(tc.wantStatus) {
				t.Fatalf("status = %#v, want %q", completed.Item["status"], tc.wantStatus)
			}
			exitValue, hasExit := completed.Item["exitCode"]
			hasValue := hasExit && exitValue != nil
			if hasValue != tc.wantExit {
				t.Fatalf("exitCode presence = %v, want %v; item=%#v", hasValue, tc.wantExit, completed.Item)
			}
			if tc.wantExit && intFromAny(completed.Item["exitCode"]) != 7 {
				t.Fatalf("failed exitCode = %#v", completed.Item["exitCode"])
			}
			if got := stringFromAny(completed.Item["aggregatedOutput"]); got != "exec command rejected by user" {
				t.Fatalf("aggregatedOutput = %q", got)
			}
		})
	}
}
