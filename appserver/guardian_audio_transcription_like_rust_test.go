package appserver

// Mirrors Rust #66512: inline recordings are transcribed for a thread that
// enabled `guardian_audio_transcription` under ChatGPT authentication, and the
// transcripts land in the prompt's durable history metadata. Every other thread
// keeps its recordings without transcripts.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"codex_go/audioutil"
	"codex_go/auth"
	"codex_go/config"
	"codex_go/session"
)

func guardianAudioTranscriptionRouter(t *testing.T, enabled bool, failing bool) (*RuntimeRouter, *int) {
	t.Helper()
	clearAuthEnvAppserver(t)
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token": "guardian-audio-token",
			"account_id":   "workspace-1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	transcriptions := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/backend-api/transcribe" {
			http.NotFound(w, request)
			return
		}
		transcriptions++
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "spoken instruction"})
	}))
	t.Cleanup(backend.Close)
	configText := "chatgpt_base_url = \"" + backend.URL + "/backend-api\"\n"
	if enabled {
		configText += "\n[features]\nguardian_audio_transcription = true\n"
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		Account: auth.NewAccountManager(),
		Config:  config.NewConfigService(home),
	})
	return router, &transcriptions
}

func guardianAudioPromptItem(t *testing.T) session.Item {
	t.Helper()
	return session.Item{
		ID:      "prompt-1",
		Type:    "message",
		Role:    "user",
		Content: []session.ContentPart{{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte("clip"))}},
	}
}

func TestGuardianAudioTranscriptionCapturesInlineRecordingLikeRust(t *testing.T) {
	router, transcriptions := guardianAudioTranscriptionRouter(t, true, false)
	item := guardianAudioPromptItem(t)
	if err := router.captureUserAudioTranscriptsForPrompt("thread-audio", &item); err != nil {
		t.Fatalf("captureUserAudioTranscriptsForPrompt() error = %v", err)
	}
	if *transcriptions != 1 {
		t.Fatalf("transcription requests = %d, want the inline recording sent once", *transcriptions)
	}
	transcripts := session.ItemInlineAudioTranscripts(&item)
	if len(transcripts) != 1 || transcripts[0] == nil || *transcripts[0] != "spoken instruction" {
		t.Fatalf("inline transcripts = %#v, want the endpoint text", transcripts)
	}
}

func TestGuardianAudioTranscriptionStaysOffByDefaultLikeRust(t *testing.T) {
	router, transcriptions := guardianAudioTranscriptionRouter(t, false, false)
	item := guardianAudioPromptItem(t)
	if err := router.captureUserAudioTranscriptsForPrompt("thread-audio", &item); err != nil {
		t.Fatalf("captureUserAudioTranscriptsForPrompt() error = %v", err)
	}
	if *transcriptions != 0 {
		t.Fatalf("transcription requests = %d, want none while the feature is off", *transcriptions)
	}
	if transcripts := session.ItemInlineAudioTranscripts(&item); transcripts != nil {
		t.Fatalf("inline transcripts = %#v, want no slots", transcripts)
	}
}

// A failed transcription must reject the prompt rather than admit a recording
// whose speech Guardian would never see.
func TestGuardianAudioTranscriptionRejectsIncompleteBatchLikeRust(t *testing.T) {
	router, _ := guardianAudioTranscriptionRouter(t, true, true)
	item := guardianAudioPromptItem(t)
	if err := router.captureUserAudioTranscriptsForPrompt("thread-audio", &item); err == nil {
		t.Fatal("a failed transcription was accepted")
	}
}
