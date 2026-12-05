package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/features"
	chatwidget "codex_go/tui/chatwidget"
)

func (m *Model) maybeOpenPlanImplementationPrompt() bubbletea.Cmd {
	if m == nil || m.State == nil ||
		!features.Enabled(m.featureSettings, "collaboration_modes") ||
		!m.State.PlanMode ||
		!m.sawProposedPlanThisTurn ||
		m.modal != nil || m.slashPopup.Active || m.skillPopup.Active || m.mentionPopup != nil ||
		len(m.queued) > 0 || len(m.rejectedSteers) > 0 || len(m.pendingSteers) > 0 ||
		m.rateLimitSwitchPrompt == chatwidget.RateLimitSwitchPromptPending {
		return nil
	}

	_, defaultModeAvailable := m.collaborationMaskForKind(chatwidget.CollaborationModeKindDefault)
	view := chatwidget.NewPlanImplementationView(chatwidget.PlanImplementationConfig{
		DefaultModeAvailable: defaultModeAvailable,
		PlanMarkdown:         m.latestProposedPlan,
	})
	m.openSelectionViewModal(ModalKindGeneric, view)
	if m.modal != nil && m.modal.id == chatwidget.PlanImplementationViewID {
		m.modal.inlinePicker = true
	}
	return m.queueNotification(chatwidget.PlanModePromptNotification(chatwidget.PlanImplementationTitle))
}

func (m *Model) applyPlanImplementationModalOption(optionID string) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	switch optionID {
	case "implement":
		m.State.PlanMode = false
		m.notice = ""
		return m.submitRequest(SubmitRequest{Prompt: chatwidget.PlanImplementationCodingText}, false)
	case "clear-context":
		if m.onPrepareFreshPlan != nil {
			m.notice = ""
			return m.onPrepareFreshPlan(m.latestProposedPlan)
		}
		prompt, ok := chatwidget.PlanImplementationClearContextPrompt(m.latestProposedPlan)
		if !ok {
			return nil
		}
		m.startFreshNamedSession("", "")
		m.State.PlanMode = false
		m.notice = ""
		return m.submitRequest(SubmitRequest{Prompt: strings.TrimSpace(prompt)}, false)
	case "stay":
		m.notice = ""
	}
	return nil
}

func (m *Model) applyFreshPlanPrepared(message FreshPlanPreparedMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if message.Err != nil {
		m.addErrorHistoryMessage("Failed to hand off the approved plan: " + message.Err.Error())
		m.refreshTranscript()
		return m.refreshStatusControlsCmd()
	}
	threadID := strings.TrimSpace(message.ThreadID)
	if threadID == "" || strings.TrimSpace(message.Request.Prompt) == "" {
		m.addErrorHistoryMessage("Failed to hand off the approved plan: prepared session is incomplete")
		m.refreshTranscript()
		return m.refreshStatusControlsCmd()
	}
	m.startFreshNamedSession("", "")
	m.State.SetThreadID(threadID)
	m.bindThreadView(threadID)
	m.State.PlanMode = false
	m.notice = ""
	return m.submitRequest(message.Request, false)
}
