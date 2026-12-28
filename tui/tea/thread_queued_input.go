package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	bottompane "codex_go/tui/bottom_pane"
)

// queuedThreadInput contains unsent input belonging to one conversation.
// Submitted steers are stored separately until their receipts arrive.
type queuedThreadInput struct {
	queued   []queuedSubmission
	rejected []queuedSubmission
}

func (m *Model) stashQueuedThreadInput() {
	if m == nil {
		return
	}
	threadID := m.currentThreadID()
	if threadID == "" {
		return
	}
	if len(m.queued) > 0 || len(m.rejectedSteers) > 0 {
		if m.threadQueuedInput == nil {
			m.threadQueuedInput = map[string]queuedThreadInput{}
		}
		saved := m.threadQueuedInput[threadID]
		saved.queued = append(saved.queued, m.queued...)
		saved.rejected = append(saved.rejected, m.rejectedSteers...)
		m.threadQueuedInput[threadID] = saved
	}
	m.queued = nil
	m.rejectedSteers = nil
}

func (m *Model) restoreQueuedThreadInput(threadID string) {
	if m == nil {
		return
	}
	if saved, ok := m.threadQueuedInput[threadID]; ok {
		m.queued = saved.queued
		m.rejectedSteers = saved.rejected
		delete(m.threadQueuedInput, threadID)
	}
}

// consumeResumedQueue runs after the current UI update has finished restoring
// settings, history and draft state. The normal queue gate checks eligibility.
func (m *Model) consumeResumedQueue() bubbletea.Cmd {
	if m == nil || m.resumedQueueThreadID == "" {
		return nil
	}
	threadID := m.resumedQueueThreadID
	m.resumedQueueThreadID = ""
	if threadID != m.currentThreadID() {
		return nil
	}
	return m.submitNextQueued()
}

// stashQuestionStateForCurrentThread retains pending async questions, drafts,
// and the covered main composer draft before a fork or session switch replaces
// the conversation. Rust #70205 fork_keeps_a_collapsed_question_draft_in_the_source_chat.
func (m *Model) stashQuestionStateForCurrentThread() {
	if m == nil || m.State == nil {
		return
	}
	threadID := strings.TrimSpace(m.currentThreadID())
	if threadID == "" {
		return
	}
	snapshot, ok := m.snapshotQuestionState()
	if !ok {
		return
	}
	if m.threadQuestionStates == nil {
		m.threadQuestionStates = map[string]threadAsyncQuestionState{}
	}
	m.threadQuestionStates[threadID] = snapshot
	m.asyncQuestions.RestorePendingSnapshot(bottompane.AsyncQuestions{}, false)
	m.asyncQuestionMainDraft = ""
	m.asyncQuestionMainElements = nil
}

// restoreQuestionStateForThread restores the target conversation's pending
// question editor and its covered main draft.
func (m *Model) restoreQuestionStateForThread(threadID string) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	m.restoreQuestionState(strings.TrimSpace(threadID))
}
