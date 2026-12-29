package appserver

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	codexctx "codex_go/context"
	"codex_go/features"
	"codex_go/mcp"
	"codex_go/retainedctx"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/utils"
)

// guardianMaxRootMessageTokens mirrors
// `guardian::GUARDIAN_MAX_ROOT_MESSAGE_TOKENS`: the budget the host applies to
// original instruction and assistant evidence before retaining it.
const guardianMaxRootMessageTokens = 900

// retainedOmittedObjectiveKind mirrors `UserGoalUpdate::OMITTED_OBJECTIVE_KIND`:
// a harness-authored goal placeholder cannot prove that the original objective
// text was captured.
const retainedOmittedObjectiveKind = "user.goal.omitted"

// harnessMetadataKey is where a session item carries its persisted harness
// metadata (Rust's CodexHarnessMetadata sidecar of a response item).
const harnessMetadataKey = "harness_metadata"

// Rust parity: codex-history's retained context as the host owns it
// (history/src/lib.rs and retained_context.rs), consumed by the Guardian review
// prompt's retained user-instruction section (guardian-context's
// `retained_instructions.rs`).
//
// Rust records the evidence when the host accepts it and checkpoints the
// snapshot with every compaction. Go re-derives the same evidence from the
// durable history instead: the thread's newest checkpoint supplies everything
// that predates it, the thread's remaining accepted user messages follow in
// order, and re-recording an identical message is idempotent (Rust's id-based
// dedup). A restarted process therefore rebuilds the same evidence, and a
// compaction can never drop it from the reviewer's view.

// retainedContextForThread resolves one thread's retained evidence, or nil when
// the thread has none. The returned snapshot is a copy: a concurrent review
// renders it while later resolutions keep recording new messages.
func (r *RuntimeRouter) retainedContextForThread(threadID string) *retainedctx.RetainedContext {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	r.retainedContextsMu.Lock()
	defer r.retainedContextsMu.Unlock()
	context := r.retainedLiveContextLocked(threadID)
	if len(context.OrderedEntries()) == 0 {
		return nil
	}
	return context.Clone()
}

// reserveAssistantRetainedOrder mirrors Rust #47584: the source stream's order
// is reserved as soon as the assistant message starts, so a user reply accepted
// before completion cannot be ordered ahead of it.
func (r *RuntimeRouter) reserveAssistantRetainedOrder(threadID, messageID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	messageID = strings.TrimSpace(messageID)
	if threadID == "" || messageID == "" {
		return
	}
	r.retainedContextsMu.Lock()
	defer r.retainedContextsMu.Unlock()
	context := r.retainedLiveContextLocked(threadID)
	context.ReserveAssistantMessageOrder(messageID)
}

// retainedLiveContextLocked returns the thread's live retained evidence, seeded
// from its newest checkpoint and the sparse facts recorded after it. The caller
// must hold retainedContextsMu.
func (r *RuntimeRouter) retainedLiveContextLocked(threadID string) *retainedctx.RetainedContext {
	context := r.retainedContexts[threadID]
	created := false
	if context == nil {
		context = r.restoreRetainedContextCheckpoint(threadID)
		if r.retainedContexts == nil {
			r.retainedContexts = map[string]*retainedctx.RetainedContext{}
		}
		r.retainedContexts[threadID] = context
		created = true
	}
	// The thread's recorded messages are derived first, so their orders stay
	// ahead of a fact accepted later; re-recording an identical message is
	// idempotent (Rust's id-based dedup).
	r.recordRetainedUserMessages(context, threadID)
	if created {
		// Rust replays the sparse facts recorded after the newest checkpoint on
		// top of its snapshot, in acceptance order.
		for _, event := range r.retainedContextEvents(threadID) {
			context.Record(event)
		}
	}
	return context
}

// forgetThreadRetainedContext drops a thread's in-memory retained evidence when
// its runtime unloads. The next load rebuilds it from the durable checkpoint and
// the thread's history.
func (r *RuntimeRouter) forgetThreadRetainedContext(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.retainedContextsMu.Lock()
	delete(r.retainedContexts, threadID)
	r.retainedContextsMu.Unlock()
}

// checkpointRetainedContext reads the newest compaction checkpoint's retained
// snapshot and reports whether the rollout has a compaction checkpoint at all.
// A checkpoint without a retained snapshot still replaced the model window, so
// its earlier user instructions cannot be proven complete.
func (r *RuntimeRouter) checkpointRetainedContext(threadID string) (*retainedctx.RetainedContext, bool) {
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return nil, false
	}
	path := r.services.ThreadRouter.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return nil, false
	}
	return rollout.CompactedRetainedContext(lines), rollout.HasCompactionCheckpoint(lines)
}

// restoreRetainedContextCheckpoint mirrors Rust's
// `ContextManager::restore_retained_context`: restoring a saved thread must pass
// through the live bound/order repair, and an older compaction checkpoint without
// retained context leaves the user-instruction history incomplete.
func (r *RuntimeRouter) restoreRetainedContextCheckpoint(threadID string) *retainedctx.RetainedContext {
	checkpoint, hasCheckpoint := r.checkpointRetainedContext(threadID)
	context := (&retainedctx.RetainedContext{}).WithRetention(r.savedMessageRetention(threadID))
	if !hasCheckpoint {
		return context
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, true)
	var surviving []*retainedctx.HarnessMetadata
	var excerptForID func(string) (string, bool)
	if err == nil && record != nil {
		surviving = survivingRetainedMetadata(record.Items)
		excerptForID = r.guardianRootExcerptLookupWithRetention(record, context.RetainsOriginalUserMessages())
	}
	context.Restore(checkpoint, surviving)
	if excerptForID != nil {
		// Rust recovers bounded excerpts from the surviving source before the
		// legacy transcript is discarded; storage limits still apply.
		context.RecoverUserMessageExcerpts(excerptForID)
	}
	return context
}

// savedMessageRetention recovers the thread-owned recorder policy from its
// rollout, including a compaction checkpoint that outlived the settings
// snapshot (Rust MessageRetention::saved, #62828).
func (r *RuntimeRouter) savedMessageRetention(threadID string) *retainedctx.MessageRetention {
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), false, false)
	if err != nil || record == nil || r.services.ThreadRouter == nil {
		return nil
	}
	path := r.services.ThreadRouter.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return nil
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return nil
	}
	return rollout.SavedMessageRetention(threadID, lines)
}

func survivingRetainedMetadata(items []session.Item) []*retainedctx.HarnessMetadata {
	metadata := make([]*retainedctx.HarnessMetadata, 0, len(items))
	for index := range items {
		metadata = append(metadata, harnessMetadataFromSessionItem(&items[index]))
	}
	return metadata
}

// retainedContextEvents reads the sparse retained-context facts the thread's
// rollout carries (Rust RolloutItem::RetainedContext), in order.
func (r *RuntimeRouter) retainedContextEvents(threadID string) []retainedctx.RetainedContextEvent {
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return nil
	}
	path := r.services.ThreadRouter.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return nil
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return nil
	}
	return rollout.RetainedContextEvents(lines)
}

