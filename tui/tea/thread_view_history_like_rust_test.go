package tea

// Rust parity: codex-rs/tui/src/app/view_history.rs (#65808). The focused
// ThreadView owns retained-transcript edits; the Model only applies the overlay,
// inline-transcript, and frame refreshes the edit requested. These regressions
// pin the edit surface and the immediate overlay synchronization that used to
// wait for the next draw.

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

func newThreadViewTestModel(messages ...codextui.Message) *Model {
	state := codextui.NewState(nil)
	state.Messages = append(state.Messages, messages...)
	model := NewModel(state, Options{Width: 80, Height: 24})
	model.overlay = chatwidget.NewTranscriptOverlay(80, 24, "stale overlay")
	model.overlayTranscript = true
	return model
}

// TestThreadViewInsertHistoryCellUpdatesOverlayLikeRust mirrors Rust #65808:
// append_history_cell inserts the cell into the overlay in the same edit that
// retains it, so an open transcript never trails the retained cells.
func TestThreadViewInsertHistoryCellUpdatesOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel(codextui.Message{Role: codextui.RoleHistory, Text: "existing row"})
	model.applyHistoryCell(historycell.NewInfoEvent("inserted by ThreadView", ""))

	if len(model.State.Messages) != 2 {
		t.Fatalf("messages = %#v, want the retained cell appended", model.State.Messages)
	}
	if got := model.State.Messages[1].Text; !strings.Contains(got, "inserted by ThreadView") {
		t.Fatalf("retained cell text = %q", got)
	}
	if got := model.overlay.Content(); !strings.Contains(got, "inserted by ThreadView") {
		t.Fatalf("overlay did not follow the retained cell:\n%s", got)
	}
}

// TestThreadViewApplyHistoryCellMergesStartupWarningsLikeRust pins the unified
// insert_history_cell path: a startup-warnings cell delivered through the
// ordinary apply path still coalesces into the single retained warnings entry.
func TestThreadViewApplyHistoryCellMergesStartupWarningsLikeRust(t *testing.T) {
	model := newThreadViewTestModel()
	model.applyHistoryCell(historycell.NewStartupWarnings([]string{"first startup warning"}))

	if len(model.State.Messages) != 1 {
		t.Fatalf("messages = %#v, want one retained warnings entry", model.State.Messages)
	}
	index := model.Transcript.startupWarningsIndex
	if index != 0 {
		t.Fatalf("startup warnings index = %d", index)
	}
	if got := model.State.Messages[index].TranscriptText; !strings.Contains(got, "first startup warning") {
		t.Fatalf("retained warnings transcript = %q", got)
	}
	if got := model.overlay.Content(); !strings.Contains(got, "first startup warning") {
		t.Fatalf("overlay did not follow the merged warning:\n%s", got)
	}
}

// TestThreadViewStartupWarningsMergeRefreshesRetainedCellAndOverlayLikeRust
// mirrors Rust #65808 merge_startup_warnings: later diagnostics replace the one
// retained entry instead of appending rows, and the overlay tracks the edit.
func TestThreadViewStartupWarningsMergeRefreshesRetainedCellAndOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel(codextui.Message{Role: codextui.RoleHistory, Text: "splash"})
	model.sessionHeaderShown = true
	model.mergeStartupWarnings(historycell.NewStartupWarnings([]string{"first warning"}))
	index := model.Transcript.startupWarningsIndex
	if index != 1 {
		t.Fatalf("warnings entry = %d, want directly below the session header", index)
	}
	model.mergeStartupWarnings(historycell.NewStartupWarnings([]string{"second warning"}))

	if len(model.State.Messages) != 2 {
		t.Fatalf("messages = %#v, want the splash and one merged warning entry", model.State.Messages)
	}
	entry := model.State.Messages[model.Transcript.startupWarningsIndex]
	for _, want := range []string{"first warning", "second warning"} {
		if !strings.Contains(entry.TranscriptText, want) {
			t.Fatalf("retained warnings transcript missing %q: %q", want, entry.TranscriptText)
		}
	}
	content := model.overlay.Content()
	for _, want := range []string{"first warning", "second warning"} {
		if !strings.Contains(content, want) {
			t.Fatalf("overlay missing %q after merge:\n%s", want, content)
		}
	}
}

