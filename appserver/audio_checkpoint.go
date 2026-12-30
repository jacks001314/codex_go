package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

// compactionHistoryStartSequence returns the turn-start history identity for
// an active turn, or the current record maximum for a standalone compaction.
func (r *RuntimeRouter) compactionHistoryStartSequence(threadID string, turnID string) uint64 {
	if r != nil && strings.TrimSpace(turnID) != "" {
		if active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID)); active != nil && active.HistoryStartSequence > 0 {
			return active.HistoryStartSequence
		}
	}
	return r.turnHistorySequence(threadID)
}

// turnHistorySequence captures the append identity at turn start so audio
// trimming can distinguish current-turn input from earlier history.
func (r *RuntimeRouter) turnHistorySequence(threadID string) uint64 {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return 0
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return 0
	}
	return session.MaxHistorySequence(record.Items)
}

// audioBudgetApplies mirrors Rust compact_audio::applies: OpenAI provider plus
// an audio-capable selected model. Proactive trimming additionally honors
// proactive_audio_history_trimming.
func audioBudgetApplies(cfg *config.Config, info *model.ModelInfo) bool {
	if cfg == nil || info == nil || !modelSupportsAudioInput(info) {
		return false
	}
	provider := providerInfoForConfig(cfg)
	return provider != nil && provider.IsOpenAI()
}

func proactiveAudioTrimmingEnabled(cfg *config.Config) bool {
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "proactive_audio_history_trimming")
}

// audioHistoryTrimHook returns the sampling-boundary hook for #66469/#70200.
// The host invokes it after assembling the complete request input for the
// iteration. It returns replacement input only when an audio checkpoint was
// actually installed.
func (r *RuntimeRouter) audioHistoryTrimHook(threadID string, turnID string, params *turn.TurnStartParams, runConfig *appTurnRunConfig, turnStartSequence uint64, liveItems *session.LiveThreadItems, liveRecorder *appTurnItemRecorder) turn.PreSamplingAudioTrimCallback {
	if r == nil || runConfig == nil {
		return nil
	}
	return func(ctx context.Context, iteration int, inputItems []any) (*turn.AudioTrimResult, error) {
		if !proactiveAudioTrimmingEnabled(runConfig.Config) || !audioBudgetApplies(runConfig.Config, runConfig.ModelInfo) {
			return nil, nil
		}
		record, err := r.threadRecord(session.ThreadID(threadID), true, true)
		if err != nil || record == nil {
			return nil, err
		}
		r.resolveAudioDurationsFromSessionItems(threadID, record.Items)
		history := compactItemsFromSessionItems(record.Items)
		durations := r.compactFileAudioDurations(threadID)
		projected, ok := r.audioTrimProjectionForCheckpoint(threadID, history)
		if !ok {
			return nil, nil
		}
		trim, ok := compact.PlanAudioTrim(history, projected, durations, turnStartSequence)
		if !ok || trim == nil {
			return nil, nil
		}
		// Only prior-turn history is returned to the sampling loop. Context and
		// the accepted prompt persisted after turnStart remain in the loop's
		// assembled input and must never be evicted by this history segment.
		for seq := range trim.Edits {
			if seq < 0 || seq >= len(history) {
				return nil, nil
			}
			if history[seq].HistorySequence != 0 && history[seq].HistorySequence > turnStartSequence {
				return nil, nil
			}
		}
		if !r.allowsAutoCompactionForThread(threadID) {
			return nil, codexapi.NewCombinedTooLargeAudioError(compact.CombinedAudioAutomaticCompactionDisabled)
		}
		installed, changed, err := r.installAudioCheckpoint(threadID, turnID, params, record.Items, durations, trim)
		if err != nil {
			return nil, err
		}
		if !changed {
			return nil, nil
		}
		if liveItems != nil {
			_ = liveItems.Rebase(nil)
		}
		if liveRecorder != nil {
			liveRecorder.reset()
		}
		historyForInput := compactItemsFromSessionItems(installed)
		historySessionItems := sessionItemsFromCompactItems(historyForInput, time.Now().UTC())
		trimmedInput := session.InputItemsFromItems(historySessionItems, &session.HistoryBuildOptions{
			IncludeToolOutputs: true,
			CWD:                strings.TrimSpace(record.Metadata.CWD),
		})
		offset := runConfig.HistoryInputOffset
		count := runConfig.HistoryInputItemCount
		if len(inputItems) == 0 {
			offset, count = 0, 0
		}
		return &turn.AudioTrimResult{
			HistoryOffset:                offset,
			HistoryItemCount:             count,
			Items:                        trimmedInput,
			ResetPreviousResponse:        true,
			DiscardWebsocketContinuation: true,
		}, nil
	}
}

