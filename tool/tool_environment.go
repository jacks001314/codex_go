package tool

import (
	"errors"
	"fmt"
	"strings"

	"codex_go/execserver"
)

// Rust #65434 `ResolveEnvError`: a turn resolves a call to the sole selected
// execution environment, and a multi-environment turn has no default at all.
var (
	// ErrToolEnvironmentNoSelection is Rust's `ResolveEnvError::NoSelection`.
	ErrToolEnvironmentNoSelection = errors.New("No execution environment is selected for this turn.")
	// ErrToolEnvironmentTargetRequired is Rust's `ResolveEnvError::TargetRequired`.
	ErrToolEnvironmentTargetRequired = errors.New("environment_id is required when multiple environments are selected.")
)

// ToolEnvironmentTargetRequiredPatchError is the apply_patch-specific wording
// Rust #65434 gives the multi-environment rejection: the patch header has to
// name the environment.
const ToolEnvironmentTargetRequiredPatchError = "Multiple environments are attached. Add `*** Environment ID: <id>` on its own line immediately after `*** Begin Patch` with an ID from `<environment_context>`."

// ToolEnvironmentNotSelectedError is Rust's `ResolveEnvError::NotSelected`.
func ToolEnvironmentNotSelectedError(environmentID string) error {
	return fmt.Errorf("unknown turn environment id `%s`", environmentID)
}

// ToolEnvironmentUnavailableError is Rust's `ResolveEnvError::Unavailable`.
func ToolEnvironmentUnavailableError(environmentID string) error {
	return fmt.Errorf("Selected environment `%s` is unavailable.", environmentID)
}

// ResolveToolEnvironment mirrors Rust's `TurnEnvironmentSnapshot::resolve_env`
// (codex-rs/core/src/environment_selection.rs, Rust #65434) for the
// environment-backed handlers apply_patch, view_image and request_permissions.
//
// The returned value is the environment the call resolved to; an empty string is
// the implicit local environment. A call that names an environment the turn did
// not select is unknown. A selected environment without a usable executor is
// reported as unavailable, and a turn with several selections has no default, so
// an untargeted call is rejected instead of depending on selection order or
// executor readiness. This form has no filesystem provider, so a selected remote
// environment can never look usable; handlers that own an execution surface use
// ResolveToolEnvironmentFileSystem.
func ResolveToolEnvironment(check *UnifiedExecEnvironmentCheck, environmentID string) (string, error) {
	return resolveToolEnvironmentID(check, nil, environmentID)
}

// ResolveToolEnvironmentFileSystem resolves the environment a handler executes
// against and returns that environment's filesystem, mirroring Rust's
// `resolve_env` -> `turn_environment.environment.get_filesystem()`
// (codex-rs/exec-server/src/environment.rs:1171, Rust #20647 `78421face0`).
//
// The returned filesystem is the selected environment's: remote for a selected
// exec-server environment, in-process local otherwise. When no provider is
// wired, or the provider does not know the resolved id, the handler keeps its
// local filesystem rooted at `localCWD` (the pre-existing behavior).
func ResolveToolEnvironmentFileSystem(check *UnifiedExecEnvironmentCheck, provider EnvironmentFileSystemProvider, environmentID string, localCWD string) (EnvironmentFileSystem, string, error) {
	resolved, err := resolveToolEnvironmentID(check, provider, environmentID)
	if err != nil {
		return nil, "", err
	}
	if provider != nil {
		if fileSystem, ok := provider.FileSystemFor(resolved); ok && fileSystem != nil {
			return fileSystem, resolved, nil
		}
	}
	return localEnvironmentFileSystem{cwd: strings.TrimSpace(localCWD)}, resolved, nil
}

func resolveToolEnvironmentID(check *UnifiedExecEnvironmentCheck, provider EnvironmentFileSystemProvider, environmentID string) (string, error) {
	if check == nil {
		// The host resolved no readiness (pre-#50962 behavior), so keep the
		// historical handling instead of rejecting selectors the host never
		// modelled.
		return strings.TrimSpace(environmentID), nil
	}
	requested := strings.TrimSpace(environmentID)
	if requested != "" {
		// Identity is checked before readiness, and the live registry is never
		// consulted: an id the turn did not select is unknown even when an
		// executor with that id exists.
		if !check.selectsEnvironment(requested) {
			return "", ToolEnvironmentNotSelectedError(requested)
		}
		if toolEnvironmentUsable(check, provider, requested) {
			return requested, nil
		}
		return "", toolEnvironmentUnavailableErrorForMode(check, requested)
	}
	selections := check.environmentSelections()
	switch len(selections) {
	case 0:
		return "", ErrToolEnvironmentNoSelection
	case 1:
	default:
		return "", ErrToolEnvironmentTargetRequired
	}
	only := selections[0]
	if toolEnvironmentUsable(check, provider, only) {
		return only, nil
	}
	return "", toolEnvironmentUnavailableErrorForMode(check, firstNonEmptyString(only, execserver.LocalEnvironmentID))
}

