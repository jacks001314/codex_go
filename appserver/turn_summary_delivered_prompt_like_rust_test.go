package appserver

import (
	"encoding/json"
	"testing"
)

const deliveredPromptEnvelope = "<codex_delegation>\n  <source_thread_id>parent</source_thread_id>\n  <input>Inspect the failing build.</input>\n</codex_delegation>"

func deliveredPromptThreadItem(id string) ThreadItem {
	return ThreadItem{
		ID:   id,
		Type: "functionCallOutput",
		Data: map[string]any{
			"namespace": "codex_app",
			"name":      "create_thread",
			"output":    deliveredPromptEnvelope,
		},
	}
}

// Rust #67995: a delegated or scheduled turn opens with the tool output that
// delivered its prompt, so the summary keeps that prompt instead of jumping to
// a later steering message.
func TestTurnSummaryKeepsDeliveredPromptLikeRust(t *testing.T) {
	items := []ThreadItem{
		{ID: "compact", Type: "contextCompaction"},
		deliveredPromptThreadItem("delegated-prompt"),
		{ID: "steer", Type: "userMessage", Role: "user", Text: "also check the tests"},
		{ID: "answer", Type: "agentMessage", Role: "assistant", Text: "done"},
	}
	summary := summarizeTurnItems(items, TurnStatusCompleted)
	if len(summary) != 2 || summary[0].ID != "delegated-prompt" || summary[1].ID != "answer" {
		t.Fatalf("summary = %#v, want the delivered prompt and the final answer", summary)
	}
}

// Without a delivered prompt the first user message stays the opening item, and
// a delivered prompt that only follows another item is not the turn's prompt.
func TestTurnSummaryFallsBackToFirstUserMessageLikeRust(t *testing.T) {
	userFirst := []ThreadItem{
		{ID: "receipt", Type: "functionCallOutput", Data: map[string]any{
			"namespace": "codex_app",
			"name":      "create_thread",
			"output":    "thread created",
		}},
		{ID: "user", Type: "userMessage", Role: "user", Text: "plain prompt"},
		{ID: "answer", Type: "agentMessage", Role: "assistant", Text: "done"},
	}
	summary := summarizeTurnItems(userFirst, TurnStatusCompleted)
	if len(summary) != 2 || summary[0].ID != "user" || summary[1].ID != "answer" {
		t.Fatalf("summary = %#v, want the first user message and the final answer", summary)
	}

	lateDelivered := []ThreadItem{
		{ID: "receipt", Type: "functionCallOutput", Data: map[string]any{
			"namespace": "codex_app",
			"name":      "create_thread",
			"output":    "thread created",
		}},
		deliveredPromptThreadItem("late-prompt"),
		{ID: "answer", Type: "agentMessage", Role: "assistant", Text: "done"},
	}
	summary = summarizeTurnItems(lateDelivered, TurnStatusCompleted)
	if len(summary) != 1 || summary[0].ID != "answer" {
		t.Fatalf("summary = %#v, want only the final answer", summary)
	}
}

// Stored summaries read the public item JSON back, so the output body and the
// namespace have to survive decoding for the opening prompt to be recognized.
func TestStoredSummaryKeepsDeliveredPromptLikeRust(t *testing.T) {
	stored := []byte(`[
		{"id":"compact","type":"contextCompaction"},
		{"id":"delegated-prompt","type":"functionCallOutput","namespace":"codex_app","name":"create_thread","output":"<codex_delegation>\n  <source_thread_id>parent</source_thread_id>\n  <input>Inspect it.</input>\n</codex_delegation>"},
		{"id":"steer","type":"userMessage","text":"also check the tests"},
		{"id":"answer","type":"agentMessage","text":"done"}
	]`)
	var raw []json.RawMessage
	if err := json.Unmarshal(stored, &raw); err != nil {
		t.Fatalf("decode stored items: %v", err)
	}
	items := make([]ThreadItem, 0, len(raw))
	for _, payload := range raw {
		var item ThreadItem
		if err := json.Unmarshal(payload, &item); err != nil {
			t.Fatalf("decode stored item: %v", err)
		}
		items = append(items, item)
	}
	summary := summarizeTurnItems(items, TurnStatusCompleted)
	if len(summary) != 2 || summary[0].ID != "delegated-prompt" || summary[1].ID != "answer" {
		t.Fatalf("summary = %#v, want the stored delivered prompt and the final answer", summary)
	}
}
