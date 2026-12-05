package session

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"codex_go/attachmentstore"
	"codex_go/audioutil"
	"codex_go/utils"
)

const (
	toolAudioBudgetApplied                 = "tool_audio_budget_applied"
	fileAudioTranscriptsMetadataKey        = "file_audio_transcripts"
	omittedToolAudioTranscriptsMetadataKey = "omitted_tool_audio_transcripts"
	toolAudioTranscriptTokenLimit          = 1_000
	toolAudioTranscriptOmitted             = "audio content omitted because its transcript is unavailable"
)

const (
	toolAudioRejectedPlaceholder    = "audio content omitted because the attachment store rejected the clip"
	toolAudioStoreFailedPlaceholder = "audio content omitted because it could not be stored"
)

// ItemHasInlineToolAudio reports whether item is a function or custom tool
// output carrying at least one inline audio content item. It mirrors the fresh
// result predicate in Rust `file_audio::prepare_new_items`.
func ItemHasInlineToolAudio(item *Item) bool {
	if item == nil || !isFunctionOrCustomToolOutput(item) {
		return false
	}
	parts, ok := historyContentItemsFromValue(item.Data["content_items"])
	if !ok {
		return false
	}
	for _, part := range parts {
		if part.Kind == utils.ContentInputAudio && strings.TrimSpace(part.FileID) == "" {
			return true
		}
	}
	return false
}

func isFunctionOrCustomToolOutput(item *Item) bool {
	if item == nil {
		return false
	}
	switch strings.TrimSpace(item.Type) {
	case "function_call_output", "custom_tool_call_output":
		return true
	case "tool_output":
		return stringValue(item.Metadata, "payloadKind") != "tool_search"
	default:
		return false
	}
}

// PrepareInlineToolAudio canonicalizes fresh inline tool audio and replaces
// clips that cannot be decoded with their placeholder. It mirrors Rust
// `codex_utils_audio::prepare_response_items` for function and custom tool
// outputs, which runs before history truncation whether or not the
// `file_backed_tool_audio` feature is enabled. An invalid clip therefore costs
// only its placeholder text in the history budget.
func PrepareInlineToolAudio(item *Item) {
	if item == nil || !isFunctionOrCustomToolOutput(item) {
		return
	}
	parts, ok := historyContentItemsFromValue(item.Data["content_items"])
	if !ok || len(parts) == 0 {
		return
	}
	changed := false
	for i := range parts {
		part := &parts[i]
		if part.Kind != utils.ContentInputAudio || strings.TrimSpace(part.FileID) != "" {
			continue
		}
		canonical, err := audioutil.PrepareAudioURL(strings.TrimSpace(part.AudioURL))
		if err != nil {
			parts[i] = utils.FunctionCallOutputContentItem{
				Kind: utils.ContentInputText,
				Text: audioutil.Placeholder(err),
			}
			changed = true
			continue
		}
		if canonical != part.AudioURL {
			part.AudioURL = canonical
			changed = true
		}
	}
	if changed {
		item.Data["content_items"] = historyContentItemsValue(parts)
	}
}

// PrepareFileBackedToolAudio uploads fresh inline tool audio through the
// attachment store before persistence, mirroring Rust #61394
// `file_audio::prepare_new_items`. Items are mutated in place. The returned
// file IDs are the clips now resident behind the store, for duration lookup.
func PrepareFileBackedToolAudio(items []Item, store attachmentstore.Store, threadID string, ephemeral bool, defaultTokenLimit int) []string {
	if len(items) == 0 || store == nil {
		return nil
	}
	fileIDs := make([]string, 0, 2)
	seen := map[string]bool{}
	for i := range items {
		item := &items[i]
		if !item.FileBackedToolAudioPending {
			continue
		}
		item.FileBackedToolAudioPending = false
		limit, explicit := historyTruncationTokenLimit(item)
		if !explicit {
			limit = defaultTokenLimit
			if itemPolicy := item.ToolAudioHistoryPolicy; itemPolicy != nil {
				allowance := itemPolicy.WithSerializationAllowance()
				if policyLimit := (&allowance).TokenBudget(); policyLimit > 0 {
					limit = policyLimit
				}
			}
			if limit < 0 {
				limit = 0
			}
		}
		if !ItemHasInlineToolAudio(item) {
			// Validation replaced every clip with its placeholder, so history
			// still bounds the text-only result with the recorded limit. Rust
			// marks the audio-aware budget as applied even here.
			applyPreparedToolAudioLimit(item, limit, explicit, true)
			ApplyHistoryTruncationLimit(item, limit)
			continue
		}
		parts, ok := historyContentItemsFromValue(item.Data["content_items"])
		if !ok {
			applyPreparedToolAudioLimit(item, limit, explicit, false)
			ApplyHistoryTruncationLimit(item, limit)
			continue
		}
		producerBounded := item.ProducerBoundedToolAudio
		measured := measureToolAudioParts(parts)
		admitted := utils.TruncateMeasuredFunctionOutputItems(measured, utils.TokensPolicy(limit))
		repairLimit := toolAudioRepairLimit(admitted, limit, producerBounded && !explicit)
		replacedWithText := false
		for j := range admitted {
			part := &admitted[j].Item
			if part.Kind != utils.ContentInputAudio || strings.TrimSpace(part.FileID) != "" || strings.TrimSpace(part.AudioURL) == "" {
				continue
			}
			*part = storeToolAudio(store, threadID, ephemeral, part.AudioURL)
			if part.Kind == utils.ContentInputText {
				admitted[j].AudioTokens = 0
				replacedWithText = true
				continue
			}
			if id := strings.TrimSpace(part.FileID); id != "" && !seen[id] {
				seen[id] = true
				fileIDs = append(fileIDs, id)
			}
		}
		if replacedWithText {
			admitted = utils.TruncateMeasuredFunctionOutputItems(admitted, utils.TokensPolicy(repairLimit))
		}
		output := make([]utils.FunctionCallOutputContentItem, len(admitted))
		for j := range admitted {
			output[j] = admitted[j].Item
		}
		item.Data["content_items"] = historyContentItemsValue(output)
		applyPreparedToolAudioLimit(item, limit, explicit, true)
	}
	return fileIDs
}

