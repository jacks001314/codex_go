package appserver

import (
	"context"
	"strings"
	"testing"

	"codex_go/compact"
	"codex_go/model"
)

type compactSummaryTestAgent struct {
	response *model.AgentResponse
}

func (a *compactSummaryTestAgent) Run(_ context.Context, _ *model.AgentRequest) (*model.AgentResponse, error) {
	return a.response, nil
}

func compactSummaryTestRequest(phase compact.Phase) *compact.Request {
	return &compact.Request{
		ThreadID: "thread-compact-summary",
		TurnID:   "turn-compact-summary",
		Trigger:  compact.TriggerAuto,
		Reason:   compact.ReasonTokenLimit,
		Phase:    phase,
		History: []compact.Item{{
			ID: "user-1", Type: "message", Role: "user", Kind: "user_message", Text: "objective",
		}},
	}
}

func TestAgentCompactRunnerSummaryUsesOnlyAssistantMessages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *model.AgentResponse
		phase    compact.Phase
		want     string
		wantErr  string
	}{
		{
			name:     "nil response",
			response: nil,
			phase:    compact.PhaseMidTurn,
			want:     "",
		},
		{
			name:     "nil post-turn response reports missing summary",
			response: nil,
			phase:    compact.PhasePostTurn,
			wantErr:  "without an assistant summary",
		},
		{
			name:     "empty message and encrypted reasoning",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}, {Type: "reasoning", Data: map[string]any{"encrypted_content": "opaque"}}}},
			phase:    compact.PhaseMidTurn,
			want:     "",
		},
		{
			name:     "empty post-turn response reports missing summary",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}, {Type: "reasoning", Data: map[string]any{"encrypted_content": "opaque"}}}},
			phase:    compact.PhasePostTurn,
			wantErr:  "without an assistant summary",
		},
		{
			name:     "raw reasoning text is never a summary",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "reasoning", Text: "raw thought", Data: map[string]any{"content": []string{"raw thought"}}}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "",
		},
		{
			name:     "post-turn raw reasoning text reports missing summary",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "reasoning", Text: "raw thought", Data: map[string]any{"content": []string{"raw thought"}}}}},
			phase:    compact.PhasePostTurn,
			wantErr:  "without an assistant summary",
		},
		{
			name:     "last assistant message wins over joined response message",
			response: &model.AgentResponse{Message: "first\n\nsecond", Items: []model.AgentItem{{Type: "message", Text: "first"}, {Type: "agent_message", Text: "second"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "second",
		},
		{
			name:     "response message fallback without assistant items",
			response: &model.AgentResponse{Message: "  direct summary  ", Items: []model.AgentItem{{Type: "reasoning", Text: "raw thought"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "direct summary",
		},
		{
			name:     "agent message item fallback",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "agent_message", Text: "agent summary"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "agent summary",
		},
		{
			name:     "message item fallback",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message", Text: "message summary"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "message summary",
		},
		{
			name:     "untyped item fallback",
			response: &model.AgentResponse{Items: []model.AgentItem{{Text: "untyped summary"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "untyped summary",
		},
		{
			name:     "last non-empty assistant message wins",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message", Text: "first"}, {Type: "reasoning", Text: "raw"}, {Type: "agent_message", Text: "second"}}},
			phase:    compact.PhaseMidTurn,
			want:     "second",
		},
		{
			name:     "tool and other items are ignored",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "function_call", Text: "not a summary"}, {Type: "compaction", Text: "not a summary"}}},
			phase:    compact.PhaseStandaloneTurn,
			want:     "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &agentCompactRunner{agent: &compactSummaryTestAgent{response: tc.response}, model: "gpt-test"}
			result, err := runner.Compact(context.Background(), compactSummaryTestRequest(tc.phase))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Compact() error = %v, want substring %q", err, tc.wantErr)
				}
				if result != nil {
					t.Fatalf("Compact() result = %#v, want nil on summary error", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("Compact() error = %v", err)
			}
			if tc.want == "" {
				if result != nil {
					t.Fatalf("Compact() result = %#v, want nil without an assistant summary", result)
				}
				return
			}
			if result == nil || result.Summary != tc.want {
				t.Fatalf("Compact() result = %#v, want summary %q", result, tc.want)
			}
		})
	}
}
