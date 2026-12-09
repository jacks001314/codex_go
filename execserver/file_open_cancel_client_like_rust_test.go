package execserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// Rust #66615 `client/tests/file_open_tests.rs`: a cancelled open keeps its
// pending-open slot until that open resolves, and a handle it produced is closed
// before the slot returns to the next caller.
func TestCancelledFileOpensLeaveRPCapacityLikeRust(t *testing.T) {
	conn := newNetworkPolicyTestConnection(maxOpenFiles + 8)
	client := newNetworkPolicyTestClient(conn)
	client.sessionID = "file-open"
	// The fake executor advertises streaming writable files so a replacement
	// reaches the shared open path instead of the capability gate.
	client.environmentInfoMu.Lock()
	client.environmentInfoCache = &EnvironmentInfo{
		Capabilities: EnvironmentCapabilities{FileWriteStreaming: true},
	}
	client.environmentInfoMu.Unlock()
	go client.readLoop(conn)
	defer conn.Close()
	path := filepath.Join(t.TempDir(), "stalled.bin")

	var lastOpen testPendingRPC
	for i := 0; i < maxOpenFiles; i++ {
		openCtx, cancelOpen := context.WithCancel(context.Background())
		opened := make(chan error, 1)
		go func() {
			_, err := client.FSReadFileStream(openCtx, &FSReadFileParams{Path: path})
			opened <- err
		}()
		lastOpen = readTestPendingRPC(t, conn)
		if lastOpen.method != MethodFSOpen {
			t.Fatalf("open %d method = %q, want %q", i, lastOpen.method, MethodFSOpen)
		}
		cancelOpen()
		if err := <-opened; !errors.Is(err, context.Canceled) {
			t.Fatalf("open %d error = %v, want context.Canceled", i, err)
		}
	}

	// Reads and replacements share one pending-open budget.
	replaceCtx, cancelReplace := context.WithCancel(context.Background())
	replaced := make(chan error, 1)
	go func() {
		_, err := client.WriteFileStream(replaceCtx, path, nil, func(context.Context) ([]byte, bool, error) {
			t.Error("a cancelled replacement polled its source")
			return nil, false, nil
		})
		replaced <- err
	}()
	expectNoTestRequest(t, conn, "a replacement escaped the shared pending-open limit")
	cancelReplace()
	if err := <-replaced; !errors.Is(err, context.Canceled) {
		t.Fatalf("replacement error = %v, want context.Canceled", err)
	}

	// Stalled opens leave RPC capacity for unrelated work.
	statused := make(chan error, 1)
	go func() {
		_, err := client.EnvironmentStatus(context.Background())
		statused <- err
	}()
	status := readTestPendingRPC(t, conn)
	if status.method != MethodEnvironmentStatus {
		t.Fatalf("probe method = %q, want %q", status.method, MethodEnvironmentStatus)
	}
	writeTestRPCResult(t, conn, status.id, map[string]any{"status": string(EnvironmentStatusReady)})
	if err := <-statused; err != nil {
		t.Fatalf("environment/status error = %v", err)
	}

	// Only a failed open or a completed close frees a slot for the next reader.
	nextCtx, cancelNext := context.WithCancel(context.Background())
	nextOpened := make(chan error, 1)
	go func() {
		_, err := client.FSReadFileStream(nextCtx, &FSReadFileParams{Path: path})
		nextOpened <- err
	}()
	writeTestRPCError(t, conn, lastOpen.id, -32004, "file missing")
	nextOpen := readTestPendingRPC(t, conn)
	if nextOpen.method != MethodFSOpen {
		t.Fatalf("waiting reader method = %q, want %q", nextOpen.method, MethodFSOpen)
	}
	if mode, _ := nextOpen.params["mode"].(string); mode != "" {
		t.Fatalf("waiting reader mode = %q, want a read open", mode)
	}

	// A late success still occupies the executor until its handle is closed.
	cancelNext()
	if err := <-nextOpened; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting reader error = %v, want context.Canceled", err)
	}
	const lateHandleID = "late-handle"
	writeTestRPCResult(t, conn, nextOpen.id, map[string]any{"handleId": lateHandleID})
	closed := readTestPendingRPC(t, conn)
	if closed.method != MethodFSClose {
		t.Fatalf("cleanup method = %q, want %q", closed.method, MethodFSClose)
	}
	if handleID, _ := closed.params["handleId"].(string); handleID != lateHandleID {
		t.Fatalf("cleanup handle = %q, want %q", handleID, lateHandleID)
	}

	waitingCtx, cancelWaiting := context.WithCancel(context.Background())
	waiting := make(chan error, 1)
	go func() {
		_, err := client.FSReadFileStream(waitingCtx, &FSReadFileParams{Path: path})
		waiting <- err
	}()
	expectNoTestRequest(t, conn, "a reader opened before the cancelled handle was closed")
	writeTestRPCResult(t, conn, closed.id, map[string]any{})
	if reopened := readTestPendingRPC(t, conn); reopened.method != MethodFSOpen {
		t.Fatalf("reader after close method = %q, want %q", reopened.method, MethodFSOpen)
	}
	cancelWaiting()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("reader after close error = %v, want context.Canceled", err)
	}
}

