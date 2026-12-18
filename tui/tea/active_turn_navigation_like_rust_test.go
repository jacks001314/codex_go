package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust #68939: /new and named /resume wait until turn.started proves that the
// previous submission is no longer waiting for dispatch. Once it does, they
// leave the running thread and consume the draft.
func TestSessionCommandsLeaveRunningThreadAfterTurnStartsLikeRust(t *testing.T) {
	for _, testCase := range []string{"/new", "/new named", "/resume named"} {
		t.Run(testCase, func(t *testing.T) {
			state := codextui.NewState(nil)
			state.SetThreadID("thread-source")
			state.CWD = `D:\repo`
			model := NewModel(state, Options{})
			model.userTurnPendingStart = true
			model.State.SetStatus("running")
			typeText(t, model, testCase)
			model.Update(key(keymsg.KeyEnter))
			if got := model.composerText(); got != testCase {
				t.Fatalf("pending draft = %q, want %q", got, testCase)
			}
			model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
			model.Update(key(keymsg.KeyEnter))
			if got := model.composerText(); got != "" {
				t.Fatalf("composer after dispatch = %q, want cleared", got)
			}
		})
	}
}

func TestNamedResumeLeavesRunningThreadLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("current")
	var selected []codextui.SessionSelection
	model := NewModel(state, Options{
		SessionPickerItems: []codextui.SessionSummary{{ThreadID: "target", Title: "named"}},
		OnResumeSession: func(selection codextui.SessionSelection) (SessionResumeResponse, error) {
			selected = append(selected, selection)
			return SessionResumeResponse{Status: "idle"}, nil
		},
	})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	typeText(t, model, "/resume named")
	model.Update(key(keymsg.KeyEnter))
	if len(selected) != 1 || selected[0].Target.ThreadID != "target" {
		t.Fatalf("resume selections = %#v", selected)
	}
	if model.State.ThreadID != "target" {
		t.Fatalf("thread = %q, want target", model.State.ThreadID)
	}
}

// Rust #68939: the bare /resume picker is still disabled while an agent turn
// runs. MCP startup alone does not own a turn and must keep the picker usable.
func TestBareResumePickerBlockedOnlyForStartedTurnLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("current")
	model := NewModel(state, Options{
		SessionPickerItems: []codextui.SessionSummary{{ThreadID: "target", Title: "named"}},
	})
	model.mcpStartupActive = true
	typeText(t, model, "/resume")
	model.Update(key(keymsg.KeyEnter))
	if model.modal == nil || model.modal.sessionPicker == nil {
		t.Fatalf("/resume picker did not open during MCP startup: %#v", model.modal)
	}
	model.modal = nil
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	typeText(t, model, "/resume")
	model.Update(key(keymsg.KeyEnter))
	if model.modal != nil {
		t.Fatalf("/resume picker opened during an active turn: %#v", model.modal)
	}
	if got := model.composerText(); got != "/resume" {
		t.Fatalf("rejected draft = %q, want /resume", got)
	}
}

// Rust #68939: the create-worktree row is disabled for pending or running
// user work, while the command itself can still switch to the current checkout.
func TestCheckoutPickerDisablesWorktreeCreationDuringTurnLikeRust(t *testing.T) {
	model := newSessionCheckoutModel(t, Options{
		WorktreesEnabled:        true,
		LocalWorktreeOperations: true,
	})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	model.showSessionCheckoutPicker(managedWorktreeModeNew, "named")
	if model.modal == nil || len(model.modal.options) != 2 {
		t.Fatalf("checkout picker = %#v", model.modal)
	}
	create := model.modal.options[1]
	if !create.Disabled || create.DisabledReason != "Reopen this menu after the turn ends" {
		t.Fatalf("create option = %#v", create)
	}
	model.Update(key(keymsg.KeyEnter))
	if model.modal != nil {
		t.Fatalf("current-checkout choice did not dispatch: %#v", model.modal)
	}
}

