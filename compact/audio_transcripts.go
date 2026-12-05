package compact

import (
	"encoding/json"
	"strings"
)

// FileAudioTranscriptsMetadataKey is the harness-metadata field that pairs
// uploaded-audio file IDs with host-provided transcripts. The sidecar stays out
// of model requests (Rust #65739 `CodexHarnessMetadata::file_audio_transcripts`).
const FileAudioTranscriptsMetadataKey = "file_audio_transcripts"

// RetainReferencedAudioTranscripts keeps persisted transcripts paired with the
// audio that remains after a rewrite (Rust #65739
// `retain_referenced_audio_transcripts`). An item without transcripts is left
// untouched.
func RetainReferencedAudioTranscripts(item *Item) {
	if item == nil {
		return
	}
	metadata := itemHarnessMetadata(*item)
	if metadata == nil {
		return
	}
	raw, ok := metadata[FileAudioTranscriptsMetadataKey]
	if !ok {
		return
	}
	transcripts := fileAudioTranscripts(raw)
	if len(transcripts) == 0 {
		return
	}
	keep := map[string]struct{}{}
	for _, part := range item.Content {
		kind := retainedContentPartKind(part)
		if kind != "input_audio" && kind != "audio" {
			continue
		}
		if strings.TrimSpace(part.AudioURL) != "" {
			continue
		}
		if fileID := strings.TrimSpace(part.FileID); fileID != "" {
			keep[fileID] = struct{}{}
		}
	}
	for fileID := range transcripts {
		if _, ok := keep[fileID]; !ok {
			delete(transcripts, fileID)
		}
	}
	updated := make(map[string]any, len(metadata))
	for key, value := range metadata {
		if key == FileAudioTranscriptsMetadataKey {
			continue
		}
		updated[key] = value
	}
	if len(transcripts) > 0 {
		updated[FileAudioTranscriptsMetadataKey] = transcripts
	}
	writeItemHarnessMetadata(item, updated)
}

// ClearFileAudioTranscripts drops transcript evidence when compaction rebuilds
// a message without the media it described (Rust #65739
// `build_compacted_history_with_limit`).
func ClearFileAudioTranscripts(item *Item) {
	if item == nil {
		return
	}
	metadata := itemHarnessMetadata(*item)
	if metadata == nil {
		return
	}
	if _, ok := metadata[FileAudioTranscriptsMetadataKey]; !ok {
		return
	}
	updated := make(map[string]any, len(metadata))
	for key, value := range metadata {
		if key == FileAudioTranscriptsMetadataKey {
			continue
		}
		updated[key] = value
	}
	writeItemHarnessMetadata(item, updated)
}

// ItemHasFileAudioTranscripts reports whether an item carries the host-only
// transcript evidence key.
func ItemHasFileAudioTranscripts(item *Item) bool {
	if item == nil {
		return false
	}
	metadata := itemHarnessMetadata(*item)
	if metadata == nil {
		return false
	}
	_, ok := metadata[FileAudioTranscriptsMetadataKey]
	return ok
}

// ItemWithoutFileAudioTranscripts returns item with transcript evidence
// removed. Items without transcripts are returned unchanged.
func ItemWithoutFileAudioTranscripts(item Item) Item {
	if !ItemHasFileAudioTranscripts(&item) {
		return item
	}
	item.Data = cloneItemData(item.Data)
	ClearFileAudioTranscripts(&item)
	return item
}

func fileAudioTranscripts(value any) map[string]string {
	result := map[string]string{}
	switch typed := value.(type) {
	case map[string]string:
		for key, text := range typed {
			result[key] = text
		}
		return result
	case map[string]any:
		for key, raw := range typed {
			if text, ok := raw.(string); ok {
				result[key] = text
			}
		}
		return result
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return result
	}
	_ = json.Unmarshal(encoded, &result)
	return result
}

func writeItemHarnessMetadata(item *Item, metadata map[string]any) {
	if item == nil {
		return
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data["harness_metadata"] = json.RawMessage(encoded)
}
