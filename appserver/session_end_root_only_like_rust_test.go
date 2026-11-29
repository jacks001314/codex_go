package appserver

import (
	"testing"
	"time"

	"codex_go/session"
)

func TestSessionEndRunsForRootThreadOnlyLikeRust(t *testing.T) {
	cwd := t.TempDir()
	hooks := NewHookRegistry()
	if err := hooks.Add(cwd, hookRunnerMetadata("session-end-root", HookEventSessionEnd, "", 0)); err != nil {
		t.Fatal(err)
	}
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{Hooks: hooks, HookRunner: NewHookRunner()})
	router.SetNotificationSink(sink)
	now := time.Now().UTC()
	records := []*session.Record{
		{ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: cwd, Source: "cli"}},
		// Rust #64000's dangerous shape deliberately has neither a parent id nor
		// a subagent session source to catch it: a hosted child inherits the root
		// session id while keeping its own thread id and a custom host source.
		// The session/thread identity guard must therefore exclude it by itself.
		{ID: "hosted-child", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: cwd, ThreadSource: "subagent", Source: "host"}},
		{ID: "spawned-child", SessionID: "spawned-child", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: cwd, Source: "subagent_thread_spawn"}},
	}
	for _, record := range records {
		router.runSessionEndHookOnce(record, "other")
	}
	started := 0
	completed := 0
	for _, notification := range sink.List() {
		switch notification.Method {
		case NotificationHookStarted:
			started++
		case NotificationHookCompleted:
			completed++
		}
	}
	if started != 1 || completed != 1 {
		t.Fatalf("SessionEnd notifications started=%d completed=%d, want one root run", started, completed)
	}
}

func TestRuntimeRouterCloseSkipsInheritedSessionHostedChildLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	cwd := t.TempDir()
	now := time.Now().UTC()
	records := []*session.Record{
		{ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: cwd, Source: "cli"}},
		{ID: "hosted-child", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: cwd, ThreadSource: "subagent", Source: "host"}},
	}
	for _, record := range records {
		if err := store.Create(record); err != nil {
			t.Fatalf("Create(%s) error = %v", record.ID, err)
		}
	}
	hooks := NewHookRegistry()
	if err := hooks.Add(cwd, hookRunnerMetadata("session-end-close", HookEventSessionEnd, "", 0)); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Hooks:        hooks,
		HookRunner:   NewHookRunner(),
	})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	for _, record := range records {
		if err := router.threads.RetainLiveThread(store, record); err != nil {
			t.Fatalf("RetainLiveThread(%s) error = %v", record.ID, err)
		}
		router.requireThreadStatus().UpsertThread(string(record.ID), false)
	}

	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	var startedThreads []string
	var completedThreads []string
	for _, notification := range sink.List() {
		switch payload := notification.Params.(type) {
		case *HookRunStartedNotification:
			startedThreads = append(startedThreads, payload.ThreadID)
		case *HookRunCompletedNotification:
			completedThreads = append(completedThreads, payload.ThreadID)
		}
	}
	if len(startedThreads) != 1 || startedThreads[0] != "root" {
		t.Fatalf("SessionEnd started threads = %#v, want [root]", startedThreads)
	}
	if len(completedThreads) != 1 || completedThreads[0] != "root" {
		t.Fatalf("SessionEnd completed threads = %#v, want [root]", completedThreads)
	}
}
