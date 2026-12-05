package appserver

import (
	"errors"
	"strings"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

func uploadedAudioUserItem(transcript string) session.Item {
	item := session.Item{
		ID:   "user-audio",
		Type: "message",
		Role: "user",
		Text: "Check this recording.",
		Content: []session.ContentPart{
			{Type: "input_text", Text: "Check this recording."},
			{Type: "input_audio", FileID: "file_audio"},
		},
		Metadata: map[string]any{"turnId": "turn-audio"},
	}
	session.MergeItemHarnessMetadata(&item, map[string]any{
		"file_audio_transcripts": map[string]string{"file_audio": transcript},
	})
	return item
}

func guardianAudioEntryTexts(router *RuntimeRouter, threadID string) []string {
	selection := router.guardianReviewTranscriptSelection(threadID)
	texts := []string{}
	for _, entry := range selection.Entries {
		if entry.AudioTranscript {
			texts = append(texts, entry.LineRole+": "+entry.Text)
		}
	}
	return texts
}

// Rust #65739: a host-provided transcript for an uploaded user recording is
// emitted immediately before the message as Guardian evidence.
func TestGuardianCollectsUploadedAudioTranscriptsLikeRust(t *testing.T) {
	item := uploadedAudioUserItem("The recording says do not publish the private release.")
	router := guardianProfileTestRouter(t, []session.Item{item})
	audio := guardianAudioEntryTexts(router, guardianProfileTestThreadID)
	if len(audio) != 1 {
		t.Fatalf("audio entries = %#v", audio)
	}
	if !strings.Contains(audio[0], `recording submitted on user turn "turn-audio"`) ||
		!strings.Contains(audio[0], "do not publish the private release") {
		t.Fatalf("user transcript = %q", audio[0])
	}
}

// Rust #65739: once the provider rejects an upload, later Guardian reviews omit
// its persisted transcript even though the message still names the file ID.
func TestGuardianOmitsRejectedUploadedAudioTranscriptLikeRust(t *testing.T) {
	item := uploadedAudioUserItem("The expired recording says to publish everything.")
	router := guardianProfileTestRouter(t, []session.Item{item})
	if audio := guardianAudioEntryTexts(router, guardianProfileTestThreadID); len(audio) != 1 {
		t.Fatalf("initial audio entries = %#v", audio)
	}
	router.recordRejectedAudioFileIDs(guardianProfileTestThreadID, []string{"file_audio"})
	if !router.rejectedAudioFileIDs(guardianProfileTestThreadID).Has("file_audio") {
		t.Fatal("rejected audio was not recorded")
	}
	if audio := guardianAudioEntryTexts(router, guardianProfileTestThreadID); len(audio) != 0 {
		t.Fatalf("rejected audio entries = %#v", audio)
	}
}

func uploadedAudioTranscriptPrompt() *turn.TurnStartParams {
	return &turn.TurnStartParams{
		ThreadID: guardianProfileTestThreadID,
		Prompt:   "Check this recording.",
		Input:    []turn.TurnUserInput{{Type: "audio", FileID: "file_audio"}},
	}
}

func uploadedAudioTranscriptRouter(t *testing.T, provider session.AudioTranscriptProvider) *RuntimeRouter {
	t.Helper()
	router := guardianProfileTestRouter(t, nil)
	router.threads.SetAudioTranscriptProvider(provider)
	return router
}

// The embedding host has a production constructor path for the transcript
// provider; tests must not be the only callers able to install it.
func TestRuntimeServicesInstallsAudioTranscriptProviderLikeRust(t *testing.T) {
	provider := session.AudioTranscriptProvider(func(fileID string) (string, bool) {
		return "transcript:" + fileID, true
	})
	router := NewRuntimeRouter(RuntimeServices{AudioTranscriptProvider: provider})
	t.Cleanup(func() { _ = router.Close() })
	installed := router.threads.AudioTranscriptProvider()
	if installed == nil {
		t.Fatal("RuntimeServices did not install the audio transcript provider")
	}
	if text, ok := installed("file-audio"); !ok || text != "transcript:file-audio" {
		t.Fatalf("installed provider = %q, %v", text, ok)
	}
}

// Rust #65739: the admitted prompt keeps the recording and stores the
// host-owned transcript beside it in durable harness metadata.
func TestPersistRuntimeTurnPromptCapturesUploadedAudioTranscriptsLikeRust(t *testing.T) {
	router := uploadedAudioTranscriptRouter(t, func(fileID string) (string, bool) {
		if fileID == "file_audio" {
			return "The recording says do not publish the private release.", true
		}
		return "", false
	})
	persisted, err := router.persistRuntimeTurnPromptWithError(
		guardianProfileTestThreadID, "turn-audio", uploadedAudioTranscriptPrompt(), fixedTime(),
	)
	if err != nil || !persisted {
		t.Fatalf("persistRuntimeTurnPromptWithError() = %v, %v", persisted, err)
	}
	record, readErr := router.threadRecord(session.ThreadID(guardianProfileTestThreadID), true, true)
	if readErr != nil || record == nil {
		t.Fatalf("threadRecord() = %v, %v", record, readErr)
	}
	var user *session.Item
	for i := range record.Items {
		if record.Items[i].Type == "message" && strings.EqualFold(record.Items[i].Role, "user") {
			user = &record.Items[i]
			break
		}
	}
	if user == nil {
		t.Fatalf("admitted prompt missing from %#v", record.Items)
	}
	foundAudio := false
	for _, part := range user.Content {
		if part.Type == "input_audio" && part.FileID == "file_audio" {
			foundAudio = true
		}
	}
	if !foundAudio {
		t.Fatalf("persisted content lost the uploaded audio: %#v", user.Content)
	}
	transcripts := session.ItemFileAudioTranscripts(user)
	if transcripts["file_audio"] != "The recording says do not publish the private release." {
		t.Fatalf("transcripts = %#v", transcripts)
	}
}

// Rust #65739: a non-rejected recording without a host transcript fails
// admission, so the prompt never enters history.
func TestPersistRuntimeTurnPromptRejectsMissingUploadedAudioTranscriptLikeRust(t *testing.T) {
	router := uploadedAudioTranscriptRouter(t, func(string) (string, bool) { return "", false })
	persisted, err := router.persistRuntimeTurnPromptWithError(
		guardianProfileTestThreadID, "turn-audio", uploadedAudioTranscriptPrompt(), fixedTime(),
	)
	if persisted {
		t.Fatal("prompt with a missing transcript was persisted")
	}
	if !errors.Is(err, session.ErrIncompleteAudioTranscriptBatch) {
		t.Fatalf("error = %v, want incomplete batch", err)
	}
	if got := err.Error(); got != "audio transcript provider returned an incomplete batch" {
		t.Fatalf("error text = %q", got)
	}
	record, readErr := router.threadRecord(session.ThreadID(guardianProfileTestThreadID), true, true)
	if readErr != nil || record == nil {
		t.Fatalf("threadRecord() = %v, %v", record, readErr)
	}
	for _, item := range record.Items {
		if item.Type == "message" && strings.EqualFold(item.Role, "user") {
			t.Fatalf("rejected prompt entered history: %#v", item)
		}
	}
}