// recordRetainedContextEvent mirrors Rust's `Session::record_retained_context`
// (#44893): bound the host fact, record it into the thread's live retained
// evidence, and persist the sparse rollout line so a resumed thread replays it.
// The thread's already-accepted user messages are refreshed first, so the fact
// keeps the acceptance order Rust captured when the host accepted it.
func (r *RuntimeRouter) recordRetainedContextEvent(threadID string, event retainedctx.RetainedContextEvent) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	event.Bound()
	recorded := false
	r.retainedContextsMu.Lock()
	context := r.retainedContexts[threadID]
	created := false
	if context == nil {
		context = r.restoreRetainedContextCheckpoint(threadID)
		if r.retainedContexts == nil {
			r.retainedContexts = map[string]*retainedctx.RetainedContext{}
		}
		r.retainedContexts[threadID] = context
		created = true
	}
	r.recordRetainedUserMessages(context, threadID)
	if created {
		for _, replayed := range r.retainedContextEvents(threadID) {
			context.Record(replayed)
		}
	}
	if event.AcceptanceOrder == nil {
		order := context.ReserveOrder()
		event.AcceptanceOrder = &order
	}
	recorded = context.Record(event)
	r.retainedContextsMu.Unlock()
	if !recorded {
		return false
	}
	now := time.Now().UTC()
	_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendRetainedContext(event, now)
	})
	return true
}

// retainedVerifiedAnswerRecorder mirrors Rust's request_user_input handler: the
// answers the host accepted for a turn's call are recorded as retained evidence,
// keyed by the turn and the tool call so the reviewer can render them.
func (r *RuntimeRouter) retainedVerifiedAnswerRecorder(threadID string, turnID string) tool.VerifiedAnswerRecorder {
	return r.verifiedAnswerRecorderForTurn(threadID, turnID, nil)
}

// verifiedAnswerRecorderForTurn installs the retained verified-answer recorder
// only when Rust's guardian-approval feature is enabled: the handler records the
// evidence behind `if turn.config.features.enabled(Feature::GuardianApproval)`
// (request_user_input.rs).
func (r *RuntimeRouter) verifiedAnswerRecorderForTurn(threadID string, turnID string, settings map[string]bool) tool.VerifiedAnswerRecorder {
	if !features.Enabled(settings, "guardian_approval") {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func(callID string, questions []retainedctx.VerifiedQuestionAnswer) {
		if r == nil || threadID == "" || strings.TrimSpace(callID) == "" || len(questions) == 0 {
			return
		}
		r.recordRetainedContextEvent(threadID, retainedctx.RetainedContextEvent{
			Answer: retainedctx.VerifiedAnswer{
				TurnID:    turnID,
				CallID:    strings.TrimSpace(callID),
				Questions: questions,
			},
		})
	}
}

// recordRetainedUserMessages records every accepted user message and confirmed
// assistant delivery the thread's history still holds. Identical messages
// dedupe by id, so repeated calls only add what arrived since the last one.
func (r *RuntimeRouter) recordRetainedUserMessages(context *retainedctx.RetainedContext, threadID string) {
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return
	}
	retainInherited := !runtimeRecordIsSubagent(record)
	for index := range record.Items {
		item := &record.Items[index]
		metadata := harnessMetadataFromSessionItem(item)
		if metadata != nil && !metadata.InheritedUserMessage && metadata.UserInputOrder != nil {
			// Function calls share the acceptance counter but are not retained
			// messages. Observing their persisted positions keeps a reloaded
			// thread from minting a colliding order for later evidence.
			context.ObserveOrder(*metadata.UserInputOrder)
		}
		record, ok := retainedRecordForSessionItemWithContext(item, index, metadata, retainInherited, context)
		if !ok {
			continue
		}
		recordRetainedSessionItem(context, record, metadata)
	}
	for _, record := range deliveredAssistantRecordsFromHistory(record.Items, context) {
		if record.source.Inherited && !retainInherited {
			continue
		}
		context.RecordAssistantMessage(record.message, record.source)
		// Rust #60839: reuse the revision captured when the delivery was
		// recorded so live and replayed evidence share one version.
		if record.retainedSource != nil {
			context.RestoreSourceRevision(record.retainedSource)
		}
	}
}

// retainedSessionItemRecord is the retained record one history item produces.
type retainedSessionItemRecord struct {
	assistant bool
	message   retainedctx.RetainedUserMessage
}

// retainedRecordForSessionItem mirrors Rust's
// `ContextManager::record_retained_message`: the message family, the text bounded
// by the guardian budget, and the completeness the item's own evidence
// establishes. Compaction output is skipped, because a summary is a digest of the
// conversation rather than host-observed evidence.
func retainedRecordForSessionItem(item *session.Item, index int, metadata *retainedctx.HarnessMetadata, retainInherited bool) (retainedSessionItemRecord, bool) {
	return retainedRecordForSessionItemWithContext(item, index, metadata, retainInherited, nil)
}

func retainedRecordForSessionItemWithContext(item *session.Item, index int, metadata *retainedctx.HarnessMetadata, retainInherited bool, context *retainedctx.RetainedContext) (retainedSessionItemRecord, bool) {
	if item == nil || sessionItemIsCompactionOutput(item) {
		return retainedSessionItemRecord{}, false
	}
	if metadata != nil && metadata.InheritedUserMessage && !retainInherited {
		// Rust's ContextManager::retain_inherited_user_messages: a worker keeps the
		// root-authorization section instead of presenting the parent's adopted
		// instructions as its own evidence.
		return retainedSessionItemRecord{}, false
	}
	userMessage := sessionItemIsUserMessage(item)
	assistantMessage := sessionItemIsAssistantMessage(item)
	if !userMessage && !assistantMessage {
		return retainedSessionItemRecord{}, false
	}
	responseItem, hasResponseItem := sessionItemResponseItemFieldsFromItem(item)
	if userMessage && !assistantMessage && !sessionItemIsUserAuthorizationMessage(responseItem, hasResponseItem) {
		// Rust only retains a user message whose content classifications do not
		// show it to be a contextual fragment rather than genuine user input.
		return retainedSessionItemRecord{}, false
	}
	text := strings.TrimSpace(firstNonEmpty(item.Text, stringValueFromMap(item.Data, "text")))
	if hasResponseItem {
		// Rust joins the message's text content entries; a raw-only item (an
		// explicit goal instruction, for one) carries its text here rather than
		// in the item preview.
		parts := make([]string, 0, len(responseItem.ContentTexts))
		for index, contentType := range responseItem.ContentTypes {
			if contentType == "input_text" || contentType == "output_text" {
				parts = append(parts, responseItem.ContentTexts[index])
			}
		}
		if len(parts) > 0 {
			text = strings.TrimSpace(strings.Join(parts, "\n"))
		}
	}
	if text == "" {
		return retainedSessionItemRecord{}, false
	}
	message := retainedctx.RetainedUserMessage{}
	if metadata != nil && metadata.RetainedSource != nil {
		// A recorded item keeps the identity and turn its source captured, so a
		// replay cannot mint a different version of the same evidence.
		message.TurnID = strings.TrimSpace(metadata.RetainedSource.ID.TurnID)
		if messageID := strings.TrimSpace(metadata.RetainedSource.ID.MessageID); messageID != "" {
			message.MessageID = &messageID
		}
	} else {
		message.TurnID = runtimeSessionItemTurnID(item, index)
		if id := strings.TrimSpace(item.ID); id != "" {
			message.MessageID = &id
		}
	}
	if assistantMessage {
		if context != nil && context.RetainsOriginalAssistantMessages() {
			// Rust #62828: an Elastic entry limit admits the whole assistant
			// message; the recorder applies the configured byte limit.
			message.Text = text
			message.Complete = true
		} else {
			// Rust records retained evidence through `guardian_truncate_text`, so the
			// omission marker and both retained ends must match the root projection.
			message.Text, _ = codexctx.GuardianTruncateText(text, guardianMaxRootMessageTokens)
			message.Complete = len(text) <= utils.ApproxBytesForTokens(guardianMaxRootMessageTokens)
		}
	} else {
		if context != nil && context.RetainsOriginalUserMessages() {
			// Rust #62829: an Elastic entry limit admits the whole instruction;
			// the recorder applies the configured byte limit.
			message.Text = text
			message.Complete = retainedInstructionComplete(responseItem, hasResponseItem)
		} else {
			// Rust bounds every retained original, and an instruction is only complete
			// when the harness classified each content entry as genuine user content.
			message.Text, _ = codexctx.GuardianTruncateText(text, guardianMaxRootMessageTokens)
			message.Complete = retainedInstructionComplete(responseItem, hasResponseItem) &&
				len(text) <= utils.ApproxBytesForTokens(guardianMaxRootMessageTokens)
		}
		// Rust's `UserInputOrigin::from_message`: only a user message whose
		// classifications are exactly the heartbeat kind coalesces as one.
		role := strings.TrimSpace(item.Role)
		if hasResponseItem && responseItem.Role != "" {
			role = responseItem.Role
		}
		message.Origin = retainedctx.UserInputOriginFromMessage(role, responseItem.ContentKinds)
	}
	if hasResponseItem {
		message.Phase = responseItem.Phase
	}
	if metadata != nil && metadata.RetainedSource != nil && !metadata.RetainedSource.Complete {
		// Rust narrows a record's completeness with the captured source.
		message.Complete = false
	}
	return retainedSessionItemRecord{assistant: assistantMessage, message: message}, true
}

