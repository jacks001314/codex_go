package execserver

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"
)

type busyResumeTestConnection struct {
	mu        sync.Mutex
	responses [][]byte
	writes    [][]byte
	closed    bool
}

func (c *busyResumeTestConnection) Read(context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.responses) == 0 {
		return nil, io.EOF
	}
	response := append([]byte(nil), c.responses[0]...)
	c.responses = c.responses[1:]
	return response, nil
}

func (c *busyResumeTestConnection) Write(_ context.Context, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, append([]byte(nil), data...))
	return nil
}

func (c *busyResumeTestConnection) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *busyResumeTestConnection) CloseNow() error { return c.Close() }

// Rust #65688: automatic Noise recovery waits for the old owner to detach and
// retries initialize on the already authenticated socket with fresh request IDs.
func TestBusyResumeReusesAuthenticatedConnectionLikeRust(t *testing.T) {
	previousInitial, previousMax := registryRecoveryInitialRetryMillis, registryRecoveryMaxRetryInterval
	registryRecoveryInitialRetryMillis = 1
	registryRecoveryMaxRetryInterval = time.Millisecond
	t.Cleanup(func() {
		registryRecoveryInitialRetryMillis = previousInitial
		registryRecoveryMaxRetryInterval = previousMax
	})

	connection := &busyResumeTestConnection{responses: [][]byte{
		[]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32010,"message":"busy"}}`),
		[]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32010,"message":"busy"}}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"result":{"sessionId":"session-1"}}`),
	}}
	attempt := 0
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	initialized, err := initializeClientConnectionWithBusyRetry(ctx, connection, "client", "session-1", nil, &attempt)
	if err != nil {
		t.Fatal(err)
	}
	if initialized.SessionID != "session-1" || attempt != 2 {
		t.Fatalf("initialize = %#v attempts=%d, want resumed session after two waits", initialized, attempt)
	}
	if connection.closed {
		t.Fatal("busy resume closed the authenticated connection")
	}
	if len(connection.writes) != 4 {
		t.Fatalf("writes = %d, want three initialize requests and initialized notification", len(connection.writes))
	}
	for index := 0; index < 3; index++ {
		var request struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(connection.writes[index], &request); err != nil {
			t.Fatal(err)
		}
		if request.ID != int64(index+1) {
			t.Fatalf("request %d id = %d, want %d", index, request.ID, index+1)
		}
	}
}

func TestExplicitBusyResumeDoesNotWaitLikeRust(t *testing.T) {
	connection := &busyResumeTestConnection{responses: [][]byte{
		[]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32010,"message":"busy"}}`),
	}}
	_, err := initializeClientConnectionWithBusyRetry(context.Background(), connection, "client", "session-1", nil, nil)
	if !isSessionAlreadyAttachedError(err) {
		t.Fatalf("explicit resume error = %v, want session already attached", err)
	}
	if len(connection.writes) != 1 || !connection.closed {
		t.Fatalf("explicit resume writes=%d closed=%t, want one attempt and closed connection", len(connection.writes), connection.closed)
	}
}

// Rust #65695's lazy Environment has a separate retirement method. Go owns
// the connected client directly; RetireConnection pins Close as terminal and
// idempotent for the same public lifecycle.
func TestRetireConnectionIsTerminalLikeRust(t *testing.T) {
	connection := &busyResumeTestConnection{}
	client := &Client{
		conn:        connection,
		pending:     map[int64]chan RpcCompletion{},
		sessions:    map[string]*clientProcessSession{},
		httpStreams: map[string]*HTTPBodyStream{},
		done:        make(chan struct{}),
	}
	if err := client.RetireConnection(); err != nil {
		t.Fatal(err)
	}
	if err := client.RetireConnection(); err != nil {
		t.Fatalf("second retirement: %v", err)
	}
	if !connection.closed {
		t.Fatal("retirement did not close the active connection")
	}
	if err := client.ensureConnected(context.Background()); err == nil || err.Error() != "exec-server client is closed" {
		t.Fatalf("get after retirement = %v, want terminal closed error", err)
	}
}
