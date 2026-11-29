package tea

import (
	"fmt"
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

// clickSidebarPane dispatches the press and release one terminal click
// delivers and drains both halves. Rust #61922 side_focus.rs activates a
// sidebar control only when the release lands on the target the press
// captured, so tests must send both events.
func clickSidebarPane(t *testing.T, model *Model, button mousemsg.MouseButton, x int, y int) (bool, bubbletea.Cmd) {
	t.Helper()
	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: button, X: x, Y: y,
	})
	if !handled {
		return false, nil
	}
	runTeaCmd(t, model, cmd)
	handled, cmd = model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionRelease, Button: button, X: x, Y: y,
	})
	return handled, cmd
}

// Rust #61922 side_focus.rs keeps the target a pointer pressed in
// App::sidebar_press and only dispatches the action when the release reports
// the same target and pane state. A drag that starts on one tab and ends on
// another must not switch either tab; a matching pair must switch.
func TestSidebarTabActivationRequiresMatchingPressAndReleaseLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	first := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
	second := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-2"}
	model.registerSidebarTab(first)
	model.registerSidebarTab(second)
	if cmd := model.activateRetainedSideConversation(first, ""); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	_ = model.viewString()

	left, right, _, ok := model.sidePaneLayout(model.width)
	if !ok || right <= 0 {
		t.Fatalf("split layout unavailable: right=%d ok=%t", right, ok)
	}
	base := left + sideWorkspaceDividerWidth
	tabWidth, count := sidebarTabLayout(sidebarTabLabels(2, false), right)
	if count < 2 || tabWidth <= 0 {
		t.Fatalf("strip fits %d tabs of %d columns, want 2", count, tabWidth)
	}
	firstColumn := base + 1
	secondColumn := base + tabWidth + 1

	// Pressing the second tab keeps the press captured but changes nothing.
	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
		X: secondColumn, Y: model.sidebarTabStripTop,
	})
	if !handled {
		t.Fatal("press on the second tab was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.activeSide == nil || model.activeSide.SideThreadID != "side-1" {
		t.Fatalf("press alone selected %#v, want side-1 still active", model.activeSide)
	}

	// Dragging onto the first tab and releasing there must not activate it.
	// Motion only repaints the hover, so it reports handled only when the
	// highlighted cell changed; the press capture is what the release compares.
	_, motionCmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionMotion, X: firstColumn, Y: model.sidebarTabStripTop,
	})
	runTeaCmd(t, model, motionCmd)
	handled, cmd = model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
		X: firstColumn, Y: model.sidebarTabStripTop,
	})
	if !handled {
		t.Fatal("release after the drag was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.activeSide == nil || model.activeSide.SideThreadID != "side-1" {
		t.Fatalf("drag activated %#v, want side-1 untouched", model.activeSide)
	}
	if model.sidebarPress != nil {
		t.Fatal("release kept the captured press")
	}

	// A press and release on the same tab switches it.
	handled, cmd = clickSidebarPane(t, model, mousemsg.MouseButtonLeft, secondColumn, model.sidebarTabStripTop)
	if !handled {
		t.Fatal("matching press/release was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.State.ThreadID != "side-2" {
		t.Fatalf("matching click left thread %q, want side-2", model.State.ThreadID)
	}
	if model.sidebarPress != nil {
		t.Fatal("matching click kept the captured press")
	}
}

// Rust SidebarInputState carries the tab revision and selected tab in every
// pointer capture. If an async refresh retargets a painted strip cell between
// press and release, the release must not activate the replacement tab.
func TestSidebarTabReleaseRejectsRetargetedStripCellLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	first := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-1"}
	second := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-2"}
	replacement := &activeSideConversation{ParentThreadID: "parent-a", SideThreadID: "side-3"}
	model.registerSidebarTab(first)
	model.registerSidebarTab(second)
	if cmd := model.activateRetainedSideConversation(first, ""); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	_ = model.viewString()

	left, right, _, ok := model.sidePaneLayout(model.width)
	if !ok || right <= 0 {
		t.Fatalf("split layout unavailable: right=%d ok=%t", right, ok)
	}
	base := left + sideWorkspaceDividerWidth
	tabWidth, count := sidebarTabLayout(sidebarTabLabels(2, false), right)
	if count < 2 || tabWidth <= 0 {
		t.Fatalf("strip fits %d tabs of %d columns, want 2", count, tabWidth)
	}
	secondColumn := base + tabWidth + 1
	press := mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress,
		Button: mousemsg.MouseButtonLeft,
		X:      secondColumn,
		Y:      model.sidebarTabStripTop,
	}
	handled, cmd := model.handleSidePaneMouse(press)
	if !handled || model.sidebarPress == nil {
		t.Fatalf("press handled=%t capture=%#v", handled, model.sidebarPress)
	}
	runTeaCmd(t, model, cmd)

	model.sidebarTabs["parent-a"][1] = replacement
	release := press
	release.Action = mousemsg.MouseActionRelease
	handled, cmd = model.handleSidePaneMouse(release)
	if !handled {
		t.Fatal("retargeted release was not consumed")
	}
	runTeaCmd(t, model, cmd)
	if model.State.ThreadID != "side-1" || model.activeSide != first {
		t.Fatalf("retargeted release activated thread=%q side=%#v", model.State.ThreadID, model.activeSide)
	}
}

