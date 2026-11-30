package appserver

import (
	"testing"
	"time"

	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/turn"
)

// TestCommandApprovalTerminalItemsPersistLikeRust pins Rust #64341: the
// approval prompt owns a proposed command item. A rejection or an invalid
// response completes that item before the turn and keeps it in full history.
func TestCommandApprovalTerminalItemsPersistLikeRust(t *testing.T) {
	tests := []struct {
		name           string
		decision       any
		requestError   bool
		wantStatus     CommandExecutionStatus
		wantTurnStatus TurnStatus
	}{
		{name: "decline", decision: CommandExecutionApprovalDecline, wantStatus: CommandExecutionDeclined, wantTurnStatus: TurnStatusCompleted},
		{name: "cancel", decision: CommandExecutionApprovalCancel, wantStatus: CommandExecutionDeclined, wantTurnStatus: TurnStatusInterrupted},
		{name: "invalid response", decision: map[string]any{"unexpected": "response"}, wantStatus: CommandExecutionFailed, wantTurnStatus: TurnStatusCompleted},
		{name: "request error", requestError: true, wantStatus: CommandExecutionFailed, wantTurnStatus: TurnStatusCompleted},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store := session.NewStore(root)
			sink := NewNotificationBuffer()
			broker := NewServerRequestBroker()
			requests := make(chan *ServerRequest, 1)
			workspace := t.TempDir()
			router := NewRuntimeRouter(RuntimeServices{
				ThreadRouter:   NewRouter(store),
				Turns:          turn.NewTurnService(),
				Agent:          &shellCommandRuntimeAgent{callIDs: []string{"call-approval-terminal"}, command: "echo should-not-run"},
				ThreadStatus:   NewThreadStatusManager(),
				ServerRequests: broker,
			})
			t.Cleanup(func() { _ = router.Close() })
			router.SetNotificationSink(sink)
			router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
				requests <- request
			}))

			threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
				CWD:         workspace,
				HistoryMode: ThreadHistoryPaginated,
			}))
			if threadStart.Error != nil {
				t.Fatalf("thread/start error = %+v", threadStart.Error)
			}
			threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
			turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
				ThreadID:       threadID,
				Prompt:         "run command",
				CWD:            workspace,
				ApprovalPolicy: string(sandbox.ApprovalUnlessTrusted),
				Config:         map[string]any{"features": map[string]any{"unified_exec": false}},
			}))
			if turnStart.Error != nil {
				t.Fatalf("turn/start error = %+v", turnStart.Error)
			}
			turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
			pending := waitForServerRequestFromChannel(t, requests, ServerRequestCommandExecutionApproval)
			response := OK(pending.ID, &CommandExecutionRequestApprovalResponse{Decision: tc.decision})
			if tc.requestError {
				response = ErrorResponse(pending.ID, -32603, "approval request failed", nil)
			}
			if ok, err := broker.Resolve(response); err != nil || !ok {
				t.Fatalf("Resolve() ok=%v error=%v", ok, err)
			}

			completed := waitForItemCompleted(t, sink, "call-approval-terminal")
			if completed.Item["status"] != string(tc.wantStatus) {
				t.Fatalf("completed status = %v, want %s; item=%#v", completed.Item["status"], tc.wantStatus, completed.Item)
			}
			if completed.Item["exitCode"] != nil || completed.Item["aggregatedOutput"] != nil {
				t.Fatalf("approval-only completion fabricated process output: %#v", completed.Item)
			}
			waitForTurnCompletedStatus(t, sink, turnID, tc.wantTurnStatus)
			assertCommandCompletionBeforeTurn(t, sink, turnID, "call-approval-terminal")
			assertCommandCompletionCount(t, sink, turnID, "call-approval-terminal", 1)

			if err := router.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			restarted := NewRuntimeRouter(RuntimeServices{
				ThreadRouter: NewRouter(session.NewStore(root)),
				Turns:        turn.NewTurnService(),
				ThreadStatus: NewThreadStatusManager(),
			})
			t.Cleanup(func() { _ = restarted.Close() })
			listed := restarted.Handle(requestWithParams(t, IntID(3), MethodThreadTurnsList, ThreadTurnsListParams{
				ThreadID:      threadID,
				SortDirection: SortAsc,
				ItemsView:     TurnItemsFull,
			}))
			if listed.Error != nil {
				t.Fatalf("thread/turns/list error = %+v", listed.Error)
			}
			page := listed.Result.(*TurnsPage)
			var commands []ThreadItem
			for _, historicalTurn := range page.Data {
				if historicalTurn.ID != turnID {
					continue
				}
				for _, item := range historicalTurn.Items {
					if normalizeThreadItemType(item.Type) == "commandExecution" && threadItemExternalID(&item) == "call-approval-terminal" {
						commands = append(commands, item)
					}
				}
			}
			if len(commands) != 1 {
				t.Fatalf("persisted commands = %d, want 1; turns=%+v", len(commands), page.Data)
			}
			if got := threadItemCommandStatus(&commands[0]); got != tc.wantStatus {
				t.Fatalf("persisted status = %s, want %s; item=%+v", got, tc.wantStatus, commands[0])
			}
			if got := threadItemCommand(&commands[0]); got != "echo should-not-run" {
				t.Fatalf("persisted command = %q", got)
			}
			if commands[0].StartedAtMS == nil || commands[0].CompletedAtMS == nil || *commands[0].CompletedAtMS < *commands[0].StartedAtMS {
				t.Fatalf("persisted lifecycle = start %v, completion %v", commands[0].StartedAtMS, commands[0].CompletedAtMS)
			}
		})
	}
}

func assertCommandCompletionCount(t *testing.T, sink *NotificationBuffer, turnID string, itemID string, want int) {
	t.Helper()
	got := 0
	for _, notification := range sink.List() {
		if notification.Method != NotificationItemCompleted {
			continue
		}
		params, _ := notification.Params.(*ItemCompletedNotification)
		if params != nil && params.TurnID == turnID && params.Item["id"] == itemID {
			got++
		}
	}
	if got != want {
		t.Fatalf("item/completed count = %d, want %d", got, want)
	}
}

func assertCommandCompletionBeforeTurn(t *testing.T, sink *NotificationBuffer, turnID string, itemID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		itemIndex := -1
		turnIndex := -1
		for index, notification := range sink.List() {
			switch notification.Method {
			case NotificationItemCompleted:
				params, _ := notification.Params.(*ItemCompletedNotification)
				if params != nil && params.TurnID == turnID && params.Item["id"] == itemID {
					itemIndex = index
				}
			case NotificationTurnCompleted:
				params, _ := notification.Params.(*TurnCompletedNotification)
				if params != nil && params.Turn.ID == turnID {
					turnIndex = index
				}
			}
		}
		if itemIndex >= 0 && turnIndex >= 0 {
			if itemIndex >= turnIndex {
				t.Fatalf("item/completed index %d, want before turn/completed index %d", itemIndex, turnIndex)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for ordered item/completed and turn/completed")
}
