package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

// TestMidTurnCompactionHistoryIncludesCurrentTurnAndPendingToolCallsLikeRust
// covers the root cause: mid-turn compaction used only persisted record.Items,
// which lacked the current user prompt, assistant/tool execution history, and
// the response's pending tool calls. The compactor then summarized an almost
// empty history and all nine replacement summaries lost the task.
func TestMidTurnCompactionHistoryIncludesCurrentTurnAndPendingToolCallsLikeRust(t *testing.T) {
	now := time.Now().UTC()
	const (
		threadID = "thread-midturn-history"
		turnID   = "turn-midturn-history"
	)
	store := session.NewStore(t.TempDir())
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{Model: "gpt-5.4", CWD: t.TempDir(), Extra: map[string]any{}},
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "previous task", Metadata: map[string]any{"turnId": "turn-old"}},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "previous answer", Metadata: map[string]any{"turnId": "turn-old"}},
			// The current prompt is usually already persisted before sampling.
			{ID: runtimeUserPromptSessionItemID(turnID), Type: "message", Role: "user", Text: "fix compaction root cause", Metadata: map[string]any{"turnId": turnID}},
			{ID: "tool-call-1", Type: "function_call", Name: "exec_command", CallID: "call-1", Text: `{"cmd":"rg compaction"}`, Metadata: map[string]any{"turnId": turnID}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	params := &turn.TurnStartParams{ThreadID: threadID, Model: "gpt-5.4"}
	runConfig := &appTurnRunConfig{
		Model: "gpt-5.4", ProviderID: model.OpenAIProviderID, Config: &config.Config{Values: map[string]any{}},
		SessionItems: []session.Item{
			{ID: "ctx-current", Type: "message", Role: "developer", Text: "current world state", Metadata: map[string]any{"turnId": turnID}},
			// Duplicate of the persisted prompt must collapse by identity.
			{ID: runtimeUserPromptSessionItemID(turnID), Type: "message", Role: "user", Text: "fix compaction root cause", Metadata: map[string]any{"turnId": turnID}},
		},
		ExtraSessionItems: func() []session.Item {
			return []session.Item{{ID: "ctx-extra", Type: "message", Role: "developer", Text: "post tool reminder", Metadata: map[string]any{"turnId": turnID}}}
		},
	}
	// Current loop result: an already executed tool output and a current assistant item.
	result := &turn.AgentLoopResult{
		ToolExecutions: []turn.ToolExecutionResult{
			{
				Invocation: &tool.Invocation{ToolName: tool.ToolName{Name: "exec_command"}},
				Output:     &tool.Output{Body: "tool output body", Success: true, ToolName: tool.ToolName{Name: "exec_command"}},
				StartedAt:  now, FinishedAt: now,
			},
		},
		Response: &model.AgentResponse{
			Items: []model.AgentItem{
				{ID: "assistant-now", Type: "agent_message", Text: "I found the compaction gap."},
				{ID: "call-pending", Type: "function_call", Name: "exec_command", CallID: "call-pending", Arguments: `{"cmd":"go test ./..."}`},
				{ID: "call-custom", Type: "custom_tool_call", Name: "apply_patch", CallID: "call-custom", Input: "*** Begin Patch"},
			},
		},
	}
	// sessionItemsForTurn does not persist calls; it persists assistant/execution items.
	router := &RuntimeRouter{}
	turnItems := router.sessionItemsForTurn(turnID, params, result, now)
	history := router.midTurnCompactionHistory(turnID, recordItemsFromStore(t, store, threadID), runConfig, turnItems, result.Response, now)

	var texts []string
	callIDs := map[string]int{}
	for i := range history {
		texts = append(texts, history[i].Text)
		if history[i].CallID != "" {
			callIDs[history[i].CallID]++
		}
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"previous task", "previous answer", "fix compaction root cause",
		"current world state", "post tool reminder", "I found the compaction gap.",
		"tool output body", `"cmd":"rg compaction"`, `"cmd":"go test ./..."`, "*** Begin Patch",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("mid-turn compaction history missing %q:\n%s", want, joined)
		}
	}
	if callIDs["call-1"] != 1 {
		t.Fatalf("persisted tool call call-1 count = %d, want 1 (history=%#v)", callIDs["call-1"], history)
	}
	if callIDs["call-pending"] != 1 || callIDs["call-custom"] != 1 {
		t.Fatalf("pending tool call counts = %#v, want pending and custom calls once", callIDs)
	}
	// Rust order: turn-start session context precedes the current user prompt;
	// post-tool reminders and pending tool calls come after the prompt.
	indexOf := func(text string) int {
		for i := range history {
			if history[i].Text == text {
				return i
			}
		}
		return -1
	}
	promptIdx := indexOf("fix compaction root cause")
	contextIdx := indexOf("current world state")
	extraIdx := indexOf("post tool reminder")
	if promptIdx < 0 || contextIdx < 0 || extraIdx < 0 {
		t.Fatalf("missing ordering items: prompt=%d context=%d extra=%d", promptIdx, contextIdx, extraIdx)
	}
	if contextIdx >= promptIdx {
		t.Fatalf("turn-start context index %d must precede user prompt index %d: %#v", contextIdx, promptIdx, history)
	}
	if extraIdx <= promptIdx {
		t.Fatalf("post-tool reminder index %d must follow user prompt index %d: %#v", extraIdx, promptIdx, history)
	}
}

