package appserver

import (
	"encoding/json"
	"strings"
	"time"

	codexctx "codex_go/context"
	"codex_go/features"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

type guardianReviewHistoryState struct {
	items     []session.Item
	seen      map[string]struct{}
	budgeting codexctx.GuardianContextBudgeting
}

const (
	maxGuardianReviewItemsPerKind = 128
	maxGuardianReviewBytesPerKind = 4 * 1024 * 1024
)

func newGuardianReviewHistoryState(items []session.Item) *guardianReviewHistoryState {
	return newGuardianReviewHistoryStateWithBudgeting(items, codexctx.GuardianContextBudgetingFixed)
}

func newGuardianReviewHistoryStateWithBudgeting(items []session.Item, budgeting codexctx.GuardianContextBudgeting) *guardianReviewHistoryState {
	state := &guardianReviewHistoryState{
		seen:      map[string]struct{}{},
		budgeting: budgeting,
	}
	state.append(items)
	return state
}

func (s *guardianReviewHistoryState) append(items []session.Item) {
	if s == nil {
		return
	}
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	for _, item := range items {
		key := guardianReviewItemKey(item)
		if _, ok := s.seen[key]; ok {
			continue
		}
		userKind := guardianReviewHistoryUserKind(item)
		if projected, hasSlots, fits := session.ProjectItemForGuardianAudio(item, maxGuardianReviewBytesPerKind, guardianReviewItemBytes); hasSlots {
			// Rust #66512 projects inline recordings before measuring, so the
			// speech evidence and nearby text survive the recording's own bytes.
			// An item that still does not fit is skipped entirely.
			if !fits {
				continue
			}
			item = projected
		} else if projected, hadCiphertext := guardianReviewReasoningWithoutCiphertext(item); hadCiphertext {
			// Rust #67347 drops the parent model's encrypted reasoning payload
			// from the retained copy. Reviewers read only the summary and
			// plaintext content, so a large ciphertext would otherwise spend the
			// per-kind byte budget on context nothing renders. The parent keeps
			// its own reasoning history.
			item = projected
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		if len(encoded) > maxGuardianReviewBytesPerKind {
			if !userKind {
				continue
			}
			item.Text = truncateGuardianReviewHistoryText(item.Text, maxGuardianReviewBytesPerKind/2)
		}
		s.seen[key] = struct{}{}
		s.items = append(s.items, cloneRuntimeSessionItem(item))
		s.evictKind(userKind, len(encoded))
	}
}

// guardianReviewItemBytes charges one retained item the way the per-kind byte
// budget does. A marshal failure is charged above the budget so an unmeasurable
// projection never counts as fitting.
func guardianReviewItemBytes(item session.Item) int {
	encoded, err := json.Marshal(item)
	if err != nil {
		return maxGuardianReviewBytesPerKind + 1
	}
	return len(encoded)
}

// guardianReviewReasoningWithoutCiphertext returns the reviewable copy of a
// reasoning item with the parent model's encrypted payload cleared, reporting
// whether the item was reasoning that carried one (Rust #67347). Summary,
// plaintext content, identity and metadata all survive, so the projection reads
// exactly like a checkpoint that never stored ciphertext.
func guardianReviewReasoningWithoutCiphertext(item session.Item) (session.Item, bool) {
	if !guardianReviewItemIsReasoning(item) {
		return session.Item{}, false
	}
	projected := item
	cleared := false
	if len(item.Data) > 0 {
		data := make(map[string]any, len(item.Data))
		for key, value := range item.Data {
			if guardianReviewReasoningCiphertextKey(key) {
				cleared = true
				continue
			}
			data[key] = value
		}
		projected.Data = data
	}
	if raw, ok := guardianReviewReasoningRawWithoutCiphertext(item.Raw); ok {
		projected.Raw = raw
		cleared = true
	}
	if !cleared {
		return session.Item{}, false
	}
	return projected, true
}

// guardianReviewItemIsReasoning normalizes the stored type the same way
// agentItemTypeKeepsEncryptedContent does before it decides to keep ciphertext.
func guardianReviewItemIsReasoning(item session.Item) bool {
	normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(item.Type)))
	return normalized == "reasoning"
}

