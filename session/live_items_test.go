package session

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLiveThreadItemsLifecycleAndMissingItems(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	store := NewStore(root)
	live := OpenLiveThreadItems(store, "thread-live", "turn-2")
	if live == nil {
		t.Fatal("OpenLiveThreadItems() = nil")
	}
	live.Append(
		Item{ID: "assistant-2", Type: "agent_message", Role: "assistant", Text: "Checking the repo."},
		Item{ID: "output-1", Type: "tool_output", CallID: "call-1", Text: "clean"},
	)

	// The registry is keyed by store root, so a second Store instance over the
	// same sessions directory sees the process-owned overlay.
	other := NewStore(root)
	items := other.LiveItems("thread-live").Snapshot()
	if len(items) != 2 || items[0].ID != "assistant-2" || items[1].CallID != "call-1" {
		t.Fatalf("Snapshot() = %#v", items)
	}

	missing := MissingItems([]Item{{ID: "output-final", Type: "tool_output", CallID: "call-1", Text: "clean"}}, items)
	if len(missing) != 1 || missing[0].ID != "assistant-2" {
		t.Fatalf("MissingItems() = %#v, want only the assistant item", missing)
	}

	live.Close()
	if other.LiveItems("thread-live") != nil {
		t.Fatal("LiveItems() still returns a closed overlay")
	}
}

func TestLiveThreadItemsRebaseDropsRunningSuffix(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := OpenLiveThreadItems(store, "thread-live", "turn-2")
	defer live.Close()
	live.Append(Item{ID: "assistant-2", Type: "agent_message", Role: "assistant", Text: "before compaction"})

	saveErr := errors.New("save failed")
	if err := live.Rebase(func() error { return saveErr }); !errors.Is(err, saveErr) {
		t.Fatalf("Rebase() error = %v, want %v", err, saveErr)
	}
	if items := live.Snapshot(); len(items) != 1 {
		t.Fatalf("Snapshot() after failed rebase = %#v, want the suffix retained", items)
	}
	if err := live.Rebase(nil); err != nil {
		t.Fatalf("Rebase(nil) error = %v", err)
	}
	if items := live.Snapshot(); len(items) != 0 {
		t.Fatalf("Snapshot() after rebase = %#v, want empty", items)
	}
}

func TestLiveThreadItemsUpsertEnrichesCallInPlace(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := OpenLiveThreadItems(store, "thread-live-upsert", "turn-2")
	defer live.Close()
	createdAt := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	live.Append(
		Item{ID: "assistant-2", Type: "agent_message", Role: "assistant", Text: "Checking."},
		Item{
			ID:        "tool-call-turn-2-call-1",
			Type:      "function_call",
			Name:      "mcp__codex_apps__calendar.create_event",
			CallID:    "call-1",
			Text:      `{"title":"standup"}`,
			CreatedAt: createdAt,
			Data:      map[string]any{"call_id": "call-1", "mcpToolCall": false},
		},
	)
	// The completion boundary resolves MCP display metadata for the same call.
	live.Upsert(Item{
		ID:        "tool-call-turn-2-call-1",
		Type:      "function_call",
		Name:      "mcp__codex_apps__calendar.create_event",
		CallID:    "call-1",
		Text:      `{"title":"standup"}`,
		CreatedAt: createdAt.Add(time.Second),
		Data: map[string]any{
			"call_id":       "call-1",
			"mcpToolCall":   true,
			"server":        "codex_apps__calendar",
			"tool":          "create_event",
			"environmentId": "env-1",
		},
		Metadata: map[string]any{"turnId": "turn-2", "startedAtMs": createdAt.UnixMilli()},
	})
	live.Upsert(Item{ID: "tool-output-turn-2-call-1", Type: "tool_output", CallID: "call-1", Text: "created"})

	items := live.Snapshot()
	if len(items) != 3 {
		t.Fatalf("snapshot = %#v, want assistant, enriched call, and output", items)
	}
	if items[0].Type != "agent_message" || items[1].CallID != "call-1" || items[2].Type != "tool_output" {
		t.Fatalf("order changed: %#v", items)
	}
	call := items[1]
	if call.Data["mcpToolCall"] != true || call.Data["server"] != "codex_apps__calendar" ||
		call.Data["tool"] != "create_event" || call.Data["environmentId"] != "env-1" {
		t.Fatalf("enriched call data = %#v", call.Data)
	}
	if !call.CreatedAt.Equal(createdAt) {
		t.Fatalf("call CreatedAt = %v, want original %v", call.CreatedAt, createdAt)
	}
	if call.Metadata["startedAtMs"] != createdAt.UnixMilli() {
		t.Fatalf("call Metadata = %#v, want startedAtMs from the later projection", call.Metadata)
	}
}
