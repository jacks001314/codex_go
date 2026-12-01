package appserver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"codex_go/session"
	"codex_go/shell"
)

// This file carries Rust #61841's command-approval lifecycle. A background
// command can request approval after its originating turn has completed; the
// approval opens the command item, and a later turn transition cancels the
// waiting request. Rust completes such an item with `declined` so it does not
// stay `inProgress` forever, preserving the original turn id and start time.

// openCommandApprovalItem publishes the command item's `item/started` when the
// approval itself is the first thing to open it, and reports whether this call
// opened it. It mirrors Rust's start_command_execution_item call from
// apply_bespoke_event_handling: only a plain command approval (no approval id,
// no network approval context) starts a command item, and the first observed
// start wins over the core item that arrives later.
func (r *RuntimeRouter) openCommandApprovalItem(threadID string, turnID string, params *CommandExecutionRequestApprovalParams) bool {
	if r == nil || params == nil {
		return false
	}
	threadID = strings.TrimSpace(firstNonEmpty(threadID, params.ThreadID))
	turnID = strings.TrimSpace(firstNonEmpty(turnID, params.TurnID))
	itemID := strings.TrimSpace(params.ItemID)
	if threadID == "" || turnID == "" || itemID == "" {
		return false
	}
	if params.Kind.orDefault() != ExecApprovalKindCommand {
		return false
	}
	if params.ApprovalID != nil || params.NetworkApprovalContext != nil {
		return false
	}
	startedAtMS := int64(params.StartedAtMS)
	if startedAtMS <= 0 {
		startedAtMS = time.Now().UTC().UnixMilli()
	}
	opened, owned := r.ownCommandApprovalItem(threadID, turnID, itemID, startedAtMS, params)
	if !owned || !opened {
		return false
	}
	item := commandApprovalThreadItem(params, itemID, CommandExecutionInProgress)
	r.notifyClaimedCommandItemStarted(&ItemStartedNotification{
		Item:        threadItemPayload(item),
		ThreadID:    threadID,
		TurnID:      turnID,
		StartedAtMS: startedAtMS,
	})
	return true
}

// completeCommandApprovalItem closes and persists a command item owned by its
// approval, preserving the original turn id and start time. Explicit rejection
// is declined; malformed responses and approval transport failures are failed
// (Rust #64341). Rust skips completion when no start was recorded, so an item
// core never announced is never invented here either.
func (r *RuntimeRouter) completeCommandApprovalItem(threadID string, turnID string, params *CommandExecutionRequestApprovalParams, status CommandExecutionStatus) bool {
	if r == nil || params == nil {
		return false
	}
	threadID = strings.TrimSpace(firstNonEmpty(threadID, params.ThreadID))
	turnID = strings.TrimSpace(firstNonEmpty(turnID, params.TurnID))
	itemID := strings.TrimSpace(params.ItemID)
	if threadID == "" || turnID == "" || itemID == "" {
		return false
	}
	// Rust only builds a completion item for a plain command approval: managed
	// human checkpoints have none, network approvals complete through their own
	// flow, and a subcommand approval (approval id) never owns the parent item.
	if params.Kind.orDefault() == ExecApprovalKindHumanCommand || params.ApprovalID != nil || params.NetworkApprovalContext != nil {
		return false
	}
	if status != CommandExecutionDeclined && status != CommandExecutionFailed {
		return false
	}
	startedAtMS, status, claimed := r.claimCommandItemCompletion(threadID, turnID, itemID, status)
	if !claimed {
		return false
	}
	r.publishClaimedCommandApprovalItem(threadID, turnID, params, startedAtMS, status)
	return true
}

func (r *RuntimeRouter) publishClaimedCommandApprovalItem(threadID string, turnID string, params *CommandExecutionRequestApprovalParams, startedAtMS int64, status CommandExecutionStatus) {
	if r == nil || params == nil || startedAtMS <= 0 {
		return
	}
	itemID := strings.TrimSpace(params.ItemID)
	completedAt := time.Now().UTC()
	item := commandApprovalThreadItem(params, itemID, status)
	payload := threadItemPayload(item)
	// The completion hook reads the start time back off the payload once it has
	// been consumed here, so keep Rust's original timestamp on the item itself.
	payload["startedAtMs"] = startedAtMS
	payload["completedAtMs"] = completedAt.UnixMilli()
	persisted := commandApprovalSessionItem(turnID, item, startedAtMS, completedAt)
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), persisted); err == nil {
		_ = r.appendRuntimeRollout(threadID, []session.Item{persisted}, completedAt)
	}
	// The decline is now recorded, so an interrupted turn may publish
	// TurnAborted even while this completion's notification is still pending.
	r.endCommandApprovalHistoryWrite(threadID, turnID)
	r.notifyClaimedCommandItemCompleted(&ItemCompletedNotification{
		Item:          payload,
		ThreadID:      threadID,
		TurnID:        turnID,
		CompletedAtMS: completedAt.UnixMilli(),
	})
}