// AudioTranscriptProvider reads a completed host-owned transcript for one
// file-backed audio reference. The bool distinguishes completed silence from a
// cache miss. Hosts preload the transcript before the attachment store returns
// the final file ID (Rust AudioTranscriptProvider, #65817).
type AudioTranscriptProvider func(fileID string) (text string, ok bool)

// ErrIncompleteAudioTranscriptBatch is the admission failure for a host
// transcript cache that lacks a required uploaded-audio entry. The text matches
// Rust #65739 `capture_user_audio` exactly.
var ErrIncompleteAudioTranscriptBatch = errors.New("audio transcript provider returned an incomplete batch")

// CaptureUserAudioTranscripts resolves host-owned transcripts for the uploaded
// audio carried by one admitted user message and stores them in its durable
// harness metadata. Every non-rejected file ID must resolve before the input is
// admitted (Rust #65739 `capture_user_audio`). Rejected uploads are skipped, and
// an existing metadata entry is reused without asking the provider again.
func CaptureUserAudioTranscripts(item *Item, provider AudioTranscriptProvider, rejected map[string]struct{}) error {
	if item == nil || provider == nil {
		return nil
	}
	ids := userAudioFileIDs(item)
	if len(ids) == 0 {
		return nil
	}
	existing := ItemFileAudioTranscripts(item)
	transcripts := make(map[string]string, len(existing)+len(ids))
	for fileID, text := range existing {
		transcripts[fileID] = text
	}
	changed := false
	for _, fileID := range ids {
		if _, skip := rejected[fileID]; skip {
			continue
		}
		if _, cached := transcripts[fileID]; cached {
			continue
		}
		text, ok := provider(fileID)
		if !ok {
			return ErrIncompleteAudioTranscriptBatch
		}
		transcripts[fileID] = text
		changed = true
	}
	if changed {
		mergeHistoryHarnessMetadata(item, map[string]any{fileAudioTranscriptsMetadataKey: transcripts})
	}
	return nil
}

// userAudioFileIDs returns the uploaded file references in a user message's
// content, in recording order. Inline audio carries no durable identity.
func userAudioFileIDs(item *Item) []string {
	if item == nil {
		return nil
	}
	ids := make([]string, 0, 2)
	seen := map[string]bool{}
	for _, part := range item.Content {
		kind := strings.ToLower(strings.TrimSpace(part.Type))
		if kind != "input_audio" && kind != "audio" {
			continue
		}
		fileID := strings.TrimSpace(part.FileID)
		if fileID == "" || strings.TrimSpace(part.AudioURL) != "" || seen[fileID] {
			continue
		}
		seen[fileID] = true
		ids = append(ids, fileID)
	}
	return ids
}

// CaptureToolAudioTranscripts pairs prepared tool recordings with host-owned
// transcripts at the durable history boundary. Each result receives an
// approximate 1,000-token transcript budget. A call-attributed result drops
// audio that has no transcript and appends one diagnostic without displacing
// siblings; a standalone named result may keep the recording without evidence.
func CaptureToolAudioTranscripts(items []Item, provider AudioTranscriptProvider) {
	if provider == nil {
		return
	}
	for i := range items {
		captureToolAudioTranscript(&items[i], provider)
	}
}

