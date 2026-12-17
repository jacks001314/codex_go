package tea

import "testing"

// Rust #68734: the workspace shortcut collapses both the Command Center and a
// retained side conversation, leaving the main conversation alone.
func TestHideAllSidebarsClosesCommandCenterAndSidePaneLikeRust(t *testing.T) {
	model, _ := newSidebarSubagentPaneModel(t)
	model.ownedScreen = true
	model.applyAgentsCommand()
	if model.agentsOverview == nil {
		t.Fatal("Command Center did not open")
	}
	if !model.canHideAllSidebars() {
		t.Fatal("open Command Center was not recognized as a hidable sidebar")
	}
	_ = model.hideAllSidebars()
	if model.agentsOverview != nil {
		t.Fatal("Command Center survived hide_all_sidebars")
	}
}

func TestHideAllSidebarsCollapsesRetainedSideConversationLikeRust(t *testing.T) {
	model, _ := newSidebarSubagentPaneModel(t)
	model.ownedScreen = true
	runTeaCmd(t, model, model.switchToSidebarAgent("agent-1"))
	if !model.sideWorkspaceOpen() {
		t.Fatal("side conversation did not open")
	}
	if !model.canHideAllSidebars() {
		t.Fatal("visible side conversation was not recognized as a hidable sidebar")
	}
	_ = model.hideAllSidebars()
	if !model.sidebarHidden {
		t.Fatal("hide_all_sidebars did not collapse the side workspace")
	}
	if model.activeSide != nil && model.activeSide.ShowingSide {
		t.Fatal("side conversation is still visible")
	}
}

func TestHideAllSidebarsInactiveWithoutOpenPanesLikeRust(t *testing.T) {
	model, _ := newSidebarSubagentPaneModel(t)
	if model.canHideAllSidebars() {
		t.Fatal("empty workspace reported a hidable sidebar")
	}
	if cmd := model.hideAllSidebars(); cmd != nil {
		t.Fatal("empty workspace produced a hide command")
	}
}
