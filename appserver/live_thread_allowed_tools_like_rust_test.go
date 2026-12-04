package appserver

import (
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

// Rust #65493 exposes the startup tool allowlist on `CodexThread` so a host
// starting a child thread can carry the parent's policy forward:
// `None` leaves tool selection unrestricted, an empty slice allows no tools.
func TestLiveThreadStartupAllowedToolsLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	t.Cleanup(func() { _ = router.Close() })

	startThread := func(id int64, allowed *[]string) string {
		t.Helper()
		response := router.Handle(requestWithParams(t, IntID(id), MethodThreadStart, ThreadStartParams{
			CWD:          t.TempDir(),
			AllowedTools: allowed,
		}))
		if response.Error != nil {
			t.Fatalf("thread start error: %+v", response.Error)
		}
		return response.Result.(*ThreadStartResponse).Thread.ID
	}

	allowed := []string{"exec_command", "exec_command", "wait"}
	threadID := startThread(1, &allowed)
	got := router.threadAllowedToolsForThread(threadID)
	if got == nil {
		t.Fatal("a thread started with an allowlist must expose it")
	}
	if len(*got) != 2 || (*got)[0] != "exec_command" || (*got)[1] != "wait" {
		t.Fatalf("startup allowlist = %#v, want [exec_command wait]", *got)
	}

	empty := []string{}
	emptyThreadID := startThread(2, &empty)
	emptyAllowed := router.threadAllowedToolsForThread(emptyThreadID)
	if emptyAllowed == nil || len(*emptyAllowed) != 0 {
		t.Fatalf("empty startup allowlist = %#v, want an empty restriction", emptyAllowed)
	}

	unrestrictedThreadID := startThread(3, nil)
	if got := router.threadAllowedToolsForThread(unrestrictedThreadID); got != nil {
		t.Fatalf("unrestricted startup allowlist = %#v, want nil", got)
	}
}
