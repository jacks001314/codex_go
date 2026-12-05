package session

import (
	"errors"
	"reflect"
	"testing"
)

func userAudioTranscriptItem(fileIDs ...string) Item {
	content := make([]ContentPart, 0, len(fileIDs)+1)
	content = append(content, ContentPart{Type: "input_text", Text: "Check this recording."})
	for _, fileID := range fileIDs {
		content = append(content, ContentPart{Type: "input_audio", FileID: fileID})
	}
	return Item{ID: "user-audio", Type: "message", Role: "user", Content: content}
}

// Rust #65739: every non-rejected uploaded recording must resolve before the
// user input is admitted.
func TestCaptureUserAudioTranscriptsRequiresEveryNonRejectedFileLikeRust(t *testing.T) {
	item := userAudioTranscriptItem("file-missing")
	err := CaptureUserAudioTranscripts(&item, func(string) (string, bool) { return "", false }, nil)
	if !errors.Is(err, ErrIncompleteAudioTranscriptBatch) {
		t.Fatalf("error = %v, want incomplete batch", err)
	}
	if got := err.Error(); got != "audio transcript provider returned an incomplete batch" {
		t.Fatalf("error text = %q", got)
	}
	if transcripts := ItemFileAudioTranscripts(&item); len(transcripts) != 0 {
		t.Fatalf("transcripts = %#v, want none", transcripts)
	}
}

// Rust #65739: a rejected upload does not require a transcript, and an entry
// already carried by the envelope is reused instead of querying the host again.
func TestCaptureUserAudioTranscriptsSkipsRejectedAndKeepsPreloadedLikeRust(t *testing.T) {
	item := userAudioTranscriptItem("file_keep", "file_rejected", "file_cached")
	MergeItemHarnessMetadata(&item, map[string]any{
		"file_audio_transcripts": map[string]string{"file_cached": "cached speech"},
	})
	calls := []string{}
	err := CaptureUserAudioTranscripts(&item, func(fileID string) (string, bool) {
		calls = append(calls, fileID)
		if fileID == "file_keep" {
			return "host speech", true
		}
		return "", false
	}, map[string]struct{}{"file_rejected": {}})
	if err != nil {
		t.Fatalf("CaptureUserAudioTranscripts() error = %v", err)
	}
	if !reflect.DeepEqual(calls, []string{"file_keep"}) {
		t.Fatalf("provider calls = %#v", calls)
	}
	transcripts := ItemFileAudioTranscripts(&item)
	want := map[string]string{"file_cached": "cached speech", "file_keep": "host speech"}
	if !reflect.DeepEqual(transcripts, want) {
		t.Fatalf("transcripts = %#v, want %#v", transcripts, want)
	}
}

// Completed silence is a resolved transcript, not a cache miss.
func TestCaptureUserAudioTranscriptsKeepsCompletedSilenceLikeRust(t *testing.T) {
	item := userAudioTranscriptItem("file_silence")
	if err := CaptureUserAudioTranscripts(&item, func(string) (string, bool) { return "", true }, nil); err != nil {
		t.Fatalf("CaptureUserAudioTranscripts() error = %v", err)
	}
	transcripts := ItemFileAudioTranscripts(&item)
	text, ok := transcripts["file_silence"]
	if !ok || text != "" {
		t.Fatalf("transcripts = %#v", transcripts)
	}
}
