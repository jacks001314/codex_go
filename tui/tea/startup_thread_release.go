package tea

import (
	"strings"

	codextui "codex_go/tui"
)

// releaseUnusedStartupThread hides and unsubscribes an untouched launch thread
// after a successful switch. Drafts, activity, pins and side conversations
// make the thread real work and permanently cancel this cleanup (Rust #65665).
func (m *Model) releaseUnusedStartupThread(destination string) {
	if m == nil || m.State == nil || m.onReleaseStartupThread == nil {
		return
	}
	threadID := strings.TrimSpace(m.unusedStartupThreadID)
	destination = strings.TrimSpace(destination)
	if threadID == "" || m.unusedStartupThreadReleased || destination == "" || destination == threadID ||
		strings.TrimSpace(m.State.ThreadID) != threadID {
		return
	}
	if m.unusedStartupHasWork(threadID) {
		m.unusedStartupThreadID = ""
		return
	}

	// Rust removes the row before the asynchronous unsubscribe resolves. A
	// failed unsubscribe only leaves an already-idle server subscription; it
	// must not make the successful task switch fail.
	_ = m.onReleaseStartupThread(threadID)
	m.unusedStartupThreadReleased = true
	m.noteAgentsOverviewRemovedThread(threadID)
	if m.agentsOverviewRemoved == nil {
		m.agentsOverviewRemoved = map[string]bool{}
	}
	m.agentsOverviewRemoved[threadID] = true
	if m.agentsOverview != nil {
		m.agentsOverview.HideThread(threadID)
	}
	m.clearAgentsOverviewBlankSession(threadID)
}

func (m *Model) unusedStartupHasWork(threadID string) bool {
	if m == nil || m.State == nil {
		return true
	}
	if strings.TrimSpace(m.composerText()) != "" || len(m.pendingPastes) > 0 || len(m.attachments) > 0 ||
		strings.TrimSpace(m.State.ThreadName) != "" || strings.EqualFold(strings.TrimSpace(m.State.Status), "running") ||
		len(m.backgroundThreadEvents[threadID]) > 0 || len(m.pendingSteers) > 0 {
		return true
	}
	if m.agentsOverview != nil && m.agentsOverview.IsPinned(threadID) {
		return true
	}
	if m.retainedSideConversationForParent(threadID) != nil {
		return true
	}
	for _, message := range m.State.Messages {
		if (message.Role == codextui.RoleUser || message.Role == codextui.RoleAssistant) && strings.TrimSpace(message.Text) != "" {
			return true
		}
	}
	return false
}

// markUnusedStartupUsed cancels cleanup and restores a row that external
// activity reached after the unsubscribe was scheduled.
func (m *Model) markUnusedStartupUsed(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if m == nil || threadID == "" || threadID != strings.TrimSpace(m.unusedStartupThreadID) {
		return false
	}
	wasReleased := m.unusedStartupThreadReleased
	m.unusedStartupThreadID = ""
	m.unusedStartupThreadReleased = false
	if !wasReleased {
		return false
	}
	m.restoreAgentsOverviewRemovedThread(threadID)
	delete(m.agentsOverviewRemoved, threadID)
	if m.agentsOverview != nil {
		m.agentsOverview.UnhideThread(threadID)
	}
	return true
}
