package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/turn"
)

// TestThreadManagerWaitTurnEndLikeRust covers Rust #65061 `stop_worker`:
// a V3 stop waits until the interrupted turn leaves the active-turn registry,
// which is when its execution slot can be reused. A queued turn may reclaim
// the slot immediately, so the wait is scoped to the stopped turn.
func TestThreadManagerWaitTurnEndLikeRust(t *testing.T) {
	manager := NewThreadManager(nil)
	params := &turn.TurnStartParams{
		ThreadID: "worker",
		Input:    []turn.TurnUserInput{{Type: "text", Text: "work"}},
	}
	if err := manager.RegisterTurn("worker", "turn-1", nil, 0, params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- manager.WaitTurnEnd(context.Background(), "worker", "turn-1") }()
	select {
	case err := <-done:
		t.Fatalf("WaitTurnEnd returned before the turn ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Queued input can reclaim the slot before the stop returns.
	if _, ok := manager.ConsumeTurn("worker", "turn-1", false); !ok {
		t.Fatal("ConsumeTurn() did not consume the active turn")
	}
	if err := manager.RegisterTurn("worker", "turn-2", nil, 0, params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitTurnEnd() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitTurnEnd did not return after the stopped turn ended")
	}

	// The stopped turn is already gone, so a repeated stop returns immediately.
	if err := manager.WaitTurnEnd(context.Background(), "worker", "turn-1"); err != nil {
		t.Fatalf("WaitTurnEnd() for a finished turn error = %v", err)
	}

	// A canceled stop stops waiting inside the still-running turn.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.WaitTurnEnd(ctx, "worker", "turn-2"); err != context.Canceled {
		t.Fatalf("WaitTurnEnd() canceled error = %v, want context.Canceled", err)
	}
	manager.ConsumeTurn("worker", "turn-2", false)
}

// TestStopAgentReportsCloseAgentCollabItemLikeRust pins the app-server item
// mapping: Rust #65061 reports stop_agent through the CloseAgent collab tool.
func TestStopAgentReportsCloseAgentCollabItemLikeRust(t *testing.T) {
	kind, ok := appCollabToolKind("stop_agent")
	if !ok || kind != CollabAgentToolCloseAgent {
		t.Fatalf("appCollabToolKind(stop_agent) = %q, %v, want %q", kind, ok, CollabAgentToolCloseAgent)
	}
}

// TestGuardianKeepsNativeStopAgentCallsLikeRust pins the Guardian transcript
// opt-in: Rust #65061 records stop_agent alongside the other state-changing
// multi-agent calls.
func TestGuardianKeepsNativeStopAgentCallsLikeRust(t *testing.T) {
	if _, ok := guardianNativeMultiAgentFunctionNames["stop_agent"]; !ok {
		t.Fatal("stop_agent is missing from the preserved native multi-agent calls")
	}
}
