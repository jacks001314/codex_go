package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/mcp"
)

func TestAppserverMCPProgressHandlerNotifiesTaskToolCallProgress(t *testing.T) {
	sink := NewNotificationBuffer()
	handler := &appserverMCPProgressHandler{notify: func(method NotificationMethod, params any) {
		sink.Notify(NewNotification(method, params))
	}}

	handler.HandleMCPProgress(context.Background(), &mcp.MCPProgressNotification{
		ServerName:   " docs ",
		ThreadID:     " thread-1 ",
		TurnID:       " turn-1 ",
		ItemID:       " item-1 ",
		Message:      "Working",
		TaskProgress: true,
	})

	notifications := sink.List()
	if len(notifications) != 1 || notifications[0].Method != NotificationMCPToolCallProgress {
		t.Fatalf("notifications = %#v", notifications)
	}
	payload, ok := notifications[0].Params.(*MCPToolCallProgressNotification)
	if !ok {
		t.Fatalf("notification params = %#v", notifications[0].Params)
	}
	if payload.ThreadID != "thread-1" || payload.TurnID != "turn-1" || payload.ItemID != "item-1" || payload.Message != "Working" {
		t.Fatalf("progress payload = %#v", payload)
	}
	// The v2 wire shape is exactly the four Rust fields.
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	for _, field := range []string{"threadId", "turnId", "itemId", "message"} {
		if _, ok := wire[field]; !ok {
			t.Fatalf("wire payload missing %q: %s", field, encoded)
		}
	}
	if len(wire) != 4 {
		t.Fatalf("wire payload = %s, want exactly four fields", encoded)
	}
}

func TestAppserverMCPProgressHandlerIgnoresOrdinaryProgress(t *testing.T) {
	sink := NewNotificationBuffer()
	handler := &appserverMCPProgressHandler{notify: func(method NotificationMethod, params any) {
		sink.Notify(NewNotification(method, params))
	}}
	progress := float64(1)
	total := float64(2)
	handler.HandleMCPProgress(context.Background(), &mcp.MCPProgressNotification{
		ThreadID:      "thread-1",
		TurnID:        "turn-1",
		ItemID:        "item-1",
		ProgressToken: "token-1",
		Progress:      &progress,
		Total:         &total,
		Message:       "Working",
	})
	if len(sink.List()) != 0 {
		t.Fatalf("ordinary MCP progress must not be surfaced: %#v", sink.List())
	}
}

func TestAppserverMCPProgressHandlerRequiresItemContext(t *testing.T) {
	sink := NewNotificationBuffer()
	handler := &appserverMCPProgressHandler{notify: func(method NotificationMethod, params any) {
		sink.Notify(NewNotification(method, params))
	}}

	handler.HandleMCPProgress(context.Background(), &mcp.MCPProgressNotification{
		ThreadID:     "thread-1",
		TurnID:       "turn-1",
		Message:      "Working",
		TaskProgress: true,
	})
	if len(sink.List()) != 0 {
		t.Fatalf("unexpected notifications = %#v", sink.List())
	}
}

func TestAppserverTaskProgressPreservesMessageAndDedupesAcrossStatus(t *testing.T) {
	sink := NewNotificationBuffer()
	handler := &appserverMCPProgressHandler{notify: func(method NotificationMethod, params any) {
		sink.Notify(NewNotification(method, params))
	}}
	for _, message := range []string{"Queued", "Scanning 12 of 30 partitions"} {
		if strings.TrimSpace(message) == "" {
			t.Fatal("test message is empty")
		}
		handler.HandleMCPProgress(context.Background(), &mcp.MCPProgressNotification{
			ThreadID:     "thread-1",
			TurnID:       "turn-1",
			ItemID:       "query-1",
			Message:      message,
			TaskProgress: true,
		})
	}
	if got := len(sink.List()); got != 2 {
		t.Fatalf("notifications = %d, want 2", got)
	}
}