// Rust b420c7ca54: some terminals report focus gained between the two halves
// of one click. The top-level event route must keep App::sidebar_press so the
// release on a tab's close target can still open the discard confirmation.
func TestSidebarCloseClickSurvivesTerminalFocusGainLikeRust(t *testing.T) {
	model, side := newWorkspacePaneModel(t)
	model.registerSidebarTab(side)
	side.SideMessages = []codextui.Message{{Role: codextui.RoleUser, Text: "draft a plan"}}
	_ = model.viewString()

	left, _, _, ok := model.sidePaneLayout(model.width)
	if !ok {
		t.Fatal("split layout unavailable")
	}
	window := model.sidebarTabStripWindowWidth(model.sidebarTabStripWidth())
	closeColumn := left + sideWorkspaceDividerWidth + window.tabWidth - 2
	press := mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress,
		Button: mousemsg.MouseButtonLeft,
		X:      closeColumn,
		Y:      model.sidebarTabStripTop,
	}
	release := press
	release.Action = mousemsg.MouseActionRelease

	updated, cmd := model.Update(press)
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if model.sidebarPress == nil {
		t.Fatal("mouse press did not capture the sidebar close target")
	}

	updated, cmd = model.Update(bubbletea.FocusMsg{})
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if model.sidebarPress == nil {
		t.Fatal("terminal focus gain cleared the captured sidebar press")
	}

	updated, cmd = model.Update(release)
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if model.sidebarPress != nil {
		t.Fatal("mouse release kept the captured sidebar press")
	}
	if model.modal == nil || model.modal.id != sideTabCloseModalID {
		t.Fatalf("release after focus gain did not open the close confirmation: %#v", model.modal)
	}
	if model.pendingSideTabCloseThreadID != side.SideThreadID {
		t.Fatalf("pending close target = %q, want %q", model.pendingSideTabCloseThreadID, side.SideThreadID)
	}
}

// Rust side_focus.rs hands the chooser's focus back to the main composer when
// the pointer presses outside the panel: the list stays open with its
// selection, but typing goes to the main composer again.
func TestSidebarChooserBackgroundPressReturnsFocusToMainLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	if cmd := model.focusSidebarContent(); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	if !model.sidebarChooserVisible() || !model.sidebarChooserFocused {
		t.Fatalf("chooser did not open focused: open=%t focused=%t", model.sidebarChooserOpen, model.sidebarChooserFocused)
	}
	choice := model.sidebarChoice

	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 2, Y: 3,
	})
	if !handled {
		t.Fatal("press in the main pane was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.sidebarChooserFocused {
		t.Fatal("press in the main pane left the chooser focused")
	}
	if !model.sidebarChooserVisible() {
		t.Fatal("press in the main pane closed the chooser")
	}
	if model.sidebarChoice != choice {
		t.Fatalf("press in the main pane moved the selection from %d to %d", choice, model.sidebarChoice)
	}
}

// Rust sidebar_chooser::footer_targets registers a click area for every hint
// that maps to a ChooserAction, so clicking "esc back" or "enter open" runs the
// same action the key would.
func TestSidebarChooserFooterHintsAreClickableLikeRust(t *testing.T) {
	model, started := newSidebarTabsModel(t)
	if cmd := model.focusSidebarContent(); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	_ = model.viewString()
	left, _, _, ok := model.sidePaneLayout(model.width)
	if !ok {
		t.Fatal("split layout unavailable")
	}
	base := left + sideWorkspaceDividerWidth
	footerRow := model.sidebarChooserPanelHeight() - 1
	width := sidebarChooserBodyWidth(model.sidebarTabStripWidth())
	targets := model.sidebarChooserFooterTargets(width)
	spanFor := func(action string) (int, int) {
		t.Helper()
		for _, target := range targets {
			if target.action == action {
				return target.start, target.end
			}
		}
		t.Fatalf("footer has no %q hint: %+v", action, targets)
		return 0, 0
	}

	// The back hint closes the chooser.
	start, end := spanFor("back")
	handled, cmd := clickSidebarPane(t, model, mousemsg.MouseButtonLeft, base+(start+end)/2, footerRow)
	if !handled {
		t.Fatal("press on the back hint was not handled")
	}
	runTeaCmd(t, model, cmd)
	if model.sidebarChooserVisible() {
		t.Fatal("back hint left the chooser open")
	}

	// The open hint starts the selected side chat.
	if cmd := model.focusSidebarContent(); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	_ = model.viewString()
	targets = model.sidebarChooserFooterTargets(width)
	start, end = spanFor("open")
	handled, cmd = clickSidebarPane(t, model, mousemsg.MouseButtonLeft, base+(start+end)/2, footerRow)
	if !handled {
		t.Fatal("press on the open hint was not handled")
	}
	runTeaCmd(t, model, cmd)
	if len(*started) != 1 {
		t.Fatalf("side starters = %d, want 1", len(*started))
	}
	if model.State.ThreadID != "side-1" {
		t.Fatalf("open hint left thread %q, want side-1", model.State.ThreadID)
	}
}