// Synthetic history insertions can happen before the retained warnings row
// after startup. ThreadView must move its cursor with the row so a later merge
// replaces the warnings rather than the newly inserted lineage event.
func TestThreadViewStartupWarningsCursorSurvivesEarlierInsertLikeRust(t *testing.T) {
	model := newThreadViewTestModel(codextui.Message{Role: codextui.RoleHistory, Text: "splash"})
	model.sessionHeaderShown = true
	model.State.ThreadID = "child"
	model.mergeStartupWarnings(historycell.NewStartupWarnings([]string{"first warning"}))
	model.insertThreadLineageFor("child", "parent", "Parent")
	model.mergeStartupWarnings(historycell.NewStartupWarnings([]string{"second warning"}))

	if model.Transcript.startupWarningsIndex != 2 || len(model.State.Messages) != 3 {
		t.Fatalf("warning cursor/messages = %d/%#v", model.Transcript.startupWarningsIndex, model.State.Messages)
	}
	if got := model.State.Messages[0].Text; !strings.Contains(strings.ToLower(got), "forked") {
		t.Fatalf("lineage row was replaced: %#v", model.State.Messages)
	}
	warnings := model.State.Messages[2].TranscriptText
	if !strings.Contains(warnings, "first warning") || !strings.Contains(warnings, "second warning") {
		t.Fatalf("merged warnings = %q", warnings)
	}
}

func TestThreadViewSyntheticCursorsTrackHistoryRemovalLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{Text: "before"}, {Text: "warnings"}, {Text: "retry"}}
	view := ThreadView{startupWarningsIndex: 1, retryMessageIndex: 2}
	if !view.removeHistoryEntryAt(state, 0) || view.startupWarningsIndex != 0 || view.retryMessageIndex != 1 {
		t.Fatalf("cursors after earlier removal = warnings:%d retry:%d", view.startupWarningsIndex, view.retryMessageIndex)
	}
	if !view.removeHistoryEntryAt(state, 0) || view.startupWarningsIndex != -1 || view.retryMessageIndex != 0 {
		t.Fatalf("cursors after warning removal = warnings:%d retry:%d", view.startupWarningsIndex, view.retryMessageIndex)
	}
}

// TestThreadViewProposedPlanCompletionReplacesEntryAndOverlayLikeRust mirrors
// Rust #65808 ConsolidateProposedPlan: the completed plan replaces the streamed
// entry at its original slot and the overlay regroups around it.
func TestThreadViewProposedPlanCompletionReplacesEntryAndOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel()
	model.applyProposedPlanDelta(&protocol.Delta{ItemID: "plan-1", Text: "draft plan"})
	if len(model.State.Messages) != 1 {
		t.Fatalf("streamed plan messages = %#v", model.State.Messages)
	}
	model.applyHistoryCell(historycell.NewInfoEvent("later row", ""))
	model.completeProposedPlan(&protocol.ThreadItem{ID: "plan-1", Text: "final plan"})

	if len(model.State.Messages) != 2 {
		t.Fatalf("messages = %#v, want the consolidated plan and the later row", model.State.Messages)
	}
	if got := model.State.Messages[0].Text; !strings.Contains(got, "final plan") || strings.Contains(got, "draft plan") {
		t.Fatalf("consolidated plan = %q", got)
	}
	if got := model.State.Messages[1].Text; !strings.Contains(got, "later row") {
		t.Fatalf("later row moved: %#v", model.State.Messages)
	}
	content := model.overlay.Content()
	if !strings.Contains(content, "final plan") || strings.Contains(content, "draft plan") {
		t.Fatalf("overlay plan = \n%s", content)
	}
}

// TestThreadViewCorrectedFlushedReplyKeepsPositionAndRefreshesOverlayLikeRust
// mirrors Rust #65808 CorrectFlushedAgentMessage: the corrected reply replaces
// the flushed item at its retained position, stale fragments are dropped, and
// the overlay sees the correction immediately.
func TestThreadViewCorrectedFlushedReplyKeepsPositionAndRefreshesOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel(
		codextui.Message{Role: codextui.RoleUser, Text: "hello"},
		codextui.Message{Role: codextui.RoleAssistant, Text: "flushed partial", ItemID: "item-1"},
		codextui.Message{Role: codextui.RoleHistory, Text: "command output"},
		codextui.Message{Role: codextui.RoleAssistant, Text: "resumed partial", ItemID: "item-1"},
		codextui.Message{Role: codextui.RoleAssistant, Text: "later reply", ItemID: "item-2"},
	)
	model.mergeAssistantFinalForItem("item-1", "corrected final answer")

	if len(model.State.Messages) != 4 {
		t.Fatalf("messages = %#v, want the stale fragment removed", model.State.Messages)
	}
	if got := model.State.Messages[1]; got.Text != "corrected final answer" || got.ItemID != "item-1" {
		t.Fatalf("corrected reply = %#v, want the original position", got)
	}
	if got := model.State.Messages[2].Text; got != "command output" {
		t.Fatalf("tool row moved: %#v", model.State.Messages[2])
	}
	if got := model.State.Messages[3].Text; got != "later reply" {
		t.Fatalf("later reply moved: %#v", model.State.Messages[3])
	}
	content := model.overlay.Content()
	if !strings.Contains(content, "corrected final answer") || strings.Contains(content, "flushed partial") || strings.Contains(content, "resumed partial") {
		t.Fatalf("overlay after correction = \n%s", content)
	}
}

