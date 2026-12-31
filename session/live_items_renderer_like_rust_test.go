package session

import (
	"path/filepath"
	"testing"
	"time"

	"codex_go/protocol"
)

func TestLiveThreadItemsPreserveAndCloneRendererFieldsLikeRust(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := OpenLiveThreadItems(store, "thread-live-render", "turn-live-render")
	defer live.Close()
	format := protocol.AgentMessageFormatIntelligentUI
	markdown := "**hello**"
	item := Item{
		ID: "msg-live", Type: "agent_message", Role: "assistant", Text: "<ui>hello</ui>",
		Metadata:      map[string]any{"turnId": "turn-live-render"},
		ContentFormat: &format,
		Rendering:     &protocol.RenderedAgentMessage{Markdown: &markdown},
	}
	live.Append(item)
	snapshot := live.Snapshot()
	if len(snapshot) != 1 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if snapshot[0].ContentFormat == nil || *snapshot[0].ContentFormat != format {
		t.Fatalf("snapshot format = %#v", snapshot[0].ContentFormat)
	}
	if snapshot[0].Rendering == nil || snapshot[0].Rendering.Markdown == nil || *snapshot[0].Rendering.Markdown != markdown {
		t.Fatalf("snapshot rendering = %#v", snapshot[0].Rendering)
	}
	*snapshot[0].ContentFormat = protocol.AgentMessageFormat("mutated")
	*snapshot[0].Rendering.Markdown = "mutated"
	again := live.Snapshot()
	if again[0].ContentFormat == nil || *again[0].ContentFormat != format {
		t.Fatalf("overlay format mutated: %#v", again[0].ContentFormat)
	}
	if again[0].Rendering == nil || again[0].Rendering.Markdown == nil || *again[0].Rendering.Markdown != markdown {
		t.Fatalf("overlay rendering mutated: %#v", again[0].Rendering)
	}
}

func TestLiveThreadItemsUpsertMergesRendererFieldsLikeRust(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := OpenLiveThreadItems(store, "thread-live-render-upsert", "turn-live-render-upsert")
	defer live.Close()
	createdAt := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	live.Append(Item{
		ID: "msg-upsert", Type: "agent_message", Role: "assistant", Text: "<ui>hello</ui>",
		Metadata: map[string]any{"turnId": "turn-live-render-upsert"}, CreatedAt: createdAt,
	})
	format := protocol.AgentMessageFormatIntelligentUI
	markdown := "**hello**"
	live.Upsert(Item{
		ID: "msg-upsert", Type: "agent_message", Role: "assistant", Text: "<ui>hello</ui>",
		Metadata: map[string]any{"turnId": "turn-live-render-upsert"}, CreatedAt: createdAt.Add(time.Second),
		ContentFormat: &format,
		Rendering:     &protocol.RenderedAgentMessage{Markdown: &markdown},
	})
	items := live.Snapshot()
	if len(items) != 1 {
		t.Fatalf("snapshot = %#v", items)
	}
	if items[0].ContentFormat == nil || *items[0].ContentFormat != format {
		t.Fatalf("merged format = %#v", items[0].ContentFormat)
	}
	if items[0].Rendering == nil || items[0].Rendering.Markdown == nil || *items[0].Rendering.Markdown != markdown {
		t.Fatalf("merged rendering = %#v", items[0].Rendering)
	}
}
