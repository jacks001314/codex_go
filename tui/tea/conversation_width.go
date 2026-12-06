package tea

import (
	"strings"

	codextui "codex_go/tui"
)

// Rust parity: codex-rs/tui/src/local_settings.rs conversation_width and the
// app-side width cap (#65216).
//
// `tui.max_conversation_width` narrows the transcript and the prompt box while
// the terminal keeps its size: Rust builds the chat widget backdrop with a
// right inset of `viewport_width - conversation_width`, so the content stays
// left aligned and every remaining column is blank. Go paints that same shape
// by laying the conversation out at the capped width and padding each row back
// to the terminal width.

// conversationWidth caps an available width at the configured
// `tui.max_conversation_width` (Rust LocalSettings::conversation_width). Zero
// leaves the width alone, so an unset preference uses every column.
func (m *Model) conversationWidth(available int) int {
	if m == nil || m.maxConversationWidth <= 0 {
		return available
	}
	return min(available, m.maxConversationWidth)
}

// cappedConversationWidth is the width the conversation stack paints at while
// it owns the frame. The agents overview fills the frame, and the side-by-side
// workspace splits by terminal width and caps each pane on its own, so both
// report the full width here (Rust app.rs inline_backdrop_width +
// paint_companion).
func (m *Model) cappedConversationWidth() int {
	if m == nil || m.maxConversationWidth <= 0 {
		return m.width
	}
	if m.agentsOverview != nil {
		return m.width
	}
	if m.sideWorkspaceOpen() || len(m.sidebarClosingLines) > 0 {
		return m.width
	}
	return min(m.width, m.maxConversationWidth)
}

// adoptMaxConversationWidth installs the reloaded `tui.max_conversation_width`
// and reflows the transcript when the content width changed without a
// terminal resize (Rust app/config_persistence.rs).
func (m *Model) adoptMaxConversationWidth(width int) {
	if m == nil || m.maxConversationWidth == width {
		return
	}
	previous := m.conversationWidth(firstPositive(m.width, defaultWidth))
	m.maxConversationWidth = width
	if previous == m.conversationWidth(firstPositive(m.width, defaultWidth)) {
		return
	}
	m.applyLayoutSize(firstPositive(m.width, defaultWidth), firstPositive(m.height, defaultHeight))
	m.refreshTranscript()
}

// renderCappedConversation paints the conversation at width and pads every row
// back to the terminal width, so the frame keeps its size and the columns the
// conversation does not use stay blank.
func (m *Model) renderCappedConversation(width int) string {
	fullWidth := firstPositive(m.width, defaultWidth)
	fullHeight := firstPositive(m.height, defaultHeight)
	width = max(min(width, fullWidth), 1)
	m.applyLayoutSize(width, fullHeight)
	body := m.renderConversationBody()
	// The painted viewport is the capped one, so keep its height with the
	// restored terminal width (Rust derives both from the same draw).
	conversationHeight := m.transcript.Height
	m.applyLayoutSize(fullWidth, fullHeight)
	m.transcript.Height = conversationHeight
	lines := strings.Split(body, "\n")
	for index := range lines {
		if pad := fullWidth - codextui.DisplayWidth(lines[index]); pad > 0 {
			lines[index] += strings.Repeat(" ", pad)
		}
	}
	return strings.Join(lines, "\n")
}
