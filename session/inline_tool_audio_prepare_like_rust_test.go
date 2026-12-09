package session

// Mirrors Rust #66512 `provider_gets_only_the_valid_admitted_bytes_in_order`:
// the budget pass keeps the decoded bytes of every clip that survives, in
// content order, and drops an unusable clip before it can reach the host
// transcriber.

import (
	"strings"
	"testing"

	"codex_go/audioutil"
	"codex_go/utils"
)

func TestPrepareToolAudioTranscribesOnlyAdmittedClipsInOrderLikeRust(t *testing.T) {
	first := utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: audioutil.AudioDataURL("audio/wav", []byte("first"))}
	malformed := utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: "data:audio/wav;base64," + strings.Repeat("!", 64)}
	caption := utils.FunctionCallOutputContentItem{Kind: utils.ContentInputText, Text: "caption"}
	second := utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: audioutil.AudioDataURL("audio/wav", []byte("second"))}
	item := toolAudioItem([]utils.FunctionCallOutputContentItem{first, malformed, caption, second})
	item.FileBackedToolAudioPending = true
	items := []Item{item}
	prepared := PrepareFileBackedToolAudio(items, nil, "thread", false, 10_000)
	if len(prepared.FileIDs) != 0 {
		t.Fatalf("file IDs = %#v, want none without a store", prepared.FileIDs)
	}
	clips := prepared.Inline[0]
	if len(clips) != 2 {
		t.Fatalf("prepared clips = %#v, want the two valid recordings", clips)
	}
	if clips[0].Index != 0 || clips[1].Index != 3 {
		t.Fatalf("clip indexes = %d,%d, want the content positions 0 and 3", clips[0].Index, clips[1].Index)
	}
	if string(clips[0].Clip.Data) != "first" || string(clips[1].Clip.Data) != "second" {
		t.Fatalf("clip payloads = %q,%q", clips[0].Clip.Data, clips[1].Clip.Data)
	}
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 4 {
		t.Fatalf("prepared content = %#v", items[0].Data["content_items"])
	}
	if parts[1].Kind != utils.ContentInputText || parts[1].Text == "" {
		t.Fatalf("unusable clip = %#v, want its placeholder text", parts[1])
	}
	if !toolAudioBudgetAppliedForItem(&items[0]) {
		t.Fatal("the audio-aware budget was not recorded as applied")
	}
}

// A host that cannot transcribe still budgets the recordings without uploading
// them when the file-backed feature is off.
func TestPrepareToolAudioKeepsRecordingsInlineWithoutAStoreLikeRust(t *testing.T) {
	clip := utils.FunctionCallOutputContentItem{Kind: utils.ContentInputAudio, AudioURL: audioutil.AudioDataURL("audio/wav", []byte("only"))}
	item := toolAudioItem([]utils.FunctionCallOutputContentItem{clip})
	item.FileBackedToolAudioPending = true
	items := []Item{item}
	PrepareFileBackedToolAudio(items, nil, "thread", false, 10_000)
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 1 || parts[0].Kind != utils.ContentInputAudio || parts[0].AudioURL == "" {
		t.Fatalf("prepared content = %#v, want the recording still inline", items[0].Data["content_items"])
	}
}
