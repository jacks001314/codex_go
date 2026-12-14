package tea

import (
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

const providerResetTurnErrorMessage = "unexpected status 500 Internal Server Error: litellm.InternalServerError: InternalServerError: Hosted_vllmException - [Errno 104] Connection reset by peer, url: http://127.0.0.1:4000/v1/responses"

// TestTurnErrorKeepsThreadLikeRust ports Rust ChatWidget::on_error: a terminal
// provider failure finalizes the turn and adds the error cell, but the chat
// keeps its thread, so the next submission continues the same conversation.
func TestTurnErrorKeepsThreadLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	model := NewModel(state, Options{Width: 120, Height: 40})
	model.Update(ThreadEventMsg{Event: protocol.ThreadEvent{Type: "thread.started", ThreadID: "thread-1"}})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	model.Update(ThreadEventMsg{Event: protocol.ErrorEvent(providerResetTurnErrorMessage)})
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", true)})

	if got := model.State.ThreadID; got != "thread-1" {
		t.Fatalf("thread id after a failed turn = %q, want the conversation to stay on thread-1", got)
	}
}

// TestInterruptedFirstTurnKeepsThreadLikeRust covers the same helper on the
// interruption path: Ctrl+C on the first turn finalizes the turn with the
// neutral interrupted notice, and Rust keeps the chat's thread so the follow-up
// message stays in the same conversation.
func TestInterruptedFirstTurnKeepsThreadLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	model := NewModel(state, Options{Width: 120, Height: 40})
	model.Update(ThreadEventMsg{Event: protocol.ThreadEvent{Type: "thread.started", ThreadID: "thread-2"}})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	model.Update(TurnInterruptedMsg{})

	if got := model.State.ThreadID; got != "thread-2" {
		t.Fatalf("thread id after an interrupted first turn = %q, want thread-2", got)
	}
}