// audioTrimProjectionForCheckpoint projects rejected uploaded files the same
// way a real request does. Only clips that are actually visible in the projected
// prompt are candidates for eviction.
func (r *RuntimeRouter) audioTrimProjectionForCheckpoint(threadID string, history []compact.Item) ([]compact.Item, bool) {
	projected := compact.CloneItems(history)
	rejected := r.rejectedAudioFileIDs(threadID)
	if len(rejected) == 0 {
		return projected, true
	}
	return projectRejectedAudioFileIDs(projected, rejected)
}

// projectRejectedAudioFileIDs mirrors Rust ContextManager::project_file_audio_for_prompt.
// Only message items relinquish rejected uploaded audio. Tool outputs keep their
// recording because their attachment identity is attributed separately.
func projectRejectedAudioFileIDs(items []compact.Item, rejected map[string]struct{}) ([]compact.Item, bool) {
	if len(rejected) == 0 {
		return items, true
	}
	out := make([]compact.Item, 0, len(items))
	for i := range items {
		item := items[i]
		if !strings.EqualFold(strings.TrimSpace(item.Type), "message") {
			out = append(out, item)
			continue
		}
		parts := compact.ContentPartsForItem(item)
		if len(parts) == 0 {
			out = append(out, item)
			continue
		}
		keep := make([]bool, len(parts))
		removed := false
		for j := range parts {
			part := parts[j]
			if isRejectedFileAudioPart(part, rejected) {
				removed = true
				continue
			}
			keep[j] = true
		}
		if !removed {
			out = append(out, item)
			continue
		}
		kept := make([]compact.ContentPart, 0, len(parts))
		for j := range parts {
			if keep[j] {
				kept = append(kept, parts[j])
			}
		}
		if strings.EqualFold(strings.TrimSpace(item.Role), "user") && len(kept) == 0 {
			continue
		}
		clone := item
		if len(item.Content) > 0 {
			clone.Content = kept
		}
		applyRejectedAudioToData(&clone, kept, keep)
		applyRejectedAudioToRaw(&clone, kept)
		retainAlignedAudioMetadata(&clone, keep)
		compact.RetainReferencedAudioTranscripts(&clone)
		out = append(out, clone)
	}
	return out, true
}

func isRejectedFileAudioPart(part compact.ContentPart, rejected map[string]struct{}) bool {
	kind := strings.ToLower(strings.TrimSpace(part.Type))
	id := strings.TrimSpace(part.FileID)
	if (kind != "input_audio" && kind != "audio") || id == "" || strings.TrimSpace(part.AudioURL) != "" {
		return false
	}
	_, found := rejected[id]
	return found
}

func applyRejectedAudioToData(item *compact.Item, kept []compact.ContentPart, keep []bool) {
	if item == nil || item.Data == nil {
		return
	}
	cloned := cloneAnyMap(item.Data)
	changed := false
	for _, key := range []string{"content_items", "contentItems"} {
		if raw, ok := cloned[key]; ok && raw != nil && len(compact.ContentPartsFromValue(raw)) > 0 {
			cloned[key] = contentPartsToAny(kept)
			changed = true
		}
	}
	if changed {
		item.Data = cloned
	}
}

func applyRejectedAudioToRaw(item *compact.Item, kept []compact.ContentPart) {
	if item == nil || len(item.Raw) == 0 {
		return
	}
	var object map[string]any
	if json.Unmarshal(item.Raw, &object) != nil || object == nil {
		return
	}
	changed := false
	for _, key := range []string{"content", "content_items", "contentItems"} {
		if _, ok := object[key]; ok {
			object[key] = contentPartsToAny(kept)
			changed = true
		}
	}
	if changed {
		if encoded, err := json.Marshal(object); err == nil {
			item.Raw = encoded
		}
	}
}

