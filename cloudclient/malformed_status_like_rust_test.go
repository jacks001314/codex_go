package cloudclient

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"
)

// rawGRPCServer answers Cloud gRPC requests with hand-written metadata so a
// test can produce status blocks no gRPC server would send (Rust #68992).
type rawGRPCServer struct {
	endpoint    string
	requests    atomic.Int32
	connections atomic.Int32
}

func startRawGRPCServer(t *testing.T, respond func(index int32, writer http.ResponseWriter, request *http.Request)) *rawGRPCServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fixture := &rawGRPCServer{}
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		respond(fixture.requests.Add(1), writer, request)
	})
	server := &http2.Server{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			fixture.connections.Add(1)
			go server.ServeConn(conn, &http2.ServeConnOpts{Handler: handler})
		}
	}()
	fixture.endpoint = "http://" + listener.Addr().String()
	t.Cleanup(func() { _ = listener.Close() })
	return fixture
}

func newRawGRPCClient(t *testing.T, endpoint string) *Client {
	t.Helper()
	client, err := New(endpoint, Credentials{BearerToken: "synthetic-token", AccountID: "synthetic-account"})
	if err != nil {
		t.Fatalf("New(%q) error = %v", endpoint, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func writeGRPCContentType(writer http.ResponseWriter) {
	writer.Header().Set("content-type", "application/grpc")
}

func writeGRPCMessageFrame(writer http.ResponseWriter, payload []byte) {
	_, _ = writer.Write(encodeGRPCFrame(rawMessage(payload)))
}

// writeGRPCTrailerStatus writes the final status block of a response.
func writeGRPCTrailerStatus(writer http.ResponseWriter, values ...string) {
	for _, value := range values {
		writer.Header().Add(http.TrailerPrefix+"grpc-status", value)
	}
}

func readThreadNameReply(threadID, name string) []byte {
	thread := protowire.AppendTag(nil, 14, protowire.BytesType)
	thread = protowire.AppendString(thread, threadID)
	if name != "" {
		thread = protowire.AppendTag(thread, 17, protowire.BytesType)
		thread = protowire.AppendString(thread, name)
	}
	reply := protowire.AppendTag(nil, 1, protowire.BytesType)
	return protowire.AppendBytes(reply, thread)
}

// TestMalformedStatusRetriesReadsOnceOnNewConnectionLikeRust covers Rust
// #68992/#68999: only the read that observed a corrupt status retries, it
// retries once on the replacement connection, and a genuine UNKNOWN never
// retries.
func TestMalformedStatusRetriesReadsOnceOnNewConnectionLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, _ *http.Request) {
		writeGRPCContentType(writer)
		switch index {
		case 1:
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			writeGRPCTrailerStatus(writer, "invalid")
		case 2:
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			writeGRPCTrailerStatus(writer, "0")
		case 3:
			// A real UNKNOWN keeps the original connection and is not retried.
			writeGRPCTrailerStatus(writer, "2")
		case 4:
			// Duplicate status values must never acknowledge a response.
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			writeGRPCTrailerStatus(writer, "2", "0")
		case 5:
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			writeGRPCTrailerStatus(writer, "0")
		}
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	ctx := context.Background()
	name, err := client.ReadThreadName(ctx, "t")
	if err != nil || name != "name" {
		t.Fatalf("retried read = %q, %v, want name", name, err)
	}
	if got := fixture.requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 (one retry)", got)
	}
	if got := fixture.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2 (a replacement connection)", got)
	}

	_, err = client.ReadThreadName(ctx, "t")
	var rpcErr *RpcError
	if !errors.As(err, &rpcErr) || rpcErr.Status.Code != codes.Unknown {
		t.Fatalf("genuine UNKNOWN error = %v, want code 2", err)
	}
	if got := fixture.requests.Load(); got != 3 {
		t.Fatalf("requests = %d, want 3 (a real UNKNOWN does not retry)", got)
	}

	name, err = client.ReadThreadName(ctx, "t")
	if err != nil || name != "name" {
		t.Fatalf("duplicate-status retry = %q, %v, want name", name, err)
	}
	if got := fixture.requests.Load(); got != 5 {
		t.Fatalf("requests = %d, want 5", got)
	}
	if got := fixture.connections.Load(); got != 3 {
		t.Fatalf("connections = %d, want 3", got)
	}
}

