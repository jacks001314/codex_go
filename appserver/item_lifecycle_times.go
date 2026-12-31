package appserver

import "strings"

// withItemLifecycleTimestamps flattens an item notification's lifecycle times
// onto the item payload (Rust #57172). The payload keys are always present and
// serialize as null when the time is unknown.
//
// Rust records an item's start time in per-turn timing state when it publishes
// ItemStarted and reuses that exact value on ItemCompleted. Mirroring that here
// keeps the started/completed payloads consistent even when the completion
// payload is rebuilt from persisted metadata that carries no start time.
func (r *RuntimeRouter) withItemLifecycleTimestamps(method NotificationMethod, params any) any {
	switch method {
	case NotificationItemStarted:
		switch notification := params.(type) {
		case *ItemStartedNotification:
			if notification != nil {
				if notification.inProcessItem != nil {
					if notification.StartedAtMS != 0 {
						v := notification.StartedAtMS
						notification.inProcessItem.StartedAtMS = &v
					}
					notification.Item = threadItemStartedPayload(*notification.inProcessItem)
				}
				notification.Item = itemPayloadWithLifecycleTimes(notification.Item, notification.StartedAtMS, 0)
				if notification.inProcessItem != nil {
					notification.inProcessItem.StartedAtMS = cloneInt64(notification.inProcessItem.StartedAtMS)
					if notification.StartedAtMS != 0 {
						v := notification.StartedAtMS
						notification.inProcessItem.StartedAtMS = &v
					}
					notification.inProcessItem.CompletedAtMS = nil
				}
				r.rememberItemStartedTime(notification.ThreadID, notification.TurnID, notification.Item)
			}
		case ItemStartedNotification:
			if notification.inProcessItem != nil {
				if notification.StartedAtMS != 0 {
					v := notification.StartedAtMS
					notification.inProcessItem.StartedAtMS = &v
				}
				notification.Item = threadItemStartedPayload(*notification.inProcessItem)
			}
			notification.Item = itemPayloadWithLifecycleTimes(notification.Item, notification.StartedAtMS, 0)
			if notification.inProcessItem != nil {
				if notification.StartedAtMS != 0 {
					v := notification.StartedAtMS
					notification.inProcessItem.StartedAtMS = &v
				}
				notification.inProcessItem.CompletedAtMS = nil
			}
			r.rememberItemStartedTime(notification.ThreadID, notification.TurnID, notification.Item)
			return notification
		}
	case NotificationItemCompleted:
		switch notification := params.(type) {
		case *ItemCompletedNotification:
			if notification != nil {
				notification.Item = r.itemPayloadForCompletedNotification(notification)
				if notification.inProcessItem != nil {
					v := notification.CompletedAtMS
					if v != 0 {
						notification.inProcessItem.CompletedAtMS = &v
					}
					notification.inProcessItem.StartedAtMS = cloneInt64(notification.inProcessItem.StartedAtMS)
					if itemLifecycleMilli(notification.Item, "startedAtMs") != 0 {
						sv := itemLifecycleMilli(notification.Item, "startedAtMs")
						notification.inProcessItem.StartedAtMS = &sv
					}
				}
			}
		case ItemCompletedNotification:
			notification.Item = r.itemPayloadForCompletedNotification(&notification)
			if notification.inProcessItem != nil {
				v := notification.CompletedAtMS
				if v != 0 {
					notification.inProcessItem.CompletedAtMS = &v
				}
				if itemLifecycleMilli(notification.Item, "startedAtMs") != 0 {
					sv := itemLifecycleMilli(notification.Item, "startedAtMs")
					notification.inProcessItem.StartedAtMS = &sv
				}
			}
			return notification
		}
	case NotificationTurnCompleted:
		if notification, ok := params.(*TurnCompletedNotification); ok && notification != nil {
			r.clearItemStartedTimesForTurn(notification.ThreadID, notification.Turn.ID)
		}
	}
	return params
}

