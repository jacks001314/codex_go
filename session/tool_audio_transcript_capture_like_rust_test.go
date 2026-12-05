package session

import (
	"strings"
	"testing"

	"codex_go/utils"
)

func audioTranscriptPart(fileID string) map[string]any {
	return map[string]any{"type": "input_audio", "file_id": fileID}
}

// Rust #65817: transcript capture is applied after final file IDs exist, keeps
// completed recordings and siblings, and replaces only call-attributed audio
// whose transcript is unavailable.
func TestCaptureToolAudioTranscriptsKeepsSiblingsAndBoundsEvidenceLikeRust(t *testing.T) {
	items := []Item{{
		Type:   "function_call_output",
		CallID: "recordings",
		Data: map[string]any{"content_items": []any{
			audioTranscriptPart("missing"),
			audioTranscriptPart("short"),
			audioTranscriptPart("long"),
			map[string]any{"type": "input_text", "text": "caption"},
			audioTranscriptPart("later"),
			audioTranscriptPart("silence"),
		}},
	}}
	short := strings.Repeat("a", 2_400)
	long := strings.Repeat("b", 5_000)
	CaptureToolAudioTranscripts(items, func(fileID string) (string, bool) {
		switch fileID {
		case "short":
			return short, true
		case "long":
			return long, true
		case "later":
			return "speech after the budget", true
		case "silence":
			return "", true
		default:
			return "", false
		}
	})
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 6 {
		t.Fatalf("captured content = %#v", items[0].Data["content_items"])
	}
	if parts[0].FileID != "short" || parts[1].FileID != "long" || parts[2].Text != "caption" ||
		parts[3].FileID != "later" || parts[4].FileID != "silence" || parts[5].Text != toolAudioTranscriptOmitted {
		t.Fatalf("captured parts = %#v", parts)
	}
	transcripts := ItemFileAudioTranscripts(&items[0])
	if len(transcripts) != 3 || transcripts["short"] != short || !strings.Contains(transcripts["long"], "…") {
		t.Fatalf("transcripts = %#v", transcripts)
	}
	if transcripts["silence"] != "" {
		t.Fatalf("completed silence = %q", transcripts["silence"])
	}
	tokens := 0
	for _, transcript := range transcripts {
		tokens += utils.ApproxTokenCount(transcript)
	}
	if tokens != toolAudioTranscriptTokenLimit {
		t.Fatalf("transcript tokens = %d, want %d", tokens, toolAudioTranscriptTokenLimit)
	}
	if !ItemOmittedToolAudioTranscripts(&items[0])["later"] {
		t.Fatalf("omissions = %#v", ItemOmittedToolAudioTranscripts(&items[0]))
	}
}

func TestCaptureToolAudioTranscriptsStandaloneMissKeepsRecordingLikeRust(t *testing.T) {
	items := []Item{{
		Type: "function_call_output",
		Name: "recording",
		Data: map[string]any{"content_items": []any{audioTranscriptPart("clip")}},
	}}
	CaptureToolAudioTranscripts(items, func(string) (string, bool) { return "", false })
	parts, ok := historyContentItemsFromValue(items[0].Data["content_items"])
	if !ok || len(parts) != 1 || parts[0].FileID != "clip" {
		t.Fatalf("standalone audio = %#v", items[0].Data["content_items"])
	}
}

func TestCaptureToolAudioTranscriptsOnlyMissingClipBecomesTextLikeRust(t *testing.T) {
	items := []Item{{
		Type:   "custom_tool_call_output",
		CallID: "code-mode",
		Data:   map[string]any{"content_items": []any{audioTranscriptPart("clip")}},
	}}
	CaptureToolAudioTranscripts(items, func(string) (string, bool) { return "", false })
	if got := items[0].Text; got != toolAudioTranscriptOmitted {
		t.Fatalf("replacement text = %q", got)
	}
	if _, kept := items[0].Data["content_items"]; kept {
		t.Fatalf("missing audio content survived: %#v", items[0].Data)
	}
}
