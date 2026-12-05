package tea

// Rust parity: codex-rs/tui/src/app/thread_views.rs (#65785). The selected
// conversation's widget, transcript, scrollback, backtrack, recap, and skill
// warning state share one ThreadView lifetime. Binding that view to a server
// thread only updates its backend-qualified key; it must not replace the draft
// or history already in it.

import (
	"testing"

	codextui "codex_go/tui"
)

func newThreadViewsTestModel(t *testing.T) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	model := NewModel(state, Options{Width: 80, Height: 24})
	if got := model.activeThreadID(); got != "" {
		t.Fatalf("fresh view active thread = %q, want pending", got)
	}
	return model
}

// TestThreadViewsPendingBindingPreservesWidgetDraftAndHistoryLikeRust pins the
// central #65785 behavior: a view created before the server assigns a thread id
// keeps its composer draft, retained history, scroll position, and presentation
// state when it is bound to that thread.
func TestThreadViewsPendingBindingPreservesWidgetDraftAndHistoryLikeRust(t *testing.T) {
	model := newThreadViewsTestModel(t)
	model.composer.SetValue("unsent draft")
	model.State.AddHistoryLines([]string{"retained history"}, []string{"retained history"})
	model.transcript.Height = 1
	model.transcript.SetContent("first row\nsecond row\nthird row")
	model.transcript.SetYOffset(1)
	model.activityFollow = false
	model.transcriptUnseenActivity = true
	model.backtrack.BaseThreadID = "pending-task"
	model.backtrack.NthUserMessage = 2
	model.recap.CompletedTurns = 3
	model.recapInFlight = true
	model.recapLoadingIndex = 0
	warnings := model.skillLoadWarnings
	model.skillLoadWarningsComplete = true
	model.mainFind.editing = true
	model.mainFind.query = "needle"
	model.activityFocus.focusedIDs = []string{"call-1"}
	model.pinnedPrompt = pinnedPromptState{active: true, row: 4, promptLine: 2}
	model.followControlRow = 3
	model.followControlColumn = 7
	model.followControlWidth = 11
	model.followControlHover = true
	model.followControlPressed = true

	model.bindThreadView("server-thread-1")

	if got := model.activeThreadID(); got != "server-thread-1" {
		t.Fatalf("active thread after binding = %q", got)
	}
	key, ok := model.ThreadViews.currentKey()
	if !ok || key.threadID != "server-thread-1" || key.backendID != model.backendID {
		t.Fatalf("view key = %+v, ok=%v", key, ok)
	}
	if got := model.composerText(); got != "unsent draft" {
		t.Fatalf("composer draft after binding = %q", got)
	}
	if len(model.State.Messages) != 1 || model.State.Messages[0].Text != "retained history" {
		t.Fatalf("retained history after binding = %#v", model.State.Messages)
	}
	if model.transcript.YOffset != 1 || len(model.transcript.lines) != 3 {
		t.Fatalf("transcript scroll after binding = offset %d lines %#v", model.transcript.YOffset, model.transcript.lines)
	}
	if model.activityFollow || !model.transcriptUnseenActivity {
		t.Fatalf("follow state after binding = follow=%v unseen=%v", model.activityFollow, model.transcriptUnseenActivity)
	}
	if model.backtrack.BaseThreadID != "pending-task" || model.backtrack.NthUserMessage != 2 {
		t.Fatalf("backtrack state after binding = %+v", model.backtrack)
	}
	if model.recap.CompletedTurns != 3 || !model.recapInFlight || model.recapLoadingIndex != 0 {
		t.Fatalf("recap state after binding = %+v inFlight=%v loading=%d", model.recap, model.recapInFlight, model.recapLoadingIndex)
	}
	if model.skillLoadWarnings != warnings || !model.skillLoadWarningsComplete {
		t.Fatalf("skill warnings after binding = %p want %p complete=%v", model.skillLoadWarnings, warnings, model.skillLoadWarningsComplete)
	}
	if !model.mainFind.editing || model.mainFind.query != "needle" {
		t.Fatalf("find state after binding = %+v", model.mainFind)
	}
	if len(model.activityFocus.focusedIDs) != 1 || model.activityFocus.focusedIDs[0] != "call-1" {
		t.Fatalf("activity focus after binding = %#v", model.activityFocus)
	}
	if !model.pinnedPrompt.active || model.pinnedPrompt.row != 4 || model.pinnedPrompt.promptLine != 2 {
		t.Fatalf("pinned prompt after binding = %+v", model.pinnedPrompt)
	}
	if model.followControlRow != 3 || model.followControlColumn != 7 || model.followControlWidth != 11 ||
		!model.followControlHover || !model.followControlPressed {
		t.Fatalf("follow control after binding = (%d,%d,%d,%v,%v)",
			model.followControlRow, model.followControlColumn, model.followControlWidth,
			model.followControlHover, model.followControlPressed)
	}
}