// completeAbandonedCommandApprovalsForTurn atomically takes every proposal a
// canceled turn still owns, then publishes the completions in the background.
// This closes the window after an accepted reply has released its waiter but
// before execution handoff without making ordinary interruption wait on the
// history writer. Graceful shutdown seals and drains these registered writes.
func (r *RuntimeRouter) completeAbandonedCommandApprovalsForTurn(threadID string, turnID string) int {
	if r == nil {
		return 0
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return 0
	}
	type completion struct {
		params      *CommandExecutionRequestApprovalParams
		startedAtMS int64
		status      CommandExecutionStatus
	}
	prefix := itemLifecycleKey(threadID, turnID, "")
	completions := []completion{}
	// Register publication admission in the same critical section as claiming
	// owners. Close can therefore seal either before every claim or after every
	// corresponding write is counted; no item can be claimed in between.
	r.commandApprovalPublicationMu.Lock()
	if r.commandApprovalPublicationClosed {
		r.commandApprovalPublicationMu.Unlock()
		return 0
	}
	r.itemStartedTimesMu.Lock()
	for key, owner := range r.commandApprovalOwners {
		if !strings.HasPrefix(key, prefix) || owner == nil || owner.params == nil || r.completedCommandItems[key] {
			continue
		}
		startedAtMS := r.itemStartedTimes[key]
		if startedAtMS == 0 {
			continue
		}
		status := CommandExecutionDeclined
		if owner.approved {
			status = CommandExecutionFailed
		}
		completions = append(completions, completion{
			params:      cloneCommandApprovalParams(owner.params),
			startedAtMS: startedAtMS,
			status:      status,
		})
		delete(r.itemStartedTimes, key)
		delete(r.commandApprovalOwners, key)
		if r.completedCommandItems == nil {
			r.completedCommandItems = map[string]bool{}
		}
		r.completedCommandItems[key] = true
		r.noteCommandApprovalHistoryPendingLocked(threadID, turnID)
	}
	r.commandApprovalPublicationWrites += len(completions)
	r.itemStartedTimesMu.Unlock()
	r.commandApprovalPublicationMu.Unlock()
	if len(completions) == 0 {
		return 0
	}
	for _, claimed := range completions {
		claimed := claimed
		go func() {
			defer r.endCommandApprovalPublication()
			r.publishClaimedCommandApprovalItem(threadID, turnID, claimed.params, claimed.startedAtMS, claimed.status)
		}()
	}
	return len(completions)
}

func (r *RuntimeRouter) endCommandApprovalPublication() {
	if r == nil {
		return
	}
	r.commandApprovalPublicationMu.Lock()
	if r.commandApprovalPublicationWrites > 0 {
		r.commandApprovalPublicationWrites--
	}
	if r.commandApprovalPublicationWrites == 0 && r.commandApprovalPublicationCond != nil {
		r.commandApprovalPublicationCond.Broadcast()
	}
	r.commandApprovalPublicationMu.Unlock()
}

// noteCommandApprovalHistoryPendingLocked registers one declined-or-failed
// command whose history write must finish before the interrupted turn publishes
// TurnAborted (Rust #64368, #64960). The caller holds itemStartedTimesMu, the
// same lock the abandonment scan takes, so a claim made here and a claim made
// by that scan are serialized.
func (r *RuntimeRouter) noteCommandApprovalHistoryPendingLocked(threadID string, turnID string) {
	if r == nil {
		return
	}
	key := itemLifecycleKey(threadID, turnID, "")
	if key == "" {
		return
	}
	r.commandApprovalHistoryMu.Lock()
	if r.commandApprovalHistoryPending == nil {
		r.commandApprovalHistoryPending = map[string]int{}
	}
	r.commandApprovalHistoryPending[key]++
	r.commandApprovalHistoryMu.Unlock()
}

func (r *RuntimeRouter) endCommandApprovalHistoryWrite(threadID string, turnID string) {
	if r == nil {
		return
	}
	key := itemLifecycleKey(threadID, turnID, "")
	if key == "" {
		return
	}
	r.commandApprovalHistoryMu.Lock()
	if pending := r.commandApprovalHistoryPending[key]; pending > 1 {
		r.commandApprovalHistoryPending[key] = pending - 1
	} else if pending == 1 {
		delete(r.commandApprovalHistoryPending, key)
		if r.commandApprovalHistoryCond != nil {
			r.commandApprovalHistoryCond.Broadcast()
		}
	}
	r.commandApprovalHistoryMu.Unlock()
}

// drainCommandApprovalHistoryWrites waits until every claimed decline for the
// turn has reached history, so TurnAborted is never published ahead of the
// declines that stopped the turn.
func (r *RuntimeRouter) drainCommandApprovalHistoryWrites(threadID string, turnID string) {
	if r == nil {
		return
	}
	key := itemLifecycleKey(threadID, turnID, "")
	if key == "" {
		return
	}
	r.commandApprovalHistoryMu.Lock()
	if r.commandApprovalHistoryCond == nil {
		r.commandApprovalHistoryCond = sync.NewCond(&r.commandApprovalHistoryMu)
	}
	for r.commandApprovalHistoryPending[key] > 0 {
		r.commandApprovalHistoryCond.Wait()
	}
	r.commandApprovalHistoryMu.Unlock()
}

