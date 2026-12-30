package compact

import (
	"encoding/json"
	"strings"

	"codex_go/audioutil"
)

const (
	// MaxHydratedAudioBytes is Rust compact_audio.rs's 64 MiB decoded PCM16
	// aggregate budget for one Responses request.
	MaxHydratedAudioBytes uint64 = 64 * 1024 * 1024
	// AudioOmittedPlaceholder replaces an emptied tool output after budget edits.
	AudioOmittedPlaceholder = "[Audio omitted to fit the combined audio limit.]"
	// CombinedAudioAutomaticCompactionDisabled is the terminal error text used
	// when a committed trim is needed but the thread forbids auto compaction.
	CombinedAudioAutomaticCompactionDisabled = "The combined audio input is too large and automatic compaction is disabled."
)

// AudioEdits maps one source history item to the content-part indices evicted.
// Addressing source indices (rather than projected request indices) keeps
// unavailable or projected placeholders out of durable history.
type AudioEdits map[int][]int

// AudioBudgetExceededError reports that the audited input still requires a trim.
type AudioBudgetExceededError struct {
	Message string
}

func (e *AudioBudgetExceededError) Error() string {
	if e == nil || e.Message == "" {
		return CombinedAudioAutomaticCompactionDisabled
	}
	return e.Message
}

// ResponsesSamples returns the decoded 24 kHz mono sample count for audio.
// Unmeasured or zero-length audio reserves the full 20-minute allowance,
// matching Rust FileAudioDurations::responses_samples. Measured durations are
// deliberately not clamped: a recording longer than the provider limit must
// remain identifiable as RecordingTooLong.
func (d FileAudioDurations) ResponsesSamples(part ContentPart) uint64 {
	if strings.TrimSpace(part.AudioURL) != "" {
		if samples, ok := audioutil.AudioSampleCount(part.AudioURL); ok && samples > 0 {
			return samples
		}
		return audioutil.MaxResponsesAudioSamples
	}
	if strings.TrimSpace(part.FileID) != "" {
		if seconds, ok := d[strings.TrimSpace(part.FileID)]; ok && seconds > 0 {
			// Rust computes ceil(duration.as_nanos() * 24000 / 1e9) with u128.
			// Float64 seconds are exact enough through the 20-minute cap; guard
			// against overflow/NaN and round up once after scaling.
			ticks := seconds * float64(audioutil.ResponsesSampleRate)
			if ticks < 1 {
				ticks = 1
			}
			samples := uint64(ticks)
			if float64(samples) < ticks {
				samples++
			}
			return samples
		}
		return audioutil.MaxResponsesAudioSamples
	}
	return audioutil.MaxResponsesAudioSamples
}

// requiredForTurn mirrors Rust required_for_turn: current-turn user messages and
// unsampled tool results must reach the provider together, while older history
// is eligible for eviction.
func requiredForTurn(item Item, turnStart uint64, sampled uint64) bool {
	if item.HistorySequence == 0 {
		return true
	}
	return item.HistorySequence > turnStart && (strings.EqualFold(strings.TrimSpace(item.Type), "message") || item.HistorySequence > sampled)
}

// ExcessAudio returns projected part indices per item. It mirrors Rust
// compact_audio::excess_audio: reserve required items first, then keep newer
// optional audio until the shared 64 MiB decoded budget is exhausted. The first
// optional recording may survive even when it alone exceeds the budget because
// provider validation owns that decision.
func ExcessAudio(items []Item, durations FileAudioDurations, required func(int) bool) AudioEdits {
	remaining := MaxHydratedAudioBytes
	edits := AudioEdits{}
	for _, reserve := range []bool{true, false} {
		for itemIndex := len(items) - 1; itemIndex >= 0; itemIndex-- {
			if required(itemIndex) != reserve {
				continue
			}
			parts := contentPartsForItem(items[itemIndex])
			audio := audioIndicesInParts(parts)
			for i := len(audio) - 1; i >= 0; i-- {
				partIndex := audio[i]
				cost := durations.ResponsesSamples(parts[partIndex]) * 2
				// A lone recording is subject to the provider's own validation.
				if reserve || remaining == MaxHydratedAudioBytes || cost <= remaining {
					if cost >= remaining {
						remaining = 0
					} else {
						remaining -= cost
					}
				} else {
					edits[itemIndex] = append(edits[itemIndex], partIndex)
				}
			}
		}
	}
	return edits
}

