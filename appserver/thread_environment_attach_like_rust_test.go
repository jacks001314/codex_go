package appserver

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

// TestThreadEnvironmentAttachAppendsAndSortsLikeRust covers Rust #66381's
// `thread/environment/attach`: the environment joins the active turn's
// selections and the thread's inherited settings, both lists stay ordered by
// environment id, a repeat attach adds nothing, and a turn that is no longer
// active is rejected with the Rust message.
func TestThreadEnvironmentAttachAppendsAndSortsLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	now := time.Now().UTC()
	record := &session.Record{ID: "thread-attach", SessionID: "thread-attach", CreatedAt: now, UpdatedAt: now, RecencyAt: now}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "/bin/sh"}, "")
	for _, id := range []string{"env-a", "env-b", "env-c"} {
		if err := manager.AddNoise(id, &failingNoiseProvider{}); err != nil {
			t.Fatalf("AddNoise(%q) error = %v", id, err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{
		Config:       config.NewConfigService(home),
		ThreadRouter: NewRouter(store),
		ThreadExtras: NewThreadExtraService(),
		Environment:  manager,
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(NewNotificationBuffer())

	workdir := t.TempDir()
	params := &turn.TurnStartParams{
		ThreadID:     "thread-attach",
		Environments: []map[string]any{{"environmentId": "env-b", "cwd": workdir}},
	}
	if err := router.registerActiveRuntimeTurn(params.ThreadID, "turn-attach", nil, now.UnixMilli(), params); err != nil {
		t.Fatalf("registerActiveRuntimeTurn() error = %v", err)
	}

	attach := func(id string) error {
		_, err := router.handleThreadEnvironmentAttach(requestWithParams(t, IntID(1), MethodThreadEnvironmentAttach, ThreadEnvironmentAttachParams{
			ThreadID:      params.ThreadID,
			TurnID:        "turn-attach",
			EnvironmentID: id,
			CWD:           workdir,
		}))
		return err
	}
	for _, id := range []string{"env-c", "env-a"} {
		if err := attach(id); err != nil {
			t.Fatalf("attach(%q) error = %v", id, err)
		}
	}
	// Appending an environment that is already attached changes nothing.
	if err := attach("env-a"); err != nil {
		t.Fatalf("repeat attach error = %v", err)
	}

	active := router.activeRuntimeTurnStateSnapshot(params.ThreadID, "turn-attach")
	if active == nil || active.Params == nil {
		t.Fatal("active turn disappeared")
	}
	assertEnvironmentIDs(t, "turn selections", active.Params.Environments, []string{"env-a", "env-b", "env-c"})

	settings := router.threadSettingsForTurn(params.ThreadID)
	if settings == nil || settings.Environments == nil {
		t.Fatal("thread settings carry no environments")
	}
	inherited := make([]string, 0, len(*settings.Environments))
	for _, selection := range *settings.Environments {
		inherited = append(inherited, selection.EnvironmentID)
	}
	// The turn keeps each list separate: the turn-only env-b selection is not
	// copied into the thread's settings, which only gained the attached ids.
	if fmt.Sprintf("%v", inherited) != fmt.Sprintf("%v", []string{"env-a", "env-c"}) {
		t.Fatalf("inherited selections = %v, want [env-a env-c]", inherited)
	}

	if _, ok := router.threads.ConsumeTurn(params.ThreadID, "turn-attach", false); !ok {
		t.Fatal("turn-attach was not active")
	}
	_, err := router.handleThreadEnvironmentAttach(requestWithParams(t, IntID(2), MethodThreadEnvironmentAttach, ThreadEnvironmentAttachParams{
		ThreadID:      params.ThreadID,
		TurnID:        "turn-attach",
		EnvironmentID: "env-b",
		CWD:           workdir,
	}))
	if err == nil || !strings.Contains(err.Error(), "environment attach turn is no longer active") {
		t.Fatalf("ended-turn attach error = %v, want the inactive-turn rejection", err)
	}
}

func assertEnvironmentIDs(t *testing.T, label string, selections []map[string]any, want []string) {
	t.Helper()
	got := make([]string, 0, len(selections))
	for _, selection := range selections {
		got = append(got, selectionEnvironmentID(selection))
	}
	if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}