// Rust captures ChooserScroll in SidebarInputState. A footer press cannot be
// released after the chooser viewport changed, even when the selected target
// and footer coordinates themselves are unchanged.
func TestSidebarChooserFooterReleaseRejectsChangedScrollLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	files := make([]SideChatChoice, 0, 30)
	for index := 0; index < cap(files); index++ {
		files = append(files, SideChatChoice{
			ThreadID: fmt.Sprintf("saved-%02d", index),
			Name:     "Saved chat",
		})
	}
	opened := ""
	model.onOpenSideChat = func(_, sideThreadID string) (AgentThreadSwitchResponse, error) {
		opened = sideThreadID
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = files
	model.transcript.Height = 14
	model.sidebarChoice = 8
	_ = model.viewString()

	left, _, _, ok := model.sidePaneLayout(model.width)
	if !ok {
		t.Fatal("split layout unavailable")
	}
	base := left + sideWorkspaceDividerWidth
	footerRow := model.sidebarChooserPanelHeight() - 1
	width := sidebarChooserBodyWidth(model.sidebarTabStripWidth())
	targets := model.sidebarChooserFooterTargets(width)
	start, end := -1, -1
	for _, target := range targets {
		if target.action == "open" {
			start, end = target.start, target.end
			break
		}
	}
	if start < 0 {
		t.Fatalf("footer has no open target: %+v", targets)
	}
	press := mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress,
		Button: mousemsg.MouseButtonLeft,
		X:      base + (start+end)/2,
		Y:      footerRow,
	}
	handled, cmd := model.handleSidePaneMouse(press)
	if !handled || model.sidebarPress == nil {
		t.Fatalf("press handled=%t capture=%#v", handled, model.sidebarPress)
	}
	runTeaCmd(t, model, cmd)
	before := model.sidebarChooserScroll
	model.wheelScrollSidebarChooser(1)
	if model.sidebarChooserScroll == before {
		t.Fatalf("wheel left scroll unchanged: %#v", before)
	}

	release := press
	release.Action = mousemsg.MouseActionRelease
	handled, cmd = model.handleSidePaneMouse(release)
	if !handled {
		t.Fatal("release after scroll was not consumed")
	}
	runTeaCmd(t, model, cmd)
	if opened != "" {
		t.Fatalf("release after scroll opened %q", opened)
	}
}

func TestSidebarInputStateTracksChooserPathPresentationLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = false
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-a", Name: "Saved A"}}
	model.sidebarChoice = 1
	base := model.sidebarInputStateFor()
	if base.chooserSelection != (sidebarChooserSelection{kind: sidebarChooserSelectionChat, value: "saved-a"}) {
		t.Fatalf("parked chooser selection = %#v", base.chooserSelection)
	}

	model.sidebarShowingFilePath = true
	model.sidebarFilePathScroll = 3
	path := model.sidebarInputStateFor()
	if path == base || !path.showingFilePath || path.filePathScroll != 3 {
		t.Fatalf("path input state = %#v, base = %#v", path, base)
	}
}

func TestSidebarInputStateRetainsChooserStateBehindDocumentLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-a", Name: "Saved A"}}
	model.sidebarChoice = 1
	model.sidebarChooserScroll = sidebarChooserScroll{top: 2, wheelScrolled: true}
	openDocumentTabAt(t, model, SidebarDocumentView{Path: "/workspace/main.go", Text: "package main\n"})

	state := model.sidebarInputStateFor()
	if state.chooserSelection != (sidebarChooserSelection{kind: sidebarChooserSelectionChat, value: "saved-a"}) {
		t.Fatalf("document input state chooser selection = %#v", state.chooserSelection)
	}
	if state.chooserScroll != (sidebarChooserScroll{top: 2, wheelScrolled: true}) {
		t.Fatalf("document input state chooser scroll = %#v", state.chooserScroll)
	}
}
