package appserver

import "strings"

const runtimeEnvironmentExecutorInstanceKey = "_executor_instance"

func stripEnvironmentExecutorInstances(environments []map[string]any) {
	for _, selection := range environments {
		delete(selection, runtimeEnvironmentExecutorInstanceKey)
		delete(selection, runtimeEnvironmentInheritedOfflineKey)
	}
}

// stripClientEnvironmentMetadata removes internal executor and offline markers
// from a public settings/turn request. Explicit settings updates are
// reselections, so they also discard any retained identity; thread-internal
// turns keep the captured metadata.
func stripClientEnvironmentMetadata(environments []map[string]any) {
	for _, selection := range environments {
		delete(selection, runtimeEnvironmentExecutorInstanceKey)
		delete(selection, runtimeEnvironmentInheritedOfflineKey)
		delete(selection, runtimeEnvironmentBindingKey)
	}
}

func environmentSelectionExecutorInstance(selection map[string]any) string {
	if selection == nil {
		return ""
	}
	return strings.TrimSpace(threadItemStringFromAnyMap(selection, runtimeEnvironmentExecutorInstanceKey))
}

// captureEnvironmentExecutorInstances makes the executor selected by this turn
// explicit in its internal selection snapshot. Descendants inherit the ID, so a
// later registry replacement with the same environment ID cannot retarget them.
func (r *RuntimeRouter) captureEnvironmentExecutorInstances(environments []map[string]any) []map[string]any {
	if r == nil || r.services.Environment == nil || len(environments) == 0 {
		return environments
	}
	out := make([]map[string]any, 0, len(environments))
	for _, selection := range environments {
		next := cloneAnyMap(selection)
		environmentID := selectionEnvironmentID(next)
		instance := environmentSelectionExecutorInstance(next)
		if instance == "" {
			if environmentID != "" && environmentID != "local" {
				if _, instanceID, ok := r.services.Environment.CaptureExecutor(environmentID); ok {
					next[runtimeEnvironmentExecutorInstanceKey] = instanceID
				}
			}
		}
		// An explicit instance stays bound to that executor generation. Only a
		// legacy selection without an instance captures the current registry.
		out = append(out, next)
	}
	return out
}

func (r *RuntimeRouter) carryEnvironmentExecutorInstances(existing, next []map[string]any) []map[string]any {
	if len(existing) == 0 || len(next) == 0 {
		return next
	}
	instances := map[string]string{}
	for _, selection := range existing {
		if id, instance := selectionEnvironmentID(selection), environmentSelectionExecutorInstance(selection); id != "" && instance != "" {
			instances[id] = instance
		}
	}
	out := make([]map[string]any, 0, len(next))
	for _, selection := range next {
		cloned := cloneAnyMap(selection)
		if environmentSelectionExecutorInstance(cloned) == "" {
			if instance := instances[selectionEnvironmentID(cloned)]; instance != "" {
				cloned[runtimeEnvironmentExecutorInstanceKey] = instance
			}
		}
		out = append(out, cloned)
	}
	return out
}

// environmentRecordForSelection resolves the exact executor captured in the
// selection. A non-empty instance ID is an explicit binding: once that
// generation is unavailable the selection must not fall back to a replacement
// executor registered under the same environment ID (Rust #70539).
func (r *RuntimeRouter) environmentRecordForSelection(selection map[string]any) (*EnvironmentRecord, bool) {
	if r == nil || r.services.Environment == nil {
		return nil, false
	}
	environmentID := selectionEnvironmentID(selection)
	instance := environmentSelectionExecutorInstance(selection)
	if instance != "" {
		return r.services.Environment.RecordInstance(environmentID, instance)
	}
	// Older snapshots without an explicit instance retain the current-registry
	// lookup for backwards compatibility.
	return r.services.Environment.Record(environmentID)
}

func (r *RuntimeRouter) environmentRecordForThreadSelection(threadID string, environmentID string) (*EnvironmentRecord, bool) {
	if r == nil || r.services.Environment == nil {
		return nil, false
	}
	environmentID = strings.TrimSpace(environmentID)
	selections := r.threadEnvironmentSelections(threadID)
	if selections == nil {
		return r.services.Environment.Record(environmentID)
	}
	for _, selection := range selections {
		if selectionEnvironmentID(selection) == environmentID {
			return r.environmentRecordForSelection(selection)
		}
	}
	return nil, false
}

