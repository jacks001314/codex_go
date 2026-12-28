package tea

import (
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust #70205: a started user turn allows /fork to leave the thread; a
// submission still waiting for turn.started rejects fork and keeps the draft.
func TestModelForkAllowedAfterTurnStartedAndBusyRejectionPreservesDraftLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-source")
	state.SetStatus("running")
	var actions []codextui.SessionSelection
	model := NewModel(state, Options{
		OnSessionAction: func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
			actions = append(actions, selection)
			return &codextui.SessionSummary{ThreadID: "thread-forked", Title: "Forked"}, nil
		},
	})
	model.userTurnPendingStart = true

	typeText(t, model, "/fork")
	model.Update(key(keymsg.KeyEnter))
	if len(actions) != 0 {
		t.Fatalf("fork ran before turn.started: %#v", actions)
	}
	if got := model.composerText(); got != "/fork" {
		t.Fatalf("composer text = %q, want the rejected draft preserved", got)
	}

	model.userTurnPendingStart = false
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmd(t, model, cmd)
	if len(actions) != 1 || actions[0].Kind != codextui.SessionSelectionFork {
		t.Fatalf("fork actions after turn.started = %#v", actions)
	}
	if got := model.composerText(); got != "" {
		t.Fatalf("composer text = %q, want cleared after accepted fork", got)
	}
}

// Rust #58767: MCP startup alone does not block /fork; it dispatches and clears
// the composer once the thread state validates it.
func TestModelForkAllowedDuringMCPStartupLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-source")
	var actions []codextui.SessionSelection
	model := NewModel(state, Options{
		OnSessionAction: func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
			actions = append(actions, selection)
			return &codextui.SessionSummary{ThreadID: "thread-forked", Title: "Forked"}, nil
		},
	})
	model.mcpStartupActive = true

	typeText(t, model, "/fork")
	updated, cmd := model.Update(key(keymsg.KeyEnter))
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)

	if len(actions) != 1 || actions[0].Kind != codextui.SessionSelectionFork {
		t.Fatalf("fork actions = %#v", actions)
	}
	if got := model.composerText(); got != "" {
		t.Fatalf("composer text = %q, want cleared after a successful dispatch", got)
	}
}