// Rust #68939: a picker opened during a turn owns the queued-input handoff.
// Finishing the turn must leave the queued prompt parked while the picker is
// visible; closing the picker releases it only after the view is gone.
func TestPickerHoldPausesQueuedInputUntilClosedLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-source")
	var submitted []SubmitRequest
	model := NewModel(state, Options{
		SessionPickerItems: []codextui.SessionSummary{{ThreadID: "thread-source", Title: "source"}},
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	model.queued = []queuedSubmission{{Request: SubmitRequest{Prompt: "waiting"}}}
	model.openSessionPicker(codextui.SessionPickerResume)
	if !model.pickerQueueHold {
		t.Fatal("opening a session picker during a turn must hold the queue")
	}
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	if len(model.queued) != 1 || len(submitted) != 0 {
		t.Fatalf("queued input ran underneath the picker: queued=%d submitted=%d", len(model.queued), len(submitted))
	}
	model.Update(key(keymsg.KeyEsc))
	if len(submitted) != 1 {
		t.Fatalf("closing the picker did not submit queued input: hold=%v queued=%d", model.pickerQueueHold, len(model.queued))
	}
	if len(submitted) != 1 || submitted[0].Prompt != "waiting" {
		t.Fatalf("submitted after picker close = %#v", submitted)
	}
}

// Rust #68939: when resume needs a directory choice, a running source keeps
// the thread and approvals live. The resolved id is queued and retried after
// the source turn ends, even if the title has since changed.
func TestNamedResumeCWDWaitsForTurnAndRetriesByIdLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("source")
	state.CWD = `D:\current`
	var resumed []codextui.SessionSelection
	model := NewModel(state, Options{
		SessionPickerCWD: `D:\current`,
		SessionPickerItems: []codextui.SessionSummary{{
			ThreadID: "target-id", Title: "named", CWD: `D:\other`,
		}},
		OnResumeSession: func(selection codextui.SessionSelection) (SessionResumeResponse, error) {
			resumed = append(resumed, selection)
			return SessionResumeResponse{Status: "idle"}, nil
		},
	})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	typeText(t, model, "/resume named")
	model.Update(key(keymsg.KeyEnter))
	if model.State.ThreadID != "source" {
		t.Fatalf("running source switched immediately: %q", model.State.ThreadID)
	}
	if len(resumed) != 0 {
		t.Fatalf("resume ran before turn end: %#v", resumed)
	}
	if len(model.queued) != 1 || model.queued[0].Request.Prompt != "/resume target-id" {
		t.Fatalf("deferred resume queue = %#v", model.queued)
	}
	model.sessionItems[0].Title = "renamed"
	// Approval handling remains available on the current thread.
	model.openModal(ModalRequestMsg{ID: "approval", Kind: ModalKindApproval, Title: "Allow?"})
	if model.modal == nil || model.modal.kind != ModalKindApproval {
		t.Fatalf("approval unavailable on the source thread: %#v", model.modal)
	}
	model.modal = nil
	_, cmd := model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	runTeaCmd(t, model, cmd)
	if model.modal == nil || model.modal.id != resumeCWDPromptID {
		t.Fatalf("queued retry did not reach the directory prompt: modal=%#v", model.modal)
	}
	model.respondModal(false)
	if len(resumed) != 1 || resumed[0].Target.ThreadID != "target-id" {
		t.Fatalf("resume retry after turn ended = %#v", resumed)
	}
	if model.State.ThreadID != "target-id" {
		t.Fatalf("switched thread = %q, want target-id", model.State.ThreadID)
	}
}

// Rust #68939: settings menus can open and close while a turn runs without
// interrupting it. /vim changes only composer mode and emits no core op.
func TestSettingsMenusOpenAndCloseDuringTurnLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("source")
	interrupts := 0
	model := NewModel(state, Options{OnInterrupt: func() bubbletea.Cmd {
		interrupts++
		return nil
	}})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	for _, command := range []string{"/keymap", "/config", "/theme", "/tui", "/experimental"} {
		typeText(t, model, command)
		model.Update(key(keymsg.KeyEnter))
		if model.modal == nil {
			t.Fatalf("%s did not open a settings menu", command)
		}
		// The panel opening owns the same keypress/release transition guard as
		// interactive input; send Esc after releasing that opening key.
		model.activationKeyGuard = nil
		model.Update(key(keymsg.KeyEsc))
		if model.modal != nil {
			t.Fatalf("%s did not close with Esc: modal=%#v", command, model.modal)
		}
	}
	typeText(t, model, "/vim")
	model.Update(key(keymsg.KeyEnter))
	if !model.vimMode || model.State.Status != "running" || interrupts != 0 {
		t.Fatalf("/vim changed turn state: vim=%v status=%q interrupts=%d", model.vimMode, model.State.Status, interrupts)
	}
}
