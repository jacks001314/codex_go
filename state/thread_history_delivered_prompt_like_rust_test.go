package state

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"codex_go/rollout"
)

// appendStoredPromptItem records one completed item in the rollout the way the
// app-server writes it, so the projection can choose the turn's opening prompt.
func appendStoredPromptItem(t *testing.T, recorder *rollout.Recorder, turnID string, at time.Time, item map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"type": "item_completed", "turn_id": turnID, "item": item})
	if err != nil {
		t.Fatalf("marshal item_completed: %v", err)
	}
	if err := recorder.AppendLine(rollout.Line{Type: "event_msg", Timestamp: at.Format(time.RFC3339Nano), Payload: payload}); err != nil {
		t.Fatalf("AppendLine() error = %v", err)
	}
}

const storedDelegation = "<codex_delegation>\n  <source_thread_id>parent</source_thread_id>\n  <input>Inspect the failing build.</input>\n</codex_delegation>"

// projectedFirstUserItemID projects one turn built from the given items and
// returns the stored opening prompt row.
func projectedFirstUserItemID(t *testing.T, items func(t *testing.T, recorder *rollout.Recorder, at time.Time)) (string, bool) {
	t.Helper()
	home := t.TempDir()
	runtime := newBackfillTestRuntimeAt(t, home)
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, ThreadID: "prompt-thread", Source: "cli", ThreadSource: "user",
		CWD: "/workspace", ModelProvider: "openai", HistoryMode: "paginated",
		MemoryMode: "disabled", CLIVersion: "1.2.3", Now: now,
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	if err := recorder.AppendTurnStartedWithRoot("", "turn-1", now); err != nil {
		t.Fatalf("AppendTurnStartedWithRoot() error = %v", err)
	}
	items(t, recorder, now)
	payload, err := json.Marshal(map[string]any{"type": "turn_complete", "turn_id": "turn-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendLine(rollout.Line{Type: "event_msg", Timestamp: now.Add(time.Minute).Format(time.RFC3339Nano), Payload: payload}); err != nil {
		t.Fatalf("AppendLine() error = %v", err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	ctx := context.Background()
	db, err := runtime.ThreadHistoryDB(ctx)
	if err != nil {
		t.Fatalf("ThreadHistoryDB() error = %v", err)
	}
	if err := MaterializeThreadHistory(ctx, db, "prompt-thread", path, 0, nil); err != nil {
		t.Fatalf("MaterializeThreadHistory() error = %v", err)
	}
	var first *string
	if err := db.QueryRowContext(ctx, `SELECT first_user_item_id FROM thread_turns WHERE thread_id = ? AND turn_id = ?`, "prompt-thread", "turn-1").Scan(&first); err != nil {
		t.Fatalf("read first_user_item_id: %v", err)
	}
	if first == nil {
		return "", false
	}
	return *first, true
}

// Rust #67995: a delegated turn opens with the tool output that delivered its
// prompt, so a later steering message is not recorded as the opening prompt.
func TestDeliveredPromptBecomesFirstUserItemLikeRust(t *testing.T) {
	first, ok := projectedFirstUserItemID(t, func(t *testing.T, recorder *rollout.Recorder, at time.Time) {
		appendStoredPromptItem(t, recorder, "turn-1", at.Add(time.Second), map[string]any{
			"id": "compact-1", "type": "ContextCompaction",
		})
		appendStoredPromptItem(t, recorder, "turn-1", at.Add(2*time.Second), map[string]any{
			"id": "delegated-prompt", "type": "FunctionCallOutput",
			"namespace": "codex_app", "name": "create_thread", "output": storedDelegation,
		})
		appendStoredPromptItem(t, recorder, "turn-1", at.Add(3*time.Second), map[string]any{
			"id": "steer-1", "type": "UserMessage", "content": []map[string]any{{"type": "input_text", "text": "also check the tests"}},
		})
		appendStoredPromptItem(t, recorder, "turn-1", at.Add(4*time.Second), map[string]any{
			"id": "answer-1", "type": "AgentMessage", "content": []map[string]any{{"type": "output_text", "text": "done"}},
		})
	})
	if !ok || first != "delegated-prompt" {
		t.Fatalf("first_user_item_id = %q (set=%v), want the delivered prompt", first, ok)
	}
}

// A plain tool receipt never opens the turn, and a delivered prompt that only
// follows another item is not the prompt.
func TestStoredPromptFallsBackToUserMessageLikeRust(t *testing.T) {
	cases := []struct {
		name  string
		items []map[string]any
		want  string
	}{
		{
			name: "plain receipt then user message",
			items: []map[string]any{
				{"id": "receipt", "type": "FunctionCallOutput", "namespace": "codex_app", "name": "create_thread", "output": "thread created"},
				{"id": "user-1", "type": "UserMessage", "content": []map[string]any{{"type": "input_text", "text": "plain prompt"}}},
			},
			want: "user-1",
		},
		{
			name: "delivered prompt after another item",
			items: []map[string]any{
				{"id": "receipt", "type": "FunctionCallOutput", "namespace": "codex_app", "name": "create_thread", "output": "thread created"},
				{"id": "late-prompt", "type": "FunctionCallOutput", "namespace": "codex_app", "name": "create_thread", "output": storedDelegation},
				{"id": "user-1", "type": "UserMessage", "content": []map[string]any{{"type": "input_text", "text": "steer"}}},
			},
			want: "user-1",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			first, ok := projectedFirstUserItemID(t, func(t *testing.T, recorder *rollout.Recorder, at time.Time) {
				for index, item := range testCase.items {
					appendStoredPromptItem(t, recorder, "turn-1", at.Add(time.Duration(index+1)*time.Second), item)
				}
			})
			if !ok || first != testCase.want {
				t.Fatalf("first_user_item_id = %q (set=%v), want %q", first, ok, testCase.want)
			}
		})
	}
}