// TestParamsHistoryWinsOverRecordItemsLikeRust verifies compactThreadWithHistory
// honors the explicit mid-turn history snapshot instead of silently replacing
// it with record.Items.
func TestParamsHistoryWinsOverRecordItemsLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	const (
		threadID = "thread-params-history"
		turnID   = "turn-params-history"
	)
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{Model: "gpt-5.4", CWD: t.TempDir(), Extra: map[string]any{}},
		Items: []session.Item{
			{ID: "old", Type: "message", Role: "user", Text: "persisted old history", Metadata: map[string]any{"turnId": "turn-old"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	runner := &midTurnHistoryRecordingRunner{}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store), Config: config.NewConfigService(t.TempDir()), CompactRunner: runner,
		Models: model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{Slug: "gpt-5.4", ContextWindow: 200000}}})),
	})
	if _, _, err := router.compactThreadWithHistory(context.Background(), &runtimeCompactRequest{
		ThreadID: threadID, TurnID: turnID, Trigger: compact.TriggerAuto, Reason: compact.ReasonTokenLimit,
		Phase: compact.PhaseMidTurn, Prompt: "Summarize the conversation so far.",
		History: []compact.Item{
			{ID: "snapshot-user", Type: "message", Role: "user", Kind: "user_message", Text: "task from params.History", TurnID: turnID},
			{ID: "snapshot-call", Type: "function_call", Name: "exec_command", CallID: "call-snapshot", Text: `{"cmd":"pending"}`, TurnID: turnID},
		},
	}, nil); err != nil {
		t.Fatalf("compactThreadWithHistory() error = %v", err)
	}
	if runner.request == nil {
		t.Fatal("compaction runner received no request")
	}
	var sawSnapshot, sawPersisted bool
	for _, item := range runner.request.History {
		if strings.Contains(item.Text, "task from params.History") {
			sawSnapshot = true
		}
		if strings.Contains(item.Text, "persisted old history") {
			sawPersisted = true
		}
	}
	if !sawSnapshot || sawPersisted {
		t.Fatalf("compaction request history = %#v, want params.History only", runner.request.History)
	}
}