func guardianReviewReasoningCiphertextKey(key string) bool {
	switch strings.TrimSpace(key) {
	case "encrypted_content", "encryptedContent":
		return true
	}
	return false
}

// guardianReviewReasoningRawWithoutCiphertext clears the payload from the stored
// raw response item too, so a replay that reads Raw cannot recover it.
func guardianReviewReasoningRawWithoutCiphertext(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, false
	}
	cleared := false
	for key := range object {
		if guardianReviewReasoningCiphertextKey(key) {
			delete(object, key)
			cleared = true
		}
	}
	if !cleared {
		return nil, false
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func (s *guardianReviewHistoryState) evictKind(userKind bool, appendedBytes int) {
	if s == nil {
		return
	}
	indices := make([]int, 0, len(s.items))
	totalBytes := 0
	for index := range s.items {
		if guardianReviewHistoryUserKind(s.items[index]) != userKind {
			continue
		}
		indices = append(indices, index)
		if encoded, err := json.Marshal(s.items[index]); err == nil {
			totalBytes += len(encoded)
		}
	}
	removeCount := 0
	if s.budgeting == codexctx.GuardianContextBudgetingFixed && len(indices) > maxGuardianReviewItemsPerKind {
		// Rust #43798 counts the entries retained before this append. Non-user
		// overflow drops the oldest half of them so the following appends do not
		// evict again and invalidate Guardian's transcript cursor. User messages
		// keep their separate limit and lose one entry at a time.
		existing := len(indices) - 1
		retained := maxGuardianReviewItemsPerKind - 1
		if !userKind {
			retained = existing / 2
		}
		removeCount = existing - retained
	}
	for _, index := range indices[:removeCount] {
		if encoded, err := json.Marshal(s.items[index]); err == nil {
			totalBytes -= len(encoded)
		}
	}
	if s.budgeting == codexctx.GuardianContextBudgetingElastic {
		retainedBytes := maxGuardianReviewBytesPerKind
		if !userKind {
			retainedBytes = max(maxGuardianReviewBytesPerKind/2, appendedBytes)
		}
		for removeCount < len(indices) && totalBytes > retainedBytes {
			if encoded, err := json.Marshal(s.items[indices[removeCount]]); err == nil {
				totalBytes -= len(encoded)
			}
			removeCount++
		}
	}
	for removeCount < len(indices) && totalBytes > maxGuardianReviewBytesPerKind {
		if encoded, err := json.Marshal(s.items[indices[removeCount]]); err == nil {
			totalBytes -= len(encoded)
		}
		removeCount++
	}
	if removeCount == 0 {
		return
	}
	drop := make(map[int]struct{}, removeCount)
	for _, index := range indices[:removeCount] {
		drop[index] = struct{}{}
	}
	kept := make([]session.Item, 0, len(s.items)-removeCount)
	for index := range s.items {
		if _, ok := drop[index]; !ok {
			kept = append(kept, s.items[index])
		}
	}
	s.reset(kept)
}

func guardianReviewHistoryUserKind(item session.Item) bool {
	return strings.EqualFold(strings.TrimSpace(item.Role), "user")
}

func truncateGuardianReviewHistoryText(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && (text[cut]&0xc0) == 0x80 {
		cut--
	}
	return text[:cut]
}

func (s *guardianReviewHistoryState) truncateBeforeTurn(turnID string) {
	if s == nil || strings.TrimSpace(turnID) == "" {
		return
	}
	for index := range s.items {
		if guardianReviewItemTurnID(&s.items[index], index) == strings.TrimSpace(turnID) {
			s.reset(s.items[:index])
			return
		}
	}
}

func (s *guardianReviewHistoryState) retainLastTurns(turnCount int) {
	if s == nil || turnCount <= 0 || len(s.items) == 0 {
		return
	}
	turnIDs := make([]string, 0)
	seen := map[string]struct{}{}
	for index := range s.items {
		turnID := guardianReviewItemTurnID(&s.items[index], index)
		if turnID == "" {
			continue
		}
		if _, ok := seen[turnID]; ok {
			continue
		}
		seen[turnID] = struct{}{}
		turnIDs = append(turnIDs, turnID)
	}
	if len(turnIDs) == 0 || turnCount >= len(turnIDs) {
		return
	}
	keep := make(map[string]struct{}, turnCount)
	for _, turnID := range turnIDs[len(turnIDs)-turnCount:] {
		keep[turnID] = struct{}{}
	}
	retained := make([]session.Item, 0, len(s.items))
	for index := range s.items {
		if _, ok := keep[guardianReviewItemTurnID(&s.items[index], index)]; ok {
			retained = append(retained, s.items[index])
		}
	}
	s.reset(retained)
}

func (s *guardianReviewHistoryState) retainThroughTurn(lastTurnID string) {
	if s == nil || strings.TrimSpace(lastTurnID) == "" || len(s.items) == 0 {
		return
	}
	target := strings.TrimSpace(lastTurnID)
	turnIDs := make([]string, 0)
	seen := map[string]struct{}{}
	for index := range s.items {
		turnID := guardianReviewItemTurnID(&s.items[index], index)
		if turnID == "" {
			continue
		}
		if _, ok := seen[turnID]; ok {
			continue
		}
		seen[turnID] = struct{}{}
		turnIDs = append(turnIDs, turnID)
	}
	keep := map[string]struct{}{}
	for _, turnID := range turnIDs {
		keep[turnID] = struct{}{}
		if turnID == target {
			break
		}
	}
	if len(keep) == 0 {
		return
	}
	retained := make([]session.Item, 0, len(s.items))
	for index := range s.items {
		if _, ok := keep[guardianReviewItemTurnID(&s.items[index], index)]; ok {
			retained = append(retained, s.items[index])
		}
	}
	s.reset(retained)
}

func (s *guardianReviewHistoryState) reset(items []session.Item) {
	if s == nil {
		return
	}
	s.items = nil
	s.seen = map[string]struct{}{}
	s.append(items)
}

func guardianReviewItemKey(item session.Item) string {
	if id := strings.TrimSpace(item.ID); id != "" {
		return id
	}
	return strings.Join([]string{
		item.Type,
		item.Role,
		item.CallID,
		item.Name,
		item.Text,
	}, "\x00")
}

func guardianReviewItemTurnID(item *session.Item, index int) string {
	if item == nil {
		return ""
	}
	for _, values := range []map[string]any{item.Metadata, item.Data} {
		for _, key := range []string{"turnId", "turn_id"} {
			if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return strings.TrimSpace(item.ID)
}

// guardianContextBudgetingForThread resolves the session-static Guardian
// capture policy. Existing review history keeps the policy it was created with.
func (r *RuntimeRouter) guardianContextBudgetingForThread(threadID string) codexctx.GuardianContextBudgeting {
	if r == nil {
		return codexctx.GuardianContextBudgetingFixed
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err == nil && cfg != nil {
		return cfg.GuardianContextBudgeting()
	}
	return codexctx.GuardianContextBudgetingFixed
}

// captureGuardianReviewHistory merges the current model-facing items into the
// independent review history. Compaction calls this before replacing the
// record, so summarized-away user and tool evidence stays available.
func (r *RuntimeRouter) captureGuardianReviewHistory(threadID string, items []session.Item) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.guardianReviewHistoryMu.Lock()
	defer r.guardianReviewHistoryMu.Unlock()
	if r.guardianReviewHistory == nil {
		r.guardianReviewHistory = map[string]*guardianReviewHistoryState{}
	}
	state := r.guardianReviewHistory[threadID]
	if state == nil {
		state = newGuardianReviewHistoryStateWithBudgeting(nil, r.guardianContextBudgetingForThread(threadID))
		r.guardianReviewHistory[threadID] = state
	}
	state.append(items)
}

// recordGuardianReviewHistoryAppend mirrors ContextManager::record_item for
// the independent Guardian transcript. It only updates an already captured
// history; the first review seeds from the current record and rollout.
func (r *RuntimeRouter) recordGuardianReviewHistoryAppend(threadID string, items []session.Item) {
	if r == nil || strings.TrimSpace(threadID) == "" || len(items) == 0 {
		return
	}
	// Genuine user input advances the Guardian authorization revision even
	// before a review history has been captured (Rust #41660).
	r.recordGuardianUserMessageRevision(threadID, items)
	r.guardianReviewHistoryMu.Lock()
	defer r.guardianReviewHistoryMu.Unlock()
	if state := r.guardianReviewHistory[threadID]; state != nil {
		state.append(items)
	}
}

func (r *RuntimeRouter) truncateGuardianReviewHistoryBefore(threadID, turnID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	// Rollback is a history reset, so prior authorization no longer applies
	// (Rust #41660 `drop_last_n_user_turns` -> `replace_annotated`).
	r.bumpGuardianUserMessageRevision(threadID)
	r.guardianReviewHistoryMu.Lock()
	defer r.guardianReviewHistoryMu.Unlock()
	if state := r.guardianReviewHistory[threadID]; state != nil {
		state.truncateBeforeTurn(turnID)
	}
}

func (r *RuntimeRouter) forgetGuardianReviewHistory(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.guardianReviewHistoryMu.Lock()
	delete(r.guardianReviewHistory, threadID)
	r.guardianReviewHistoryMu.Unlock()
	r.forgetGuardianUserMessageRevision(threadID)
}

// forkGuardianReviewHistory preserves user-visible fork evidence. Subagent
// spawn paths never call this, so parent-local authorization cannot leak into a
// child thread (Rust #42065 spawn.rs).
func (r *RuntimeRouter) forkGuardianReviewHistory(sourceRecord *session.Record, newThreadID, beforeTurnID, lastTurnID string, lastN int) {
	if r == nil || sourceRecord == nil || strings.TrimSpace(newThreadID) == "" {
		return
	}
	items := r.guardianReviewHistoryItems(string(sourceRecord.ID), sourceRecord)
	budgeting := r.guardianContextBudgetingForThread(newThreadID)
	r.guardianReviewHistoryMu.Lock()
	if source := r.guardianReviewHistory[string(sourceRecord.ID)]; source != nil {
		budgeting = source.budgeting
	}
	r.guardianReviewHistoryMu.Unlock()
	state := newGuardianReviewHistoryStateWithBudgeting(items, budgeting)
	state.retainThroughTurn(lastTurnID)
	state.truncateBeforeTurn(beforeTurnID)
	state.retainLastTurns(lastN)
	r.guardianReviewHistoryMu.Lock()
	if r.guardianReviewHistory == nil {
		r.guardianReviewHistory = map[string]*guardianReviewHistoryState{}
	}
	r.guardianReviewHistory[newThreadID] = state
	r.guardianReviewHistoryMu.Unlock()
}

// guardianHistoryCheckpointForThread returns the guardian_history a compaction
// checkpoint carries (Rust guardian_checkpoint::guardian_history_checkpoint,
// #65531/#65569). A trusted Guardian reviewer has no reviewer of its own and its
// model window is already saved in replacement_history, so its checkpoints omit
// guardian_history entirely, even when a review transcript was captured for the
// same thread.
func (r *RuntimeRouter) guardianHistoryCheckpointForThread(threadID string, now time.Time) json.RawMessage {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); err == nil && guardianReviewerRecord(record) {
		return nil
	}
	// Rust's guardian_history_checkpoint returns None when the session reuses
	// the parent compaction (guardian_model_provider is absent and the
	// guardian_reuse_parent_compaction feature is enabled). Keep the in-memory
	// capture available for transcript selection/revert, but omit it from the
	// durable checkpoint in that mode.
	if r.services.Config != nil {
		if cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}); err == nil && cfg != nil && r.guardianReusesParentCompaction(cfg) {
			return nil
		}
	}
	return r.guardianReviewHistoryCheckpointWire(threadID, now)
}

