package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

// hideSidebar removes the sidebar layout while retaining its semantic content
// for the collapsed restore control (Rust #64055 App::hide_sidebar).
func (m *Model) hideSidebar() bubbletea.Cmd {
	if m == nil || m.State == nil || !m.sideWorkspaceEnabled() || m.sidebarHidden {
		return nil
	}
	if !m.sidebarRetainedContent() {
		return nil
	}
	var cmd bubbletea.Cmd
	if m.activeSide != nil && m.activeSide.ShowingSide {
		cmd = m.toggleSideConversation()
	}
	m.sidebarHidden = true
	m.sidebarChooserFocused = false
	m.sidebarReaderFocused = false
	m.sideZoomed = false
	m.sidebarTabHover = -1
	m.sidebarAddHover = false
	m.sidebarHideHover = false
	m.refreshTranscript()
	if cmd != nil {
		return cmd
	}
	return m.refreshStatusControlsCmd()
}

// restoreSidebar reopens the exact content retained by hideSidebar. Chooser
// selection and document state are kept in place rather than reconstructed.
func (m *Model) restoreSidebar() bubbletea.Cmd {
	if m == nil || m.State == nil || !m.sideWorkspaceEnabled() {
		return nil
	}
	m.sidebarHidden = false
	m.sidebarRestoreHover = false
	m.sideZoomed = false
	switch {
	case m.sidebarDocumentActiveTab() != nil:
		m.sidebarChooserFocused = true
		m.refreshTranscript()
		return nil
	case m.sidebarChooserOpen && strings.TrimSpace(m.sidebarChooserParent) == m.sidebarParentThreadID():
		m.sidebarChooserFocused = true
		m.refreshTranscript()
		return nil
	case m.activeSide != nil && watchOnlySidePane(m.activeSide):
		m.sidebarReaderFocused = true
		m.refreshTranscript()
		return nil
	case m.activeSide != nil && !m.activeSide.ShowingSide:
		return m.toggleSideConversation()
	case m.activeSide != nil:
		m.refreshTranscript()
		return nil
	default:
		return m.openSidebarChooser()
	}
}

func (m *Model) sidebarRetainedContent() bool {
	if m == nil {
		return false
	}
	if m.sidebarDocumentActiveTab() != nil || m.activeSide != nil {
		return true
	}
	return m.sidebarChooserOpen && strings.TrimSpace(m.sidebarChooserParent) == m.sidebarParentThreadID()
}

func (m *Model) sidebarRestoreAvailable() bool {
	if m == nil || !m.ownedScreen || m.conversationInset != nil || m.conversationInsetRendering ||
		!m.sideWorkspaceEnabled() || !m.sidebarRetainedContent() {
		return false
	}
	width := firstPositive(m.width, defaultWidth)
	height := firstPositive(m.height, defaultHeight)
	if width < 4 || height < 2 || m.appServerDisconnected || m.transcriptUnavailableForPanes() {
		return false
	}
	if !m.backendSwitchNoPopupActive() || m.editorActive || m.windowsSandboxSetupActive ||
		m.reviewState.IsReviewMode || m.externalWriterView() {
		return false
	}
	if m.sidebarHidden {
		return true
	}
	// Rust paints Restore for any visible retained content that cannot fit
	// beside the parent, regardless of which pane currently owns focus.
	return width < sideWorkspaceMinWidth && !m.sideZoomed
}

func (m *Model) renderSidebarRestoreHeader() string {
	if !m.sidebarRestoreAvailable() {
		return ""
	}
	width := firstPositive(m.width, defaultWidth)
	start := max(width-4, 0)
	end := min(start+3, width)
	m.sidebarRestoreRow = 0
	// Record conversation-local coordinates. renderConversationInset translates
	// every pointer target into terminal coordinates once after painting.
	m.sidebarRestoreStart = start
	m.sidebarRestoreEnd = end
	level := codextui.DetectStdoutColorLevel()
	style := codextui.SecondaryTextStyle(level)
	if m.sidebarRestoreHover {
		style = codextui.HoverStyleFor(style, level)
	}
	return strings.Repeat(" ", start) + paintSidebarCell(padSidebarCell(" ‹ ", end-start), style, level)
}