// recordRetainedSessionItem records one item's retained evidence, using the
// source its harness metadata carries, restoring a recorded revision so the
// delivery proof survives a replay (Rust's `replay_annotated_item`). The
// returned order is the accepted position the entry now holds, when it has one.
func recordRetainedSessionItem(context *retainedctx.RetainedContext, record retainedSessionItemRecord, metadata *retainedctx.HarnessMetadata) (*retainedctx.RetainedSource, uint64, bool) {
	if context == nil {
		return nil, 0, false
	}
	source := retainedctx.RetainedInputSourceFromMetadata(metadata)
	if record.assistant && !source.Inherited && source.Order == nil {
		// Rust reserves an assistant message's order once and persists it with
		// the item; a re-derivation reuses the recorded order instead of
		// advancing the thread's counter again.
		order, recorded := context.AssistantMessageOrder(record.message.MessageID)
		if !recorded {
			if pending, ok := context.TakePendingAssistantMessageOrder(retainedMessageID(record.message.MessageID)); ok {
				// Rust #47584: reuse the order reserved when the source stream
				// started instead of assigning a later completion order.
				order = pending
			} else {
				order = context.ReserveOrder()
			}
		}
		source = retainedctx.LocalInputSource(&order)
	}
	var captured *retainedctx.RetainedSource
	if record.assistant {
		captured = context.RecordAssistantMessage(record.message, source)
	} else {
		captured = context.RecordUserMessage(record.message, source)
	}
	if captured != nil && metadata != nil && metadata.RetainedSource != nil &&
		captured.ID == metadata.RetainedSource.ID && captured.Complete == metadata.RetainedSource.Complete {
		context.RestoreSourceRevision(metadata.RetainedSource)
	}
	if captured == nil {
		return nil, 0, false
	}
	if source.Inherited {
		return captured, 0, false
	}
	var order uint64
	var ok bool
	if record.assistant {
		order, ok = context.AssistantMessageOrder(record.message.MessageID)
	} else {
		order, ok = context.UserMessageOrder(record.message.MessageID)
	}
	return captured, order, ok
}

func retainedMessageID(messageID *string) string {
	if messageID == nil {
		return ""
	}
	return strings.TrimSpace(*messageID)
}

// sessionItemIsCompactionOutput reports whether the history item is a compaction
// summary. Rust marks it with `CodexHarnessMetadata::compaction_output`; the
// session item carries the same fact as its compacted-history kind.
func sessionItemIsCompactionOutput(item *session.Item) bool {
	if item == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(stringValueFromMap(item.Metadata, "kind")), "compaction_summary") {
		return true
	}
	if flag, ok := item.Metadata["compaction_output"].(bool); ok && flag {
		return true
	}
	if flag, ok := item.Data["compaction_output"].(bool); ok && flag {
		return true
	}
	if metadata := harnessMetadataFromSessionItem(item); metadata != nil && metadata.CompactionOutput {
		return true
	}
	if raw := harnessMetadataRawFromItem(item); len(raw) > 0 {
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil {
			if flag, ok := object["compaction_output"].(bool); ok && flag {
				return true
			}
		}
	}
	return false
}

// harnessMetadataRawFromItem returns the item's persisted harness metadata JSON,
// whichever form the session carried it in.
func harnessMetadataRawFromItem(item *session.Item) json.RawMessage {
	if item == nil || item.Data == nil {
		return nil
	}
	switch value := item.Data[harnessMetadataKey].(type) {
	case json.RawMessage:
		return value
	case string:
		if strings.TrimSpace(value) == "" {
			return nil
		}
		return json.RawMessage(value)
	case map[string]any:
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil
		}
		return encoded
	default:
		return nil
	}
}

// harnessMetadataFromSessionItem parses the item's persisted harness metadata
// into the retained model's view of Rust's CodexHarnessMetadata.
func harnessMetadataFromSessionItem(item *session.Item) *retainedctx.HarnessMetadata {
	raw := harnessMetadataRawFromItem(item)
	if len(raw) == 0 {
		return nil
	}
	var metadata retainedctx.HarnessMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil
	}
	return &metadata
}

