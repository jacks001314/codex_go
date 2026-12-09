package context

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"strings"
	"sync"

	// Inline image dimensions are read through image.DecodeConfig, which only
	// parses the header; the decoders below mirror the formats the rest of the
	// host accepts (session/, exec/, tool/view_image.go).
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	"codex_go/eventmap"
)

const (
	ImageOmittedPlaceholder = "image content omitted because you do not support image input"
	AudioOmittedPlaceholder = "audio content omitted because you do not support audio input"
)

type HistoryItem = eventmap.ResponseItem

type TokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type TokenUsageInfo struct {
	TotalTokenUsage    TokenUsage `json:"total_token_usage"`
	LastTokenUsage     TokenUsage `json:"last_token_usage"`
	ModelContextWindow *int64     `json:"model_context_window,omitempty"`
}

type HistoryManager struct {
	mu             sync.Mutex
	items          []HistoryItem
	historyVersion uint64
	// userMessageRevision is a host-owned monotonic revision that advances only
	// for genuine user input and history resets (Rust #41660). Compaction and
	// internal context injection rewrite the model-visible conversation without
	// changing what the user authorized, so Guardian must keep reusing an
	// otherwise valid review across them.
	userMessageRevision uint64
	tokenInfo           *TokenUsageInfo
	// lastServerReportedUsageItemCount is the history boundary covered by the
	// last usable usage report: items at or after it are estimated on top of the
	// saved token count (Rust ContextManager last_server_reported_usage_item_count,
	// #58404). Failed responses and spending-only updates leave it unchanged.
	lastServerReportedUsageItemCount int
	// lastModelOutputItemCount is the index just after the latest model output,
	// including failed responses. Restored or rewritten history uses it as the
	// approximate boundary.
	lastModelOutputItemCount int
	// referenceContextItem mirrors Rust's `ContextManager::reference_context_item`
	// baseline: the persisted per-turn `TurnContextItem` (a JSON object) that the
	// next real turn diffs against. Go has no typed `TurnContextItem` at this
	// layer, so the raw persisted payload stands in for it. Rollback clears the
	// baseline when it trims a mixed `build_initial_context` bundle, so the next
	// turn fully reinjects context instead of diffing against stale state
	// (Rust context_manager/history.rs `trim_pre_turn_context_updates`).
	referenceContextItem json.RawMessage
}

func NewHistoryManager() *HistoryManager {
	return &HistoryManager{tokenInfo: &TokenUsageInfo{}}
}

// SetReferenceContextItem records the reference-context baseline (Rust
// `ContextManager::set_reference_context_item`). Passing nil clears it.
func (m *HistoryManager) SetReferenceContextItem(item json.RawMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.referenceContextItem = append(json.RawMessage(nil), item...)
}

// ReferenceContextItem returns the recorded reference-context baseline, or nil
// when none is stored (Rust `ContextManager::reference_context_item`).
func (m *HistoryManager) ReferenceContextItem() json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append(json.RawMessage(nil), m.referenceContextItem...)
}

func (m *HistoryManager) RecordItems(items ...HistoryItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, item := range items {
		if !IsAPIMessage(&item) {
			continue
		}
		m.items = append(m.items, cloneItem(item))
		if IsModelGeneratedHistoryItem(&item) {
			m.lastModelOutputItemCount = len(m.items)
		}
		if IsUserAuthorizationMessage(&item) {
			m.userMessageRevision++
		}
	}
}

func (m *HistoryManager) RawItems() []HistoryItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneItems(m.items)
}

// Replace performs a destructive history replacement (Rust's
// `HistoryReplacement::Reset`). A reset discards the model-visible conversation
// entirely, so it also invalidates prior Guardian authorization.
func (m *HistoryManager) Replace(items []HistoryItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = cloneItems(items)
	m.resetUsageBoundaryLocked()
	m.historyVersion++
	m.userMessageRevision++
}

// ReplaceCompacted installs a compacted history (Rust's
// `HistoryReplacement::Compaction`). The conversation generation advances, but
// the user-message revision is preserved: compaction changes what the model
// sees, not what the user authorized.
func (m *HistoryManager) ReplaceCompacted(items []HistoryItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = cloneItems(items)
	m.resetUsageBoundaryLocked()
	m.historyVersion++
}