// Rust #66615 `cancelled_file_stream_closes_pending_open`: an open that
// completes after cancellation must close that exact handle for reads and
// replacements alike.
func TestCancelledFileStreamClosesPendingOpenLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cancelled.bin")
	for _, test := range []struct {
		name string
		open func(context.Context, *Client, string) error
	}{
		{
			name: "read",
			open: func(ctx context.Context, client *Client, path string) error {
				_, err := client.FSReadFileStream(ctx, &FSReadFileParams{Path: path})
				return err
			},
		},
		{
			name: "replace",
			open: func(ctx context.Context, client *Client, path string) error {
				_, err := client.WriteFileStream(ctx, path, nil, func(context.Context) ([]byte, bool, error) {
					return nil, false, nil
				})
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := newNetworkPolicyTestConnection(8)
			client := newNetworkPolicyTestClient(conn)
			client.environmentInfoMu.Lock()
			client.environmentInfoCache = &EnvironmentInfo{
				Capabilities: EnvironmentCapabilities{FileWriteStreaming: true},
			}
			client.environmentInfoMu.Unlock()
			go client.readLoop(conn)
			defer conn.Close()

			openCtx, cancelOpen := context.WithCancel(context.Background())
			opened := make(chan error, 1)
			go func() { opened <- test.open(openCtx, client, path) }()
			open := readTestPendingRPC(t, conn)
			if open.method != MethodFSOpen {
				t.Fatalf("method = %q, want %q", open.method, MethodFSOpen)
			}
			wantMode := ""
			if test.name == "replace" {
				wantMode = FSOpenModeReplace
			}
			if mode, _ := open.params["mode"].(string); mode != wantMode {
				t.Fatalf("open mode = %q, want %q", mode, wantMode)
			}
			cancelOpen()
			if err := <-opened; !errors.Is(err, context.Canceled) {
				t.Fatalf("open error = %v, want context.Canceled", err)
			}
			// Cancellation leaves the open alive until its response can clean up.
			client.mu.Lock()
			pending := len(client.pending)
			client.mu.Unlock()
			if pending != 1 {
				t.Fatalf("pending calls after cancellation = %d, want 1", pending)
			}

			handleID, _ := open.params["handleId"].(string)
			if handleID == "" {
				t.Fatal("fs/open request carried no handleId")
			}
			writeTestRPCResult(t, conn, open.id, map[string]any{"handleId": handleID})
			closed := readTestPendingRPC(t, conn)
			if closed.method != MethodFSClose {
				t.Fatalf("cleanup method = %q, want %q", closed.method, MethodFSClose)
			}
			if closedHandle, _ := closed.params["handleId"].(string); closedHandle != handleID {
				t.Fatalf("closed handle = %q, want %q", closedHandle, handleID)
			}
		})
	}
}

type testPendingRPC struct {
	id     int64
	method string
	params map[string]any
}

func readTestPendingRPC(t *testing.T, conn *networkPolicyTestConnection) testPendingRPC {
	t.Helper()
	select {
	case data := <-conn.writes:
		var request struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(data, &request); err != nil {
			t.Fatalf("decode client request: %v", err)
		}
		return testPendingRPC{id: request.ID, method: request.Method, params: request.Params}
	case <-time.After(3 * time.Second):
		t.Fatal("client request was not written")
		return testPendingRPC{}
	}
}

func expectNoTestRequest(t *testing.T, conn *networkPolicyTestConnection, why string) {
	t.Helper()
	select {
	case data := <-conn.writes:
		t.Fatalf("%s: %s", why, data)
	case <-time.After(150 * time.Millisecond):
	}
}

func writeTestRPCResult(t *testing.T, conn *networkPolicyTestConnection, id int64, result any) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	if err != nil {
		t.Fatalf("encode response: %v", err)
	}
	select {
	case conn.reads <- data:
	case <-time.After(3 * time.Second):
		t.Fatal("client did not read the response")
	}
}

func writeTestRPCError(t *testing.T, conn *networkPolicyTestConnection, id int64, code int, message string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
	if err != nil {
		t.Fatalf("encode error response: %v", err)
	}
	select {
	case conn.reads <- data:
	case <-time.After(3 * time.Second):
		t.Fatalf("client did not read the error response for %d: %s", id, fmt.Sprint(code))
	}
}