// annotateSessionItemHarnessMetadata merges the captured source and acceptance
// order into the item's harness metadata, preserving whatever else the item
// already carried (Rust writes both when the item is recorded).
func annotateSessionItemHarnessMetadata(item *session.Item, source *retainedctx.RetainedSource, order uint64, hasOrder bool) {
	if item == nil || source == nil {
		return
	}
	merged := map[string]any{}
	if raw := harnessMetadataRawFromItem(item); len(raw) > 0 {
		_ = json.Unmarshal(raw, &merged)
	}
	encodedSource, err := json.Marshal(source)
	if err != nil {
		return
	}
	merged["retained_source"] = json.RawMessage(encodedSource)
	if hasOrder {
		merged["user_input_order"] = order
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data[harnessMetadataKey] = json.RawMessage(encoded)
}

// annotateRetainedHarnessMetadata records the retained evidence of the items
// about to be appended and writes the host-observed source and acceptance order
// into their harness metadata, mirroring Rust's
// `ContextManager::record_annotated_items`. A resumed thread then restores the
// same delivery proof and order instead of minting a new revision.
func (r *RuntimeRouter) annotateRetainedHarnessMetadata(threadID session.ThreadID, items []session.Item) {
	if r == nil || len(items) == 0 {
		return
	}
	threadKey := strings.TrimSpace(string(threadID))
	if threadKey == "" || !retainedBatchNeedsProcessing(items) {
		return
	}
	r.retainedContextsMu.Lock()
	defer r.retainedContextsMu.Unlock()
	context := r.retainedLiveContextLocked(threadKey)
	// Rust gives assistant messages and calls a position before recording the
	// batch. The order then travels with the call, so a delayed output can retain
	// its assistant text at the call's position instead of the completion order.
	annotateMissingRetainedInputOrders(context, items)
	historyLength := len(r.retainedCallLookupHistory(threadID))
	delivered := r.deliveredAssistantRecords(threadID, items, context)
	retainInherited := !r.turnThreadIsSubagent(threadKey)
	for _, record := range delivered {
		if record.source.Inherited && !retainInherited {
			continue
		}
		captured := context.RecordAssistantMessage(record.message, record.source)
		offset := record.itemIndex - historyLength
		if !record.message.Complete {
			if _, elastic := context.ElasticAssistantRecordBytes(); elastic && offset >= 0 && offset < len(items) {
				// Rust #62828: an oversized delivery exceeds the record limit, so
				// only the incomplete marker survives on the tool output.
				markDeliveredAssistantIncomplete(&items[offset])
			}
		}
		// Rust #60839: persist the captured revision next to the tool output so
		// a replay can reuse it; older readers keep the text and order.
		if captured == nil {
			continue
		}
		if offset >= 0 && offset < len(items) {
			annotateSessionItemHarnessMetadata(&items[offset], captured, 0, false)
		}
	}
	// Rust records a delivery's sender snapshot before its retained message
	// (ContextManager::record_annotated_items -> record_sender_user_messages).
	for index := range items {
		metadata := harnessMetadataFromSessionItem(&items[index])
		if metadata != nil && metadata.SenderUserMessages != nil {
			context.RecordSenderUserMessages(metadata)
		}
	}
	if !retainedHarnessCandidates(items) {
		return
	}
	for index := range items {
		item := &items[index]
		metadata := harnessMetadataFromSessionItem(item)
		if metadata != nil && metadata.RetainedSource != nil {
			// The item already carries its recorded version.
			continue
		}
		record, ok := retainedRecordForSessionItemWithContext(item, index, metadata, retainInherited, context)
		if !ok {
			continue
		}
		captured, order, hasOrder := recordRetainedSessionItem(context, record, metadata)
		annotateSessionItemHarnessMetadata(item, captured, order, hasOrder)
	}
}

// deliveredAssistantEvidence is one messaging tool result's confirmed assistant
// text, paired with the source of the call it belongs to.
type deliveredAssistantEvidence struct {
	message retainedctx.RetainedUserMessage
	source  retainedctx.RetainedInputSource
	// retainedSource is the host-captured revision persisted with the tool
	// output so a replay restores it instead of minting a new one (Rust #60839).
	retainedSource *retainedctx.RetainedSource
	// itemIndex locates the tool output inside the history slice that produced
	// this evidence, so the append path can annotate the item it is writing.
	itemIndex int
}

// deliveredAssistantRecords mirrors the delivered-assistant arm of Rust's
// `ContextManager::record_retained_message`: the host captured the bounded text
// before post-tool hooks, so it is retained at the *call's* position rather than
// the later completion position. Rust looks the call up in the live history, and
// Go does the same through the thread record because a call and its output are
// usually appended separately.
func (r *RuntimeRouter) deliveredAssistantRecords(threadID session.ThreadID, items []session.Item, context *retainedctx.RetainedContext) []deliveredAssistantEvidence {
	if r == nil || len(items) == 0 {
		return nil
	}
	history := r.retainedCallLookupHistory(threadID)
	return deliveredAssistantRecordsFromHistory(append(history, items...), context)
}

// deliveredAssistantRecordsFromHistory resolves each confirmed output against
// the call that precedes it in the same recorded history. Rebuilding this during
// a context reload preserves the evidence across resume instead of depending on
// the live append path having observed the output.
func deliveredAssistantRecordsFromHistory(items []session.Item, context *retainedctx.RetainedContext) []deliveredAssistantEvidence {
	var records []deliveredAssistantEvidence
	for index := range items {
		item := &items[index]
		metadata := harnessMetadataFromSessionItem(item)
		if metadata == nil {
			continue
		}
		text, incomplete, confirmed := metadata.ConfirmedDelivery()
		if !confirmed {
			continue
		}
		if !sessionItemIsFunctionCallOutput(item) {
			continue
		}
		callID := strings.TrimSpace(item.CallID)
		if callID == "" {
			continue
		}
		call, ok := findFunctionCallSessionItem(items[:index], callID)
		if !ok {
			// Rust's `?`: an output whose call is gone retains nothing.
			continue
		}
		message := retainedctx.RetainedUserMessage{
			Origin:   retainedctx.UserInputOriginUser,
			Text:     text,
			Complete: !incomplete,
			TurnID:   runtimeSessionItemTurnID(call, 0),
		}
		if id := strings.TrimSpace(call.ID); id != "" {
			message.MessageID = &id
		}
		if message.Complete && context != nil {
			if limit, ok := context.ElasticAssistantRecordBytes(); ok && retainedctx.RecordBytes(message) > limit {
				// Rust #62828: an oversized confirmed delivery keeps only an
				// incomplete marker instead of partial text.
				message.Text = ""
				message.Complete = false
			}
		}
		records = append(records, deliveredAssistantEvidence{
			message:        message,
			source:         retainedctx.RetainedInputSourceFromMetadata(harnessMetadataFromSessionItem(call)),
			retainedSource: metadata.RetainedSource,
			itemIndex:      index,
		})
	}
	return records
}

// sessionItemIsFunctionCallOutput recognizes both the persisted turn-runtime
// form and the response-item form used by rollout reconstruction.
func sessionItemIsFunctionCallOutput(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call_output", "tool_output":
		return true
	default:
		return false
	}
}

// retainedCallLookupHistory returns the thread's stored items so a retained
// output can find its recorded call.
func (r *RuntimeRouter) retainedCallLookupHistory(threadID session.ThreadID) []session.Item {
	if r == nil {
		return nil
	}
	record, err := r.threadRecord(threadID, true, true)
	if err != nil || record == nil {
		return nil
	}
	return record.Items
}

// findFunctionCallSessionItem returns the recorded call an output belongs to.
func findFunctionCallSessionItem(items []session.Item, callID string) (*session.Item, bool) {
	for index := len(items) - 1; index >= 0; index-- {
		item := &items[index]
		if strings.EqualFold(strings.TrimSpace(item.Type), "function_call") && strings.TrimSpace(item.CallID) == callID {
			return item, true
		}
	}
	return nil, false
}