func (m *HistoryManager) HistoryVersion() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.historyVersion
}

// UserMessageRevision returns the monotonic user-input/reset revision (Rust
// `ConversationHistorySnapshot::user_message_revision`).
func (m *HistoryManager) UserMessageRevision() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.userMessageRevision
}

func (m *HistoryManager) RemoveFirstItem() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) == 0 {
		return
	}
	removed := m.items[0]
	m.items = m.items[1:]
	removeCorrespondingFor(&m.items, &removed)
	m.resetUsageBoundaryLocked()
	m.historyVersion++
}

func (m *HistoryManager) DropLastUserTurns(count uint32) {
	if count == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	positions := userTurnPositions(m.items)
	if len(positions) == 0 {
		// Rust still replaces the history in this branch, which advances the
		// user-message revision even though no turn was removed.
		m.userMessageRevision++
		return
	}
	firstInstructionTurn := positions[0]
	n := int(count)
	cut := firstInstructionTurn
	if n < len(positions) {
		cut = positions[len(positions)-n]
	}
	cut = m.trimPreTurnContextUpdates(firstInstructionTurn, cut)
	if cut == firstInstructionTurn {
		m.items = filterFirstTurnModelSwitchInstructions(m.items[:cut])
	} else {
		m.items = cloneItems(m.items[:cut])
	}
	m.historyVersion++
	// Rollback is a history reset in Rust (`replace_annotated`), so it
	// invalidates prior Guardian authorization.
	m.userMessageRevision++
}

// trimPreTurnContextUpdates mirrors Rust's `trim_pre_turn_context_updates`: it
// walks backward from the rollback cut and removes contiguous contextual
// developer/user context-update items sitting immediately above the boundary,
// never crossing firstInstructionTurn so session-prefix items survive rollback.
//
// A trimmed developer message that mixes contextual fragments with persistent
// developer text (a `build_initial_context` bundle) is not reconstructible from
// steady-state diffs, so the reference-context baseline is cleared and the next
// real turn fully reinjects context.
func (m *HistoryManager) trimPreTurnContextUpdates(firstInstructionTurn, cut int) int {
	for cut > firstInstructionTurn {
		item := &m.items[cut-1]
		if item.Kind != eventmap.ResponseMessage {
			break
		}
		switch item.Role {
		case "developer":
			if !eventmap.IsContextualDevMessageContent(item.Content) {
				return cut
			}
			if eventmap.HasNonContextualDevMessageContent(item.Content) {
				m.referenceContextItem = nil
			}
			cut--
		case "user":
			if !eventmap.IsContextualUserMessageContent(item.Content) {
				return cut
			}
			cut--
		default:
			return cut
		}
	}
	return cut
}

// filterFirstTurnModelSwitchInstructions mirrors Rust #40271: when every user
// turn is rolled back, first-turn developer messages retained in the prefix
// lose model-switch fragments while their other content kinds stay aligned.
func filterFirstTurnModelSwitchInstructions(items []HistoryItem) []HistoryItem {
	retained := make([]HistoryItem, 0, len(items))
	for _, source := range items {
		item := cloneItem(source)
		if item.Kind == eventmap.ResponseMessage && item.Role == "developer" && !filterModelSwitchInstructions(&item) {
			continue
		}
		retained = append(retained, item)
	}
	return retained
}

// filterModelSwitchInstructions removes a rolled-back model-switch fragment
// from a developer message that also carries persistent instructions. Rust
// #40271 filters annotated content so the surviving fragments keep their
// positional content kinds instead of inheriting the removed fragment's kind.
func filterModelSwitchInstructions(item *HistoryItem) bool {
	if item == nil || item.Role != "developer" {
		return true
	}
	retained := item.Content[:0]
	hasKinds := len(item.ContentItemKinds) > 0
	retainedKinds := make([]string, 0, len(item.Content))
	for index, part := range item.Content {
		if part.Kind == eventmap.ContentInputText && strings.HasPrefix(strings.TrimSpace(part.Text), "<model_switch>") {
			continue
		}
		retained = append(retained, part)
		if hasKinds {
			kind := "unknown"
			if index < len(item.ContentItemKinds) && strings.TrimSpace(item.ContentItemKinds[index]) != "" {
				kind = item.ContentItemKinds[index]
			}
			retainedKinds = append(retainedKinds, kind)
		}
	}
	item.Content = retained
	if hasKinds {
		item.ContentItemKinds = retainedKinds
	}
	return len(retained) > 0
}

