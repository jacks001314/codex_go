package appserver

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

// appTurnItemRecorder persists a running app-server turn's completed items at
// the same boundary as Rust's Session::record_conversation_items: each model
// response item, dispatchable tool call, and completed tool output reaches the
// durable thread store and rollout before the whole turn finishes.
type appTurnItemRecorder struct {
	router  *RuntimeRouter
	thread  session.ThreadID
	turnID  string
	started time.Time
	// Plan mode lets completed assistant messages split <proposed_plan> into
	// the visible agent message and the plan item at the completion boundary.
	planMode       bool
	planIdentities *planItemIdentities

	mu sync.Mutex
	// persisted tracks stable identities written during this turn. The final
	// turn batch intersects against this set and only appends what real-time
	// callbacks did not already record.
	persisted map[string]int
	// rolloutPend holds items whose store append succeeded but whose rollout
	// append failed. They are flushed before the next rollout write and at turn
	// finalization even if a later response/tool never arrives.
	rolloutPend []session.Item
	// finalizeItem lets the turn prepare fresh tool audio (upload / budget)
	// before the item reaches durable history, matching Rust's
	// prepare_conversation_items_for_history at the record boundary.
	finalizeItem func(*session.Item)

	usageMu           sync.Mutex
	usageInitialized  bool
	threadBaseUsage   TokenUsageBreakdown
	turnUsage         model.AgentUsage
	lastReasoning     *bool
	pendingTokenCount bool
	lastResponseUsage model.AgentUsage
	lastRateLimits    map[string]any
}

func (r *RuntimeRouter) newAppTurnItemRecorder(threadID string, turnID string, startedAt time.Time) *appTurnItemRecorder {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" || !r.hasRuntimeThreadStore() {
		return nil
	}
	return &appTurnItemRecorder{
		router:    r,
		thread:    session.ThreadID(threadID),
		turnID:    strings.TrimSpace(turnID),
		started:   startedAt.UTC(),
		persisted: map[string]int{},
	}
}

// record appends items in order to the durable thread record and rollout while
// holding the router's unified persistence lock. The same lock serializes the
// final batch, pending unified-exec items, and portal/mid-turn compaction.
func (rec *appTurnItemRecorder) setPlanMode(planMode bool, identities *planItemIdentities) {
	if rec == nil {
		return
	}
	rec.mu.Lock()
	rec.planMode = planMode
	rec.planIdentities = identities
	rec.mu.Unlock()
}

func (rec *appTurnItemRecorder) record(items []session.Item) {
	if rec == nil || rec.router == nil || len(items) == 0 {
		return
	}
	clean := cloneRuntimeSessionItems(items)
	for i := range clean {
		if clean[i].CreatedAt.IsZero() {
			clean[i].CreatedAt = rec.started
		}
		if clean[i].Metadata == nil {
			clean[i].Metadata = map[string]any{}
		}
		if _, ok := clean[i].Metadata["turnId"]; !ok {
			clean[i].Metadata["turnId"] = rec.turnID
		}
		if rec.finalizeItem != nil {
			rec.finalizeItem(&clean[i])
		}
	}

	rec.router.unifiedExecPersistMu.Lock()
	defer rec.router.unifiedExecPersistMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()

	missing := rec.missingLocked(clean)
	if len(missing) == 0 {
		return
	}
	// Runtime append assigns history_sequence and copies the assigned sequence
	// back into the slice, so the rollout line carries the same harness
	// checkpoint as the store record.
	if _, err := rec.router.runtimeAppendItemsWithRawEvents(rec.thread, missing, false); err != nil {
		slog.Warn("failed to persist live turn items", "thread_id", rec.thread, "turn_id", rec.turnID, "item_count", len(missing), "error", err)
		return
	}
	for i := range missing {
		rec.persisted[appTurnItemIdentity(&missing[i])]++
	}
	rec.rolloutPend = append(rec.rolloutPend, cloneRuntimeSessionItems(missing)...)
	rec.flushRolloutLocked()
}

// flushRolloutLocked drains store-committed items to the rollout. A failed
// attempt keeps them pending so a later flush or finalization can reconcile the
// rollout without appending a second store record.
func (rec *appTurnItemRecorder) flushRolloutLocked() {
	if rec == nil || rec.router == nil || len(rec.rolloutPend) == 0 {
		return
	}
	items := cloneRuntimeSessionItems(rec.rolloutPend)
	if err := rec.router.appendRuntimeRollout(string(rec.thread), items, rec.started); err != nil {
		slog.Warn("failed to persist live turn items to rollout", "thread_id", rec.thread, "turn_id", rec.turnID, "item_count", len(items), "error", err)
		return
	}
	rec.rolloutPend = nil
}

