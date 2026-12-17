package appserver

import (
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

func createEnvironmentBindingThread(t *testing.T, store *session.Store, id string, parent string) *session.Record {
	t.Helper()
	now := time.Now().UTC()
	record := &session.Record{
		ID:             session.ThreadID(id),
		SessionID:      id,
		ParentThreadID: session.ThreadID(parent),
		CreatedAt:      now,
		UpdatedAt:      now,
		RecencyAt:      now,
		Metadata:       session.Metadata{CWD: "/remote"},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create(%s) error = %v", id, err)
	}
	return record
}

func pendingEnvironmentSelection() map[string]any {
	return map[string]any{
		"environmentId": "remote",
		"cwd":           "/remote",
		"config":        environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigPending}),
	}
}

func storedEnvironmentBinding(t *testing.T, router *RuntimeRouter, threadID string) string {
	t.Helper()
	selections := router.threadEnvironmentSelections(threadID)
	if len(selections) != 1 {
		t.Fatalf("%s selections = %#v", threadID, selections)
	}
	binding := environmentSelectionBinding(selections[0])
	if binding == "" {
		t.Fatalf("%s selection has no binding: %#v", threadID, selections[0])
	}
	return binding
}

func TestEnvironmentSelectionReselectionGetsFreshBindingLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	createEnvironmentBindingThread(t, store, "thread-binding", "")
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(t.TempDir()), ThreadRouter: NewRouter(store)})

	params := &turn.TurnStartParams{ThreadID: "thread-binding", Environments: []map[string]any{pendingEnvironmentSelection()}}
	if err := router.persistTurnEnvironmentSelections(params); err != nil {
		t.Fatalf("persistTurnEnvironmentSelections() error = %v", err)
	}
	first := storedEnvironmentBinding(t, router, "thread-binding")
	if got := environmentSelectionBinding(params.Environments[0]); got != first {
		t.Fatalf("turn params binding = %q, want %q", got, first)
	}

	// An explicit settings list reselects the same workspace and starts a new
	// binding generation.
	reselected := []map[string]any{pendingEnvironmentSelection()}
	if err := router.persistThreadSettingsUpdate(&SettingsUpdateParams{ThreadID: "thread-binding", Environments: &reselected}, nil); err != nil {
		t.Fatalf("persistThreadSettingsUpdate() error = %v", err)
	}
	second := storedEnvironmentBinding(t, router, "thread-binding")
	if second == first {
		t.Fatalf("reselection kept binding %q, want a fresh generation", first)
	}

	// The next turn adopts the reselected binding even though its values match
	// the earlier turn exactly.
	next := &turn.TurnStartParams{ThreadID: "thread-binding", Environments: []map[string]any{pendingEnvironmentSelection()}}
	if err := router.persistTurnEnvironmentSelections(next); err != nil {
		t.Fatalf("persistTurnEnvironmentSelections(next) error = %v", err)
	}
	if got := environmentSelectionBinding(next.Environments[0]); got != second {
		t.Fatalf("next turn binding = %q, want %q", got, second)
	}
	if got := storedEnvironmentBinding(t, router, "thread-binding"); got != second {
		t.Fatalf("stored binding after next turn = %q, want %q", got, second)
	}
}

func TestInheritedEnvironmentResultIgnoresEarlierBindingLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	graph := agent.NewMemoryStore()
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "sh"}, "")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Environment:  manager,
		SpawnGraph:   graph,
		Config:       config.NewConfigService(t.TempDir()),
	})
	router.SetNotificationSink(NewNotificationBuffer())

	createEnvironmentBindingThread(t, store, "root", "")
	createEnvironmentBindingThread(t, store, "stale-child", "root")
	createEnvironmentBindingThread(t, store, "fresh-child", "root")
	for _, child := range []string{"stale-child", "fresh-child"} {
		if err := graph.UpsertThreadSpawnEdge("root", child, agent.ThreadSpawnEdgeOpen); err != nil {
			t.Fatal(err)
		}
	}

	// The owner's first pending selection is inherited by both children.
	start := &turn.TurnStartParams{ThreadID: "root", Environments: []map[string]any{pendingEnvironmentSelection()}}
	if err := router.persistTurnEnvironmentSelections(start); err != nil {
		t.Fatalf("root pending persist error = %v", err)
	}
	originalBinding := storedEnvironmentBinding(t, router, "root")
	for _, child := range []string{"stale-child", "fresh-child"} {
		if err := router.persistThreadEnvironmentSelections(child, environmentSelectionsFromAny(router.threadEnvironmentSelections("root"))); err != nil {
			t.Fatalf("%s inherit error = %v", child, err)
		}
	}

	// A settings reselection gives the owner a new binding while the children
	// keep following the binding they inherited.
	reselected := []map[string]any{pendingEnvironmentSelection()}
	if err := router.persistThreadSettingsUpdate(&SettingsUpdateParams{ThreadID: "root", Environments: &reselected}, nil); err != nil {
		t.Fatalf("root reselection error = %v", err)
	}
	replacementBinding := storedEnvironmentBinding(t, router, "root")
	if replacementBinding == originalBinding {
		t.Fatal("root reselection did not start a new binding")
	}
	// A child created after the reselection follows the replacement binding.
	if err := router.persistThreadEnvironmentSelections("fresh-child", environmentSelectionsFromAny(router.threadEnvironmentSelections("root"))); err != nil {
		t.Fatalf("fresh-child reattach error = %v", err)
	}

	// The owner resolves its selection. Only the child on that binding accepts
	// the result.
	ready := []map[string]any{{
		"environmentId": "remote",
		"cwd":           "/remote",
		"config":        environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigReady, Config: &EnvironmentConfig{AllowLoginShell: true}}),
	}}
	if err := router.persistTurnEnvironmentSelections(&turn.TurnStartParams{ThreadID: "root", Environments: ready}); err != nil {
		t.Fatalf("root ready persist error = %v", err)
	}

	states := map[string]EnvironmentConfigState{}
	for _, child := range []string{"stale-child", "fresh-child"} {
		selections := router.threadEnvironmentSelections(child)
		if len(selections) != 1 {
			t.Fatalf("%s selections = %#v", child, selections)
		}
		state, err := environmentConfigStateFromAnyMap(selections[0])
		if err != nil {
			t.Fatalf("%s state error = %v", child, err)
		}
		states[child] = state
	}
	if states["stale-child"].Kind != EnvironmentConfigPending {
		t.Fatalf("stale child state = %#v, want the earlier binding to stay pending", states["stale-child"])
	}
	if states["fresh-child"].Kind != EnvironmentConfigReady || states["fresh-child"].Config == nil || !states["fresh-child"].Config.AllowLoginShell {
		t.Fatalf("fresh child state = %#v, want the owner's ready result", states["fresh-child"])
	}
}