// TestThreadViewConsolidateAgentMessageReplacesStreamAndOverlayLikeRust
// mirrors Rust #65808 ConsolidateAgentMessage: the canonical reply replaces the
// provisional streamed cell at its retained position and the overlay sees the
// consolidated text without waiting for the next draw.
func TestThreadViewConsolidateAgentMessageReplacesStreamAndOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel(codextui.Message{Role: codextui.RoleUser, Text: "hello"})
	model.appendAssistantDelta("item-1", "provisional ")
	model.mergeAssistantFinal("provisional canonical answer")

	if len(model.State.Messages) != 2 {
		t.Fatalf("messages = %#v, want the consolidated reply only", model.State.Messages)
	}
	entry := model.State.Messages[1]
	if entry.Text != "provisional canonical answer" || entry.ItemID != "item-1" {
		t.Fatalf("consolidated reply = %#v", entry)
	}
	content := model.overlay.Content()
	if !strings.Contains(content, "provisional canonical answer") {
		t.Fatalf("overlay after consolidation = \n%s", content)
	}
}

// TestThreadViewBackgroundCommandCompletionRefreshesOverlayLikeRust mirrors
// Rust #65808 complete_background_command: the completed result replaces the
// retained launch group and the overlay follows the replacement cell.
func TestThreadViewBackgroundCommandCompletionRefreshesOverlayLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.ThreadID = "thread-1"
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24})
	model.overlay = chatwidget.NewTranscriptOverlay(80, 24, "stale overlay")
	model.overlayTranscript = true
	actions := []protocol.CommandAction{{Type: "unknown", Command: "sleep 20"}}

	started := backgroundCommandItem("slow", "sleep 20", "", nil, "in_progress", actions)
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(started)})
	row := historyMessageIndexForActivity(state.Messages, "slow")
	if row < 0 {
		t.Fatalf("background launch is not visible: %#v", state.Messages)
	}
	exitCode := 0
	completed := backgroundCommandItem("slow", "sleep 20", "finished marker\n", &exitCode, "completed", actions)
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(completed)})

	if got := historyMessageIndexForActivity(state.Messages, "slow"); got != row {
		t.Fatalf("completed row = %d, want the original row %d", got, row)
	}
	content := model.overlay.Content()
	if !strings.Contains(content, "finished marker") || strings.Contains(content, "Running sleep 20") {
		t.Fatalf("overlay did not follow the completed command:\n%s", content)
	}
}

// TestThreadViewActivityGroupUpsertRefreshesOverlayLikeRust mirrors Rust #65808
// replace_activity_group: updating a completed command cell replaces its
// retained group in place and the overlay tracks the new revision.
func TestThreadViewActivityGroupUpsertRefreshesOverlayLikeRust(t *testing.T) {
	model := newThreadViewTestModel()
	index := model.upsertHistoryMessageWithActivity(
		-1,
		[]string{"Ran ls"},
		[]string{"Ran ls"},
		nil,
		codextui.ActivityDisclosure{},
	)
	if index != 0 || len(model.State.Messages) != 1 {
		t.Fatalf("launch group = index %d messages %#v", index, model.State.Messages)
	}
	index = model.upsertHistoryMessageWithActivity(
		index,
		[]string{"Ran ls", "  \u2514 completed output"},
		[]string{"Ran ls", "completed output"},
		nil,
		codextui.ActivityDisclosure{},
	)
	if index != 0 || len(model.State.Messages) != 1 {
		t.Fatalf("completed group = index %d messages %#v", index, model.State.Messages)
	}
	if got := model.State.Messages[0].Text; !strings.Contains(got, "completed output") {
		t.Fatalf("retained group = %q", got)
	}
	if got := model.overlay.Content(); !strings.Contains(got, "completed output") {
		t.Fatalf("overlay did not follow the activity group:\n%s", got)
	}
}
