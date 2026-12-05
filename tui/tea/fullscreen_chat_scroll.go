package tea

// Rust parity: codex-rs/tui/src/app/owned_transcript.rs and
// chatwidget/status_surfaces.rs (#65774). Fullscreen chat can bind
// chat.scroll_up/chat.scroll_down to move the owned transcript one wrapped
// display row at a time. The shortcuts yield to lists and active transcript
// interactions, and preserve the composer draft and cursor.

// fullscreenChatScrollAllowed reports whether the main chat surface currently
// owns a configured row-scroll shortcut. Rust gates this on the owned transcript
// mode, no active transcript interaction, no list context, and no parent-owned
// docked agent. Go's sidebar readers and popups consume input before the main
// dispatch; checking them here keeps a stray key from scrolling underneath a
// list or reader.
func (m *Model) fullscreenChatScrollAllowed() bool {
	if m == nil || !m.ownedScreen || m.rawOutput {
		return false
	}
	if m.modal != nil || m.overlay != nil || m.warningsView != nil ||
		m.agentsOverview != nil || m.analyticsDashboard != nil {
		return false
	}
	if m.slashPopup.Active || m.skillPopup.Active || m.mentionPopup != nil || m.quickDialMenu {
		return false
	}
	if m.mainFind.active() || m.activityFocus.active ||
		m.transcriptSelection.active || m.renderedSelection.active {
		return false
	}
	if m.asyncQuestions.Expanded() {
		return false
	}
	if m.sidebarReaderFocused ||
		(m.sidebarChooserVisible() && m.sidebarChooserFocused) ||
		(m.sidebarDocumentVisible() && m.sidebarChooserFocused) {
		return false
	}
	// Rust #65774 disables chat row scrolling while a parent-owned docked agent
	// transcript is displayed, so the docked pager keeps pager bindings that
	// overlap the chat shortcuts. Go renders that transcript in the passive
	// watch-only sidebar pane beside the parent conversation.
	if watchOnlySidePane(m.activeSide) && !m.activeSide.ShowingSide {
		return false
	}
	return true
}

// chatScrollActionActive reports whether a chord or leader dispatcher may treat
// a chat row-scroll action as live. Other actions keep their usual routing.
func (m *Model) chatScrollActionActive(context string, action string) bool {
	if context != "chat" || (action != "scroll_up" && action != "scroll_down") {
		return true
	}
	return m.fullscreenChatScrollAllowed()
}

// applyFullscreenChatScrollAction consumes one configured chat row-scroll action.
func (m *Model) applyFullscreenChatScrollAction(action string) bool {
	if !m.fullscreenChatScrollAllowed() {
		return false
	}
	switch action {
	case "scroll_up":
		m.scrollTranscriptRows(-1)
		return true
	case "scroll_down":
		m.scrollTranscriptRows(1)
		return true
	default:
		return false
	}
}

// applyFullscreenChatScrollKey consumes a configured chat scroll key and moves
// the owned transcript by one wrapped display row. It mirrors Rust's
// `chat_scroll` arm in app/owned_transcript.rs: the key is consumed even at a
// boundary, and the composer is untouched.
func (m *Model) applyFullscreenChatScrollKey(keySpec string, allowed bool) bool {
	if !allowed || !m.fullscreenChatScrollAllowed() || keySpec == "" {
		return false
	}
	switch {
	case m.keyMatches("chat", "scroll_up", keySpec):
		return m.applyFullscreenChatScrollAction("scroll_up")
	case m.keyMatches("chat", "scroll_down", keySpec):
		return m.applyFullscreenChatScrollAction("scroll_down")
	default:
		return false
	}
}
