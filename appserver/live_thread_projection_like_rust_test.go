package appserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/protocol"
	"codex_go/session"
)

func liveStartedState() *liveThreadProjection {
	state := liveAllItemsProjection()
	state.observe(NotificationTurnStarted, &TurnStartedNotification{
		ThreadID: "thread-1",
		Turn:     liveTestTurn("turn-1", TurnStatusInProgress),
	})
	return state
}

func liveTestTurn(id string, status TurnStatus) Turn {
	return Turn{
		ID:        id,
		Items:     []ThreadItem{},
		ItemsView: TurnItemsFull,
		Status:    status,
		StartedAt: liveInt64Ptr(1),
	}
}

func liveAgentMessage(id, text string) ThreadItem {
	return completedThreadItem(ThreadItem{ID: id, Type: "agentMessage", Role: "assistant", Text: text})
}

func liveCommand(id string) ThreadItem {
	return ThreadItem{
		ID:     id,
		Type:   "commandExecution",
		Status: string(CommandExecutionInProgress),
		Data:   map[string]any{"command": "sleep 60", "cwd": "/tmp", "source": "agent", "status": "inProgress"},
	}
}

func completedThreadItem(item ThreadItem) ThreadItem {
	v := int64(200)
	item.CompletedAtMS = &v
	return item
}

func startedNotification(item ThreadItem) *ItemStartedNotification {
	return itemStartedWithStructured(item, "thread-1", "turn-1", 100)
}

func completedNotification(item ThreadItem) *ItemCompletedNotification {
	return itemCompletedWithStructured(item, "thread-1", "turn-1", 0, 200)
}

func liveInt64Ptr(v int64) *int64 { return &v }

func TestLiveProjectionIncludesAccumulatedAgentTextLikeRust(t *testing.T) {
	state := liveStartedState()
	state.observe(NotificationItemStarted, startedNotification(liveAgentMessage("message-1", "")))
	state.observe(NotificationAgentMessageDelta, &AgentMessageDeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "message-1", Delta: "hello"})
	items := state.inProgressItems()
	if len(items) != 1 || items[0].Item["text"] != "hello" {
		t.Fatalf("in-progress items = %#v", items)
	}
}

func TestLiveProjectionCommandOutputKeepsLatestTwentyThousandCharactersLikeRust(t *testing.T) {
	state := liveStartedState()
	state.observe(NotificationItemStarted, startedNotification(liveCommand("command-1")))
	for _, delta := range []string{strings.Repeat("界", 20010), "β"} {
		state.observe(NotificationCommandExecutionOutputDelta, &CommandExecutionOutputDeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "command-1", Delta: delta})
	}
	items := state.inProgressItems()
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	want := truncatedOutputPrefix + strings.Repeat("界", 19999) + "β"
	if got := items[0].Item["aggregatedOutput"]; got != want {
		t.Fatalf("aggregatedOutput = %q, want %q", got, want)
	}
}

func TestLiveProjectionReplayOnlyDropsCompletedItemsLikeRust(t *testing.T) {
	state := liveInProgressItemsOnlyProjection()
	running := liveCommand("cmd")
	startedAt := int64(100)
	running.StartedAtMS = &startedAt
	active := liveTestTurn("turn-1", TurnStatusInProgress)
	active.Items = []ThreadItem{completedThreadItem(liveAgentMessage("old", "done")), running}
	state.observe(NotificationTurnStarted, &TurnStartedNotification{ThreadID: "thread-1", Turn: active})
	state.observe(NotificationItemStarted, startedNotification(liveAgentMessage("answer", "working")))
	state.observe(NotificationItemCompleted, completedNotification(liveAgentMessage("answer", "done")))
	items := state.inProgressItems()
	if len(items) != 1 || items[0].Item["id"] != "cmd" {
		t.Fatalf("in-progress items = %#v", items)
	}
	snapshot := state.currentTurnSnapshot(TurnItemsFull)
	if snapshot == nil || snapshot.ItemsView != TurnItemsNotLoaded || len(snapshot.Items) != 0 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestLiveProjectionReplayPreservesItemOrderAfterRemovalLikeRust(t *testing.T) {
	state := liveInProgressItemsOnlyProjection()
	state.observe(NotificationTurnStarted, &TurnStartedNotification{ThreadID: "thread-1", Turn: liveTestTurn("turn-1", TurnStatusInProgress)})
	for i := 0; i < 64; i++ {
		state.observe(NotificationItemStarted, startedNotification(liveAgentMessage(string(rune('0'+i/10))+string(rune('0'+i%10)), "")))
	}
	state.observe(NotificationItemCompleted, completedNotification(liveAgentMessage("00", "done")))
	state.observe(NotificationAgentMessageDelta, &AgentMessageDeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "63", Delta: "last"})
	items := state.inProgressItems()
	if len(items) != 63 {
		t.Fatalf("items = %d", len(items))
	}
	if items[0].Item["id"] != "01" || items[62].Item["id"] != "63" || items[62].Item["text"] != "last" {
		t.Fatalf("first/last = %#v / %#v", items[0].Item, items[62].Item)
	}
}

