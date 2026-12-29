package appserver

import (
	"sort"
	"strings"

	"codex_go/session"
	"codex_go/turn"
)

// ThreadEnvironmentAttachParams attaches one prepared environment to the active
// turn and to this thread's inherited settings (Rust #66381
// `thread/environment/attach`).
type ThreadEnvironmentAttachParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	// EnvironmentID names a prepared environment.
	EnvironmentID string `json:"environmentId"`
	// CWD is the environment-rooted working directory the turn adds.
	CWD string `json:"cwd"`
}

// ThreadEnvironmentAttachResponse is empty: success is reported by the applied
// `thread/settings/updated` notification.
type ThreadEnvironmentAttachResponse struct{}

func (p *ThreadEnvironmentAttachParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" {
		return jsonRPCInvalidRequest("threadId is required")
	}
	if strings.TrimSpace(p.TurnID) == "" {
		return jsonRPCInvalidRequest("turnId is required")
	}
	if strings.TrimSpace(p.EnvironmentID) == "" {
		return jsonRPCInvalidRequest("environmentId is required")
	}
	if strings.TrimSpace(p.CWD) == "" {
		return jsonRPCInvalidRequest("cwd is required")
	}
	return nil
}

func (p *ThreadEnvironmentAttachParams) selection() map[string]any {
	return map[string]any{
		"environmentId": strings.TrimSpace(p.EnvironmentID),
		"cwd":           strings.TrimSpace(p.CWD),
	}
}

// handleThreadEnvironmentAttach ports Rust's EnvironmentAttach::apply: the
// environment is appended to the active turn's selections and to the thread's
// inherited settings, both lists are validated as a whole, and only a fully
// valid pair is published.
func (r *RuntimeRouter) handleThreadEnvironmentAttach(request *Request) (*ThreadEnvironmentAttachResponse, error) {
	var params ThreadEnvironmentAttachParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	params.ThreadID = strings.TrimSpace(params.ThreadID)
	params.TurnID = strings.TrimSpace(params.TurnID)
	active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, params.TurnID)
	if active == nil || active.Params == nil || active.SamplingInterrupt != nil {
		return nil, environmentAttachTurnInactive()
	}
	// A turn may override its thread's defaults, so each list grows from its own
	// selection before both are validated (Rust Session::append_environment).
	threadSelections := r.threadInheritedEnvironmentSelections(params.ThreadID)
	activeSelections := appendThreadEnvironmentSelection(cloneMapSlice(active.Params.Environments), params.selection())
	inherited := appendThreadEnvironmentSelection(threadSelections, params.selection())
	if err := r.validateTurnEnvironmentSelectionsForAttach(activeSelections, active.Params.Environments, params.EnvironmentID); err != nil {
		return nil, err
	}
	if err := r.validateTurnEnvironmentSelectionsForAttach(inherited, threadSelections, params.EnvironmentID); err != nil {
		return nil, err
	}
	if !r.updateActiveTurnRuntimeSettings(&turn.TurnSettingsUpdateParams{
		ThreadID:     params.ThreadID,
		TurnID:       params.TurnID,
		Environments: activeSelections,
	}) {
		return nil, environmentAttachTurnInactive()
	}
	// Committing the inherited selection persists it for later turns, refreshes
	// the turn's display roots, and emits the applied settings notification
	// (Rust thread_settings::emit_applied).
	if _, err := r.commitThreadSettingsUpdate(&SettingsUpdateParams{
		ThreadID:     params.ThreadID,
		Environments: &inherited,
	}, true); err != nil {
		return nil, err
	}
	return &ThreadEnvironmentAttachResponse{}, nil
}

func environmentAttachTurnInactive() error {
	return jsonRPCInvalidRequest("environment attach turn is no longer active")
}

// threadInheritedEnvironmentSelections returns the environment selections a
// thread uses for later turns.
func (r *RuntimeRouter) threadInheritedEnvironmentSelections(threadID string) []map[string]any {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false)
	if err != nil || record == nil {
		return nil
	}
	return environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
}

// appendThreadEnvironmentSelection adds a selection that is not already present
// and keeps the list ordered by environment id, matching Rust's append-then-sort.
func appendThreadEnvironmentSelection(selections []map[string]any, selection map[string]any) []map[string]any {
	environmentID := selectionEnvironmentID(selection)
	present := false
	for _, existing := range selections {
		if selectionEnvironmentID(existing) == environmentID {
			present = true
			break
		}
	}
	if !present {
		selections = append(selections, selection)
	}
	sort.SliceStable(selections, func(i, j int) bool {
		left, right := selectionEnvironmentID(selections[i]), selectionEnvironmentID(selections[j])
		if left != right {
			return left < right
		}
		return strings.TrimSpace(threadItemStringFromAnyMap(selections[i], "cwd")) <
			strings.TrimSpace(threadItemStringFromAnyMap(selections[j], "cwd"))
	})
	return selections
}

// validateTurnEnvironmentSelectionsForAttach mirrors Rust #70549
// Session::append_environment: existing inherited-offline targets stay bound
// even after deregistration, while the newly appended ID is always validated.
func (r *RuntimeRouter) validateTurnEnvironmentSelectionsForAttach(environments, existing []map[string]any, appendedID string) error {
	if len(environments) == 0 {
		return nil
	}
	appendedID = strings.TrimSpace(appendedID)
	oldByID := make(map[string]map[string]any, len(existing))
	for _, selection := range existing {
		if id := selectionEnvironmentID(selection); id != "" {
			oldByID[id] = selection
		}
	}
	toValidate := make([]map[string]any, 0, len(environments))
	for _, selection := range environments {
		id := selectionEnvironmentID(selection)
		if id != appendedID {
			if bound, ok := oldByID[id]; ok && environmentSelectionInheritedOffline(bound) && sameEnvironmentAttachment(bound, selection) {
				continue
			}
		}
		toValidate = append(toValidate, selection)
	}
	return r.validateTurnEnvironmentSelections(toValidate)
}
