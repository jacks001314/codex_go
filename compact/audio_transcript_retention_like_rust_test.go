package compact

import (
	"encoding/json"
	"testing"
)

func audioTranscriptHistoryItem(fileIDs ...string) Item {
	content := []ContentPart{{Type: "input_text", Text: "Check this recording."}}
	for _, fileID := range fileIDs {
		content = append(content, ContentPart{Type: "input_audio", FileID: fileID})
	}
	return Item{
		ID:      "u-audio",
		Type:    "message",
		Role:    "user",
		Kind:    "user_message",
		Text:    "Check this recording.",
		Content: content,
		Data: map[string]any{"harness_metadata": map[string]any{
			"file_audio_transcripts": map[string]any{
				"file_old": "Older speech",
				"file_new": "Newer speech",
			},
		}},
	}
}

func decodedHarnessMetadata(t *testing.T, item Item) map[string]any {
	t.Helper()
	raw, ok := item.Data["harness_metadata"]
	if !ok {
		t.Fatalf("item has no harness metadata: %#v", item.Data)
	}
	var metadata map[string]any
	switch typed := raw.(type) {
	case json.RawMessage:
		if err := json.Unmarshal(typed, &metadata); err != nil {
			t.Fatalf("decode harness metadata: %v", err)
		}
	case map[string]any:
		metadata = typed
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			t.Fatalf("encode harness metadata: %v", err)
		}
		if err := json.Unmarshal(encoded, &metadata); err != nil {
			t.Fatalf("decode harness metadata: %v", err)
		}
	}
	return metadata
}

// Rust #65739: the local compaction rebuild keeps only text parts, so transcript
// evidence for discarded uploaded audio must not survive.
func TestLocalCompactionDropsUploadedAudioTranscriptsLikeRust(t *testing.T) {
	item := audioTranscriptHistoryItem("file_old", "file_new")
	retained := retainedUserMessagesForLocalCompaction([]Item{item}, CompactionUserMessageBudget)
	if len(retained) != 1 {
		t.Fatalf("retained = %#v", retained)
	}
	for _, part := range retained[0].Content {
		if part.FileID != "" || part.AudioURL != "" {
			t.Fatalf("audio survived compaction: %#v", retained[0].Content)
		}
	}
	if ItemHasFileAudioTranscripts(&retained[0]) {
		t.Fatalf("transcript metadata survived: %#v", decodedHarnessMetadata(t, retained[0]))
	}
}

// A text-only message that keeps its exact content parts can still carry stale
// transcript evidence from an earlier rewrite; Rust clears it unconditionally.
func TestLocalCompactionClearsStaleTranscriptsOnTextOnlyMessageLikeRust(t *testing.T) {
	item := Item{
		ID:      "u-text",
		Type:    "message",
		Role:    "user",
		Kind:    "user_message",
		Text:    "hello",
		Content: []ContentPart{{Type: "input_text", Text: "hello"}},
		Data: map[string]any{"harness_metadata": map[string]any{
			"retain_across_windows":  true,
			"file_audio_transcripts": map[string]any{"file_old": "stale speech"},
		}},
	}
	retained := retainedUserMessagesForLocalCompaction([]Item{item}, CompactionUserMessageBudget)
	if len(retained) != 1 {
		t.Fatalf("retained = %#v", retained)
	}
	if ItemHasFileAudioTranscripts(&retained[0]) {
		t.Fatalf("stale transcript metadata survived: %#v", decodedHarnessMetadata(t, retained[0]))
	}
	if retained := decodedHarnessMetadata(t, retained[0]); retained["retain_across_windows"] != true {
		t.Fatalf("other harness metadata was lost: %#v", retained)
	}
}

// Rust #65739: media truncation prunes transcripts down to the audio parts the
// truncated message still carries.
func TestRemoteCompactionPrunesUploadedAudioTranscriptsLikeRust(t *testing.T) {
	item := Item{
		ID:   "u-audio",
		Type: "message",
		Role: "user",
		Kind: "user_message",
		Content: []ContentPart{
			{Type: "input_text", Text: "older"},
			{Type: "input_audio", FileID: "file_old"},
			{Type: "input_text", Text: "x"},
			{Type: "input_audio", FileID: "file_new"},
		},
		Data: map[string]any{"harness_metadata": map[string]any{
			"file_audio_transcripts": map[string]any{
				"file_old": "Older speech",
				"file_new": "Newer speech",
			},
		}},
	}
	truncated, ok := truncateRetainedMessageWithMedia(item, 12, false, FileAudioDurations{"file_old": 1, "file_new": 1})
	if !ok {
		t.Fatal("truncateRetainedMessageWithMedia() = false")
	}
	if len(truncated.Content) != 2 || truncated.Content[1].FileID != "file_new" {
		t.Fatalf("truncated content = %#v", truncated.Content)
	}
	transcripts, _ := decodedHarnessMetadata(t, truncated)["file_audio_transcripts"].(map[string]any)
	if len(transcripts) != 1 || transcripts["file_new"] != "Newer speech" {
		t.Fatalf("transcripts = %#v, want only the surviving recording", transcripts)
	}
}
