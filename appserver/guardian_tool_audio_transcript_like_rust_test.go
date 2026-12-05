package appserver

import (
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

// Rust #65817: file-backed tool speech is emitted immediately before its
// ordinary result, attributed to the call (or qualified standalone tool), and
// multiple over-budget recordings produce only one omission entry.
func TestGuardianCollectsFileBackedToolAudioTranscriptsLikeRust(t *testing.T) {
	call := session.Item{
		ID: "result", Type: "function_call_output", CallID: "recordings",
		Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_audio", "file_id": "first"},
			map[string]any{"type": "input_audio", "file_id": "first"},
			map[string]any{"type": "input_audio", "file_id": "omitted"},
			map[string]any{"type": "input_audio", "file_id": "also-omitted"},
			map[string]any{"type": "input_audio", "file_id": "silence"},
		}},
	}
	session.MergeItemHarnessMetadata(&call, map[string]any{
		"tool_audio_budget_applied": true,
		"file_audio_transcripts": map[string]string{
			"first":   "Speech from the first recording.",
			"silence": "",
		},
		"omitted_tool_audio_transcripts": []string{"omitted", "also-omitted"},
	})
	standalone := session.Item{
		ID: "standalone", Type: "function_call_output", Name: "recording", Namespace: "meeting",
		Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_audio", "file_id": "standalone"},
		}},
	}
	session.MergeItemHarnessMetadata(&standalone, map[string]any{
		"tool_audio_budget_applied": true,
		"file_audio_transcripts":    map[string]string{"standalone": "Speech from the meeting."},
	})
	router := guardianProfileTestRouter(t, []session.Item{call, standalone})
	selection := router.guardianReviewTranscriptSelection(guardianProfileTestThreadID)

	var audio []string
	for _, entry := range selection.Entries {
		if entry.AudioTranscript {
			audio = append(audio, entry.LineRole+": "+entry.Text)
		}
	}
	if len(audio) != 3 {
		t.Fatalf("audio entries = %#v", audio)
	}
	if !strings.Contains(audio[0], `tool audio transcript (call "recordings")`) ||
		!strings.Contains(audio[0], "Speech from the first recording.") {
		t.Fatalf("call transcript = %q", audio[0])
	}
	if !strings.Contains(audio[1], "reached its transcript budget") {
		t.Fatalf("budget omission = %q", audio[1])
	}
	if !strings.Contains(audio[2], `tool audio transcript (tool "meeting.recording")`) ||
		!strings.Contains(audio[2], "Speech from the meeting.") {
		t.Fatalf("standalone transcript = %q", audio[2])
	}
}

func TestFreshChildRetainsInheritedToolAudioTranscriptLikeRust(t *testing.T) {
	item := session.Item{
		ID: "retained-recording", Type: "function_call_output", Name: "recording",
		Data: map[string]any{"content_items": []any{
			map[string]any{"type": "input_audio", "file_id": "file_parent_recording"},
		}},
	}
	session.MergeItemHarnessMetadata(&item, map[string]any{
		"retain_in_children":            true,
		"fallback_token_limit_override": 50,
		"tool_audio_budget_applied":     true,
		"file_audio_transcripts": map[string]string{
			"file_parent_recording": "Speech from the retained recording.",
		},
	})
	inherited := retainedItemsForFreshChild(&session.Record{Items: []session.Item{item}}, time.Now().UTC())
	if len(inherited) != 1 {
		t.Fatalf("inherited items = %#v", inherited)
	}
	metadata := session.ItemHarnessMetadata(&inherited[0])
	if applied, _ := metadata["tool_audio_budget_applied"].(bool); !applied {
		t.Fatalf("inherited metadata = %#v", metadata)
	}
	if got := session.ItemFileAudioTranscripts(&inherited[0])["file_parent_recording"]; got != "Speech from the retained recording." {
		t.Fatalf("inherited transcript = %q", got)
	}
}
