package tea

import (
	bubbletea "charm.land/bubbletea/v2"
)

// canHideAllSidebars reports whether the workspace currently has a sidebar or
// Command Center pane to collapse (Rust #68734
// ConversationWorkspace::can_hide_all_sidebars).
func (m *Model) canHideAllSidebars() bool {
	if m == nil {
		return false
	}
	if m.agentsOverview != nil {
		return true
	}
	return !m.sidebarHidden && m.sideWorkspaceEnabled() && m.sidebarRetainedContent()
}

// hideAllSidebars leaves the main conversation visible. The Command Center
// closes, and retained sidebar content collapses behind its restore control.
func (m *Model) hideAllSidebars() bubbletea.Cmd {
	if m == nil || !m.canHideAllSidebars() {
		return nil
	}
	var cmds []bubbletea.Cmd
	m.suppressCurrentViewKeyUntilRelease()
	if m.agentsOverview != nil {
		m.closeAgentsOverview()
	}
	if !m.sidebarHidden && m.sideWorkspaceEnabled() && m.sidebarRetainedContent() {
		if cmd := m.hideSidebar(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	m.refreshTranscript()
	if len(cmds) == 0 {
		return nil
	}
	return bubbletea.Batch(cmds...)
}
