package appserver

import (
	"testing"

	"codex_go/compact"
	"codex_go/session"
	"codex_go/turn"
)

func TestPendingUserTextCanTriggerPreTurnCompaction(t *testing.T) {
	status := compact.Evaluate(compact.Policy{Enabled: true, TokenLimit: 100, WindowTokens: 1000}, 80)
	if pendingInputReachesCompactionLimit(status, 1000, 19, false) || !pendingInputReachesCompactionLimit(status, 1000, 20, false) {
		t.Fatalf("pending text did not use the exact soft limit: %+v", status)
	}
	if pendingInputReachesCompactionLimit(status, 1000, 100, true) || !pendingInputReachesCompactionLimit(status, 180, 100, true) {
		t.Fatal("after compaction, a large prompt should still check the hard limit")
	}
	record := &session.Record{Metadata: session.Metadata{Extra: map[string]any{"token_usage_boundary": 1}}}
	history := []compact.Item{{Role: "assistant", Type: "message"}}
	if !pendingInputCanTriggerCompaction(record, history) || pendingInputCanTriggerCompaction(record, nil) {
		t.Fatal("prompt estimates should require existing history")
	}
	history = append(history, compact.Item{Role: "developer", Type: "message"})
	if pendingInputCanTriggerCompaction(record, history) {
		t.Fatal("pending developer instructions would be summarized before sampling")
	}
	if got := pendingUserTextTokens(&turn.TurnStartParams{Input: []turn.TurnUserInput{
		{Type: "text", Text: "abcdefgh"}, {Type: "image", URL: "https://example.invalid/image"},
	}}); got != 2 {
		t.Fatalf("text-and-image estimate = %d, want 2", got)
	}
}
