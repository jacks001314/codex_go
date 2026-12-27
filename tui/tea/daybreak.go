package tea

import (
	"fmt"
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

// CyberPolicyErrorMsg reports a turn the server blocked for cybersecurity
// reasons, so the TUI can render the Daybreak-aware refusal cell instead of the
// generic turn error (Rust chatwidget::on_cyber_policy_error).
type CyberPolicyErrorMsg struct {
	ThreadID string
	// TurnID scopes the block to the turn that produced it (Rust
	// ErrorNotification.turn_id). Empty accepts the active turn.
	TurnID string
	// Message is the server's refusal text, used to mark running tool calls
	// failed when a recourse block replaces the generic error cell.
	Message string
}

// applyCyberPolicyErrorMsg renders the cyber refusal cell for the active thread.
func (m *Model) applyCyberPolicyErrorMsg(msg CyberPolicyErrorMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if threadID := strings.TrimSpace(msg.ThreadID); threadID != "" && threadID != m.currentThreadID() {
		return nil
	}
	// Rust #57363: a pending cyber block renders its turn-scoped explanation and
	// safer rewrites instead of the plain refusal cell.
	if m.applyCyberPolicyRecourse(msg) {
		return nil
	}
	m.clearSafetyRecourse()
	notice := m.cyberPolicyNotice()
	m.applyHistoryCell(historycell.NewCyberPolicyErrorEvent(notice))
	if m.cyberPolicyNotice() == codextui.DaybreakNoticeDisabled && !m.inSideConversation() &&
		strings.TrimSpace(m.currentThreadID()) != "" {
		m.openSelectionViewModal(ModalKindGeneric, chatwidget.DaybreakEnableView())
	}
	return nil
}

func (m *Model) cyberPolicyNotice() codextui.DaybreakNotice {
	if m == nil || m.State == nil {
		return codextui.DaybreakNoticeApply
	}
	// Rust ChatWidget::cyber_policy_notice: the selected model's effective
	// Daybreak state drives the notice; a Standard-only model pauses Daybreak
	// without clearing the thread preference.
	canEnable := m.daybreakAccountEligible() && !m.inSideConversation()
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	enabled := m.daybreakEnabledForModel(modelID) && canEnable
	option, ok := m.currentModelCatalogOption(modelID)
	if !ok {
		return codextui.DaybreakNoticeForSetting(modelID, nil, enabled, canEnable)
	}
	return codextui.DaybreakNoticeForSetting(option.ID, option.AvailableCyberPrograms, enabled, canEnable)
}

func (m *Model) currentModelCatalogOption(modelID string) (codextui.ModelPickerOption, bool) {
	if m == nil || strings.TrimSpace(modelID) == "" {
		return codextui.ModelPickerOption{}, false
	}
	for _, options := range [][]codextui.ModelPickerOption{m.modelCatalogOpts, m.modelPickerOpts} {
		for _, option := range options {
			if strings.EqualFold(strings.TrimSpace(option.ID), modelID) {
				return option, true
			}
		}
	}
	return codextui.ModelPickerOption{}, false
}

// daybreakSupport mirrors Rust daybreak::DaybreakSupport (#70381).
type daybreakSupport int

const (
	daybreakSupportUnknown daybreakSupport = iota
	daybreakSupportOptional
	daybreakSupportRequired
	daybreakSupportStandardOnly
)

func (s daybreakSupport) supported() bool {
	return s == daybreakSupportOptional || s == daybreakSupportRequired
}

// daybreakSupportForPrograms classifies one model's advertised access programs.
// Missing or empty metadata stays Unknown; only explicit standard metadata is
// StandardOnly.
func daybreakSupportForPrograms(programs []string) daybreakSupport {
	if programs == nil {
		return daybreakSupportUnknown
	}
	hasDaybreak := daybreakProgram(programs) != ""
	hasStandard := false
	for _, program := range programs {
		if strings.EqualFold(strings.TrimSpace(program), "standard") {
			hasStandard = true
			break
		}
	}
	switch {
	case hasDaybreak && hasStandard:
		return daybreakSupportOptional
	case hasDaybreak:
		return daybreakSupportRequired
	case hasStandard:
		return daybreakSupportStandardOnly
	default:
		return daybreakSupportUnknown
	}
}

// modelDaybreakSupport returns the selected catalog entry's Daybreak support.
func (m *Model) modelDaybreakSupport(modelID string) daybreakSupport {
	if m == nil {
		return daybreakSupportUnknown
	}
	option, ok := m.currentModelCatalogOption(strings.TrimSpace(modelID))
	if !ok {
		return daybreakSupportUnknown
	}
	return daybreakSupportForPrograms(option.AvailableCyberPrograms)
}

// daybreakProgram selects the catalog's preferred Daybreak program. Rust
// ModelAccessPrograms::daybreak prefers daybreak_blue and falls back to
// daybreak_red.
func daybreakProgram(programs []string) string {
	for _, want := range []string{"daybreak_blue", "daybreak_red"} {
		for _, program := range programs {
			if strings.EqualFold(strings.TrimSpace(program), want) {
				return want
			}
		}
	}
	return ""
}

// daybreakCatalogAvailability mirrors Rust daybreak::availability (#70381):
// any model advertising Daybreak proves availability, while absence is
// conclusive only when every catalog entry is explicitly StandardOnly. Missing
// or empty metadata remains Unknown.
func (m *Model) daybreakCatalogAvailability() (available bool, known bool) {
	if m == nil {
		return false, false
	}
	options := m.modelCatalogOpts
	if len(options) == 0 {
		options = m.modelPickerOpts
	}
	if len(options) == 0 {
		return false, false
	}
	allStandardOnly := true
	for _, option := range options {
		support := daybreakSupportForPrograms(option.AvailableCyberPrograms)
		if support.supported() {
			return true, true
		}
		if support != daybreakSupportStandardOnly {
			allStandardOnly = false
		}
	}
	return false, allStandardOnly
}

// daybreakCommandDescription mirrors Rust ChatWidget::daybreak_command_description.
// The bool is false when the /daybreak row must be hidden.
func (m *Model) daybreakCommandDescription() (string, bool) {
	if m == nil || m.State == nil || !m.daybreakFeatureEnabled() {
		return "", false
	}
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	support := m.modelDaybreakSupport(modelID)
	eligible := m.daybreakAccountEligible()
	switch {
	case eligible && support == daybreakSupportRequired:
		return "", false
	case m.daybreakEnabled && support == daybreakSupportStandardOnly:
		return "Turn off Daybreak for compatible models", true
	case m.daybreakEnabled:
		return "Disable broader access for cybersecurity work", true
	case !eligible:
		return "", false
	case support == daybreakSupportOptional:
		return "Enable broader access for cybersecurity work", true
	default:
		available, known := m.daybreakCatalogAvailability()
		if known && !available {
			return "Learn about broader access for cybersecurity work", true
		}
		return "", false
	}
}

// daybreakEnableError rechecks the selected model at save time, including a
// staged Cloud model change (Rust ChatWidget::daybreak_enable_error, #70381).
func (m *Model) daybreakEnableError() string {
	if m == nil || m.State == nil {
		return ""
	}
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	switch m.modelDaybreakSupport(modelID) {
	case daybreakSupportOptional, daybreakSupportRequired:
		return ""
	case daybreakSupportStandardOnly:
		return fmt.Sprintf("Daybreak is unavailable for %s.", modelID)
	default:
		return fmt.Sprintf("Couldn\u2019t verify Daybreak for %s.", modelID)
	}
}

// applyDaybreakCommand toggles the thread's Daybreak preference and persists it
// without starting a turn (Rust SlashCommand::Daybreak).
func (m *Model) applyDaybreakCommand() bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if !m.daybreakFeatureEnabled() {
		return nil
	}
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	if m.modelRequiresDaybreak(modelID) {
		m.addInfoHistoryMessage(modelID + " requires Daybreak. Use /model to choose a model with Standard access.")
		return nil
	}
	if !m.daybreakEnabled {
		if !m.daybreakAccountEligible() {
			m.addErrorHistoryMessage("Daybreak requires the OpenAI provider with either ChatGPT sign-in or an API key with Daybreak support enabled.")
			return nil
		}
		if available, known := m.daybreakCatalogAvailability(); !available {
			if known {
				m.addInfoHistoryMessage("Daybreak is not available for this account. Apply at https://openai.com/form/enterprise-trusted-access-for-cyber/. Learn more at https://help.openai.com/en/articles/20001326.")
			} else {
				m.addErrorHistoryMessage("Daybreak availability could not be determined from the connected host's model catalog.")
			}
			return nil
		}
	}
	threadID := strings.TrimSpace(m.currentThreadID())
	if threadID == "" {
		m.addErrorHistoryMessage("Daybreak is unavailable until the thread starts.")
		return nil
	}
	return m.setDaybreakPreference(!m.daybreakEnabled)
}

