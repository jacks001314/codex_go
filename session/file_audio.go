package session

import (
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"codex_go/attachmentstore"
	"codex_go/audioutil"
	"codex_go/utils"
)

const (
	toolAudioBudgetApplied                 = "tool_audio_budget_applied"
	fileAudioTranscriptsMetadataKey        = "file_audio_transcripts"
	omittedToolAudioTranscriptsMetadataKey = "omitted_tool_audio_transcripts"
	// maxToolTranscriptBytes bounds durable source text per result independently
	// of Guardian's per-entry review budget (Rust #66512
	// MAX_TOOL_TRANSCRIPT_BYTES).
	maxToolTranscriptBytes     = 64 * 1024
	toolAudioTranscriptOmitted = "audio content omitted because its transcript is unavailable"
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

// PreparedToolAudioClip is one inline recording that survived the history
// budget, keyed by the content-part index it occupies in the prepared result.
type PreparedToolAudioClip struct {
	Index int
	Clip  audioutil.InlineAudio
}

// PreparedToolAudio reports what one preparation pass left behind: the clips
// now resident behind the attachment store, and, per input item, the surviving
// inline recordings a host transcriber may still resolve (Rust #66512
// `file_audio::prepare_new_item`).
type PreparedToolAudio struct {
	FileIDs []string
	Inline  [][]PreparedToolAudioClip
}

// PrepareFileBackedToolAudio validates and budgets fresh inline tool audio
// before persistence, mirroring Rust #61394 `file_audio::prepare_new_item`.
// Items are mutated in place. A non-nil store also uploads every retained clip
// so history carries durable file references; without a store the recordings
// stay inline, which is what an eligible host transcriber needs.
func PrepareFileBackedToolAudio(items []Item, store attachmentstore.Store, threadID string, ephemeral bool, defaultTokenLimit int) PreparedToolAudio {
	prepared := PreparedToolAudio{Inline: make([][]PreparedToolAudioClip, len(items))}
	if len(items) == 0 {
		return prepared
	}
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
		admitted := utils.TruncateMeasuredFunctionOutputPartsWithData(measureToolAudioParts(parts), utils.TokensPolicy(limit))
		repairLimit := toolAudioRepairLimit(admitted, limit, producerBounded && !explicit)
		replacedWithText := false
		if store != nil {
			for j := range admitted {
				part := &admitted[j].Item
				clip := admitted[j].Data
				if part.Kind != utils.ContentInputAudio || strings.TrimSpace(part.FileID) != "" || clip == nil {
					continue
				}
				admitted[j].Data = nil
				replacement, fallback := storeToolAudioClip(store, threadID, ephemeral, *clip, part.AudioURL)
				*part = replacement
				if part.Kind == utils.ContentInputText {
					admitted[j].AudioTokens = 0
					replacedWithText = true
					continue
				}
				admitted[j].Data = fallback
			}
		}
		if replacedWithText {
			admitted = utils.TruncateMeasuredFunctionOutputPartsWithData(admitted, utils.TokensPolicy(repairLimit))
		}
		output := make([]utils.FunctionCallOutputContentItem, 0, len(admitted))
		clips := make([]PreparedToolAudioClip, 0, 2)
		for j := range admitted {
			if clip := admitted[j].Data; clip != nil {
				// Storage can fall back to an inline URL after consuming its bytes;
				// a missing payload must never shift a later recording into this
				// slot.
				clips = append(clips, PreparedToolAudioClip{Index: len(output), Clip: *clip})
			}
			part := admitted[j].Item
			if id := strings.TrimSpace(part.FileID); id != "" && !seen[id] {
				seen[id] = true
				prepared.FileIDs = append(prepared.FileIDs, id)
			}
			output = append(output, part)
		}
		item.Data["content_items"] = historyContentItemsValue(output)
		applyPreparedToolAudioLimit(item, limit, explicit, true)
		if len(clips) > 0 {
			prepared.Inline[i] = clips
		}
	}
	return prepared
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

// CaptureToolAudioTranscripts pairs prepared tool recordings with completed
// transcripts at the durable history boundary (Rust #66512
// `capture_tool_audio`). inline carries, per item position, the transcripts
// resolved for the surviving inline recordings keyed by content-part index.
// Each result receives one 64KB source-text budget shared by its recordings: a
// call-attributed result drops any recording without a transcript and appends
// one diagnostic without displacing siblings, while a standalone named result
// may keep the recording without evidence.
func CaptureToolAudioTranscripts(items []Item, provider AudioTranscriptProvider, inline []map[int]string) {
	// A non-nil inline slice means the host was eligible to transcribe this
	// batch, so the positional slots are recorded even when no lookup exists.
	if provider == nil && inline == nil {
		return
	}
	lookup := provider
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	for i := range items {
		var resolved map[int]string
		if i < len(inline) {
			resolved = inline[i]
		}
		captureToolAudioTranscript(&items[i], lookup, resolved)
	}
}

func captureToolAudioTranscript(item *Item, provider AudioTranscriptProvider, inline map[int]string) {
	if item == nil || !isFunctionOrCustomToolOutput(item) || item.Data == nil {
		return
	}
	requireTranscript, ok := toolAudioTranscriptRequirement(item)
	if !ok {
		return
	}
	parts, ok := historyContentItemsFromValue(item.Data["content_items"])
	if !ok {
		return
	}
	audioParts := 0
	for _, part := range parts {
		if part.Kind == utils.ContentInputAudio {
			audioParts++
		}
	}
	if audioParts == 0 {
		// Rust `checked_div(0)` returns before touching the sidecar, so a result
		// without recordings keeps the metadata it already carried.
		return
	}
	bytesPerClip := maxToolTranscriptBytes / audioParts
	metadata := harnessMetadata(item.Data)
	preloaded := transcriptMap(metadata[fileAudioTranscriptsMetadataKey])
	preloadedOmissions := transcriptSet(metadata[omittedToolAudioTranscriptsMetadataKey])
	transcripts := map[string]string{}
	omitted := map[string]bool{}
	// Slots stay positional over the retained inline recordings, in content
	// order. A null slot marks a recording Guardian must treat as unavailable.
	slots := make([]any, 0, audioParts)
	kept := make([]utils.FunctionCallOutputContentItem, 0, len(parts)+1)
	dropped := false
	for index, part := range parts {
		if part.Kind != utils.ContentInputAudio {
			kept = append(kept, part)
			continue
		}
		fileID := strings.TrimSpace(part.FileID)
		if fileID == "" {
			text, resolved := inline[index]
			if !resolved && requireTranscript {
				dropped = true
				continue
			}
			slot := any(nil)
			if resolved {
				if stored, keep := storedToolTranscript(text, bytesPerClip); keep {
					slot = stored
				}
			}
			slots = append(slots, slot)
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
				dropped = true
				continue
			}
			kept = append(kept, part)
			continue
		}
		if stored, keep := storedToolTranscript(text, bytesPerClip); keep {
			transcripts[fileID] = stored
		} else {
			omitted[fileID] = true
		}
		kept = append(kept, part)
	}
	writeToolAudioHarnessMetadata(item, transcripts, omitted, slots)
	if !dropped {
		return
	}
	// As with output truncation notices, append one bounded diagnostic after
	// admission, so it cannot displace an already admitted sibling.
	if len(kept) == 0 {
		delete(item.Data, "content_items")
		item.Data["output"] = toolAudioTranscriptOmitted
		item.Text = toolAudioTranscriptOmitted
		return
	}
	kept = append(kept, utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioTranscriptOmitted})
	item.Data["content_items"] = historyContentItemsValue(kept)
}

