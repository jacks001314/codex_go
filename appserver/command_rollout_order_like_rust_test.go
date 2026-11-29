package appserver

import (
	"testing"
	"time"

	"codex_go/session"
)

func TestInterleavePendingUnifiedExecItemsBeforeEnclosingOutputLikeRust(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	items := []session.Item{
		{ID: "outer-call", Type: "custom_tool_call", CallID: "outer-call", CreatedAt: now},
		{ID: "outer-output", Type: "tool_output", CallID: "outer-call", CreatedAt: now},
		{ID: "assistant", Type: "agent_message", Role: "assistant", CreatedAt: now},
	}
	pending := []session.Item{
		{ID: "outer-call-nested-1", Type: "commandExecution", CreatedAt: now, Metadata: map[string]any{"outerCallId": "outer-call"}},
	}

	got := interleavePendingUnifiedExecItems(items, pending)
	want := []string{"outer-call", "outer-call-nested-1", "outer-output", "assistant"}
	if len(got) != len(want) {
		t.Fatalf("items = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i] {
			t.Fatalf("item %d = %q, want %q", i, got[i].ID, want[i])
		}
	}
}

func TestInterleavePendingUnifiedExecItemsKeepsUnmatchedAtBoundary(t *testing.T) {
	items := []session.Item{{ID: "assistant", Type: "agent_message", Role: "assistant"}}
	pending := []session.Item{{ID: "background", Type: "commandExecution", CallID: "background"}}

	got := interleavePendingUnifiedExecItems(items, pending)
	if len(got) != 2 || got[0].ID != "assistant" || got[1].ID != "background" {
		t.Fatalf("items = %#v, want assistant then unmatched background command", got)
	}
}
