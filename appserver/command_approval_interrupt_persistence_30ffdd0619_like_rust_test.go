package appserver

import (
	"context"
	"sync"
	"testing"
	"time"

	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/telemetry"
	"codex_go/turn"
)

type blockingCommandApprovalReviewSink struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

type blockingCommandCompletionSink struct {
	buffer  *NotificationBuffer
	itemID  string
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newBlockingCommandCompletionSink(itemID string) *blockingCommandCompletionSink {
	return &blockingCommandCompletionSink{
		buffer:  NewNotificationBuffer(),
		itemID:  itemID,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (s *blockingCommandCompletionSink) Notify(notification *Notification) {
	s.buffer.Notify(notification)
	if notification == nil || notification.Method != NotificationItemCompleted {
		return
	}
	params, _ := notification.Params.(*ItemCompletedNotification)
	if params == nil || itemPayloadID(params.Item) != s.itemID {
		return
	}
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

func newBlockingCommandApprovalReviewSink() *blockingCommandApprovalReviewSink {
	return &blockingCommandApprovalReviewSink{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (*blockingCommandApprovalReviewSink) TrackCodexTurnEvent(context.Context, telemetry.CodexTurnEventRequest) {
}

func (s *blockingCommandApprovalReviewSink) TrackCodexReviewEvent(context.Context, telemetry.CodexReviewEventRequest) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

// TestCommandApprovalInterruptedWhileWaitingPersistsDeclineLikeRust pins Rust
// 30ffdd0619: a command item belongs to its approval while the client is still
// deciding. Interrupting that turn completes the item as declined, and a cold
// restart reconstructs the same single command. This target commit does not
// yet require item/completed to precede turn/completed (Rust #64368 does).
func TestCommandApprovalInterruptedWhileWaitingPersistsDeclineLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	completionSink := newBlockingCommandCompletionSink("call-interrupted-approval")
	sink := completionSink.buffer
	broker := NewServerRequestBroker()
	requests := make(chan *ServerRequest, 1)
	workspace := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:   NewRouter(store),
		Turns:          turn.NewTurnService(),
		Agent:          &shellCommandRuntimeAgent{callIDs: []string{"call-interrupted-approval"}, command: "echo should-not-run"},
		ThreadStatus:   NewThreadStatusManager(),
		ServerRequests: broker,
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(completionSink)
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
	started := waitForItemStarted(t, sink, "call-interrupted-approval")
	pending := waitForServerRequestFromChannel(t, requests, ServerRequestCommandExecutionApproval)
	params, ok := pending.Params.(*CommandExecutionRequestApprovalParams)
	if !ok || params.ThreadID != threadID || params.TurnID != turnID || params.ItemID != "call-interrupted-approval" {
		t.Fatalf("approval params = %#v", pending.Params)
	}
	if started.StartedAtMS <= 0 {
		t.Fatalf("item start = %d, want a recorded timestamp", started.StartedAtMS)
	}

	interruptDone := make(chan *Response, 1)
	go func() {
		interruptDone <- router.Handle(requestWithParams(t, IntID(3), MethodTurnInterrupt, turn.TurnInterruptParams{
			ThreadID: threadID,
			TurnID:   turnID,
		}))
	}()
	select {
	case <-completionSink.entered:
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("interrupted command completion did not reach its publication sink")
	}
	select {
	case interrupted := <-interruptDone:
		if interrupted.Error != nil {
			t.Fatalf("turn/interrupt error = %+v", interrupted.Error)
		}
	case <-time.After(asyncTestWaitTimeout):
		close(completionSink.release)
		t.Fatal("turn/interrupt waited for command completion publication; that ordering belongs to Rust #64368")
	}
	close(completionSink.release)
	completed := waitForItemCompleted(t, sink, "call-interrupted-approval")
	if completed.Item["status"] != string(CommandExecutionDeclined) {
		t.Fatalf("interrupted approval status = %v, want declined; item=%#v", completed.Item["status"], completed.Item)
	}
	if completed.Item["exitCode"] != nil || completed.Item["aggregatedOutput"] != nil {
		t.Fatalf("interrupted approval fabricated process output: %#v", completed.Item)
	}
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusInterrupted)
	assertCommandCompletionCount(t, sink, turnID, "call-interrupted-approval", 1)

	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	restarted := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(root)),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = restarted.Close() })
	listed := restarted.Handle(requestWithParams(t, IntID(4), MethodThreadTurnsList, ThreadTurnsListParams{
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
		t.Fatalf("saved interrupted turn = %+v; page=%+v", saved, page.Data)
	}
	commands := []ThreadItem{}
	for _, item := range saved.Items {
		if normalizeThreadItemType(item.Type) == "commandExecution" && threadItemExternalID(&item) == "call-interrupted-approval" {
			commands = append(commands, item)
		}
	}
	if len(commands) != 1 || threadItemCommandStatus(&commands[0]) != CommandExecutionDeclined {
		t.Fatalf("persisted interrupted approvals = %+v, want one declined command", commands)
	}
	if commands[0].StartedAtMS == nil || *commands[0].StartedAtMS != started.StartedAtMS || commands[0].CompletedAtMS == nil {
		t.Fatalf("persisted lifecycle = start %v completion %v, live start %d", commands[0].StartedAtMS, commands[0].CompletedAtMS, started.StartedAtMS)
	}
}

// TestCommandApprovalInterruptedAfterAcceptBeforeLaunchPersistsFailureLikeRust
// pins the second half of Rust 30ffdd0619. The broker has accepted the user's
// approval, but its synchronous response callback has not released the tool to
// launch yet. Interrupting in that window abandons an approved proposal, so the
// command is failed rather than declined.
func TestCommandApprovalInterruptedAfterAcceptBeforeLaunchPersistsFailureLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	sink := NewNotificationBuffer()
	reviews := newBlockingCommandApprovalReviewSink()
	broker := NewServerRequestBroker()
	requests := make(chan *ServerRequest, 1)
	workspace := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:          NewRouter(store),
		Turns:                 turn.NewTurnService(),
		Agent:                 &shellCommandRuntimeAgent{callIDs: []string{"call-approved-not-launched"}, command: "echo should-not-run"},
		ThreadStatus:          NewThreadStatusManager(),
		ServerRequests:        broker,
		Analytics:             reviews,
		AnalyticsRPCTransport: telemetry.AppServerRPCTransportInProcess,
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		requests <- request
	}))
	const connectionID = "conn-approved-not-launched"
	initialize := requestWithParams(t, IntID(10), MethodInitialize, InitializeParams{
		ClientInfo: ClientInfo{Name: "codex-tui", Version: "1.2.3"},
	})
	initialize.ConnectionID = connectionID
	if response := router.Handle(initialize); response.Error != nil {
		t.Fatalf("initialize error = %+v", response.Error)
	}

	threadStartRequest := requestWithParams(t, IntID(11), MethodThreadStart, ThreadStartParams{
		CWD:         workspace,
		HistoryMode: ThreadHistoryPaginated,
	})
	threadStartRequest.ConnectionID = connectionID
	threadStart := router.Handle(threadStartRequest)
	if threadStart.Error != nil {
		t.Fatalf("thread/start error = %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStartRequest := requestWithParams(t, IntID(12), MethodTurnStart, turn.TurnStartParams{
		ThreadID:       threadID,
		Prompt:         "run command",
		CWD:            workspace,
		ApprovalPolicy: string(sandbox.ApprovalUnlessTrusted),
		Config:         map[string]any{"features": map[string]any{"unified_exec": false}},
	})
	turnStartRequest.ConnectionID = connectionID
	turnStart := router.Handle(turnStartRequest)
	if turnStart.Error != nil {
		t.Fatalf("turn/start error = %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	started := waitForItemStarted(t, sink, "call-approved-not-launched")
	pending := waitForServerRequestFromChannel(t, requests, ServerRequestCommandExecutionApproval)

	resolveDone := make(chan error, 1)
	go func() {
		resolved, err := broker.Resolve(OK(pending.ID, &CommandExecutionRequestApprovalResponse{Decision: CommandExecutionApprovalAccept}))
		if err == nil && !resolved {
			err = ErrServerRequestNotFound
		}
		resolveDone <- err
	}()
	select {
	case <-reviews.entered:
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("approval response did not enter its synchronous review callback")
	}
	defer func() {
		select {
		case <-reviews.release:
		default:
			close(reviews.release)
		}
	}()

	interrupted := router.Handle(requestWithParams(t, IntID(13), MethodTurnInterrupt, turn.TurnInterruptParams{
		ThreadID: threadID,
		TurnID:   turnID,
	}))
	if interrupted.Error != nil {
		t.Fatalf("turn/interrupt error = %+v", interrupted.Error)
	}
	completed := waitForItemCompleted(t, sink, "call-approved-not-launched")
	if completed.Item["status"] != string(CommandExecutionFailed) {
		t.Fatalf("approved abandoned command status = %v, want failed; item=%#v", completed.Item["status"], completed.Item)
	}
	if completed.Item["exitCode"] != nil || completed.Item["aggregatedOutput"] != nil {
		t.Fatalf("approved abandoned command fabricated process output: %#v", completed.Item)
	}
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusInterrupted)
	assertCommandCompletionCount(t, sink, turnID, "call-approved-not-launched", 1)

	close(reviews.release)
	if err := <-resolveDone; err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	restarted := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(root)),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = restarted.Close() })
	listed := restarted.Handle(requestWithParams(t, IntID(14), MethodThreadTurnsList, ThreadTurnsListParams{
		ThreadID:      threadID,
		SortDirection: SortAsc,
		ItemsView:     TurnItemsFull,
	}))
	if listed.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", listed.Error)
	}
	page := listed.Result.(*TurnsPage)
	commands := []ThreadItem{}
	for _, historicalTurn := range page.Data {
		if historicalTurn.ID != turnID {
			continue
		}
		for _, item := range historicalTurn.Items {
			if normalizeThreadItemType(item.Type) == "commandExecution" && threadItemExternalID(&item) == "call-approved-not-launched" {
				commands = append(commands, item)
			}
		}
	}
	if len(commands) != 1 || threadItemCommandStatus(&commands[0]) != CommandExecutionFailed {
		t.Fatalf("persisted approved abandoned commands = %+v, want one failed command", commands)
	}
	if commands[0].StartedAtMS == nil || *commands[0].StartedAtMS != started.StartedAtMS || commands[0].CompletedAtMS == nil {
		t.Fatalf("persisted lifecycle = start %v completion %v, live start %d", commands[0].StartedAtMS, commands[0].CompletedAtMS, started.StartedAtMS)
	}
}

