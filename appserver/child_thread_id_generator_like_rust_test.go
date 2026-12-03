package appserver

import (
	"testing"
	"time"

	"codex_go/session"
	"codex_go/turn"
)

func childThreadIDGeneratorRouter(t *testing.T, generator func(string) string) (*RuntimeRouter, *session.Store) {
	t.Helper()
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:           NewRouter(store),
		ThreadExtras:           NewThreadExtraService(),
		Turns:                  turn.NewTurnService(),
		ThreadStatus:           NewThreadStatusManager(),
		ChildThreadIDGenerator: generator,
	})
	return router, store
}

// Mirrors Rust #65359: a parent-aware generator allocates the local child's ID
// from its parent, and the regular generator runs when there is no parent, no
// generator, or no result.
func TestChildThreadIDGeneratorLikeRust(t *testing.T) {
	var sawParent string
	router, _ := childThreadIDGeneratorRouter(t, func(parentID string) string {
		sawParent = parentID
		return "child-of-" + parentID
	})
	if got := string(router.generatedChildThreadID("parent-thread")); got != "child-of-parent-thread" {
		t.Fatalf("generated child id = %q", got)
	}
	if sawParent != "parent-thread" {
		t.Fatalf("generator parent = %q, want parent-thread", sawParent)
	}

	withoutParent := string(router.generatedChildThreadID("   "))
	if withoutParent == "" || withoutParent == "child-of-" {
		t.Fatalf("child id without a parent = %q, want the regular generator", withoutParent)
	}

	blankRouter, _ := childThreadIDGeneratorRouter(t, func(string) string { return "  " })
	if got := string(blankRouter.generatedChildThreadID("parent-thread")); got == "" {
		t.Fatal("blank generator result did not fall back to the regular generator")
	}

	nilRouter, _ := childThreadIDGeneratorRouter(t, nil)
	if got := string(nilRouter.generatedChildThreadID("parent-thread")); got == "" {
		t.Fatal("absent generator did not fall back to the regular generator")
	}
}

// Mirrors Rust #65359: a generator that returns a thread ID which is already
// running must be rejected so the existing thread and spawn graph survive.
func TestChildThreadIDGeneratorCollisionIsDetectedLikeRust(t *testing.T) {
	router, store := childThreadIDGeneratorRouter(t, func(parentID string) string { return parentID })
	now := time.Now().UTC()
	parent := session.ThreadID("child-id-collision-parent")
	if err := store.Create(&session.Record{ID: parent, SessionID: string(parent), CreatedAt: now, UpdatedAt: now, RecencyAt: now}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	record, err := store.Read(parent, true, false)
	if err != nil || record == nil {
		t.Fatalf("Read() error = %v", err)
	}
	if err := router.threads.RetainLiveThread(store, record); err != nil {
		t.Fatalf("RetainLiveThread() error = %v", err)
	}

	collided := router.generatedChildThreadID(string(parent))
	if string(collided) != string(parent) {
		t.Fatalf("generated child id = %q, want the parent id", collided)
	}
	if !router.runtimeThreadIsLive(collided) {
		t.Fatal("live collision was not detected")
	}
	if router.runtimeThreadIsLive(session.ThreadID("child-id-collision-other")) {
		t.Fatal("unrelated thread reported as live")
	}
}