func (m *HistoryManager) ReplaceLastTurnImages(placeholder string) bool {
	if placeholder == "" {
		placeholder = ImageOmittedPlaceholder
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for index := len(m.items) - 1; index >= 0; index-- {
		item := &m.items[index]
		if item.Kind == eventmap.ResponseMessage && isUserTurnBoundary(item) {
			return false
		}
		if item.Kind == eventmap.ResponseOther && item.WebSearchAction == "function_call_output" {
			replaced := replaceImagesInContent(item.Content, item.ContentItemKinds, placeholder)
			if replaced {
				m.historyVersion++
			}
			return replaced
		}
	}
	return false
}

func (m *HistoryManager) ForPrompt(supportsImages bool, supportsAudio ...bool) []HistoryItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := cloneItems(m.items)
	EnsureCallOutputsPresent(&items)
	RemoveOrphanOutputs(&items)
	StripUnsupportedMedia(&items, supportsImages, len(supportsAudio) > 0 && supportsAudio[0])
	return items
}

func (m *HistoryManager) EstimateTokenCount(baseInstructions string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := ApproxTokenCount(baseInstructions)
	for _, item := range m.items {
		total += EstimateItemTokens(&item)
	}
	return total
}

func (m *HistoryManager) UpdateTokenInfo(usage TokenUsage, contextWindow *int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokenInfo == nil {
		m.tokenInfo = &TokenUsageInfo{}
	}
	m.tokenInfo.LastTokenUsage = usage
	m.tokenInfo.TotalTokenUsage.InputTokens += usage.InputTokens
	m.tokenInfo.TotalTokenUsage.CachedInputTokens += usage.CachedInputTokens
	m.tokenInfo.TotalTokenUsage.CacheWriteInputTokens += usage.CacheWriteInputTokens
	m.tokenInfo.TotalTokenUsage.OutputTokens += usage.OutputTokens
	m.tokenInfo.TotalTokenUsage.ReasoningOutputTokens += usage.ReasoningOutputTokens
	m.tokenInfo.TotalTokenUsage.TotalTokens += usage.TotalTokens
	if contextWindow != nil {
		value := *contextWindow
		m.tokenInfo.ModelContextWindow = &value
	}
}

func (m *HistoryManager) TokenInfo() *TokenUsageInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokenInfo == nil {
		return nil
	}
	cloned := *m.tokenInfo
	if m.tokenInfo.ModelContextWindow != nil {
		value := *m.tokenInfo.ModelContextWindow
		cloned.ModelContextWindow = &value
	}
	return &cloned
}

// UpdateTokenInfoWithBoundary records a sampling usage report together with the
// history it covered (Rust ContextManager::update_token_info input_item_count,
// #58404). Coverage is max(last model output, inputItemCount), so a response
// with usable usage covers the request input even when it returns no output
// items; anything at or after that index is estimated on top of this count.
func (m *HistoryManager) UpdateTokenInfoWithBoundary(usage TokenUsage, contextWindow *int64, inputItemCount int) {
	m.UpdateTokenInfo(usage, contextWindow)
	m.mu.Lock()
	defer m.mu.Unlock()
	covered := clampUsageBoundary(inputItemCount, len(m.items))
	if m.lastModelOutputItemCount > covered {
		covered = clampUsageBoundary(m.lastModelOutputItemCount, len(m.items))
	}
	m.lastServerReportedUsageItemCount = covered
}

// SetUsageBoundary records a recomputed context count that covers coveredItemCount
// items (Rust ContextManager::set_token_info_with_boundary). Local
// re-estimation already charges every retained reasoning item, so callers pass
// the current history length.
func (m *HistoryManager) SetUsageBoundary(coveredItemCount int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastServerReportedUsageItemCount = clampUsageBoundary(coveredItemCount, len(m.items))
}

