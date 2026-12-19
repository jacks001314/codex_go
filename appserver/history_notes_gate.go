package appserver

import (
	"codex_go/config"
	"codex_go/turn"
)

// historyNotesEnabledForTurn mirrors Rust's HistoryNotesExtension gate
// (backend_if_enabled, #69017): the configuration captured with the step decides
// whether the history-notes tools, the prompt context, and history ingestion are
// active. The backend itself stays resolvable for any eligible OpenAI provider
// with Codex backend auth, so a later thread configuration change cannot remove
// the surface of a step that already captured an enabled configuration.
func (r *RuntimeRouter) historyNotesEnabledForTurn(cfg *config.Config, params *turn.TurnStartParams) bool {
	if cfg == nil {
		return false
	}
	if cfg.HistoryNotesEnabled() {
		return true
	}
	return r != nil && r.experimentalContextManagementEligible(cfg, params)
}