// itemPayloadForCompletedNotification resolves the start time the item was
// announced with. Rust falls back to the completion time when no start was
// recorded, so a live completion never carries a null start.
func (r *RuntimeRouter) itemPayloadForCompletedNotification(notification *ItemCompletedNotification) ThreadItemPayload {
	startedAtMS := r.takeItemStartedTime(notification.ThreadID, notification.TurnID, itemPayloadID(notification.Item))
	if startedAtMS == 0 {
		if projected, ok := r.threads.liveProjectionInProgressStartedAtMS(notification.ThreadID, notification.TurnID, itemPayloadID(notification.Item)); ok {
			startedAtMS = projected
		}
	}
	if startedAtMS == 0 {
		startedAtMS = itemLifecycleMilli(notification.Item, "startedAtMs")
	}
	return itemPayloadWithLifecycleTimes(notification.Item, startedAtMS, notification.CompletedAtMS)
}

// itemPayloadWithLifecycleTimes copies the payload and replaces its lifecycle
// keys. A zero notification time falls back to a time the payload already
// carries, so completing an item keeps the start time recorded at its start.
func itemPayloadWithLifecycleTimes(payload ThreadItemPayload, startedAtMS int64, completedAtMS int64) ThreadItemPayload {
	out := make(ThreadItemPayload, len(payload)+2)
	for key, value := range payload {
		if key == "startedAtMs" || key == "completedAtMs" {
			continue
		}
		out[key] = value
	}
	if startedAtMS == 0 {
		startedAtMS = itemLifecycleMilli(payload, "startedAtMs")
	}
	if completedAtMS == 0 {
		completedAtMS = itemLifecycleMilli(payload, "completedAtMs")
	}
	out["startedAtMs"] = nullableMilliseconds(startedAtMS)
	out["completedAtMs"] = nullableMilliseconds(completedAtMS)
	return out
}

func nullableMilliseconds(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

func itemLifecycleMilli(payload ThreadItemPayload, key string) int64 {
	switch typed := payload[key].(type) {
	case int:
		return int64(typed)
	case int32:
		return int64(typed)
	case int64:
		return typed
	case uint64:
		return int64(typed)
	case float64:
		return int64(typed)
	default:
		return 0
	}
}

func itemPayloadID(payload ThreadItemPayload) string {
	id, _ := payload["id"].(string)
	return strings.TrimSpace(id)
}

func itemLifecycleKey(threadID string, turnID string, itemID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID) + "\x00" + strings.TrimSpace(itemID)
}

type commandApprovalOwner struct {
	params   *CommandExecutionRequestApprovalParams
	approved bool
}

