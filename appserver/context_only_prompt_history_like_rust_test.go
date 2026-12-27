package appserver

import (
	"testing"

	"codex_go/turn"
)

// Rust #66370: a scheduled run can receive its whole prompt through additional
// context, and world-state recording may truncate or skip it, so every turn
// keeps its own full prompt ahead of the reply in paginated history.
func TestScheduledRunKeepsItsPromptInTurnHistoryLikeRust(t *testing.T) {
	router, agent, sink, store := newAdditionalContextTestRouter(t, "")
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:         t.TempDir(),
		HistoryMode: ThreadHistoryPaginated,
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	source := "automation_run"
	text := "Automation: Project report\nAutomation ID: project-report\n\nCheck the project."
	context := map[string]turn.AdditionalContextEntry{
		source:         {Name: &source, Value: text, Kind: turn.AdditionalContextUntrusted},
		"browser_tabs": {Value: "Project page", Kind: turn.AdditionalContextUntrusted},
	}
	turnIDs := make([]string, 0, 2)
	for index := 0; index < 2; index++ {
		start := router.Handle(requestWithParams(t, IntID(int64(2+index)), MethodTurnStart, turn.TurnStartParams{
			ThreadID:          threadID,
			TurnTrigger:       "automation_cron_scheduled",
			AdditionalContext: context,
		}))
		if start.Error != nil {
			t.Fatalf("turn start error: %+v", start.Error)
		}
		turnID := start.Result.(*turn.TurnStartResponse).Turn.ID
		_ = waitForRuntimeAgentRequest(t, agent)
		waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
		turnIDs = append(turnIDs, turnID)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	restarted := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = restarted.Close() })
	listed := restarted.Handle(requestWithParams(t, IntID(9), MethodThreadTurnsList, ThreadTurnsListParams{
		ThreadID:      threadID,
		SortDirection: SortAsc,
		ItemsView:     TurnItemsFull,
	}))
	if listed.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", listed.Error)
	}
	page := listed.Result.(*TurnsPage)
	if len(page.Data) != len(turnIDs) {
		t.Fatalf("listed turns = %d, want %d: %+v", len(page.Data), len(turnIDs), page.Data)
	}
	for index := range page.Data {
		saved := page.Data[index]
		if saved.ID != turnIDs[index] {
			t.Fatalf("turn %d id = %q, want %q", index, saved.ID, turnIDs[index])
		}
		// The record leads the turn and the reply closes it; other turn items,
		// such as the configuration update, sit in between.
		record := saved.Items[0]
		if normalizeThreadItemType(record.Type) != "function_call_output" || record.Name != source || record.Namespace != "agent" || record.Text != text {
			t.Fatalf("prompt record = %+v, want the full %q prompt", record, source)
		}
		if !isUUIDv7(record.ID) {
			t.Fatalf("prompt record id = %q, want UUIDv7", record.ID)
		}
		reply := saved.Items[len(saved.Items)-1]
		if normalizeThreadItemType(reply.Type) != "agentMessage" {
			t.Fatalf("reply item = %+v, want the assistant reply last", reply)
		}
	}
}