func environmentRecordInstanceKey(record *EnvironmentRecord) string {
	if record == nil {
		return ""
	}
	if instance := strings.TrimSpace(record.InstanceID); instance != "" {
		return instance
	}
	return strings.TrimSpace(record.EnvironmentID) + "\x00" + strings.TrimSpace(record.ExecServerURL)
}

// environmentRecordsForSelections freezes the executor generation for every
// selected environment. Keys are environment IDs. A nil map means no selection
// was supplied; an entry with a nil value records an explicitly unavailable
// executor so later lookups never fall back to a replacement registration.
func (r *RuntimeRouter) environmentRecordsForSelections(selections []map[string]any) map[string]*EnvironmentRecord {
	if r == nil || r.services.Environment == nil || selections == nil {
		return nil
	}
	records := make(map[string]*EnvironmentRecord, len(selections))
	for _, selection := range selections {
		environmentID := strings.TrimSpace(selectionEnvironmentID(selection))
		if environmentID == "" {
			continue
		}
		if existing, seen := records[environmentID]; seen && existing != nil {
			continue
		}
		record, ok := r.environmentRecordForSelection(selection)
		if !ok {
			record = nil
		}
		records[environmentID] = record
	}
	return records
}

func (r *RuntimeRouter) capturedEnvironmentRecordForThread(threadID string, environmentID string) (*EnvironmentRecord, bool) {
	if r == nil || r.services.Environment == nil {
		return nil, false
	}
	selections := r.threadEnvironmentSelections(threadID)
	if selections == nil {
		return r.services.Environment.Record(environmentID)
	}
	environmentID = strings.TrimSpace(environmentID)
	for _, selection := range selections {
		if selectionEnvironmentID(selection) == environmentID {
			return r.environmentRecordForSelection(selection)
		}
	}
	return nil, false
}

// environmentSelectionHasLiveOrCapturedExecutor accepts a selected target when
// either the live registry or the selection's captured executor generation
// proves it exists. Internal inherited-offline targets remain valid after their
// live registration is removed, while unknown new IDs still fail validation.
func environmentSelectionHasLiveOrCapturedExecutor(selection map[string]any, manager *EnvironmentManager, router *RuntimeRouter) bool {
	environmentID := selectionEnvironmentID(selection)
	if environmentID == "" || manager == nil {
		return false
	}
	// An explicit `_executor_instance` is a captured generation. A replacement
	// registered under the same environment ID can never satisfy it.
	if instance := environmentSelectionExecutorInstance(selection); instance != "" {
		record, ok := manager.RecordInstance(environmentID, instance)
		return ok && record != nil
	}
	if _, ok := manager.Record(environmentID); ok {
		return true
	}
	if router != nil {
		record, ok := router.environmentRecordForSelection(selection)
		return ok && record != nil
	}
	return false
}

// carryInheritedOfflineEnvironmentMarkers keeps a child's inherited-offline
// designation when an internal settings write preserves the same delegated
// workspace. A fresh workspace selection never becomes inherited-offline.
func carryInheritedOfflineEnvironmentMarkers(existing, next []map[string]any) []map[string]any {
	if len(existing) == 0 || len(next) == 0 {
		return next
	}
	out := make([]map[string]any, 0, len(next))
	for _, selection := range next {
		cloned := cloneAnyMap(selection)
		if cloned != nil && !environmentSelectionInheritedOffline(cloned) {
			for _, current := range existing {
				if environmentSelectionInheritedOffline(current) &&
					selectionEnvironmentID(current) == selectionEnvironmentID(cloned) &&
					environmentSelectionCWD(current) == environmentSelectionCWD(cloned) &&
					sameEnvironmentAttachment(current, cloned) {
					cloned[runtimeEnvironmentInheritedOfflineKey] = true
					break
				}
			}
		}
		out = append(out, cloned)
	}
	return out
}
