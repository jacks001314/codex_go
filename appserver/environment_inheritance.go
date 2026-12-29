package appserver

import (
	"encoding/json"
	"strings"

	"codex_go/agent"
	"codex_go/session"
	"codex_go/turn"
)

// runtimeEnvironmentInheritedOfflineKey marks a native child selection that
// inherited an offline remote target. The marker stays with the binding even
// after that executor recovers, so resume can keep validating it against the
// parent's grant instead of silently turning it into an implicit default.
const runtimeEnvironmentInheritedOfflineKey = "_inherited_offline"

func environmentSelectionInheritedOffline(selection map[string]any) bool {
	return selection != nil && boolFromAny(selection[runtimeEnvironmentInheritedOfflineKey])
}

func cloneEnvironmentSelectionForChild(selection map[string]any) map[string]any {
	cloned := cloneAnyMap(selection)
	if cloned == nil {
		return nil
	}
	return cloned
}

// environmentSelectionIsRemote reports whether a selection names an executor
// other than the implicit local environment. A captured record or provider
// registration is authoritative; the local ID is the only non-remote identity.
func environmentSelectionIsRemote(selection map[string]any, record *EnvironmentRecord) bool {
	if record != nil {
		return strings.TrimSpace(record.ExecServerURL) != "" || record.NoiseProvider != nil || record.StdioCommand != nil
	}
	environmentID := selectionEnvironmentID(selection)
	return environmentID != "" && environmentID != "local"
}

// inheritableEnvironmentSelections mirrors Rust
// `TurnEnvironmentSnapshot::prepare_native_worker` (#49075, #70549): a native
// child thread retains the ready, starting, and inherited-offline attachments
// captured by the step that spawned it. A failed attachment is dropped unless
// it is an offline remote (captured remote executor); when such a remote exists
// the complete list is retained so recovery cannot choose an implicit default.
// Thread-derived (`from_thread`) attachments stay in the list too. Rust #55331
// removed the configured-only inheritance mode.
func inheritableEnvironmentSelections(selections []map[string]any) []map[string]any {
	if len(selections) == 0 {
		return cloneMapSlice(selections)
	}
	preserveAll := false
	for _, selection := range selections {
		if environmentSelectionInheritedOffline(selection) {
			preserveAll = true
			break
		}
		state, err := environmentConfigStateFromAnyMap(selection)
		if err != nil || state.Kind != EnvironmentConfigFailed {
			continue
		}
		// Without a live router the pure helper can only recognize a captured
		// remote target. The router-aware helper below resolves the record for
		// exact remote detection.
		if environmentSelectionExecutorInstance(selection) != "" && environmentSelectionIsRemote(selection, nil) {
			preserveAll = true
			break
		}
	}
	out := make([]map[string]any, 0, len(selections))
	for _, selection := range selections {
		state, err := environmentConfigStateFromAnyMap(selection)
		inheritedOffline := environmentSelectionInheritedOffline(selection)
		if !preserveAll && err == nil && state.Kind == EnvironmentConfigFailed && !inheritedOffline {
			continue
		}
		cloned := cloneEnvironmentSelectionForChild(selection)
		if err == nil && state.Kind == EnvironmentConfigFailed && (preserveAll || preservedFailedRemote(selection, state, err, inheritedOffline, nil)) {
			cloned[runtimeEnvironmentInheritedOfflineKey] = true
		}
		out = append(out, cloned)
	}
	return out
}

func preservedFailedRemote(selection map[string]any, state EnvironmentConfigState, err error, inheritedOffline bool, record *EnvironmentRecord) bool {
	if inheritedOffline {
		return true
	}
	if err != nil || state.Kind != EnvironmentConfigFailed {
		return false
	}
	return environmentSelectionIsRemote(selection, record)
}

