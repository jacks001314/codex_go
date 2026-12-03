package appserver

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

// parallelDeclineRuntimeAgent proposes two shell commands in one sampling round
// so both command approvals are open at the same time (Rust #64960's desktop
// sequence: the client declines every open prompt before sending Stop).
type parallelDeclineRuntimeAgent struct {
	mu      sync.Mutex
	calls   int
	callIDs []string
}

func (a *parallelDeclineRuntimeAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		items := make([]model.AgentItem, 0, len(a.callIDs))
		for _, callID := range a.callIDs {
			arguments, err := json.Marshal(map[string]any{"command": "echo should-not-run"})
			if err != nil {
				return nil, err
			}
			items = append(items, model.AgentItem{
				ID:        callID,
				Type:      "function_call",
				Name:      tool.DefaultShellCommandToolName,
				CallID:    callID,
				Arguments: string(arguments),
			})
		}
		return &model.AgentResponse{ResponseID: "resp-parallel-declines", Items: items}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-parallel-declines-done",
		Message:    "done",
		Items: []model.AgentItem{{
			ID:   "msg-parallel-declines-done",
			Type: "agent_message",
			Text: "done",
		}},
	}, nil
}

// turnAbortedDeclineSink snapshots the persisted history when the interrupted
// terminal event arrives, so the test can prove every claimed decline reached
// history before turn/completed was published.
type turnAbortedDeclineSink struct {
	buffer *NotificationBuffer
	store  *session.Store

	mu       sync.Mutex
	threadID string
	turnID   string
	declined map[string]bool
	loadErr  error
	once     sync.Once
}

func (s *turnAbortedDeclineSink) Notify(notification *Notification) {
	s.buffer.Notify(notification)
	s.mu.Lock()
	threadID, turnID := s.threadID, s.turnID
	s.mu.Unlock()
	if threadID == "" || turnID == "" || notification == nil || notification.Method != NotificationTurnCompleted {
		return
	}
	completed, _ := notification.Params.(*TurnCompletedNotification)
	if completed == nil || completed.Turn.ID != turnID || completed.Turn.Status != TurnStatusInterrupted {
		return
	}
	s.once.Do(func() {
		declined := map[string]bool{}
		record, err := s.store.Load(session.ThreadID(threadID))
		if err == nil {
			for _, item := range record.Items {
				if normalizeThreadItemType(item.Type) != "commandExecution" {
					continue
				}
				if stringFromMap(item.Data, "status") != string(CommandExecutionDeclined) {
					continue
				}
				declined[firstNonEmpty(item.CallID, item.ID)] = true
			}
		}
		s.mu.Lock()
		s.declined = declined
		s.loadErr = err
		s.mu.Unlock()
	})
}

func (s *turnAbortedDeclineSink) watch(threadID string, turnID string) {
	s.mu.Lock()
	s.threadID = threadID
	s.turnID = turnID
	s.mu.Unlock()
}

func (s *turnAbortedDeclineSink) snapshot() (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.declined, s.loadErr
}

