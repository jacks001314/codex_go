package appserver

import (
	"testing"
	"time"

	"codex_go/rollout"
	"codex_go/session"
)

func writeForkSourceRecord(t *testing.T, store *session.Store, record *session.Record) {
	t.Helper()
	if err := store.Create(record); err != nil {
		t.Fatalf("Create(%s) error = %v", record.ID, err)
	}
}

// Rust #64704: forking a thread whose newest turn never finished closes that turn
// in the fork's rollout with an abort event that keeps the original turn id,
// root turn id, and start time, so the child never inherits a running turn.
func TestThreadForkClosesUnfinishedTurnLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	cwd := t.TempDir()
	store := session.NewStore(t.TempDir())
	router := NewRouter(store)
	now := time.Now().UTC().Truncate(time.Second)
	startedAt := now.Add(-2 * time.Minute)
	source := &session.Record{
		ID: "fork-source", SessionID: "fork-source", CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			CWD: cwd, Model: "gpt-fork-test", Source: string(SessionSourceCli), AgentPath: "/root",
			RolloutTurns: []session.TurnSnapshot{
				{ID: "turn-1", Status: string(TurnStatusCompleted), StartedAt: int64PtrValue(startedAt.Add(-time.Minute).Unix())},
				{ID: "turn-2", RootTurnID: "turn-1", ClientTurnID: "caller-unfinished-turn", Status: string(TurnStatusInProgress), StartedAt: int64PtrValue(startedAt.Unix())},
			},
		},
		Items: []session.Item{
			{ID: "item-1", Type: "message", Role: "user", Text: "first", CreatedAt: startedAt.Add(-time.Minute)},
			{ID: "item-2", Type: "message", Role: "assistant", Text: "answer", CreatedAt: startedAt.Add(-30 * time.Second)},
			{ID: "item-3", Type: "message", Role: "user", Text: "second", CreatedAt: startedAt},
		},
	}
	writeForkSourceRecord(t, store, source)
	if err := router.createThreadRollout(source, now); err != nil {
		t.Fatalf("createThreadRollout(source) error = %v", err)
	}
	t.Cleanup(func() { _ = router.Close() })

	forked := router.Handle(requestWithParams(t, IntID(1), MethodThreadFork, ThreadForkParams{ThreadID: "fork-source"}))
	if forked.Error != nil {
		t.Fatalf("thread/fork error = %+v", forked.Error)
	}
	childID := forked.Result.(*ThreadForkResponse).Thread.ID
	child, err := router.store.Load(session.ThreadID(childID))
	if err != nil {
		t.Fatalf("Load(%s) error = %v", childID, err)
	}
	path := router.threadRolloutPath(child)
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("rollout.Load(%s) error = %v", path, err)
	}
	var event *rollout.TurnAbortedEvent
	for index := range lines {
		if decoded := rollout.TurnAbortedEventFromLine(&lines[index]); decoded != nil {
			event = decoded
		}
	}
	if event == nil {
		for _, line := range lines {
			t.Logf("line type=%s", line.Type)
		}
		t.Fatal("forked rollout has no turn_aborted record for the unfinished turn")
	}
	if event.TurnID != "turn-2" || event.RootTurnID != "turn-1" {
		t.Fatalf("aborted turn = (%q, root %q), want (turn-2, root turn-1)", event.TurnID, event.RootTurnID)
	}
	if event.StartedAt == nil || *event.StartedAt != startedAt.Unix() {
		t.Fatalf("aborted turn started_at = %v, want %d", event.StartedAt, startedAt.Unix())
	}
	if event.ClientTurnID != "caller-unfinished-turn" {
		t.Fatalf("aborted client_turn_id = %q, want caller-unfinished-turn", event.ClientTurnID)
	}
	if event.Reason != "interrupted" {
		t.Fatalf("aborted reason = %q, want interrupted", event.Reason)
	}
}

// A fork whose boundary is the start of the session keeps an empty history
// instead of a synthetic abort record (Rust #64704 covers `InitialHistory::New`).
func TestThreadForkEmptyHistoryLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	cwd := t.TempDir()
	store := session.NewStore(t.TempDir())
	router := NewRouter(store)
	now := time.Now().UTC().Truncate(time.Second)
	source := &session.Record{
		ID: "fork-empty", SessionID: "fork-empty", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: cwd, Model: "gpt-fork-test", Source: string(SessionSourceCli), AgentPath: "/root"},
	}
	writeForkSourceRecord(t, store, source)
	if err := router.createThreadRollout(source, now); err != nil {
		t.Fatalf("createThreadRollout(source) error = %v", err)
	}
	t.Cleanup(func() { _ = router.Close() })

	forked := router.Handle(requestWithParams(t, IntID(1), MethodThreadFork, ThreadForkParams{ThreadID: "fork-empty"}))
	if forked.Error != nil {
		t.Fatalf("thread/fork error = %+v", forked.Error)
	}
	childID := forked.Result.(*ThreadForkResponse).Thread.ID
	child, err := router.store.Load(session.ThreadID(childID))
	if err != nil {
		t.Fatalf("Load(%s) error = %v", childID, err)
	}
	if len(child.Items) != 0 {
		t.Fatalf("empty fork items = %d, want none", len(child.Items))
	}
	path := router.threadRolloutPath(child)
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("rollout.Load(%s) error = %v", path, err)
	}
	for _, line := range lines {
		if event := rollout.TurnAbortedEventFromLine(&line); event != nil {
			t.Fatalf("empty fork recorded a turn_aborted event: %#v", event)
		}
	}
}

func int64PtrValue(value int64) *int64 { return &value }