// setDaybreakPreference persists and applies one Daybreak selection. It never
// retries the refused request.
func (m *Model) setDaybreakPreference(enabled bool) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if enabled {
		if message := m.daybreakEnableError(); message != "" {
			m.addErrorHistoryMessage(message)
			return nil
		}
	}
	threadID := strings.TrimSpace(m.currentThreadID())
	if threadID == "" {
		m.addErrorHistoryMessage("Daybreak is unavailable until the thread starts.")
		return nil
	}
	if m.onUpdateDaybreak != nil {
		if err := m.onUpdateDaybreak(threadID, enabled); err != nil {
			m.addErrorHistoryMessage(fmt.Sprintf("Failed to save Daybreak preference: %v", err))
			return nil
		}
	}
	m.daybreakEnabled = enabled && m.daybreakFeatureEnabled()
	if !m.daybreakEnabled {
		m.daybreakPauseNoticeModel = ""
	}
	if enabled {
		m.addInfoHistoryMessage("Daybreak on. Applies to new turns.")
	} else {
		m.addInfoHistoryMessage("Daybreak off. Applies to new turns.")
	}
	m.notice = ""
	m.refreshTranscript()
	return m.refreshStatusControlsCmd()
}

// catalogRequiresDaybreak reports whether the catalog marks this model as
// Daybreak-only (Rust ChatWidget::catalog_requires_daybreak, #70381).
func (m *Model) catalogRequiresDaybreak(model string) bool {
	return m.modelDaybreakSupport(model) == daybreakSupportRequired
}

