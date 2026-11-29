package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
	mousemsg "codex_go/tui/mousemsg"
)

// Rust #64055 reserves a trailing hide target after the add button. A matched
// click hides the pane without forgetting its selected side chat, then the
// collapsed header restores that same chat.
func TestSidebarMouseHideAndRestoreSideChatLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	first := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
	model.registerSidebarTab(first)
	if cmd := model.activateRetainedSideConversation(first, ""); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	view := ansi.Strip(model.viewString())
	if !strings.Contains(strings.Split(view, "\n")[0], "›") {
		t.Fatalf("expanded sidebar header has no hide control:\n%s", view)
	}

	originX, left, right, _, ok := model.sidePaneLayoutInWorkspace()
	if !ok || right < 3 {
		t.Fatalf("split layout unavailable: left=%d right=%d ok=%t", left, right, ok)
	}
	hideX := originX + left + sideWorkspaceDividerWidth + right - 2
	handled, cmd := clickSidebarPane(t, model, mousemsg.MouseButtonLeft, hideX, model.sidebarTabStripTop)
	if !handled {
		t.Fatal("hide control click was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.activeSide != first || first.ShowingSide || model.State.ThreadID != "parent-a" {
		t.Fatalf("hidden chat state: active=%#v showing=%t thread=%q", model.activeSide, first.ShowingSide, model.State.ThreadID)
	}

	collapsed := ansi.Strip(model.viewString())
	if !strings.Contains(strings.Split(collapsed, "\n")[0], "‹") {
		t.Fatalf("collapsed conversation has no restore control:\n%s", collapsed)
	}
	restoreX := model.width - 3
	handled, cmd = clickSidebarPane(t, model, mousemsg.MouseButtonLeft, restoreX, 0)
	if !handled {
		t.Fatal("restore control click was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.activeSide != first || !first.ShowingSide || model.State.ThreadID != "side-1" {
		t.Fatalf("restored chat state: active=%#v showing=%t thread=%q", model.activeSide, first.ShowingSide, model.State.ThreadID)
	}
}

// Rust sidebar_chooser_available rejects a caller-owned conversation inset,
// because the host rather than the TUI owns the surrounding pointer surface.
func TestSidebarRestoreSuppressedInsideConversationInsetLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.activeSide = &activeSideConversation{
		ParentThreadID: "parent-a",
		SideThreadID:   "side-1",
	}
	model.sidebarHidden = true
	inset := ConversationRect{X: 7, Y: 3, Width: 40, Height: 12}
	model.conversationInset = &inset

	view := ansi.Strip(model.viewString())
	if model.sidebarRestoreRow >= 0 || strings.Contains(view, "‹") {
		t.Fatalf("inset conversation exposed restore row=%d:\n%s", model.sidebarRestoreRow, view)
	}
}

// The restore header owns a row above the transcript. The transcript viewport
// must shrink by that row instead of painting one extra line past the frame.
func TestSidebarRestoreHeaderReservesTranscriptRowLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.activeSide = &activeSideConversation{
		ParentThreadID: "parent-a",
		SideThreadID:   "side-1",
	}
	model.activeSide.ShowingSide = false
	model.sidebarHidden = false
	withoutHeader := model.transcriptHeightForLayout()

	model.sidebarHidden = true
	_ = model.viewString()
	if got, want := model.transcript.Height, max(withoutHeader-1, 0); got != want {
		t.Fatalf("transcript height with restore header = %d, want %d", got, want)
	}
}

// SidebarInputState includes the pane focus in Rust. Hidden and visible frames
// therefore cannot validate the same captured pointer press.
func TestSidebarInputStateDistinguishesHiddenPaneLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.activeSide = &activeSideConversation{
		ParentThreadID: "parent-a",
		SideThreadID:   "side-1",
		ShowingSide:    false,
	}
	visible := model.sidebarInputStateFor()
	model.sidebarHidden = true
	hidden := model.sidebarInputStateFor()
	if visible == hidden {
		t.Fatal("hidden and visible sidebar frames have identical input state")
	}
}

func TestSidebarHideRestoreKeepsChooserSelectionAndScrollLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	for index := range 30 {
		model.sidebarChoices = append(model.sidebarChoices, SideChatChoice{
			ThreadID: "saved-" + string(rune('a'+index)),
			Name:     "Saved chat",
		})
	}
	model.sidebarChoice = 8
	model.transcript.Height = 12
	model.wheelScrollSidebarChooser(4)
	choice, scroll := model.sidebarChoice, model.sidebarChooserScroll

	model.hideSidebar()
	if !model.sidebarHidden || model.sidebarChooserVisible() {
		t.Fatalf("chooser hide state hidden=%t visible=%t", model.sidebarHidden, model.sidebarChooserVisible())
	}
	model.restoreSidebar()
	if !model.sidebarChooserVisible() || !model.sidebarChooserFocused {
		t.Fatalf("chooser restore visible=%t focused=%t", model.sidebarChooserVisible(), model.sidebarChooserFocused)
	}
	if model.sidebarChoice != choice || model.sidebarChooserScroll != scroll {
		t.Fatalf("chooser restored choice=%d scroll=%#v, want %d %#v", model.sidebarChoice, model.sidebarChooserScroll, choice, scroll)
	}
}

