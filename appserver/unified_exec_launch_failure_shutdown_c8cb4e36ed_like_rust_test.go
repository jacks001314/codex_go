package appserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

const shutdownLaunchFailureCallID = "interrupted-launch-failure"

type launchFailureRuntimeAgent struct {
	missingCWD string
}

func (a *launchFailureRuntimeAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &model.AgentResponse{
		ResponseID: "resp-launch-failure",
		Items: []model.AgentItem{{
			ID:        shutdownLaunchFailureCallID,
			Type:      "function_call",
			Name:      tool.DefaultExecCommandToolName,
			CallID:    shutdownLaunchFailureCallID,
			Arguments: fmt.Sprintf(`{"cmd":%q,"workdir":%q,"login":false}`, os.Args[0], a.missingCWD),
		}},
	}, nil
}

type pausingCommandCompletionSink struct {
	buffer  *NotificationBuffer
	itemID  string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *pausingCommandCompletionSink) Notify(notification *Notification) {
	if notification != nil && notification.Method == NotificationItemCompleted {
		params, _ := notification.Params.(*ItemCompletedNotification)
		if params != nil && params.Item["id"] == s.itemID {
			s.once.Do(func() {
				close(s.entered)
				<-s.release
			})
		}
	}
	s.buffer.Notify(notification)
}

// TestUnifiedExecLaunchFailureShutdownDrainsLikeRust pins Rust c8cb4e36ed:
// shutdown waits for an admitted launch-failure completion to finish
// publication, and a cold restart keeps that failed command in the interrupted
// turn instead of closing the thread store underneath it.
func TestUnifiedExecLaunchFailureShutdownDrainsLikeRust(t *testing.T) {
	root := t.TempDir()
	workspace := t.TempDir()
	missingCWD := filepath.Join(workspace, "missing-work-directory")
	store := session.NewStore(root)
	buffer := NewNotificationBuffer()
	sink := &pausingCommandCompletionSink{
		buffer:  buffer,
		itemID:  shutdownLaunchFailureCallID,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	released := false
	t.Cleanup(func() {
		if !released {
			close(sink.release)
		}
	})
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        &launchFailureRuntimeAgent{missingCWD: missingCWD},
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(sink)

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
		Prompt:         "run command from a missing working directory",
		CWD:            workspace,
		ApprovalPolicy: string(sandbox.ApprovalNever),
		SandboxPolicy:  string(sandbox.SandboxDangerFullAccess),
		Config:         map[string]any{"features": map[string]any{"unified_exec": true}},
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn/start error = %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID

	select {
	case <-sink.entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for paused launch failure; notifications=%s", notificationsDebugJSON(buffer.List()))
	}

	closed := make(chan error, 1)
	go func() { closed <- router.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close() returned before launch failure publication was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(sink.release)
	released = true
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not finish after launch failure publication was released")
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
	var saved *Turn
	for index := range page.Data {
		if page.Data[index].ID == turnID {
			saved = &page.Data[index]
			break
		}
	}
	if saved == nil || saved.Status != TurnStatusInterrupted {
		t.Fatalf("saved interrupted turn = %+v, page=%+v", saved, page.Data)
	}
	commands := []ThreadItem{}
	for _, item := range saved.Items {
		if normalizeThreadItemType(item.Type) == "commandExecution" && threadItemExternalID(&item) == shutdownLaunchFailureCallID {
			commands = append(commands, item)
		}
	}
	if len(commands) != 1 || threadItemCommandStatus(&commands[0]) != CommandExecutionFailed {
		t.Fatalf("persisted launch failures = %+v, want one failed command", commands)
	}
	if threadItemInt64PtrFromData(commands[0].Data, "exitCode", "exit_code") == nil || *threadItemInt64PtrFromData(commands[0].Data, "exitCode", "exit_code") != -1 {
		t.Fatalf("persisted exit code = %+v, want -1", commands[0].Data)
	}
	if _, ok := commands[0].Data["processId"]; ok {
		t.Fatalf("persisted launch failure reported processId: %+v", commands[0].Data)
	}
	if _, ok := commands[0].Data["process_id"]; ok {
		t.Fatalf("persisted launch failure reported process_id: %+v", commands[0].Data)
	}
	duration := threadItemInt64PtrFromData(commands[0].Data, "durationMs", "duration_ms")
	if duration == nil || *duration != 0 {
		t.Fatalf("persisted duration = %+v, want 0", commands[0].Data)
	}
	output := threadItemStringFromData(commands[0].Data, "aggregatedOutput", "aggregated_output", "output")
	if strings.TrimSpace(output) == "" {
		t.Fatalf("persisted launch diagnostic = %q, want non-empty output", output)
	}
}
