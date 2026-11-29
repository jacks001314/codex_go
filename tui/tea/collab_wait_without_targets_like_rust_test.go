package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

// Rust #64026: a wait without receiver IDs or agent states uses its status as
// the complete title instead of implying that it is waiting for known agents.
func TestCollabWaitWithoutTargetsRendersStatusLikeRust(t *testing.T) {
	tests := []struct {
		name      string
		status    string
		completed bool
		want      string
	}{
		{name: "in progress", status: "inProgress", want: "• Waiting"},
		{name: "completed", status: "completed", completed: true, want: "• Waited"},
		{name: "failed", status: "failed", completed: true, want: "• Failed to wait"},
		{name: "interrupted", status: "interrupted", completed: true, want: "• Interrupted"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
			item := protocol.CollabToolCallItem("wait-without-targets", "wait", "/root", nil, nil, nil, test.status)
			if test.completed {
				model.applyItemCompleted(&item)
			} else {
				model.applyItemStarted(&item, 0)
			}

			if len(model.State.Messages) != 1 {
				t.Fatalf("history messages = %d, want 1: %#v", len(model.State.Messages), model.State.Messages)
			}
			if got := model.State.Messages[0].RawText; got != test.want {
				t.Fatalf("raw wait row = %q, want %q", got, test.want)
			}
			if got := model.State.Messages[0].Text; !strings.Contains(got, test.want) {
				t.Fatalf("display wait row = %q, want it to contain %q", got, test.want)
			}
		})
	}
}

// Live item start and completion notifications are distinct Rust history
// cells. The terminal status must append exactly one terminal row and must not
// reproduce the old empty-state detail.
func TestCollabWaitWithoutTargetsLifecycleLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	started := protocol.CollabToolCallItem("wait-without-targets", "wait", "/root", nil, nil, nil, "inProgress")
	completed := protocol.CollabToolCallItem("wait-without-targets", "wait", "/root", nil, nil, nil, "completed")

	model.applyItemStarted(&started, 0)
	model.applyItemCompleted(&completed)

	if len(model.State.Messages) != 2 {
		t.Fatalf("history messages = %d, want start and completion rows: %#v", len(model.State.Messages), model.State.Messages)
	}
	if got := []string{model.State.Messages[0].RawText, model.State.Messages[1].RawText}; got[0] != "• Waiting" || got[1] != "• Waited" {
		t.Fatalf("wait lifecycle rows = %#v, want [Waiting Waited]", got)
	}
	text := collabTranscriptText(model)
	for _, unwanted := range []string{"Waiting for agents", "Finished waiting", "No agents completed yet"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("wait lifecycle retained obsolete text %q: %q", unwanted, text)
		}
	}
}