// ResetUsageBoundary re-derives the boundary after history was restored or
// rewritten (Rust ContextManager::reset_last_usage_boundary): the latest model
// output is the approximation, or the whole history when there is none.
func (m *HistoryManager) ResetUsageBoundary() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetUsageBoundaryLocked()
}

// UsageBoundary returns the number of history items covered by the last usable
// usage report.
func (m *HistoryManager) UsageBoundary() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return clampUsageBoundary(m.lastServerReportedUsageItemCount, len(m.items))
}

// ItemsSinceLastUsage returns the items at or after the last usage boundary.
// These are not reflected in the saved token count and must be estimated.
func (m *HistoryManager) ItemsSinceLastUsage() []HistoryItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	boundary := clampUsageBoundary(m.lastServerReportedUsageItemCount, len(m.items))
	if boundary >= len(m.items) {
		return nil
	}
	return cloneItems(m.items[boundary:])
}

// EstimatedTokensSinceLastUsage sums token estimates for the items the last
// usable usage report did not cover.
func (m *HistoryManager) EstimatedTokensSinceLastUsage() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	boundary := clampUsageBoundary(m.lastServerReportedUsageItemCount, len(m.items))
	var total int64
	for i := boundary; i < len(m.items); i++ {
		total += EstimateItemTokens(&m.items[i])
	}
	return total
}

func (m *HistoryManager) resetUsageBoundaryLocked() {
	m.lastModelOutputItemCount = 0
	for i := range m.items {
		if IsModelGeneratedHistoryItem(&m.items[i]) {
			m.lastModelOutputItemCount = i + 1
		}
	}
	if m.lastModelOutputItemCount > 0 {
		m.lastServerReportedUsageItemCount = m.lastModelOutputItemCount
		return
	}
	m.lastServerReportedUsageItemCount = len(m.items)
}

func clampUsageBoundary(boundary int, length int) int {
	if boundary < 0 {
		return 0
	}
	if boundary > length {
		return length
	}
	return boundary
}

// IsModelGeneratedHistoryItem mirrors Rust is_model_generated_item for the
// history view: assistant messages and model-produced call/reasoning items.
func IsModelGeneratedHistoryItem(item *HistoryItem) bool {
	if item == nil {
		return false
	}
	switch item.Kind {
	case eventmap.ResponseReasoning, eventmap.ResponseWebSearchCall, eventmap.ResponseImageGeneration:
		return true
	case eventmap.ResponseMessage:
		return strings.EqualFold(strings.TrimSpace(item.Role), "assistant")
	case eventmap.ResponseOther:
		// The lossy history view keeps model-emitted call items as Other with the
		// raw type in WebSearchAction. Rust's ResponseItem::Other is local, so
		// unknown Other items stay non-generated (is_model_generated_item).
		switch item.WebSearchAction {
		case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call",
			"compaction", "context_compaction":
			return true
		}
	}
	return false
}

// Configuration updates and internal system messages require harness provenance.
func IsAPIMessage(item *HistoryItem) bool {
	if item == nil {
		return false
	}
	switch item.Kind {
	case eventmap.ResponseMessage:
		return item.Role != "system"
	case eventmap.ResponseReasoning, eventmap.ResponseWebSearchCall, eventmap.ResponseImageGeneration, eventmap.ResponseOther:
		return true
	default:
		return false
	}
}

// toolPairKind mirrors Rust's `PairKey`: call IDs are scoped to their output
// kind, and local shell calls share the function kind because upstream
// represents them with a `function_call_output` (Rust #66636).
type toolPairKind int

const (
	toolPairFunction toolPairKind = iota
	toolPairCustom
	toolPairSearch
)

type toolPairKey struct {
	kind toolPairKind
	id   string
}

// callPairKey reports the output a model-emitted call pairs with.
func callPairKey(item *HistoryItem) (toolPairKey, bool) {
	if item == nil || item.Kind != eventmap.ResponseOther || item.ID == "" {
		return toolPairKey{}, false
	}
	switch item.WebSearchAction {
	case "function_call", "local_shell_call":
		return toolPairKey{kind: toolPairFunction, id: item.ID}, true
	case "custom_tool_call":
		return toolPairKey{kind: toolPairCustom, id: item.ID}, true
	case "tool_search_call":
		return toolPairKey{kind: toolPairSearch, id: item.ID}, true
	default:
		return toolPairKey{}, false
	}
}