// TestCompactionReplacementPreservesAndStampsTurnIDsLikeRust verifies both
// sides of Rust's set_turn_id_if_missing: retained old items keep their own turn
// ID, while the new summary/replacement context get the compaction turn ID so a
// paginated rollout append succeeds.
func TestCompactionReplacementPreservesAndStampsTurnIDsLikeRust(t *testing.T) {
	now := time.Now().UTC()
	const turnID = "turn-compaction"

	summary := compact.BuildCompactedHistory(nil, nil, "new summary")[0]
	if summary.TurnID != "" {
		t.Fatalf("summary unexpectedly pre-stamped: %q", summary.TurnID)
	}
	history := []compact.Item{
		{ID: "old-user", Type: "message", Role: "user", Kind: "user_message", Text: "old user", TurnID: "turn-old"},
		{ID: "legacy-user", Type: "message", Role: "user", Kind: "user_message", Text: "legacy user"},
		summary,
	}
	stampCompactSummaryTurnID(history, turnID)
	if history[0].TurnID != "turn-old" {
		t.Fatalf("old turn ID overwritten: %q", history[0].TurnID)
	}
	if history[1].TurnID != "" {
		t.Fatalf("legacy retained item should keep empty before install: %q", history[1].TurnID)
	}
	if history[2].TurnID != turnID {
		t.Fatalf("summary turn ID = %q, want %q", history[2].TurnID, turnID)
	}

	converted := sessionItemsFromCompactItems(history, now)
	stampCompactionItemsTurnIDIfMissing(converted, turnID)
	if got := converted[0].Metadata["turnId"]; got != "turn-old" {
		t.Fatalf("old converted turn ID = %#v, want turn-old", got)
	}
	if got := converted[1].Metadata["turnId"]; got != turnID {
		t.Fatalf("legacy converted turn ID = %#v, want %q", got, turnID)
	}
	if got := converted[2].Metadata["turnId"]; got != turnID {
		t.Fatalf("summary converted turn ID = %#v, want %q", got, turnID)
	}

	home := t.TempDir()
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{CodexHome: home, ThreadID: "thread-turnid-paginated", HistoryMode: "paginated"})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	if err := rollout.AppendSessionItems(recorder, converted, now); err != nil {
		t.Fatalf("paginated AppendSessionItems() error = %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	path, err := rollout.FindThreadPath(home, "thread-turnid-paginated", false)
	if err != nil {
		t.Fatalf("FindThreadPath() error = %v", err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	var turnIDs []string
	for _, line := range lines {
		if line.Type != "event_msg" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(line.Payload, &payload); err != nil {
			t.Fatalf("decode event_msg: %v", err)
		}
		if anyToString(payload["type"]) != "item_completed" {
			continue
		}
		turnID := strings.TrimSpace(anyToString(payload["turn_id"]))
		if turnID == "" {
			t.Fatalf("paginated item_completed missing turn_id: %s", line.Payload)
		}
		turnIDs = append(turnIDs, turnID)
	}
	if len(turnIDs) < 3 {
		t.Fatalf("paginated item_completed turn IDs = %#v, want old, legacy-filled, and summary turns", turnIDs)
	}
	if turnIDs[0] != "turn-old" || turnIDs[1] != turnID || turnIDs[2] != turnID {
		t.Fatalf("paginated item_completed turn IDs = %#v, want [turn-old %s %s]", turnIDs, turnID, turnID)
	}
}

// TestTruncateMCPArgumentsRuntimeToggleLikeRust verifies #70158's feature
// enablement reaches the runtime turn config and recorder lookup.
func TestTruncateMCPArgumentsRuntimeToggleLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	now := time.Now().UTC()
	const threadID = "thread-mcp-toggle"
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: home, Model: "gpt-5.4"},
	}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store), Config: config.NewConfigService(home),
		Features: features.NewFeatureService(nil),
	})
	if router.persistFullMCPArgumentsForThread(threadID) {
		t.Fatal("truncate_mcp_arguments defaults to true, so full MCP arguments must be disabled")
	}
	response := router.Handle(requestWithParams(t, IntID(1), MethodExperimentalFeatureSet, features.FeatureEnablementSetParams{
		Enablement: map[string]bool{"truncate_mcp_arguments": false},
	}))
	if response.Error != nil {
		t.Fatalf("experimentalFeature/enablement/set = %+v", response.Error)
	}
	if !router.persistFullMCPArgumentsForThread(threadID) {
		t.Fatal("truncate_mcp_arguments=false must persist full MCP arguments")
	}
}

func recordItemsFromStore(t *testing.T, store *session.Store, threadID string) []session.Item {
	t.Helper()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		t.Fatalf("Read(%s) error = %v", threadID, err)
	}
	return record.Items
}

type midTurnHistoryRecordingRunner struct {
	request *compact.Request
}

func (r *midTurnHistoryRecordingRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	copied := *request
	r.request = &copied
	summary := "mid-turn summary"
	return &compact.Result{
		Status: compact.StatusCompleted, Request: copied, Summary: summary,
		NewHistory:  compact.BuildCompactedHistory(nil, nil, summary),
		CompletedAt: time.Now().UTC(), Source: compact.SourceRemote,
	}, nil
}

func anyToString(value any) string {
	text, _ := value.(string)
	return text
}