func TestLiveProjectionReplayOnlyIncludesCurrentTurnLikeRust(t *testing.T) {
	state := liveStartedState()
	previous := startedNotification(liveCommand("cmd"))
	state.observe(NotificationItemStarted, previous)
	state.observe(NotificationTurnStarted, &TurnStartedNotification{ThreadID: "thread-1", Turn: liveTestTurn("turn-2", TurnStatusInProgress)})
	current := itemStartedWithStructured(liveAgentMessage("message", "partial"), "thread-1", "turn-2", 100)
	state.observe(NotificationItemStarted, current)
	state.observe(NotificationTurnCompleted, &TurnCompletedNotification{ThreadID: "thread-1", Turn: liveTestTurn("turn-1", TurnStatusInterrupted)})
	state.observe(NotificationItemStarted, previous)
	items := state.inProgressItems()
	if len(items) != 1 || items[0].TurnID != "turn-2" || items[0].Item["id"] != "message" {
		t.Fatalf("in-progress items = %#v", items)
	}
}

func TestLiveProjectionSummaryKeepsOpeningDeliveryAcrossSteerLikeRust(t *testing.T) {
	state := liveStartedState()
	delivery := completedThreadItem(ThreadItem{ID: "prompt", Type: "functionCallOutput", Name: "assign", Data: map[string]any{"kind": "delegation", "output": "Check the build."}})
	compaction := completedThreadItem(ThreadItem{ID: "compact", Type: "contextCompaction"})
	steer := completedThreadItem(ThreadItem{ID: "steer", Type: "userMessage"})
	for _, item := range []ThreadItem{compaction, delivery, steer} {
		state.observe(NotificationItemCompleted, completedNotification(item))
	}
	summary := state.currentTurnSnapshot(TurnItemsSummary)
	if summary == nil || len(summary.Items) != 1 || summary.Items[0].ID != "prompt" {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestLiveProjectionSummaryRequiresNonblankMarkedPromptsLikeRust(t *testing.T) {
	cases := []struct {
		output any
		want   bool
	}{
		{"Check the build.", true},
		{"  ", false},
		{map[string]any{"type": "content_items", "content": []any{map[string]any{"type": "inputText", "text": "Check the build."}}}, false},
	}
	for _, tc := range cases {
		item := ThreadItem{ID: "output", Type: "functionCallOutput", Name: "assign", Data: map[string]any{"kind": "delegation", "output": tc.output}}
		if got := threadItemIsDeliveredPrompt(item); got != tc.want {
			t.Fatalf("output %#v visible = %v, want %v", tc.output, got, tc.want)
		}
	}
}

func TestLiveProjectionSnapshotSelectsSummaryAndClearsOnCompletionLikeRust(t *testing.T) {
	state := liveAllItemsProjection()
	if state.currentTurnSnapshot(TurnItemsSummary) != nil {
		t.Fatal("empty projection snapshot should be nil")
	}
	active := liveTestTurn("turn-1", TurnStatusInProgress)
	active.ClientTurnID = stringPtrIfNotEmpty("client")
	active.RootTurnID = stringPtrIfNotEmpty("root")
	state.observe(NotificationTurnStarted, &TurnStartedNotification{ThreadID: "thread-1", Turn: active})
	for _, item := range []ThreadItem{
		completedThreadItem(ThreadItem{ID: "first", Type: "userMessage"}),
		completedThreadItem(ThreadItem{ID: "steering", Type: "userMessage"}),
		liveAgentMessage("draft", "draft"),
		liveAgentMessage("answer", "answer"),
		completedThreadItem(ThreadItem{ID: "reasoning", Type: "reasoning", Data: map[string]any{"content": []string{strings.Repeat("omitted", 1024)}}}),
	} {
		state.observe(NotificationItemCompleted, completedNotification(item))
	}
	summary := state.currentTurnSnapshot(TurnItemsSummary)
	if summary == nil || len(summary.Items) != 2 || summary.Items[0].ID != "first" || summary.Items[1].ID != "answer" || summary.ItemsView != TurnItemsSummary {
		t.Fatalf("summary = %#v", summary)
	}
	notLoaded := state.currentTurnSnapshot(TurnItemsNotLoaded)
	if notLoaded == nil || notLoaded.ItemsView != TurnItemsNotLoaded || len(notLoaded.Items) != 0 {
		t.Fatalf("notLoaded = %#v", notLoaded)
	}
	state.observe(NotificationItemStarted, startedNotification(liveCommand("cmd")))
	state.observe(NotificationTurnCompleted, &TurnCompletedNotification{ThreadID: "thread-1", Turn: liveTestTurn("turn-1", TurnStatusCompleted)})
	if len(state.inProgressItems()) != 0 || state.currentTurnSnapshot(TurnItemsSummary) != nil {
		t.Fatal("completion should clear projection")
	}
}

func TestLiveProjectionPlanReasoningFileChangeUpdatesLikeRust(t *testing.T) {
	state := liveStartedState()
	for _, item := range []ThreadItem{
		{ID: "plan-1", Type: "plan"},
		{ID: "reasoning-1", Type: "reasoning", Data: map[string]any{}},
		{ID: "file-1", Type: "fileChange", Data: map[string]any{"status": "inProgress"}},
	} {
		state.observe(NotificationItemStarted, startedNotification(item))
	}
	state.observe(NotificationPlanDelta, &DeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "plan-1", Delta: "step one"})
	for _, index := range []int{1024, 2} {
		state.observe(NotificationReasoningSummaryPartAdded, &ReasoningSummaryPartAddedNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "reasoning-1", SummaryIndex: index})
	}
	state.observe(NotificationReasoningSummaryTextDelta, &ReasoningSummaryTextDeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "reasoning-1", Delta: "summary", SummaryIndex: 1})
	state.observe(NotificationReasoningTextDelta, &ReasoningTextDeltaNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "reasoning-1", Delta: "details", ContentIndex: 0})
	changes := []any{map[string]any{"path": "src/main.rs", "diff": "+updated", "kind": map[string]any{"type": "update"}}}
	state.observe(NotificationFileChangePatchUpdated, &FileChangePatchUpdatedNotification{ThreadID: "thread-1", TurnID: "turn-1", ItemID: "file-1", Changes: changes})
	snapshot := state.currentTurnSnapshot(TurnItemsFull)
	if snapshot == nil || len(snapshot.Items) != 3 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if snapshot.Items[0].Text != "step one" {
		t.Fatalf("plan = %#v", snapshot.Items[0])
	}
	summary := threadItemStringSliceFromData(snapshot.Items[1].Data, "summary")
	content := threadItemStringSliceFromData(snapshot.Items[1].Data, "reasoningContent", "content")
	if strings.Join(summary, "|") != "|summary|" || strings.Join(content, "|") != "details" {
		t.Fatalf("reasoning summary=%#v content=%#v", summary, content)
	}
}

