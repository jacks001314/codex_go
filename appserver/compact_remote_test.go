package appserver

import (
	"context"
	"encoding/json"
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
			name:     "nil response reports missing response",
			response: nil,
			phase:    compact.PhaseMidTurn,
			wantErr:  "returned no response",
		},
		{
			name:     "nil post-turn response reports missing response",
			response: nil,
			phase:    compact.PhasePostTurn,
			wantErr:  "returned no response",
		},
		{
			name:     "empty message and encrypted reasoning",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}, {Type: "reasoning", Data: map[string]any{"encrypted_content": "opaque"}}}},
			phase:    compact.PhaseMidTurn,
			wantErr:  "without an assistant summary",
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
			wantErr:  "without an assistant summary",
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
			name:     "tool and other items without a summary fail",
			response: &model.AgentResponse{Items: []model.AgentItem{{Type: "function_call", Text: "not a summary"}, {Type: "compaction", Text: "not a summary"}}},
			phase:    compact.PhaseStandaloneTurn,
			wantErr:  "without an assistant summary",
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

func TestAgentCompactRunnerRemoteV2SendsTriggerAndInstallsCheckpoint(t *testing.T) {
	agent := &compactReasoningEffortAgent{}
	agent.response = &model.AgentResponse{
		ResponseID: "resp-v2",
		Items: []model.AgentItem{
			{ID: "msg-1", Type: "message", Text: "ignored"},
			{ID: "cmp-1", Type: "compaction", Data: map[string]any{"encrypted_content": "opaque-checkpoint"}},
		},
	}
	runner := &agentCompactRunner{agent: agent, model: "gpt-5", remoteProtocol: remoteCompactionProtocolV2}
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.History = append(request.History, compact.Item{ID: "assistant-1", Type: "message", Role: "assistant", Text: "recent work"})
	result, err := runner.Compact(context.Background(), request)
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if len(agent.requests) != 1 {
		t.Fatalf("agent requests = %#v", agent.requests)
	}
	encoded, err := json.Marshal(agent.requests[0].InputItems)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"type":"compaction_trigger"`) {
		t.Fatalf("v2 request is missing compaction_trigger: %s", encoded)
	}
	if result == nil || result.Source != compact.SourceRemote {
		t.Fatalf("result = %#v", result)
	}
	var checkpoint *compact.Item
	for i := range result.NewHistory {
		if result.NewHistory[i].Type == "compaction" {
			checkpoint = &result.NewHistory[i]
		}
	}
	if checkpoint == nil || stringValueFromMap(checkpoint.Data, "encrypted_content") != "opaque-checkpoint" || !strings.Contains(string(checkpoint.Raw), `"type":"compaction"`) {
		t.Fatalf("new history = %#v, checkpoint=%#v", result.NewHistory, checkpoint)
	}
}

func TestAgentCompactRunnerRemoteV2RequiresExactlyOneCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		items   []model.AgentItem
		wantErr string
	}{
		{name: "zero", items: []model.AgentItem{{ID: "msg-1", Type: "message", Text: "summary"}}, wantErr: "exactly one compaction output"},
		{name: "two", items: []model.AgentItem{{ID: "cmp-1", Type: "compaction", Data: map[string]any{"encrypted_content": "one"}}, {ID: "cmp-2", Type: "compaction", Data: map[string]any{"encrypted_content": "two"}}}, wantErr: "exactly one compaction output"},
		{name: "missing encrypted content", items: []model.AgentItem{{ID: "cmp-1", Type: "compaction"}}, wantErr: "without encrypted_content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &compactReasoningEffortAgent{response: &model.AgentResponse{Items: tc.items}}
			runner := &agentCompactRunner{agent: agent, model: "gpt-5", remoteProtocol: remoteCompactionProtocolV2}
			result, err := runner.Compact(context.Background(), compactSummaryTestRequest(compact.PhasePreTurn))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Compact() result=%#v error=%v, want %q", result, err, tc.wantErr)
			}
		})
	}
}

func TestCompactRemotelyRejectsEmptyRunnerAndFallsBackToLocalModel(t *testing.T) {
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.History = append(request.History, compact.Item{ID: "assistant-1", Type: "message", Role: "assistant", Text: "work"})
	empty := compactTestRemoteRunner(func(context.Context, *compact.Request) (*compact.Result, error) { return nil, nil })
	if _, err := compact.CompactRemotely(context.Background(), request, &compact.RemoteOptions{Runner: empty}); err == nil {
		t.Fatal("empty remote compaction should fail")
	}
	localAgent := &compactReasoningEffortAgent{response: &model.AgentResponse{ResponseID: "resp-local", Items: []model.AgentItem{{ID: "msg-1", Type: "message", Text: "model summary"}}}}
	localRunner := &localModelCompactRunner{runner: &agentCompactRunner{agent: localAgent, model: "gpt-test"}}
	result, err := compact.CompactRemotely(context.Background(), request, &compact.RemoteOptions{Runner: empty, LocalModelRunner: localRunner, FallbackToLocal: true})
	if err != nil {
		t.Fatalf("fallback local model compaction error = %v", err)
	}
	if result == nil || result.Source != compact.SourceLocalModel || !strings.Contains(result.Summary, "model summary") {
		t.Fatalf("result = %#v", result)
	}
}

type compactTestRemoteRunner func(context.Context, *compact.Request) (*compact.Result, error)

func (f compactTestRemoteRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	return f(ctx, request)
}

func TestAgentCompactRunnerRemoteV2FiltersExistingTriggersAndClearsPrompt(t *testing.T) {
	agent := &compactReasoningEffortAgent{response: &model.AgentResponse{
		ResponseID: "resp-v2",
		Items:      []model.AgentItem{{ID: "cmp-1", Type: "compaction", Data: map[string]any{"encrypted_content": "opaque"}}},
	}}
	runner := &agentCompactRunner{agent: agent, model: "gpt-5", remoteProtocol: remoteCompactionProtocolV2, instructions: "base"}
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.History = []compact.Item{
		{ID: "u1", Type: "message", Role: "user", Kind: "user_message", Text: "hello"},
		{ID: "old-trigger", Type: "compaction_trigger", Raw: json.RawMessage(`{"type":"compaction_trigger"}`)},
	}
	if _, err := runner.Compact(context.Background(), request); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	got := agent.requests[0]
	if got.Prompt != "" {
		t.Fatalf("v2 prompt = %q, want empty", got.Prompt)
	}
	if !got.InstructionsSpecified || got.Instructions != "base" {
		t.Fatalf("v2 instructions = %q specified=%v", got.Instructions, got.InstructionsSpecified)
	}
	triggers := 0
	for _, input := range got.InputItems {
		if object, ok := input.(map[string]any); ok && object["type"] == "compaction_trigger" {
			triggers++
		}
	}
	if triggers != 1 {
		t.Fatalf("v2 trigger count = %d, want exactly 1: %#v", triggers, got.InputItems)
	}
}

func TestAgentCompactRunnerNonV2DropsDuplicateBaseInstructions(t *testing.T) {
	agent := &compactReasoningEffortAgent{response: &model.AgentResponse{ResponseID: "resp", Message: "summary"}}
	runner := &agentCompactRunner{agent: agent, model: "gpt-test", instructions: "session base"}
	request := compactSummaryTestRequest(compact.PhaseStandaloneTurn)
	request.History = []compact.Item{
		{
			ID:   "base-instructions",
			Type: "message",
			Role: "developer",
			Raw:  json.RawMessage(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"history base"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}}`),
		},
		{ID: "u1", Type: "message", Role: "user", Kind: "user_message", Text: "hello"},
	}
	if _, err := runner.Compact(context.Background(), request); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	got := agent.requests[0]
	if !got.InstructionsSpecified || got.Instructions != "" {
		t.Fatalf("instructions = %q specified=%v, want explicit empty", got.Instructions, got.InstructionsSpecified)
	}
}

func TestAgentCompactRunnerRejectsEmptySummary(t *testing.T) {
	agent := &compactReasoningEffortAgent{response: &model.AgentResponse{ResponseID: "resp"}}
	runner := &agentCompactRunner{agent: agent, model: "gpt-test"}
	if _, err := runner.Compact(context.Background(), compactSummaryTestRequest(compact.PhaseMidTurn)); err == nil {
		t.Fatal("empty compaction summary must fail")
	}
}
