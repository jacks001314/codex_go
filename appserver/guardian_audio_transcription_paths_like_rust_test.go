package appserver

// Mirrors Rust #66512's admission point: typed prompts and injected client
// messages pass the same transcription check before their recordings enter
// history, a failed required transcription rejects the message, and the
// transcripts never reach the model that answers the parent turn.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"codex_go/audioutil"
	"codex_go/auth"
	"codex_go/config"
	"codex_go/session"
)

// guardianAudioInjectFixture builds a router that reaches a transcribable
// backend and persists history, so the injected path can be observed end to end.
func guardianAudioInjectFixture(t *testing.T, failing *atomic.Bool) (*RuntimeRouter, *session.Store) {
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/backend-api/transcribe" {
			http.NotFound(w, request)
			return
		}
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "injected spoken instruction"})
	}))
	t.Cleanup(backend.Close)
	configText := "chatgpt_base_url = \"" + backend.URL + "/backend-api\"\n\n[features]\nguardian_audio_transcription = true\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(t.TempDir())
	threadRouter := NewRouter(store)
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		Account:      auth.NewAccountManager(),
		Config:       config.NewConfigService(home),
		DefaultCWD:   t.TempDir(),
	})
	router.rememberConnectionClientInfo("default", ClientInfo{Name: "test", Version: "1"})
	return router, store
}

func TestInjectedInlineAudioIsTranscribedBeforeHistoryLikeRust(t *testing.T) {
	var failing atomic.Bool
	router, store := guardianAudioInjectFixture(t, &failing)
	started := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if started.Error != nil {
		t.Fatalf("thread/start error = %v", started.Error)
	}
	threadID := started.Result.(*ThreadStartResponse).Thread.ID
	router.markResponseThreadLoaded(started.Result, "default")
	audioURL := audioutil.AudioDataURL("audio/wav", []byte("clip"))
	raw, err := json.Marshal(map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{
			map[string]any{"type": "input_text", "text": "keep me"},
			map[string]any{"type": "input_audio", "audio_url": audioURL},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	response := router.Handle(requestWithParams(t, IntID(2), MethodThreadInjectItems, ThreadInjectItemsParams{
		ThreadID: threadID,
		Items:    []json.RawMessage{raw},
	}))
	if response.Error != nil {
		t.Fatalf("inject response error = %+v", response.Error)
	}
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatal(err)
	}
	var injected *session.Item
	for i := range record.Items {
		if session.ItemHasInlineUserAudio(&record.Items[i]) {
			injected = &record.Items[i]
		}
	}
	if injected == nil {
		t.Fatal("injected message lost its inline recording")
	}
	slots := session.ItemInlineAudioTranscripts(injected)
	if len(slots) != 1 || slots[0] == nil || *slots[0] != "injected spoken instruction" {
		t.Fatalf("inline transcripts = %#v, want the injected recording transcribed", slots)
	}

	// A required transcription that fails rejects the injection instead of
	// admitting speech Guardian would never see.
	failing.Store(true)
	before := len(record.Items)
	rejected := router.Handle(requestWithParams(t, IntID(3), MethodThreadInjectItems, ThreadInjectItemsParams{
		ThreadID: threadID,
		Items:    []json.RawMessage{raw},
	}))
	if rejected.Error == nil {
		t.Fatal("a failed injected transcription was accepted")
	}
	after, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Items) != before {
		t.Fatalf("rejected injection changed history: %d -> %d items", before, len(after.Items))
	}
}

// The transcripts live in history metadata, which never becomes model input:
// only the recording itself reaches the model that answers the parent turn.
func TestInlineAudioTranscriptsStayOutOfModelInputLikeRust(t *testing.T) {
	const spoken = "spoken instruction that must not reach the model"
	item := session.Item{
		ID:      "prompt-1",
		Type:    "message",
		Role:    "user",
		Content: []session.ContentPart{{Type: "input_audio", AudioURL: audioutil.AudioDataURL("audio/wav", []byte("clip"))}},
	}
	transcribe := func(_ context.Context, clips []session.InlineAudioClip) []*string {
		slots := make([]*string, len(clips))
		for i := range slots {
			text := spoken
			slots[i] = &text
		}
		return slots
	}
	if err := session.CaptureInlineUserAudioTranscripts(context.Background(), &item, transcribe); err != nil {
		t.Fatalf("CaptureInlineUserAudioTranscripts() error = %v", err)
	}
	if got := session.ItemInlineAudioTranscripts(&item); len(got) != 1 || got[0] == nil || *got[0] != spoken {
		t.Fatalf("stored slots = %#v, want the transcript in metadata", got)
	}
	encoded, err := json.Marshal(session.InputItemsFromItems([]session.Item{item}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), spoken) {
		t.Fatalf("model input = %s, want no transcript text", encoded)
	}
	if !strings.Contains(string(encoded), "audio_url") {
		t.Fatalf("model input = %s, want the recording itself preserved", encoded)
	}
}