func TestLiveProjectionCorrectedAgentMessageIsNotEvictedLikeRust(t *testing.T) {
	state := liveStartedState()
	state.setCompletedAgentMessageRetention(completedAgentMessageKeepLatestText)
	for _, tc := range []struct{ id, text string }{{"a", "old"}, {"b", "draft"}, {"b", "corrected"}, {"c", "latest"}} {
		state.observe(NotificationItemCompleted, completedNotification(liveAgentMessage(tc.id, tc.text)))
	}
	evicted := state.evictedAgentMessageIDs()
	if len(evicted) != 1 {
		t.Fatalf("evicted = %#v", evicted)
	}
	if _, ok := evicted["a"]; !ok {
		t.Fatalf("evicted = %#v", evicted)
	}
	snapshot := state.currentTurnSnapshot(TurnItemsFull)
	if snapshot == nil || len(snapshot.Items) != 3 || snapshot.Items[0].Text != "" || snapshot.Items[1].Text != "corrected" || snapshot.Items[2].Text != "latest" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	state.observe(NotificationItemCompleted, completedNotification(liveAgentMessage("a", "restored")))
	if len(state.evictedAgentMessageIDs()) != 0 {
		t.Fatalf("evicted after restore = %#v", state.evictedAgentMessageIDs())
	}
}

