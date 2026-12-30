package appserver

import (
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/session"
)

func TestSessionItemsFromCompactItemsPreservesInlineAudioURL(t *testing.T) {
	audioURL := "data:audio/wav;base64,UklGRg=="
	items := []compact.Item{{
		ID:   "u1",
		Type: "message",
		Role: "user",
		Content: []compact.ContentPart{
			{Type: "input_text", Text: "listen"},
			{Type: "input_audio", AudioURL: audioURL},
		},
	}}
	sessionItems := sessionItemsFromCompactItems(items, time.Now().UTC())
	if len(sessionItems) != 1 || len(sessionItems[0].Content) != 2 {
		t.Fatalf("sessionItems = %#v", sessionItems)
	}
	if sessionItems[0].Content[1].AudioURL != audioURL {
		t.Fatalf("AudioURL = %q, want %q", sessionItems[0].Content[1].AudioURL, audioURL)
	}
	roundTrip := session.InputItemsFromItems(sessionItems, &session.HistoryBuildOptions{IncludeToolOutputs: true})
	if len(roundTrip) != 1 {
		t.Fatalf("roundTrip = %#v", roundTrip)
	}
	message := roundTrip[0].(map[string]any)
	content, ok := message["content"].([]map[string]any)
	if !ok || len(content) != 2 || content[1]["audio_url"] != audioURL {
		t.Fatalf("roundTrip message = %#v", message)
	}
}
