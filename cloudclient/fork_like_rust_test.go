package cloudclient

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// archivedProtocolErrorFixture is the Rust #69107 ProtocolError payload: a
// protobuf Value struct carrying errorType=thread_archived and threadId=a.
var archivedProtocolErrorFixture = []byte("\x12\x33\x2a\x31\x0a\x1e\x0a\x09errorType\x12\x11\x1a\x0fthread_archived\x0a\x0f\x0a\x08threadId\x12\x03\x1a\x01a")

type forkServiceCall struct {
	service string
	request []byte
}

// forkAck builds a ForkResponse whose thread carries forked_from_id and id.
func forkAck(forkedFrom string, childID string) []byte {
	var thread []byte
	thread = appendActivationString(thread, 11, forkedFrom)
	thread = appendActivationString(thread, 14, childID)
	return appendActivationBytes(nil, 2, thread)
}

func forkTestClient(t *testing.T, respond func(ctx context.Context, call forkServiceCall) (any, error)) *Client {
	t.Helper()
	handler := func(name string) grpc.MethodDesc {
		return grpc.MethodDesc{MethodName: name, Handler: func(_ any, ctx context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			var request rawMessage
			if err := decode(&request); err != nil {
				return nil, err
			}
			return respond(ctx, forkServiceCall{service: name, request: append([]byte(nil), request...)})
		}}
	}
	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}))
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "oaiproto.codex_app_server_backend.ThreadService",
		HandlerType: (*testThreadService)(nil),
		Methods:     []grpc.MethodDesc{handler("Fork"), handler("UpdateConfig")},
	}, &struct{}{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := New("http://"+listener.Addr().String(), Credentials{BearerToken: "fixture", AccountID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestCloudForkDefersComputerStartupAndChecksChildLikeRust mirrors Rust
// client_tests::fork_defers_computer_startup_and_checks_the_child_of_the_inclusive_turn.
func TestCloudForkDefersComputerStartupAndChecksChildLikeRust(t *testing.T) {
	requests := [][]byte{}
	client := forkTestClient(t, func(_ context.Context, call forkServiceCall) (any, error) {
		if call.service != "Fork" {
			t.Fatalf("unexpected method %s", call.service)
		}
		requests = append(requests, call.request)
		if len(requests) == 1 {
			return rawMessage(forkAck("src", "child")), nil
		}
		return rawMessage(forkAck("bad", "child")), nil
	})
	ctx := context.Background()
	lastTurn := "turn"
	child, err := client.ForkThread(ctx, "src", &lastTurn)
	if err != nil || child != "child" {
		t.Fatalf("ForkThread() = %q, %v", child, err)
	}
	config := []byte("\x32\x1a\xaa\x01\x17\x0a\x15\x0a\x11deferred_executor\x10\x01")
	want := append([]byte("\x0a\x03src\x12\x04turn"), config...)
	if !bytes.Equal(requests[0], want) {
		t.Fatalf("Fork request = %x, want %x", requests[0], want)
	}
	mismatch, err := client.ForkThread(ctx, "src", nil)
	if mismatch != "" || !IsMutationOutcomeUnknown(err) || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("mismatched fork = %q, %v, want unknown outcome invalid response", mismatch, err)
	}
	want = append([]byte("\x0a\x03src"), config...)
	if !bytes.Equal(requests[1], want) {
		t.Fatalf("Fork request = %x, want %x", requests[1], want)
	}
	if _, err := client.ForkThread(ctx, "  ", nil); err == nil {
		t.Fatal("blank fork id accepted")
	}
	blankTurn := "  "
	if _, err := client.ForkThread(ctx, "src", &blankTurn); err == nil {
		t.Fatal("blank last turn id accepted")
	}
}

// TestCloudForkAcceptsOnlyIndependentChildrenLikeRust covers the remaining
// ForkResponse checks: ephemeral, attached and repeated children are refused
// while an ordinary listing scope is accepted.
func TestCloudForkAcceptsOnlyIndependentChildrenLikeRust(t *testing.T) {
	ackWith := func(threadFields func([]byte) []byte) []byte {
		var thread []byte
		thread = appendActivationString(thread, 11, "src")
		thread = appendActivationString(thread, 14, "child")
		return appendActivationBytes(nil, 2, threadFields(thread))
	}
	cases := []struct {
		name string
		ack  []byte
		want string
	}{
		{name: "ephemeral", ack: ackWith(func(thread []byte) []byte {
			return appendActivationVarint(thread, 9, 1)
		})},
		{name: "attached", ack: ackWith(func(thread []byte) []byte {
			return appendActivationVarint(thread, 34, forkSourceListingScope)
		})},
		{name: "repeated id", ack: forkAck("src", "src")},
		{name: "missing thread", ack: appendActivationString(nil, 14, "child")},
		{name: "ordinary scope", ack: ackWith(func(thread []byte) []byte {
			return appendActivationVarint(thread, 34, forkAllocatedListingScope)
		}), want: "child"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			client := forkTestClient(t, func(context.Context, forkServiceCall) (any, error) {
				return rawMessage(testCase.ack), nil
			})
			child, err := client.ForkThread(context.Background(), "src", nil)
			if testCase.want != "" {
				if err != nil || child != testCase.want {
					t.Fatalf("fork = %q, %v, want %q", child, err, testCase.want)
				}
				return
			}
			if child != "" || !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("fork = %q, %v, want invalid response", child, err)
			}
		})
	}
}

