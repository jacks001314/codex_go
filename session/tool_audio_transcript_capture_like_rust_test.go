package session

import (
	"strings"
	"testing"
)

func audioTranscriptPart(fileID string) map[string]any {
	return map[string]any{"type": "input_audio", "file_id": fileID}
}

func inlineAudioTranscriptPart(payload string) map[string]any {
	return map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64," + payload}
}

// Rust #65817/#66512: transcript capture is applied after final file IDs exist.
// The byte budget is shared by every recording of the result, so a long first
// transcript is truncated instead of consuming the space later speech needs.
func TestCaptureToolAudioTranscriptsKeepsSiblingsAndReservesLaterRecordingsLikeRust(t *testing.T) {
	items := []Item{{
		Type:   "function_call_output",
		CallID: "recordings",
		Data: map[string]any{"content_items": []any{
			audioTranscriptPart("missing"),
			audioTranscriptPart("speech"),
			audioTranscriptPart("long"),
			map[string]any{"type": "input_text", "text": "caption"},
			audioTranscriptPart("later"),
			audioTranscriptPart("silence"),
		}},
	}}
	speech := strings.Repeat("a", 2_400)
	long := strings.Repeat("b", maxToolTranscriptBytes)
	CaptureToolAudioTranscripts(items, func(fileID string) (string, bool) {
		switch fileID {
		case "speech":
			return speech, true
		case "long":
			return long, true
		case "later":
			return "Later evidence.", true
		case "silence":
			return "", true
		default:
			return "", false
		}
	}, nil)
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 6 {
		t.Fatalf("captured content = %#v", items[0].Data["content_items"])
	}
	if parts[0].FileID != "speech" || parts[1].FileID != "long" || parts[2].Text != "caption" ||
		parts[3].FileID != "later" || parts[4].FileID != "silence" || parts[5].Text != toolAudioTranscriptOmitted {
		t.Fatalf("captured parts = %#v", parts)
	}
	transcripts := ItemFileAudioTranscripts(&items[0])
	if len(transcripts) != 4 || transcripts["speech"] != speech {
		t.Fatalf("transcripts = %#v", transcripts)
	}
	if !strings.Contains(transcripts["long"], "…") {
		t.Fatalf("long transcript length = %d, want a middle-truncated excerpt", len(transcripts["long"]))
	}
	if transcripts["later"] != "Later evidence." || transcripts["silence"] != "" {
		t.Fatalf("later/silence transcripts = %#v", transcripts)
	}
	total := 0
	for _, transcript := range transcripts {
		total += len(transcript)
	}
	if total > maxToolTranscriptBytes {
		t.Fatalf("stored transcript bytes = %d, want at most %d", total, maxToolTranscriptBytes)
	}
	if omitted := ItemOmittedToolAudioTranscripts(&items[0]); len(omitted) != 0 {
		t.Fatalf("omissions = %#v, want none while every clip fits its reservation", omitted)
	}
}

// A recording whose transcription failed is dropped from a call-attributed
// result, and the positional slots describe only the clips that remain.
func TestCaptureInlineToolTranscriptsKeepOrderAndDropFailuresLikeRust(t *testing.T) {
	items := []Item{{
		Type:   "custom_tool_call_output",
		CallID: "listen",
		Data: map[string]any{"content_items": []any{
			inlineAudioTranscriptPart("AA=="),
			inlineAudioTranscriptPart("AQ=="),
			map[string]any{"type": "input_text", "text": "Recording"},
			audioTranscriptPart("file_unknown"),
			inlineAudioTranscriptPart("Ag=="),
		}},
	}}
	full := strings.Repeat("a", 5_000)
	CaptureToolAudioTranscripts(items, func(string) (string, bool) { return "", false }, []map[int]string{{
		0: full,
		4: "Second recording",
	}})
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 4 {
		t.Fatalf("captured content = %#v", items[0].Data["content_items"])
	}
	if parts[0].AudioURL == "" || parts[1].Text != "Recording" || parts[2].AudioURL == "" ||
		parts[3].Text != toolAudioTranscriptOmitted {
		t.Fatalf("captured parts = %#v", parts)
	}
	slots := ItemInlineAudioTranscripts(&items[0])
	if len(slots) != 2 || slots[0] == nil || *slots[0] != full || slots[1] == nil || *slots[1] != "Second recording" {
		t.Fatalf("inline slots = %#v", slots)
	}
}

// A standalone result may keep a recording without a transcript, and its slot
// reports the missing speech to Guardian.
func TestStandaloneToolAudioSurvivesTranscriptCacheMissLikeRust(t *testing.T) {
	items := []Item{{
		Type: "function_call_output",
		Name: "recording",
		Data: map[string]any{"content_items": []any{
			inlineAudioTranscriptPart("AA=="),
			audioTranscriptPart("file_speech"),
		}},
	}}
	CaptureToolAudioTranscripts(items, func(fileID string) (string, bool) {
		if fileID == "file_speech" {
			return "Recorded speech.", true
		}
		return "", false
	}, nil)
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 2 || parts[0].AudioURL == "" || parts[1].FileID != "file_speech" {
		t.Fatalf("standalone audio = %#v", items[0].Data["content_items"])
	}
	slots := ItemInlineAudioTranscripts(&items[0])
	if len(slots) != 1 || slots[0] != nil {
		t.Fatalf("inline slots = %#v, want one unavailable slot", slots)
	}
	transcripts := ItemFileAudioTranscripts(&items[0])
	if len(transcripts) != 1 || transcripts["file_speech"] != "Recorded speech." {
		t.Fatalf("file transcripts = %#v", transcripts)
	}
}

func TestCaptureToolAudioTranscriptsOnlyMissingClipBecomesTextLikeRust(t *testing.T) {
	items := []Item{{
		Type:   "custom_tool_call_output",
		CallID: "code-mode",
		Data:   map[string]any{"content_items": []any{audioTranscriptPart("clip")}},
	}}
	CaptureToolAudioTranscripts(items, func(string) (string, bool) { return "", false }, nil)
	if got := items[0].Text; got != toolAudioTranscriptOmitted {
		t.Fatalf("replacement text = %q", got)
	}
	if _, kept := items[0].Data["content_items"]; kept {
		t.Fatalf("missing audio content survived: %#v", items[0].Data)
	}
}