// outputPairKey reports the call an output pairs with.
func outputPairKey(item *HistoryItem) (toolPairKey, bool) {
	if item == nil || item.Kind != eventmap.ResponseOther || item.ID == "" {
		return toolPairKey{}, false
	}
	switch item.WebSearchAction {
	case "function_call_output":
		return toolPairKey{kind: toolPairFunction, id: item.ID}, true
	case "custom_tool_call_output":
		return toolPairKey{kind: toolPairCustom, id: item.ID}, true
	case "tool_search_output":
		return toolPairKey{kind: toolPairSearch, id: item.ID}, true
	default:
		return toolPairKey{}, false
	}
}

// toolPairIndex mirrors Rust's `PairIndex`: one membership set per kind.
type toolPairIndex struct {
	functions map[string]bool
	custom    map[string]bool
	searches  map[string]bool
}

func (index *toolPairIndex) add(key toolPairKey) {
	switch key.kind {
	case toolPairCustom:
		if index.custom == nil {
			index.custom = map[string]bool{}
		}
		index.custom[key.id] = true
	case toolPairSearch:
		if index.searches == nil {
			index.searches = map[string]bool{}
		}
		index.searches[key.id] = true
	default:
		if index.functions == nil {
			index.functions = map[string]bool{}
		}
		index.functions[key.id] = true
	}
}

func (index *toolPairIndex) contains(key toolPairKey) bool {
	if index == nil {
		return false
	}
	switch key.kind {
	case toolPairCustom:
		return index.custom[key.id]
	case toolPairSearch:
		return index.searches[key.id]
	default:
		return index.functions[key.id]
	}
}

// syntheticPairOutput rebuilds the output a forked or recovered history never
// recorded, so the call is not left unpaired (Rust #60519).
func syntheticPairOutput(key toolPairKey) HistoryItem {
	output := HistoryItem{Kind: eventmap.ResponseOther, ID: key.id}
	switch key.kind {
	case toolPairCustom:
		output.WebSearchAction = "custom_tool_call_output"
		output.ImageResult = "aborted"
	case toolPairSearch:
		// Tool search outputs carry no text payload.
		output.WebSearchAction = "tool_search_output"
	default:
		output.WebSearchAction = "function_call_output"
		output.ImageResult = "aborted"
	}
	return output
}

func EnsureCallOutputsPresent(items *[]HistoryItem) {
	if items == nil {
		return
	}
	outputs := &toolPairIndex{}
	for index := range *items {
		if key, ok := outputPairKey(&(*items)[index]); ok {
			outputs.add(key)
		}
	}
	insertions := make([]insertion, 0)
	for index := range *items {
		key, ok := callPairKey(&(*items)[index])
		if !ok || outputs.contains(key) {
			continue
		}
		insertions = append(insertions, insertion{Index: index + 1, Item: syntheticPairOutput(key)})
	}
	for i := len(insertions) - 1; i >= 0; i-- {
		insert := insertions[i]
		*items = append((*items)[:insert.Index], append([]HistoryItem{insert.Item}, (*items)[insert.Index:]...)...)
	}
}

func RemoveOrphanOutputs(items *[]HistoryItem) {
	if items == nil {
		return
	}
	calls := &toolPairIndex{}
	for index := range *items {
		if key, ok := callPairKey(&(*items)[index]); ok {
			calls.add(key)
		}
	}
	filtered := (*items)[:0]
	for index := range *items {
		item := (*items)[index]
		// This view keeps no `execution`, so a server-executed tool search output
		// cannot be told from a client one and both survive (Rust keeps the
		// server kind and drops only client orphans).
		if key, ok := outputPairKey(&item); ok && key.kind != toolPairSearch && !calls.contains(key) {
			continue
		}
		filtered = append(filtered, item)
	}
	*items = filtered
}

