package tea

import (
	"strings"

	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

// appendDaybreakNewTurnNotice mirrors Rust #54097: the notice follows the
// session header and appears once when a Daybreak-enabled thread starts. A
// Standard-only selected model pauses Daybreak and emits the pause warning
// through notifyDaybreakChange instead (Rust #70381).
func (m *Model) appendDaybreakNewTurnNotice() {
	if m == nil || m.State == nil || m.isDaybreakSideChatThread(m.currentThreadID()) {
		return
	}
	if m.hasDaybreakNewTurnNotice() {
		return
	}
	modelID := strings.TrimSpace(m.State.Model)
	if m.daybreakEnabledForModel(modelID) {
		m.applyHistoryCell(historycell.NewInfoEvent(chatwidget.DaybreakNewTurnsNotice, ""))
		return
	}
	if m.daybreakEnabled {
		m.notifyDaybreakChange(false)
	}
}

// prependDaybreakNewTurnNotice places the notice after the configured header
// and before replayed transcript messages.
func (m *Model) prependDaybreakNewTurnNotice() {
	if m == nil || m.State == nil || m.isDaybreakSideChatThread(m.currentThreadID()) || m.hasDaybreakNewTurnNotice() {
		return
	}
	modelID := strings.TrimSpace(m.State.Model)
	if !m.daybreakEnabledForModel(modelID) {
		if m.daybreakEnabled {
			m.notifyDaybreakChange(false)
		}
		return
	}
	width := max(m.width, 20)
	cell := historycell.NewInfoEvent(chatwidget.DaybreakNewTurnsNotice, "")
	index := 0
	if m.sessionHeaderShown {
		index = 1
	}
	m.insertHistoryMessageAt(index, cell.DisplayLines(width), cell.RawLines())
}

func (m *Model) hasDaybreakNewTurnNotice() bool {
	if m == nil || m.State == nil {
		return false
	}
	for _, message := range m.State.Messages {
		if message.Role == codextui.RoleHistory &&
			strings.Contains(message.Text, chatwidget.DaybreakNewTurnsNotice) {
			return true
		}
	}
	return false
}
