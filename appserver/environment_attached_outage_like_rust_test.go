package appserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/tool"
)

// attachedOutageExecServer serves one healthy exec-server handshake per
// connection while `healthy` is set, and rejects the dial while it is clear.
func attachedOutageExecServer(t *testing.T, healthy *atomic.Bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "exec-server unavailable", http.StatusInternalServerError)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
		if err != nil {
			t.Errorf("websocket accept error = %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := expectExecServerRequestForTest(ctx, conn, "initialize", func(request map[string]any) error {
			return writeExecServerResponseForTest(ctx, conn, request["id"], map[string]any{"sessionId": "attached-outage-session"})
		}); err != nil {
			t.Errorf("initialize error = %v", err)
			return
		}
		if err := expectExecServerRequestForTest(ctx, conn, "initialized", nil); err != nil {
			t.Errorf("initialized error = %v", err)
			return
		}
		if err := expectExecServerRequestForTest(ctx, conn, "environment/status", func(request map[string]any) error {
			return writeExecServerResponseForTest(ctx, conn, request["id"], map[string]any{"status": "ready"})
		}); err != nil {
			t.Errorf("environment/status error = %v", err)
		}
	}))
}

// TestAttachedEnvironmentOutageReachesTheModelLikeRust mirrors Rust #65679: an
// attached environment keeps its selection, both the environment context and
// wait_for_environment report `offline` while its exec-server is unreachable,
// and both return to `ready` once the connection recovers. The app-server
// `environment/status` surface keeps Rust's four kinds, so it still answers
// `disconnected`.
func TestAttachedEnvironmentOutageReachesTheModelLikeRust(t *testing.T) {
	healthy := &atomic.Bool{}
	healthy.Store(true)
	server := attachedOutageExecServer(t, healthy)
	t.Cleanup(server.Close)

	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh"}, t.TempDir())
	if _, err := manager.Add(&EnvironmentAddParams{
		EnvironmentID: "remote",
		ExecServerURL: "ws" + strings.TrimPrefix(server.URL, "http"),
	}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	waiter := appServerEnvironmentWaiter{manager: manager}
	statusParams := &EnvironmentStatusParams{EnvironmentID: "remote"}

	if _, attached := manager.AttachedStatus("remote"); attached {
		t.Fatal("an environment that never connected must not report an attached status")
	}
	if status, _, err := waiter.Status(context.Background(), "remote"); err != nil || status != tool.EnvironmentStatusReady {
		t.Fatalf("initial waiter status = %v, %v", status, err)
	}
	if attached, ok := manager.AttachedStatus("remote"); !ok || attached != EnvironmentAttachedReady {
		t.Fatalf("attached status = %v, %v, want ready", attached, ok)
	}

	healthy.Store(false)
	status, err := manager.StatusContext(context.Background(), statusParams)
	if err != nil {
		t.Fatalf("StatusContext() error = %v", err)
	}
	if status.Status != EnvironmentStatusDisconnected || status.Error == nil {
		t.Fatalf("environment/status = %#v, want Rust's disconnected kind", status)
	}
	if attached, ok := manager.AttachedStatus("remote"); !ok || attached != EnvironmentAttachedOffline {
		t.Fatalf("attached status after the outage = %v, %v, want offline", attached, ok)
	}
	if status, _, err := waiter.Status(context.Background(), "remote"); err != nil || status != tool.EnvironmentStatusOffline {
		t.Fatalf("waiter status during the outage = %v, %v, want offline", status, err)
	}
	if worldState, ok := (&RuntimeRouter{services: RuntimeServices{Environment: manager}}).attachedEnvironmentWorldStateStatus("remote"); !ok || worldState != environmentStatusOffline {
		t.Fatalf("world-state status = %q, %v, want offline", worldState, ok)
	}

	healthy.Store(true)
	if status, _, err := waiter.Status(context.Background(), "remote"); err != nil || status != tool.EnvironmentStatusReady {
		t.Fatalf("waiter status after recovery = %v, %v, want ready", status, err)
	}
	if attached, ok := manager.AttachedStatus("remote"); !ok || attached != EnvironmentAttachedReady {
		t.Fatalf("attached status after recovery = %v, %v, want ready", attached, ok)
	}
	if worldState, ok := (&RuntimeRouter{services: RuntimeServices{Environment: manager}}).attachedEnvironmentWorldStateStatus("remote"); !ok || worldState != environmentStatusAvailable {
		t.Fatalf("world-state status after recovery = %q, %v, want available", worldState, ok)
	}
}

// TestEnvironmentContextRendersEveryNonAvailableStatusLikeRust covers Rust
// #65679's render change: starting, failed, reconnecting, and offline all emit
// the status tag, while an available environment omits it.
func TestEnvironmentContextRendersEveryNonAvailableStatusLikeRust(t *testing.T) {
	cases := []struct {
		status string
		want   string
	}{
		{status: environmentStatusAvailable},
		{status: environmentStatusStarting, want: "<status>starting</status>"},
		{status: environmentStatusFailed, want: "<status>failed</status>"},
		{status: environmentStatusReconnecting, want: "<status>reconnecting</status>"},
		{status: environmentStatusOffline, want: "<status>offline</status>"},
	}
	for _, testCase := range cases {
		t.Run(testCase.status, func(t *testing.T) {
			section := environmentWorldStateSection{
				PerEnvironment: true,
				Environments: map[string]environmentWorldStateEnvironment{
					"env-a": {CWD: "/a", Status: testCase.status, Shell: "sh"},
				},
			}
			fragment := section.renderFull(environmentWorldStateRemovals{}, "")
			if testCase.want == "" {
				if strings.Contains(fragment, "<status>") {
					t.Fatalf("fragment = %q, want no status tag for an available environment", fragment)
				}
				return
			}
			if !strings.Contains(fragment, testCase.want) {
				t.Fatalf("fragment = %q, want %q", fragment, testCase.want)
			}
		})
	}
}