// ownCommandApprovalItem records one proposal without duplicating an existing
// command start. A sandbox retry replaces an execution handoff with a new owner
// for the same item, while the first observed start timestamp remains canonical.
func (r *RuntimeRouter) ownCommandApprovalItem(threadID string, turnID string, itemID string, startedAtMS int64, params *CommandExecutionRequestApprovalParams) (bool, bool) {
	if r == nil || strings.TrimSpace(itemID) == "" || startedAtMS <= 0 || params == nil {
		return false, false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	defer r.itemStartedTimesMu.Unlock()
	if r.completedCommandItems[key] {
		return false, false
	}
	opened := r.itemStartedTimes[key] == 0
	if opened {
		if r.itemStartedTimes == nil {
			r.itemStartedTimes = map[string]int64{}
		}
		r.itemStartedTimes[key] = startedAtMS
	}
	if r.commandApprovalOwners == nil {
		r.commandApprovalOwners = map[string]*commandApprovalOwner{}
	}
	if r.commandApprovalOwners[key] == nil {
		r.commandApprovalOwners[key] = &commandApprovalOwner{params: cloneCommandApprovalParams(params)}
	}
	return opened, true
}

func (r *RuntimeRouter) approveCommandApprovalItem(threadID string, turnID string, itemID string) bool {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	defer r.itemStartedTimesMu.Unlock()
	owner := r.commandApprovalOwners[key]
	if owner == nil {
		return false
	}
	owner.approved = true
	return true
}

// handoffCommandApprovalItem releases an approval-owned proposal immediately
// before the runner attempts launch. Core completion owns the item from there.
func (r *RuntimeRouter) handoffCommandApprovalItem(threadID string, turnID string, itemID string) bool {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	defer r.itemStartedTimesMu.Unlock()
	if r.commandApprovalOwners[key] == nil {
		return false
	}
	delete(r.commandApprovalOwners, key)
	return true
}

// rememberItemStartedTime records the start time published on ItemStarted so
// the matching ItemCompleted reports the same startedAtMs (Rust #57172).
func (r *RuntimeRouter) rememberItemStartedTime(threadID string, turnID string, payload ThreadItemPayload) {
	if r == nil {
		return
	}
	itemID := itemPayloadID(payload)
	startedAtMS := itemLifecycleMilli(payload, "startedAtMs")
	if itemID == "" || startedAtMS == 0 {
		return
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	if r.itemStartedTimes == nil {
		r.itemStartedTimes = map[string]int64{}
	}
	// Rust's record_command_start keeps the first observed start so the
	// approval-opened item and the core item share one timestamp.
	if _, recorded := r.itemStartedTimes[key]; !recorded {
		r.itemStartedTimes[key] = startedAtMS
	}
	r.itemStartedTimesMu.Unlock()
}

// commandItemStartedAtMS reports the recorded start time without consuming it.
func (r *RuntimeRouter) commandItemStartedAtMS(threadID string, turnID string, itemID string) int64 {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return 0
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	startedAtMS := r.itemStartedTimes[key]
	r.itemStartedTimesMu.Unlock()
	return startedAtMS
}

// commandItemCompleted reports whether this item already published a terminal
// status.
func (r *RuntimeRouter) commandItemCompleted(threadID string, turnID string, itemID string) bool {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	completed := r.completedCommandItems[key]
	r.itemStartedTimesMu.Unlock()
	return completed
}

// claimCommandItemNotification gives one ordinary command completion ownership
// of item/completed. It does not consume the start timestamp; the shared
// lifecycle timestamp hook does that after dedupe succeeds.
func (r *RuntimeRouter) claimCommandItemNotification(threadID string, turnID string, itemID string) bool {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	defer r.itemStartedTimesMu.Unlock()
	if r.completedCommandItems[key] {
		return false
	}
	if r.completedCommandItems == nil {
		r.completedCommandItems = map[string]bool{}
	}
	r.completedCommandItems[key] = true
	delete(r.commandApprovalOwners, key)
	return true
}

// claimCommandItemCompletion atomically consumes the recorded start and marks
// the command complete. Approval resolution and the tool result can race; the
// winner owns persistence and item/completed, while the loser is suppressed by
// dropDuplicateCommandItemCompleted.
func (r *RuntimeRouter) claimCommandItemCompletion(threadID string, turnID string, itemID string, status CommandExecutionStatus) (int64, CommandExecutionStatus, bool) {
	if r == nil || strings.TrimSpace(itemID) == "" {
		return 0, status, false
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	defer r.itemStartedTimesMu.Unlock()
	if r.completedCommandItems[key] {
		return 0, status, false
	}
	startedAtMS := r.itemStartedTimes[key]
	if startedAtMS == 0 {
		return 0, status, false
	}
	if owner := r.commandApprovalOwners[key]; owner != nil && owner.approved && status == CommandExecutionDeclined {
		status = CommandExecutionFailed
	}
	delete(r.itemStartedTimes, key)
	delete(r.commandApprovalOwners, key)
	if r.completedCommandItems == nil {
		r.completedCommandItems = map[string]bool{}
	}
	r.completedCommandItems[key] = true
	// A claimed decline now owes a history write. Registering it under
	// itemStartedTimesMu keeps the register/claim pair atomic against the
	// abandonment scan, so an interrupt cannot miss a decline that is already
	// being recorded (Rust #64368, #64960).
	r.noteCommandApprovalHistoryPendingLocked(threadID, turnID)
	return startedAtMS, status, true
}

// dropDuplicateCommandItemStarted reports whether a command item already
// published item/started. Rust suppresses the later duplicate core start once
// an approval opened the item (ThreadState::record_command_start).
func (r *RuntimeRouter) dropDuplicateCommandItemStarted(method NotificationMethod, params any) bool {
	if r == nil || method != NotificationItemStarted {
		return false
	}
	var threadID, turnID string
	var payload ThreadItemPayload
	switch notification := params.(type) {
	case *ItemStartedNotification:
		if notification == nil {
			return false
		}
		threadID, turnID, payload = notification.ThreadID, notification.TurnID, notification.Item
	case ItemStartedNotification:
		threadID, turnID, payload = notification.ThreadID, notification.TurnID, notification.Item
	default:
		return false
	}
	if itemPayloadType(payload) != "commandExecution" {
		return false
	}
	itemID := itemPayloadID(payload)
	return r.commandItemStartedAtMS(threadID, turnID, itemID) != 0 || r.threads.liveProjectionHasInProgressItem(threadID, turnID, itemID)
}

func itemPayloadType(payload ThreadItemPayload) string {
	value, _ := payload["type"].(string)
	return strings.TrimSpace(value)
}

// dropDuplicateCommandItemCompleted atomically gives the first command
// completion ownership and drops every later terminal notification. Approval
// resolution and the core tool result can race; both must agree on the same
// winner (Rust #61841/#64341).
func (r *RuntimeRouter) dropDuplicateCommandItemCompleted(method NotificationMethod, params any) bool {
	if r == nil || method != NotificationItemCompleted {
		return false
	}
	var threadID, turnID string
	var payload ThreadItemPayload
	switch notification := params.(type) {
	case *ItemCompletedNotification:
		if notification == nil {
			return false
		}
		threadID, turnID, payload = notification.ThreadID, notification.TurnID, notification.Item
	case ItemCompletedNotification:
		threadID, turnID, payload = notification.ThreadID, notification.TurnID, notification.Item
	default:
		return false
	}
	if itemPayloadType(payload) != "commandExecution" {
		return false
	}
	return !r.claimCommandItemNotification(threadID, turnID, itemPayloadID(payload))
}

func (r *RuntimeRouter) takeItemStartedTime(threadID string, turnID string, itemID string) int64 {
	if r == nil || itemID == "" {
		return 0
	}
	key := itemLifecycleKey(threadID, turnID, itemID)
	r.itemStartedTimesMu.Lock()
	startedAtMS := r.itemStartedTimes[key]
	delete(r.itemStartedTimes, key)
	r.itemStartedTimesMu.Unlock()
	return startedAtMS
}

// clearItemStartedTimesForTurn drops any start times a turn never completed,
// matching Rust's per-turn timing state lifetime.
func (r *RuntimeRouter) clearItemStartedTimesForTurn(threadID string, turnID string) {
	if r == nil {
		return
	}
	prefix := itemLifecycleKey(threadID, turnID, "")
	r.itemStartedTimesMu.Lock()
	for key := range r.itemStartedTimes {
		if strings.HasPrefix(key, prefix) {
			delete(r.itemStartedTimes, key)
		}
	}
	for key := range r.completedCommandItems {
		if strings.HasPrefix(key, prefix) {
			delete(r.completedCommandItems, key)
		}
	}
	for key := range r.commandApprovalOwners {
		if strings.HasPrefix(key, prefix) {
			delete(r.commandApprovalOwners, key)
		}
	}
	r.itemStartedTimesMu.Unlock()
}
