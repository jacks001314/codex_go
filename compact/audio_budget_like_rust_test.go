package compact

import (
	"encoding/json"
	"reflect"
	"testing"

	"codex_go/audioutil"
)

func TestAudioBudgetExact64MiBAndOccurrenceOrderLikeRust(t *testing.T) {
	clip := ContentPart{Type: "input_audio", FileID: "f1"}
	durations := FileAudioDurations{"f1": 20 * 60}
	one := Item{Type: "message", Role: "user", Content: []ContentPart{clip}}
	if got := ExcessAudio([]Item{one}, durations, func(int) bool { return true }); len(got) != 0 {
		t.Fatalf("single 20-minute recording should fit: %#v", got)
	}
	edits := ExcessAudio([]Item{one, one}, durations, func(int) bool { return false })
	if len(edits) != 1 || len(edits[0]) != 1 || edits[0][0] != 0 {
		t.Fatalf("newest-first eviction = %#v, want oldest item part 0", edits)
	}
}

func TestAudioBudgetRequiredTwoPassAndLoneRecordingLikeRust(t *testing.T) {
	durations := FileAudioDurations{"f1": 20 * 60, "f2": 20 * 60}
	item := func(id string, seq uint64) Item {
		return Item{ID: id, Type: "message", Role: "user", HistorySequence: seq,
			Content: []ContentPart{{Type: "input_audio", FileID: id}}}
	}
	items := []Item{
		item("f1", 1),
		Item{ID: "turn", Type: "message", Role: "user", HistorySequence: 2,
			Content: []ContentPart{{Type: "input_audio", FileID: "f2"}, {Type: "input_audio", FileID: "f1"}}},
	}
	edits := ExcessAudio(items, durations, func(i int) bool { return requiredForTurn(items[i], 1, 0) })
	if len(edits) != 1 || len(edits[0]) != 1 || edits[0][0] != 0 {
		t.Fatalf("required-first edits = %#v", edits)
	}
	lone := item("f1", 1)
	if got := ExcessAudio([]Item{lone}, durations, func(int) bool { return false }); len(got) != 0 {
		t.Fatalf("lone optional recording was evicted: %#v", got)
	}
}

func TestAudioBudgetDuplicateOccurrenceMappingLikeRust(t *testing.T) {
	dataURL := "data:audio/wav;base64,QUFB"
	history := []Item{
		{ID: "a", Type: "message", Role: "user", HistorySequence: 1, Content: []ContentPart{{Type: "input_audio", AudioURL: dataURL}}},
		{ID: "b", Type: "message", Role: "user", HistorySequence: 2, Content: []ContentPart{{Type: "input_audio", AudioURL: dataURL}}},
	}
	projected := []Item{
		{ID: "a", Type: "message", Role: "user", HistorySequence: 1, Content: []ContentPart{{Type: "input_audio", AudioURL: dataURL}}},
		{ID: "b", Type: "message", Role: "user", HistorySequence: 2, Content: []ContentPart{{Type: "input_audio", AudioURL: dataURL}}},
	}
	trim, ok := PlanAudioTrim(history, projected, nil, 2)
	if !ok || trim == nil {
		t.Fatal("expected a plan")
	}
	if !reflect.DeepEqual(trim.Edits, AudioEdits{0: {0}}) {
		t.Fatalf("edits = %#v, want first occurrence only", trim.Edits)
	}
}

