package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/model"
)

type compactAudioRetryAgent struct {
	requests []*model.AgentRequest
	run      func(int, *model.AgentRequest) (*model.AgentResponse, error)
}

func (a *compactAudioRetryAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, request)
	return a.run(len(a.requests), request)
}

func audioFileIDsInCompactionRequest(request *model.AgentRequest) []string {
	var ids []string
	encoded, _ := json.Marshal(request.InputItems)
	var raw []any
	if json.Unmarshal(encoded, &raw) != nil {
		return ids
	}
	raw = audiofilesFileIDsRecursive(raw)
	for _, value := range raw {
		ids = append(ids, value.(string))
	}
	return ids
}

func audiofilesFileIDsRecursive(value any) []any {
	var out []any
	switch typed := value.(type) {
	case map[string]any:
		if strings.TrimSpace(stringFromAny(typed["type"])) == "input_audio" {
			if id := strings.TrimSpace(stringFromAny(typed["file_id"])); id != "" {
				out = append(out, id)
			}
		}
		for _, nested := range typed {
			out = append(out, audiofilesFileIDsRecursive(nested)...)
		}
	case []any:
		for _, nested := range typed {
			out = append(out, audiofilesFileIDsRecursive(nested)...)
		}
	}
	return out
}

func TestCompactAudioRetryKeepsUntrimmedBeforeProactiveTrimAndRestoresOnFileRetryLikeRust(t *testing.T) {
	makeClip := func(id, fileID string, seq uint64) compact.Item {
		return compact.Item{ID: id, Type: "message", Role: "user", HistorySequence: seq,
			Content: []compact.ContentPart{{Type: "input_audio", FileID: fileID}}}
	}
	oldClip := makeClip("old", "file_old", 1)
	midClip := makeClip("mid", "file_mid", 2)
	newClip := makeClip("new", "file_new", 3)
	agent := &compactAudioRetryAgent{}
	agent.run = func(call int, request *model.AgentRequest) (*model.AgentResponse, error) {
		ids := audioFileIDsInCompactionRequest(request)
		switch call {
		case 1:
			if len(ids) != 3 || ids[0] != "file_old" || ids[1] != "file_mid" || ids[2] != "file_new" {
				t.Fatalf("first compaction input audio = %#v, want the untrimmed input", ids)
			}
			return nil, &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Message: "combined", AudioInputErrorKind: string(codexapi.AudioInputCombinedTooLarge)}
		case 2:
			if len(ids) != 2 || ids[0] != "file_mid" || ids[1] != "file_new" {
				t.Fatalf("second compaction input audio = %#v, want one combined eviction", ids)
			}
			return nil, &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Message: "combined", AudioInputErrorKind: string(codexapi.AudioInputCombinedTooLarge)}
		case 3:
			if len(ids) != 1 || ids[0] != "file_new" {
				t.Fatalf("third compaction input audio = %#v, want [file_new]", ids)
			}
			return nil, &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Message: "bad file", AudioInputErrorKind: string(codexapi.AudioInputRecording)}
		default:
			if len(ids) != 2 || ids[0] != "file_old" || ids[1] != "file_mid" {
				t.Fatalf("post-file-retry input audio = %#v, want original untrimmed restored then file_new projected out", ids)
			}
			return &model.AgentResponse{ResponseID: "resp", Items: []model.AgentItem{{ID: "cmp", Type: "compaction", Data: map[string]any{"encrypted_content": "opaque"}}}}, nil
		}
	}
	runner := &agentCompactRunner{
		agent:                         agent,
		model:                         "gpt-test",
		remoteProtocol:                remoteCompactionProtocolV2,
		audioBudgetEnabled:            true,
		proactiveAudioTrimmingEnabled: true,
		fileAudioDurations:            compact.FileAudioDurations{"file_old": 460, "file_mid": 460, "file_new": 460},
	}
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.HistoryStartSequence = 5
	request.History = []compact.Item{oldClip, midClip, newClip}
	result, err := runner.Compact(context.Background(), request)
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if result == nil || len(agent.requests) != 4 {
		t.Fatalf("result = %#v requests = %d, want 4 attempts", result, len(agent.requests))
	}
}

func TestCompactAudioRetryPrefersUnavailableFileAfterPreflightLikeRust(t *testing.T) {
	first := compact.Item{ID: "u1", Type: "message", Role: "user", Content: []compact.ContentPart{{Type: "input_audio", FileID: "file_missing"}}}
	second := compact.Item{ID: "u2", Type: "message", Role: "user", Content: []compact.ContentPart{{Type: "input_audio", FileID: "file_ok"}}}
	agent := &compactAudioRetryAgent{}
	agent.run = func(call int, request *model.AgentRequest) (*model.AgentResponse, error) {
		ids := audioFileIDsInCompactionRequest(request)
		if call == 1 && len(ids) != 1 {
			t.Fatalf("preflight projection audio = %#v, want missing file omitted", ids)
		}
		return &model.AgentResponse{ResponseID: "resp", Items: []model.AgentItem{{ID: "cmp", Type: "compaction", Data: map[string]any{"encrypted_content": "opaque"}}}}, nil
	}
	runner := &agentCompactRunner{
		agent: agent, model: "gpt-test", remoteProtocol: remoteCompactionProtocolV2,
		audioBudgetEnabled: true,
		unavailableAudioLookup: func(ids []string) []string {
			return []string{"file_missing"}
		},
	}
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.History = []compact.Item{first, second}
	if _, err := runner.Compact(context.Background(), request); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
}

func TestCompactAudioRetryRetriesOnlyOneFileAndPropagatesErrorLikeRust(t *testing.T) {
	item := compact.Item{ID: "u1", Type: "message", Role: "user", Content: []compact.ContentPart{{Type: "input_audio", FileID: "file_a"}}}
	calls := 0
	agent := &compactAudioRetryAgent{}
	agent.run = func(call int, request *model.AgentRequest) (*model.AgentResponse, error) {
		calls++
		return nil, &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Message: "bad", AudioInputErrorKind: string(codexapi.AudioInputRecording)}
	}
	runner := &agentCompactRunner{agent: agent, model: "gpt-test", remoteProtocol: remoteCompactionProtocolV2, audioBudgetEnabled: true}
	request := compactSummaryTestRequest(compact.PhasePreTurn)
	request.History = []compact.Item{item}
	if _, err := runner.Compact(context.Background(), request); err == nil {
		t.Fatal("expected terminal error")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want the first rejection plus one file retry", calls)
	}
	_ = errors.New
}
