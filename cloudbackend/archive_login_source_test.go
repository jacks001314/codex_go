package cloudbackend

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"codex_go/appserver"
	"codex_go/cloudclient"
)

// archiveLoginSource is a small test source for the #70011 login preflight
// ordering tests. It models a connected thread whose commands complete or wait
// independently, plus a login reader that can be held open across a recheck.
type archiveLoginSource struct {
	mu sync.Mutex

	archiveStarted chan string
	archiveRelease chan struct{}

	turnsStarted chan string
	turnsRelease chan struct{}

	interruptStarted chan string
	interruptRelease chan struct{}

	canceled chan string
}

func newArchiveLoginSource() *archiveLoginSource {
	return &archiveLoginSource{
		archiveStarted:   make(chan string, 8),
		archiveRelease:   make(chan struct{}, 8),
		turnsStarted:     make(chan string, 8),
		turnsRelease:     make(chan struct{}, 8),
		interruptStarted: make(chan string, 8),
		interruptRelease: make(chan struct{}, 8),
		canceled:         make(chan string, 8),
	}
}

func (s *archiveLoginSource) Activate(context.Context, string) (*cloudclient.ThreadActivation, error) {
	return nil, errors.New("no activation configured")
}

func (s *archiveLoginSource) ForkThread(context.Context, string, *string) (string, error) {
	return "", errors.New("no fork configured")
}

func (s *archiveLoginSource) Attach(ctx context.Context, threadID string) (<-chan cloudclient.Event, <-chan error, error) {
	events := make(chan cloudclient.Event)
	errs := make(chan error)
	go func() {
		<-ctx.Done()
		s.recordCanceled("attach:" + threadID)
	}()
	return events, errs, nil
}

func (s *archiveLoginSource) recordCanceled(scope string) {
	select {
	case s.canceled <- scope:
	default:
	}
}

func (s *archiveLoginSource) ArchiveThread(ctx context.Context, threadID string) error {
	s.archiveStarted <- threadID
	select {
	case <-s.archiveRelease:
		return nil
	case <-ctx.Done():
		s.recordCanceled("archive:" + threadID)
		return ctx.Err()
	}
}

func (s *archiveLoginSource) UnarchiveThread(context.Context, string) (cloudclient.ThreadSnapshot, error) {
	return cloudclient.ThreadSnapshot{}, nil
}

func (s *archiveLoginSource) ListThreads(context.Context, cloudclient.ThreadListQuery) (cloudclient.ThreadPage, error) {
	return cloudclient.ThreadPage{}, nil
}

func (s *archiveLoginSource) DiscoverThread(context.Context, string) (cloudclient.ThreadSnapshot, bool, error) {
	return cloudclient.ThreadSnapshot{}, false, nil
}

func (s *archiveLoginSource) PrewarmDefaultThread(context.Context, string, string) (*cloudclient.ThreadActivation, error) {
	return nil, errors.New("no prewarm configured")
}

func (s *archiveLoginSource) PrewarmThread(context.Context, string, string, *cloudclient.EnvironmentSelection) (*cloudclient.ThreadActivation, error) {
	return nil, errors.New("no prewarm configured")
}

func (s *archiveLoginSource) ListSavedEnvironments(context.Context) ([]cloudclient.SavedEnvironment, error) {
	return nil, nil
}

func (s *archiveLoginSource) ListTurns(ctx context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
	s.turnsStarted <- request.ThreadID
	select {
	case <-s.turnsRelease:
		return cloudclient.HistoryPage[cloudclient.HistoryTurn]{}, nil
	case <-ctx.Done():
		s.recordCanceled("turns:" + request.ThreadID)
		return cloudclient.HistoryPage[cloudclient.HistoryTurn]{}, ctx.Err()
	}
}

func (s *archiveLoginSource) ListItems(context.Context, cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error) {
	return cloudclient.HistoryPage[cloudclient.HistoryItem]{}, nil
}

func (s *archiveLoginSource) AddUserMessage(context.Context, cloudclient.AddUserMessageRequest) (*cloudclient.Admission, error) {
	return nil, errors.New("no admission configured")
}

func (s *archiveLoginSource) InterruptTurn(ctx context.Context, request cloudclient.InterruptTurnRequest) error {
	s.interruptStarted <- request.ThreadID
	select {
	case <-s.interruptRelease:
		return nil
	case <-ctx.Done():
		s.recordCanceled("interrupt:" + request.ThreadID)
		return ctx.Err()
	}
}

func (s *archiveLoginSource) Close() error { return nil }

func connectArchiveLoginSource(t *testing.T, source *archiveLoginSource, login func() bool) *Client {
	t.Helper()
	client := ConnectWithOptions(context.Background(), source, nil, ConnectOptions{
		IdleRecovery: IdleRecoveryOptions{LoginCurrent: login},
	})
	t.Cleanup(client.Close)
	return client
}

func waitForSignal[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

func assertNoSignal[T any](t *testing.T, ch <-chan T, label string) {
	t.Helper()
	select {
	case value := <-ch:
		t.Fatalf("%s arrived unexpectedly: %#v", label, value)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitForRequest(t *testing.T, client *Client, method appserver.Method, params json.RawMessage, timeout time.Duration) (json.RawMessage, *RPCError) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw, rpcErr := client.Request(ctx, method, params)
	return raw, rpcErr
}