func contentPartsToAny(parts []compact.ContentPart) []any {
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		entry := map[string]any{"type": part.Type}
		if part.Text != "" {
			entry["text"] = part.Text
		}
		if part.ImageURL != "" {
			entry["image_url"] = part.ImageURL
		}
		if part.FileID != "" {
			entry["file_id"] = part.FileID
		}
		if part.AudioURL != "" {
			entry["audio_url"] = part.AudioURL
		}
		if part.Detail != nil {
			entry["detail"] = *part.Detail
		}
		out = append(out, entry)
	}
	return out
}

func sameAudioCheckpointPrefix(current []compact.Item, snapshot []compact.Item) bool {
	if len(snapshot) > len(current) {
		return false
	}
	return sameAudioCheckpointInput(current[:len(snapshot)], snapshot)
}

func sameAudioDurations(left compact.FileAudioDurations, right compact.FileAudioDurations) bool {
	if len(left) != len(right) {
		return false
	}
	for id, seconds := range left {
		other, ok := right[id]
		if !ok || other != seconds {
			return false
		}
	}
	return true
}

// retainAlignedAudioMetadata keeps positional content metadata paired with the
// filtered content parts (Rust retain_aligned; length mismatch clears the field).
func retainAlignedAudioMetadata(item *compact.Item, keep []bool) {
	if item == nil || item.Data == nil {
		return
	}
	retainField := func(object map[string]any) {
		for _, key := range []string{"content_item_kinds", "content_item_metadata"} {
			raw, ok := object[key]
			if !ok {
				continue
			}
			values, ok := raw.([]any)
			if !ok {
				if list, ok := raw.([]string); ok {
					values = make([]any, len(list))
					for i := range list {
						values[i] = list[i]
					}
				} else {
					delete(object, key)
					continue
				}
			}
			if len(values) != len(keep) {
				delete(object, key)
				continue
			}
			aligned := make([]any, 0, len(values))
			for i, value := range values {
				if keep[i] {
					aligned = append(aligned, value)
				}
			}
			object[key] = aligned
		}
	}
	retainField(item.Data)
	if passthrough, ok := item.Data["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
		cloned := cloneAnyMap(passthrough)
		retainField(cloned)
		item.Data["internal_chat_message_metadata_passthrough"] = cloned
	}
}

// installAudioCheckpoint replaces the durable model-visible history with a
// trimmed audio-only checkpoint and advances the context window. It deliberately
// emits no contextCompaction item notification and records no compaction
// summary, response id, or model hash (Rust #70348).
func (r *RuntimeRouter) installAudioCheckpoint(threadID string, turnID string, params *turn.TurnStartParams, snapshot []session.Item, durations compact.FileAudioDurations, trim *compact.AudioTrim) ([]session.Item, bool, error) {
	return r.installAudioCheckpointWithLiveSuffix(threadID, turnID, params, snapshot, durations, trim, false)
}

