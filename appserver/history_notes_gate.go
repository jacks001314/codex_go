package appserver

import (
	"codex_go/config"
	"codex_go/turn"
)

// historyNotesSelectionForTurn resolves Rust's HistoryNotesConfig for the
// captured step configuration (#70013/#70026): tools.history and
// tools.notes.enabled resolve independently against the active token-budget
// preference, and tools.notes.recent selects none/names/content preloading.
func (r *RuntimeRouter) historyNotesSelectionForTurn(cfg *config.Config, params *turn.TurnStartParams) config.HistoryNotesConfig {
	if cfg == nil {
		return config.HistoryNotesConfig{}
	}
	selection := cfg.HistoryNotes()
	if r != nil && r.experimentalContextManagementEligible(cfg, params) {
		return cfg.HistoryNotesWithExperimentalContext()
	}
	return selection
}

// historyNotesEnabledForTurn reports whether any history/notes surface is
// active for the step. Tool registration and hint preloading use the more
// precise selection above.
func (r *RuntimeRouter) historyNotesEnabledForTurn(cfg *config.Config, params *turn.TurnStartParams) bool {
	return r.historyNotesSelectionForTurn(cfg, params).Enabled()
}
