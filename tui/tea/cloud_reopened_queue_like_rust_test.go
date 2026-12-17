package tea

import (
	"testing"

	"codex_go/appserver"
	"codex_go/tui/keymsg"
)

// Rust #68767: reopening a disconnected Cloud thread checks the turn that owned
// restored input. A steer whose turn was interrupted is kept for review, a
// steer for a newer running turn waits for its receipt, and neither is retried
// or sent automatically.
func TestReopenedCloudThreadReconcilesInterruptedInputLikeRust(t *testing.T) {
	model := newPendingSteerModel(t, "thread-cloud", nil)
	model.currentTurnID = "turn-old"
	oldSteer := submitPendingSteer(t, model, "unconfirmed old steer")
	model.queued = []queuedSubmission{{
		Request:     SubmitRequest{Prompt: "follow-up", ClientID: "follow-up-id"},
		OwnerTurnID: "turn-old",
	}}
	model.currentTurnID = "turn-new"
	newSteer := submitPendingSteer(t, model, "steer for the new turn")

	model.applyResumeResponse("thread-cloud", SessionResumeResponse{
		Status: "idle",
		Turns: []SessionResumeTurn{
			{ID: "turn-old", Status: string(appserver.TurnStatusInterrupted)},
			{ID: "turn-new", Status: string(appserver.TurnStatusInProgress)},
		},
	})

	if len(model.queued) != 2 {
		t.Fatalf("queued = %#v, want the recovered steer and the follow-up", model.queued)
	}
	if model.queued[0].Request.ClientID != oldSteer || !model.queued[0].ProtectDraftOnRecall {
		t.Fatalf("recovered steer = %#v, want client id %q protected for review", model.queued[0], oldSteer)
	}
	if model.queued[1].Request.ClientID != "follow-up-id" || !model.queued[1].ProtectDraftOnRecall {
		t.Fatalf("follow-up = %#v, want the interrupted turn's follow-up protected", model.queued[1])
	}
	if len(model.pendingSteers) != 1 || model.pendingSteers[0].ID != newSteer || !model.pendingSteers[0].NeedsConfirmation {
		t.Fatalf("pending steers = %#v, want the newer turn's steer awaiting a receipt", model.pendingSteers)
	}
	if cmd := model.submitNextQueued(); cmd != nil {
		t.Fatal("recovered input was submitted automatically")
	}
}

// A newer turn that is already running must not protect input owned by it.
func TestReopenedCloudThreadLeavesRunningTurnInputAloneLikeRust(t *testing.T) {
	model := newPendingSteerModel(t, "thread-cloud", nil)
	model.currentTurnID = "turn-new"
	model.queued = []queuedSubmission{{
		Request:     SubmitRequest{Prompt: "follow-up", ClientID: "follow-up-id"},
		OwnerTurnID: "turn-new",
	}}
	model.applyResumeResponse("thread-cloud", SessionResumeResponse{
		Status: "running",
		Turns:  []SessionResumeTurn{{ID: "turn-new", Status: string(appserver.TurnStatusInProgress)}},
	})
	if model.queued[0].ProtectDraftOnRecall {
		t.Fatal("input owned by a running turn was protected as interrupted")
	}
}

// Recovered input cannot overwrite a live draft when recalled for editing.
func TestRecoveredQueuedInputDoesNotOverwriteDraftLikeRust(t *testing.T) {
	model := newPendingSteerModel(t, "thread-cloud", nil)
	model.queued = []queuedSubmission{{
		Request:              SubmitRequest{Prompt: "recovered prompt", ClientID: "recovered-id"},
		ProtectDraftOnRecall: true,
	}}
	model.composer.SetValue("live draft")
	if !model.applyEditQueuedMessageKey(keymsg.KeyMsg{Type: keymsg.KeyShiftLeft}, "shift-left") {
		t.Fatal("recovered recall key was not consumed")
	}
	if got := model.composer.Value(); got != "live draft" {
		t.Fatalf("composer = %q, want the live draft preserved", got)
	}
	if len(model.queued) != 1 {
		t.Fatalf("queued = %#v, want the recovered input kept", model.queued)
	}
	if model.notice == "" {
		t.Fatal("draft protection did not explain why the recall was refused")
	}
}
