package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

// Mirrors Rust #65609: `allow_local = false` refuses to initialize a session on
// this device, even when the session would use a remote executor.
const localSessionNotAllowedMessage = "Local sessions are not allowed on this device."

func writeLocalSessionRequirements(t *testing.T, home, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(contents), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
}

func newLocalSessionRouter(t *testing.T, home string, store *session.Store) *RuntimeRouter {
	t.Helper()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
	})
	t.Cleanup(func() { _ = router.Close() })
	return router
}

func assertLocalSessionNotAllowed(t *testing.T, label string, response *Response) {
	t.Helper()
	if response.Error == nil {
		t.Fatalf("%s error = nil, want %q", label, localSessionNotAllowedMessage)
	}
	if response.Error.Code != JSONRPCInvalidRequestErrorCode || response.Error.Message != localSessionNotAllowedMessage {
		t.Fatalf("%s error = %+v, want code %d message %q", label, response.Error, JSONRPCInvalidRequestErrorCode, localSessionNotAllowedMessage)
	}
}

func TestAllowLocalFalseRejectsSessionInitializationLikeRust(t *testing.T) {
	home := t.TempDir()
	writeLocalSessionRequirements(t, home, "allow_local = false\n")
	router := newLocalSessionRouter(t, home, session.NewStore(filepath.Join(home, "sessions")))

	assertLocalSessionNotAllowed(t, "thread/start", router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()})))
}

func TestAllowLocalRequirementIsReportedLikeRust(t *testing.T) {
	cases := []struct {
		name         string
		requirements string
		want         bool
	}{
		{name: "omitted defaults to allowed", requirements: "allowed_login_methods = [\"chatgpt\", \"api\"]\n", want: true},
		{name: "explicit true", requirements: "allow_local = true\n", want: true},
		{name: "explicit false", requirements: "allow_local = false\n", want: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			writeLocalSessionRequirements(t, home, testCase.requirements)
			router := newLocalSessionRouter(t, home, session.NewStore(filepath.Join(home, "sessions")))
			response := router.Handle(requestWithParams(t, IntID(1), MethodConfigRequirementsRead, map[string]any{}))
			if response.Error != nil {
				t.Fatalf("configRequirements/read error = %+v", response.Error)
			}
			read, ok := response.Result.(*config.ConfigRequirementsReadResponse)
			if !ok || read == nil || read.Requirements == nil {
				t.Fatalf("configRequirements/read result = %#v", response.Result)
			}
			encoded, err := json.Marshal(read.Requirements)
			if err != nil {
				t.Fatalf("marshal requirements: %v", err)
			}
			var wire map[string]any
			if err := json.Unmarshal(encoded, &wire); err != nil {
				t.Fatalf("unmarshal requirements: %v", err)
			}
			got, present := wire["allowLocal"]
			if !present || got != testCase.want {
				t.Fatalf("wire allowLocal = %#v (present %v), want %v", got, present, testCase.want)
			}
			if got := read.Requirements.LocalAllowed(); got != testCase.want {
				t.Fatalf("LocalAllowed() = %v, want %v", got, testCase.want)
			}
		})
	}
}

// Rust #65609: the startup check blocks `thread/start`, `thread/fork` and a cold
// `thread/resume`, but it neither revokes an already loaded session nor hides
// saved history.
func TestAllowLocalFalseKeepsLoadedThreadsAndHistoryLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	createRecord(t, store, "thread-local", fixedTime())
	record, err := store.Read("thread-local", true, true)
	if err != nil {
		t.Fatalf("read created record: %v", err)
	}
	if err := NewRouter(store).createThreadRollout(record, fixedTime()); err != nil {
		t.Fatalf("create rollout: %v", err)
	}

	live := newLocalSessionRouter(t, home, store)
	liveResume := live.Handle(requestWithParams(t, IntID(1), MethodThreadResume, ThreadResumeParams{ThreadID: "thread-local", ExcludeTurns: true}))
	if liveResume.Error != nil {
		t.Fatalf("allowed local resume error = %+v", liveResume.Error)
	}

	writeLocalSessionRequirements(t, home, "allow_local = false\n")
	if err := live.services.Config.ReloadRequirementsFromHome(); err != nil {
		t.Fatalf("reload requirements: %v", err)
	}
	stillLive := live.Handle(requestWithParams(t, IntID(2), MethodThreadResume, ThreadResumeParams{ThreadID: "thread-local", ExcludeTurns: true}))
	if stillLive.Error != nil {
		t.Fatalf("loaded thread resume error = %+v, want the loaded session kept", stillLive.Error)
	}

	stored := newLocalSessionRouter(t, home, store)
	read := stored.Handle(requestWithParams(t, IntID(3), MethodThreadRead, ThreadReadParams{ThreadID: "thread-local", IncludeTurns: true}))
	if read.Error != nil {
		t.Fatalf("thread/read error = %+v, want saved history readable", read.Error)
	}
	if read.Result.(*ThreadReadResponse).Thread == nil {
		t.Fatalf("thread/read result = %#v", read.Result)
	}
	coldResume := stored.Handle(requestWithParams(t, IntID(4), MethodThreadResume, ThreadResumeParams{ThreadID: "thread-local", ExcludeTurns: true}))
	if coldResume.Error == nil {
		t.Fatalf("cold resume error = nil, want %q", localSessionNotAllowedMessage)
	}
	assertLocalSessionNotAllowed(t, "thread/fork", stored.Handle(requestWithParams(t, IntID(5), MethodThreadFork, ThreadForkParams{ThreadID: "thread-local"})))
	assertLocalSessionNotAllowed(t, "thread/start", stored.Handle(requestWithParams(t, IntID(6), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()})))
}