// toolAudioTranscriptRequirement reports whether the result must drop a
// recording without a transcript. Rust requires one for a call-attributed
// function or custom tool output, treats a standalone named result as optional,
// and keeps every other shape out of the evidence path.
func toolAudioTranscriptRequirement(item *Item) (bool, bool) {
	if item == nil {
		return false, false
	}
	callID := strings.TrimSpace(firstNonEmpty(item.CallID, stringValue(item.Data, "call_id")))
	name := strings.TrimSpace(firstNonEmpty(item.Name, stringValue(item.Data, "name")))
	switch {
	case strings.EqualFold(strings.TrimSpace(item.Type), "custom_tool_call_output"):
		return true, true
	case callID != "":
		return true, true
	case name != "":
		return false, true
	default:
		return false, false
	}
}

// storedToolTranscript bounds one durable transcript by the bytes reserved for
// its recording. An excerpt reduced to nothing but the marker is reported as a
// budget omission instead (Rust `stored_transcript`).
func storedToolTranscript(text string, maxBytes int) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return "", true
	}
	if len(text) <= maxBytes {
		return text, true
	}
	excerpt := utils.TruncateMiddleWithMarker(text, maxBytes, "…")
	if trimmed := strings.TrimSpace(excerpt); trimmed == "" || trimmed == "…" {
		return "", false
	}
	return excerpt, true
}

