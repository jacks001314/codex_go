package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/modelfacingid"
	"codex_go/session"
	"codex_go/state"
)

// TestThreadForkCopiesSessionModelIDsLikeRust pins Rust #65438: an independent
// fork inherits every existing alias so references from copied history keep
// resolving, then diverges under its own session ID.
func TestThreadForkCopiesSessionModelIDsLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	modelIDs := state.NewMemorySessionModelIDStore()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ModelIDs:     modelIDs,
		ThreadStatus: NewThreadStatusManager(),
	})
	t.Cleanup(func() { _ = router.Close() })
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if start.Error != nil {
		t.Fatalf("thread/start error = %+v", start.Error)
	}
	sourceID := start.Result.(*ThreadStartResponse).Thread.ID
	if _, err := router.services.ThreadRouter.appendThreadItems(session.ThreadID(sourceID), []session.Item{{
		ID: "history-marker", Type: "message", Role: "user", Text: "initial history", CreatedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("appendThreadItems() error = %v", err)
	}
	source, err := store.Load(session.ThreadID(sourceID))
	if err != nil {
		t.Fatalf("Load(source) error = %v", err)
	}
	localKey, err := modelfacingid.NewModelIDKey(modelfacingid.RegisteredEnvironmentID("local"))
	if err != nil {
		t.Fatal(err)
	}
	sourceAlias, err := modelIDs.GetOrAssign(context.Background(), source.SessionID, localKey)
	if err != nil {
		t.Fatalf("GetOrAssign(source) error = %v", err)
	}

	fork := router.Handle(requestWithParams(t, IntID(2), MethodThreadFork, ThreadForkParams{ThreadID: sourceID}))
	if fork.Error != nil {
		t.Fatalf("thread/fork error = %+v", fork.Error)
	}
	forkID := fork.Result.(*ThreadForkResponse).Thread.ID
	forkRecord, err := store.Load(session.ThreadID(forkID))
	if err != nil {
		t.Fatalf("Load(fork) error = %v", err)
	}
	if forkRecord.SessionID == source.SessionID {
		t.Fatalf("fork session ID = %q, want an independent session", forkRecord.SessionID)
	}
	forkAlias, err := modelIDs.GetOrAssign(context.Background(), forkRecord.SessionID, localKey)
	if err != nil {
		t.Fatalf("GetOrAssign(fork) error = %v", err)
	}
	if forkAlias != sourceAlias {
		t.Fatalf("fork alias = %v, want inherited %v", forkAlias, sourceAlias)
	}
	remoteKey, err := modelfacingid.NewModelIDKey(modelfacingid.RegisteredEnvironmentID("remote"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modelIDs.GetOrAssign(context.Background(), forkRecord.SessionID, remoteKey); err != nil {
		t.Fatalf("GetOrAssign(fork remote) error = %v", err)
	}
	if assigned, err := modelIDs.Lookup(context.Background(), source.SessionID, remoteKey); err != nil || assigned != nil {
		t.Fatalf("source inherited the fork's new alias: %v, err = %v", assigned, err)
	}
}

// TestWorkerSharesParentModelIDMappingLikeRust pins Rust #65438: a worker whose
// rollout has its own lifetime still resolves aliases through the parent
// session's mapping.
func TestWorkerSharesParentModelIDMappingLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	now := time.Now().UTC()
	parent := &session.Record{
		ID:        "thread-parent",
		SessionID: "session-root",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: home},
	}
	child := &session.Record{
		ID:             "thread-child",
		SessionID:      "thread-child",
		ParentThreadID: "thread-parent",
		CreatedAt:      now,
		UpdatedAt:      now,
		RecencyAt:      now,
		Metadata:       session.Metadata{CWD: home},
	}
	for _, record := range []*session.Record{parent, child} {
		if err := store.Create(record); err != nil {
			t.Fatalf("Create(%s) error = %v", record.ID, err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	if got := router.modelIDMappingSessionID(child); got != "session-root" {
		t.Fatalf("child mapping session = %q, want the parent session", got)
	}
	if got := router.modelIDMappingSessionID(parent); got != "session-root" {
		t.Fatalf("root mapping session = %q, want its own session", got)
	}
}
