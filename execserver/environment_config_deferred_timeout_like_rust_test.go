package execserver

import (
	"context"
	"testing"
	"time"
)

// Rust #65343: an executor MCP read overlaps a slow host MCP setup, and its
// timeout only starts counting once host setup finishes, so the read keeps its
// full budget instead of spending it on host work.
func TestEnvironmentConfigReadDeferredTimeoutStartsAfterHostSetupLikeRust(t *testing.T) {
	conn := newNetworkPolicyTestConnection(16)
	client := newNetworkPolicyTestClient(conn)
	client.sessionID = "stdio-deferred-config-timeout"
	client.reconnectDisabled = true
	go client.readLoop(conn)
	defer client.Close()

	timeout := 40 * time.Millisecond
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := client.ReadEnvironmentConfigWithDeferredTimeout(context.Background(), &EnvironmentConfigReadParams{CWD: "file:///workspace"}, start, timeout)
		result <- err
	}()
	id := readEnvironmentConfigRequest(t, conn)

	// Host setup that outlasts the read's timeout must not fail the read.
	time.Sleep(4 * timeout)
	select {
	case err := <-result:
		t.Fatalf("read returned before host setup finished: %v", err)
	default:
	}

	close(start)
	time.Sleep(timeout / 2)
	writeEnvironmentConfigResponse(t, conn, id, "deferred-timeout-host")
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("deferred read error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deferred configuration read did not return")
	}
}