// TestStopRecordsEveryDeclinedCommandBeforeTurnAbortedLikeRust pins Rust
// #64960: when Stop follows several command declines, the interrupted turn
// claims every open proposal, records each decline in submission order, and
// only then publishes the turn-aborted event.
func TestStopRecordsEveryDeclinedCommandBeforeTurnAbortedLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	sink := &turnAbortedDeclineSink{buffer: NewNotificationBuffer(), store: store}
	broker := NewServerRequestBroker()
	requests := make(chan *ServerRequest, 2)
	workspace := t.TempDir()
	callIDs := []string{"decline-one", "decline-two"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:   NewRouter(store),
		Turns:          turn.NewTurnService(),
		Agent:          &parallelDeclineRuntimeAgent{callIDs: callIDs},
		ThreadStatus:   NewThreadStatusManager(),
		ServerRequests: broker,
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		requests <- request
	}))

	threadStart := router.Handle(requestWithParams(t, IntID(31), MethodThreadStart, ThreadStartParams{
		CWD:         workspace,
		HistoryMode: ThreadHistoryPaginated,
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread/start error = %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(32), MethodTurnStart, turn.TurnStartParams{
		ThreadID:       threadID,
		Prompt:         "run two commands",
		CWD:            workspace,
		ApprovalPolicy: string(sandbox.ApprovalUnlessTrusted),
		Config:         map[string]any{"features": map[string]any{"unified_exec": false}},
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn/start error = %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	sink.watch(threadID, turnID)

	open := map[string]bool{}
	for len(open) < len(callIDs) {
		pending := waitForServerRequestFromChannel(t, requests, ServerRequestCommandExecutionApproval)
		params, ok := pending.Params.(*CommandExecutionRequestApprovalParams)
		if !ok || params.ThreadID != threadID || params.TurnID != turnID {
			t.Fatalf("approval params = %#v", pending.Params)
		}
		open[params.ItemID] = true
	}
	for _, callID := range callIDs {
		if !open[callID] {
			t.Fatalf("approval for %q never opened; open=%v", callID, open)
		}
	}

	interruptStartedAt := time.Now()
	interrupted := router.Handle(requestWithParams(t, IntID(33), MethodTurnInterrupt, turn.TurnInterruptParams{
		ThreadID: threadID,
		TurnID:   turnID,
	}))
	if interrupted.Error != nil {
		t.Fatalf("turn/interrupt error = %+v", interrupted.Error)
	}
	waitForTurnCompletedStatus(t, sink.buffer, turnID, TurnStatusInterrupted)
	if elapsed := time.Since(interruptStartedAt); elapsed > asyncTestWaitTimeout {
		t.Fatalf("interrupt took %s", elapsed)
	}

	// The sink captures its history snapshot inside Notify, after the terminal
	// event reaches the buffer the wait above polls, so wait for that capture to
	// finish instead of racing it. The snapshot still reflects the store as the
	// event was delivered, which is the ordering this test pins.
	deadline := time.Now().Add(3 * time.Second)
	var declined map[string]bool
	for {
		var err error
		declined, err = sink.snapshot()
		if err != nil {
			t.Fatalf("history load error = %v", err)
		}
		if declined != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn/completed interrupted arrived before its history snapshot")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, callID := range callIDs {
		if !declined[callID] {
			t.Fatalf("declined commands at turn-aborted = %v, want %q recorded before the terminal event", declined, callID)
		}
	}
}

// TestCommandApprovalHistoryBarrierWaitsForEveryClaimedWriteLikeRust pins the
// barrier itself: TurnAborted waits until every claimed decline for the turn
// has finished its history write.
func TestCommandApprovalHistoryBarrierWaitsForEveryClaimedWriteLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	t.Cleanup(func() { _ = router.Close() })
	const (
		threadID = "thread-history-barrier"
		turnID   = "turn-history-barrier"
	)
	// A claimed decline must register its pending history write while holding
	// the same lock the abandonment scan takes.
	command := "echo barrier"
	params := &CommandExecutionRequestApprovalParams{
		ThreadID:    threadID,
		TurnID:      turnID,
		ItemID:      "decline-registered",
		StartedAtMS: uint64(time.Now().UTC().UnixMilli()),
		Command:     &command,
	}
	if !router.openCommandApprovalItem(threadID, turnID, params) {
		t.Fatal("approval did not open its command item")
	}
	if _, _, claimed := router.claimCommandItemCompletion(threadID, turnID, params.ItemID, CommandExecutionDeclined); !claimed {
		t.Fatal("declined command was not claimed")
	}
	if pending := router.commandApprovalHistoryPendingCount(threadID, turnID); pending != 1 {
		t.Fatalf("claimed decline registered %d pending writes, want 1", pending)
	}
	router.endCommandApprovalHistoryWrite(threadID, turnID)
	if pending := router.commandApprovalHistoryPendingCount(threadID, turnID); pending != 0 {
		t.Fatalf("recorded decline left %d pending writes, want 0", pending)
	}

	router.itemStartedTimesMu.Lock()
	router.noteCommandApprovalHistoryPendingLocked(threadID, turnID)
	router.noteCommandApprovalHistoryPendingLocked(threadID, turnID)
	router.itemStartedTimesMu.Unlock()

	drained := make(chan struct{})
	go func() {
		router.drainCommandApprovalHistoryWrites(threadID, turnID)
		close(drained)
	}()
	select {
	case <-drained:
		t.Fatal("barrier drained before any claimed write finished")
	case <-time.After(50 * time.Millisecond):
	}
	router.endCommandApprovalHistoryWrite(threadID, turnID)
	select {
	case <-drained:
		t.Fatal("barrier drained while one claimed write was still pending")
	case <-time.After(50 * time.Millisecond):
	}
	router.endCommandApprovalHistoryWrite(threadID, turnID)
	select {
	case <-drained:
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("barrier did not drain after every claimed write finished")
	}
}

func (r *RuntimeRouter) commandApprovalHistoryPendingCount(threadID string, turnID string) int {
	key := itemLifecycleKey(threadID, turnID, "")
	r.commandApprovalHistoryMu.Lock()
	defer r.commandApprovalHistoryMu.Unlock()
	return r.commandApprovalHistoryPending[key]
}
