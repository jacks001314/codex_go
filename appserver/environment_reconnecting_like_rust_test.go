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

// TestReconnectingEnvironmentReportsBeforeAnotherDialLikeRust mirrors Rust
// #65679's `reconnecting` state: while a recovery attempt is underway the
// environment still reports its live connection state, and the tool answers
// without opening a second connection.
func TestReconnectingEnvironmentReportsBeforeAnotherDialLikeRust(t *testing.T) {
	release := make(chan struct{})
	var slow atomic.Bool
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if slow.Load() {
			<-release
			http.Error(w, "recovery timed out", http.StatusInternalServerError)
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
			return writeExecServerResponseForTest(ctx, conn, request["id"], map[string]any{"sessionId": "reconnecting-session"})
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
	t.Cleanup(server.Close)

	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh"}, t.TempDir())
	if _, err := manager.Add(&EnvironmentAddParams{
		EnvironmentID: "remote",
		ExecServerURL: "ws" + strings.TrimPrefix(server.URL, "http"),
	}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	waiter := appServerEnvironmentWaiter{manager: manager}
	if status, _, err := waiter.Status(context.Background(), "remote"); err != nil || status != tool.EnvironmentStatusReady {
		t.Fatalf("initial waiter status = %v, %v", status, err)
	}

	slow.Store(true)
	recoveryDone := make(chan struct{})
	go func() {
		defer close(recoveryDone)
		_, _ = manager.StatusContext(context.Background(), &EnvironmentStatusParams{EnvironmentID: "remote"})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if attached, ok := manager.AttachedStatus("remote"); ok && attached == EnvironmentAttachedReconnecting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the recovery attempt never reported reconnecting")
		}
		time.Sleep(time.Millisecond)
	}
	dialsBefore := dials.Load()
	if status, _, err := waiter.Status(context.Background(), "remote"); err != nil || status != tool.EnvironmentStatusReconnecting {
		t.Fatalf("waiter status during recovery = %v, %v, want reconnecting", status, err)
	}
	if dials.Load() != dialsBefore {
		t.Fatalf("waiter opened another connection while recovery was underway: %d -> %d", dialsBefore, dials.Load())
	}

	close(release)
	<-recoveryDone
	if attached, ok := manager.AttachedStatus("remote"); !ok || attached != EnvironmentAttachedOffline {
		t.Fatalf("attached status after the failed recovery = %v, %v, want offline", attached, ok)
	}
}
