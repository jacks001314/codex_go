package session

// Mirrors Rust #66512 `prepare_input_items`: inline recordings are transcribed
// before the prompt enters history, their slots stay aligned with the recordings
// in content order, a missing required transcript rejects the input, and a
// cancelled attempt keeps the accepted input with every recording unavailable.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"codex_go/audioutil"
)

func inlineAudioPart(t *testing.T, payload string) ContentPart {
	t.Helper()
	return ContentPart{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte(payload))}
}

func userMessageItem(t *testing.T, parts ...ContentPart) *Item {
	t.Helper()
	return &Item{ID: "msg-1", Type: "message", Role: "user", Content: parts}
}

func storedInlineSlots(t *testing.T, item *Item) []any {
	t.Helper()
	raw, ok := ItemHarnessMetadata(item)[InlineAudioTranscriptsMetadataKey]
	if !ok {
		t.Fatalf("harness metadata has no %q slot", InlineAudioTranscriptsMetadataKey)
	}
	slots, ok := raw.([]any)
	if !ok {
		t.Fatalf("slots = %#v, want the recorded list", raw)
	}
	return slots
}

func TestInlineUserAudioTranscriptsAlignWithRecordingsLikeRust(t *testing.T) {
	item := userMessageItem(t,
		ContentPart{Type: "input_text", Text: "Listen"},
		inlineAudioPart(t, "first"),
		inlineAudioPart(t, "second"),
	)
	var seen []string
	transcribe := func(_ context.Context, clips []InlineAudioClip) []*string {
		for _, clip := range clips {
			seen = append(seen, string(clip.Data))
		}
		first, second := "first words", "second words"
		return []*string{&first, &second}
	}
	if err := CaptureInlineUserAudioTranscripts(context.Background(), item, transcribe); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	if len(seen) != 2 || seen[0] != "first" || seen[1] != "second" {
		t.Fatalf("transcribed payloads = %v, want both recordings in content order", seen)
	}
	slots := storedInlineSlots(t, item)
	if len(slots) != 2 || slots[0] != "first words" || slots[1] != "second words" {
		t.Fatalf("slots = %#v, want both transcripts in content order", slots)
	}
	if transcripts := ItemInlineAudioTranscripts(item); len(transcripts) != 2 || *transcripts[1] != "second words" {
		t.Fatalf("ItemInlineAudioTranscripts() = %#v", transcripts)
	}
}

func TestInlineUserAudioRejectsMissingRequiredTranscriptLikeRust(t *testing.T) {
	item := userMessageItem(t, inlineAudioPart(t, "clip"))
	transcribe := func(_ context.Context, clips []InlineAudioClip) []*string {
		return make([]*string, len(clips))
	}
	err := CaptureInlineUserAudioTranscripts(context.Background(), item, transcribe)
	if !errors.Is(err, ErrIncompleteAudioTranscriptBatch) {
		t.Fatalf("error = %v, want the incomplete batch rejection", err)
	}
	if _, ok := ItemHarnessMetadata(item)[InlineAudioTranscriptsMetadataKey]; ok {
		t.Fatal("a rejected input still recorded transcript slots")
	}
}

func TestInlineUserAudioCancellationKeepsInputLikeRust(t *testing.T) {
	item := userMessageItem(t, inlineAudioPart(t, "clip"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	transcribe := func(_ context.Context, clips []InlineAudioClip) []*string {
		return make([]*string, len(clips))
	}
	if err := CaptureInlineUserAudioTranscripts(ctx, item, transcribe); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v, want the accepted input kept", err)
	}
	slots := storedInlineSlots(t, item)
	if len(slots) != 1 || slots[0] != nil {
		t.Fatalf("slots = %#v, want one unavailable recording", slots)
	}
	if len(item.Content) != 1 || item.Content[0].AudioURL == "" {
		t.Fatalf("content = %#v, want the recording still in the message", item.Content)
	}
}

func TestInlineUserAudioWithoutProviderMarksMixedPromptUnavailableLikeRust(t *testing.T) {
	mixed := userMessageItem(t,
		ContentPart{Type: "input_audio", FileID: "file-1"},
		inlineAudioPart(t, "clip"),
	)
	mergeHistoryHarnessMetadata(mixed, map[string]any{fileAudioTranscriptsMetadataKey: map[string]string{"file-1": "uploaded words"}})
	if err := CaptureInlineUserAudioTranscripts(context.Background(), mixed, nil); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	slots := storedInlineSlots(t, mixed)
	if len(slots) != 1 || slots[0] != nil {
		t.Fatalf("slots = %#v, want the unread recording marked unavailable", slots)
	}

	inlineOnly := userMessageItem(t, inlineAudioPart(t, "clip"))
	if err := CaptureInlineUserAudioTranscripts(context.Background(), inlineOnly, nil); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	if _, ok := ItemHarnessMetadata(inlineOnly)[InlineAudioTranscriptsMetadataKey]; ok {
		t.Fatal("an inline-only prompt without a provider recorded slots")
	}
}

func TestInlineUserAudioReplacesUnusableRecordingLikeRust(t *testing.T) {
	item := userMessageItem(t,
		ContentPart{Type: "input_audio", AudioURL: "audio/wav;base64,AAAA"},
		inlineAudioPart(t, "good"),
	)
	var transcribed int
	transcribe := func(_ context.Context, clips []InlineAudioClip) []*string {
		transcribed = len(clips)
		text := "words"
		return []*string{&text}
	}
	if err := CaptureInlineUserAudioTranscripts(context.Background(), item, transcribe); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	if transcribed != 1 {
		t.Fatalf("transcribed clips = %d, want only the usable recording", transcribed)
	}
	if item.Content[0].Type != "input_text" || item.Content[0].Text == "" {
		t.Fatalf("unusable part = %#v, want the placeholder text", item.Content[0])
	}
	slots := storedInlineSlots(t, item)
	if len(slots) != 1 || slots[0] != "words" {
		t.Fatalf("slots = %#v, want the single retained recording", slots)
	}
}

func TestInlineUserAudioIgnoresNonUserMessagesLikeRust(t *testing.T) {
	item := &Item{ID: "tool-1", Type: "function_call_output", Content: []ContentPart{inlineAudioPart(t, "clip")}}
	called := false
	transcribe := func(_ context.Context, clips []InlineAudioClip) []*string {
		called = true
		return make([]*string, len(clips))
	}
	if err := CaptureInlineUserAudioTranscripts(context.Background(), item, transcribe); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	if called {
		t.Fatal("a tool result reached the user-audio transcription path")
	}
}

// The slots serialize with null for a recording without a transcript and stay a
// JSON array so a reader can tell "unavailable" from "never captured".
func TestInlineUserAudioSlotsSerializeLikeRust(t *testing.T) {
	item := userMessageItem(t, inlineAudioPart(t, "clip"))
	mergeHistoryHarnessMetadata(item, map[string]any{InlineAudioTranscriptsMetadataKey: []any{nil}})
	encoded, err := json.Marshal(ItemHarnessMetadata(item)[InlineAudioTranscriptsMetadataKey])
	if err != nil {
		t.Fatalf("marshal slots: %v", err)
	}
	if string(encoded) != "[null]" {
		t.Fatalf("slots = %s, want [null]", encoded)
	}
}