// TestCommandApprovalOwnerSurvivesSandboxRetryLikeRust pins Rust 30ffdd0619's
// one-owner-per-invocation behavior. Execution takes the first accepted owner;
// a sandbox retry can then acquire a new owner without publishing a second
// start, and abandoning that accepted retry still publishes one failed end.
func TestCommandApprovalOwnerSurvivesSandboxRetryLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	t.Cleanup(func() { _ = router.Close() })
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	command := "echo retry"
	params := &CommandExecutionRequestApprovalParams{
		ThreadID:    "thread-sandbox-retry",
		TurnID:      "turn-sandbox-retry",
		ItemID:      "call-sandbox-retry",
		StartedAtMS: uint64(time.Now().UTC().UnixMilli()),
		Command:     &command,
	}
	if !router.openCommandApprovalItem(params.ThreadID, params.TurnID, params) {
		t.Fatal("initial approval did not open the command item")
	}
	if !router.approveCommandApprovalItem(params.ThreadID, params.TurnID, params.ItemID) {
		t.Fatal("initial approval did not mark its owner accepted")
	}
	if !router.handoffCommandApprovalItem(params.ThreadID, params.TurnID, params.ItemID) {
		t.Fatal("initial execution did not take the approval owner")
	}

	retry := cloneCommandApprovalParams(params)
	retry.StartedAtMS++
	retry.SandboxDenied = true
	if router.openCommandApprovalItem(retry.ThreadID, retry.TurnID, retry) {
		t.Fatal("sandbox retry duplicated item/started")
	}
	if !router.approveCommandApprovalItem(retry.ThreadID, retry.TurnID, retry.ItemID) {
		t.Fatal("sandbox retry did not reacquire the approval owner")
	}
	if completed := router.completeAbandonedCommandApprovalsForTurn(retry.ThreadID, retry.TurnID); completed != 1 {
		t.Fatalf("abandoned retry completions = %d, want 1", completed)
	}
	_ = waitForItemCompleted(t, sink, retry.ItemID)

	starts := 0
	completions := 0
	for _, notification := range sink.List() {
		switch notification.Method {
		case NotificationItemStarted:
			params, _ := notification.Params.(*ItemStartedNotification)
			if params != nil && params.Item["id"] == retry.ItemID {
				starts++
			}
		case NotificationItemCompleted:
			params, _ := notification.Params.(*ItemCompletedNotification)
			if params != nil && params.Item["id"] == retry.ItemID {
				completions++
				if params.Item["status"] != string(CommandExecutionFailed) {
					t.Fatalf("retry completion = %#v, want failed", params.Item)
				}
			}
		}
	}
	if starts != 1 || completions != 1 {
		t.Fatalf("sandbox retry lifecycle = %d starts, %d completions; want 1, 1", starts, completions)
	}
}