func TestSidebarHideRestoreKeepsDocumentStateLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	tab := openDocumentTabAt(t, model, SidebarDocumentView{
		Path: "/workspace/guide.md",
		Text: strings.Repeat("guide line\n", 80),
	})
	tab.Scroll = 17
	model.beginSidebarDocumentFind(tab)
	model.pasteSidebarDocumentFind(tab, "guide")
	scroll := tab.Scroll

	model.hideSidebar()
	if !model.sidebarHidden || model.sidebarDocumentVisible() {
		t.Fatalf("document hide state hidden=%t visible=%t", model.sidebarHidden, model.sidebarDocumentVisible())
	}
	model.restoreSidebar()
	if model.sidebarDocumentActiveTab() != tab || !model.sidebarDocumentVisible() {
		t.Fatalf("restored document tab=%p visible=%t, want %p", model.sidebarDocumentActiveTab(), model.sidebarDocumentVisible(), tab)
	}
	if tab.Scroll != scroll || tab.Find.query != "guide" || !tab.Find.editing {
		t.Fatalf("restored document scroll=%d find=%#v", tab.Scroll, tab.Find)
	}
}

func TestSidebarNarrowConversationPaintsRestoreLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	side := &activeSideConversation{
		ParentThreadID: "parent-a",
		SideThreadID:   "side-1",
		ShowingSide:    true,
	}
	model.activeSide = side
	model.registerSidebarTab(side)
	model.applyLayoutSize(sideWorkspaceMinWidth-1, model.height)

	view := ansi.Strip(model.viewString())
	if model.sidebarRestoreRow < 0 || !strings.Contains(strings.Split(view, "\n")[0], "‹") {
		t.Fatalf("narrow retained pane has no restore target row=%d:\n%s", model.sidebarRestoreRow, view)
	}
}

func TestSidebarHideRestoreKeepsParentReadingPositionLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	parentMessages := make([]codextui.Message, 0, 80)
	sideMessages := make([]codextui.Message, 0, 80)
	for index := range 80 {
		parentMessages = append(parentMessages, codextui.Message{Role: codextui.RoleAssistant, Text: "parent transcript row " + string(rune('a'+index%26))})
		sideMessages = append(sideMessages, codextui.Message{Role: codextui.RoleAssistant, Text: "side transcript row " + string(rune('a'+index%26))})
	}
	side := &activeSideConversation{
		ParentThreadID:         "parent-a",
		SideThreadID:           "side-1",
		ParentMessages:         parentMessages,
		SideMessages:           sideMessages,
		ShowingSide:            true,
		ParentScroll:           7,
		ParentInteractionSaved: true,
	}
	model.activeSide = side
	model.registerSidebarTab(side)
	model.State.ThreadID = side.SideThreadID
	model.State.Messages = append([]codextui.Message(nil), side.SideMessages...)
	model.State.BumpMessagesRevision()
	model.refreshTranscript()
	model.activityFollow = false
	model.transcript.SetYOffset(13)

	model.hideSidebar()
	if model.State.ThreadID != side.ParentThreadID || model.transcript.YOffset != 7 {
		t.Fatalf("hidden pane parent thread=%q scroll=%d lines=%d height=%d max=%d parent=%d/%t side=%d/%t",
			model.State.ThreadID, model.transcript.YOffset, len(model.transcript.lines), model.transcript.Height,
			model.transcript.maxYOffset(), side.ParentScroll, side.ParentInteractionSaved,
			side.SideScroll, side.SideInteractionSaved)
	}
	model.restoreSidebar()
	if model.State.ThreadID != side.SideThreadID || model.transcript.YOffset != 13 {
		t.Fatalf("restored side thread=%q scroll=%d lines=%d height=%d max=%d parent=%d/%t side=%d/%t",
			model.State.ThreadID, model.transcript.YOffset, len(model.transcript.lines), model.transcript.Height,
			model.transcript.maxYOffset(), side.ParentScroll, side.ParentInteractionSaved,
			side.SideScroll, side.SideInteractionSaved)
	}
	if side.ParentScroll != 7 || !side.ParentInteractionSaved {
		t.Fatalf("parent reading position changed to %d saved=%t", side.ParentScroll, side.ParentInteractionSaved)
	}
}

