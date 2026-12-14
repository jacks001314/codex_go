package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// TestQueuedPromptRunsAfterAppServerTurnCompletionLikeRust ports Rust
// ChatWidget::on_task_complete -> finalize_turn -> maybe_send_next_queued_input
// for the app-server transport: a prompt queued while the turn was running is
// submitted as soon as the completion notification lands.
func TestQueuedPromptRunsAfterAppServerTurnCompletionLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	var submitted []SubmitRequest
	model := NewModel(state, Options{
		Width: 120, Height: 40,
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.Update(ThreadEventMsg{Event: protocol.ThreadEvent{Type: "thread.started", ThreadID: "thread-queued"}})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	typeText(t, model, "queued prompt")
	model.Update(key(keymsg.KeyEnter))
	if len(model.queued) != 1 || len(submitted) != 0 {
		t.Fatalf("while the turn runs: queued=%d submitted=%d, want 1/0", len(model.queued), len(submitted))
	}

	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})

	if len(model.queued) != 0 {
		t.Fatalf("queued prompts left after the turn completed = %d, want 0", len(model.queued))
	}
	if len(submitted) != 1 {
		t.Fatalf("submitted requests after the turn completed = %d, want the queued prompt", len(submitted))
	}
}
