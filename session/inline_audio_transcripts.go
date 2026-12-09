package session

// Inline recordings carry no durable file ID, so their speech is captured
// beside the message itself (Rust #66512
// `CodexHarnessMetadata::inline_audio_transcripts`).

import (
	"context"
	"strings"

	"codex_go/audioutil"
	"codex_go/utils"
)

// InlineAudioTranscriptsMetadataKey pairs the retained inline recordings of one
// message, in content order, with their transcripts. A null slot marks a
// recording the host could not transcribe, so Guardian knows speech is missing
// rather than silent. The sidecar never reaches the parent model.
const InlineAudioTranscriptsMetadataKey = "inline_audio_transcripts"

// InlineAudioClip is one validated inline recording ready for transcription.
type InlineAudioClip struct {
	MIME string
	Data []byte
}

// InlineAudioTranscriber transcribes the given recordings in order and returns
// one slot per recording. A nil slot marks a recording it could not transcribe.
type InlineAudioTranscriber func(ctx context.Context, clips []InlineAudioClip) []*string

// ItemHasInlineUserAudio reports whether item is a user message carrying at least
// one inline recording (Rust `ResponseItem::is_user_message` with inline audio).
func ItemHasInlineUserAudio(item *Item) bool {
	if item == nil || !isUserMessageItem(item) {
		return false
	}
	for _, part := range item.Content {
		if isInlineAudioPart(part) {
			return true
		}
	}
	return false
}

func isUserMessageItem(item *Item) bool {
	if item == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(item.Type), "message") &&
		strings.EqualFold(strings.TrimSpace(item.Role), "user")
}

// isInlineAudioPart reports whether the part is an inline recording rather than
// an uploaded file reference. Inline parts carry the audio itself as a data URL.
func isInlineAudioPart(part ContentPart) bool {
	switch strings.ToLower(strings.TrimSpace(part.Type)) {
	case "input_audio", "audio":
	default:
		return false
	}
	return strings.TrimSpace(part.AudioURL) != "" && strings.TrimSpace(part.FileID) == ""
}

// MaterializeInlineUserAudioContent copies a message's recorded content onto the
// item when the recording is still only in its raw response payload, which is
// how an injected client message is stored. The admission check and transcript
// capture then treat an injection exactly like a typed prompt (Rust #66512).
// It reports whether the item now carries inline recordings.
func MaterializeInlineUserAudioContent(item *Item) bool {
	if !isUserMessageItem(item) {
		return false
	}
	if len(item.Content) > 0 {
		return ItemHasInlineUserAudio(item)
	}
	parts := rawMessageContentParts(item)
	if len(parts) == 0 {
		return false
	}
	carriesRecording := false
	for _, part := range parts {
		if isInlineAudioPart(part) {
			carriesRecording = true
			break
		}
	}
	if !carriesRecording {
		return false
	}
	item.Content = parts
	return true
}

