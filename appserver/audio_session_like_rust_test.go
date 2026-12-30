package appserver

import (
	"encoding/json"
	"testing"

	"codex_go/audiofiles"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/session"
)

func TestProjectRejectedAudioFileIDsHandlesMessageShapesAndKeepsToolAudioLikeRust(t *testing.T) {
	raw := json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_audio","fileId":"raw_file"},{"type":"input_audio","fileId":"keep"}]}`)
	items := []compact.Item{
		{Type: "message", Role: "user", Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_text", "text": "data"},
			map[string]any{"type": "input_audio", "file_id": "data_file"},
		}}},
		{Type: "message", Role: "user", Raw: raw},
		{Type: "function_call_output", CallID: "call", Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_audio", "file_id": "tool_file"},
		}}},
	}
	projected, ok := projectRejectedAudioFileIDs(items, map[string]struct{}{"data_file": {}, "raw_file": {}, "tool_file": {}})
	if !ok || len(projected) != 3 {
		t.Fatalf("projected = %#v, ok = %v", projected, ok)
	}
	if len(projected[0].Data["content_items"].([]any)) != 1 {
		t.Fatalf("Data content_items not projected: %#v", projected[0].Data)
	}
	var rawObject map[string]any
	if err := json.Unmarshal(projected[1].Raw, &rawObject); err != nil {
		t.Fatal(err)
	}
	rawContent := rawObject["content"].([]any)
	if len(rawContent) != 2 {
		t.Fatalf("Raw content not projected: %#v", rawContent)
	}
	toolContent := projected[2].Data["content_items"].([]any)
	if len(toolContent) != 1 || toolContent[0].(map[string]any)["file_id"] != "tool_file" {
		t.Fatalf("unavailable projection must keep tool audio as competing source: %#v", projected[2].Data)
	}
}

func TestCompactionHistoryWithoutFileAudioOnlyRewritesMessagesLikeRust(t *testing.T) {
	history := []compact.Item{
		{Type: "message", Role: "user", Content: []compact.ContentPart{{Type: "input_text", Text: "keep"}, {Type: "input_audio", FileID: "file_old"}}},
		{Type: "function_call_output", CallID: "call", Data: map[string]any{"content_items": []any{map[string]any{"type": "input_audio", "file_id": "file_old"}}}},
	}
	projected := compactHistoryWithoutFileAudio(history, audiofiles.RejectedSet{"file_old": {}})
	if len(projected[0].Content) != 1 {
		t.Fatalf("message audio not dropped: %#v", projected[0].Content)
	}
	if len(compact.ContentPartsForItem(projected[1])) != 1 {
		t.Fatalf("tool output file audio must stay: %#v", projected[1].Data)
	}
}

func TestCompactionRejectedAudioIDUsesClearCheckpointCiphertextLikeRust(t *testing.T) {
	clear := compact.Item{Type: "compaction", Data: map[string]any{
		"encrypted_content": "known",
		"harness_metadata":  map[string]any{"compaction_without_file_error_sources": true},
	}}
	history := []compact.Item{
		{Type: "message", Role: "user", Content: []compact.ContentPart{{Type: "input_audio", FileID: "file_a"}}},
		clear,
	}
	perRecording := apiAudioRecordingError()
	if id, ok := compactionRejectedAudioID(history, perRecording); !ok || id != "file_a" {
		t.Fatalf("clear checkpoint compaction attribution = %q/%v", id, ok)
	}
	history[1].Data = map[string]any{"encrypted_content": "known"}
	if id, ok := compactionRejectedAudioID(history, perRecording); ok {
		t.Fatalf("hidden checkpoint compaction attribution = %q, want none", id)
	}
}

func TestSessionCompactionCheckpointReplayPreservesEncryptedContentLikeRust(t *testing.T) {
	item := compact.Item{ID: "cmp", Type: "context_compaction", Data: map[string]any{"encrypted_content": "opaque"},
		Raw: json.RawMessage(`{"type":"context_compaction","id":"cmp","encrypted_content":"opaque"}`)}
	sessionItems := sessionItemsFromCompactItems([]compact.Item{item}, fixedTime())
	inputs := session.InputItemsFromItems(sessionItems, nil)
	if len(inputs) != 1 {
		t.Fatalf("session replay = %#v", inputs)
	}
	object, _ := inputs[0].(map[string]any)
	if object["type"] != "context_compaction" || object["encrypted_content"] != "opaque" {
		t.Fatalf("replayed checkpoint = %#v", object)
	}
}

func apiAudioRecordingError() error {
	return &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecording)}
}
