package appserver

import "strings"

const runtimeEnvironmentExecutorInstanceKey = "_executor_instance"

func stripEnvironmentExecutorInstances(environments []map[string]any) {
	for _, selection := range environments {
		delete(selection, runtimeEnvironmentExecutorInstanceKey)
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
		if _, known := r.services.Environment.RecordInstance(environmentID, instance); instance == "" || !known {
			if environmentID != "" && environmentID != "local" {
				if _, instanceID, ok := r.services.Environment.CaptureExecutor(environmentID); ok {
					next[runtimeEnvironmentExecutorInstanceKey] = instanceID
				}
			}
		}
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

func (r *RuntimeRouter) environmentRecordForSelection(selection map[string]any) (*EnvironmentRecord, bool) {
	if r == nil || r.services.Environment == nil {
		return nil, false
	}
	record, ok := r.services.Environment.RecordInstance(
		selectionEnvironmentID(selection),
		environmentSelectionExecutorInstance(selection),
	)
	if ok {
		return record, true
	}
	// Snapshot instance IDs are local to one app-server lifetime.
	return r.services.Environment.Record(selectionEnvironmentID(selection))
}

func (r *RuntimeRouter) environmentRecordForThreadSelection(threadID string, environmentID string) (*EnvironmentRecord, bool) {
	if r == nil || r.services.Environment == nil {
		return nil, false
	}
	for _, selection := range r.threadEnvironmentSelections(threadID) {
		if selectionEnvironmentID(selection) == strings.TrimSpace(environmentID) {
			return r.environmentRecordForSelection(selection)
		}
	}
	return r.services.Environment.Record(environmentID)
}