// prepareNativeWorkerSelections is the router-aware form of
// prepare_native_worker (#70549). A worker that inherits an offline remote
// preserves the complete target list and marks every captured failure as
// inherited-offline. Without a parent owner (a cold wake) only an existing
// failure can be kept. Verification against the parent is performed by
// resumeInheritedOfflineEnvironmentSelections.
func (r *RuntimeRouter) prepareNativeWorkerSelections(selections []map[string]any, resumeWithoutEviction bool) []map[string]any {
	if len(selections) == 0 {
		return cloneMapSlice(selections)
	}
	if r == nil || r.services.Environment == nil {
		return inheritableEnvironmentSelections(selections)
	}
	preserveAll := false
	for _, selection := range selections {
		if environmentSelectionInheritedOffline(selection) {
			preserveAll = true
			break
		}
		state, err := environmentConfigStateFromAnyMap(selection)
		if err == nil && state.Kind == EnvironmentConfigFailed {
			// A failed captured remote is an offline remote. A failed local
			// configuration has no captured remote executor to retain.
			if environmentSelectionExecutorInstance(selection) != "" || r.environmentSelectionIsRemote(selection) {
				preserveAll = true
				break
			}
		}
	}
	if !preserveAll {
		return inheritableEnvironmentSelections(selections)
	}
	out := make([]map[string]any, 0, len(selections))
	for _, selection := range selections {
		state, err := environmentConfigStateFromAnyMap(selection)
		cloned := cloneEnvironmentSelectionForChild(selection)
		inheritedOffline := environmentSelectionInheritedOffline(cloned)
		if err == nil && state.Kind == EnvironmentConfigFailed {
			cloned[runtimeEnvironmentInheritedOfflineKey] = true
			inheritedOffline = true
		}
		if resumeWithoutEviction && inheritedOffline {
			if err == nil && state.Kind == EnvironmentConfigFailed {
				// Existing failures retain their original cause on cold wake.
			} else {
				cloned["config"] = environmentConfigStateToAny(EnvironmentConfigState{
					Kind:  EnvironmentConfigFailed,
					Error: environmentResumeVerificationError,
				})
			}
		}
		out = append(out, cloned)
	}
	return out
}

const environmentResumeVerificationError = "Cannot verify the original executor, workspace and permissions with the parent."

func (r *RuntimeRouter) environmentSelectionIsRemote(selection map[string]any) bool {
	if r != nil && r.services.Environment != nil {
		if record, ok := r.environmentRecordForSelection(selection); ok && record != nil {
			return environmentSelectionIsRemote(selection, record)
		}
	}
	return environmentSelectionIsRemote(selection, nil)
}

// parentCurrentOwnerEnvironmentSelections mirrors current_owner_bindings: an
// idle parent's last active turn may carry superseded grants, so only an active
// turn wins; otherwise the persisted thread bindings are the owner.
func (r *RuntimeRouter) parentCurrentOwnerEnvironmentSelections(parentID string) []map[string]any {
	parentID = strings.TrimSpace(parentID)
	if r == nil || parentID == "" {
		return nil
	}
	if active := r.threads.ActiveTurn(parentID); active != nil && active.Params != nil && active.Params.Environments != nil {
		return active.Params.Environments
	}
	return r.threadEnvironmentSelections(parentID)
}

// selectionConfigForOrigin resolves FromThread using the owner thread's current
// defaults. In Go FromThread is encoded by the absence of an owner Ready value;
// Ready/Pending/Failed originate from the owner.
func (r *RuntimeRouter) effectiveEnvironmentSelection(selection map[string]any, ownerThreadID string, ownerParams *turn.TurnStartParams) (map[string]any, EnvironmentConfigState) {
	state, err := environmentConfigStateFromAnyMap(selection)
	if err != nil {
		return selection, EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: err.Error()}
	}
	if state.Kind != EnvironmentConfigFromThread {
		return selection, state
	}
	params := ownerParams
	if params == nil {
		params = &turn.TurnStartParams{ThreadID: ownerThreadID}
		if r != nil {
			if record, readErr := r.threadRecord(session.ThreadID(ownerThreadID), true, false); readErr == nil && record != nil {
				params.CWD = record.Metadata.CWD
				params.RuntimeWorkspaceRoots = threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil)
			}
		}
	}
	threadConfig := r.threadEnvironmentConfigForTurn(params)
	resolved, origin := resolveEnvironmentConfig(selection, threadConfig)
	_ = origin
	return selection, resolved
}

func sameEnvironmentConfigJSON(left, right *EnvironmentConfig) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftJSON, errLeft := json.Marshal(environmentConfigToAny(left))
	rightJSON, errRight := json.Marshal(environmentConfigToAny(right))
	return errLeft == nil && errRight == nil && string(leftJSON) == string(rightJSON)
}

