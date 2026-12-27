package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

func newApprovalMetadataTestModel(t *testing.T) (*Model, *[]ModalResponse) {
	t.Helper()
	state := codextui.NewState(nil)
	state.ThreadID = "thread-1"
	state.SetStatus("running")
	responses := []ModalResponse{}
	model := NewModel(state, Options{
		Width:  80,
		Height: 24,
		OnModalResponse: func(response ModalResponse) bubbletea.Cmd {
			responses = append(responses, response)
			return nil
		},
	})
	return model, &responses
}

func TestApprovalModalDerivesCommandRowOnlyForRunningPlainCommandLikeRust(t *testing.T) {
	model, responses := newApprovalMetadataTestModel(t)
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.CommandExecutionItem(
		"call-1", "printf demo", "", nil, "in_progress",
	))})
	model.Update(ApprovalRequestMsg{
		ID:              "approval-1",
		ThreadID:        "thread-1",
		Title:           "Run command?",
		Command:         "printf demo",
		CallID:          "call-1",
		CommandApproval: true,
	})
	if model.modal == nil || !model.modal.hasCommandRow || model.modal.commandCallID != "call-1" || model.modal.sandboxDenialRetry {
		t.Fatalf("plain running approval modal = %#v", model.modal)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'d'}})
	if len(*responses) != 1 || (*responses)[0].CommandCallID != "call-1" || !(*responses)[0].HasCommandRow || (*responses)[0].SandboxDenialRetry {
		t.Fatalf("plain running approval response = %#v", *responses)
	}
}

func TestApprovalModalDoesNotClaimNonCommandRowsLikeRust(t *testing.T) {
	cases := []struct {
		name  string
		msg   ApprovalRequestMsg
		want  bool
		wantS bool
	}{
		{name: "sandbox retry", msg: ApprovalRequestMsg{ID: "retry", ThreadID: "thread-1", Command: "printf demo", CallID: "call-1", CommandApproval: true, SandboxDenialRetry: true}, want: false, wantS: true},
		{name: "network approval", msg: ApprovalRequestMsg{ID: "network", ThreadID: "thread-1", Command: "printf demo", CallID: "call-1", CommandApproval: false}, want: false},
		{name: "write stdin", msg: ApprovalRequestMsg{ID: "stdin", ThreadID: "thread-1", Command: "printf demo", CallID: "call-1", CommandApproval: false}, want: false},
		{name: "unrelated call", msg: ApprovalRequestMsg{ID: "other", ThreadID: "thread-1", Command: "printf demo", CallID: "call-other", CommandApproval: true}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model, responses := newApprovalMetadataTestModel(t)
			model.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.CommandExecutionItem(
				"call-1", "printf demo", "", nil, "in_progress",
			))})
			model.Update(tc.msg)
			if model.modal == nil || model.modal.hasCommandRow != tc.want || model.modal.sandboxDenialRetry != tc.wantS {
				t.Fatalf("modal = %#v", model.modal)
			}
			model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'d'}})
			if len(*responses) != 1 || (*responses)[0].HasCommandRow != tc.want || (*responses)[0].SandboxDenialRetry != tc.wantS {
				t.Fatalf("response = %#v", *responses)
			}
		})
	}
}

func TestApprovalModalRetainsRunningRowWhenAnotherApprovalYieldsLikeRust(t *testing.T) {
	model, _ := newApprovalMetadataTestModel(t)
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.CommandExecutionItem(
		"call-1", "printf demo", "", nil, "in_progress",
	))})
	model.Update(ApprovalRequestMsg{ID: "approval-1", ThreadID: "thread-1", Command: "printf demo", CallID: "call-1", CommandApproval: true})
	if model.modal == nil || !model.modal.hasCommandRow {
		t.Fatalf("initial modal = %#v", model.modal)
	}
	// Completing the streamed row must not erase the decision already captured
	// for this modal.
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.CommandExecutionItem(
		"call-1", "printf demo", "", nil, "declined",
	))})
	if model.modal == nil || !model.modal.hasCommandRow {
		t.Fatalf("modal after row completion = %#v", model.modal)
	}
}

func TestApprovalModalPreservesExplicitCommandRowMetadataLikeRust(t *testing.T) {
	model, responses := newApprovalMetadataTestModel(t)
	model.Update(ApprovalRequestMsg{
		ID:              "approval-explicit",
		ThreadID:        "thread-1",
		Command:         "printf demo",
		CallID:          "call-1",
		CommandApproval: true,
		HasCommandRow:   true,
	})
	if model.modal == nil || !model.modal.hasCommandRow || model.modal.commandCallID != "call-1" {
		t.Fatalf("explicit metadata modal = %#v", model.modal)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'d'}})
	if len(*responses) != 1 || !(*responses)[0].HasCommandRow || (*responses)[0].CommandCallID != "call-1" {
		t.Fatalf("explicit metadata response = %#v", *responses)
	}
}