// mergeFinalTurnSessionItems returns the durable record plus any final
// projection items not already represented by a stable identity. The resulting
// slice preserves durable order for real-time items while including any
// fallback items that were never recorded through a live callback.
func mergeFinalTurnSessionItems(record *session.Record, candidates []session.Item) []session.Item {
	if record == nil || len(record.Items) == 0 {
		return cloneRuntimeSessionItems(candidates)
	}
	out := cloneRuntimeSessionItems(record.Items)
	missing := appMissingTurnItems(out, candidates)
	if len(missing) > 0 {
		out = append(out, missing...)
	}
	return out
}

func appMissingTurnItems(existing []session.Item, candidates []session.Item) []session.Item {
	seen := make(map[string]int, len(existing))
	for i := range existing {
		seen[appTurnItemIdentity(&existing[i])]++
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := appTurnItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// flushRollout retries any rollout writes deferred by a transient failure.
func (rec *appTurnItemRecorder) flushRollout() {
	if rec == nil || rec.router == nil {
		return
	}
	rec.router.unifiedExecPersistMu.Lock()
	defer rec.router.unifiedExecPersistMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.flushRolloutLocked()
}

// flushRolloutUnderRouterLock is the finalization variant for a caller that
// already holds router.unifiedExecPersistMu.
func (rec *appTurnItemRecorder) flushRolloutUnderRouterLock() {
	if rec == nil || rec.router == nil {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.flushRolloutLocked()
}

// applyFinalMetadata mirrors the completion-only metadata the final turn
// projection attaches to already-durable items: indexed response timing and
// sampled_through_sequence. A live append cannot know the completed profile
// yet, so update the stored item in place without appending a duplicate.
func (rec *appTurnItemRecorder) applyFinalMetadata(items []session.Item, profile *turn.Profile, sampledThrough *uint64) {
	if rec == nil || rec.router == nil || len(items) == 0 || (profile == nil && sampledThrough == nil) {
		return
	}
	// Callers invoke this from the final persistence section while already
	// holding unifiedExecPersistMu. Re-acquiring it here would deadlock the
	// turn before token usage and turn/completed notifications are emitted.
	rec.mu.Lock()
	defer rec.mu.Unlock()
	record, err := rec.router.services.ThreadRouter.store.Read(rec.thread, true, true)
	if err != nil || record == nil {
		return
	}
	changed := false
	for i := range items {
		if items[i].ID == "" {
			continue
		}
		for j := range record.Items {
			if record.Items[j].ID != items[i].ID {
				continue
			}
			if profile != nil {
				if record.Items[j].Metadata == nil {
					record.Items[j].Metadata = map[string]any{}
				}
				addAppTimingProfileMetadata(record.Items[j].Metadata, profile)
			}
			if sampledThrough != nil {
				if record.Items[j].Metadata == nil {
					record.Items[j].Metadata = map[string]any{}
				}
				record.Items[j].Metadata["sampled_through_sequence"] = *sampledThrough
			}
			changed = true
			break
		}
	}
	if !changed {
		return
	}
	if err := rec.router.runtimeSaveThreadRecord(record); err != nil {
		slog.Warn("failed to update live item metadata", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
	}
}

// missingLocked filters against both the durable record (which may already
// contain items from earlier callbacks or external writes) and the recorder's
// turn-local identities. Keeping the latter matters after compaction rebases
// the durable record to a replacement history.
func (rec *appTurnItemRecorder) missingLocked(candidates []session.Item) []session.Item {
	seen := make(map[string]int, len(rec.persisted))
	if record, err := rec.router.threadRecord(rec.thread, true, true); err == nil && record != nil {
		for i := range record.Items {
			seen[appTurnItemIdentity(&record.Items[i])]++
		}
	}
	for identity, count := range rec.persisted {
		seen[identity] += count
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := appTurnItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// reset forgets turn-local identities after a compaction replacement has
// installed a new durable baseline. The next live item must be persisted even
// when its content resembles a pre-compaction item.
func (rec *appTurnItemRecorder) reset() {
	if rec == nil {
		return
	}
	rec.mu.Lock()
	rec.persisted = map[string]int{}
	// The compacted baseline already contains every item recorded before the
	// replacement. Do not replay deferred pre-compaction rollout writes after
	// the compacted checkpoint.
	rec.rolloutPend = nil
	rec.mu.Unlock()
}

// takeMissing returns the final-turn items that were not persisted live. It is
// used after compaction resets so the final batch still reconciles any gaps.
func (rec *appTurnItemRecorder) takeMissing(recordItems []session.Item, candidates []session.Item) []session.Item {
	if rec == nil {
		return session.MissingItems(recordItems, candidates)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	seen := make(map[string]int, len(recordItems)+len(rec.persisted))
	for i := range recordItems {
		seen[appTurnItemIdentity(&recordItems[i])]++
	}
	for identity, count := range rec.persisted {
		seen[identity] += count
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := appTurnItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// appTurnItemIdentity mirrors session.MissingItems' stable identities while
// also disambiguating turn-bearing non-tool items such as assistant messages.
func appTurnItemIdentity(item *session.Item) string {
	if item == nil {
		return ""
	}
	turnID := firstNonEmpty(
		runtimeStringFromMap(item.Metadata, "turnId"),
		runtimeStringFromMap(item.Metadata, "turn_id"),
		runtimeStringFromMap(item.Data, "turnId"),
		runtimeStringFromMap(item.Data, "turn_id"),
	)
	callID := strings.TrimSpace(item.CallID)
	if callID == "" {
		callID = firstNonEmpty(runtimeStringFromMap(item.Data, "call_id"), runtimeStringFromMap(item.Data, "callId"))
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "tool_output", "function_call_output", "custom_tool_call_output", "tool_search_output":
		if callID != "" {
			return strings.Join([]string{"tool_output", callID}, "\x00")
		}
	case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call":
		if callID != "" {
			return strings.Join([]string{item.Type, "call", callID}, "\x00")
		}
	}
	if id := strings.TrimSpace(item.ID); id != "" {
		return strings.Join([]string{id, item.Type, item.Role, turnID, item.Text}, "\x00")
	}
	return strings.Join([]string{item.Type, item.Role, turnID, item.Text, item.ResponseID}, "\x00")
}

func runtimeStringFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	text, _ := values[key].(string)
	return strings.TrimSpace(text)
}

// recordCompletedResponse persists Rust's per-response TokenUsageRecord at the
// record_observed_response_completed -> record_response_token_usage boundary,
// before the response's tools or the next sampling request run.
func (rec *appTurnItemRecorder) recordCompletedResponse(response *model.AgentResponse, ctx turn.CompletedResponseItemContext, turnModel string, params *turn.TurnStartParams) {
	if rec == nil || rec.router == nil || response == nil {
		return
	}
	usage := response.Usage
	totalUsage := model.AgentUsageTotalTokens(usage)
	if totalUsage <= 0 && usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.CachedInputTokens == 0 {
		return
	}
	rec.usageMu.Lock()
	if !rec.usageInitialized {
		rec.usageInitialized = true
		if record, err := rec.router.threadRecord(rec.thread, true, true); err == nil && record != nil {
			if stored := tokenUsageBreakdownFromMetadata(record.Metadata.Extra["total_token_usage"]); stored != nil {
				rec.threadBaseUsage = *stored
			}
		}
	}
	rec.turnUsage = addTokenUsageRecordUsage(rec.turnUsage, usage)
	threadAtResponse := rec.threadBaseUsage
	addAgentUsageToBreakdown(&threadAtResponse, rec.turnUsage)
	if response.ReasoningIncluded != nil {
		value := *response.ReasoningIncluded
		rec.lastReasoning = &value
	}
	rec.lastResponseUsage = usage
	rec.pendingTokenCount = true
	if len(response.RateLimits) > 0 {
		rec.lastRateLimits = appRateLimitSnapshot(response.RateLimits)
	}
	turnTotal := rec.turnUsage
	rec.usageMu.Unlock()

	now := time.Now().UTC()
	record := rollout.TokenUsageRecord{
		ThreadID:         strings.TrimSpace(string(rec.thread)),
		TurnID:           strings.TrimSpace(rec.turnID),
		SessionID:        strings.TrimSpace(string(rec.thread)),
		RootTurnID:       strings.TrimSpace(rec.turnID),
		ResponseID:       strings.TrimSpace(response.ResponseID),
		Model:            rollout.TokenUsageModel(response.Model, turnModel),
		Usage:            tokenUsageRecordMap(usage),
		TurnTokenUsage:   tokenUsageRecordMap(turnTotal),
		ThreadTokenUsage: tokenUsageBreakdownRecordMap(&threadAtResponse),
	}
	rec.router.unifiedExecPersistMu.Lock()
	defer rec.router.unifiedExecPersistMu.Unlock()
	rec.mu.Lock()
	rec.flushRolloutLocked()
	rec.mu.Unlock()
	_ = rec.router.withRuntimeRollout(string(rec.thread), func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenUsageRecord(record, now)
	})
}

func appRateLimitSnapshot(limits []model.ResponsesRateLimitSnapshot) map[string]any {
	if len(limits) == 0 {
		return nil
	}
	snapshot := limits[0]
	for i := range limits {
		if limits[i].LimitID == "codex" {
			snapshot = limits[i]
			break
		}
	}
	return map[string]any{
		"limit_id":                snapshot.LimitID,
		"limit_name":              snapshot.LimitName,
		"primary":                 appRateLimitWindow(snapshot.Primary),
		"secondary":               appRateLimitWindow(snapshot.Secondary),
		"credits":                 appRateLimitCredits(snapshot.Credits),
		"plan_type":               snapshot.PlanType,
		"rate_limit_reached_type": snapshot.RateLimitReachedType,
	}
}

func appRateLimitWindow(window *model.ResponsesRateLimitWindow) any {
	if window == nil {
		return nil
	}
	return map[string]any{"used_percent": window.UsedPercent, "window_minutes": window.WindowDurationMins, "resets_at": window.ResetsAt}
}

func appRateLimitCredits(credits *model.ResponsesCreditsSnapshot) any {
	if credits == nil {
		return nil
	}
	return map[string]any{"has_credits": credits.HasCredits, "unlimited": credits.Unlimited, "balance": credits.Balance}
}

// flushTokenCount emits the deferred token_count event at the continued
// sampling boundary, after pending tools resolve and before the next request.
func (rec *appTurnItemRecorder) flushTokenCount(turnModel string, params *turn.TurnStartParams) {
	if rec == nil || rec.router == nil {
		return
	}
	rec.router.unifiedExecPersistMu.Lock()
	defer rec.router.unifiedExecPersistMu.Unlock()
	rec.flushTokenCountUnderRouterLock(turnModel, params)
}

// flushTokenCountUnderRouterLock is the finalization variant for a caller that
// already holds router.unifiedExecPersistMu.
func (rec *appTurnItemRecorder) flushTokenCountUnderRouterLock(turnModel string, params *turn.TurnStartParams) {
	if rec == nil || rec.router == nil {
		return
	}
	rec.usageMu.Lock()
	if !rec.pendingTokenCount {
		rec.usageMu.Unlock()
		return
	}
	rec.pendingTokenCount = false
	lastUsage := rec.lastResponseUsage
	threadAtResponse := rec.threadBaseUsage
	addAgentUsageToBreakdown(&threadAtResponse, rec.turnUsage)
	reasoningIncluded := rec.lastReasoning
	rateLimits := cloneAnyMap(rec.lastRateLimits)
	rec.usageMu.Unlock()

	window := rec.router.effectiveModelContextWindowForModel(turnModel, params)
	info := map[string]any{
		"total_token_usage":             tokenUsageBreakdownRecordMap(&threadAtResponse),
		"last_token_usage":              tokenUsageRecordMap(lastUsage),
		"last_usage_includes_reasoning": rec.router.modelUsesResponsesLite(turnModel),
		"model_context_window":          window,
	}
	if reasoningIncluded != nil {
		info["last_usage_includes_reasoning"] = *reasoningIncluded
	}
	now := time.Now().UTC()
	rec.mu.Lock()
	rec.flushRolloutLocked()
	rec.mu.Unlock()
	_ = rec.router.withRuntimeRollout(string(rec.thread), func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(info, rateLimits, now)
	})
}

// recordCompletedResponseItem mirrors Rust's record_completed_response_item:
// every completed model item is made durable when its stream item completes.
func (rec *appTurnItemRecorder) recordCompletedResponseItem(item model.AgentItem, ctx turn.CompletedResponseItemContext) {
	if rec == nil || rec.router == nil {
		return
	}
	response := ctx.Response
	responseID := ""
	metadata := appTurnMetadata(rec.turnID, nil)
	if response != nil {
		responseID = response.ResponseID
		usage := response.Usage
		metadata = appResponseMetadata(rec.turnID, response, &usage, nil)
	}

	items := rec.responseItems(item, response, responseID, metadata, ctx)
	if ctx.SampledThroughSequence != nil {
		for i := range items {
			session.MergeItemHarnessMetadata(&items[i], map[string]any{
				"sampled_through_sequence": *ctx.SampledThroughSequence,
			})
		}
	}
	if len(items) > 0 {
		rec.record(items)
	}
}

func (rec *appTurnItemRecorder) responseItems(item model.AgentItem, response *model.AgentResponse, responseID string, metadata map[string]any, ctx turn.CompletedResponseItemContext) []session.Item {
	createdAt := rec.started
	fallbackID := fallbackAssistantSessionItemID(rec.turnID, ctx.ResponseIndex)
	itemType := firstNonEmpty(strings.TrimSpace(item.Type), "agent_message")
	if itemType == "message" {
		itemType = "agent_message"
	}
	switch itemType {
	case "compaction", "context_compaction":
		return nil
	case "web_search_call":
		action, query := appWebSearchActionFromAgentItem(&item)
		raw, _ := json.Marshal(&item)
		return []session.Item{{
			ID:         firstNonEmpty(item.ID, item.CallID, "web-search-"+safeIdentifier(rec.turnID)),
			Type:       "webSearch",
			Text:       query,
			CreatedAt:  createdAt,
			Data:       map[string]any{"query": query, "action": action},
			Metadata:   cloneAnyMap(metadata),
			Raw:        raw,
			ResponseID: responseID,
		}}
	case "image_generation_call":
		// The final turn projection handles hosted image generation through the
		// tool execution path; do not persist a half-formed image item before
		// the output exists.
		return nil
	case "function_call", "custom_tool_call", "tool_search_call":
		// Rust records the raw model item at the completed-output boundary,
		// before record_observed_response_completed persists its TokenUsageRecord.
		// Build the call from the announcement here so the raw response_item and
		// its usage record keep the model's actual order; the dispatch callback
		// later enriches the same call rather than appending a second one.
		invocation := appInvocationForAgentItem(&item)
		if invocation == nil || strings.TrimSpace(invocation.CallID) == "" {
			return nil
		}
		execution := &turn.ToolExecutionResult{Invocation: invocation}
		call, ok := sessionItemForAppToolCall(rec.turnID, execution, createdAt, metadata)
		if !ok {
			return nil
		}
		return []session.Item{call}
	}
	text := firstNonEmpty(item.Text, responseMessage(response))
	if strings.TrimSpace(text) == "" && itemType != "reasoning" {
		return nil
	}
	role := "assistant"
	if itemType == "reasoning" {
		role = ""
	}
	raw, _ := json.Marshal(&item)
	sess := session.Item{
		ID:            firstNonEmpty(item.ID, fallbackID),
		Type:          itemType,
		Role:          role,
		Text:          text,
		CreatedAt:     createdAt,
		Data:          cloneAnyMap(item.Data),
		Metadata:      cloneAnyMap(metadata),
		Raw:           raw,
		ResponseID:    responseID,
		ContentFormat: cloneAgentMessageFormat(item.ContentFormat),
		Rendering:     item.Rendering.Clone(),
	}
	if ctx.SampledThroughSequence != nil {
		if sess.Metadata == nil {
			sess.Metadata = map[string]any{}
		}
		sess.Metadata["sampled_through_sequence"] = *ctx.SampledThroughSequence
	}
	rec.mu.Lock()
	planMode := rec.planMode
	planIDs := rec.planIdentities
	rec.mu.Unlock()
	if planMode && itemType == "agent_message" {
		visibleText, planText, hasPlan := splitProposedPlanText(text)
		out := make([]session.Item, 0, 2)
		if strings.TrimSpace(visibleText) != "" {
			visibleItem := sess
			visibleItem.Text = visibleText
			out = append(out, visibleItem)
		}
		if hasPlan && planIDs != nil {
			planKey := responseID
			if planKey == "" {
				planKey = fmt.Sprintf("response-%d", ctx.ResponseIndex)
			}
			planID := planIDs.complete(planKey)
			// Plans completed by a failed attempt survive the retry in the final
			// turn projection. Persist them before the retry's plan so live
			// rollout order matches the final order instead of appending the
			// earlier plan after the later one.
			for _, prior := range planIDs.completedPlans() {
				if prior.ID == planID {
					continue
				}
				priorMetadata := appTurnMetadata(rec.turnID, map[string]any{
					"responseId":  prior.ResponseID,
					"response_id": prior.ResponseID,
				})
				out = append(out, session.Item{
					ID:         prior.ID,
					Type:       "plan",
					Text:       prior.Text,
					CreatedAt:  createdAt,
					Metadata:   priorMetadata,
					ResponseID: prior.ResponseID,
				})
			}
			planItem := session.Item{
				ID:         planID,
				Type:       "plan",
				Text:       planText,
				CreatedAt:  createdAt,
				Metadata:   cloneAnyMap(metadata),
				ResponseID: responseID,
			}
			out = append(out, planItem)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return []session.Item{sess}
}

func responseMessage(response *model.AgentResponse) string {
	if response == nil {
		return ""
	}
	return response.Message
}

// recordToolCallRecorded persists a resolved tool call before readiness waits,
// pre-tool hooks, or handler execution (Rust stream_events_utils.rs).
func (rec *appTurnItemRecorder) recordToolCallRecorded(invocation *tool.Invocation, recordedAt time.Time) {
	if rec == nil || invocation == nil {
		return
	}
	execution := &turn.ToolExecutionResult{Invocation: invocation, StartedAt: invocation.StartedAt}
	item, ok := sessionItemForAppToolCall(rec.turnID, execution, recordedAt, nil)
	if !ok {
		return
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = recordedAt
	}
	// The response completion callback already persisted the raw call with the
	// same stable identity before usage. When it exists, enrich it in place with
	// the resolved invocation instead of appending a duplicate.
	if rec.callItemExists(invocation.CallID, item.Type) {
		rec.backfillToolCall(invocation.CallID, item, execution)
		return
	}
	rec.record([]session.Item{item})
}

// callItemExists reports whether the durable turn already contains a call item
// for callID with the expected response-item type. Looking at the durable record
// (rather than only rec.persisted) also covers calls that were persisted at the
// response boundary and later recovered after a compaction reset.
func (rec *appTurnItemRecorder) callItemExists(callID string, itemType string) bool {
	if rec == nil || rec.router == nil || strings.TrimSpace(callID) == "" {
		return false
	}
	record, err := rec.router.threadRecord(rec.thread, true, true)
	if err != nil || record == nil {
		return false
	}
	for i := range record.Items {
		item := &record.Items[i]
		itemCallID := strings.TrimSpace(item.CallID)
		if itemCallID == "" {
			itemCallID = firstNonEmpty(runtimeStringFromMap(item.Data, "call_id"), runtimeStringFromMap(item.Data, "callId"))
		}
		if itemCallID != callID {
			continue
		}
		if item.Type == itemType || item.Type == "function_call" || item.Type == "custom_tool_call" || item.Type == "tool_search_call" || item.Type == "local_shell_call" {
			return true
		}
	}
	return false
}

// appInvocationForAgentItem turns a raw completed model tool-call item into the
// invocation shape both the response boundary and the dispatch boundary use.
func appInvocationForAgentItem(item *model.AgentItem) *tool.Invocation {
	if item == nil {
		return nil
	}
	callID := firstNonEmpty(strings.TrimSpace(item.CallID), strings.TrimSpace(item.ID))
	if callID == "" {
		return nil
	}
	kind := tool.PayloadFunction
	switch strings.TrimSpace(item.Type) {
	case "custom_tool_call":
		kind = tool.PayloadCustom
	case "tool_search_call":
		kind = tool.PayloadToolSearch
	}
	payload := tool.Payload{Kind: kind}
	switch kind {
	case tool.PayloadCustom:
		payload.Input = firstNonEmpty(item.Input, item.Arguments)
	case tool.PayloadToolSearch:
		// Streamed Responses tool_search_call items expose the search payload
		// through `arguments`; only callers that already decoded it populate
		// Search. Mirror model.agentItemSearchArguments and the dispatcher's
		// toolSearchMapFromAgentItem so both boundaries build the same call.
		payload.Search = appToolSearchArguments(item)
	default:
		payload.Arguments = item.Arguments
	}
	return &tool.Invocation{
		CallID:   callID,
		ToolName: tool.ToolName{Namespace: item.Namespace, Name: item.Name},
		Payload:  payload,
	}
}

// appToolSearchArguments returns the tool_search_call payload from either the
// decoded Search map or the raw Responses `arguments` JSON.
func appToolSearchArguments(item *model.AgentItem) map[string]any {
	if item == nil {
		return nil
	}
	if len(item.Search) > 0 {
		return cloneAnyMap(item.Search)
	}
	if strings.TrimSpace(item.Arguments) == "" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(item.Arguments), &out); err != nil {
		return nil
	}
	return out
}

// recordToolCompleted persists the tool output immediately after the handler
// returns. The call itself has already been written at the recorded boundary;
// any enriched display fields (MCP/dynamic/fileChange) are backfilled onto that
// durable call instead of appending a duplicate.
func (rec *appTurnItemRecorder) recordToolCompleted(execution *turn.ToolExecutionResult) {
	if rec == nil || execution == nil || execution.Invocation == nil {
		return
	}
	createdAt := execution.FinishedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	items := sessionItemsForAppToolExecution(rec.turnID, execution, createdAt)
	if len(items) == 0 {
		return
	}
	callID := strings.TrimSpace(execution.Invocation.CallID)
	if callID == "" {
		callID = appToolExecutionCallID(execution, createdAt)
	}
	var outputItems []session.Item
	for i := range items {
		if items[i].Type == "tool_output" || runtimeSessionItemIsToolOutput(&items[i]) {
			outputItems = append(outputItems, items[i])
			continue
		}
		rec.backfillToolCall(callID, items[i], execution)
	}
	if len(outputItems) > 0 {
		rec.record(outputItems)
	}
}

// backfillToolCall updates the persisted call item with the enriched display
// metadata resolved at execution completion, preserving its original ID,
// CreatedAt and history sequence.
func (rec *appTurnItemRecorder) backfillToolCall(callID string, enriched session.Item, execution *turn.ToolExecutionResult) {
	if rec == nil || rec.router == nil || strings.TrimSpace(callID) == "" || enriched.Type == "" {
		return
	}
	rec.router.unifiedExecPersistMu.Lock()
	defer rec.router.unifiedExecPersistMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	record, err := rec.router.threadRecord(rec.thread, true, true)
	if err != nil || record == nil {
		return
	}
	changed := false
	for i := range record.Items {
		item := &record.Items[i]
		itemCallID := strings.TrimSpace(item.CallID)
		if itemCallID == "" {
			itemCallID = firstNonEmpty(runtimeStringFromMap(item.Data, "call_id"), runtimeStringFromMap(item.Data, "callId"))
		}
		if itemCallID != callID {
			continue
		}
		if item.Type != enriched.Type && item.Type != "function_call" && item.Type != "custom_tool_call" && item.Type != "tool_search_call" && item.Type != "local_shell_call" {
			continue
		}
		if item.Data == nil {
			item.Data = map[string]any{}
		}
		for key, value := range enriched.Data {
			if key == "call_id" || key == "payload_kind" {
				continue
			}
			if existing, exists := item.Data[key]; exists && strings.TrimSpace(fmt.Sprint(existing)) != "" {
				continue
			}
			item.Data[key] = value
		}
		if item.Metadata == nil {
			item.Metadata = map[string]any{}
		}
		for key, value := range enriched.Metadata {
			if key == "turnId" || key == "startedAtMs" || key == "completedAtMs" || key == "durationMs" ||
				key == "responseId" || key == "response_id" || key == "model" || key == "providerId" ||
				key == "provider_id" || key == "callId" {
				continue
			}
			if _, exists := item.Metadata[key]; !exists {
				item.Metadata[key] = value
			}
		}
		if strings.TrimSpace(item.Name) == "" {
			item.Name = enriched.Name
		}
		if strings.TrimSpace(item.Text) == "" {
			item.Text = enriched.Text
		}
		changed = true
		break
	}
	if !changed {
		return
	}
	if err := rec.router.runtimeSaveThreadRecord(record); err != nil {
		slog.Warn("failed to backfill live tool call metadata", "thread_id", rec.thread, "turn_id", rec.turnID, "call_id", callID, "error", err)
	}
}
