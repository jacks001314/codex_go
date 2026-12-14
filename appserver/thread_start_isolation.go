package appserver

// Rust parity: codex-rs/core/src/thread_manager.rs `ExplicitSessionInstructions`
// and `SessionIsolation::Explicit`, plus
// codex-rs/app-server/src/request_processors/thread_processor.rs
// `isolated_dynamic_tools` (#67966, #67973).
//
// A host can start a fresh ephemeral thread whose model context is exactly the
// instructions it supplies: no local prompts, workspace context, skills, MCP
// servers or prior history. The host can pin the tool catalog to the dynamic
// tools it sends, and managed hooks stay available without granting project
// trust.

import (
	"strings"

	"codex_go/session"
	"codex_go/turn"
)

const (
	// threadStartIsolatedDynamicToolsExtraKey marks a thread started under the
	// experimental dynamic-only startup policy. The turn path consults it to
	// keep local context and configured servers out of the model request.
	threadStartIsolatedDynamicToolsExtraKey = "isolated_dynamic_tools"

	isolatedDynamicToolsMissingInstructionsMessage = "isolated dynamic tools require explicit baseInstructions and developerInstructions"
	isolatedFreshEphemeralThreadMessage            = "explicit isolation or a fixed dynamic tool catalog requires a fresh ephemeral thread"
	isolatedInheritedSettingsMessage               = "explicit isolation requires a fresh ephemeral thread without environments, capability roots or inherited settings"
	cannotResumeIsolatedThreadMessage              = "cannot resume an explicitly isolated thread"
	isolatedDelegatedReviewMessage                 = "This session policy does not support delegated reviews. Use turn/start."
)

// threadStartRequestsIsolation reports whether the request asks for the
// experimental isolated dynamic tool startup policy.
func threadStartRequestsIsolation(params *ThreadStartParams) bool {
	return params != nil && params.IsolatedDynamicTools != nil && *params.IsolatedDynamicTools
}

// threadStartIsolationError mirrors the Rust startup policy checks: the host has
// to supply both instruction layers, and isolation only applies to a fresh
// ephemeral thread without environments, capability roots or an inherited
// session.
func threadStartIsolationError(params *ThreadStartParams) error {
	if !threadStartRequestsIsolation(params) {
		return nil
	}
	if params.BaseInstructions == nil || params.DeveloperInstructions == nil {
		return jsonRPCInvalidRequest(isolatedDynamicToolsMissingInstructionsMessage)
	}
	if !params.Ephemeral {
		return jsonRPCInvalidRequest(isolatedFreshEphemeralThreadMessage)
	}
	if len(params.Environments) > 0 || params.InheritedSessionID != nil || len(params.SelectedCapabilityRoots) > 0 {
		return jsonRPCInvalidRequest(isolatedInheritedSettingsMessage)
	}
	return nil
}

// threadRecordIsolatedDynamicTools reports whether a stored thread was started
// under explicit isolation.
func threadRecordIsolatedDynamicTools(record *session.Record) bool {
	if record == nil {
		return false
	}
	value, ok := record.Metadata.Extra[threadStartIsolatedDynamicToolsExtraKey].(bool)
	return ok && value
}

// threadIsIsolated reports whether the record, or the live thread that owns the
// same id, was started under explicit isolation. A resume can name a live
// thread through a host-supplied rollout path that carries no saved marker.
func (r *Router) threadIsIsolated(record *session.Record) bool {
	if threadRecordIsolatedDynamicTools(record) {
		return true
	}
	if r == nil || record == nil {
		return false
	}
	// A fresh isolated thread exists only in memory, so the live-manager record is
	// the authoritative marker.
	if ephemeral, ok := r.threadManager().EphemeralRecord(record.ID, false); ok && threadRecordIsolatedDynamicTools(ephemeral) {
		return true
	}
	live, err := r.readThreadRecord(record.ID, true, false)
	return err == nil && threadRecordIsolatedDynamicTools(live)
}

// realtimeUnderIsolationMessage is the Rust #67966 rejection text for realtime
// startup under explicit isolation.
const realtimeUnderIsolationMessage = "Realtime startup can inherit workspace context and is unavailable with explicit isolation."

// threadIsIsolatedByID reports whether the named thread was started under
// explicit isolation, using the stored marker rather than the request shape.
func (r *RuntimeRouter) threadIsIsolatedByID(threadID string) bool {
	id := strings.TrimSpace(threadID)
	if r == nil || id == "" {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(id), true, false)
	return err == nil && threadRecordIsolatedDynamicTools(record)
}

// isolatedDynamicToolsAllowlist narrows an explicitly isolated session to the
// dynamic tools the host supplied for the turn. A thread allowlist still
// applies, so the host cannot widen its own restriction.
func isolatedDynamicToolsAllowlist(threadAllowlist *[]string, params *turn.TurnStartParams) *[]string {
	names := []string{}
	if params != nil {
		names = turn.DynamicToolSpecNames(params.DynamicTools)
	}
	if threadAllowlist != nil {
		allowed := make(map[string]struct{}, len(*threadAllowlist))
		for _, name := range *threadAllowlist {
			allowed[strings.TrimSpace(name)] = struct{}{}
		}
		filtered := make([]string, 0, len(names))
		for _, name := range names {
			if _, ok := allowed[name]; ok {
				filtered = append(filtered, name)
			}
		}
		names = filtered
	}
	return &names
}

// threadStartIsolationExtra records the isolation mode on the new thread.
func threadStartIsolationExtra(extra map[string]any, params *ThreadStartParams) {
	if !threadStartRequestsIsolation(params) || extra == nil {
		return
	}
	extra[threadStartIsolatedDynamicToolsExtraKey] = true
}