// StripUnsupportedMedia replaces the media a model cannot take in one pass,
// keeping message annotations aligned with their content and clearing image
// generation results when images are unsupported (Rust #66639).
func StripUnsupportedMedia(items *[]HistoryItem, supportsImages bool, supportsAudio bool) {
	if items == nil || (supportsImages && supportsAudio) {
		return
	}
	for index := range *items {
		item := &(*items)[index]
		if !supportsImages {
			replaceImagesInContent(item.Content, item.ContentItemKinds, ImageOmittedPlaceholder)
			if item.Kind == eventmap.ResponseImageGeneration {
				item.ImageResult = ""
			}
		}
		if !supportsAudio {
			replaceAudioInContent(item.Content, item.ContentItemKinds, AudioOmittedPlaceholder)
		}
	}
}

func StripImages(items *[]HistoryItem, placeholder string) {
	if items == nil {
		return
	}
	if placeholder == "" {
		placeholder = ImageOmittedPlaceholder
	}
	for index := range *items {
		replaceImagesInContent((*items)[index].Content, (*items)[index].ContentItemKinds, placeholder)
		if (*items)[index].Kind == eventmap.ResponseImageGeneration {
			(*items)[index].ImageResult = ""
		}
	}
}

// StripAudio replaces unsupported audio with a text placeholder and keeps the
// positional content kinds aligned (Rust #40277).
func StripAudio(items *[]HistoryItem, placeholder string) {
	if items == nil {
		return
	}
	if placeholder == "" {
		placeholder = AudioOmittedPlaceholder
	}
	for index := range *items {
		replaceAudioInContent((*items)[index].Content, (*items)[index].ContentItemKinds, placeholder)
	}
}

func MergeContextualMessages(items []HistoryItem) []HistoryItem {
	out := make([]HistoryItem, 0, len(items))
	for _, item := range items {
		if len(out) == 0 || out[len(out)-1].Kind != eventmap.ResponseMessage || out[len(out)-1].Role != item.Role || item.Kind != eventmap.ResponseMessage {
			out = append(out, cloneItem(item))
			continue
		}
		out[len(out)-1].Content = append(out[len(out)-1].Content, item.Content...)
		out[len(out)-1].ContentItemKinds = append(out[len(out)-1].ContentItemKinds, item.ContentItemKinds...)
	}
	return out
}

func BuildTextMessage(role string, sections []string) *HistoryItem {
	content := make([]eventmap.ContentItem, 0, len(sections))
	for _, section := range sections {
		if strings.TrimSpace(section) == "" {
			continue
		}
		content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: section})
	}
	if len(content) == 0 {
		return nil
	}
	return &HistoryItem{Kind: eventmap.ResponseMessage, Role: role, Content: content}
}

func EstimateItemTokens(item *HistoryItem) int64 {
	if item == nil {
		return 0
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return 0
	}
	bytes := int64(len(raw))
	for _, content := range item.Content {
		if content.Kind == eventmap.ContentInputImage {
			bytes -= int64(len(content.ImageURL))
			bytes += EstimateImageReferenceBytes(content.ImageURL, content.FileID, content.Detail)
		}
	}
	if bytes < 0 {
		bytes = 0
	}
	return ApproxTokensFromBytes(bytes)
}

// resizedImageBytesEstimate mirrors Rust RESIZED_IMAGE_BYTES_ESTIMATE
// (context_manager/history.rs:1313): the fixed charge for an inline image
// unless the request asks for `original` detail.
const resizedImageBytesEstimate = 7373

// originalImagePatchSize mirrors Rust ORIGINAL_IMAGE_PATCH_SIZE: `original`
// detail images are charged one token per 32x32 patch.
const originalImagePatchSize = 32

// originalImageMaxPatches mirrors Rust ORIGINAL_IMAGE_MAX_PATCHES.
const originalImageMaxPatches = 10_000

// originalImageEstimateCacheSize mirrors Rust ORIGINAL_IMAGE_ESTIMATE_CACHE_SIZE.
// The dimension estimate is a pure function of the data URL, so a small bounded
// cache keeps repeated history accounting from decoding the same payload again.
const originalImageEstimateCacheSize = 32

// approxImageBytesPerToken mirrors Rust approx_bytes_for_tokens: one estimated
// token is charged four bytes.
const approxImageBytesPerToken = 4