// guardianReviewerRecord reports whether a thread record belongs to a
// host-spawned Guardian reviewer session, which is Go's marker for Rust's
// SessionState::trusted_guardian_reviewer.
func guardianReviewerRecord(record *session.Record) bool {
	if record == nil {
		return false
	}
	source := strings.ToLower(strings.TrimSpace(record.Metadata.Source))
	source = strings.NewReplacer("-", "_", ":", "_", "/", "_").Replace(source)
	return source == internalGuardianSessionSource
}

// guardianReviewHistoryCheckpointWire serializes the bounded review history in
// Rust's transparent `guardian_history: Option<Vec<ResponseItem>>` wire shape.
func (r *RuntimeRouter) guardianReviewHistoryCheckpointWire(threadID string, now time.Time) json.RawMessage {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	r.guardianReviewHistoryMu.Lock()
	var items []session.Item
	if state := r.guardianReviewHistory[threadID]; state != nil {
		items = append(items, state.items...)
	}
	r.guardianReviewHistoryMu.Unlock()
	if len(items) == 0 {
		return nil
	}
	rawItems := make([]json.RawMessage, 0, len(items))
	for index := range items {
		item := rollout.ItemFromSessionItem(&items[index])
		if item == nil {
			continue
		}
		line, err := rollout.LineFromItem(item, now)
		if err != nil || len(line.Item) == 0 {
			continue
		}
		rawItems = append(rawItems, append(json.RawMessage(nil), line.Item...))
	}
	if len(rawItems) == 0 {
		return nil
	}
	encoded, err := json.Marshal(rawItems)
	if err != nil {
		return nil
	}
	return encoded
}

