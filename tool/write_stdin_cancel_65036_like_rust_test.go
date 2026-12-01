package tool

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestWriteStdinAbortsWhenTurnCancelledDuringApprovalLikeRust mirrors Rust
// #65036: a non-empty write whose turn is cancelled while approval is pending
// is reported as aborted and never reaches the terminal.
func TestWriteStdinAbortsWhenTurnCancelledDuringApprovalLikeRust(t *testing.T) {
	manager, sessionID := openWriteStdinCancelHelper(t)
	t.Logf("helper opened at %s", time.Now().Format("15:04:05.000"))
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	manager.SetWriteStdinApproval(func(context.Context, *WriteStdinApprovalRequest) error {
		// The user pressed Stop while the decision was still pending.
		cancelTurn()
		return nil
	})
	write := NewWriteStdinExecutor(manager, intPtr(100))

	output, err := write.Execute(turnCtx, writeStdinCancelInvocation(sessionID, "quit\n"))
	t.Logf("abort write returned at %s", time.Now().Format("15:04:05.000"))
	if err != nil {
		t.Fatalf("write quit error = %v", err)
	}
	if !output.Aborted || output.Success {
		t.Fatalf("cancelled write = %#v, want an aborted output", output)
	}
	if !strings.Contains(output.Body, "aborted by user after") {
		t.Fatalf("aborted write body = %q", output.Body)
	}

	// The stale input never reached the helper, so its terminal still runs.
	poll, err := write.Execute(context.Background(), writeStdinCancelInvocation(sessionID, ""))
	t.Logf("poll returned at %s", time.Now().Format("15:04:05.000"))
	if err != nil {
		t.Fatalf("poll error = %v", err)
	}
	if poll.Data["process_id"] == nil {
		t.Fatalf("poll = %#v, want a running terminal", poll)
	}
	if strings.Contains(poll.Body, "ECHO:quit") {
		t.Fatalf("poll body = %q, want the cancelled input to stay unsent", poll.Body)
	}
	// Rust #65036 also keeps the terminal usable on the next turn.
	reused, err := write.Execute(context.Background(), writeStdinCancelInvocation(sessionID, "quit\n"))
	t.Logf("reuse returned at %s", time.Now().Format("15:04:05.000"))
	if err != nil {
		t.Fatalf("reused terminal error = %v", err)
	}
	if !strings.Contains(reused.Body, "ECHO:quit") {
		t.Fatalf("reused terminal body = %q, want the new turn's input", reused.Body)
	}
}

// TestWriteStdinAbortsFromDetachedTurnSignalLikeRust covers the Code Mode
// case: the cell's context outlives its turn, so only the turn signal carried
// by the invocation shows the cancellation. Empty polls still collect output.
func TestWriteStdinAbortsFromDetachedTurnSignalLikeRust(t *testing.T) {
	manager, sessionID := openWriteStdinCancelHelper(t)
	manager.SetWriteStdinApproval(func(context.Context, *WriteStdinApprovalRequest) error { return nil })
	write := NewWriteStdinExecutor(manager, intPtr(100))
	turnDone := make(chan struct{})
	close(turnDone)
	cellCtx := WithTurnCancellation(context.Background(), turnDone)

	output, err := write.Execute(cellCtx, writeStdinCancelInvocation(sessionID, "quit\n"))
	if err != nil {
		t.Fatalf("write quit error = %v", err)
	}
	if !output.Aborted || output.Success {
		t.Fatalf("detached cancelled write = %#v, want an aborted output", output)
	}

	poll, err := write.Execute(cellCtx, writeStdinCancelInvocation(sessionID, ""))
	if err != nil {
		t.Fatalf("empty poll error = %v", err)
	}
	if poll.Data["process_id"] == nil {
		t.Fatalf("empty poll = %#v, want buffered output from a running terminal", poll)
	}
	if strings.Contains(poll.Body, "ECHO:quit") {
		t.Fatalf("empty poll body = %q, want the cancelled input to stay unsent", poll.Body)
	}
	if _, err := NewWriteStdinExecutor(manager, intPtr(100)).Execute(context.Background(), writeStdinCancelInvocation(sessionID, "quit\n")); err != nil {
		t.Fatalf("reused terminal error = %v", err)
	}
}

func TestCodeModeReportsAbortedWriteStdinLikeRust(t *testing.T) {
	message, failed := codeModeToolFailure(PlainName(DefaultWriteStdinToolName), &Output{
		Success: false,
		Aborted: true,
		Body:    "aborted by user after 1.2s",
	})
	if !failed || message != "aborted by user after 1.2s" {
		t.Fatalf("codeModeToolFailure() = (%q, %v), want the abort message", message, failed)
	}
}

func openWriteStdinCancelHelper(t *testing.T) (*UnifiedExecManager, int) {
	t.Helper()
	manager := NewUnifiedExecManagerWithOptions(1, unifiedExecMinEmptyPollYieldMS)
	t.Cleanup(func() { _ = manager.Close() })
	opened, err := manager.Exec(context.Background(), &ShellRequest{
		Command:     unifiedExecHelperCommand("echo"),
		HookCommand: "interactive helper",
		CWD:         t.TempDir(),
		TTY:         true,
		YieldTimeMS: unifiedExecMinYieldMS,
		// The initial yield on Windows is bounded by unifiedExecWindowsInitialYieldMS,
		// so the helper must outlive several interactions to stay addressable.
		TimeoutMS:       60_000,
		MaxOutputTokens: intPtr(100),
	}, "exec-call")
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	if opened.ProcessID == nil {
		t.Fatalf("opened.ProcessID = %v, want non-nil", opened.ProcessID)
	}
	return manager, *opened.ProcessID
}

func writeStdinCancelInvocation(sessionID int, chars string) *Invocation {
	return &Invocation{
		CallID:   "write-stdin-cancel",
		ToolName: PlainName(DefaultWriteStdinToolName),
		Payload: Payload{Kind: PayloadFunction, Arguments: fmt.Sprintf(
			`{"session_id":%d,"chars":%q,"yield_time_ms":250,"max_output_tokens":1000}`,
			sessionID, chars,
		)},
	}
}