// retainedHarnessCandidates reports whether the batch holds a message the
// retained harness records directly, as opposed to only sender or delivered
// evidence.
func retainedHarnessCandidates(items []session.Item) bool {
	for index := range items {
		item := &items[index]
		if sessionItemIsCompactionOutput(item) {
			continue
		}
		if sessionItemIsUserMessage(item) || sessionItemIsAssistantMessage(item) {
			return true
		}
	}
	return false
}

// retainedBatchNeedsProcessing reports whether appending the batch can change
// retained evidence or the shared input-order counter.
func retainedBatchNeedsProcessing(items []session.Item) bool {
	for index := range items {
		item := &items[index]
		if sessionItemIsCompactionOutput(item) {
			continue
		}
		if sessionItemIsUserMessage(item) || sessionItemIsAssistantMessage(item) {
			return true
		}
		metadata := harnessMetadataFromSessionItem(item)
		if metadata != nil && (metadata.SenderUserMessages != nil || metadata.DeliveredAssistantMessage != nil) {
			return true
		}
		if metadata != nil && (metadata.InheritedUserMessage || metadata.UserInputOrder != nil) {
			continue
		}
		if sessionItemNeedsRetainedInputOrder(item) {
			return true
		}
	}
	return false
}

// annotateMissingRetainedInputOrders gives assistant output, calls and genuine
// user authorization messages the same per-thread order sequence Rust reserves
// before recording a batch. Entries whose source position came from a parent
// keep no local order.
func annotateMissingRetainedInputOrders(context *retainedctx.RetainedContext, items []session.Item) {
	if context == nil {
		return
	}
	for index := range items {
		item := &items[index]
		if sessionItemIsCompactionOutput(item) || !sessionItemNeedsRetainedInputOrder(item) {
			continue
		}
		metadata := harnessMetadataFromSessionItem(item)
		if metadata != nil && (metadata.InheritedUserMessage || metadata.UserInputOrder != nil) {
			continue
		}
		order, hasOrder := reservedRetainedInputOrder(context, item)
		if !hasOrder {
			order = context.ReserveOrder()
		}
		mergeSessionItemHarnessMetadata(item, map[string]any{"user_input_order": order})
	}
}

// reservedRetainedInputOrder reuses an assistant source's existing position.
// Rust reserves that position when the response item starts streaming, so a
// reply accepted before completion cannot overtake the assistant message.
func reservedRetainedInputOrder(context *retainedctx.RetainedContext, item *session.Item) (uint64, bool) {
	if context == nil || item == nil || !sessionItemIsAssistantMessage(item) {
		return 0, false
	}
	messageID := strings.TrimSpace(item.ID)
	if messageID == "" {
		return 0, false
	}
	if order, ok := context.AssistantMessageOrder(&messageID); ok {
		return order, true
	}
	return context.TakePendingAssistantMessageOrder(messageID)
}

func sessionItemNeedsRetainedInputOrder(item *session.Item) bool {
	if item == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(item.Type), "function_call") {
		return true
	}
	if sessionItemIsAssistantMessage(item) {
		return true
	}
	if !sessionItemIsUserMessage(item) {
		return false
	}
	responseItem, ok := sessionItemResponseItemFieldsFromItem(item)
	return sessionItemIsUserAuthorizationMessage(responseItem, ok)
}

// retainedSenderCandidates reports whether the batch carries a recorded sender
// delivery, so appending one records it even though it is not a message.
func retainedSenderCandidates(items []session.Item) bool {
	for index := range items {
		metadata := harnessMetadataFromSessionItem(&items[index])
		if metadata != nil && metadata.SenderUserMessages != nil {
			return true
		}
	}
	return false
}

// senderContextMessageLimit is Rust's `.take(3)`: at most three recent user
// messages travel with one delivery.
const senderContextMessageLimit = 3

// senderContextDeliveryRecognized mirrors the namespace/name tuple Rust's
// `capture_sender_user_messages` accepts: the Desktop and TUI delegation tool,
// the Desktop `create_thread` delivery (Rust #54590), and the cloud-thread
// producer's compact delivery (#49951).
func senderContextDeliveryRecognized(namespace string, name string) bool {
	switch strings.TrimSpace(namespace) {
	case "codex_app":
		name = strings.TrimSpace(name)
		return name == "send_message_to_thread" || name == "create_thread"
	case "codex_tui":
		return strings.TrimSpace(name) == "send_message_to_thread"
	case "cloud_threads":
		return strings.TrimSpace(name) == "send_message"
	default:
		return false
	}
}

// captureSenderDeliveries attaches the host-observed sender snapshot to each
// standalone delegation output in the batch, mirroring Rust's
// `LocalAgentRuntime::capture_sender_user_messages` at turn-input admission.
func (r *RuntimeRouter) captureSenderDeliveries(threadID string, items []session.Item) {
	if r == nil || len(items) == 0 {
		return
	}
	receiverThreadID := strings.TrimSpace(threadID)
	if receiverThreadID == "" {
		return
	}
	receiverTurnID := ""
	if active := r.threads.ActiveTurn(receiverThreadID); active != nil {
		receiverTurnID = strings.TrimSpace(active.TurnID)
	}
	for index := range items {
		snapshot, ok := r.captureSenderUserMessages(&items[index], receiverThreadID, receiverTurnID)
		if !ok {
			continue
		}
		mergeSessionItemHarnessMetadata(&items[index], map[string]any{"sender_user_messages": snapshot})
	}
}

// captureSenderUserMessages mirrors Rust's
// `LocalAgentRuntime::capture_sender_user_messages`: a recognized delivery
// always gets its own snapshot, even when the output carries no usable
// provenance. Only genuine delegations from a trusted namespace qualify.
func (r *RuntimeRouter) captureSenderUserMessages(item *session.Item, receiverThreadID string, receiverTurnID string) (*retainedctx.SenderUserMessages, bool) {
	if r == nil || item == nil {
		return nil, false
	}
	if !strings.EqualFold(strings.TrimSpace(item.Type), "function_call_output") {
		return nil, false
	}
	// Rust destructures `call_id: None`, so a paired tool result never captures.
	if strings.TrimSpace(item.CallID) != "" {
		return nil, false
	}
	deliveryID := strings.TrimSpace(item.ID)
	if deliveryID == "" {
		return nil, false
	}
	if !senderContextDeliveryRecognized(item.Namespace, item.Name) {
		return nil, false
	}
	output := firstNonEmpty(item.Text, stringValueFromMap(item.Data, "output"))
	sourceThreadID := ""
	if source, ok := senderDelegationSource(output); ok {
		if source = strings.TrimSpace(source); source != "" && source != receiverThreadID {
			sourceThreadID = source
		}
	}
	fragment := state.GuardianSenderMessages{Source: sourceThreadID, Delivery: deliveryID}
	if sourceThreadID != "" {
		context, fromStorage := r.senderContextEvidence(sourceThreadID)
		fragment.FromStorage = fromStorage
		fragment.Messages = senderContextExchanges(context)
	}
	snapshot := &retainedctx.SenderUserMessages{
		ReceiverTurnID:    receiverTurnID,
		ReceiverMessageID: deliveryID,
		Text:              r.senderEvidenceText(receiverThreadID, fragment),
	}
	snapshot.Bound()
	return snapshot, true
}

