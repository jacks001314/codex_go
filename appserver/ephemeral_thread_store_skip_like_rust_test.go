package appserver

import (
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

// Rust #65767/#65770: starting and reading a loaded ephemeral thread never
// consults the thread store, and includeTurns is rejected before any lookup.
func TestEphemeralThreadStartAndReadSkipThreadStoreLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ephemeral ok"),
		ThreadStatus: NewThreadStatusManager(),
	})

	readsBefore := store.ReadCount()
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:       t.TempDir(),
		Prompt:    "seed",
		Ephemeral: true,
	}))
	if start.Error != nil {
		t.Fatalf("ephemeral thread/start error: %+v", start.Error)
	}
	if reads := store.ReadCount() - readsBefore; reads != 0 {
		t.Fatalf("ephemeral thread/start performed %d thread store reads", reads)
	}
	thread := start.Result.(*ThreadStartResponse).Thread
	if thread == nil || thread.ID == "" || !thread.Ephemeral {
		t.Fatalf("ephemeral start thread = %+v", thread)
	}

	readsBefore = store.ReadCount()
	read := router.Handle(requestWithParams(t, IntID(2), MethodThreadRead, ThreadReadParams{ThreadID: thread.ID}))
	if read.Error != nil {
		t.Fatalf("ephemeral thread/read error: %+v", read.Error)
	}
	if reads := store.ReadCount() - readsBefore; reads != 0 {
		t.Fatalf("ephemeral thread/read performed %d thread store reads", reads)
	}
	readThread := read.Result.(*ThreadReadResponse).Thread
	if readThread == nil || readThread.ID != thread.ID || !readThread.Ephemeral {
		t.Fatalf("ephemeral read thread = %+v", readThread)
	}
	if (readThread.Model == nil) != (thread.Model == nil) ||
		(readThread.Model != nil && *readThread.Model != *thread.Model) {
		t.Fatalf("ephemeral read model = %+v, start model = %+v", readThread.Model, thread.Model)
	}

	readsBefore = store.ReadCount()
	includeTurns := router.Handle(requestWithParams(t, IntID(3), MethodThreadRead, ThreadReadParams{
		ThreadID:     thread.ID,
		IncludeTurns: true,
	}))
	if includeTurns.Error == nil || includeTurns.Error.Code != -32600 ||
		includeTurns.Error.Message != "ephemeral threads do not support includeTurns" {
		t.Fatalf("includeTurns error = %+v", includeTurns.Error)
	}
	if reads := store.ReadCount() - readsBefore; reads != 0 {
		t.Fatalf("ephemeral includeTurns rejection performed %d thread store reads", reads)
	}

	readsBefore = store.ReadCount()
	fork := router.Handle(requestWithParams(t, IntID(4), MethodThreadFork, ThreadForkParams{
		ThreadID:  thread.ID,
		Ephemeral: true,
	}))
	if fork.Error != nil {
		t.Fatalf("ephemeral thread/fork error: %+v", fork.Error)
	}
	if reads := store.ReadCount() - readsBefore; reads != 0 {
		t.Fatalf("ephemeral thread/fork performed %d thread store reads", reads)
	}
	forked := fork.Result.(*ThreadForkResponse).Thread
	if forked == nil || forked.ID == "" || !forked.Ephemeral {
		t.Fatalf("ephemeral fork thread = %+v", forked)
	}
}

// The read counter is a real guard: a persisted thread still needs the store.
func TestPersistedThreadReadUsesThreadStoreLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := fixedTime()
	threadID := session.ThreadID("123e4567-e89b-42d3-a456-4266141740aa")
	if err := store.Create(&session.Record{
		ID:        threadID,
		SessionID: string(threadID),
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
	}); err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})

	readsBefore := store.ReadCount()
	read := router.Handle(requestWithParams(t, IntID(1), MethodThreadRead, ThreadReadParams{ThreadID: string(threadID)}))
	if read.Error != nil {
		t.Fatalf("persisted thread/read error: %+v", read.Error)
	}
	if reads := store.ReadCount() - readsBefore; reads != 2 {
		// One read proves the thread is internal, one serves the read view. The
		// lifecycle wrapper must not add a third pre-dispatch snapshot read.
		t.Fatalf("persisted thread/read performed %d thread store reads, want 2", reads)
	}
}
