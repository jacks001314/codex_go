package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codex_go/rollout"
	"codex_go/session"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// TestInteractiveLocalResumePagesStateHistoryLikeRust pins the embedded TUI to
// Rust's app-server history store. A Rust-only rollout has no Go snapshot, so a
// successful bounded resume proves the hot path did not read a flat JSON file.
func TestInteractiveLocalResumePagesStateHistoryLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("GCODE_HOME", "")
	t.Setenv("CODEX_SQLITE_HOME", "")
	const threadID = "019fdb85-0000-7000-8000-000000000001"
	now := time.Now().UTC()
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, ThreadID: threadID, SessionID: threadID,
		Source: "cli", CWD: home, ModelProvider: "openai",
		HistoryMode: "paginated", Now: now,
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	if err := recorder.AppendTurnStarted("turn-1", now); err != nil {
		t.Fatalf("AppendTurnStarted() error = %v", err)
	}
	for index := 0; index < interactiveHistoryItemPageLimit+7; index++ {
		item := rollout.Item{
			ID:   fmt.Sprintf("user-%03d", index),
			Type: "message",
			Role: "user",
			Text: fmt.Sprintf("message %03d", index),
			Data: map[string]any{"turn_id": "turn-1"},
		}
		if err := recorder.AppendItem(item); err != nil {
			t.Fatalf("AppendItem(%d) error = %v", index, err)
		}
	}
	if err := recorder.AppendTurnComplete("turn-1", now.Add(time.Second), 1000); err != nil {
		t.Fatalf("AppendTurnComplete() error = %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	store := session.NewStore(filepath.Join(home, "sessions"))
	backend, err := openInteractiveLocalSessionBackend(t.Context(), store)
	if err != nil {
		t.Fatalf("openInteractiveLocalSessionBackend() error = %v", err)
	}
	defer backend.Close()
	response, err := backend.resumeSession(t.Context(), codextui.SessionSelection{Target: codextui.SessionTarget{
		BackendID: codextui.ProcessBackendID(),
		ThreadID:  threadID,
	}})
	if err != nil {
		t.Fatalf("resumeSession() error = %v", err)
	}
	if !response.HasOlderHistory || response.OlderHistoryCursor == "" {
		t.Fatalf("resume page = %#v, want an older-history cursor", response)
	}
	if got := len(response.Messages); got != interactiveHistoryItemPageLimit+1 {
		// The newest page owns the completed turn's terminal separator.
		t.Fatalf("initial messages = %d, want %d", got, interactiveHistoryItemPageLimit+1)
	}
	loader := interactiveOlderHistoryLoaderWithBackend(backend, nil)
	older, err := loader(threadID, response.OlderHistoryCursor)
	if err != nil {
		t.Fatalf("older history error = %v", err)
	}
	if older.HasOlder || older.Cursor != "" {
		t.Fatalf("older page cursor = %q hasOlder=%v, want exhausted", older.Cursor, older.HasOlder)
	}
	if got := len(older.Messages); got != 7 {
		t.Fatalf("older messages = %d, want 7 without a duplicate completion separator", got)
	}
}

// TestInteractiveLocalSideForkUsesStateHistoryLikeRust proves /side does not
// hydrate the parent's flat snapshot or parse the complete rollout. The state
// database was reconciled before the malformed tail was appended, so only the
// Rust-style metadata plus physical history boundary can create the child.
func TestInteractiveLocalSideForkUsesStateHistoryLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("GCODE_HOME", "")
	t.Setenv("CODEX_SQLITE_HOME", "")
	const threadID = "019fdb85-0000-7000-8000-000000000002"
	now := time.Now().UTC()
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, ThreadID: threadID, SessionID: threadID,
		Source: "cli", CWD: home, ModelProvider: "openai",
		HistoryMode: "paginated", Now: now,
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	if err := recorder.AppendTurnStarted("turn-1", now); err != nil {
		t.Fatalf("AppendTurnStarted() error = %v", err)
	}
	if err := recorder.AppendItem(rollout.Item{ID: "user-1", Type: "user_message", Text: "parent", Data: map[string]any{"turn_id": "turn-1"}}); err != nil {
		t.Fatalf("AppendItem() error = %v", err)
	}
	if err := recorder.AppendTurnComplete("turn-1", now.Add(time.Second), 1000); err != nil {
		t.Fatalf("AppendTurnComplete() error = %v", err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	store := session.NewStore(filepath.Join(home, "sessions"))
	backend, err := openInteractiveLocalSessionBackend(t.Context(), store)
	if err != nil {
		t.Fatalf("openInteractiveLocalSessionBackend() error = %v", err)
	}
	defer backend.Close()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	if _, err := file.WriteString("{malformed-unindexed-tail\n"); err != nil {
		_ = file.Close()
		t.Fatalf("WriteString() error = %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close(tail) error = %v", err)
	}

	coordinator := newInteractiveLocalSideCoordinatorWithBackend(store, backend)
	response, err := coordinator.Start(codextea.SideStartParams{
		ParentThreadID:        threadID,
		Storage:               codextea.SideChatStorageAttached,
		RuntimeWorkspaceRoots: []string{home},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if !response.Storage.Attached() || response.SideThreadID == "" {
		t.Fatalf("side response = %#v, want a saved attached fork", response)
	}
}