// installAudioCheckpointWithLiveSuffix is the inline-rejection installation
// path. Rust's Recovery::handle_rejection verifies the exact source item and
// sampling checkpoint against the submitted history, then rewrites the live
// snapshot while keeping any suffix appended after submission.
func (r *RuntimeRouter) installAudioCheckpointWithLiveSuffix(threadID string, turnID string, params *turn.TurnStartParams, snapshot []session.Item, durations compact.FileAudioDurations, trim *compact.AudioTrim, allowLiveSuffix bool) ([]session.Item, bool, error) {
	if r == nil || trim == nil {
		return nil, false, nil
	}
	var installed []session.Item
	var windowSnapshot autoCompactWindowSnapshot
	var advanced bool
	var selectedWindowNumber uint64
	var selectedWindowIDs autoCompactWindowIDs
	var replacedRecord *session.Record
	// Resolve the history-notes configuration before entering the store write
	// callback: effectiveConfigForTurn reads the thread record and would
	// self-deadlock while MutateRecord holds the store lock.
	notesParams := coordsForAudioCheckpoint(&session.Record{ID: session.ThreadID(threadID)}, params)
	notesCfg, notesErr := r.effectiveConfigForTurn(notesParams)
	notesEnabled := notesErr == nil && notesCfg != nil && r.historyNotesEnabledForTurn(notesCfg, notesParams)
	var notesInfo *model.ModelInfo
	var notesBudget *config.TokenBudgetConfig
	if notesEnabled {
		notesInfo = r.modelInfoForRuntimeWithConfig(strings.TrimSpace(notesParams.Model), notesCfg)
		if budget, budgetErr := notesCfg.TokenBudgetConfig(); budgetErr == nil && budget != nil {
			notesBudget = budget
		} else {
			notesBudget = &config.TokenBudgetConfig{}
		}
	}
	snapshotCompact := compactItemsFromSessionItems(snapshot)
	_, ok, err := r.runtimeMutateThreadRecord(session.ThreadID(threadID), func(target *session.Record) (bool, error) {
		current := compactItemsFromSessionItems(target.Items)
		if !sameAudioDurations(r.compactFileAudioDurations(threadID), durations) {
			return false, nil
		}
		if allowLiveSuffix {
			if !sameAudioCheckpointPrefix(current, snapshotCompact) ||
				compact.MaxSampledThrough(current) > compact.MaxSampledThrough(snapshotCompact) {
				return false, nil
			}
		} else if !sameAudioCheckpointInput(current, snapshotCompact) {
			return false, nil
		}
		// Rust Recovery::handle_rejection preserves any live suffix appended while
		// the provider was validating the request. Only the exact submitted
		// prefix may be edited; items after it stay untouched.
		editable := current
		if allowLiveSuffix && len(snapshotCompact) <= len(current) && sameAudioCheckpointPrefix(current, snapshotCompact) {
			editable = current[:len(snapshotCompact)]
		}
		trimmed := compact.ApplyAudioEdits(editable, trim.Edits)
		if len(editable) < len(current) {
			trimmed = append(trimmed, compact.CloneItems(current[len(editable):])...)
		}
		if len(trimmed) == 0 {
			return false, nil
		}
		installed = sessionItemsFromCompactItems(trimmed, time.Now().UTC())
		// Rust audio checkpoints annotate retained identities and assign new
		// sequence/sampled-through metadata against the live history snapshot
		// before installing the replacement.
		session.CheckpointSampling(installed, target.Items)
		windowNumber, windowIDs, windowSnap := r.advanceAutoCompactWindowForMutation(threadID)
		windowSnapshot = windowSnap
		selectedWindowNumber = windowNumber
		selectedWindowIDs = windowIDs
		advanced = true
		if notesEnabled && notesInfo != nil && notesBudget != nil {
			installed = r.renderAudioCheckpointWindowHintWithConfig(installed, target, params, notesCfg, notesInfo, notesBudget, windowIDs, time.Now().UTC())
		}
		target.Items = installed
		target.HistoryBase = nil
		target.InheritedItems = 0
		target.InheritedTurns = 0
		extra := cloneAnyMap(target.Metadata.Extra)
		if extra == nil {
			extra = map[string]any{}
		}
		extra["auto_compact_window_number"] = selectedWindowNumber
		if windowIDs.Current != "" {
			extra["auto_compact_context_window_id"] = windowIDs.Current
			extra["auto_compact_first_context_window_id"] = windowIDs.First
			target.Metadata.ContextWindow = json.RawMessage(`{"window_id":` + string(mustJSONString(windowIDs.Current)) + `}`)
		}
		if windowIDs.Previous != "" {
			extra["auto_compact_previous_context_window_id"] = windowIDs.Previous
		}
		target.Metadata.Extra = extra
		target.UpdatedAt = time.Now().UTC()
		// Token-status recomputation reads the effective config; compute it
		// outside the store write callback after the record is installed.
		replacedRecord = cloneRuntimeSessionRecord(target)
		return true, nil
	})
	if err != nil {
		if advanced {
			r.restoreAutoCompactWindowSnapshot(threadID, windowSnapshot)
		}
		return nil, false, err
	}
	if !ok || len(installed) == 0 || replacedRecord == nil {
		if advanced {
			r.restoreAutoCompactWindowSnapshot(threadID, windowSnapshot)
		}
		return nil, false, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return installed, true, err
	}
	// Recompute the compacted token baseline after releasing the store lock.
	// recomputeCompactedTokenUsage reads the effective config, so capture the
	// values before taking the metadata write lock.
	latest, readErr := r.threadRecord(session.ThreadID(threadID), true, true)
	if readErr != nil || latest == nil {
		return installed, true, readErr
	}
	extraForStatus := cloneAnyMap(latest.Metadata.Extra)
	status := r.recomputeCompactedTokenUsage(latest, extraForStatus, recordModel(latest), params, "")
	if _, _, updateErr := r.runtimeMutateThreadRecord(session.ThreadID(threadID), func(current *session.Record) (bool, error) {
		if current == nil {
			return false, nil
		}
		currentExtra := cloneAnyMap(current.Metadata.Extra)
		if currentExtra == nil {
			currentExtra = map[string]any{}
		}
		currentExtra["token_status"] = compactTokenStatusMap(status)
		current.Metadata.Extra = currentExtra
		return true, nil
	}); updateErr != nil {
		return installed, true, updateErr
	}
	if record, err = r.threadRecord(session.ThreadID(threadID), true, true); err != nil || record == nil {
		return installed, true, err
	}
	now := time.Now().UTC()
	if rolloutErr := r.appendRuntimeCompactedWithWindow(threadID, turnID, "", installed, "", now, selectedWindowNumber, selectedWindowIDs); rolloutErr != nil {
		return installed, true, rolloutErr
	}
	// Persist the replacement's world-state and turn-context baselines. Audio
	// trimming keeps the current turn context and world-state snapshot intact.
	worldState := append(json.RawMessage(nil), replacedRecord.Metadata.WorldState...)
	turnContextPayload := append(json.RawMessage(nil), replacedRecord.Metadata.TurnContext...)
	if len(turnContextPayload) > 0 {
		var turnContext rollout.TurnContextRecord
		if json.Unmarshal(turnContextPayload, &turnContext) == nil {
			_ = r.appendRuntimeCompactionBaseline(threadID, worldState, turnContext, turnContextPayload, now)
		}
	}
	r.checkpointThreadSettings(threadID)
	request := &runtimeCompactRequest{ThreadID: threadID, TurnID: turnID, Trigger: compact.TriggerAuto, Reason: compact.ReasonTokenLimit}
	info, latestUsage := r.appendCompactedTokenCount(threadID, record, nil, request, now, now)
	if rec := r.activeTurnRecorder(threadID, turnID); rec != nil {
		rec.setTokenState(info, latestUsage)
	}
	return installed, true, nil
}