func environmentSelectionCapabilityRoots(selection map[string]any, config *EnvironmentConfig) []SelectedCapabilityRoot {
	if raw, present := selection["selectedCapabilityRoots"]; present {
		if roots, err := selectedCapabilityRootsFromAny(raw); err == nil {
			return roots
		}
	}
	if raw, present := selection["selected_capability_roots"]; present {
		if roots, err := selectedCapabilityRootsFromAny(raw); err == nil {
			return roots
		}
	}
	if config != nil {
		return config.SelectedCapabilityRoots
	}
	return nil
}

func sameSelectedCapabilityRoots(left, right []SelectedCapabilityRoot) bool {
	if len(left) != len(right) {
		return false
	}
	leftJSON, errLeft := json.Marshal(left)
	rightJSON, errRight := json.Marshal(right)
	return errLeft == nil && errRight == nil && string(leftJSON) == string(rightJSON)
}

func sameOriginalExecutor(r *RuntimeRouter, requested, saved map[string]any) bool {
	savedInstance := environmentSelectionExecutorInstance(saved)
	requestedInstance := environmentSelectionExecutorInstance(requested)
	if savedInstance != "" {
		if requestedInstance == "" {
			// The owner binding may predate explicit capture. Resolve it once and
			// compare the concrete generation; a replacement is different.
			record, ok := r.environmentRecordForSelection(requested)
			return ok && record != nil && strings.TrimSpace(record.InstanceID) == savedInstance
		}
		return requestedInstance == savedInstance
	}
	savedRecord, savedOK := r.environmentRecordForSelection(saved)
	requestedRecord, requestedOK := r.environmentRecordForSelection(requested)
	if savedOK && requestedOK && savedRecord != nil && requestedRecord != nil {
		return environmentRecordInstanceKey(savedRecord) == environmentRecordInstanceKey(requestedRecord)
	}
	return savedOK == requestedOK
}

// resumeInheritedOfflineEnvironmentSelections mirrors
// TurnEnvironmentState::resume_config (#70549). It verifies only targets marked
// inherited-offline and disables just the affected target on mismatch.
func (r *RuntimeRouter) resumeInheritedOfflineEnvironmentSelections(childID string, selections, owner []map[string]any) ([]map[string]any, bool) {
	if len(selections) == 0 {
		return cloneMapSlice(selections), false
	}
	changed := false
	out := make([]map[string]any, 0, len(selections))
	var ownerParams *turn.TurnStartParams
	parentID := ""
	if r != nil && strings.TrimSpace(childID) != "" {
		if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(childID)), true, false); err == nil && record != nil {
			parentID = strings.TrimSpace(string(record.ParentThreadID))
		}
	}
	if parentID != "" {
		ownerParams = &turn.TurnStartParams{ThreadID: parentID}
		if record, err := r.threadRecord(session.ThreadID(parentID), true, false); err == nil && record != nil {
			ownerParams.CWD = record.Metadata.CWD
			ownerParams.RuntimeWorkspaceRoots = threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil)
		}
	}
	for _, selection := range selections {
		cloned := cloneEnvironmentSelectionForChild(selection)
		if !environmentSelectionInheritedOffline(cloned) {
			out = append(out, cloned)
			continue
		}
		state, stateErr := environmentConfigStateFromAnyMap(cloned)
		if stateErr == nil && state.Kind == EnvironmentConfigFailed {
			out = append(out, cloned)
			continue
		}
		savedOwner := map[string]any(nil)
		// Find the parent's current binding for the same workspace.
		for _, candidate := range owner {
			if !sameEnvironmentAttachment(cloned, candidate) {
				continue
			}
			savedOwner = candidate
			break
		}
		verified := false
		if stateErr == nil && savedOwner != nil && (state.Kind == EnvironmentConfigReady || state.Kind == EnvironmentConfigFromThread) {
			savedEffectiveSelection, savedEffective := r.effectiveEnvironmentSelection(cloned, parentID, ownerParams)
			ownerEffectiveSelection, ownerEffective := r.effectiveEnvironmentSelection(savedOwner, parentID, ownerParams)
			_ = savedEffectiveSelection
			_ = ownerEffectiveSelection
			originSaved := EnvironmentConfigOriginOwner
			if rawSaved, _ := environmentConfigStateFromAnyMap(cloned); rawSaved.Kind == EnvironmentConfigFromThread {
				originSaved = EnvironmentConfigOriginThread
			}
			originOwner := EnvironmentConfigOriginOwner
			if rawOwner, _ := environmentConfigStateFromAnyMap(savedOwner); rawOwner.Kind == EnvironmentConfigFromThread {
				originOwner = EnvironmentConfigOriginThread
			}
			verified = sameOriginalExecutor(r, savedOwner, cloned) &&
				originOwner == originSaved &&
				savedEffective.Kind == EnvironmentConfigReady && ownerEffective.Kind == EnvironmentConfigReady &&
				sameEnvironmentConfigJSON(savedEffective.Config, ownerEffective.Config) &&
				sameSelectedCapabilityRoots(
					environmentSelectionCapabilityRoots(savedEffectiveSelection, savedEffective.Config),
					environmentSelectionCapabilityRoots(ownerEffectiveSelection, ownerEffective.Config),
				)
		}
		if !verified {
			cloned["config"] = environmentConfigStateToAny(EnvironmentConfigState{
				Kind:  EnvironmentConfigFailed,
				Error: environmentResumeVerificationError,
			})
			changed = true
		}
		out = append(out, cloned)
	}
	return out, changed
}