// toolEnvironmentUnavailableErrorForMode mirrors Rust ResolveEnvError::for_model
// in truthful mode: distinguish starting/failed startup from generic unavailability.
func toolEnvironmentUnavailableErrorForMode(check *UnifiedExecEnvironmentCheck, environmentID string) error {
	if check != nil && check.TruthfulStatus {
		for _, selected := range check.SelectedEnvironmentIDs {
			if strings.TrimSpace(selected) == environmentID {
				if check.ReadyEnvironmentIDs == nil {
					return ToolEnvironmentStartingError(environmentID)
				}
				break
			}
		}
		if reason, failed := check.EnvironmentFailures[environmentID]; failed {
			return ToolEnvironmentFailedError(environmentID, reason)
		}
		return ToolEnvironmentStartingError(environmentID)
	}
	return ToolEnvironmentUnavailableError(environmentID)
}

func ToolEnvironmentStartingError(environmentID string) error {
	return fmt.Errorf("Environment `%s` is starting.", environmentID)
}

func ToolEnvironmentFailedError(environmentID, reason string) error {
	return fmt.Errorf("Environment `%s` failed to start: %s", environmentID, truncateUTF8Bytes(strings.TrimSpace(reason), maxWaitForEnvironmentFailureBytes))
}

// environmentSelections lists every environment the turn selected, in selection
// order (Rust `TurnEnvironmentSnapshot::environments`). Go leaves the implicit
// local environment out of the host-reported selections, so an empty list is one
// selection of it.
func (c *UnifiedExecEnvironmentCheck) environmentSelections() []string {
	if c == nil {
		return nil
	}
	selections := make([]string, 0, len(c.SelectedEnvironmentIDs))
	for _, id := range c.SelectedEnvironmentIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		selections = append(selections, id)
	}
	if len(selections) == 0 {
		// The implicit local environment: an empty id, exactly what the
		// handlers use for the in-process executor.
		return []string{""}
	}
	return selections
}

// validatesTerminalEnvironment mirrors Rust's `terminal_session_for_input`
// environment validation (Rust #65434): a turn with at most one selection has to
// resolve its default, and the running session's environment has to be one of
// the turn's selections.
func (c *UnifiedExecEnvironmentCheck) validateTerminalEnvironment(terminalEnvironmentID string) error {
	if c == nil {
		return nil
	}
	if len(c.environmentSelections()) <= 1 {
		if _, err := resolveToolEnvironmentID(c, nil, ""); err != nil {
			return err
		}
	}
	id := strings.TrimSpace(terminalEnvironmentID)
	if c.selectsEnvironment(id) {
		return nil
	}
	return ToolEnvironmentNotSelectedError(firstNonEmptyString(id, execserver.LocalEnvironmentID))
}

// selectsEnvironment reports whether the turn selected this environment. Go
// keeps the implicit local environment out of the host-reported selection list
// but always keeps its executor, so naming it is never unknown; the readiness
// check still decides whether it is usable.
func (c *UnifiedExecEnvironmentCheck) selectsEnvironment(environmentID string) bool {
	if c == nil {
		return true
	}
	id := strings.TrimSpace(environmentID)
	if id == "" || isLocalEnvironmentID(id) {
		return true
	}
	return c.selects(id)
}

// toolEnvironmentUsable reports whether the selected environment has an executor
// this turn can use (Rust `TurnEnvironmentState::Ready`). Go models that as the
// host-resolved usable executors plus the always-usable implicit local
// environment.
func toolEnvironmentUsable(check *UnifiedExecEnvironmentCheck, provider EnvironmentFileSystemProvider, environmentID string) bool {
	normalized := strings.TrimSpace(environmentID)
	if normalized == "" {
		normalized = execserver.LocalEnvironmentID
	}
	if check != nil && check.ReadyEnvironmentIDs != nil {
		ready := false
		for _, id := range check.ReadyEnvironmentIDs {
			if strings.TrimSpace(id) == normalized {
				ready = true
				break
			}
		}
		if !ready {
			return false
		}
		if normalized == execserver.LocalEnvironmentID {
			return true
		}
		if provider == nil {
			return false
		}
		_, ok := provider.FileSystemFor(normalized)
		return ok
	}
	if normalized == execserver.LocalEnvironmentID {
		return check == nil || check.ReadyEnvironmentCount > 0
	}
	if provider == nil {
		return false
	}
	_, ok := provider.FileSystemFor(normalized)
	return ok
}