func audioIndicesInParts(parts []ContentPart) []int {
	indices := make([]int, 0, 1)
	for i, part := range parts {
		kind := retainedContentPartKind(part)
		if kind == "input_audio" || kind == "audio" {
			indices = append(indices, i)
		}
	}
	return indices
}

// audioPartIndices returns content/audio indices for a message or tool output.
func audioPartIndices(item Item) []int {
	return audioIndicesInParts(contentPartsForItem(item))
}

// ContentPartsFromValue decodes a JSON-like content array into ContentParts.
func ContentPartsFromValue(value any) []ContentPart { return contentPartsFromValue(value) }

func contentPartsFromValue(value any) []ContentPart {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var raw []map[string]any
	if json.Unmarshal(encoded, &raw) != nil {
		return nil
	}
	out := make([]ContentPart, 0, len(raw))
	for _, part := range raw {
		if part == nil {
			continue
		}
		entry := ContentPart{
			Type:     stringFromAnyValue(part["type"]),
			Text:     stringFromAnyValue(part["text"]),
			ImageURL: firstNonEmptyStringValue(part["image_url"], part["imageUrl"]),
			FileID:   firstNonEmptyStringValue(part["file_id"], part["fileId"]),
			AudioURL: firstNonEmptyStringValue(part["audio_url"], part["audioUrl"]),
		}
		if detail := firstNonEmptyStringValue(part["detail"]); detail != "" {
			value := detail
			entry.Detail = &value
		}
		out = append(out, entry)
	}
	return out
}

func stringFromAnyValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func firstNonEmptyStringValue(values ...any) string {
	for _, value := range values {
		if text := stringFromAnyValue(value); strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

// RequestExceedsAudioBudget reports whether a projected history would exceed the
// aggregate decoded audio budget on its own.
func RequestExceedsAudioBudget(items []Item, durations FileAudioDurations) bool {
	return len(ExcessAudio(items, durations, func(int) bool { return false })) > 0
}

// AudioTrim is a plan that addresses exact source history item/part indices.
type AudioTrim struct {
	Edits AudioEdits
}

type audioClip struct {
	itemIndex int
	partIndex int
	sequence  uint64
	audio     ContentPart
}

// PlanAudioTrim maps projected request evictions back to the exact source
// history occurrences. Clips are matched by (history sequence, audio reference)
// in source order, so projection-hidden attachments and duplicate bytes never
// shift later occurrences. Items without a history sequence fail closed.
func PlanAudioTrim(history []Item, prompt []Item, durations FileAudioDurations, turnStart uint64) (*AudioTrim, bool) {
	sampled := compactMaxSampledThrough(history)
	projected := ExcessAudio(prompt, durations, func(i int) bool {
		return requiredForTurn(prompt[i], turnStart, sampled)
	})
	if len(projected) == 0 {
		return nil, false
	}
	sources := make([]audioClip, 0, len(history))
	for i := range history {
		parts := contentPartsForItem(history[i])
		for _, partIndex := range audioIndicesInParts(parts) {
			sources = append(sources, audioClip{
				itemIndex: i,
				partIndex: partIndex,
				sequence:  history[i].HistorySequence,
				audio:     parts[partIndex],
			})
		}
	}
	edits := AudioEdits{}
	for i := range prompt {
		parts := contentPartsForItem(prompt[i])
		audioParts := audioIndicesInParts(parts)
		// Rust locate_clips only requires history_sequence for items that
		// actually carry audio. Ordinary context/developer/tool-context items
		// without a sequence must not fail the whole audio budget plan.
		if len(audioParts) == 0 {
			continue
		}
		seq := prompt[i].HistorySequence
		if seq == 0 {
			return nil, false
		}
		for _, projectedPart := range audioParts {
			audio := parts[projectedPart]
			match := -1
			for j := range sources {
				source := sources[j]
				if source.sequence == 0 {
					continue
				}
				if source.sequence == seq && sameAudioReference(source.audio, audio) {
					match = j
					break
				}
			}
			if match < 0 {
				return nil, false
			}
			source := sources[match]
			// Consume the located source clip so a duplicate occurrence finds
			// the next matching slot instead of the first one again.
			sources = append(sources[:match], sources[match+1:]...)
			if containsInt(projected[i], projectedPart) {
				edits[source.itemIndex] = append(edits[source.itemIndex], source.partIndex)
			}
		}
	}
	if len(edits) == 0 {
		return nil, false
	}
	return &AudioTrim{Edits: edits}, true
}

func sameAudioReference(left ContentPart, right ContentPart) bool {
	if retainedContentPartKind(left) != retainedContentPartKind(right) {
		return false
	}
	leftAudio := strings.TrimSpace(left.AudioURL)
	rightAudio := strings.TrimSpace(right.AudioURL)
	leftFile := strings.TrimSpace(left.FileID)
	rightFile := strings.TrimSpace(right.FileID)
	return leftAudio == rightAudio && leftFile == rightFile
}

func compactMaxSampledThrough(items []Item) uint64 {
	var sampled uint64
	for i := range items {
		if items[i].SampledThroughSequence > sampled {
			sampled = items[i].SampledThroughSequence
		}
	}
	return sampled
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// ApplyAudioEdits applies an audio budget plan to a cloned history. It handles
// media wrapper labels, empty messages/tool outputs, positional inline
// transcripts, reasoning after the first edit, and retained-source incompleteness.
func ApplyAudioEdits(items []Item, edits AudioEdits) []Item {
	if len(edits) == 0 {
		return items
	}
	firstEdit := len(items)
	for itemIndex := range edits {
		if itemIndex < firstEdit {
			firstEdit = itemIndex
		}
	}
	out := make([]Item, 0, len(items))
	for i := range items {
		item := items[i]
		if i > firstEdit && strings.EqualFold(strings.TrimSpace(item.Type), "reasoning") {
			continue
		}
		partsToRemove := edits[i]
		if len(partsToRemove) == 0 {
			out = append(out, item)
			continue
		}
		parts := contentPartsForItem(item)
		// Match inline-only transcript slots to source audio slots before the
		// part indices change. File audio has no inline slot.
		if metadata := itemHarnessMetadata(item); metadata != nil {
			if slots, ok := inlineAudioTranscriptSlots(metadata[InlineAudioTranscriptsMetadataKey]); ok {
				kept := make([]any, 0, len(slots))
				inlineIndex := 0
				for partIndex, part := range parts {
					kind := retainedContentPartKind(part)
					if kind != "input_audio" && kind != "audio" {
						continue
					}
					if strings.TrimSpace(part.AudioURL) == "" {
						continue
					}
					if inlineIndex < len(slots) && !containsInt(partsToRemove, partIndex) {
						kept = append(kept, slots[inlineIndex])
					}
					inlineIndex++
				}
				writeItemHarnessMetadataKey(&item, InlineAudioTranscriptsMetadataKey, kept)
			}
		}
		remove := map[int]bool{}
		for _, p := range partsToRemove {
			remove[p] = true
		}
		var keptParts []ContentPart
		if len(item.Content) > 0 {
			keptParts = removeAudioPartsWithLabels(item.Content, remove)
			item.Content = keptParts
		} else if raw, ok := item.Data["content_items"]; ok && raw != nil {
			keptParts = removeAudioPartsWithLabels(contentPartsFromValue(raw), remove)
			item.Data = cloneItemData(item.Data)
			item.Data["content_items"] = contentPartsToSlice(keptParts)
		} else if output, ok := item.Data["output"]; ok && output != nil && len(contentPartsFromValue(output)) > 0 {
			keptParts = removeAudioPartsWithLabels(contentPartsFromValue(output), remove)
			item.Data = cloneItemData(item.Data)
			item.Data["output"] = contentPartsToSlice(keptParts)
		} else {
			keptParts = removeAudioPartsWithLabels(parts, remove)
		}
		if strings.EqualFold(strings.TrimSpace(item.Type), "message") {
			if len(keptParts) == 0 {
				continue
			}
			// A budgeted message invalidates encrypted content (top-level).
			item.Data = clearTopLevelEncryptedContent(item.Data)
			item.Raw = clearRawEncryptedContent(item.Raw)
			if len(item.Data) == 0 {
				item.Data = nil
			}
		} else if isToolOutputType(item.Type) {
			if len(keptParts) == 0 {
				item.Data = cloneItemData(item.Data)
				if item.Data == nil {
					item.Data = map[string]any{}
				}
				placeholder := []any{map[string]any{"type": "input_text", "text": AudioOmittedPlaceholder}}
				if _, hasOutput := item.Data["output"]; hasOutput {
					if _, hasItems := item.Data["content_items"]; !hasItems {
						item.Data["output"] = placeholder
					}
				}
				if _, hasItems := item.Data["content_items"]; hasItems {
					item.Data["content_items"] = placeholder
				} else if _, hasOutput := item.Data["output"]; !hasOutput {
					item.Data["content_items"] = placeholder
				}
				item.Content = nil
				item.Text = AudioOmittedPlaceholder
			}
		}
		updateEditedItemRawAndKinds(&item, keptParts, isMessageType(item.Type))
		RetainReferencedAudioTranscripts(&item)
		markRetainedSourcesIncomplete(&item)
		out = append(out, item)
	}
	return out
}

func isMessageType(itemType string) bool {
	return strings.EqualFold(strings.TrimSpace(itemType), "message")
}

func isToolOutputType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "function_call_output", "custom_tool_call_output", "tool_output":
		return true
	default:
		return false
	}
}

func contentPartsForItem(item Item) []ContentPart {
	if len(item.Content) > 0 {
		return item.Content
	}
	if raw, ok := item.Data["content_items"]; ok && raw != nil {
		if parts := contentPartsFromValue(raw); len(parts) > 0 {
			return parts
		}
	}
	if output, ok := item.Data["output"]; ok && output != nil {
		if parts := contentPartsFromValue(output); len(parts) > 0 {
			return parts
		}
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			// Rollout wrappers occasionally nest the response item.
			if nested, ok := object["item"].(map[string]any); ok && nested != nil {
				object = nested
			}
			switch strings.ToLower(strings.TrimSpace(item.Type)) {
			case "message", "":
				if content, ok := object["content"]; ok {
					if parts := contentPartsFromValue(content); len(parts) > 0 {
						return parts
					}
				}
			}
			if output, ok := object["output"]; ok {
				if parts := contentPartsFromValue(output); len(parts) > 0 {
					return parts
				}
			}
			if content, ok := object["content"]; ok && len(item.Type) > 0 {
				if parts := contentPartsFromValue(content); len(parts) > 0 {
					return parts
				}
			}
		}
	}
	return nil
}