// TestThreadViewsBackendQualifiedKeyUsesRecordedOwnerLikeRust covers the key
// half of #65785: a thread's recorded backend wins over the displayed backend,
// detaching preserves that selected backend, and a subsequent thread without a
// recorded owner inherits the pending view's backend.
func TestThreadViewsBackendQualifiedKeyUsesRecordedOwnerLikeRust(t *testing.T) {
	model := newThreadViewsTestModel(t)
	other := codextui.NewBackendID()
	if !model.noteThreadBackend("thread-b", other) {
		t.Fatal("thread backend ownership was not recorded")
	}
	model.bindThreadView("thread-b")
	key, ok := model.ThreadViews.currentKey()
	if !ok || key.threadID != "thread-b" || key.backendID != other {
		t.Fatalf("bound key = %+v, ok=%v, want recorded backend %s", key, ok, other)
	}
	model.bindThreadView("")
	if _, ok := model.ThreadViews.currentKey(); ok {
		t.Fatal("detached view still reports a bound thread key")
	}
	if model.ThreadViews.selected.backendID != other {
		t.Fatalf("pending address backend = %s, want selected backend %s", model.ThreadViews.selected.backendID, other)
	}

	model.bindThreadView("unrecorded")
	rebound, ok := model.ThreadViews.currentKey()
	if !ok || rebound.threadID != "unrecorded" || rebound.backendID != other {
		t.Fatalf("rebound key = %+v, ok=%v, want pending backend %s", rebound, ok, other)
	}
}

// TestThreadViewsCurrentThreadIDDerivesFromBoundKeyLikeRust pins the source of
// truth: a bound view key answers currentThreadID without consulting the state
// field, while an unbound view keeps the state fallback for embedders/tests.
func TestThreadViewsCurrentThreadIDDerivesFromBoundKeyLikeRust(t *testing.T) {
	model := newThreadViewsTestModel(t)
	model.State.ThreadID = "state-thread"
	model.bindThreadView("view-thread")
	if got := model.currentThreadID(); got != "view-thread" {
		t.Fatalf("currentThreadID = %q, want the bound view key", got)
	}
	model.bindThreadView("")
	if got := model.currentThreadID(); got != "state-thread" {
		t.Fatalf("currentThreadID after detach = %q, want the state fallback", got)
	}
}

// TestThreadViewsSwitchBindsServerThreadWithoutReplacingViewLikeRust covers the
// production switch path: attaching a server thread updates the key but keeps
// the draft and history that were already in the pending view.
func TestThreadViewsSwitchBindsServerThreadWithoutReplacingViewLikeRust(t *testing.T) {
	model := newThreadViewsTestModel(t)
	model.composer.SetValue("draft survives")
	model.State.AddHistoryLines([]string{"pre-bind history"}, nil)

	model.switchThreadID("thread-a")

	if model.State.ThreadID != "thread-a" || model.activeThreadID() != "thread-a" {
		t.Fatalf("thread ids after switch = state %q view %q", model.State.ThreadID, model.activeThreadID())
	}
	if got := model.currentThreadID(); got != "thread-a" {
		t.Fatalf("currentThreadID after switch = %q", got)
	}
	if got := model.composerText(); got != "draft survives" {
		t.Fatalf("draft after switch = %q", got)
	}
	if len(model.State.Messages) != 1 || model.State.Messages[0].Text != "pre-bind history" {
		t.Fatalf("history after switch = %#v", model.State.Messages)
	}
}

// TestThreadViewsResetReturnsPendingAndClearsPresentationLikeRust pins the
// replacement boundary: a reset widget detaches from its thread and drops the
// presentation state that must not leak into the next conversation.
func TestThreadViewsResetReturnsPendingAndClearsPresentationLikeRust(t *testing.T) {
	model := newThreadViewsTestModel(t)
	model.bindThreadView("thread-a")
	model.activityFollow = false
	model.transcriptUnseenActivity = true
	model.transcriptHistoryPartial = true
	model.transcriptSeenRevisionSet = true
	model.mainFind.editing = true
	model.activityFocus.focusedIDs = []string{"call-1"}

	model.resetThreadScopedState()

	if got := model.activeThreadID(); got != "" {
		t.Fatalf("active thread after reset = %q, want pending", got)
	}
	if model.ThreadViews.selected.backendID != model.backendID || model.ThreadViews.selected.bound {
		t.Fatalf("reset address = %+v", model.ThreadViews.selected)
	}
	if !model.activityFollow || model.transcriptUnseenActivity || model.transcriptHistoryPartial || model.transcriptSeenRevisionSet {
		t.Fatalf("transcript follow state after reset = follow=%v unseen=%v partial=%v seenSet=%v",
			model.activityFollow, model.transcriptUnseenActivity, model.transcriptHistoryPartial, model.transcriptSeenRevisionSet)
	}
	if model.mainFind.active() || len(model.activityFocus.focusedIDs) != 0 {
		t.Fatalf("presentation state after reset = find=%v focus=%v",
			model.mainFind.active(), model.activityFocus.focusedIDs)
	}
}