// rawMessageContentParts reads the content entries a raw response payload keeps,
// using the same field mapping history replay applies to that payload.
func rawMessageContentParts(item *Item) []ContentPart {
	raw, _ := item.Metadata["rawResponseItem"].(map[string]any)
	entries, _ := raw["content"].([]any)
	parts := make([]ContentPart, 0, len(entries))
	for _, entry := range entries {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		part := ContentPart{
			Type:     strings.TrimSpace(stringValue(block, "type")),
			Text:     stringValue(block, "text"),
			ImageURL: firstNonEmpty(stringValue(block, "image_url"), stringValue(block, "path")),
			FileID:   stringValue(block, "file_id"),
			AudioURL: stringValue(block, "audio_url"),
		}
		if detail, ok := block["detail"].(string); ok && strings.TrimSpace(detail) != "" {
			part.Detail = &detail
		}
		if part.Type == "" {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

// CaptureInlineUserAudioTranscripts resolves transcripts for the inline
// recordings of one user message and stores them as history metadata aligned
// with the recordings in content order (Rust #66512 `prepare_input_items`).
//
// Unusable recordings are replaced by their placeholder text before counting, so
// the slots only ever describe recordings the model will see. Without a
// transcriber the recordings stay in the message but are marked unavailable,
// which is what a mixed prompt of uploaded and inline audio needs. A failed
// required transcription rejects the input; a cancelled attempt keeps the
// accepted input and marks every recording unavailable.
func CaptureInlineUserAudioTranscripts(ctx context.Context, item *Item, transcribe InlineAudioTranscriber) error {
	if item == nil || !isUserMessageItem(item) {
		return nil
	}
	recordings := prepareInlineAudioParts(item)
	if len(recordings) == 0 {
		return nil
	}
	if transcribe == nil {
		// A host that cannot transcribe recordings must not claim them as
		// reviewed speech: mark each one unavailable when uploaded-audio
		// transcripts prove this prompt mixes both audio sources.
		if len(ItemFileAudioTranscripts(item)) > 0 {
			storeInlineAudioTranscripts(item, make([]*string, len(recordings)))
		}
		return nil
	}
	transcripts := transcribe(ctx, recordings)
	if len(transcripts) != len(recordings) {
		return ErrIncompleteAudioTranscriptBatch
	}
	if ctx.Err() == nil {
		for _, transcript := range transcripts {
			if transcript == nil {
				return ErrIncompleteAudioTranscriptBatch
			}
		}
	}
	storeInlineAudioTranscripts(item, transcripts)
	return nil
}

// prepareInlineAudioParts validates the inline recordings in content order and
// replaces unusable ones with their placeholder, mirroring
// `codex_utils_audio::prepare_message_content`.
func prepareInlineAudioParts(item *Item) []InlineAudioClip {
	recordings := make([]InlineAudioClip, 0, len(item.Content))
	for index, part := range item.Content {
		if !isInlineAudioPart(part) {
			continue
		}
		canonical, err := audioutil.PrepareAudioURL(strings.TrimSpace(part.AudioURL))
		if err != nil {
			item.Content[index] = ContentPart{Type: "input_text", Text: audioutil.Placeholder(err)}
			continue
		}
		item.Content[index].AudioURL = canonical
		mime, data, err := audioutil.DecodeAudioURL(canonical)
		if err != nil {
			item.Content[index] = ContentPart{Type: "input_text", Text: audioutil.Placeholder(err)}
			continue
		}
		recordings = append(recordings, InlineAudioClip{MIME: mime, Data: data})
	}
	return recordings
}

func storeInlineAudioTranscripts(item *Item, transcripts []*string) {
	slots := make([]any, len(transcripts))
	for index, transcript := range transcripts {
		if transcript == nil {
			continue
		}
		slots[index] = *transcript
	}
	mergeHistoryHarnessMetadata(item, map[string]any{InlineAudioTranscriptsMetadataKey: slots})
}

// ItemInlineAudioTranscripts returns the recorded slots in content order, or nil
// when the message never recorded any. A nil entry marks a recording without a
// transcript.
func ItemInlineAudioTranscripts(item *Item) []*string {
	metadata := ItemHarnessMetadata(item)
	if metadata == nil {
		return nil
	}
	raw, ok := metadata[InlineAudioTranscriptsMetadataKey]
	if !ok {
		return nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil
	}
	slots := make([]*string, len(entries))
	for index, entry := range entries {
		switch value := entry.(type) {
		case string:
			text := value
			slots[index] = &text
		case *string:
			slots[index] = value
		}
	}
	return slots
}

// AudioPartKind distinguishes an inline recording from an uploaded reference.
type AudioPartKind int

const (
	// AudioPartInline carries the recording itself as a data URL.
	AudioPartInline AudioPartKind = iota
	// AudioPartFile refers to uploaded audio by durable file ID.
	AudioPartFile
)

// AudioPart is one audio reference of a history item in request order.
type AudioPart struct {
	Kind   AudioPartKind
	FileID string
}

// ItemAudioParts lists the audio references of a message or tool result in
// content order, chaining message parts before tool parts like Rust
// `ResponseItem::audio_parts`. Inline recordings stay positional: their
// transcripts live in a parallel slot list rather than under a file ID.
func ItemAudioParts(item *Item) []AudioPart {
	if item == nil {
		return nil
	}
	parts := make([]AudioPart, 0, len(item.Content))
	appendAudio := func(audioURL string, fileID string) {
		if reference := strings.TrimSpace(fileID); reference != "" {
			parts = append(parts, AudioPart{Kind: AudioPartFile, FileID: reference})
			return
		}
		parts = append(parts, AudioPart{Kind: AudioPartInline})
	}
	for _, part := range item.Content {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "input_audio", "audio":
			appendAudio(part.AudioURL, part.FileID)
		}
	}
	if contentItems, ok := historyContentItemsFromValue(item.Data["content_items"]); ok {
		for _, part := range contentItems {
			if part.Kind != utils.ContentInputAudio {
				continue
			}
			appendAudio(part.AudioURL, part.FileID)
		}
	}
	return parts
}

// GuardianProjectionMeasure reports the retention size of one item. The caller
// supplies the same measurement its retention budget uses.
type GuardianProjectionMeasure func(Item) int

// ProjectItemForGuardianAudio mirrors Rust #66512 `audio_projection`: inline
// recordings keep their position but lose their bytes, and images are dropped in
// a second pass only when the projection still exceeds maxBytes. The second
// result reports whether the item carried inline slots at all; the third whether
// a projection fit. An item with slots that fits neither pass is dropped from
// Guardian's retained history.
func ProjectItemForGuardianAudio(item Item, maxBytes int, measure GuardianProjectionMeasure) (Item, bool, bool) {
	if len(ItemInlineAudioTranscripts(&item)) == 0 {
		return Item{}, false, false
	}
	for _, keepImages := range []bool{true, false} {
		projected, ok := projectItemParts(item, keepImages)
		if !ok {
			return Item{}, true, false
		}
		if measure(projected) <= maxBytes {
			return projected, true, true
		}
	}
	return Item{}, true, false
}

// projectItemParts empties inline recording payloads and, when keepImages is
// false, drops images. It reports false for item shapes without projectable
// parts.
func projectItemParts(item Item, keepImages bool) (Item, bool) {
	projected := item
	projected.Raw = nil
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "message", "user_message", "assistant_message":
		parts := make([]ContentPart, 0, len(item.Content))
		for _, part := range item.Content {
			kind := strings.ToLower(strings.TrimSpace(part.Type))
			if (kind == "input_audio" || kind == "audio") && strings.TrimSpace(part.FileID) == "" {
				part.AudioURL = ""
				parts = append(parts, part)
				continue
			}
			if !keepImages && (kind == "input_image" || kind == "image") {
				continue
			}
			parts = append(parts, part)
		}
		projected.Content = parts
		return projected, true
	case "function_call_output", "custom_tool_call_output", "tool_output":
		contentItems, ok := historyContentItemsFromValue(item.Data["content_items"])
		if !ok {
			return Item{}, false
		}
		kept := make([]utils.FunctionCallOutputContentItem, 0, len(contentItems))
		for _, part := range contentItems {
			if part.Kind == utils.ContentInputAudio && strings.TrimSpace(part.FileID) == "" {
				part.AudioURL = ""
				kept = append(kept, part)
				continue
			}
			if !keepImages && part.Kind == utils.ContentInputImage {
				continue
			}
			kept = append(kept, part)
		}
		if item.Data == nil {
			return Item{}, false
		}
		data := make(map[string]any, len(item.Data))
		for key, value := range item.Data {
			data[key] = value
		}
		data["content_items"] = historyContentItemsValue(kept)
		projected.Data = data
		return projected, true
	default:
		return Item{}, false
	}
}
