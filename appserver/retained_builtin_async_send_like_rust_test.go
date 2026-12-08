package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/tool"
	"codex_go/turn"
)

// builtinAsyncSendExecution runs the production async-send handler and wraps
// the result the way the turn runtime records tool executions.
func builtinAsyncSendExecution(t *testing.T, callID string, message string, now time.Time) *turn.ToolExecutionResult {
	t.Helper()
	invocation := &tool.Invocation{
		CallID:   callID,
		ToolName: tool.PlainName(tool.DefaultSendMessageToUserAsyncToolName),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"message":"` + message + `"}`},
	}
	output, err := tool.NewSendMessageToUserAsyncHandler(nil).Execute(context.Background(), invocation)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	output.CallID = callID
	output.ToolName = invocation.ToolName
	return &turn.ToolExecutionResult{
		Invocation: invocation,
		Output:     output,
		StartedAt:  now,
		FinishedAt: now,
	}
}

// Rust #66314: the built-in async send reaches Guardian review history through
// the same tool-output metadata that host-owned User Messaging uses, so the
// question a later reply answers is still in the review transcript.
func TestBuiltinAsyncSendReachesGuardianRootContextLikeRust(t *testing.T) {
	now := time.Unix(1796697114, 0).UTC()
	execution := builtinAsyncSendExecution(t, "async-send", "Deploy to staging?", now)

	items := sessionItemsForAppToolExecution("turn-async-send", execution, now)
	if len(items) == 0 {
		t.Fatal("sessionItemsForAppToolExecution() produced no items")
	}
	delivered, missing := guardianRootDeliveredTexts(items)
	if missing {
		t.Fatal("delivery marked the assistant context missing")
	}
	if got := delivered["async-send"]; got != "Deploy to staging?" {
		t.Fatalf("guardian root delivered text = %q, want the question the user saw", got)
	}

	// A failed delivery never becomes reviewer evidence.
	failed := builtinAsyncSendExecution(t, "async-send", "Deploy to staging?", now)
	failed.Output.Success = false
	failedDelivered, _ := guardianRootDeliveredTexts(sessionItemsForAppToolExecution("turn-async-send", failed, now))
	if text, ok := failedDelivered["async-send"]; ok {
		t.Fatalf("failed delivery reached the reviewer as %q", text)
	}
}