func mustJSONString(value string) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func recordModel(record *session.Record) string {
	if record == nil {
		return ""
	}
	return strings.TrimSpace(record.Metadata.Model)
}

func (r *RuntimeRouter) audioCheckpointHistoryNotesEnabled(target *session.Record, params *turn.TurnStartParams) bool {
	if r == nil {
		return false
	}
	cfg, err := r.effectiveConfigForTurn(coordsForAudioCheckpoint(target, params))
	if err != nil || cfg == nil {
		return false
	}
	return r.historyNotesEnabledForTurn(cfg, coordsForAudioCheckpoint(target, params))
}

func coordsForAudioCheckpoint(target *session.Record, params *turn.TurnStartParams) *turn.TurnStartParams {
	if params != nil {
		return params
	}
	if target != nil {
		return &turn.TurnStartParams{ThreadID: string(target.ID), CWD: target.Metadata.CWD, Model: target.Metadata.Model}
	}
	return &turn.TurnStartParams{}
}

func (r *RuntimeRouter) renderAudioCheckpointWindowHintWithConfig(items []session.Item, target *session.Record, params *turn.TurnStartParams, cfg *config.Config, info *model.ModelInfo, budget *config.TokenBudgetConfig, ids autoCompactWindowIDs, now time.Time) []session.Item {
	if len(items) == 0 || cfg == nil || info == nil || budget == nil {
		return items
	}
	compactItems := stripContextWindowHints(compactItemsFromSessionItems(items))
	params = coordsForAudioCheckpoint(target, params)
	// prepareContextWindowHintForTurn reads thread metadata; avoid it inside the
	// store write callback by using the already-resolved agent path and notes
	// selection.
	selection := r.historyNotesSelectionForTurn(cfg, params)
	if !budget.Enabled && !selection.Enabled() {
		return items
	}
	agentName := "/root"
	if target != nil {
		if path := strings.TrimSpace(target.Metadata.AgentPath); path != "" {
			agentName = path
		}
	}
	hints := make([]string, 0, 1)
	if selection.RecentNotes != config.RecentNotesNone {
		if hint, ok := r.historyNotesThreadHintText(cfg, params, strings.TrimSpace(params.ThreadID), info); ok {
			hints = append(hints, hint)
		}
	}
	prepared := &preparedContextWindowHint{
		agentName:    agentName,
		asToolOutput: budget.ContextWindowAsToolOutput || selection.Enabled(),
		hints:        hints,
	}
	rendered := prepared.render(ids)
	if rendered == nil {
		return items
	}
	renderedItems, convErr := compactItemsFromInputItems([]any{rendered}, "", now)
	if convErr != nil || len(renderedItems) == 0 {
		return items
	}
	compactItems = append(compactItems, renderedItems...)
	return sessionItemsFromCompactItems(compactItems, now)
}

