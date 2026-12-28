package tea

import (
	"strings"
)

// pinPersistentTurnForSubmission mirrors Rust #67313 input_submission.rs:
// an ordinary submission rendered into history pins the persistent selection
// (including a staged Cloud reasoning effort) before turn.started arrives.
func (m *Model) pinPersistentTurnForSubmission(request SubmitRequest) {
	if m == nil || m.isAgentTurnRunning() || request.DuringTurn {
		return
	}
	switch strings.ToLower(strings.TrimSpace(request.TurnTrigger)) {
	case "", "user":
	default:
		return
	}
	effort := strings.TrimSpace(request.ReasoningEffort)
	if effort == "" {
		_, effort, _ = m.selectedModelAndEffortForStatus()
	}
	m.persistentTurn = strings.EqualFold(effort, "persistent")
	m.sleepItemID = ""
}

func (m *Model) acceptedReasoningEffortIsPersistent() bool {
	if m == nil || m.State == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(m.State.EffectiveReasoningEffort()), "persistent")
}

func (m *Model) selectedReasoningEffortIsPersistent() bool {
	if m == nil || m.State == nil {
		return false
	}
	_, effort, _ := m.selectedModelAndEffortForStatus()
	return strings.EqualFold(strings.TrimSpace(effort), "persistent")
}
