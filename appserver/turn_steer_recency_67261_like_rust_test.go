package appserver

// Gate for Rust #67261: `turn/steer` emits no turn-start event, so the accepted
// input must still move the thread's recency timestamp. A rejected steer leaves
// the thread exactly where it was.

import (
	"fmt"
	"strings"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

func TestTurnSteerUpdatesThreadRecencyLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	agent := newBlockingReviewRuntimeAgent()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		SteerMailbox: turn.NewSteerMailbox(),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	defer func() {
		if err := router.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}()

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error = %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: "hi"}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error = %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	_ = waitForBlockingReviewRuntimeAgentRequest(t, agent)

	recency := func() int64 {
		t.Helper()
		record, err := store.Read(session.ThreadID(threadID), false, false)
		if err != nil {
			t.Fatalf("Read() error = %v", err)
		}
		return record.RecencyAt.UTC().UnixNano()
	}
	before := recency()

	// Rust #67261: a steer has no turn-start event, so the accepted input itself
	// has to reserve the thread's place in a recency-sorted list.
	oversized := router.Handle(requestWithParams(t, IntID(3), MethodTurnSteer, turn.TurnSteerParams{
		ThreadID:       threadID,
		ExpectedTurnID: turnID,
		Prompt:         strings.Repeat("x", turn.MaxUserInputTextChars+1),
	}))
	if oversized.Error == nil {
		t.Fatal("oversized steer was accepted")
	}
	if got := recency(); got != before {
		t.Fatalf("recency after a rejected steer = %d, want the unchanged %d", got, before)
	}

	accepted := router.Handle(requestWithParams(t, IntID(4), MethodTurnSteer, turn.TurnSteerParams{
		ThreadID:       threadID,
		ExpectedTurnID: turnID,
		Prompt:         "also this",
	}))
	if accepted.Error != nil {
		t.Fatalf("turn steer error = %+v", accepted.Error)
	}
	if got := recency(); got <= before {
		t.Fatalf("recency after an accepted steer = %d, want it to advance past %d", got, before)
	}

	// The steered prompt is stored as an ordinary item, which is what carries the
	// new recency: the steer must not have replaced the turn's saved items.
	record, err := store.Read(session.ThreadID(threadID), false, true)
	if err != nil {
		t.Fatalf("Read(items) error = %v", err)
	}
	found := false
	for _, item := range record.Items {
		if strings.Contains(fmt.Sprint(item.Data["text"]), "also this") || strings.Contains(item.Text, "also this") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("steered prompt is missing from the stored items: %#v", record.Items)
	}
}
