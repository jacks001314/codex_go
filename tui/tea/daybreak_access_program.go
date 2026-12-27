package tea

import (
	"fmt"
	"strings"
)

// cyberAccessProgramForTurn selects the explicit cyber program for a TUI turn
// (Rust daybreak::program_for_turn #49859): eligible accounts use the catalog's
// standard program with Daybreak off and daybreak_blue with it on.
func (m *Model) cyberAccessProgramForTurn() (string, error) {
	if m == nil || m.State == nil {
		return "", nil
	}
	modelID := strings.TrimSpace(m.State.Model)
	return m.cyberAccessProgramForModelWithSide(modelID, m.isDaybreakSideChatThread(m.currentThreadID()))
}

// cyberAccessProgramForModel resolves the program for one serving model. A
// staged Cloud selection asks for the program of the model that will serve the
// next turn, mirroring Rust statusline_state (#65816).
func (m *Model) cyberAccessProgramForModel(modelID string) (string, error) {
	return m.cyberAccessProgramForModelWithSide(modelID, m.isDaybreakSideChatThread(m.currentThreadID()))
}

func (m *Model) cyberAccessProgramForModelWithSide(modelID string, sideChat bool) (string, error) {
	if m == nil || m.State == nil {
		return "", nil
	}
	modelID = strings.TrimSpace(modelID)
	eligible := m.daybreakAccountEligible()
	if sideChat {
		if m.catalogRequiresDaybreak(modelID) {
			return "", fmt.Errorf("%s requires Daybreak. Side chats need a model with Standard access.", modelID)
		}
		return m.cyberAccessProgramForModelCore(modelID, eligible, false)
	}
	enabled := m.daybreakEnabled
	if !eligible {
		if enabled {
			return "", fmt.Errorf("Daybreak requires the OpenAI provider with either ChatGPT sign-in or an API key with Daybreak support enabled. Turn it off to continue.")
		}
		return "", nil
	}
	return m.cyberAccessProgramForModelCore(modelID, true, m.daybreakEnabledForModel(modelID))
}

// cyberAccessProgramForModelCore mirrors Rust daybreak::program_for_turn.
func (m *Model) cyberAccessProgramForModelCore(modelID string, eligible bool, enabled bool) (string, error) {
	if !eligible {
		return "", nil
	}
	option, ok := m.currentModelCatalogOption(modelID)
	if !ok || len(option.AvailableCyberPrograms) == 0 {
		// Missing or empty discovery metadata preserves the server's automatic
		// treatment (Rust #53717). An unlisted explicit model ID is handled the
		// same way.
		return "", nil
	}
	programs := option.AvailableCyberPrograms
	if enabled {
		if program := daybreakProgram(programs); program != "" {
			return program, nil
		}
		return "", fmt.Errorf("Daybreak support for model %s could not be confirmed by the connected server. Use /daybreak to turn it off, or choose a compatible model and server.", modelID)
	}
	for _, program := range programs {
		if strings.EqualFold(strings.TrimSpace(program), "standard") {
			return "standard", nil
		}
	}
	return "", fmt.Errorf("%s requires Daybreak. Choose a model with Standard access.", modelID)
}

// standardRetryProgram mirrors Rust ChatWidget::standard_retry_program (#70381):
// a retry of a turn whose Daybreak preference was paused must explicitly ask
// for Standard access rather than relying on the server default.
func (m *Model) standardRetryProgram(modelID string) (string, error) {
	modelID = strings.TrimSpace(modelID)
	if _, err := m.cyberAccessProgramForStandard(modelID); err != nil {
		return "", err
	}
	return "standard", nil
}

// cyberAccessProgramForStandard resolves the explicit Standard-only program for
// a retry or side chat. Missing metadata cannot prove Standard access.
func (m *Model) cyberAccessProgramForStandard(modelID string) (string, error) {
	modelID = strings.TrimSpace(modelID)
	program, err := m.cyberAccessProgramForModelCore(modelID, m != nil && m.State != nil && m.daybreakAccountEligible(), false)
	if err != nil {
		return "", err
	}
	if program != "" {
		return program, nil
	}
	return "", fmt.Errorf("Couldn\u2019t verify Standard access for %s.", modelID)
}

// canRetryWithModel mirrors Rust ChatWidget::can_retry_with_model: a
// faster-model retry is not consent to turn Daybreak on.
func (m *Model) canRetryWithModel(modelID string) bool {
	if m == nil || m.State == nil {
		return false
	}
	return !m.catalogRequiresDaybreak(modelID) ||
		(m.daybreakEnabled && m.daybreakAccountEligible())
}

// canRetryTurnWithModel mirrors Rust ChatWidget::can_retry_turn_with_model
// (#70381): a turn that was submitted while its Daybreak preference was paused
// must be retried with provable Standard access.
func (m *Model) canRetryTurnWithModel(modelID string, daybreakPaused bool) bool {
	if daybreakPaused {
		_, err := m.standardRetryProgram(modelID)
		return err == nil
	}
	return m.canRetryWithModel(modelID)
}
