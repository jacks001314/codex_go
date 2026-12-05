package appserver

import (
	"encoding/json"
	"testing"

	"codex_go/audiofiles"
	"codex_go/compact"
)

func projectedItemHarnessMetadata(t *testing.T, item compact.Item) map[string]any {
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

// Rust #65739: projecting a rejected uploaded recording out of a rewritten
// message also drops that recording's transcript while keeping the sibling.
func TestRejectedAudioProjectionPrunesUploadedAudioTranscriptsLikeRust(t *testing.T) {
	history := []compact.Item{{
		ID:   "user-audio",
		Type: "message",
		Role: "user",
		Kind: "user_message",
		Content: []compact.ContentPart{
			{Type: "input_text", Text: "first"},
			{Type: "input_audio", FileID: "file_a"},
			{Type: "input_audio", FileID: "file_b"},
		},
		Data: map[string]any{"harness_metadata": map[string]any{
			"file_audio_transcripts": map[string]any{
				"file_a": "Rejected audio",
				"file_b": "Retained audio",
			},
		}},
	}}
	projected := compactHistoryWithoutFileAudio(history, audiofiles.RejectedSet{"file_a": {}})
	if len(projected) != 1 {
		t.Fatalf("projected = %#v", projected)
	}
	content := projected[0].Content
	if len(content) != 2 || content[0].Text != "first" || content[1].FileID != "file_b" {
		t.Fatalf("projected content = %#v", content)
	}
	transcripts, _ := projectedItemHarnessMetadata(t, projected[0])["file_audio_transcripts"].(map[string]any)
	if len(transcripts) != 1 || transcripts["file_b"] != "Retained audio" {
		t.Fatalf("transcripts = %#v, want only the retained recording", transcripts)
	}
}