// ContentPartsForItem exposes the model-visible content view used by the audio
// budget for hosts that need the same Raw/Data fallback.
func ContentPartsForItem(item Item) []ContentPart { return contentPartsForItem(item) }

func removeAudioPartsWithLabels(parts []ContentPart, remove map[int]bool) []ContentPart {
	removeSet := map[int]bool{}
	for index := range remove {
		if index < 0 || index >= len(parts) {
			continue
		}
		removeSet[index] = true
		if index > 0 && isRetainedMediaOpenLabel(parts[index-1], parts[index]) {
			removeSet[index-1] = true
		}
		if index+1 < len(parts) && isRetainedMediaCloseLabel(parts[index+1], parts[index]) {
			removeSet[index+1] = true
		}
	}
	out := make([]ContentPart, 0, len(parts))
	for i, part := range parts {
		if !removeSet[i] {
			out = append(out, part)
		}
	}
	return out
}

func contentPartsToSlice(parts []ContentPart) []any {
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

func clearTopLevelEncryptedContent(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	cloned := cloneItemData(data)
	delete(cloned, "encrypted_content")
	delete(cloned, "encryptedContent")
	return cloned
}

func clearRawEncryptedContent(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil {
		return raw
	}
	if _, ok := object["encrypted_content"]; !ok {
		if _, ok := object["encryptedContent"]; !ok {
			return raw
		}
	}
	delete(object, "encrypted_content")
	delete(object, "encryptedContent")
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil
	}
	return encoded
}