func TestLiveProjectionKeepLatestClearsIntelligentUILikeRust(t *testing.T) {
	state := liveStartedState()
	state.setCompletedAgentMessageRetention(completedAgentMessageKeepLatestText)
	first := completedThreadItem(ThreadItem{ID: "ui-only", Type: "agentMessage", Role: "assistant", intelligentUI: &protocol.IntelligentUI{}})
	state.observe(NotificationItemCompleted, completedNotification(first))
	state.observe(NotificationItemCompleted, completedNotification(liveAgentMessage("next", "next")))
	evicted := state.evictedAgentMessageIDs()
	if _, ok := evicted["ui-only"]; !ok {
		t.Fatalf("ui-only message was not evicted: %#v", evicted)
	}
	live := state.currentTurn.turn.Items[0]
	if live.intelligentUI != nil || live.Text != "" {
		t.Fatalf("evicted ui item = %#v", live)
	}
}

func TestLiveProjectionReleaseSavedMCPResultsKeepsOnlyMatchingCompletedResultLikeRust(t *testing.T) {
	state := liveStartedState()
	mcp := `{"id":"call-1","type":"mcpToolCall","server":"docs","tool":"read","status":"completed","result":{"content":[{"type":"text","text":"saved"}]}}`
	payload := ThreadItemPayload{}
	if err := jsonUnmarshalForProjectionTest(mcp, &payload); err != nil {
		t.Fatal(err)
	}
	item := ThreadItem{ID: "call-1", Type: "mcpToolCall", Data: map[string]any{"server": "docs", "tool": "read", "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "saved"}}}}}
	state.observe(NotificationItemCompleted, completedNotification(item))
	state.releaseSavedMCPResults([]ThreadItemEntry{{TurnID: "turn-1", Item: item}})
	if got := threadItemMCPResult(&state.currentTurn.turn.Items[0]); got != nil {
		t.Fatalf("released MCP result = %#v, want nil", got)
	}
}

func TestLiveProjectionErrorMarksCurrentTurnFailedLikeRust(t *testing.T) {
	state := liveStartedState()
	state.observeError("thread-1", "turn-1", &TurnError{Message: "boom"}, false)
	snapshot := state.currentTurnSnapshot(TurnItemsFull)
	if snapshot == nil || snapshot.Status != TurnStatusFailed || snapshot.Error == nil || snapshot.Error.Message != "boom" {
		t.Fatalf("snapshot after error = %#v", snapshot)
	}
	state.observeError("thread-1", "turn-1", &TurnError{Message: "retry"}, true)
	if snapshot := state.currentTurnSnapshot(TurnItemsFull); snapshot.Error.Message != "boom" {
		t.Fatalf("retry error should be ignored: %#v", snapshot.Error)
	}
}

func jsonUnmarshalForProjectionTest(raw string, out any) error {
	return json.Unmarshal([]byte(raw), out)
}

func TestLiveProjectionObservesCanonicalFormattedAgentStartLikeRust(t *testing.T) {
	format := protocol.AgentMessageFormatIntelligentUI
	item := ThreadItem{ID: "formatted", Type: "agentMessage", Role: "assistant", Text: "<ui>hi</ui>", contentFormat: &format}
	note := itemStartedWithStructured(item, "thread-1", "turn-1", 100)
	if note.Item["text"] != "" || note.Item["type"] != "agentMessage" {
		t.Fatalf("formatted start payload = %#v", note.Item)
	}
	if _, leaked := note.Item["contentFormat"]; leaked {
		t.Fatalf("formatted start leaked contentFormat: %#v", note.Item)
	}
	state := liveStartedState()
	state.observe(NotificationItemStarted, note)
	items := state.inProgressItems()
	if len(items) != 1 || items[0].Item["text"] != "" {
		t.Fatalf("projected formatted start = %#v", items)
	}
}

func TestLiveThreadProjectionRetentionUsesOwnRolloutPathLikeRust(t *testing.T) {
	own := session.Record{
		ID: "thread-own",
		Metadata: session.Metadata{
			HistoryMode: string(ThreadHistoryPaginated),
			Extra: map[string]any{
				"rollout_path": "/tmp/sessions/rollout-2026-12-31T00-00-00-thread-own.jsonl",
			},
		},
	}
	if got := liveThreadProjectionRetention(&own); got != completedAgentMessageKeepLatestText {
		t.Fatalf("paginated own rollout retention = %v, want KeepLatestText", got)
	}
	parentPath := "/tmp/sessions/rollout-2026-12-31T00-00-00-thread-parent.jsonl"
	inherited := session.Record{
		ID: "thread-child",
		Metadata: session.Metadata{
			HistoryMode: string(ThreadHistoryPaginated),
			Extra: map[string]any{
				"rollout_path": parentPath,
			},
		},
	}
	if got := liveThreadProjectionRetention(&inherited); got != completedAgentMessageKeepAll {
		t.Fatalf("paginated inherited rollout retention = %v, want KeepAll", got)
	}
	legacy := session.Record{
		ID: "thread-legacy",
		Metadata: session.Metadata{
			HistoryMode: string(ThreadHistoryLegacy),
			Extra: map[string]any{
				"rollout_path": "/tmp/sessions/rollout-2026-12-31T00-00-00-thread-legacy.jsonl",
			},
		},
	}
	if got := liveThreadProjectionRetention(&legacy); got != completedAgentMessageKeepAll {
		t.Fatalf("legacy retention = %v, want KeepAll", got)
	}
	ephemeral := session.Record{
		ID: "thread-ephemeral",
		Metadata: session.Metadata{
			HistoryMode: string(ThreadHistoryPaginated),
			Extra: map[string]any{
				"ephemeral":    true,
				"rollout_path": "/tmp/sessions/rollout-2026-12-31T00-00-00-thread-ephemeral.jsonl",
			},
		},
	}
	if got := liveThreadProjectionRetention(&ephemeral); got != completedAgentMessageKeepAll {
		t.Fatalf("ephemeral retention = %v, want KeepAll", got)
	}
}

func TestLiveThreadProjectionRetentionResolverDoesNotReenterLiveThreadLockLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	record := &session.Record{
		ID:        "thread-resolver",
		CreatedAt: fixedTime(),
		UpdatedAt: fixedTime(),
		RecencyAt: fixedTime(),
		Metadata: session.Metadata{
			HistoryMode: string(ThreadHistoryPaginated),
		},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	manager := NewThreadManager(nil)
	manager.SetLiveThreadProjectionRolloutResolver(func(threadID string) bool {
		// Re-enter the manager live-thread lock. The resolver must be invoked
		// outside that lock, matching Rust's CodexThread::rollout_path().
		return manager.HasLiveThread(session.ThreadID(threadID))
	})
	done := make(chan error, 1)
	go func() { done <- manager.RetainLiveThread(store, record) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RetainLiveThread() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RetainLiveThread deadlocked in projection retention resolver")
	}
	_ = manager.CloseLiveThreads()
	state := manager.liveProjectionForThread(string(record.ID))
	if state == nil {
		t.Fatal("retained thread has no live projection")
	}
	state.mu.Lock()
	got := state.projection.retention.completedAgent
	state.mu.Unlock()
	if got != completedAgentMessageKeepAll {
		t.Fatalf("resident projection retention = %v, want KeepAll for path-less thread", got)
	}
}