// imageDetailOriginal reports whether one image reference asked for `original`
// detail (Rust ImageDetail::Original). Any other value, including empty,
// keeps the resized-image estimate.
func imageDetailOriginal(detail string) bool {
	return strings.EqualFold(strings.TrimSpace(detail), "original")
}

// EstimateImageReferenceBytes mirrors Rust estimate_image_reference_bytes
// (#54776): an inline `original` image is charged from its measured dimensions,
// a file-backed reference cannot expose dimensions and reserves the maximum
// patch count, and every other reference keeps the fixed resized estimate.
func EstimateImageReferenceBytes(imageURL string, fileID string, detail string) int64 {
	if strings.TrimSpace(fileID) == "" {
		return EstimateInlineImageBytes(imageURL, detail)
	}
	if imageDetailOriginal(detail) {
		return originalImageMaxPatches * approxImageBytesPerToken
	}
	return resizedImageBytesEstimate
}

// EstimateInlineImageBytes mirrors Rust estimate_image_bytes: only an
// `original` detail data URL is measured, and anything the estimator cannot read
// (non-base64 URL, undecodable payload, unknown format) falls back to the fixed
// resized-image estimate, exactly like Rust's unwrap_or(RESIZED_IMAGE_BYTES_ESTIMATE).
func EstimateInlineImageBytes(imageURL string, detail string) int64 {
	if !imageDetailOriginal(detail) {
		return resizedImageBytesEstimate
	}
	if bytes, ok := estimateOriginalImageBytes(imageURL); ok {
		return bytes
	}
	return resizedImageBytesEstimate
}

// imageEstimate is one cached estimator result; ok=false records a payload the
// estimator refused so repeated accounting stays cheap.
type imageEstimate struct {
	bytes int64
	ok    bool
}

var originalImageEstimates = struct {
	mu      sync.Mutex
	order   [][sha256.Size]byte
	entries map[[sha256.Size]byte]imageEstimate
}{entries: map[[sha256.Size]byte]imageEstimate{}}

// estimateOriginalImageBytes mirrors Rust estimate_original_image_bytes: decode
// the inline payload, read only its dimensions, and charge one token per 32x32
// patch capped at ORIGINAL_IMAGE_MAX_PATCHES.
func estimateOriginalImageBytes(imageURL string) (int64, bool) {
	key := sha256.Sum256([]byte(imageURL))
	originalImageEstimates.mu.Lock()
	cached, hit := originalImageEstimates.entries[key]
	originalImageEstimates.mu.Unlock()
	if hit {
		return cached.bytes, cached.ok
	}
	estimate := imageEstimate{}
	if payload, ok := parseBase64ImageDataURL(imageURL); ok {
		if raw, err := base64.StdEncoding.DecodeString(payload); err == nil {
			if config, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil &&
				config.Width > 0 && config.Height > 0 {
				estimate = imageEstimate{bytes: originalImagePatchBytes(int64(config.Width), int64(config.Height)), ok: true}
			}
		}
	}
	originalImageEstimates.mu.Lock()
	if _, exists := originalImageEstimates.entries[key]; !exists {
		for len(originalImageEstimates.order) >= originalImageEstimateCacheSize {
			oldest := originalImageEstimates.order[0]
			originalImageEstimates.order = originalImageEstimates.order[1:]
			delete(originalImageEstimates.entries, oldest)
		}
		originalImageEstimates.order = append(originalImageEstimates.order, key)
		originalImageEstimates.entries[key] = estimate
	}
	originalImageEstimates.mu.Unlock()
	return estimate.bytes, estimate.ok
}

// originalImagePatchBytes turns measured dimensions into the charged bytes:
// ceil(width/32) * ceil(height/32) patches, capped, at four bytes per patch.
func originalImagePatchBytes(width int64, height int64) int64 {
	patch := int64(originalImagePatchSize)
	wide := (width + patch - 1) / patch
	high := (height + patch - 1) / patch
	patches := wide * high
	if patches <= 0 {
		return 0
	}
	if patches > originalImageMaxPatches {
		patches = originalImageMaxPatches
	}
	return patches * approxImageBytesPerToken
}