// reconcileInheritedOfflineEnvironmentSelections applies resume_config to a
// child's inherited-offline binding and persists only a verified degradation.
func (r *RuntimeRouter) reconcileInheritedOfflineEnvironmentSelections(threadID string, selections []map[string]any, persist bool) []map[string]any {
	if len(selections) == 0 || r == nil {
		return selections
	}
	hasInheritedOffline := false
	for _, selection := range selections {
		if environmentSelectionInheritedOffline(selection) {
			hasInheritedOffline = true
			break
		}
	}
	if !hasInheritedOffline {
		return selections
	}
	parentID := ""
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); err == nil && record != nil {
		parentID = strings.TrimSpace(string(record.ParentThreadID))
	}
	owner := []map[string]any(nil)
	if parentID != "" {
		owner = r.parentCurrentOwnerEnvironmentSelections(parentID)
	}
	updated, changed := r.resumeInheritedOfflineEnvironmentSelections(threadID, selections, owner)
	if changed && persist && strings.TrimSpace(threadID) != "" {
		_ = r.persistThreadEnvironmentSelections(threadID, updated)
	}
	return updated
}

// resolvedEnvironmentAttachmentState reports the attachment state a thread can
// hand down to its descendants: only an owner-supplied ready or failed
// configuration is a result, while `pending` and `from_thread` attachments are
// still waiting for their owner (Rust EnvironmentConfigState, #49075).
func resolvedEnvironmentAttachmentState(selection map[string]any) (EnvironmentConfigState, bool) {
	state, err := environmentConfigStateFromAnyMap(selection)
	if err != nil {
		return EnvironmentConfigState{}, false
	}
	if state.Kind != EnvironmentConfigReady && state.Kind != EnvironmentConfigFailed {
		return EnvironmentConfigState{}, false
	}
	return state, true
}

func environmentSelectionCWD(selection map[string]any) string {
	return strings.TrimSpace(threadItemStringFromAnyMap(selection, "cwd", "CWD"))
}

func environmentSelectionWorkspaceRoots(selection map[string]any) []string {
	return stringSliceFromAny(firstNonNil(selection["workspaceRoots"], selection["workspace_roots"]))
}

// sameEnvironmentBinding scopes an owner configuration result to the
// delegated selection it belongs to (Rust #68802). Legacy records predate the
// internal binding key, so their value match is still honored.
func sameEnvironmentBinding(left, right map[string]any) bool {
	leftBinding := environmentSelectionBinding(left)
	rightBinding := environmentSelectionBinding(right)
	if leftBinding == "" || rightBinding == "" {
		return true
	}
	return leftBinding == rightBinding
}