// TestCommandApprovalShutdownPersistsAbandonedOwnerLikeRust pins the shutdown
// tracker added by Rust 30ffdd0619: Close cancels the waiting turn but does not
// close its writers until the declined command publication is durable.
func TestCommandApprovalShutdownPersistsAbandonedOwnerLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	completionSink := newBlockingCommandCompletionSink("call-shutdown-approval")
	sink := completionSink.buffer
	broker := NewServerRequestBroker()
	requests := make(chan *ServerRequest, 1)
	workspace := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:   NewRouter(store),
		Turns:          turn.NewTurnService(),
		Agent:          &shellCommandRuntimeAgent{callIDs: []string{"call-shutdown-approval"}, command: "echo should-not-run"},
		ThreadStatus:   NewThreadStatusManager(),
		ServerRequests: broker,
	})
	router.SetNotificationSink(completionSink)
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		requests <- request
	}))

	threadStart := router.Handle(requestWithParams(t, IntID(21), MethodThreadStart, ThreadStartParams{
		CWD:         workspace,
		HistoryMode: ThreadHistoryPaginated,
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread/start error = %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(22), MethodTurnStart, turn.TurnStartParams{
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
	started := waitForItemStarted(t, sink, "call-shutdown-approval")
	_ = waitForServerRequestFromChannel(t, requests, ServerRequestCommandExecutionApproval)
	closeDone := make(chan error, 1)
	go func() { closeDone <- router.Close() }()
	select {
	case <-completionSink.entered:
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("shutdown command completion did not reach its publication sink")
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned before command completion publication drained: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(completionSink.release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("Close() did not finish after command completion publication drained")
	}
	completed := waitForItemCompleted(t, sink, "call-shutdown-approval")
	if completed.Item["status"] != string(CommandExecutionDeclined) {
		t.Fatalf("shutdown approval status = %v, want declined", completed.Item["status"])
	}
	assertCommandCompletionCount(t, sink, turnID, "call-shutdown-approval", 1)

	restarted := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(root)),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = restarted.Close() })
	listed := restarted.Handle(requestWithParams(t, IntID(23), MethodThreadTurnsList, ThreadTurnsListParams{
		ThreadID:      threadID,
		SortDirection: SortAsc,
		ItemsView:     TurnItemsFull,
	}))
	if listed.Error != nil {
		t.Fatalf("thread/turns/list error = %+v", listed.Error)
	}
	commands := []ThreadItem{}
	for _, historicalTurn := range listed.Result.(*TurnsPage).Data {
		if historicalTurn.ID != turnID {
			continue
		}
		for _, item := range historicalTurn.Items {
			if normalizeThreadItemType(item.Type) == "commandExecution" && threadItemExternalID(&item) == "call-shutdown-approval" {
				commands = append(commands, item)
			}
		}
	}
	if len(commands) != 1 || threadItemCommandStatus(&commands[0]) != CommandExecutionDeclined {
		t.Fatalf("persisted shutdown approvals = %+v, want one declined command", commands)
	}
	if commands[0].StartedAtMS == nil || *commands[0].StartedAtMS != started.StartedAtMS || commands[0].CompletedAtMS == nil {
		t.Fatalf("persisted shutdown lifecycle = start %v completion %v, live start %d", commands[0].StartedAtMS, commands[0].CompletedAtMS, started.StartedAtMS)
	}
}
