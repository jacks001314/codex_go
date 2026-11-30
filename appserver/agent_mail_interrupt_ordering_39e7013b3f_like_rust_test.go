package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// Mirrors Rust #64680: mail recorded while a turn is being interrupted must not
// start an automatic wake turn until the interrupted turn's terminal event is
// published. The wake is re-applied immediately after turn/completed.
func TestInterruptedTurnDefersRecordedMailWakeUntilTurnAbortedLikeRust(t *testing.T) {
	home := writeConfig(t, "[features]\nmulti_agent_v2 = true\nwake_on_agent_messages = true\n")
	cwd := t.TempDir()
	now := time.Now().UTC()
	store := session.NewStore(filepath.Join(home, "sessions"))
	root := &session.Record{
		ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			CWD: cwd, Model: "gpt-mail-test", Source: string(SessionSourceCli), AgentPath: "/root",
			RolloutTurns: []session.TurnSnapshot{{ID: "root-turn", Status: string(TurnStatusCompleted)}},
		},
	}
	if err := store.Create(root); err != nil {
		t.Fatalf("Create(root) error = %v", err)
	}
	turns := turn.NewTurnService()
	started, err := turns.Start(&turn.TurnStartParams{ThreadID: "root", Prompt: "running"})
	if err != nil {
		t.Fatalf("TurnService.Start() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turns,
		Agent:        &blockingReviewRuntimeAgent{requests: make(chan model.AgentRequest, 4)},
	})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	t.Cleanup(func() { _ = router.Close() })
	router.requireThreadStatus().UpsertThread("root", false)
	registerAbortLifecycleTurn(t, router, "root", started.Turn.ID, cwd, "")

	startedPath, releasePath := installBlockingInterruptHook(t, router, cwd)
	done := make(chan error, 1)
	go func() {
		_, err := router.interruptRuntimeTurn("root", started.Turn.ID, nil, turnAbortReasonInterrupted)
		done <- err
	}()
	waitForAbortLifecycleStart(t, startedPath, done)
	if !router.threadHasFinishingTurn("root") {
		t.Fatal("interrupted turn did not mark the thread as finishing")
	}

	mail := appendRecordedAgentMail(t, router, "root", "/root/worker", "/root", "report ready")
	if woke := router.maybeWakeRootAfterRecordedAgentMail("root", mail); woke {
		t.Fatal("recorded mail woke the root before turn/completed was published")
	}
	if active := router.threads.ActiveTurn("root"); active != nil {
		router.cancelActiveRuntimeTurn("root", active.TurnID)
		t.Fatalf("wake turn started before turn/completed: %#v", active)
	}

	if err := os.WriteFile(releasePath, []byte("release"), 0o600); err != nil {
		t.Fatalf("release interrupt hook: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("interrupt error = %v", err)
		}
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("interrupt did not finish after the hook was released")
	}
	waitForTurnCompletedStatus(t, sink, started.Turn.ID, TurnStatusInterrupted)

	deadline := time.Now().Add(asyncTestWaitTimeout)
	for time.Now().Before(deadline) {
		active := router.threads.ActiveTurn("root")
		if active == nil || active.Params == nil {
			// Rust's pending-work wake reserves the idle turn before it registers
			// the turn id and settings, so a reservation is a valid intermediate state.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		defer router.cancelActiveRuntimeTurn("root", active.TurnID)
		if !active.Params.AutomaticWake {
			t.Fatalf("post-abort wake turn params = %#v, want AutomaticWake", active.Params)
		}
		return
	}
	t.Fatal("recorded mail did not wake the root after turn/completed")
}

// An interrupted turn with no recorded agent mail must not start an automatic
// wake turn: Rust reserve_pending_work_turn refuses a wake whose recorded mail
// sequence is empty, so only the recorded-mail path may start a turn.
func TestInterruptedTurnWithoutRecordedMailStartsNoWakeLikeRust(t *testing.T) {
	home := writeConfig(t, "[features]\nmulti_agent_v2 = true\nwake_on_agent_messages = true\n")
	cwd := t.TempDir()
	now := time.Now().UTC()
	store := session.NewStore(filepath.Join(home, "sessions"))
	root := &session.Record{
		ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			CWD: cwd, Model: "gpt-mail-test", Source: string(SessionSourceCli), AgentPath: "/root",
			RolloutTurns: []session.TurnSnapshot{{ID: "root-turn", Status: string(TurnStatusCompleted)}},
		},
	}
	if err := store.Create(root); err != nil {
		t.Fatalf("Create(root) error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Agent:        &blockingReviewRuntimeAgent{requests: make(chan model.AgentRequest, 4)},
	})
	t.Cleanup(func() { _ = router.Close() })
	router.requireThreadStatus().UpsertThread("root", false)
	if woke := router.wakeRootForRecordedAgentMail("root"); woke {
		t.Fatal("the retried recorded-mail wake started a turn without any mail")
	}
	if active := router.threads.ActiveTurn("root"); active != nil {
		router.cancelActiveRuntimeTurn("root", active.TurnID)
		t.Fatalf("empty automatic wake turn started: %#v", active.Params)
	}
}

// appendRecordedAgentMail persists plaintext agent mail into the root's history
// the way thread/injectItems does before the recorded-mail wake rules run.
func appendRecordedAgentMail(t *testing.T, router *RuntimeRouter, threadID string, author string, recipient string, text string) []injectedResponseItem {
	t.Helper()
	mail, items, err := injectedSessionItemsForRequest(&ThreadInjectItemsParams{
		ThreadID: threadID,
		Items:    []json.RawMessage{recordMailBatch(t, author, recipient, text)},
	}, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("injectedSessionItemsForRequest() error = %v", err)
	}
	if _, err := router.runtimeAppendItems(session.ThreadID(threadID), items); err != nil {
		t.Fatalf("runtimeAppendItems() error = %v", err)
	}
	return mail
}

// The finish marker is runtime-only bookkeeping: completing an unrelated turn
// must not clear it, and an unknown thread reports no finishing turn.
func TestInterruptedTurnFinishMarkerScopedLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	if router.threadHasFinishingTurn("missing") {
		t.Fatal("unmarked thread reported a finishing turn")
	}
	router.beginInterruptedTurnFinish("root", "turn-1")
	router.completeInterruptedTurnFinish("root", "turn-2")
	if !router.threadHasFinishingTurn("root") {
		t.Fatal("unrelated turn completion cleared the finish marker")
	}
	router.completeInterruptedTurnFinish("root", "turn-1")
	if router.threadHasFinishingTurn("root") {
		t.Fatal("matching turn completion left the finish marker behind")
	}
}
