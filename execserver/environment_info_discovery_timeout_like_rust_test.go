package execserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Rust #69297: a stalled environment/info RPC during discovery retires only the
// connection it probed and requests session recovery; the caller sees a typed
// RPC timeout with the discovery budget it passed.
func TestEnvironmentInfoForDiscoveryRetiresStalledRPCConnectionLikeRust(t *testing.T) {
	conn := newHangingEnvironmentInfoConnection()
	client := newNetworkPolicyTestClient(conn)
	client.sessionID = "session-1"
	recovered := make(chan clientConnection, 1)
	client.open = func(ctx context.Context, sessionID string, _ func(string, json.RawMessage) error, _ *int) (clientConnection, *InitializeResponse, clientConnectMetadata, error) {
		replacement := newHangingEnvironmentInfoConnection()
		recovered <- replacement
		return replacement, &InitializeResponse{SessionID: sessionID}, clientConnectMetadata{}, nil
	}

	timeout := 40 * time.Millisecond
	_, err := client.EnvironmentInfoForDiscovery(context.Background(), timeout)
	var timeoutErr *RPCTimedOutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("EnvironmentInfoForDiscovery() error = %v, want RPCTimedOutError", err)
	}
	if timeoutErr.Method != MethodEnvironmentInfo || timeoutErr.Timeout != timeout {
		t.Fatalf("timeout error = %#v, want method %q and %v", timeoutErr, MethodEnvironmentInfo, timeout)
	}

	select {
	case <-conn.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the probed connection was not closed after the discovery timeout")
	}

	select {
	case <-recovered:
	case <-time.After(2 * time.Second):
		t.Fatal("session recovery was not requested after the discovery timeout")
	}
}

// Rust #69297: a caller that times out while waiting on a shared probe does not
// own the stalled RPC, so it reports EnvironmentInfoTimedOutError and leaves the
// connection alone.
func TestEnvironmentInfoForDiscoveryWaiterTimeoutKeepsConnectionLikeRust(t *testing.T) {
	conn := newHangingEnvironmentInfoConnection()
	client := newNetworkPolicyTestClient(conn)
	client.sessionID = "session-1"

	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	ownerDone := make(chan error, 1)
	go func() {
		_, err := client.EnvironmentInfoForDiscovery(ownerCtx, 5*time.Second)
		ownerDone <- err
	}()

	select {
	case data := <-conn.writes:
		var request struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(data, &request); err != nil {
			t.Fatalf("Unmarshal request error = %v", err)
		}
		if request.Method != MethodEnvironmentInfo {
			t.Fatalf("method = %q, want %q", request.Method, MethodEnvironmentInfo)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the discovery probe was not written")
	}

	waiterTimeout := 25 * time.Millisecond
	_, err := client.EnvironmentInfoForDiscovery(context.Background(), waiterTimeout)
	var timedOut *EnvironmentInfoTimedOutError
	if !errors.As(err, &timedOut) {
		t.Fatalf("waiter error = %v, want EnvironmentInfoTimedOutError", err)
	}
	if timedOut.Timeout != waiterTimeout {
		t.Fatalf("waiter timeout = %v, want %v", timedOut.Timeout, waiterTimeout)
	}
	select {
	case <-conn.closed:
		t.Fatal("a cache waiter timing out must not retire the connection")
	default:
	}
	client.mu.Lock()
	current := client.conn
	client.mu.Unlock()
	if current != clientConnection(conn) {
		t.Fatal("a cache waiter timing out must keep the current connection")
	}

	cancelOwner()
	select {
	case ownerErr := <-ownerDone:
		if !errors.Is(ownerErr, context.Canceled) {
			t.Fatalf("owner error = %v, want context.Canceled", ownerErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the timeout owner did not stop after cancellation")
	}
	select {
	case <-conn.closed:
		t.Fatal("caller cancellation must not retire the connection")
	default:
	}
}

// Rust #69297: connection setup shares the discovery deadline and a lookup that
// expires before the RPC is sent reports EnvironmentInfoTimedOutError.
func TestEnvironmentInfoForDiscoveryConnectionTimeoutClassifiedLikeRust(t *testing.T) {
	client := newNetworkPolicyTestClient(nil)
	client.sessionID = "session-1"
	client.open = func(ctx context.Context, _ string, _ func(string, json.RawMessage) error, _ *int) (clientConnection, *InitializeResponse, clientConnectMetadata, error) {
		<-ctx.Done()
		return nil, nil, clientConnectMetadata{}, ctx.Err()
	}

	timeout := 30 * time.Millisecond
	_, err := client.EnvironmentInfoForDiscovery(context.Background(), timeout)
	var timedOut *EnvironmentInfoTimedOutError
	if !errors.As(err, &timedOut) {
		t.Fatalf("EnvironmentInfoForDiscovery() error = %v, want EnvironmentInfoTimedOutError", err)
	}
	if timedOut.Timeout != timeout {
		t.Fatalf("timeout = %v, want %v", timedOut.Timeout, timeout)
	}
	if strings.Contains(err.Error(), "environment/info") == false {
		t.Fatalf("error = %q, want it to name the unsent environment/info probe", err.Error())
	}
}

// Rust #69297: the shared discovery lookup prefers the initialization metadata
// already cached on the client.
func TestEnvironmentInfoForDiscoveryUsesCachedMetadataLikeRust(t *testing.T) {
	client := &Client{}
	initial := &EnvironmentInfo{Shell: ShellInfo{Name: "bash", Path: "/bin/bash"}}
	client.rememberEnvironmentInfo(initial)

	info, err := client.EnvironmentInfoForDiscovery(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("EnvironmentInfoForDiscovery() error = %v", err)
	}
	if info != initial {
		t.Fatalf("discovery info = %#v, want the cached initialization value", info)
	}
}
