package appserver

import (
	"encoding/json"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

func newQueuedClientTurnIDStore(t *testing.T, threadID session.ThreadID, submission session.QueuedSubmission) *session.Store {
	t.Helper()
	store := session.NewStore(t.TempDir())
	if err := store.Create(&session.Record{ID: threadID, SessionID: string(threadID), Metadata: session.Metadata{HistoryMode: "legacy"}}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := store.EnqueueSubmission(threadID, submission); err != nil {
		t.Fatalf("EnqueueSubmission() error = %v", err)
	}
	return store
}

// Mirrors Rust #65369: a queued submission keeps the caller's client turn id
// across edits and passes it, together with the client message id, to the turn
// it starts when the queue wakes the thread.
func TestQueuedDispatchCarriesClientTurnIDLikeRust(t *testing.T) {
	threadID := session.ThreadID("thread-queue-client-turn")
	store := newQueuedClientTurnIDStore(t, threadID, session.QueuedSubmission{
		ID:                  "q-1",
		Input:               []any{map[string]any{"type": "text", "text": "hello"}},
		ClientUserMessageID: "client-message",
		ClientTurnID:        "caller-turn",
	})
	updated, err := store.UpdateQueueSubmission(threadID, "q-1", []any{map[string]any{"type": "text", "text": "edited"}})
	if err != nil {
		t.Fatalf("UpdateQueueSubmission() error = %v", err)
	}
	if updated.ClientTurnID != "caller-turn" || updated.ClientUserMessageID != "client-message" {
		t.Fatalf("edited submission = %#v, want the caller ids preserved", updated)
	}

	agent := newBlockingReviewRuntimeAgent()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ThreadExtras: NewThreadExtraService(),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
	})
	router.markResponseThreadLoaded(&ThreadResumeResponse{Thread: &Thread{ID: string(threadID)}}, "conn-1")
	router.maybeDispatchQueuedSubmissionIfIdle(string(threadID))
	waitForBlockingReviewRuntimeAgentRequest(t, agent)

	active := router.threads.ActiveTurn(string(threadID))
	if active == nil || active.Params == nil {
		t.Fatalf("queued turn was not started: %#v", active)
	}
	if active.Params.ClientTurnID != "caller-turn" {
		t.Fatalf("queued dispatch client turn id = %q, want caller-turn", active.Params.ClientTurnID)
	}
	if active.Params.ClientUserMessageID != "client-message" {
		t.Fatalf("queued dispatch client message id = %q, want client-message", active.Params.ClientUserMessageID)
	}
	if active.Params.TurnTrigger != "queue" {
		t.Fatalf("queued dispatch turn trigger = %q, want queue", active.Params.TurnTrigger)
	}

	attribution := turnAttributionForParams(active.Params, active.TurnID, active.Params.RootTurnID)
	if attribution.ClientTurnIDValue() != "caller-turn" {
		t.Fatalf("attribution client turn id = %q, want caller-turn", attribution.ClientTurnIDValue())
	}
	encoded, err := json.Marshal(attribution)
	if err != nil {
		t.Fatalf("Marshal(attribution) error = %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatalf("Unmarshal(attribution) error = %v", err)
	}
	if fields["client_turn_id"] != "caller-turn" {
		t.Fatalf("persisted attribution = %s", encoded)
	}
}

// Mirrors Rust #65369 for the explicit thread/queue/start RPC: opening a queued
// submission manually starts the same attributed turn as the FIFO wakeup.
func TestThreadQueueStartCarriesClientTurnIDLikeRust(t *testing.T) {
	threadID := session.ThreadID("thread-queue-start-client-turn")
	store := newQueuedClientTurnIDStore(t, threadID, session.QueuedSubmission{
		ID:                  "q-1",
		Input:               []any{map[string]any{"type": "text", "text": "hello"}},
		ClientUserMessageID: "client-message",
		ClientTurnID:        "caller-turn",
	})

	agent := newBlockingReviewRuntimeAgent()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ThreadExtras: NewThreadExtraService(),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
	})
	router.markResponseThreadLoaded(&ThreadResumeResponse{Thread: &Thread{ID: string(threadID)}}, "conn-1")
	queuedID := "q-1"
	response := router.Handle(requestWithParams(t, IntID(7), MethodThreadQueueStart, &ThreadQueueStartParams{ThreadID: string(threadID), QueuedSubmissionID: &queuedID}))
	if response.Error != nil {
		t.Fatalf("thread/queue/start error = %+v", response.Error)
	}
	waitForBlockingReviewRuntimeAgentRequest(t, agent)

	active := router.threads.ActiveTurn(string(threadID))
	if active == nil || active.Params == nil {
		t.Fatalf("queued turn was not started: %#v", active)
	}
	if active.Params.ClientTurnID != "caller-turn" || active.Params.ClientUserMessageID != "client-message" {
		t.Fatalf("thread/queue/start params = %#v", active.Params)
	}
}
