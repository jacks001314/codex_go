package exec

import (
	"errors"

	"codex_go/config"
)

// execLocalSessionNotAllowedMessage is Rust #65609's Session::initialize
// rejection verbatim, so `codex exec` fails with the same text as the
// app-server when managed requirements forbid local sessions.
const execLocalSessionNotAllowedMessage = "Local sessions are not allowed on this device."

// validateExecLocalSessionAllowed mirrors Rust #65609: the policy applies to the
// device hosting Core regardless of the executor, and `codex exec` initializes a
// session before the turn runs, so the run has to fail before it starts.
func validateExecLocalSessionAllowed(cfg *config.Config) error {
	if cfg == nil || cfg.Requirements == nil || cfg.Requirements.LocalAllowed() {
		return nil
	}
	return errors.New(execLocalSessionNotAllowedMessage)
}