func (r *RuntimeRouter) renderAudioCheckpointWindowHint(items []session.Item, target *session.Record, params *turn.TurnStartParams, ids autoCompactWindowIDs, now time.Time) []session.Item {
	if len(items) == 0 {
		return items
	}
	compactItems := stripContextWindowHints(compactItemsFromSessionItems(items))
	params = coordsForAudioCheckpoint(target, params)
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return items
	}
	info := r.modelInfoForRuntimeWithConfig(strings.TrimSpace(params.Model), cfg)
	if info == nil {
		return items
	}
	budget, budgetErr := cfg.TokenBudgetConfig()
	if budgetErr != nil || budget == nil {
		budget = &config.TokenBudgetConfig{}
	}
	prepared := r.prepareContextWindowHintForTurn(strings.TrimSpace(params.ThreadID), cfg, params, info, budget)
	if prepared == nil {
		return items
	}
	rendered := prepared.render(ids)
	if rendered == nil {
		return items
	}
	renderedItems, convErr := compactItemsFromInputItems([]any{rendered}, "", now)
	if convErr != nil || len(renderedItems) == 0 {
		return items
	}
	compactItems = append(compactItems, renderedItems...)
	return sessionItemsFromCompactItems(compactItems, now)
}

func sameAudioCheckpointInput(left []compact.Item, right []compact.Item) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].ID != right[i].ID || left[i].Type != right[i].Type || left[i].Role != right[i].Role ||
			left[i].HistorySequence != right[i].HistorySequence || left[i].SampledThroughSequence != right[i].SampledThroughSequence ||
			left[i].Name != right[i].Name || left[i].Namespace != right[i].Namespace || left[i].CallID != right[i].CallID ||
			left[i].Kind != right[i].Kind || left[i].TurnID != right[i].TurnID || left[i].Text != right[i].Text {
			return false
		}
		lb, _ := json.Marshal(left[i].Content)
		rb, _ := json.Marshal(right[i].Content)
		if string(lb) != string(rb) {
			return false
		}
		ld, _ := json.Marshal(left[i].Data)
		rd, _ := json.Marshal(right[i].Data)
		if string(ld) != string(rd) || string(left[i].Raw) != string(right[i].Raw) {
			return false
		}
	}
	return true
}

func sameAudioCheckpointItemIdentity(left compact.Item, right compact.Item) bool {
	return left.ID == right.ID && left.Type == right.Type && left.Role == right.Role && left.CallID == right.CallID
}

func compactMaxSampled(items []compact.Item) uint64 {
	var sampled uint64
	for i := range items {
		if items[i].SampledThroughSequence > sampled {
			sampled = items[i].SampledThroughSequence
		}
	}
	return sampled
}

func audioBudgetAppliesForRecord(r *RuntimeRouter, record *session.Record, info *model.ModelInfo, cfg *config.Config) bool {
	if cfg == nil {
		params := &turn.TurnStartParams{}
		if record != nil {
			params.ThreadID = string(record.ID)
			params.CWD = record.Metadata.CWD
			params.Model = record.Metadata.Model
		}
		if resolved, err := r.effectiveConfigForTurn(params); err == nil {
			cfg = resolved
		}
	}
	if info == nil && record != nil {
		modelID := strings.TrimSpace(record.Metadata.Model)
		if modelID == "" && cfg != nil {
			modelID = strings.TrimSpace(stringConfigValue(cfg, "model"))
		}
		info = r.modelInfoForRuntimeWithConfig(modelID, cfg)
	}
	if cfg != nil && providerInfoForConfig(cfg) != nil {
		return audioBudgetApplies(cfg, info)
	}
	if record != nil {
		providerID := strings.TrimSpace(record.Metadata.ModelProvider)
		if providerID == "" {
			providerID = model.OpenAIProviderID
		}
		return strings.EqualFold(providerID, model.OpenAIProviderID) && modelSupportsAudioInput(info)
	}
	return false
}