// sameEnvironmentAttachment mirrors Rust's `update_environment_configuration`
// matcher: environment id, cwd and workspace roots must all agree before an
// owner result applies to a descendant's attachment.
func sameEnvironmentAttachment(left, right map[string]any) bool {
	id := selectionEnvironmentID(left)
	if id == "" || id != selectionEnvironmentID(right) {
		return false
	}
	if environmentSelectionCWD(left) != environmentSelectionCWD(right) {
		return false
	}
	leftRoots := environmentSelectionWorkspaceRoots(left)
	rightRoots := environmentSelectionWorkspaceRoots(right)
	if len(leftRoots) != len(rightRoots) {
		return false
	}
	for i := range leftRoots {
		if leftRoots[i] != rightRoots[i] {
			return false
		}
	}
	return true
}

// propagateInheritedEnvironmentConfigurations hands the owner's first accepted
// attachment result down to the descendants that inherited that pending
// attachment, mirroring Rust `Session::follow_inherited_environment_configurations`
// and `update_environment_configuration(.., ConfigUpdateSource::Inherited)`
// (#49075). A descendant only accepts the result while its own attachment is
// still pending, so an independently configured child keeps its own
// configuration and a later owner update never overwrites the first inherited
// one. The update cascades because the descendant persists its own selections,
// which propagates again to its children.
func (r *RuntimeRouter) propagateInheritedEnvironmentConfigurations(ownerThreadID string, selections []map[string]any) {
	if r == nil || len(selections) == 0 {
		return
	}
	ownerThreadID = strings.TrimSpace(ownerThreadID)
	if ownerThreadID == "" {
		return
	}
	carried := make([]map[string]any, 0, len(selections))
	for _, selection := range selections {
		if _, ok := resolvedEnvironmentAttachmentState(selection); !ok {
			continue
		}
		carried = append(carried, selection)
	}
	if len(carried) == 0 {
		return
	}
	for _, childID := range r.openSpawnChildThreadIDs(ownerThreadID) {
		r.applyInheritedEnvironmentConfigurations(childID, carried)
	}
}

// openSpawnChildThreadIDs lists a thread's direct children with an open
// thread-spawn edge. Propagation needs the recorded spawn graph, which the
// runtime wires from its state database (services.SpawnGraph); without a graph
// the pre-#49075 behavior is kept.
func (r *RuntimeRouter) openSpawnChildThreadIDs(parentThreadID string) []string {
	if r == nil || r.services.SpawnGraph == nil {
		return nil
	}
	status := agent.ThreadSpawnEdgeOpen
	children, err := r.services.SpawnGraph.ListThreadSpawnChildren(parentThreadID, &status)
	if err != nil {
		return nil
	}
	return children
}

// applyInheritedEnvironmentConfigurations installs an owner's resolved
// attachment result through the descendant's own validation, matching Rust's
// `update_environment_configuration` with `ConfigUpdateSource::Inherited`: the
// descendant's selection must still be pending, and a result that violates the
// descendant's attachment-config contract is recorded as that descendant's own
// failure instead of being dropped.
func (r *RuntimeRouter) applyInheritedEnvironmentConfigurations(threadID string, resolved []map[string]any) {
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}
	existing := environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
	if len(existing) == 0 {
		return
	}
	updated := cloneMapSlice(existing)
	changed := false
	for _, candidate := range resolved {
		candidateState, ok := resolvedEnvironmentAttachmentState(candidate)
		if !ok {
			continue
		}
		for index, selection := range updated {
			if !sameEnvironmentAttachment(selection, candidate) || !sameEnvironmentBinding(selection, candidate) {
				continue
			}
			current, err := environmentConfigStateFromAnyMap(selection)
			if err != nil || current.Kind != EnvironmentConfigPending {
				continue
			}
			next := candidateState
			if candidateState.Kind == EnvironmentConfigReady {
				if validateErr := validateEnvironmentConfigForSelection(selectionEnvironmentID(selection), candidateState.Config); validateErr != nil {
					next = EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: validateErr.Error()}
				}
			}
			merged := cloneAnyMap(selection)
			merged["config"] = environmentConfigStateToAny(next)
			updated[index] = merged
			changed = true
		}
	}
	if !changed {
		return
	}
	_ = r.persistThreadEnvironmentSelections(threadID, updated)
}