// parseBase64ImageDataURL mirrors Rust parse_base64_image_data_url: only an
// `image/*;base64,` data URL can be measured, and the media type is parsed
// without decoding so the estimator stays cheap.
func parseBase64ImageDataURL(url string) (string, bool) {
	if len(url) < len("data:") || !strings.EqualFold(url[:len("data:")], "data:") {
		return "", false
	}
	comma := strings.IndexByte(url, ',')
	if comma < 0 {
		return "", false
	}
	metadata := url[len("data:"):comma]
	payload := url[comma+1:]
	parts := strings.Split(metadata, ";")
	mimeType := parts[0]
	hasBase64Marker := false
	for _, part := range parts[1:] {
		if strings.EqualFold(part, "base64") {
			hasBase64Marker = true
		}
	}
	if len(mimeType) < len("image/") || !strings.EqualFold(mimeType[:len("image/")], "image/") {
		return "", false
	}
	if !hasBase64Marker {
		return "", false
	}
	return payload, true
}

func ApproxTokenCount(text string) int64 {
	return ApproxTokensFromBytes(int64(len(text)))
}

func ApproxTokensFromBytes(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return (bytes + 3) / 4
}

type insertion struct {
	Index int
	Item  HistoryItem
}

func isUserTurnBoundary(item *HistoryItem) bool {
	return item != nil && item.Kind == eventmap.ResponseMessage && item.Role == "user" && !eventmap.IsContextualUserMessageContent(item.Content)
}

func userTurnPositions(items []HistoryItem) []int {
	out := make([]int, 0)
	for i := range items {
		if isUserTurnBoundary(&items[i]) {
			out = append(out, i)
		}
	}
	return out
}

func removeCorrespondingFor(items *[]HistoryItem, removed *HistoryItem) {
	if items == nil || removed == nil {
		return
	}
	if key, ok := callPairKey(removed); ok {
		removeFirstMatching(items, func(candidate *HistoryItem) bool {
			candidateKey, ok := outputPairKey(candidate)
			return ok && candidateKey == key
		})
		return
	}
	key, ok := outputPairKey(removed)
	if !ok {
		return
	}
	// If both share an ID, a function output belongs to the function call first
	// (Rust #66636).
	if key.kind == toolPairFunction {
		for index := range *items {
			candidate := &(*items)[index]
			if candidate.Kind == eventmap.ResponseOther && candidate.WebSearchAction == "function_call" && candidate.ID == key.id {
				*items = append((*items)[:index], (*items)[index+1:]...)
				return
			}
		}
	}
	removeFirstMatching(items, func(candidate *HistoryItem) bool {
		candidateKey, ok := callPairKey(candidate)
		return ok && candidateKey == key
	})
}

func removeFirstMatching(items *[]HistoryItem, match func(*HistoryItem) bool) {
	for i := range *items {
		if match(&(*items)[i]) {
			*items = append((*items)[:i], (*items)[i+1:]...)
			return
		}
	}
}

func replaceImagesInContent(content []eventmap.ContentItem, kinds []string, placeholder string) bool {
	replaced := false
	for i := range content {
		if content[i].Kind == eventmap.ContentInputImage {
			content[i] = eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: placeholder}
			if i < len(kinds) {
				kinds[i] = UnsupportedImageKind
			}
			replaced = true
		}
	}
	return replaced
}

func replaceAudioInContent(content []eventmap.ContentItem, kinds []string, placeholder string) bool {
	replaced := false
	for i := range content {
		if content[i].Kind == eventmap.ContentInputAudio {
			content[i] = eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: placeholder}
			if i < len(kinds) {
				kinds[i] = UnsupportedAudioKind
			}
			replaced = true
		}
	}
	return replaced
}

func cloneItems(items []HistoryItem) []HistoryItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]HistoryItem, len(items))
	for i := range items {
		out[i] = cloneItem(items[i])
	}
	return out
}

func cloneItem(item HistoryItem) HistoryItem {
	cloned := item
	cloned.Content = append([]eventmap.ContentItem(nil), item.Content...)
	cloned.ContentItemKinds = append([]string(nil), item.ContentItemKinds...)
	cloned.Summary = append([]string(nil), item.Summary...)
	cloned.RawContent = append([]string(nil), item.RawContent...)
	return cloned
}