// guardianIncludesAdditionalContext resolves the current thread setting each
// time review history is read, so resumed sessions apply the new policy to
// checkpoints restored from an earlier process.
func (r *RuntimeRouter) guardianIncludesAdditionalContext(threadID string) bool {
	const key = "guardian_include_additional_context"
	if r != nil {
		cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
		if err == nil && cfg != nil {
			return features.Enabled(cfg.FeatureSettings(), key)
		}
	}
	return features.Enabled(nil, key)
}

func guardianAdditionalContextToolOutput(item session.Item) bool {
	for _, values := range []map[string]any{item.Data, item.Metadata} {
		if len(values) == 0 {
			continue
		}
		var metadata map[string]any
		switch raw := values["harness_metadata"].(type) {
		case map[string]any:
			metadata = raw
		case json.RawMessage:
			_ = json.Unmarshal(raw, &metadata)
		case string:
			_ = json.Unmarshal([]byte(raw), &metadata)
		}
		value, _ := metadata["additional_context_tool_output"].(bool)
		if value {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) filterGuardianReviewHistoryItems(threadID string, items []session.Item) []session.Item {
	includeAdditional := r.guardianIncludesAdditionalContext(threadID)
	filtered := make([]session.Item, 0, len(items))
	for _, item := range items {
		if !includeAdditional && guardianAdditionalContextToolOutput(item) {
			continue
		}
		// Rust #63364: ordinary user images are outside the sync reviewer's
		// evidence, but the caption text around them stays.
		trimmed, keep := guardianItemWithoutUserImages(item)
		if !keep {
			continue
		}
		filtered = append(filtered, trimmed)
	}
	return filtered
}

// guardianItemWithoutUserImages strips user image attachments together with
// their harness labels, and drops a message that held nothing else
// (Rust guardian-v3 evidence.rs::without_image_attachments).
func guardianItemWithoutUserImages(item session.Item) (session.Item, bool) {
	if !strings.EqualFold(strings.TrimSpace(item.Role), "user") || len(item.Content) == 0 {
		return item, true
	}
	hasImage := false
	for _, part := range item.Content {
		if guardianContentPartIsImage(part) {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return item, true
	}
	retained := make([]session.ContentPart, 0, len(item.Content))
	for index := 0; index < len(item.Content); index++ {
		part := item.Content[index]
		if guardianContentPartIsImage(part) {
			continue
		}
		if guardianIsImageOpenLabel(part) && index+2 < len(item.Content) &&
			guardianContentPartIsImage(item.Content[index+1]) && guardianIsImageCloseLabel(item.Content[index+2]) {
			index += 2
			continue
		}
		retained = append(retained, part)
	}
	for _, part := range retained {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "input_text", "output_text", "text":
			if strings.TrimSpace(part.Text) != "" {
				item.Content = retained
				return item, true
			}
		case "input_image", "image":
			// A retained image would keep the message, but every image was
			// removed above.
		default:
			// Audio and any other retained kind count as content.
			item.Content = retained
			return item, true
		}
	}
	return item, false
}

func guardianContentPartIsImage(part session.ContentPart) bool {
	switch strings.ToLower(strings.TrimSpace(part.Type)) {
	case "input_image", "image":
		return true
	}
	return false
}

func guardianIsImageOpenLabel(part session.ContentPart) bool {
	if strings.ToLower(strings.TrimSpace(part.Type)) != "input_text" {
		return false
	}
	text := strings.TrimSpace(part.Text)
	return text == "<image>" || (strings.HasPrefix(text, "<image name=") && strings.HasSuffix(text, ">"))
}

func guardianIsImageCloseLabel(part session.ContentPart) bool {
	return strings.ToLower(strings.TrimSpace(part.Type)) == "input_text" && strings.TrimSpace(part.Text) == "</image>"
}

// guardianReviewHistoryItems returns the original conversation evidence used
// by Guardian. The rollout is consulted when a process has not captured the
// live transcript yet; current record items fill any gaps that paginated
// rollout turn items do not preserve.
func (r *RuntimeRouter) guardianReviewHistoryItems(threadID string, record *session.Record) []session.Item {
	if record == nil {
		return nil
	}
	if r != nil {
		r.guardianReviewHistoryMu.Lock()
		if state := r.guardianReviewHistory[threadID]; state != nil {
			items := append([]session.Item(nil), state.items...)
			r.guardianReviewHistoryMu.Unlock()
			return r.filterGuardianReviewHistoryItems(threadID, items)
		}
		r.guardianReviewHistoryMu.Unlock()
	}
	seed := append([]session.Item(nil), record.Items...)
	checkpointItems := []session.Item(nil)
	if r != nil && r.services.ThreadRouter != nil {
		path := r.services.ThreadRouter.threadRolloutPath(record)
		if strings.TrimSpace(path) == "" {
			return r.filterGuardianReviewHistoryItems(threadID, seed)
		}
		lines, _, err := rollout.Load(path)
		if err == nil {
			checkpointItems = rollout.CompactedGuardianHistory(lines, record.CreatedAt)
			if len(checkpointItems) == 0 {
				checkpointItems = rollout.ReviewHistoryItems(lines, record.CreatedAt)
			}
			if len(checkpointItems) > 0 {
				seed = checkpointItems
			}
		}
	}
	if r != nil {
		r.guardianReviewHistoryMu.Lock()
		if r.guardianReviewHistory == nil {
			r.guardianReviewHistory = map[string]*guardianReviewHistoryState{}
		}
		state := newGuardianReviewHistoryStateWithBudgeting(checkpointItems, r.guardianContextBudgetingForThread(threadID))
		state.append(record.Items)
		r.guardianReviewHistory[threadID] = state
		seed = append([]session.Item(nil), state.items...)
		r.guardianReviewHistoryMu.Unlock()
	}
	return seed
}