func TestSidebarRestoreSuppressedByConversationOwnersLikeRust(t *testing.T) {
	newHidden := func() *Model {
		model, _ := newSidebarTabsModel(t)
		model.activeSide = &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
		model.sidebarHidden = true
		return model
	}
	tests := []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "modal", mutate: func(model *Model) { model.modal = &modalState{} }},
		{name: "popup", mutate: func(model *Model) { model.slashPopup.Active = true }},
		{name: "overlay", mutate: func(model *Model) { model.overlay = &chatwidget.TranscriptOverlay{} }},
		{name: "offline", mutate: func(model *Model) { model.appServerDisconnected = true }},
		{name: "external editor", mutate: func(model *Model) { model.editorActive = true }},
		{name: "sandbox setup", mutate: func(model *Model) { model.windowsSandboxSetupActive = true }},
		{name: "review", mutate: func(model *Model) { model.reviewState.IsReviewMode = true }},
		{name: "external writer", mutate: func(model *Model) { model.readOnlyThread = true }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newHidden()
			test.mutate(model)
			if model.sidebarRestoreAvailable() {
				t.Fatal("conversation owner left restore available")
			}
			_ = model.viewString()
			if model.sidebarRestoreRow >= 0 {
				t.Fatalf("conversation owner painted restore row %d", model.sidebarRestoreRow)
			}
		})
	}
}

func TestSidebarVisibilityControlsRequirePrimaryMatchingClickLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	side := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
	model.activeSide = side
	model.registerSidebarTab(side)
	_ = model.viewString()
	originX, left, right, _, ok := model.sidePaneLayoutInWorkspace()
	if !ok {
		t.Fatal("split layout unavailable")
	}
	hideX := originX + left + sideWorkspaceDividerWidth + right - 2
	if handled, cmd := clickSidebarPane(t, model, mousemsg.MouseButtonMiddle, hideX, model.sidebarTabStripTop); !handled {
		t.Fatal("middle hide click was not consumed")
	} else {
		runTeaCmd(t, model, cmd)
	}
	if model.sidebarHidden {
		t.Fatal("middle click hid the sidebar")
	}

	press := mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: hideX, Y: model.sidebarTabStripTop}
	if handled, _ := model.handleSidePaneMouse(press); !handled || model.sidebarPress == nil {
		t.Fatalf("hide press handled=%t capture=%#v", handled, model.sidebarPress)
	}
	model.sidebarHidden = true
	release := press
	release.Action = mousemsg.MouseActionRelease
	if handled, cmd := model.handleSidePaneMouse(release); !handled {
		t.Fatal("stale hide release was not consumed")
	} else {
		runTeaCmd(t, model, cmd)
	}
	if model.sidebarPress != nil {
		t.Fatal("stale hide release kept its capture")
	}

	_ = model.viewString()
	restoreX := model.sidebarRestoreStart + 1
	if handled, cmd := clickSidebarPane(t, model, mousemsg.MouseButtonMiddle, restoreX, model.sidebarRestoreRow); !handled {
		t.Fatal("middle restore click was not consumed")
	} else {
		runTeaCmd(t, model, cmd)
	}
	if !model.sidebarHidden {
		t.Fatal("middle click restored the sidebar")
	}
}

func TestSidebarVisibilityControlsTrackHoverLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	side := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
	model.activeSide = side
	model.registerSidebarTab(side)
	_ = model.viewString()
	originX, left, right, _, ok := model.sidePaneLayoutInWorkspace()
	if !ok {
		t.Fatal("split layout unavailable")
	}
	hideX := originX + left + sideWorkspaceDividerWidth + right - 2
	if handled, _ := model.handleSidePaneMouse(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, X: hideX, Y: model.sidebarTabStripTop}); !handled || !model.sidebarHideHover {
		t.Fatalf("hide hover handled=%t hover=%t", handled, model.sidebarHideHover)
	}
	model.hideSidebar()
	_ = model.viewString()
	if handled, _ := model.handleSidePaneMouse(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, X: model.sidebarRestoreStart + 1, Y: model.sidebarRestoreRow}); !handled || !model.sidebarRestoreHover {
		t.Fatalf("restore hover handled=%t hover=%t", handled, model.sidebarRestoreHover)
	}
	if handled, _ := model.handleSidePaneMouse(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, X: 0, Y: model.sidebarRestoreRow + 1}); !handled || model.sidebarRestoreHover {
		t.Fatalf("restore hover exit handled=%t hover=%t", handled, model.sidebarRestoreHover)
	}
}