// senderEvidenceText renders one sender snapshot at delivery (Rust #62829):
// an Elastic sync budget decides how many exchanges fit, while the fixed window
// keeps the 3,600-byte cap and becomes a host omission notice beyond it.
func (r *RuntimeRouter) senderEvidenceText(receiverThreadID string, fragment state.GuardianSenderMessages) string {
	if r != nil && r.services.Config != nil {
		if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(receiverThreadID)), false, false); err == nil && record != nil {
			if cfg, cfgErr := r.configForThreadRecord(record, threadRecordConfigOverrides(record)); cfgErr == nil && cfg != nil {
				if budget, budgetErr := cfg.GuardianSyncElasticBudget(); budgetErr == nil && budget != nil {
					return fragment.RenderElastic(budget)
				}
			}
		}
	}
	text := fragment.Render()
	if len(text) > state.GuardianSenderMessagesFixedContextBytes {
		return retainedctx.SenderContextExceedsBudgetNotice
	}
	return text
}

// senderContextEvidence resolves one delivery's sender evidence the way Rust's
// `capture_sender_user_messages` does after #51734: a sender whose runtime this
// host already loaded supplies its live retained context, while an unloaded
// sender is read through the persisted thread store without being resumed, and
// the evidence is labelled so the reviewer knows newer unpersisted messages may
// be missing. Rust adopts a stored session only when its source is not internal
// (`meta.source.is_internal()`), so an internal host session can never lend a
// delegation its instructions.
func (r *RuntimeRouter) senderContextEvidence(sourceThreadID string) (*retainedctx.RetainedContext, bool) {
	if r == nil || strings.TrimSpace(sourceThreadID) == "" {
		return nil, false
	}
	if r.threads.HasLiveThread(session.ThreadID(sourceThreadID)) {
		return r.retainedContextForThread(sourceThreadID), false
	}
	record, err := r.threadRecord(session.ThreadID(sourceThreadID), true, false)
	if err != nil || record == nil || senderSessionSourceIsInternal(record) {
		return nil, false
	}
	return r.retainedContextForThread(sourceThreadID), true
}

// internalGuardianSessionSource is the guardian peer of
// `internalMemorySessionSource` (memory_startup.go): Rust's
// `InternalSessionSource::{MemoryConsolidation, Guardian}` are the two session
// sources `SessionSource::is_internal` reports, and Go persists them in the
// same `internal_<name>` Display form.
const internalGuardianSessionSource = "internal_guardian"

// senderSessionSourceIsInternal mirrors Rust's `SessionSource::is_internal`
// (`protocol/src/protocol.rs:3016`): only the host's internal sessions are
// ineligible as sender evidence. A sub-agent thread is still an eligible
// sender, so the check is exact rather than a prefix test.
func senderSessionSourceIsInternal(record *session.Record) bool {
	if record == nil {
		return false
	}
	source := strings.ToLower(strings.TrimSpace(record.Metadata.Source))
	source = strings.NewReplacer("-", "_", ":", "_", "/", "_").Replace(source)
	return source == internalMemorySessionSource || source == internalGuardianSessionSource
}

// senderDelegationSource extracts the source thread id from a
// `<codex_delegation>` envelope. Rust's sender capture accepts both the compact
// XML a cloud producer serializes and the indented form Desktop and the TUI
// write, so a recognized delivery keeps its provenance either way (#49951).
func senderDelegationSource(text string) (string, bool) {
	inner, ok := strings.CutPrefix(text, "<codex_delegation>")
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, "</codex_delegation>")
	if !ok {
		return "", false
	}
	inner, ok = strings.CutPrefix(strings.TrimSpace(inner), "<source_thread_id>")
	if !ok {
		return "", false
	}
	source, rest, ok := strings.Cut(inner, "</source_thread_id>")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	// Cloud deliveries also carry an optional Dot orbit attribution between the
	// source thread and input. It identifies transport provenance; sender
	// authority still comes only from the source thread (Rust #58946).
	if orbitRemainder, found := strings.CutPrefix(rest, "<source_orbit_id>"); found {
		orbitID, afterOrbit, closed := strings.Cut(orbitRemainder, "</source_orbit_id>")
		if !closed || strings.Contains(orbitID, "<") {
			return "", false
		}
		rest = strings.TrimSpace(afterOrbit)
	}
	rest, ok = strings.CutPrefix(rest, "<input>")
	if !ok {
		return "", false
	}
	if _, ok := strings.CutSuffix(rest, "</input>"); !ok {
		return "", false
	}
	return source, true
}

// senderContextExchanges mirrors Rust's sender lookup: up to three recent local
// user messages in acceptance order, each paired with the assistant message
// recorded immediately before it.
func senderContextExchanges(context *retainedctx.RetainedContext) []state.GuardianSenderExchange {
	if context == nil {
		return nil
	}
	var exchanges []state.GuardianSenderExchange
	var assistant *retainedctx.RetainedUserMessage
	for _, entry := range context.OrderedEntries() {
		if entry.Order.Inherited {
			continue
		}
		switch {
		case entry.Entry.UserMessage != nil:
			message := entry.Entry.UserMessage
			var user *string
			if message.Complete {
				text := message.Text
				user = &text
			}
			exchanges = append(exchanges, state.GuardianSenderExchange{
				User:      user,
				Assistant: retainedAssistantContext(assistant),
			})
			assistant = nil
		case entry.Entry.AssistantMessage != nil:
			assistant = entry.Entry.AssistantMessage
		}
	}
	// Rust #62829 leaves the exchange count to the renderer: the fixed window
	// takes the newest three, while an Elastic snapshot fits what its budget
	// admits.
	return exchanges
}

// retainedAssistantContext renders the recorded assistant adjacency: complete
// text is untrusted context, and an incomplete message is the host notice that
// some original conversational context is unavailable.
func retainedAssistantContext(message *retainedctx.RetainedUserMessage) *state.RootMessage {
	if message == nil {
		return nil
	}
	if message.Complete {
		return &state.RootMessage{Kind: state.RootMessageAssistant, Text: message.Text}
	}
	return &state.RootMessage{Kind: state.RootMessageIncompleteAssistantContext}
}

// mergeSessionItemHarnessMetadata merges fields into the item's harness
// metadata, preserving whatever else the item already carried.
func mergeSessionItemHarnessMetadata(item *session.Item, fields map[string]any) {
	if item == nil || len(fields) == 0 {
		return
	}
	merged := map[string]any{}
	if raw := harnessMetadataRawFromItem(item); len(raw) > 0 {
		_ = json.Unmarshal(raw, &merged)
	}
	for key, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			continue
		}
		merged[key] = json.RawMessage(encoded)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data[harnessMetadataKey] = json.RawMessage(encoded)
}

