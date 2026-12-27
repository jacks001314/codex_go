package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
)

// applySafetyBufferingUpdate renders the model/safetyBuffering/updated
// notification. The first eligible update shows the buffering prompt; further
// updates refresh state without showing the prompt twice (Rust #42380
// safety_buffering.rs).
func (m *Model) applySafetyBufferingUpdate(msg ModelSafetyBufferingMsg) {
	if m == nil {
		return
	}
	turnID := strings.TrimSpace(msg.TurnID)
	if turnID == "" {
		return
	}
	if activeThreadID := strings.TrimSpace(m.State.ThreadID); activeThreadID != "" &&
		strings.TrimSpace(msg.ThreadID) != "" &&
		activeThreadID != strings.TrimSpace(msg.ThreadID) {
		return
	}
	if !msg.ShowBufferingUI {
		m.clearSafetyBuffering()
		return
	}
	m.safetyBuffering.RecordTurn(turnID)
	m.safetyBufferingDaybreakPaused = m.currentTurnDaybreakPaused(turnID)
	fasterModel := ""
	if msg.FasterModel != nil {
		fasterModel = strings.TrimSpace(*msg.FasterModel)
	}
	canRetry := fasterModel != "" && !m.isDaybreakSideChatThread(m.currentThreadID()) &&
		m.canRetryTurnWithModel(fasterModel, m.safetyBufferingDaybreakPaused)
	result := m.safetyBuffering.ApplyWithContext(
		chatwidget.SafetyBufferingUpdate{
			TurnID:          turnID,
			ShowBufferingUI: true,
			FasterModel:     fasterModel,
			CanRetry:        canRetry,
		},
		chatwidget.SafetyBufferingContext{
			AgentTurnRunning: m.isTaskRunning(),
			LastTurnID:       strings.TrimSpace(m.currentTurnID),
			ThreadID:         strings.TrimSpace(m.State.ThreadID),
			EnforceTurn:      true,
		},
	)
	if result.Prompt != nil {
		m.safetyBufferingThreadID = strings.TrimSpace(msg.ThreadID)
		m.safetyBufferingFasterModel = fasterModel
		m.openSelectionViewModal(ModalKindGeneric, *result.Prompt)
		return
	}
	if result.Cleared {
		m.clearSafetyBuffering()
	}
}

// recordTurnSubmission associates the active user submission with its admitted
// turn id (Rust #70381 safety_retry_turn). The association is what lets a later
// safety-buffering notification recover whether that turn was submitted while
// Daybreak was paused, even after newer submissions exist.
func (m *Model) recordTurnSubmission(turnID string) {
	if m == nil || len(m.submitRequests) == 0 {
		return
	}
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return
	}
	if m.turnSubmitRequests == nil {
		m.turnSubmitRequests = map[string]SubmitRequest{}
	}
	if _, ok := m.turnSubmitRequests[turnID]; ok {
		return
	}
	request := cloneSubmitRequest(m.submitRequests[len(m.submitRequests)-1])
	if !request.DaybreakPaused {
		servingModel := strings.TrimSpace(request.Model)
		if servingModel == "" && m.State != nil {
			servingModel = strings.TrimSpace(m.State.Model)
		}
		if paused := m.pausedDaybreakModel(); paused != "" && paused == servingModel {
			request.DaybreakPaused = true
		}
	}
	m.turnSubmitRequests[turnID] = request
}

// currentTurnDaybreakPaused reports whether the active turn was submitted while
// Daybreak was paused for its serving model (Rust #70381 safety_retry_turn).
func (m *Model) currentTurnDaybreakPaused(turnID string) bool {
	if m == nil {
		return false
	}
	turnID = strings.TrimSpace(turnID)
	if turnID != "" {
		if request, ok := m.turnSubmitRequests[turnID]; ok {
			return request.DaybreakPaused
		}
	}
	if len(m.submitRequests) == 0 {
		return false
	}
	if current := strings.TrimSpace(m.currentTurnID); current != "" && turnID != "" && current != turnID {
		return false
	}
	if len(m.submitRequests) != 1 {
		return false
	}
	request := m.submitRequests[0]
	if request.DaybreakPaused {
		return true
	}
	servingModel := strings.TrimSpace(request.Model)
	if servingModel == "" && m.State != nil {
		servingModel = strings.TrimSpace(m.State.Model)
	}
	return servingModel != "" && m.pausedDaybreakModel() == servingModel
}

