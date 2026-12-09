package appserver

// Mirrors Rust #66512 `audio_transcripts_for` and `audio_projection`: inline
// slots are consumed positionally, a recording without a transcript becomes an
// explicit evidence gap, and Guardian's retained history keeps the speech
// evidence instead of the recording's own bytes.

import (
	"strings"
	"testing"
	"time"

	"codex_go/audioutil"
	"codex_go/session"
)

func guardianInlineAudioItem(t *testing.T, slots []any) session.Item {
	t.Helper()
	item := session.Item{
		ID:   "msg-inline",
		Type: "message",
		Role: "user",
		Content: []session.ContentPart{
			{Type: "input_text", Text: "Listen"},
			{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte("first"))},
			{Type: "input_text", Text: "and"},
			{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte("second"))},
		},
		Metadata:  map[string]any{"turnId": "turn-1"},
		CreatedAt: time.Unix(0, 0).UTC(),
	}
	mergeSessionItemHarnessMetadata(&item, map[string]any{
		session.InlineAudioTranscriptsMetadataKey: slots,
	})
	return item
}

func TestGuardianInlineAudioSlotsStayPositionalLikeRust(t *testing.T) {
	item := guardianInlineAudioItem(t, []any{"first words", nil})
	entries := guardianAudioTranscriptEntries(&item, 0, true, nil)
	if len(entries) != 2 {
		t.Fatalf("entries = %#v, want the transcript and the evidence gap", entries)
	}
	if got, want := entries[0].entry.Label, `audio transcript (recording submitted on user turn "turn-1")`; got != want {
		t.Fatalf("first label = %q, want %q", got, want)
	}
	if entries[0].entry.Text != "first words" {
		t.Fatalf("first text = %q", entries[0].entry.Text)
	}
	if got, want := entries[1].entry.Label, `audio unavailable (recording submitted on user turn "turn-1")`; got != want {
		t.Fatalf("gap label = %q, want %q", got, want)
	}
	if entries[1].entry.Text != "At least one recording on this turn has no transcript." {
		t.Fatalf("gap text = %q", entries[1].entry.Text)
	}
}

// Only the first unavailable recording is reported, matching Rust's single
// omission notice per item.
func TestGuardianInlineAudioReportsOneGapLikeRust(t *testing.T) {
	item := guardianInlineAudioItem(t, []any{nil, nil})
	entries := guardianAudioTranscriptEntries(&item, 0, true, nil)
	if len(entries) != 1 {
		t.Fatalf("entries = %#v, want one gap", entries)
	}
	if entries[0].entry.Text != "At least one recording on this turn has no transcript." {
		t.Fatalf("gap text = %q", entries[0].entry.Text)
	}
}

// A standalone result consumes a missing slot silently instead of reporting a
// budget omission.
func TestGuardianStandaloneInlineAudioMissStaysSilentLikeRust(t *testing.T) {
	item := session.Item{
		ID:   "tool-inline",
		Type: "function_call_output",
		Name: "recording",
		Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_audio", "audio_url": audioutil.AudioDataURL("audio/wav", []byte("clip"))},
		}},
	}
	mergeSessionItemHarnessMetadata(&item, map[string]any{
		session.InlineAudioTranscriptsMetadataKey: []any{nil},
	})
	if entries := guardianAudioTranscriptEntries(&item, 0, true, nil); len(entries) != 0 {
		t.Fatalf("entries = %#v, want the silent slot consumed", entries)
	}
}

func TestGuardianRetainsSpeechBesideLargeInlineAudioLikeRust(t *testing.T) {
	recording := strings.Repeat("A", maxGuardianReviewBytesPerKind+(1<<20))
	item := session.Item{
		ID:   "msg-large",
		Type: "message",
		Role: "user",
		Content: []session.ContentPart{
			{Type: "input_text", Text: "please approve the deploy"},
			{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte(recording))},
		},
		Metadata:  map[string]any{"turnId": "turn-2"},
		CreatedAt: time.Unix(0, 0).UTC(),
	}
	mergeSessionItemHarnessMetadata(&item, map[string]any{
		session.InlineAudioTranscriptsMetadataKey: []any{"please approve the deploy"},
	})
	state := newGuardianReviewHistoryState(nil)
	state.append([]session.Item{item})
	if len(state.items) != 1 {
		t.Fatalf("retained items = %d, want the projected message", len(state.items))
	}
	retained := state.items[0]
	if len(retained.Content) != 2 {
		t.Fatalf("retained content = %#v", retained.Content)
	}
	if retained.Content[1].AudioURL != "" {
		t.Fatalf("retained recording still carries %d bytes", len(retained.Content[1].AudioURL))
	}
	if entries := guardianAudioTranscriptEntries(&retained, 0, true, nil); len(entries) != 1 ||
		entries[0].entry.Text != "please approve the deploy" {
		t.Fatalf("retained entries = %#v", entries)
	}
	if guardianReviewItemBytes(retained) > maxGuardianReviewBytesPerKind {
		t.Fatalf("retained bytes = %d, want within the per-kind budget", guardianReviewItemBytes(retained))
	}
}