// modelRequiresDaybreak reports whether this account is eligible and the model
// can only be used with Daybreak.
func (m *Model) modelRequiresDaybreak(model string) bool {
	return m.daybreakAccountEligible() && m.catalogRequiresDaybreak(model)
}

// pausedDaybreakModel returns the selected Standard-only model while the saved
// thread preference remains on. Daybreak is temporarily paused for that model
// and resumes automatically on a compatible model.
func (m *Model) pausedDaybreakModel() string {
	if m == nil || m.State == nil || !m.daybreakEnabled || !m.daybreakAccountEligible() {
		return ""
	}
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	if m.modelDaybreakSupport(modelID) == daybreakSupportStandardOnly {
		return modelID
	}
	return ""
}

// daybreakEnabledForModel reports whether Daybreak applies to turns served by
// this model. Side conversations always use Standard; saved preferences are
// overridden by Daybreak-required models and paused for Standard-only ones.
func (m *Model) daybreakEnabledForModel(model string) bool {
	if m == nil || m.inSideConversation() {
		return false
	}
	model = strings.TrimSpace(model)
	if !m.daybreakEnabled {
		return m.modelRequiresDaybreak(model)
	}
	paused := m.pausedDaybreakModel()
	return paused == "" || paused != model
}

// notifyDaybreakChange emits the model-switch/catalog-refresh notice after the
// selected model's support changes (Rust ChatWidget::notify_daybreak_change).
func (m *Model) notifyDaybreakChange(wasPaused bool) {
	if m == nil || m.State == nil || !m.daybreakEnabled || !m.daybreakAccountEligible() ||
		m.inSideConversation() || strings.TrimSpace(m.currentThreadID()) == "" {
		return
	}
	modelID, _, _ := m.selectedModelAndEffortForStatus()
	support := m.modelDaybreakSupport(modelID)
	switch {
	case !wasPaused && support == daybreakSupportStandardOnly:
		cell := historycell.NewWarningEvent(fmt.Sprintf(
			"Daybreak is unavailable for %s. You can continue with standard safeguards. Daybreak will resume automatically when you switch to a compatible model.",
			modelID,
		))
		cell.VisibleInTranscript = true
		m.applyHistoryCell(cell)
		m.refreshTranscript()
		m.daybreakPauseNoticeModel = modelID
	case wasPaused && support.supported():
		m.addInfoHistoryMessage("Daybreak is back on for " + modelID + ".")
		m.refreshTranscript()
		m.daybreakPauseNoticeModel = ""
	}
}

// syncDaybreakFeatureGate re-applies cli_daybreak to the live thread
// preference after a feature toggle or configuration reload (Rust
// ChatWidget::set_daybreak_enabled).
func (m *Model) syncDaybreakFeatureGate() {
	if m == nil {
		return
	}
	m.daybreakEnabled = m.daybreakEnabled && m.daybreakFeatureEnabled()
}
