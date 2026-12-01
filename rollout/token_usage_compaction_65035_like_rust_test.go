package rollout

import (
	"encoding/json"
	"testing"

	"codex_go/session"
)

func tokenCountLineForAttributionTest(total float64) Line {
	payload, err := json.Marshal(map[string]any{
		"type": "token_count",
		"info": map[string]any{
			"total_token_usage": map[string]any{"total_tokens": total},
			"last_token_usage":  map[string]any{"total_tokens": total},
		},
	})
	if err != nil {
		panic(err)
	}
	return Line{Type: "event_msg", Payload: payload}
}

func turnContextLineForAttributionTest(turnID string) Line {
	payload, err := json.Marshal(map[string]any{"turn_id": turnID, "cwd": "/work", "model": "gpt"})
	if err != nil {
		panic(err)
	}
	return Line{Type: "turn_context", TurnContext: payload}
}

func turnStartedLineForAttributionTest(turnID string) Line {
	payload, err := json.Marshal(map[string]any{"type": "turn_started", "turn_id": turnID})
	if err != nil {
		panic(err)
	}
	return Line{Type: "event_msg", Payload: payload}
}

// TestTokenUsageAttributionUsesContextAfterCompactionCheckpointLikeRust
// mirrors Rust #65035: when the replayed window starts at a compaction
// checkpoint, the saved context of the turn that owns the count names the
// usage owner.
func TestTokenUsageAttributionUsesContextAfterCompactionCheckpointLikeRust(t *testing.T) {
	record := &session.Record{}
	applyRolloutTokenUsageMetadata(record, []Line{
		{Type: "compacted", Payload: json.RawMessage(`{"message":"summary"}`)},
		turnContextLineForAttributionTest("turn-compacted"),
		tokenCountLineForAttributionTest(230),
	})
	if got := record.Metadata.Extra["token_usage_turn_id"]; got != "turn-compacted" {
		t.Fatalf("token_usage_turn_id = %#v, want turn-compacted", got)
	}
}

// TestTokenUsageAttributionIgnoresContextAfterMidTurnCompactionLikeRust keeps
// the fallback scoped to a checkpoint that starts the turn; a compaction in
// the middle of a turn must not reassign its usage.
func TestTokenUsageAttributionIgnoresContextAfterMidTurnCompactionLikeRust(t *testing.T) {
	record := &session.Record{}
	applyRolloutTokenUsageMetadata(record, []Line{
		{Type: "item", Item: json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`)},
		{Type: "compacted", Payload: json.RawMessage(`{"message":"summary"}`)},
		turnContextLineForAttributionTest("turn-mid"),
		tokenCountLineForAttributionTest(120),
	})
	if got, ok := record.Metadata.Extra["token_usage_turn_id"]; ok {
		t.Fatalf("token_usage_turn_id = %#v, want none", got)
	}
}

// TestTokenUsageAttributionPrefersTurnStartedLikeRust keeps the existing
// attribution when the turn start is still in the replayed window.
func TestTokenUsageAttributionPrefersTurnStartedLikeRust(t *testing.T) {
	record := &session.Record{}
	applyRolloutTokenUsageMetadata(record, []Line{
		turnStartedLineForAttributionTest("turn-live"),
		{Type: "compacted", Payload: json.RawMessage(`{"message":"summary"}`)},
		turnContextLineForAttributionTest("turn-context"),
		tokenCountLineForAttributionTest(90),
	})
	if got := record.Metadata.Extra["token_usage_turn_id"]; got != "turn-live" {
		t.Fatalf("token_usage_turn_id = %#v, want turn-live", got)
	}
}
