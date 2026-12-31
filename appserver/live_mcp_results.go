package appserver

import (
	"strings"

	"codex_go/session"
	"codex_go/turn"
)

const liveMCPResultReleaseBatch = MaxThreadItemsReadIDs

type mcpLiveResultTracker struct {
	threadID string
	turnID   string
	ids      []string
}

// trackLiveMCPCompletedResult mirrors Rust thread_lifecycle.rs verify_mcp_results:
// for paginated threads backed by a rollout, successful MCP calls are accumulated
// for the current turn until THREAD_ITEMS_MAX_LIMIT (100) calls are ready, then
// persisted MCP results are compared with the active projection and matching
// results are released. The persisted copy remains the authoritative history.
func (r *RuntimeRouter) trackLiveMCPCompletedResult(threadID string, turnID string, execution *turn.ToolExecutionResult) {
	if r == nil || execution == nil || execution.Invocation == nil || execution.Output == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" || !execution.Output.Success || !appToolOutputIsMCP(execution.Output) {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || !r.threadHasOwnRolloutPath(record) {
		return
	}
	callID := strings.TrimSpace(execution.Invocation.CallID)
	if callID == "" {
		return
	}
	r.mcpLiveResultTrackingMu.Lock()
	if r.mcpLiveResultTracking == nil {
		r.mcpLiveResultTracking = make(map[string]*mcpLiveResultTracker)
	}
	tracking := r.mcpLiveResultTracking[threadID]
	if tracking == nil {
		tracking = &mcpLiveResultTracker{threadID: threadID}
		r.mcpLiveResultTracking[threadID] = tracking
	}
	if tracking.turnID != turnID {
		tracking.turnID = turnID
		tracking.ids = nil
	}
	tracking.ids = append(tracking.ids, callID)
	var batch []string
	if len(tracking.ids) >= liveMCPResultReleaseBatch {
		batch = append([]string(nil), tracking.ids[:liveMCPResultReleaseBatch]...)
		tracking.ids = tracking.ids[liveMCPResultReleaseBatch:]
	}
	r.mcpLiveResultTrackingMu.Unlock()
	if len(batch) == 0 {
		return
	}
	page, readErr := r.readThreadItemsPageForLiveRestore(threadID, turnID, batch)
	if readErr != nil || page == nil || len(page.Data) == 0 {
		return
	}
	r.threads.releaseLiveProjectionSavedMCPResults(threadID, page.Data)
}

func (r *RuntimeRouter) resetLiveMCPResultTracking(threadID string, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	r.mcpLiveResultTrackingMu.Lock()
	defer r.mcpLiveResultTrackingMu.Unlock()
	if tracking := r.mcpLiveResultTracking[threadID]; tracking != nil && (turnID == "" || tracking.turnID == turnID) {
		delete(r.mcpLiveResultTracking, threadID)
	}
}