func captureToolAudioTranscript(item *Item, provider AudioTranscriptProvider) {
	if item == nil || !isFunctionOrCustomToolOutput(item) || item.Data == nil {
		return
	}
	parts, ok := historyContentItemsFromValue(item.Data["content_items"])
	if !ok || len(parts) == 0 {
		return
	}
	hasAudio := false
	for _, part := range parts {
		if part.Kind == utils.ContentInputAudio {
			hasAudio = true
			break
		}
	}
	if !hasAudio {
		return
	}
	requireTranscript := strings.TrimSpace(item.CallID) != "" ||
		strings.TrimSpace(stringValue(item.Data, "call_id")) != "" ||
		strings.EqualFold(strings.TrimSpace(item.Type), "custom_tool_call_output") ||
		(strings.EqualFold(strings.TrimSpace(item.Type), "tool_output") &&
			!strings.EqualFold(strings.TrimSpace(stringValue(item.Metadata, "payloadKind")), "function"))

	metadata := ItemHarnessMetadata(item)
	preloaded := transcriptMap(metadata[fileAudioTranscriptsMetadataKey])
	preloadedOmissions := transcriptSet(metadata[omittedToolAudioTranscriptsMetadataKey])
	transcripts := map[string]string{}
	omitted := map[string]bool{}
	remaining := toolAudioTranscriptTokenLimit
	kept := make([]utils.FunctionCallOutputContentItem, 0, len(parts)+1)
	removed := false
	for _, part := range parts {
		if part.Kind != utils.ContentInputAudio {
			kept = append(kept, part)
			continue
		}
		fileID := strings.TrimSpace(part.FileID)
		if fileID == "" {
			if requireTranscript {
				removed = true
				continue
			}
			kept = append(kept, part)
			continue
		}
		if _, captured := transcripts[fileID]; captured || omitted[fileID] {
			kept = append(kept, part)
			continue
		}
		if preloadedOmissions[fileID] {
			omitted[fileID] = true
			kept = append(kept, part)
			continue
		}
		text, found := preloaded[fileID]
		if !found {
			text, found = provider(fileID)
		}
		if !found {
			if requireTranscript {
				removed = true
				continue
			}
			kept = append(kept, part)
			continue
		}
		if strings.TrimSpace(text) != "" && utils.ApproxTokenCount(text) > remaining {
			text = utils.TruncateMiddleWithMarker(text, utils.ApproxBytesForTokens(remaining), "…")
			if trimmed := strings.TrimSpace(text); trimmed == "" || trimmed == "…" {
				omitted[fileID] = true
				kept = append(kept, part)
				continue
			}
		}
		remaining -= min(remaining, utils.ApproxTokenCount(text))
		transcripts[fileID] = text
		kept = append(kept, part)
	}
	fields := map[string]any{}
	if len(transcripts) > 0 {
		fields[fileAudioTranscriptsMetadataKey] = transcripts
	}
	if len(omitted) > 0 {
		ids := make([]string, 0, len(omitted))
		for fileID := range omitted {
			ids = append(ids, fileID)
		}
		fields[omittedToolAudioTranscriptsMetadataKey] = ids
	}
	if len(fields) > 0 {
		mergeHistoryHarnessMetadata(item, fields)
	}
	if !removed {
		return
	}
	if len(kept) == 0 {
		delete(item.Data, "content_items")
		item.Data["output"] = toolAudioTranscriptOmitted
		item.Text = toolAudioTranscriptOmitted
		return
	}
	kept = append(kept, utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioTranscriptOmitted})
	item.Data["content_items"] = historyContentItemsValue(kept)
}

func transcriptMap(value any) map[string]string {
	result := map[string]string{}
	switch typed := value.(type) {
	case map[string]string:
		for key, text := range typed {
			result[key] = text
		}
	case map[string]any:
		for key, value := range typed {
			if text, ok := value.(string); ok {
				result[key] = text
			}
		}
	default:
		encoded, err := json.Marshal(value)
		if err == nil {
			_ = json.Unmarshal(encoded, &result)
		}
	}
	return result
}

func transcriptSet(value any) map[string]bool {
	result := map[string]bool{}
	encoded, err := json.Marshal(value)
	if err != nil {
		return result
	}
	var values []string
	if json.Unmarshal(encoded, &values) != nil {
		return result
	}
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result[value] = true
		}
	}
	return result
}

// ItemFileAudioTranscripts returns a copy of the file/transcript evidence in
// an item's durable harness sidecar.
func ItemFileAudioTranscripts(item *Item) map[string]string {
	if item == nil {
		return map[string]string{}
	}
	return transcriptMap(ItemHarnessMetadata(item)[fileAudioTranscriptsMetadataKey])
}