// clearSafetyBuffering dismisses the buffering/confirmation view and drops the
// active buffering state.
func (m *Model) clearSafetyBuffering() {
	if m == nil {
		return
	}
	m.safetyBuffering.Clear()
	m.safetyBufferingThreadID = ""
	m.safetyBufferingFasterModel = ""
	m.safetyBufferingDaybreakPaused = false
	if m.modal != nil && m.modal.id == chatwidget.SafetyBufferingPromptViewID {
		m.modal = nil
	}
}

// applySafetyBufferingModalOption handles choices from the buffering prompt
// ("retry" opens the Rust #42380 confirmation) and the confirmation itself
// ("wait" keeps waiting, "stop-retry" performs the confirmed retry).
func (m *Model) applySafetyBufferingModalOption(optionID string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	switch strings.TrimSpace(optionID) {
	case "retry":
		if !m.canRetryTurnWithModel(m.safetyBufferingFasterModel, m.safetyBufferingDaybreakPaused) {
			return nil
		}
		m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewSafetyBufferingConfirmationView(m.modelDisplayName(m.safetyBufferingFasterModel)))
		return nil
	case "wait":
		// Dismissing the prompt keeps the buffered turn running and waiting.
		if m.modal != nil && m.modal.id == chatwidget.SafetyBufferingPromptViewID {
			m.modal = nil
		}
		return nil
	case "learn-more":
		m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewSafetyBufferingPromptView(
			m.safetyBufferingFasterModel,
			strings.TrimSpace(m.safetyBufferingFasterModel) != "" &&
				m.canRetryTurnWithModel(m.safetyBufferingFasterModel, m.safetyBufferingDaybreakPaused),
		))
		if m.onAppLinkAction == nil {
			return nil
		}
		return m.onAppLinkAction(AppLinkAction{Kind: AppLinkActionOpenURL, URL: chatwidget.SafetyBufferingLearnMoreURL})
	case "stop-retry":
		threadID := m.safetyBufferingThreadID
		turnID := strings.TrimSpace(m.safetyBuffering.ActiveTurnID)
		model := m.safetyBufferingFasterModel
		daybreakPaused := m.safetyBufferingDaybreakPaused
		if !m.canRetryTurnWithModel(model, daybreakPaused) {
			m.clearSafetyBuffering()
			return nil
		}
		prompt := m.lastUserMessagePrompt()
		m.clearSafetyBuffering()
		if m.onSafetyBufferingRetry == nil {
			m.notice = "Safety retry is unavailable; Codex will keep waiting."
			m.addInfoHistoryMessage(m.notice)
			m.refreshTranscript()
			return nil
		}
		return m.onSafetyBufferingRetry(threadID, turnID, model, prompt, daybreakPaused)
	default:
		return nil
	}
}

// markSafetyBufferingAgentMessageStarted dismisses the buffering prompt on the
// first visible response text and retains only enough state to reject stale
// buffering notifications until the turn ends (Rust #42380).
func (m *Model) markSafetyBufferingAgentMessageStarted() {
	if m == nil || !m.safetyBuffering.MarkAgentMessageStarted() {
		return
	}
	if m.modal != nil && m.modal.id == chatwidget.SafetyBufferingPromptViewID {
		m.modal = nil
	}
}

// lastUserMessagePrompt returns the most recent user message text so a
// safety-buffered retry can re-submit the exact prompt on the retried thread.
func (m *Model) lastUserMessagePrompt() string {
	if m == nil || m.State == nil {
		return ""
	}
	for i := len(m.State.Messages) - 1; i >= 0; i-- {
		message := m.State.Messages[i]
		if message.Role == codextui.RoleUser {
			return strings.TrimSpace(message.Text)
		}
	}
	return ""
}
