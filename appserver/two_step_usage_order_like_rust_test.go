package appserver

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

type twoStepRuntimeUsageAgent struct {
	mu    sync.Mutex
	calls int
}

func (a *twoStepRuntimeUsageAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Model:      request.Model,
			Items: []model.AgentItem{{
				ID: "call-1", Type: "function_call", Name: "update_plan", CallID: "call-1", Arguments: `{"plan":[{"step":"Review","status":"in_progress"}]}`,
			}},
			Usage: model.AgentUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Model:      request.Model,
		Message:    "done",
		Items:      []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "done"}},
		Usage:      model.AgentUsage{InputTokens: 20, OutputTokens: 4, TotalTokens: 24},
	}, nil
}

// TestRuntimeTurnInterleavesUsageAndTokenCountLikeRust verifies that an
// app-server multi-step turn writes each response's TokenUsageRecord when the
// response completes, its token_count after the tool batch drains, and the
// next response after that, before thread/tokenUsage/updated at turn end.
func TestRuntimeTurnInterleavesUsageAndTokenCountLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	threadRouter := NewRouter(store)
	threadRouter.SetDefaultHistoryMode(ThreadHistoryPaginated)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[tools.update_plan]\nenabled = true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	sink := NewNotificationBuffer()
	agent := &twoStepRuntimeUsageAgent{}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(sink)
	t.Cleanup(func() { _ = router.Close() })
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir(), Prompt: "usage order"}))
	if start.Error != nil {
		t.Fatalf("thread/start error = %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: "run tool"}))
	if turnStart.Error != nil {
		t.Fatalf("turn/start error = %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)

	record, err := store.Read(session.ThreadID(threadID), true, false)
	if err != nil {
		t.Fatalf("Read error = %v", err)
	}
	path, _ := record.Metadata.Extra["rollout_path"].(string)
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load error = %v parse=%d", err, parseErrors)
	}
	var order []string
	var usageRecords []rollout.TokenUsageRecord
	var tokenCounts []map[string]any
	for i := range lines {
		switch lines[i].Type {
		case "token_usage_record":
			order = append(order, "token_usage_record")
			usageRecords = append(usageRecords, rollout.TokenUsageRecords([]rollout.Line{lines[i]})...)
		case "item":
			var item struct {
				Type string `json:"type"`
				Role string `json:"role"`
			}
			if json.Unmarshal(lines[i].Item, &item) != nil {
				continue
			}
			switch item.Type {
			case "function_call", "custom_tool_call", "tool_search_call":
				order = append(order, "tool_call")
			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				order = append(order, "tool_output")
			case "message":
				if item.Role == "assistant" {
					order = append(order, "agent_message")
				}
			}
		case "event_msg":
			var payload struct {
				Type string         `json:"type"`
				Info map[string]any `json:"info"`
			}
			if json.Unmarshal(lines[i].Payload, &payload) != nil {
				continue
			}
			switch payload.Type {
			case "token_count":
				order = append(order, "token_count")
				tokenCounts = append(tokenCounts, payload.Info)
			case "task_complete":
				order = append(order, "task_complete")
			}
		}
	}
	want := []string{
		"tool_call", "token_usage_record", "tool_output", "token_count",
		"agent_message", "token_usage_record", "token_count", "task_complete",
	}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("rollout order = %#v, want %#v", order, want)
	}
	if len(usageRecords) != 2 || usageRecords[0].ResponseID != "resp-tool" || usageRecords[1].ResponseID != "resp-final" {
		t.Fatalf("usage records = %#v", usageRecords)
	}
	if len(tokenCounts) != 2 {
		t.Fatalf("token_count events = %d, want 2", len(tokenCounts))
	}
	if total, _ := tokenCounts[1]["total_token_usage"].(map[string]any)["total_tokens"].(float64); total != 36 {
		t.Fatalf("second token_count total = %#v, want 36", tokenCounts[1])
	}
	if last, _ := tokenCounts[1]["last_token_usage"].(map[string]any)["total_tokens"].(float64); last != 24 {
		t.Fatalf("second token_count last = %#v, want 24", tokenCounts[1])
	}
}

// TestAppLivePlanModeSplitsProposedPlanLikeRust verifies that a plan-mode
// assistant message is split into visible agent message plus plan at the live
// completion boundary.
func TestAppLivePlanModeSplitsProposedPlanLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	createRecord(t, store, "thread-plan-live", fixedTime())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	rec := router.newAppTurnItemRecorder("thread-plan-live", "turn-plan", fixedTime())
	rec.setPlanMode(true, &planItemIdentities{})
	item := model.AgentItem{ID: "msg-plan", Type: "agent_message", Text: "Here is the plan\n<proposed_plan>\n1. do it\n</proposed_plan>"}
	response := &model.AgentResponse{ResponseID: "resp-plan", Items: []model.AgentItem{item}}
	rec.recordCompletedResponseItem(item, turn.CompletedResponseItemContext{Response: response, ResponseIndex: 0, ItemIndex: 0})
	record, err := store.Read("thread-plan-live", true, true)
	if err != nil {
		t.Fatalf("Read error = %v", err)
	}
	var kinds []string
	for i := range record.Items {
		kinds = append(kinds, record.Items[i].Type)
		if record.Items[i].Type == "agent_message" && strings.Contains(record.Items[i].Text, "<proposed_plan>") {
			t.Fatalf("visible message leaked plan tags: %#v", record.Items[i])
		}
	}
	if !reflect.DeepEqual(kinds, []string{"message", "message", "agent_message", "plan"}) {
		t.Fatalf("stored types = %#v, want [message message agent_message plan]", kinds)
	}
}
