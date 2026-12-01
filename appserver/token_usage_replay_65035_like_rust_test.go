package appserver

import (
	"testing"

	"codex_go/session"
)

func saveRestoredTokenUsageRecord(t *testing.T, threadID session.ThreadID, turnID string) *session.Store {
	t.Helper()
	store := session.NewStore(t.TempDir())
	createRecord(t, store, threadID, fixedTime())
	record, err := store.Read(threadID, true, true)
	if err != nil {
		t.Fatalf("Read error: %v", err)
	}
	record.Metadata.Extra = map[string]any{
		"token_usage_info": map[string]any{
			"total_token_usage": map[string]any{
				"input_tokens":  float64(180),
				"output_tokens": float64(50),
				"total_tokens":  float64(230),
			},
			"last_token_usage": map[string]any{
				"input_tokens":  float64(90),
				"output_tokens": float64(40),
				"total_tokens":  float64(130),
			},
			"model_context_window": float64(200000),
		},
	}
	if turnID != "" {
		record.Metadata.Extra["token_usage_turn_id"] = turnID
	}
	if err := store.Save(record); err != nil {
		t.Fatalf("Save error: %v", err)
	}
	return store
}

// TestNotifyRestoredTokenUsageReplaysWithoutTurnsLikeRust mirrors Rust #65035:
// a resume that excludes turns still replays the saved usage for the turn that
// owned it, identified by the saved turn id.
func TestNotifyRestoredTokenUsageReplaysWithoutTurnsLikeRust(t *testing.T) {
	threadID := session.ThreadID("thread-usage-no-turns")
	store := saveRestoredTokenUsageRecord(t, threadID, "turn-compacted")
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)

	router.notifyRestoredTokenUsage(&ThreadResumeResponse{Thread: &Thread{ID: string(threadID)}})

	var usage *ThreadTokenUsageUpdatedNotification
	for _, notification := range sink.List() {
		if notification.Method != NotificationThreadTokenUsageUpdated {
			continue
		}
		payload, _ := notification.Params.(*ThreadTokenUsageUpdatedNotification)
		if payload != nil && payload.ThreadID == string(threadID) {
			usage = payload
		}
	}
	if usage == nil {
		t.Fatal("missing restored token usage notification")
	}
	if usage.TurnID != "turn-compacted" {
		t.Fatalf("turn id = %q, want turn-compacted", usage.TurnID)
	}
	if usage.TokenUsage.Total == nil || usage.TokenUsage.Total.TotalTokens != 230 {
		t.Fatalf("total usage = %#v", usage.TokenUsage.Total)
	}
	if usage.TokenUsage.Last == nil || usage.TokenUsage.Last.TotalTokens != 130 {
		t.Fatalf("last usage = %#v", usage.TokenUsage.Last)
	}
	if usage.TokenUsage.ModelContextWindow == nil || *usage.TokenUsage.ModelContextWindow != 200000 {
		t.Fatalf("context window = %#v", usage.TokenUsage.ModelContextWindow)
	}
}

// TestNotifyRestoredTokenUsageSkipsUnknownOwnerWithoutTurnsLikeRust keeps a
// rollback that leaves the usage owner unknown from inventing one.
func TestNotifyRestoredTokenUsageSkipsUnknownOwnerWithoutTurnsLikeRust(t *testing.T) {
	threadID := session.ThreadID("thread-usage-unknown-owner")
	store := saveRestoredTokenUsageRecord(t, threadID, "")
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)

	router.notifyRestoredTokenUsage(&ThreadResumeResponse{Thread: &Thread{ID: string(threadID)}})
	for _, notification := range sink.List() {
		if notification.Method == NotificationThreadTokenUsageUpdated {
			t.Fatalf("unexpected token usage replay: %+v", notification.Params)
		}
	}
}
