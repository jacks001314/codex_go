package historycell

import (
	"strings"
	"testing"

	"codex_go/protocol"
)

// Rust #65287 shows a failed wait as failed and keeps a target the wait never
// observed out of the completed agent list, so a rejected target cannot read as
// an agent that finished.
func TestCollabWaitFailureRendersLikeRust(t *testing.T) {
	receivers := []string{"/root/worker", "/root/foreign"}
	states := map[string]protocol.CollabAgentState{
		"/root/worker":  {Status: "completed"},
		"/root/foreign": {Status: "not_found"},
	}
	item := protocol.CollabToolCallItem("wait-failed", "wait", "/root", receivers, nil, states, "failed")

	cell, ok := NewCollabAgentToolCall(&item, true)
	if !ok {
		t.Fatal("failed wait must render")
	}
	lines := cell.Lines
	if len(lines) != 2 || lines[0] != "• Finished waiting with an error" {
		t.Fatalf("failed wait lines = %#v, want the error title", lines)
	}
	if lines[1] != "  └ /root/worker: completed" {
		t.Fatalf("failed wait detail = %q, want only the observed agent", lines[1])
	}
	if rendered := strings.Join(lines, "\n"); strings.Contains(rendered, "/root/foreign") {
		t.Fatalf("failed wait listed the rejected target: %q", rendered)
	}
}

// A failed wait whose only target is missing reports the error without inventing
// a completed agent, which is Rust's empty-after-retain path.
func TestCollabWaitFailureWithOnlyMissingTargetLikeRust(t *testing.T) {
	states := map[string]protocol.CollabAgentState{"/root/foreign": {Status: "not_found"}}
	item := protocol.CollabToolCallItem("wait-missing", "wait", "/root", []string{"/root/foreign"}, nil, states, "failed")

	cell, ok := NewCollabAgentToolCall(&item, true)
	if !ok {
		t.Fatal("failed wait must render")
	}
	lines := cell.Lines
	want := []string{"• Finished waiting with an error", "  └ No agents completed yet"}
	if len(lines) != len(want) || lines[0] != want[0] || lines[1] != want[1] {
		t.Fatalf("failed wait lines = %#v, want %#v", lines, want)
	}
}