func TestApplyAudioEditsTranscriptSlotsAndWrapperLikeRust(t *testing.T) {
	clip := ContentPart{Type: "input_audio", AudioURL: "data:audio/wav;base64,AA=="}
	file := ContentPart{Type: "input_audio", FileID: "file_old"}
	label := ContentPart{Type: "input_text", Text: "Recordings"}
	parts := []ContentPart{
		{Type: "input_text", Text: "<audio>"}, clip, {Type: "input_text", Text: "</audio>"},
		{Type: "input_text", Text: "<audio>"}, file, {Type: "input_text", Text: "</audio>"},
		label, clip, clip,
	}
	item := Item{ID: "u", Type: "message", Role: "user", Content: parts,
		Data: map[string]any{"harness_metadata": map[string]any{
			"file_audio_transcripts":   map[string]any{"file_old": "old file"},
			"inline_audio_transcripts": []any{nil, "evicted", "retained"},
		}}}
	items := ApplyAudioEdits([]Item{item}, AudioEdits{0: {4, 7}})
	if len(items) != 1 {
		t.Fatalf("items = %#v", items)
	}
	got := items[0]
	if len(got.Content) != 5 {
		t.Fatalf("content = %#v, want 5 parts", got.Content)
	}
	if got.Content[0].Text != "<audio>" || got.Content[1].AudioURL != clip.AudioURL || got.Content[2].Text != "</audio>" {
		t.Fatalf("surviving wrapper = %#v", got.Content[:3])
	}
	meta := decodedHarnessMetadata(t, got)
	if _, ok := meta["file_audio_transcripts"]; ok {
		t.Fatalf("removed file transcript still there: %#v", meta)
	}
	rawSlots, ok := meta["inline_audio_transcripts"]
	if !ok {
		t.Fatalf("inline slots missing: %#v", meta)
	}
	gotSlots, ok := inlineAudioTranscriptSlots(rawSlots)
	if !ok || len(gotSlots) != 2 || gotSlots[0] != nil || gotSlots[1] != "retained" {
		t.Fatalf("inline slots = %#v, want [nil, retained]", rawSlots)
	}
}

func TestApplyAudioEditsToolOutputPlaceholderAndReasoningLikeRust(t *testing.T) {
	clip := ContentPart{Type: "input_audio", AudioURL: "data:audio/wav;base64,AA=="}
	items := []Item{
		{ID: "call", Type: "function_call", Role: "assistant", HistorySequence: 1},
		{ID: "tool", Type: "function_call_output", CallID: "call", HistorySequence: 2,
			Data: map[string]any{"content_items": []any{map[string]any{"type": "input_audio", "audio_url": clip.AudioURL}}}},
		{ID: "r", Type: "reasoning", HistorySequence: 3},
	}
	got := ApplyAudioEdits(items, AudioEdits{1: {0}})
	if len(got) != 2 {
		t.Fatalf("reasoning after first edit was not dropped: %#v", got)
	}
	if got[1].Type != "function_call_output" || got[1].Text != AudioOmittedPlaceholder {
		t.Fatalf("tool output = %#v", got[1])
	}
	if !reflect.DeepEqual(got[0].ID, "call") {
		t.Fatalf("prefix changed: %#v", got)
	}
	if raw, err := json.Marshal(got[1]); err != nil || len(raw) == 0 {
		t.Fatalf("json = %q, err = %v", raw, err)
	}
}

func TestRequestExceedsAudioBudgetLikeRust(t *testing.T) {
	parts := []ContentPart{{Type: "input_audio", AudioURL: "data:audio/wav;base64,AA=="}, {Type: "input_audio", AudioURL: "data:audio/wav;base64,AA=="}}
	items := []Item{{Type: "message", Role: "user", Content: parts}}
	if !RequestExceedsAudioBudget(items, nil) {
		t.Fatal("two unmeasured clips must exceed 64 MiB")
	}
}

func TestResponsesSamplesKeepsMeasuredDurationUnclampedLikeRust(t *testing.T) {
	durations := FileAudioDurations{"over": 21 * 60}
	if got := durations.ResponsesSamples(ContentPart{Type: "input_audio", FileID: "over"}); got <= audioutil.MaxResponsesAudioSamples {
		t.Fatalf("measured 21-minute samples = %d, want greater than %d", got, audioutil.MaxResponsesAudioSamples)
	}
	if got := durations.ResponsesSamples(ContentPart{Type: "input_audio", FileID: "missing"}); got != audioutil.MaxResponsesAudioSamples {
		t.Fatalf("missing file allowance = %d, want %d", got, audioutil.MaxResponsesAudioSamples)
	}
	if got := durations.ResponsesSamples(ContentPart{Type: "input_audio", AudioURL: "data:audio/wav;base64,not-audio"}); got != audioutil.MaxResponsesAudioSamples {
		t.Fatalf("unmeasurable inline allowance = %d, want %d", got, audioutil.MaxResponsesAudioSamples)
	}
}