// markDeliveredAssistantIncomplete mirrors Rust's history record path
// (#62828): an oversized confirmed delivery is replaced by an incomplete marker
// so later replays do not treat partial text as complete evidence.
func markDeliveredAssistantIncomplete(item *session.Item) {
	if item == nil {
		return
	}
	merged := map[string]any{}
	if raw := harnessMetadataRawFromItem(item); len(raw) > 0 {
		_ = json.Unmarshal(raw, &merged)
	}
	delete(merged, "delivered_assistant_message")
	merged["delivered_assistant_message_incomplete"] = true
	encoded, err := json.Marshal(merged)
	if err != nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data[harnessMetadataKey] = json.RawMessage(encoded)
}

// sessionItemResponseItemFields is the retained model's view of the response item
// a session item persisted: the harness-owned content classifications Rust reads
// from `internal_chat_message_metadata_passthrough`.
type sessionItemResponseItemFields struct {
	Role         string
	ContentTypes []string
	ContentKinds []string
	// ContentTexts holds each content entry's text, empty for a non-text entry.
	ContentTexts []string
	// Phase is the assistant message phase Rust persists with the record.
	Phase *string
}

// sessionItemResponseItemFields parses the item's persisted response item. ok is
// false for a legacy item without one, which Rust treats conservatively.
func sessionItemResponseItemFieldsFromItem(item *session.Item) (sessionItemResponseItemFields, bool) {
	if item == nil || len(item.Raw) == 0 {
		return sessionItemResponseItemFields{}, false
	}
	var payload struct {
		Role    string  `json:"role"`
		Phase   *string `json:"phase"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Metadata struct {
			Kinds []string `json:"content_item_kinds"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if err := json.Unmarshal(item.Raw, &payload); err != nil {
		return sessionItemResponseItemFields{}, false
	}
	fields := sessionItemResponseItemFields{
		Role:         strings.TrimSpace(payload.Role),
		ContentTypes: make([]string, 0, len(payload.Content)),
		ContentTexts: make([]string, 0, len(payload.Content)),
		ContentKinds: payload.Metadata.Kinds,
		Phase:        payload.Phase,
	}
	if fields.Phase != nil {
		phase := strings.TrimSpace(*fields.Phase)
		fields.Phase = &phase
	}
	for _, content := range payload.Content {
		fields.ContentTypes = append(fields.ContentTypes, strings.TrimSpace(content.Type))
		fields.ContentTexts = append(fields.ContentTexts, content.Text)
	}
	return fields, true
}

// sessionItemIsUserAuthorizationMessage mirrors Rust's
// `is_user_authorization_message`: unknown, incomplete and legacy classifications
// stay conservative, and a message whose classifications show contextual or media
// content is not authorization evidence.
func sessionItemIsUserAuthorizationMessage(fields sessionItemResponseItemFields, ok bool) bool {
	if !ok {
		// A legacy item carries no classification to doubt.
		return true
	}
	kinds := fields.ContentKinds
	if len(kinds) == 0 || len(kinds) != len(fields.ContentTypes) {
		return true
	}
	for _, kind := range kinds {
		switch kind {
		case "", "unknown", "images.preparation_error", "images.unsupported", "audio.unsupported":
			return true
		}
		if strings.HasPrefix(kind, "user.") {
			return true
		}
	}
	return false
}

// retainedInstructionComplete mirrors Rust's completeness proof for an original
// instruction: every content entry must carry a classification and all of them
// must be genuine user content, and every entry must be text.
func retainedInstructionComplete(fields sessionItemResponseItemFields, ok bool) bool {
	if !ok {
		return false
	}
	kinds := fields.ContentKinds
	if len(kinds) == 0 || len(kinds) != len(fields.ContentTypes) {
		return false
	}
	for _, kind := range kinds {
		if !strings.HasPrefix(kind, "user.") || kind == retainedOmittedObjectiveKind {
			return false
		}
	}
	for _, contentType := range fields.ContentTypes {
		if contentType != "input_text" && contentType != "output_text" {
			return false
		}
	}
	return true
}

// markInheritedUserMessages mirrors Rust spawn.rs's forked-item provenance for a
// MultiAgent V2 spawn: every copied conversational message is marked as inherited
// so a resume cannot recapture the parent's authorization as the child's own, a
// copied item drops the parent's sender evidence, and an item whose position
// belongs to the parent's counter loses the parent's acceptance order.
func markInheritedUserMessages(items []session.Item) {
	for index := range items {
		item := &items[index]
		userMessage := sessionItemIsUserMessage(item)
		// Rust's enabled fork-prefix mode marks every copied item, and
		// guardian-context/src/transcript.rs::is_inherited_manual_approval
		// (#52535) needs the provenance on an inherited developer manual
		// approval so a copied approval is not recaptured as the child's own
		// trusted evidence. Only the approval message is marked here: the marker
		// also removes an item from the child's retained Guardian context, and
		// inherited developer commentary is not approval evidence.
		inheritedManualApproval := sessionItemIsManualApprovalMessage(item)
		metadata := harnessMetadataFromSessionItem(item)
		// Rust #61344 keeps explicitly retained items and marks them inherited,
		// including retained tool exchanges.
		markInherited := userMessage || sessionItemIsAssistantMessage(item) || inheritedManualApproval || sessionItemIsAlwaysRetained(item)
		dropParentOrder := !userMessage || (metadata != nil && metadata.SenderUserMessages != nil)
		if !markInherited && !(dropParentOrder && metadata != nil && metadata.UserInputOrder != nil) {
			continue
		}
		merged := map[string]any{}
		if raw := harnessMetadataRawFromItem(item); len(raw) > 0 {
			_ = json.Unmarshal(raw, &merged)
		}
		if markInherited {
			merged["inherited_user_message"] = true
		}
		// Assistant and tool positions belong to the parent's counter, not the child's.
		if dropParentOrder {
			delete(merged, "user_input_order")
		}
		delete(merged, "sender_user_messages")
		encoded, err := json.Marshal(merged)
		if err != nil {
			continue
		}
		if item.Data == nil {
			item.Data = map[string]any{}
		}
		item.Data[harnessMetadataKey] = json.RawMessage(encoded)
	}
}

// restoreMcpResourceOriginCheckpoint replays the thread's rollout into its
// thread-owned MCP resource-origin store, mirroring Rust #39192/#70172's
// Session cold-resume loop. It walks every rollout line in order:
//   - compacted: restore mcp_resource_origins when present (null/absent leaves
//     the current store untouched, matching Option<McpResourceOriginCheckpoint>)
//   - event_msg: observe task_started/turn_started, completed McpToolCall items,
//     legacy successful mcp_tool_call_end events, and thread_rolled_back
//
// Re-running replay is idempotent on the service (compaction restores replace
// state and insert dedupes by call id + URI), and the router records the last
// replayed rollout path/line count to avoid duplicate work unless history
// changed or the service/thread was reset.
func (r *RuntimeRouter) restoreMcpResourceOriginCheckpoint(threadID string) {
	r.replayMcpResourceOrigins(threadID, false)
}

// resetAndReplayMcpResourceOrigins clears a thread's origins and replays its
// retained rollout (used after revert / rollback so removed turns cannot leak).
func (r *RuntimeRouter) resetAndReplayMcpResourceOrigins(threadID string) {
	r.replayMcpResourceOrigins(threadID, true)
}

func (r *RuntimeRouter) replayMcpResourceOrigins(threadID string, reset bool) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || r.services.ThreadRouter == nil {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return
	}
	path := r.services.ThreadRouter.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return
	}
	key := path + ":" + strconv.Itoa(len(lines))
	r.mcpOriginReplayMu.Lock()
	if r.mcpOriginReplayKeys == nil {
		r.mcpOriginReplayKeys = map[string]string{}
	}
	if !reset && r.mcpOriginReplayKeys[threadID] == key {
		r.mcpOriginReplayMu.Unlock()
		return
	}
	r.mcpOriginReplayMu.Unlock()

	service, managed := r.managedMCPServiceForThread(threadID, nil)
	if !managed || service == nil {
		service = r.mcpServiceForThread(threadID, nil)
	}
	if service == nil {
		return
	}
	if reset {
		service.ResetResourceOriginsForThread(threadID)
	}
	replayMcpResourceOriginsLines(service, threadID, lines)
	r.mcpOriginReplayMu.Lock()
	if r.mcpOriginReplayKeys == nil {
		r.mcpOriginReplayKeys = map[string]string{}
	}
	r.mcpOriginReplayKeys[threadID] = key
	r.mcpOriginReplayMu.Unlock()
}

