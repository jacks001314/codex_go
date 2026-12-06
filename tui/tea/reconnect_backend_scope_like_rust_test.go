package tea

import (
	"slices"
	"testing"

	codextui "codex_go/tui"
)

// Rust parity: codex-rs/tui/src/app/reconnect.rs (ed3ccd4c, #65154). A
// reconnecting backend retires only its own pending work: `retain_threads`
// keeps every request whose thread another connected backend still owns.

func TestReconnectKeepsAnotherBackendsParkedRequestsLikeRust(t *testing.T) {
	displayed := codextui.NewBackendID()
	other := codextui.NewBackendID()
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, BackendID: displayed})

	if !model.deferBackendRequest(other, &ApprovalRequestMsg{ID: "req-b", ThreadID: "thread-b"}, nil) {
		t.Fatal("a request for the other backend was not parked")
	}
	// A modal that could not be replayed during a switch stays parked for the
	// displayed backend, so it belongs to the connection that just died.
	model.pendingBackendRequests = append(model.pendingBackendRequests, pendingBackendRequest{
		BackendID: displayed,
		Modal:     &ModalRequestMsg{ID: "modal-a"},
	})

	model.Update(AppServerDisconnectMsg{})

	if len(model.pendingBackendRequests) != 1 {
		t.Fatalf("parked requests after reconnect = %d, want the other backend's", len(model.pendingBackendRequests))
	}
	if kept := model.pendingBackendRequests[0]; kept.BackendID != other || kept.Approval == nil {
		t.Fatalf("parked request = %#v, want the other backend's approval", kept)
	}
}

func TestReconnectKeepsAnotherBackendsPendingApprovalLikeRust(t *testing.T) {
	displayed := codextui.NewBackendID()
	other := codextui.NewBackendID()
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, BackendID: displayed})
	model.switchThreadID("thread-a")
	model.noteThreadBackend("thread-b", other)
	model.pendingApprovals = []ApprovalRequestMsg{
		{ID: "req-a", ThreadID: "thread-a"},
		{ID: "req-b", ThreadID: "thread-b"},
	}

	reconnectThreads := model.retireThreadApprovalsForReconnect()

	if len(model.pendingApprovals) != 1 || model.pendingApprovals[0].ID != "req-b" {
		t.Fatalf("pending approvals = %#v, want only the other backend's", model.pendingApprovals)
	}
	if !slices.Contains(reconnectThreads, "thread-a") {
		t.Fatalf("reconnect threads = %#v, want the displayed thread reattached", reconnectThreads)
	}
	if slices.Contains(reconnectThreads, "thread-b") {
		t.Fatalf("reconnect threads = %#v, the other backend's thread was reattached", reconnectThreads)
	}
}

func TestReconnectWithoutOtherBackendDropsEveryApprovalLikeRust(t *testing.T) {
	displayed := codextui.NewBackendID()
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, BackendID: displayed})
	model.switchThreadID("thread-a")
	model.pendingApprovals = []ApprovalRequestMsg{{ID: "req-a", ThreadID: "thread-a"}}

	reconnectThreads := model.retireThreadApprovalsForReconnect()

	if len(model.pendingApprovals) != 0 {
		t.Fatalf("pending approvals = %#v, want none", model.pendingApprovals)
	}
	if !slices.Contains(reconnectThreads, "thread-a") {
		t.Fatalf("reconnect threads = %#v", reconnectThreads)
	}
}

// TestCrossBackendSwitchRequiresEndingVoiceCallLikeRust mirrors Rust #65154
// backend_selection.rs: a running voice call blocks a cross-backend switch.
func TestCrossBackendSwitchRequiresEndingVoiceCallLikeRust(t *testing.T) {
	from := codextui.NewBackendID()
	owner := codextui.NewBackendID()
	prepared := 0
	model := backendSwitchModel(t, from, func(BackendSwitchRequest) (BackendSwitchResult, error) {
		prepared++
		return BackendSwitchResult{Response: backendSwitchResponse()}, nil
	}, nil)

	model.VoiceConversation.BeginVoiceConversation("thread-source", 1)
	decision, notice, complete := model.applySessionSelection(backendSwitchSelection(owner))
	if decision != nil || !complete || notice != "End the voice call before switching." {
		t.Fatalf("decision=%#v notice=%q complete=%v", decision, notice, complete)
	}
	if prepared != 0 || model.pendingBackendSwitch != nil {
		t.Fatalf("prepared=%d pending=%#v, want no handoff during a voice call", prepared, model.pendingBackendSwitch)
	}
	if model.backendID != from || model.State.ThreadID != "thread-source" {
		t.Fatalf("rejected switch mutated state: backend=%v thread=%q", model.backendID, model.State.ThreadID)
	}

	// A voice conversation that is starting but has no thread yet is not a call
	// Rust would block on (`voice_owner_thread_id` requires a thread id).
	model.VoiceConversation.ResetVoiceConversation()
	decision, notice, complete = model.applySessionSelection(backendSwitchSelection(owner))
	if decision != nil || complete || notice != "" || model.pendingBackendSwitch == nil {
		t.Fatalf("after ending the call: decision=%#v notice=%q complete=%v", decision, notice, complete)
	}
}
