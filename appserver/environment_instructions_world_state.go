package appserver

import (
	"encoding/json"
	"strings"

	"codex_go/config"
	"codex_go/features"
	"codex_go/session"
)

const (
	environmentsInstructionsOpenTag  = "<environments_instructions>"
	environmentsInstructionsCloseTag = "</environments_instructions>"
)

// environmentsInstructionsText mirrors Rust EnvironmentsInstructions (#70444).
// It is emitted only with truthful_environment_status enabled, preserving the
// feature-off prompt byte for byte.
func environmentsInstructionsText(statusMode environmentStatusMode, waitAvailable bool) string {
	waitGuidance := "Wait only when the current task needs that environment. Continue using tools that are already available for unrelated work."
	var status, recovery, nextAction string
	switch {
	case statusMode == environmentStatusModeInline:
		status = "An environment marked `starting` is not yet usable."
		recovery = ""
		nextAction = waitGuidance
	case waitAvailable:
		status = "A listed environment may still be starting or become unavailable between turns."
		recovery = " If a tool reports that an environment is starting and you need it, use `wait_for_environment`. A startup failure affects the whole environment. Report the cause if it blocks the task. Neither retrying commands nor waiting again restarts a failed environment."
		nextAction = waitGuidance
	default:
		status = "A listed environment may be offline."
		recovery = ""
		nextAction = "Continue using tools that are already available for unrelated work."
	}
	return environmentsInstructionsOpenTag +
		"\n## Execution environments\n" +
		"Execution environments are separate machines or workspaces with their own files, shell, and installed capabilities. `<environment_context>` lists the environments selected for this task.\n" +
		"\n" +
		status + " Its files, commands, AGENTS.md instructions, skills, plugins, and MCP tools may become available when startup completes." + recovery + "\n" +
		"\n" +
		nextAction + "\n" +
		environmentsInstructionsCloseTag
}

// environmentsInstructionsWorldStateInputItem persists and emits the one-time
// generic execution-environment guidance. Feature-off emits nothing, matching
// the pre-#70444 prompt.
func (r *RuntimeRouter) environmentsInstructionsWorldStateInputItem(threadID string, cfg *config.Config, waitAvailable bool, freshWindow bool) (any, error) {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "truthful_environment_status") || !cfg.IncludeEnvironmentContext() {
		return nil, nil
	}
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	alreadySent := false
	if len(state.EnvironmentsInstructions) > 0 {
		_ = json.Unmarshal(state.EnvironmentsInstructions, &alreadySent)
	}
	enabled := true
	state.EnvironmentsInstructions, err = json.Marshal(enabled)
	if err != nil {
		return nil, err
	}
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	if alreadySent && !freshWindow {
		return nil, nil
	}
	statusMode := environmentStatusModeForConfig(cfg)
	return modelInputTextMessage("developer", environmentsInstructionsText(statusMode, waitAvailable)), nil
}