// replayMcpResourceOriginsLines is the pure rollout->origins reducer mirroring
// Rust Session cold resume (session.rs): compacted checkpoints restore when
// present, and event_msg lines are observed in order.
func replayMcpResourceOriginsLines(service *mcp.MCPService, threadID string, lines []rollout.Line) {
	if service == nil {
		return
	}
	for i := range lines {
		line := &lines[i]
		if line.Type == "compacted" {
			payload := line.Payload
			if len(payload) == 0 {
				// Line structs built by tests may inline fields; use the payload
				// only when present (Load always supplies payload for compacted).
				continue
			}
			raw := rollout.RustCompactedMcpResourceOrigins(payload)
			if len(raw) == 0 {
				continue
			}
			checkpoint, decodeErr := mcp.UnmarshalResourceOriginCheckpoint(raw)
			if decodeErr != nil || checkpoint == nil {
				continue
			}
			service.RestoreResourceOriginCheckpointForThread(threadID, checkpoint)
			continue
		}
		if line.Type == "event_msg" {
			if line.ThreadRolledBack != nil {
				service.ObserveResourceOriginRollbackForThread(threadID, int(line.ThreadRolledBack.NumTurns))
				continue
			}
			event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(line.Payload)
			if !ok {
				continue
			}
			applyReplayMcpResourceOriginEvent(service, threadID, event)
			continue
		}
		if line.Type == "item" || len(line.Item) > 0 {
			// Direct response-item lines are not event observations in Rust
			// (McpToolCall items arrive via ItemCompleted / legacy end).
			continue
		}
	}
}

func applyReplayMcpResourceOriginEvent(service *mcp.MCPService, threadID string, event rollout.ReplayMcpResourceOriginsEvent) {
	if service == nil {
		return
	}
	switch event.Kind {
	case "turn_started":
		service.ObserveResourceOriginTurnStartedForThread(threadID, event.TurnID)
	case "thread_rolled_back":
		service.ObserveResourceOriginRollbackForThread(threadID, event.NumTurns)
	case "item_completed", "legacy_mcp_tool_call_end":
		if !event.IsSuccess {
			return
		}
		response := replayMcpResourceOriginResponse(event.Content)
		originEvent := mcp.ResourceOriginEvent{
			CallID:         event.CallID,
			ThreadID:       threadID,
			Server:         event.Server,
			Tool:           event.Tool,
			Arguments:      event.Arguments,
			ConnectorID:    event.ConnectorID,
			HasConnectorID: event.HasConnectorID,
			LinkID:         event.LinkID,
			HasLinkID:      event.HasLinkID,
			URI:            event.URI,
			HasURI:         event.URI != "",
			Result:         response,
		}
		if event.CallCurrentTurn {
			// Rust's legacy McpToolCallEnd observe uses the runtime's current
			// turn id, not event.turn_id; HasTurnID=false makes remember use
			// the observed current turn.
			originEvent.HasTurnID = false
		} else {
			originEvent.TurnID = event.TurnID
			originEvent.HasTurnID = true
		}
		service.RecordResourceOriginFromCall(originEvent)
	}
}

func replayMcpResourceOriginResponse(content []any) *mcp.MCPToolCallResponse {
	if content == nil {
		return nil
	}
	blocks := make([]mcp.MCPToolCallContent, 0, len(content))
	for _, raw := range content {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var block mcp.MCPToolCallContent
		if err := json.Unmarshal(encoded, &block); err != nil {
			continue
		}
		blocks = append(blocks, block)
	}
	return &mcp.MCPToolCallResponse{Content: blocks}
}

// observeRuntimeMcpToolCallItem observes a completed runtime MCP tool-call
// ThreadItem directly from the core item lifecycle, before any app-server
// notification filtering. Rust's Session::record_event calls
// mcp_runtime.observe_event(ItemCompleted) for every core item completion.
func (r *RuntimeRouter) observeRuntimeMcpToolCallItem(threadID string, turnID string, threadItem ThreadItem) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	payload := threadItemPayload(threadItem)
	if payload == nil {
		return
	}
	wrapped, err := json.Marshal(map[string]any{
		"type":    "item_completed",
		"turn_id": turnID,
		"item":    map[string]any(payload),
	})
	if err != nil {
		return
	}
	event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(wrapped)
	if !ok {
		return
	}
	service := r.mcpServiceForThread(threadID, nil)
	applyReplayMcpResourceOriginEvent(service, threadID, event)
}

// observeLiveMcpResourceOrigin records TurnStarted and completed McpToolCall
// item notifications into the thread's MCP resource-origin store. Rust's
// session observes every core event (not only delivered notifications), so
// this runs before notification opt-out/sink checks.
func (r *RuntimeRouter) observeLiveMcpResourceOrigin(method NotificationMethod, params any) {
	if r == nil || params == nil {
		return
	}
	switch method {
	case NotificationTurnStarted:
		notification, ok := params.(*TurnStartedNotification)
		if !ok || notification == nil {
			return
		}
		threadID := strings.TrimSpace(notification.ThreadID)
		if threadID == "" || notification.Turn.ID == "" {
			return
		}
		r.mcpServiceForThread(threadID, nil).ObserveResourceOriginTurnStartedForThread(threadID, notification.Turn.ID)
	case NotificationItemCompleted:
		notification, ok := params.(*ItemCompletedNotification)
		if !ok || notification == nil {
			return
		}
		threadID := strings.TrimSpace(notification.ThreadID)
		if threadID == "" || notification.Item == nil {
			return
		}
		wrapped, err := json.Marshal(map[string]any{
			"type":    "item_completed",
			"turn_id": notification.TurnID,
			"item":    map[string]any(notification.Item),
		})
		if err != nil {
			return
		}
		event, ok := rollout.DecodeReplayMcpResourceOriginsEvent(wrapped)
		if !ok {
			return
		}
		service := r.mcpServiceForThread(threadID, nil)
		applyReplayMcpResourceOriginEvent(service, threadID, event)
	}
}