// TestMalformedStatusInReadHeadersRetriesLikeRust covers a corrupt initial
// status on a read: the connection is retired and the read retries once.
func TestMalformedStatusInReadHeadersRetriesLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != threadServiceReadThreadMethod ||
			request.Header.Get("content-type") != "application/grpc" ||
			request.Header.Get("te") != "trailers" ||
			request.Header.Get("authorization") != "Bearer synthetic-token" ||
			request.Header.Get("chatgpt-account-id") != "synthetic-account" {
			t.Errorf("request = %s %s %v", request.Method, request.URL.Path, request.Header)
		}
		writeGRPCContentType(writer)
		if index == 1 {
			writer.Header().Add("grpc-status", "invalid")
			writer.WriteHeader(http.StatusOK)
			return
		}
		writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
		writeGRPCTrailerStatus(writer, "0")
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	name, err := client.ReadThreadName(context.Background(), "t")
	if err != nil || name != "name" {
		t.Fatalf("read = %q, %v, want name", name, err)
	}
	if got := fixture.requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
	if got := fixture.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
}

// TestMalformedStatusDoesNotReplayMutationsLikeRust covers the unconfirmed send
// contract: Resume and every mutation report an unknown outcome, never replay,
// and retire a connection that answered without a final status.
func TestMalformedStatusDoesNotReplayMutationsLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, _ *http.Request) {
		writeGRPCContentType(writer)
		switch index {
		case 1:
			writeGRPCTrailerStatus(writer, "invalid")
		case 2:
			// An initial OK never acknowledges a send: no final status follows.
			writer.Header().Add("grpc-status", "0")
			writer.WriteHeader(http.StatusOK)
		case 3:
			// The replacement connection is used only after the retirement.
			writeGRPCMessageFrame(writer, nil)
			writeGRPCTrailerStatus(writer, "0")
		}
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	ctx := context.Background()
	if err := client.Resume(ctx, ResumeRequest{ThreadID: "t"}); err == nil {
		t.Fatal("malformed Resume succeeded")
	}
	if got := fixture.requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 (Resume is never replayed)", got)
	}
	if _, err := client.Activate(ctx, "t"); !IsMutationOutcomeUnknown(err) {
		t.Fatalf("unconfirmed activation error = %v, want an unknown outcome", err)
	}
	if got := fixture.requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 (an unconfirmed send is never replayed)", got)
	}
	if err := client.SetThreadName(ctx, "t", "name"); err != nil {
		t.Fatalf("mutation after retirement = %v, want success", err)
	}
	if got := fixture.connections.Load(); got != 3 {
		t.Fatalf("connections = %d, want 3", got)
	}
}

// TestInvalidStatusDetailsIsMalformedAndRedactedLikeRust covers corrupt binary
// details: they are refused before decoding and never logged.
func TestInvalidStatusDetailsIsMalformedAndRedactedLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, _ *http.Request) {
		writeGRPCContentType(writer)
		if index == 1 {
			writer.Header().Add(http.TrailerPrefix+"grpc-status", "0")
			writer.Header().Add(http.TrailerPrefix+"grpc-status-details-bin", "!!!")
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			return
		}
		writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
		writeGRPCTrailerStatus(writer, "0")
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	name, err := client.ReadThreadName(context.Background(), "t")
	if err != nil || name != "name" {
		t.Fatalf("read with corrupt details = %q, %v, want name", name, err)
	}
	if got := fixture.requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

// TestMissingFinalStatusDoesNotAcknowledgeAMutationLikeRust covers a clean EOF
// without a final status: the send stays unconfirmed and the connection retires.
func TestMissingFinalStatusDoesNotAcknowledgeAMutationLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, _ *http.Request) {
		writeGRPCContentType(writer)
		if index == 1 {
			writeGRPCMessageFrame(writer, nil)
			return
		}
		writeGRPCMessageFrame(writer, nil)
		writeGRPCTrailerStatus(writer, "0")
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	ctx := context.Background()
	if _, err := client.Activate(ctx, "t"); !IsMutationOutcomeUnknown(err) {
		t.Fatalf("activation without a final status error = %v, want an unknown outcome", err)
	}
	if err := client.SetThreadName(ctx, "t", "name"); err != nil {
		t.Fatalf("mutation after retirement = %v, want success", err)
	}
	if got := fixture.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
}

// TestAttachRetriesMalformedStatusAtSetupLikeRust covers an Attach rejected
// during setup: the retry happens before any event is delivered.
func TestAttachRetriesMalformedStatusAtSetupLikeRust(t *testing.T) {
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, _ *http.Request) {
		writeGRPCContentType(writer)
		if index == 1 {
			writeGRPCTrailerStatus(writer, "invalid")
			return
		}
		writeGRPCMessageFrame(writer, attachNotificationPayload())
		writeGRPCTrailerStatus(writer, "0")
	})
	client := newRawGRPCClient(t, fixture.endpoint)
	events, errs, err := client.Attach(context.Background(), "t")
	if err != nil {
		t.Fatalf("Attach error = %v", err)
	}
	select {
	case event := <-events:
		if event.Kind != EventNotification {
			t.Fatalf("event kind = %v, want a notification", event.Kind)
		}
	case err := <-errs:
		t.Fatalf("Attach stream error = %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Attach delivered no event")
	}
	if got := fixture.requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
	if got := fixture.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
}

