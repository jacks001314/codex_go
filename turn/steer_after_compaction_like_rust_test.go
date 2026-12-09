package turn

import (
	"context"
	"strings"
	"testing"
)

// TestSteerQueuedDuringAutoCompactionReachesNextRequestLikeRust covers Rust
// #66531: a steer submitted while the automatic compaction runs is queued after
// the sampling watcher stopped, so the first request after the compaction must
// still carry it exactly once.
func TestSteerQueuedDuringAutoCompactionReachesNextRequestLikeRust(t *testing.T) {
	const threadID = "thread-steer-compaction"
	const turnID = "turn-steer-compaction"
	const steerText = "steer during compaction"
	mailbox := NewSteerMailbox()
	agent := &rollOverLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, SteerMailbox: mailbox, MaxTurns: 3})
	replacement := []any{map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_text", "text": "compacted context"}},
	}}
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		ThreadID: threadID,
		TurnID:   turnID,
		Prompt:   "run echo",
		Model:    "gpt-test",
		SamplingCompaction: func(*SamplingCompactionContext) (*SamplingCompactionResult, error) {
			if err := mailbox.Enqueue(&SteerEnqueueParams{
				ThreadID: threadID,
				TurnID:   turnID,
				InputItems: []any{map[string]any{
					"type": "message", "role": "user",
					"content": []map[string]any{{"type": "input_text", "text": steerText}},
				}},
			}); err != nil {
				t.Fatalf("Enqueue() error = %v", err)
			}
			return &SamplingCompactionResult{Compacted: true, InputItems: replacement}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Compactions != 1 {
		t.Fatalf("compactions = %d, want 1", result.Compactions)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("agent requests = %d, want the post-compaction request and the final one", len(agent.requests))
	}
	if got := countInputText(agent.requests[1].InputItems, steerText); got != 1 {
		t.Fatalf("steer occurrences in the first post-compaction request = %d, want 1: %#v", got, agent.requests[1].InputItems)
	}
	if got := countInputText(result.InputItems, steerText); got != 1 {
		t.Fatalf("steer occurrences in the turn history = %d, want 1", got)
	}
	if len(result.SteerInputItems) != 1 {
		t.Fatalf("steer input items = %#v, want the queued steer", result.SteerInputItems)
	}
}

// countInputText counts the model input items whose rendered text carries the
// given marker.
func countInputText(items []any, marker string) int {
	count := 0
	for _, item := range items {
		if strings.Contains(renderInputItemForTest(item), marker) {
			count++
		}
	}
	return count
}

// renderInputItemForTest flattens an input item's text content for assertions.
func renderInputItemForTest(item any) string {
	values, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	var builder strings.Builder
	content, _ := values["content"].([]map[string]any)
	if content == nil {
		if generic, ok := values["content"].([]any); ok {
			for _, entry := range generic {
				if block, ok := entry.(map[string]any); ok {
					if text, ok := block["text"].(string); ok {
						builder.WriteString(text)
					}
				}
			}
		}
		if text, ok := values["text"].(string); ok {
			builder.WriteString(text)
		}
		return builder.String()
	}
	for _, block := range content {
		if text, ok := block["text"].(string); ok {
			builder.WriteString(text)
		}
	}
	return builder.String()
}