// TestCloudForkRecognizesAnExplicitArchivedSourceRejectionLikeRust mirrors Rust
// client_tests::fork_recognizes_an_explicit_archived_source_rejection, plus the
// activation rejection that shares classify_archive_error.
func TestCloudForkRecognizesAnExplicitArchivedSourceRejectionLikeRust(t *testing.T) {
	client := forkTestClient(t, func(ctx context.Context, _ forkServiceCall) (any, error) {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(statusDetailsHeader, string(archivedProtocolErrorFixture)))
		return nil, status.Error(codes.FailedPrecondition, "archived")
	})
	ctx := context.Background()
	child, err := client.ForkThread(ctx, "a", nil)
	var mutationErr *MutationError
	if child != "" || !errors.As(err, &mutationErr) || mutationErr.Kind != MutationThreadArchived || mutationErr.ThreadID != "a" {
		t.Fatalf("archived fork = %q, %v, want MutationThreadArchived for a", child, err)
	}
	if got := mutationErr.Error(); got != "Cloud conversation a is archived." {
		t.Fatalf("archived fork message = %q", got)
	}
	// The same rejection for another conversation stays an unknown outcome.
	if _, err := client.ForkThread(ctx, "b", nil); !IsMutationOutcomeUnknown(err) {
		t.Fatalf("fork for another thread error = %v, want unknown outcome", err)
	}
	if _, err := client.Activate(ctx, "a"); !errors.As(err, &mutationErr) || mutationErr.Kind != MutationThreadArchived || mutationErr.ThreadID != "a" {
		t.Fatalf("archived activation error = %#v", err)
	}
	if _, err := client.Activate(ctx, "b"); !IsMutationOutcomeUnknown(err) {
		t.Fatalf("activation for another thread error = %v, want unknown outcome", err)
	}
}

// TestThreadSnapshotAttachedToThreadIDLikeRust covers the fork-source listing
// scope that marks a conversation attached to its source (Rust #69107).
func TestThreadSnapshotAttachedToThreadIDLikeRust(t *testing.T) {
	base := appendActivationString(activationTestThread("child"), 11, "source")
	snapshot, err := decodeThreadSnapshot(appendActivationVarint(append([]byte(nil), base...), 34, forkSourceListingScope))
	if err != nil {
		t.Fatalf("decodeThreadSnapshot() error = %v", err)
	}
	if snapshot.AttachedToThreadID == nil || *snapshot.AttachedToThreadID != "source" {
		t.Fatalf("attachedToThreadId = %#v, want the forked-from id", snapshot.AttachedToThreadID)
	}
	ordinary, err := decodeThreadSnapshot(appendActivationVarint(append([]byte(nil), base...), 34, forkAllocatedListingScope))
	if err != nil || ordinary.AttachedToThreadID != nil {
		t.Fatalf("ordinary snapshot = %#v, err = %v", ordinary, err)
	}
	missing := appendActivationVarint(activationTestThread("child"), 34, forkSourceListingScope)
	if _, err := decodeThreadSnapshot(missing); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("fork-source snapshot without a source error = %v, want ErrInvalidResponse", err)
	}
}