// updateEditedItemRawAndKinds keeps the recorded wire payload and positional
// metadata consistent after an edit. Replay prefers Raw over reconstructed
// fields, so leaving the old payload would silently bring removed audio back.
func updateEditedItemRawAndKinds(item *Item, kept []ContentPart, message bool) {
	if item == nil {
		return
	}
	if len(item.Raw) > 0 && message {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			if _, ok := object["content"]; ok {
				object["content"] = contentPartsToSlice(kept)
				if updated, err := json.Marshal(object); err == nil {
					item.Raw = updated
				} else {
					item.Raw = nil
				}
			} else if _, ok := object["output"]; ok && isToolOutputType(item.Type) {
				object["output"] = contentPartsToSlice(kept)
				if updated, err := json.Marshal(object); err == nil {
					item.Raw = updated
				} else {
					item.Raw = nil
				}
			}
		}
	} else if len(item.Raw) > 0 && isToolOutputType(item.Type) {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			if _, ok := object["output"]; ok {
				if len(kept) == 0 {
					object["output"] = AudioOmittedPlaceholder
				} else {
					object["output"] = contentPartsToSlice(kept)
				}
				if updated, err := json.Marshal(object); err == nil {
					item.Raw = updated
				} else {
					item.Raw = nil
				}
			}
		}
	}
	if message {
		item.Text = retainedMessageText(kept)
	}
	if item.Data != nil {
		if _, ok := item.Data["output"]; ok && isToolOutputType(item.Type) {
			item.Data = cloneItemData(item.Data)
			if len(kept) == 0 {
				item.Data["output"] = AudioOmittedPlaceholder
			} else {
				item.Data["output"] = contentPartsToSlice(kept)
			}
		}
		if _, ok := item.Data["content_item_kinds"]; ok {
			item.Data["content_item_kinds"] = retainedContentItemKinds(kept)
		}
		if passthrough, ok := item.Data["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
			if _, ok := passthrough["content_item_kinds"]; ok {
				cloned := cloneItemData(passthrough)
				cloned["content_item_kinds"] = retainedContentItemKinds(kept)
				item.Data = cloneItemData(item.Data)
				item.Data["internal_chat_message_metadata_passthrough"] = cloned
			}
		}
	}
}

// AudioPartsForItem returns the content/audio indices for a compact item.
func AudioPartsForItem(item Item) []int { return audioPartIndices(item) }

// IsRequiredForTurn exposes required_for_turn for host retry planning.
func IsRequiredForTurn(item Item, turnStart uint64, sampled uint64) bool {
	return requiredForTurn(item, turnStart, sampled)
}

// MaxSampledThrough returns the highest sampled-through history sequence.
func MaxSampledThrough(items []Item) uint64 {
	return compactMaxSampledThrough(items)
}

// AudioPartAt returns the content part at an audio index, including tool
// outputs whose structured content lives in Data["content_items"].
func AudioPartAt(item Item, index int) (ContentPart, bool) {
	parts := contentPartsForItem(item)
	if index < 0 || index >= len(parts) {
		return ContentPart{}, false
	}
	return parts[index], true
}