// TestMalformedStatusDiagnosticsKeepOnlyShapeAndCorrelationIDsLikeRust covers
// Rust #69025: the warning records the RPC, reason, shape and validated ids,
// never the raw value, a credential or a socket address.
func TestMalformedStatusDiagnosticsKeepOnlyShapeAndCorrelationIDsLikeRust(t *testing.T) {
	release := make(chan struct{})
	fixture := startRawGRPCServer(t, func(index int32, writer http.ResponseWriter, request *http.Request) {
		writeGRPCContentType(writer)
		switch index {
		case 1:
			// The Attach reply stays open until the pool has been replaced.
			writer.Header().Add("cf-ray", "0123456789abcdef-SJC")
			writer.Header().Add("x-request-id", "req_0123456789abcdef0123456789abcdef")
			writeGRPCMessageFrame(writer, attachNotificationPayload())
			writer.(http.Flusher).Flush()
			<-release
			writeGRPCTrailerStatus(writer, "0, 0")
		case 2:
			writer.Header().Add("x-request-id", "req-fedcba9876543210abcdef0123456789")
			writeGRPCMessageFrame(writer, readThreadNameReply("t", "name"))
			writeGRPCTrailerStatus(writer, "0, 0")
		case 3:
			writer.Header().Add("x-request-id", "12345678-1234-1234-1234-123456789abc")
			writer.Header().Add("x-request-id", "req-fedcba9876543210abcdef0123456789")
			writer.Header().Add("cf-ray", "deadbeefdeadbeef")
			writer.Header().Add("set-cookie", "cookie-secret")
			writer.Header().Add("grpc-status", "status-secret")
			writer.WriteHeader(http.StatusOK)
		}
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	client := newRawGRPCClient(t, fixture.endpoint)
	ctx := context.Background()
	events, errs, err := client.Attach(ctx, "t")
	if err != nil {
		t.Fatalf("Attach error = %v", err)
	}
	select {
	case <-events:
	case err := <-errs:
		t.Fatalf("Attach stream error = %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Attach delivered no event")
	}
	if _, err := client.ReadThreadName(ctx, "t"); err == nil {
		t.Fatal("malformed read succeeded")
	}
	if _, err := client.ReadThreadName(ctx, "t"); err == nil {
		t.Fatal("malformed read succeeded")
	}
	close(release)
	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("late Attach error was nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("late Attach error was not reported")
	}

	lines := []string{}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "malformed Cloud gRPC status") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("malformed status warnings = %d, want 3:\n%s", len(lines), logs.String())
	}
	if !strings.Contains(lines[0], "location=trailers") || !strings.Contains(lines[0], "status_shape=contains_comma") {
		t.Fatalf("first warning = %s", lines[0])
	}
	if !strings.Contains(lines[1], "location=headers") || !strings.Contains(lines[1], "status_shape=non_numeric") {
		t.Fatalf("second warning = %s", lines[1])
	}
	if !strings.Contains(lines[0], "rpc=ReadThread") || !strings.Contains(lines[2], "rpc=Attach") {
		t.Fatalf("warnings do not name the RPC:\n%s", logs.String())
	}
	connectionID := func(line string) string {
		for _, field := range strings.Fields(line) {
			if trimmed, ok := strings.CutPrefix(field, "connection_id="); ok {
				return trimmed
			}
		}
		return ""
	}
	if connectionID(lines[0]) == "" || connectionID(lines[0]) != connectionID(lines[2]) {
		t.Fatalf("late trailers lost the original connection id:\n%s", logs.String())
	}
	if connectionID(lines[1]) == connectionID(lines[0]) {
		t.Fatalf("replacement connection reused the retired id:\n%s", logs.String())
	}
	for _, forbidden := range []string{
		"secret", "0, 0", "12345678-1234-1234-1234-123456789abc",
		"deadbeefdeadbeef", "synthetic-token", "synthetic-account", "127.0.0.1",
	} {
		if strings.Contains(logs.String(), forbidden) {
			t.Fatalf("logs leaked %q:\n%s", forbidden, logs.String())
		}
	}
}

func attachNotificationPayload() []byte {
	notification := protowire.AppendTag(nil, 1, protowire.BytesType)
	notification = protowire.AppendBytes(notification, []byte("notification"))
	return notification
}
