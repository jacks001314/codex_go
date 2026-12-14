package tea

import (
	"fmt"
	"strings"

	codextui "codex_go/tui"
	historycell "codex_go/tui/history_cell"
)

// cloudModelSelection is a model/effort pair chosen for a Cloud thread's next
// user turn. A Cloud conversation's accepted settings belong to the server, so
// the TUI keeps the choice beside the thread until the server admits the turn.
// Rust carries the same tuple in PendingCloudTurnSettings; this is the TUI-side
// state needed to paint and submit it, not a copy of the app-server type.
type cloudModelSelection struct {
	Model  string
	Effort string
}

func normalizeCloudModelSelection(selection cloudModelSelection) (cloudModelSelection, bool) {
	selection.Model = strings.TrimSpace(selection.Model)
	selection.Effort = strings.TrimSpace(selection.Effort)
	return selection, selection.Model != ""
}

// stagesCloudModelSelections reports whether model choices are staged for the
// next turn instead of replacing the accepted thread settings. Go marks native
// Cloud conversations with ServerOwnedSettings because their execution
// settings live on the server.
func (m *Model) stagesCloudModelSelections() bool {
	return m != nil && m.serverOwnedSettings && m.State != nil
}

// currentCloudStagedModel returns the displayed thread's pending selection.
func (m *Model) currentCloudStagedModel() (cloudModelSelection, bool) {
	if !m.stagesCloudModelSelections() || len(m.cloudStagedModels) == 0 {
		return cloudModelSelection{}, false
	}
	threadID := strings.TrimSpace(m.State.ThreadID)
	if threadID == "" {
		return cloudModelSelection{}, false
	}
	selection, ok := m.cloudStagedModels[threadID]
	if !ok {
		return cloudModelSelection{}, false
	}
	return normalizeCloudModelSelection(selection)
}

// selectedModelAndEffortForStatus mirrors Rust selected_model_and_effort: a
// staged Cloud choice wins until its turn is admitted; otherwise the accepted
// session settings are used. The final result reports whether the staged model
// differs from the accepted model, which is when service-tier metadata belongs
// to another model and must not decorate the preview.
func (m *Model) selectedModelAndEffortForStatus() (string, string, bool) {
	if m == nil || m.State == nil {
		return "", "", false
	}
	if staged, ok := m.currentCloudStagedModel(); ok {
		return staged.Model, staged.Effort, staged.Model != strings.TrimSpace(m.State.Model)
	}
	return strings.TrimSpace(m.State.Model), strings.TrimSpace(m.State.EffectiveReasoningEffort()), false
}

// stageCloudModelSelection records a model/effort choice for the next Cloud
// turn. It deliberately leaves State.Model and the accepted reasoning effort
// alone: /status keeps showing the serving model until admission (Rust #65816).
// The pending speed follows the staged model the way Rust drops a speed the
// newly selected model does not advertise.
func (m *Model) stageCloudModelSelection(model string, effort string) bool {
	if !m.stagesCloudModelSelections() {
		return false
	}
	selection, ok := normalizeCloudModelSelection(cloudModelSelection{Model: model, Effort: effort})
	if !ok {
		return false
	}
	threadID := strings.TrimSpace(m.State.ThreadID)
	if threadID == "" {
		return false
	}
	if m.cloudStagedModels == nil {
		m.cloudStagedModels = map[string]cloudModelSelection{}
	}
	m.cloudStagedModels[threadID] = selection

	// Rust stage_cloud_model_selection keeps the pending speed when the chosen
	// model advertises it and drops it otherwise. A same-model restage leaves
	// the current speed untouched.
	if selection.Model != strings.TrimSpace(m.State.Model) {
		if option, ok := m.modelCommandCatalogOption(selection.Model, false); ok {
			previous := strings.TrimSpace(m.State.ServiceTier)
			configured := previous
			if configured == "" {
				configured = strings.TrimSpace(m.savedServiceTier)
			}
			effective := codextui.EffectiveServiceTier(configured, option, m.featureSettings)
			m.State.ServiceTier = effective
			if previous != "" && previous != codextui.ServiceTierDefaultRequestValue && effective != previous {
				tier := previous
				if tier == codextui.ServiceTierFastRequestValue {
					tier = "fast"
				}
				m.applyHistoryCell(historycell.NewWarningEvent(fmt.Sprintf(
					"%s does not support %s speed. Cleared the pending speed change.",
					selection.Model, tier,
				)))
			}
		}
		// Rust sync_service_tier_commands now keys on the staged model.
		m.refreshServiceTierCommands()
	}
	m.refreshStatusControls()
	return true
}

