package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/session"
)

func newImplicitTrustRouter(t *testing.T) (*RuntimeRouter, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-user\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		ThreadStatus: NewThreadStatusManager(),
	})
	return router, home
}

// Mirrors Rust #69726: a client that sets disableImplicitProjectTrust can
// prepare a thread while the user types without granting project trust before
// the prompt is submitted.
func TestRuntimeRouterThreadStartRejectsImplicitProjectTrustLikeRust(t *testing.T) {
	router, home := newImplicitTrustRouter(t)
	before, err := os.ReadFile(config.ConfigPath(home))
	if err != nil {
		t.Fatalf("ReadFile config returned error: %v", err)
	}
	root := t.TempDir()
	cwd := filepath.Join(root, "chat")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatalf("MkdirAll cwd returned error: %v", err)
	}

	// An unmarked chat folder needs no trust decision, so the guarded start is
	// accepted and leaves the configuration untouched.
	guarded := ThreadStartParams{
		CWD:                         cwd,
		Sandbox:                     "danger-full-access",
		DisableImplicitProjectTrust: true,
	}
	first := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, guarded))
	if first.Error != nil {
		t.Fatalf("projectless guarded start error: %+v", first.Error)
	}
	if body, err := os.ReadFile(config.ConfigPath(home)); err != nil || string(body) != string(before) {
		t.Fatalf("projectless guarded start wrote config: %s (err=%v)", string(body), err)
	}

	// Discovering an enclosing project turns the same start into an implicit
	// trust grant, which the flag rejects before anything is persisted.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll .git returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatalf("WriteFile HEAD returned error: %v", err)
	}
	// Both a plain start and one recording the clear source reject the same
	// implicit trust grant without touching the configuration.
	for index, source := range []*string{nil, stringPtr("clear")} {
		params := guarded
		params.SessionStartSource = source
		rejected := router.Handle(requestWithParams(t, IntID(int64(2+index)), MethodThreadStart, params))
		if rejected.Error == nil || rejected.Error.Code != -32600 || rejected.Error.Message != "thread start would implicitly trust the project" {
			t.Fatalf("guarded start (source=%v) response = %+v, want the implicit-trust rejection", stringPtrValue(source), rejected)
		}
		if body, err := os.ReadFile(config.ConfigPath(home)); err != nil || string(body) != string(before) {
			t.Fatalf("rejected guarded start (source=%v) wrote config: %s (err=%v)", stringPtrValue(source), string(body), err)
		}
	}

	// A read-only workspace never grants implicit trust, so the flag is a no-op.
	readOnly := guarded
	readOnly.Sandbox = "read-only"
	if response := router.Handle(requestWithParams(t, IntID(4), MethodThreadStart, readOnly)); response.Error != nil {
		t.Fatalf("read-only guarded start error: %+v", response.Error)
	}
	if body, err := os.ReadFile(config.ConfigPath(home)); err != nil || string(body) != string(before) {
		t.Fatalf("read-only guarded start wrote config: %s (err=%v)", string(body), err)
	}

	// Without the flag the usual trust behavior runs and persists the project.
	unguarded := guarded
	unguarded.DisableImplicitProjectTrust = false
	trusted := router.Handle(requestWithParams(t, IntID(5), MethodThreadStart, unguarded))
	if trusted.Error != nil {
		t.Fatalf("unguarded start error: %+v", trusted.Error)
	}
	trustedBody, err := os.ReadFile(config.ConfigPath(home))
	if err != nil {
		t.Fatalf("ReadFile config returned error: %v", err)
	}
	if !strings.Contains(string(trustedBody), "trust_level = \"trusted\"") {
		t.Fatalf("unguarded start config = %s, want a trusted project entry", string(trustedBody))
	}

	// An already-trusted project has a recorded trust level, so the guarded
	// start is accepted again and leaves the configuration alone.
	accepted := router.Handle(requestWithParams(t, IntID(6), MethodThreadStart, guarded))
	if accepted.Error != nil {
		t.Fatalf("guarded start on a trusted project error: %+v", accepted.Error)
	}
	if body, err := os.ReadFile(config.ConfigPath(home)); err != nil || string(body) != string(trustedBody) {
		t.Fatalf("guarded start on a trusted project rewrote config: %s (err=%v)", string(body), err)
	}
}

// Mirrors Rust #69726: the flag is experimental, so a connection that did not
// enable experimentalApi is rejected before any trust decision runs.
func TestRuntimeRouterDisableImplicitProjectTrustRequiresExperimentalAPILikeRust(t *testing.T) {
	router, _ := newImplicitTrustRouter(t)
	initialize := requestWithParams(t, IntID(1), MethodInitialize, InitializeParams{
		ClientInfo:   ClientInfo{Name: "codex-test", Version: "0.1.0"},
		Capabilities: &InitializeCapabilities{ExperimentalAPI: false},
	})
	initialize.ConnectionID = "conn-no-experimental"
	if response := router.Handle(initialize); response.Error != nil {
		t.Fatalf("initialize error: %+v", response.Error)
	}
	request := requestWithParams(t, IntID(2), MethodThreadStart, map[string]any{
		"cwd":                         t.TempDir(),
		"disableImplicitProjectTrust": true,
	})
	request.ConnectionID = "conn-no-experimental"
	response := router.Handle(request)
	want := "thread/start.disableImplicitProjectTrust requires experimentalApi capability"
	if response.Error == nil || response.Error.Code != -32600 || response.Error.Message != want {
		t.Fatalf("thread/start response = %+v, want %q", response, want)
	}
}

// Mirrors Rust #69726's thread_start_disables_implicit_project_trust_only_when_requested:
// an omitted or false flag leaves the wire shape and the experimental gate untouched.
func TestThreadStartDisableImplicitProjectTrustWireShapeLikeRust(t *testing.T) {
	for _, input := range []string{`{}`, `{"disableImplicitProjectTrust":false}`} {
		var params ThreadStartParams
		if err := json.Unmarshal([]byte(input), &params); err != nil {
			t.Fatalf("Unmarshal(%s) error = %v", input, err)
		}
		if params.DisableImplicitProjectTrust {
			t.Fatalf("Unmarshal(%s) disabled trust unexpectedly", input)
		}
		encoded, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if strings.Contains(string(encoded), "disableImplicitProjectTrust") {
			t.Fatalf("Marshal(%s) = %s, want the flag omitted", input, string(encoded))
		}
		reason := experimentalAPIFieldReasonForRequest(&Request{
			Method: MethodThreadStart,
			Params: json.RawMessage(input),
		})
		if reason != "" {
			t.Fatalf("experimental reason for %s = %q, want none", input, reason)
		}
	}

	var params ThreadStartParams
	if err := json.Unmarshal([]byte(`{"disableImplicitProjectTrust":true,"sessionStartSource":"clear"}`), &params); err != nil {
		t.Fatalf("Unmarshal(guarded) error = %v", err)
	}
	if !params.DisableImplicitProjectTrust || stringPtrValue(params.SessionStartSource) != "clear" {
		t.Fatalf("guarded params = %+v, want the flag and clear source", params)
	}
	reason := experimentalAPIFieldReasonForRequest(&Request{
		Method: MethodThreadStart,
		Params: json.RawMessage(`{"disableImplicitProjectTrust":true,"sessionStartSource":"clear"}`),
	})
	if reason != "thread/start.disableImplicitProjectTrust" {
		t.Fatalf("guarded experimental reason = %q, want the disableImplicitProjectTrust gate", reason)
	}
}