// writeToolAudioHarnessMetadata replaces the three tool-audio evidence keys.
// Rebuilding a result invalidates positional inline slots, so stale entries are
// removed rather than merged.
func writeToolAudioHarnessMetadata(item *Item, transcripts map[string]string, omitted map[string]bool, slots []any) {
	if item == nil {
		return
	}
	metadata := map[string]any{}
	for key, value := range harnessMetadata(item.Data) {
		switch key {
		case fileAudioTranscriptsMetadataKey, omittedToolAudioTranscriptsMetadataKey, InlineAudioTranscriptsMetadataKey:
			continue
		}
		metadata[key] = value
	}
	if len(transcripts) > 0 {
		metadata[fileAudioTranscriptsMetadataKey] = transcripts
	}
	if len(omitted) > 0 {
		ids := make([]string, 0, len(omitted))
		for fileID := range omitted {
			ids = append(ids, fileID)
		}
		sort.Strings(ids)
		metadata[omittedToolAudioTranscriptsMetadataKey] = ids
	}
	if len(slots) > 0 {
		metadata[InlineAudioTranscriptsMetadataKey] = slots
	}
	writeHistoryHarnessMetadata(item, metadata)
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

// measureToolAudioParts validates and measures each part once, keeping the
// decoded bytes of every surviving recording for a later transcription (Rust
// `admit_tool_audio`).
func measureToolAudioParts(parts []utils.FunctionCallOutputContentItem) []utils.MeasuredFunctionOutputPartWithData[*audioutil.InlineAudio] {
	measured := make([]utils.MeasuredFunctionOutputPartWithData[*audioutil.InlineAudio], len(parts))
	for i := range parts {
		charge := 0
		var clip *audioutil.InlineAudio
		if parts[i].Kind == utils.ContentInputAudio {
			switch {
			case strings.TrimSpace(parts[i].FileID) != "":
				charge = audioutil.EstimateFileAudioTokens(nil)
			case strings.TrimSpace(parts[i].AudioURL) == "":
				parts[i] = utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: audioutil.Placeholder(audioutil.ErrInvalidDataURL)}
			default:
				prepared, err := audioutil.PrepareInlineAudio(strings.TrimSpace(parts[i].AudioURL))
				if err != nil {
					parts[i] = utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: audioutil.Placeholder(err)}
				} else {
					parts[i].AudioURL = prepared.URL
					charge = prepared.TokenCount()
					retained := prepared
					clip = &retained
				}
			}
		}
		measured[i] = utils.MeasuredFunctionOutputPartWithData[*audioutil.InlineAudio]{Item: parts[i], AudioTokens: charge, Data: clip}
	}
	return measured
}

func toolAudioRepairLimit(admitted []utils.MeasuredFunctionOutputPartWithData[*audioutil.InlineAudio], limit int, preserveProducerLimit bool) int {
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

// storeToolAudioClip uploads one admitted recording using the bytes already
// decoded for measurement. The second result carries the recording a
// transcription still needs when storage fell back to an inline URL (Rust
// `tool_audio_after_upload`).
func storeToolAudioClip(store attachmentstore.Store, threadID string, ephemeral bool, clip audioutil.InlineAudio, inlineURL string) (utils.FunctionCallOutputContentItem, *audioutil.InlineAudio) {
	result, err := store.Upload(attachmentstore.UploadRequest{
		ThreadID:  threadID,
		Ephemeral: ephemeral,
		Content:   attachmentstore.ToolAudioUploadContent(clip.MIME, clip.Data),
	})
	if err == nil {
		if fileID := strings.TrimSpace(result.FileID); fileID != "" {
			return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, FileID: fileID}, nil
		}
		retained := audioutil.InlineAudio{
			MIME: clip.MIME,
			Data: result.InlineBytes,
			URL:  audioutil.AudioDataURL(clip.MIME, result.InlineBytes),
		}
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: retained.URL}, &retained
	}
	kind, _ := attachmentstore.KindOf(err)
	switch kind {
	case attachmentstore.ErrorKindBackend:
		slog.Warn("tool audio upload failed; using inline audio", "kind", kind)
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: inlineURL}, &clip
	case attachmentstore.ErrorKindInvalidAttachment:
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioRejectedPlaceholder}, nil
	default:
		slog.Warn("could not store tool audio attachment")
		return utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: toolAudioStoreFailedPlaceholder}, nil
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