// ItemOmittedToolAudioTranscripts returns the file IDs whose completed tool
// speech exceeded the per-result evidence budget.
func ItemOmittedToolAudioTranscripts(item *Item) map[string]bool {
	if item == nil {
		return map[string]bool{}
	}
	return transcriptSet(ItemHarnessMetadata(item)[omittedToolAudioTranscriptsMetadataKey])
}

// applyPreparedToolAudioLimit records the resolved history limit Rust's record
// step would add and the fact that the audio-aware budget already ran. The
// second flag makes later history builds skip a redundant truncation.
func applyPreparedToolAudioLimit(item *Item, limit int, explicit bool, budgetApplied bool) {
	if item == nil {
		return
	}
	fields := map[string]any{}
	if !explicit && !budgetApplied {
		// Rust's record step only stamps a limit when it had to truncate; an
		// applied audio-aware budget already bounded the body.
		fields[historyTruncationTokenLimitKey] = limit
	}
	if budgetApplied {
		fields[toolAudioBudgetApplied] = true
	}
	if len(fields) > 0 {
		mergeHistoryHarnessMetadata(item, fields)
	}
	item.ToolAudioHistoryPolicy = nil
	item.ProducerBoundedToolAudio = false
}

func measureToolAudioParts(parts []utils.FunctionCallOutputContentItem) []utils.MeasuredFunctionCallOutputContentItem {
	measured := make([]utils.MeasuredFunctionCallOutputContentItem, len(parts))
	for i := range parts {
		charge := 0
		if parts[i].Kind == utils.ContentInputAudio {
			switch {
			case strings.TrimSpace(parts[i].FileID) != "":
				charge = audioutil.EstimateFileAudioTokens(nil)
			case strings.TrimSpace(parts[i].AudioURL) == "":
				parts[i] = utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: audioutil.Placeholder(audioutil.ErrInvalidDataURL)}
			default:
				canonical, tokens, err := audioutil.PrepareAndMeasureInlineAudio(parts[i].AudioURL)
				if err != nil {
					parts[i] = utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: audioutil.Placeholder(err)}
				} else {
					parts[i].AudioURL = canonical
					charge = tokens
				}
			}
		}
		measured[i] = utils.MeasuredFunctionCallOutputContentItem{Item: parts[i], AudioTokens: charge}
	}
	return measured
}

func toolAudioRepairLimit(admitted []utils.MeasuredFunctionCallOutputContentItem, limit int, preserveProducerLimit bool) int {
	if !preserveProducerLimit {
		return limit
	}
	total := 0
	for _, part := range admitted {
		cost := part.AudioTokens
		if part.Item.Kind == utils.ContentInputText {
			cost = utils.ApproxTokenCount(part.Item.Text)
		}
		total += cost
		if total >= limit {
			return limit
		}
	}
	return total
}

func storeToolAudio(store attachmentstore.Store, threadID string, ephemeral bool, inlineURL string) utils.FunctionCallOutputContentItem {
	mime, data, err := audioutil.DecodeAudioURL(inlineURL)
	if err != nil {
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: audioutil.Placeholder(err)}
	}
	result, err := store.Upload(attachmentstore.UploadRequest{
		ThreadID:  threadID,
		Ephemeral: ephemeral,
		Content:   attachmentstore.ToolAudioUploadContent(mime, data),
	})
	if err == nil {
		if fileID := strings.TrimSpace(result.FileID); fileID != "" {
			return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, FileID: fileID}
		}
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: audioutil.AudioDataURL(mime, result.InlineBytes)}
	}
	kind, _ := attachmentstore.KindOf(err)
	switch kind {
	case attachmentstore.ErrorKindBackend:
		slog.Warn("tool audio upload failed; using inline audio", "kind", kind)
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: audioutil.AudioDataURL(mime, data)}
	case attachmentstore.ErrorKindInvalidAttachment:
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioRejectedPlaceholder}
	default:
		slog.Warn("could not store tool audio attachment")
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioStoreFailedPlaceholder}
	}
}

// ItemAudioFileIDs returns uploaded audio file IDs carried by session items,
// including file-backed tool audio in structured output content.
func ItemAudioFileIDs(items []Item) []string {
	ids := make([]string, 0, 2)
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for i := range items {
		item := &items[i]
		for _, part := range item.Content {
			kind := strings.ToLower(strings.TrimSpace(part.Type))
			if (kind == "input_audio" || kind == "audio") && strings.TrimSpace(part.AudioURL) == "" {
				add(part.FileID)
			}
		}
		parts, ok := historyContentItemsFromValue(item.Data["content_items"])
		if !ok {
			continue
		}
		for _, part := range parts {
			if part.Kind == utils.ContentInputAudio && strings.TrimSpace(part.AudioURL) == "" {
				add(part.FileID)
			}
		}
	}
	return ids
}