// noteCloudStagedModelSubmitted remembers that the next admitted turn carries
// the staged selection. turn.started consumes it; a rejection or unconfirmed
// submission leaves the selection staged for a retry.
func (m *Model) noteCloudStagedModelSubmitted(threadID string) {
	if !m.stagesCloudModelSelections() {
		return
	}
	m.cloudStagedSubmissionThreadID = strings.TrimSpace(threadID)
}

// acceptStagedCloudModelSelection applies the pending choice after the server
// admitted the turn that carried it. Rust clears PendingCloudTurnSettings and
// keeps showing the accepted selection, so the status line does not change.
func (m *Model) acceptStagedCloudModelSelection(threadID string) bool {
	if !m.stagesCloudModelSelections() || len(m.cloudStagedModels) == 0 {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		threadID = strings.TrimSpace(m.State.ThreadID)
	}
	selection, ok := normalizeCloudModelSelection(m.cloudStagedModels[threadID])
	if !ok {
		return false
	}
	// Only the turn that actually carried the selection may accept it; a
	// replayed turn.started for another turn leaves the pending choice intact.
	if strings.TrimSpace(m.cloudStagedSubmissionThreadID) != threadID {
		return false
	}
	delete(m.cloudStagedModels, threadID)
	m.cloudStagedSubmissionThreadID = ""
	m.State.Model = selection.Model
	if m.State.PlanMode {
		m.State.PlanModeReasoningEffort = selection.Effort
		if strings.EqualFold(selection.Effort, "ultra") {
			m.State.ReasoningEffort = selection.Effort
		}
	} else {
		m.State.ReasoningEffort = selection.Effort
	}
	m.refreshServiceTierCommands()
	m.refreshStatusControls()
	return true
}

// reconcileCloudStagedModel drops a pending choice once authoritative thread
// settings already report the same model and effort, so a server-driven
// settings update cannot leave a stale status override behind.
func (m *Model) reconcileCloudStagedModel() {
	selection, ok := m.currentCloudStagedModel()
	if !ok || m.State == nil {
		return
	}
	acceptedEffort := strings.TrimSpace(m.State.EffectiveReasoningEffort())
	if selection.Model != strings.TrimSpace(m.State.Model) || selection.Effort != acceptedEffort {
		return
	}
	delete(m.cloudStagedModels, strings.TrimSpace(m.State.ThreadID))
	if strings.TrimSpace(m.cloudStagedSubmissionThreadID) == strings.TrimSpace(m.State.ThreadID) {
		m.cloudStagedSubmissionThreadID = ""
	}
	// The /model row follows the staged choice (#67878), so dropping one must
	// refresh the label if the slash menu is open.
	m.refreshSlashPopup()
}

// cloudSelectionAppliesToSubmission mirrors Rust's gate on staged Cloud
// settings: only an ordinary user turn consumes them (not a steer, question
// answer, or automatic goal continuation).
func cloudSelectionAppliesToSubmission(request SubmitRequest) bool {
	if request.DuringTurn {
		return false
	}
	if request.Source == SubmitSourceQuestionAnswer || request.Source == SubmitSourceSafetyRecourse {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(request.TurnTrigger)) {
	case "", "user":
		return true
	default:
		return false
	}
}
