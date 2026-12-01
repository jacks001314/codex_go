package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

// Mirrors Rust #64804 (core/src/session/mod.rs `record_response_token_usage`):
// a model can change between steps of the same turn, so every persisted usage
// record carries the model that produced its response.
func TestRuntimeRouterPersistsPerResponseModelInTokenUsageLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    t.TempDir(),
		Prompt: "usage models",
	}))
	if start.Error != nil {
		t.Fatalf("thread/start error = %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID

	// A mid-turn switch: the second response runs on a different model, so the
	// two records must not share attribution.
	result := &turn.AgentLoopResult{Responses: []*model.AgentResponse{
		{ResponseID: "resp-a", Model: "gpt-step-a", Usage: model.AgentUsage{InputTokens: 10, TotalTokens: 10}},
		{ResponseID: "resp-b", Model: "gpt-step-b", Usage: model.AgentUsage{InputTokens: 5, TotalTokens: 5}},
	}}
	router.appendTurnTokenUsageRecords(threadID, "turn-models", "turn-models", "gpt-turn-start", result, TokenUsageBreakdown{})

	records := loadTokenUsageRecords(t, store, threadID)
	if len(records) != 2 {
		t.Fatalf("token usage records = %d, want 2", len(records))
	}
	if models := []string{tokenUsageRecordModel(records[0]), tokenUsageRecordModel(records[1])}; models[0] != "gpt-step-a" || models[1] != "gpt-step-b" {
		t.Fatalf("per-response models = %#v, want the sampling models", models)
	}
	if total, _ := records[1].TurnTokenUsage["total_tokens"].(float64); total != 15 {
		t.Fatalf("second record turn total = %#v, want the cumulative 15", records[1].TurnTokenUsage)
	}
}

// Rust #64804 attributes a record without a sampling model to the model the turn
// started with, which is how compaction usage keeps the turn's attribution.
func TestRuntimeRouterAttributesUnreportedModelToTurnModelLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    t.TempDir(),
		Prompt: "compaction model",
	}))
	if start.Error != nil {
		t.Fatalf("thread/start error = %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID

	result := &turn.AgentLoopResult{Responses: []*model.AgentResponse{
		{ResponseID: "resp-compaction", Usage: model.AgentUsage{InputTokens: 8, TotalTokens: 8}},
	}}
	router.appendTurnTokenUsageRecords(threadID, "turn-compaction", "turn-compaction", "gpt-turn-start", result, TokenUsageBreakdown{})

	records := loadTokenUsageRecords(t, store, threadID)
	if len(records) != 1 {
		t.Fatalf("token usage records = %d, want 1", len(records))
	}
	if got := tokenUsageRecordModel(records[0]); got != "gpt-turn-start" {
		t.Fatalf("model = %q, want the turn's model", got)
	}
}

// A record persisted before the field existed still decodes, with no model
// attribution instead of an error.
func TestTokenUsageRecordWithoutModelStillDecodesLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2025-01-01T00-00-00-thread-legacy.jsonl")
	legacy := `{"type":"token_usage_record","payload":{"thread_id":"thread-legacy","turn_id":"turn-legacy","session_id":"thread-legacy","root_turn_id":"turn-legacy","response_id":"resp-legacy","usage":{"total_tokens":3},"turn_token_usage":{"total_tokens":3},"thread_token_usage":{"total_tokens":3}}}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("rollout.Load() error = %v", err)
	}
	records := rollout.TokenUsageRecords(lines)
	if len(records) != 1 {
		t.Fatalf("token usage records = %d, want 1", len(records))
	}
	if records[0].Model != nil {
		t.Fatalf("legacy record model = %v, want none", *records[0].Model)
	}
	if records[0].ResponseID != "resp-legacy" {
		t.Fatalf("legacy record response = %q", records[0].ResponseID)
	}
}

func loadTokenUsageRecords(t *testing.T, store *session.Store, threadID string) []rollout.TokenUsageRecord {
	t.Helper()
	record, err := store.Read(session.ThreadID(threadID), true, false)
	if err != nil {
		t.Fatalf("store.Read() error = %v", err)
	}
	path, _ := record.Metadata.Extra["rollout_path"].(string)
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("rollout.Load() error = %v", err)
	}
	return rollout.TokenUsageRecords(lines)
}

func tokenUsageRecordModel(record rollout.TokenUsageRecord) string {
	if record.Model == nil {
		return ""
	}
	return *record.Model
}