func (r *RuntimeRouter) closeAndDrainCommandApprovalPublications() {
	if r == nil {
		return
	}
	r.commandApprovalPublicationMu.Lock()
	if r.commandApprovalPublicationCond == nil {
		r.commandApprovalPublicationCond = sync.NewCond(&r.commandApprovalPublicationMu)
	}
	r.commandApprovalPublicationClosed = true
	for r.commandApprovalPublicationWrites > 0 {
		r.commandApprovalPublicationCond.Wait()
	}
	r.commandApprovalPublicationMu.Unlock()
}

func cloneCommandApprovalParams(params *CommandExecutionRequestApprovalParams) *CommandExecutionRequestApprovalParams {
	if params == nil {
		return nil
	}
	out := *params
	out.ApprovalID = cloneString(params.ApprovalID)
	out.EnvironmentID = cloneString(params.EnvironmentID)
	out.Reason = cloneString(params.Reason)
	out.Command = cloneString(params.Command)
	out.CWD = cloneString(params.CWD)
	out.CommandActions = cloneMapSlice(params.CommandActions)
	out.ProposedNetworkPolicyAmendments = cloneMapSlice(params.ProposedNetworkPolicyAmendments)
	out.AvailableDecisions = append([]any(nil), params.AvailableDecisions...)
	out.Action = cloneAnyMap(params.Action)
	out.SuggestedProfile = cloneString(params.SuggestedProfile)
	out.UserApprovalMessage = cloneString(params.UserApprovalMessage)
	out.AdditionalPermissions = cloneAdditionalPermissionProfile(params.AdditionalPermissions)
	return &out
}

func (r *RuntimeRouter) completeCommandApprovalItemDeclined(threadID string, turnID string, params *CommandExecutionRequestApprovalParams) bool {
	return r.completeCommandApprovalItem(threadID, turnID, params, CommandExecutionDeclined)
}

func (r *RuntimeRouter) completeCommandApprovalItemFailed(threadID string, turnID string, params *CommandExecutionRequestApprovalParams) bool {
	return r.completeCommandApprovalItem(threadID, turnID, params, CommandExecutionFailed)
}

func commandApprovalSessionItem(turnID string, item ThreadItem, startedAtMS int64, completedAt time.Time) session.Item {
	startedAt := time.UnixMilli(startedAtMS).UTC()
	metadata := appTimingMetadata(appTurnMetadata(turnID, map[string]any{
		"source": string(CommandExecutionSourceAgent),
	}), startedAt, completedAt)
	return session.Item{
		ID:        item.ID,
		Type:      "commandExecution",
		CallID:    item.ID,
		CreatedAt: completedAt,
		Data:      cloneAnyMap(item.Data),
		Metadata:  metadata,
	}
}

// commandApprovalThreadItem is the command payload an approval reports when it
// owns the item lifecycle: the same fields Rust's CommandExecutionCompletionItem
// carries (command, cwd, parsed actions, agent source).
func commandApprovalThreadItem(params *CommandExecutionRequestApprovalParams, itemID string, status CommandExecutionStatus) ThreadItem {
	command := ""
	if params != nil && params.Command != nil {
		command = strings.TrimSpace(*params.Command)
	}
	cwd := ""
	if params != nil && params.CWD != nil {
		cwd = strings.TrimSpace(*params.CWD)
	}
	actions := []map[string]any{}
	if params != nil && len(params.CommandActions) > 0 {
		actions = append(actions, params.CommandActions...)
	} else if command != "" {
		actions = commandExecutionActions(shell.SplitCommandLine(command), command, cwd)
	}
	data := map[string]any{
		"command":        command,
		"cwd":            cwd,
		"source":         string(CommandExecutionSourceAgent),
		"status":         string(status),
		"commandActions": actions,
	}
	return ThreadItem{
		ID:        itemID,
		Type:      "commandExecution",
		Data:      data,
		CreatedAt: time.Now().UTC().UnixMilli(),
	}
}

// abortThreadPendingServerRequests cancels every request the thread still has
// pending, exactly like Rust's ThreadScopedOutgoingMessageSender::abort_pending_server_requests
// does on TurnStarted and on the latest turn's terminal event.
func (r *RuntimeRouter) abortThreadPendingServerRequests(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" || r.services.ServerRequests == nil {
		return
	}
	r.services.ServerRequests.CancelThreadPending(threadID, ErrServerRequestTurnTransition)
}

// approvalTurnTransitioned reports whether an approval wait was abandoned by
// its owning turn. A later turn transition has an explicit broker error, while
// an interrupt or deadline cancels the wait's context. Rust #64349 drops the
// proposal owner in all three cases, completing it as declined rather than as
// an approval transport failure.
func approvalTurnTransitioned(err error) bool {
	return err != nil && (errors.Is(err, ErrServerRequestTurnTransition) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}
