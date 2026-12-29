package cloudbackend

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/appserver"
)

// Mirrors Rust #70011: a blocked login read must not stall commands for other
// threads, while the archive itself stays queued and is never sent early.
func TestCloudArchiveLoginCheckLetsOtherTasksPassLikeRust(t *testing.T) {
	source := newArchiveLoginSource()
	var loginCalls atomic.Int32
	loginEntered := make(chan struct{}, 1)
	loginGate := make(chan bool, 1)
	client := connectArchiveLoginSource(t, source, func() bool {
		loginCalls.Add(1)
		select {
		case loginEntered <- struct{}{}:
		default:
		}
		return <-loginGate
	})

	archiveDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`))
		archiveDone <- rpcErr
	}()
	waitForSignal(t, loginEntered, "first login check")

	// A read and an interrupt for independent tasks must finish while the
	// thread-a archive is still waiting for its login read.
	otherReadDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadTurnsList, json.RawMessage(`{"threadId":"thread-b","itemsView":"notLoaded"}`))
		otherReadDone <- rpcErr
	}()
	if got := waitForSignal(t, source.turnsStarted, "thread-b turns read"); got != "thread-b" {
		t.Fatalf("bypassed read thread = %q, want thread-b", got)
	}
	close(source.turnsRelease)
	if rpcErr := waitForSignal(t, otherReadDone, "thread-b turns response"); rpcErr != nil {
		t.Fatalf("thread-b turns read = %#v", rpcErr)
	}

	interruptDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodTurnInterrupt, json.RawMessage(`{"threadId":"thread-c","turnId":"turn-1"}`))
		interruptDone <- rpcErr
	}()
	if got := waitForSignal(t, source.interruptStarted, "thread-c interrupt"); got != "thread-c" {
		t.Fatalf("bypassed interrupt thread = %q, want thread-c", got)
	}
	close(source.interruptRelease)
	if rpcErr := waitForSignal(t, interruptDone, "thread-c interrupt response"); rpcErr != nil {
		t.Fatalf("thread-c interrupt = %#v", rpcErr)
	}
	assertNoSignal(t, source.archiveStarted, "archive dispatch while login is blocked")

	// The recheck after the intervening command must reuse the original
	// dispatch budget and confirm the still-current login before sending.
	loginGate <- true
	if got := waitForSignal(t, loginEntered, "second login check"); got != struct{}{} {
		t.Fatalf("login recheck signal = %#v", got)
	}
	assertNoSignal(t, source.archiveStarted, "archive dispatch before recheck")
	loginGate <- true
	if got := waitForSignal(t, source.archiveStarted, "archive dispatch"); got != "thread-a" {
		t.Fatalf("archived thread = %q, want thread-a", got)
	}
	close(source.archiveRelease)
	if rpcErr := waitForSignal(t, archiveDone, "archive response"); rpcErr != nil {
		t.Fatalf("archive result = %#v", rpcErr)
	}
	if calls := loginCalls.Load(); calls != 2 {
		t.Fatalf("login checks = %d, want preflight + recheck", calls)
	}
}

// Mirrors Rust #70011: only unrelated threads may bypass a waiting archive.
// A later command for the archived thread, or for a thread already queued,
// must retain its place in the serialized order.
func TestCloudArchiveLoginCheckPreservesSameThreadOrderLikeRust(t *testing.T) {
	source := newArchiveLoginSource()
	loginEntered := make(chan struct{}, 4)
	loginGate := make(chan bool, 4)
	client := connectArchiveLoginSource(t, source, func() bool {
		loginEntered <- struct{}{}
		return <-loginGate
	})

	archiveDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`))
		archiveDone <- rpcErr
	}()
	waitForSignal(t, loginEntered, "thread-a login check")

	// Same thread: must stay queued behind the archive's login check.
	sameDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadTurnsList, json.RawMessage(`{"threadId":"thread-a","itemsView":"notLoaded"}`))
		sameDone <- rpcErr
	}()
	assertNoSignal(t, source.turnsStarted, "same-thread read bypassing archive")

	// A later command for thread-b is not allowed to bypass either. Let its
	// login check pass, but hold thread-a's login until we have confirmed the
	// ordering of the queued thread-b command.
	firstBDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-b"}`))
		firstBDone <- rpcErr
	}()
	assertNoSignal(t, source.archiveStarted, "thread-b archive bypassing thread-a")
	time.Sleep(20 * time.Millisecond)

	// Let thread-a pass its login check and send its archive RPC. Queued
	// same-thread commands remain behind it until it completes.
	loginGate <- true
	if got := waitForSignal(t, source.archiveStarted, "thread-a archive dispatch"); got != "thread-a" {
		t.Fatalf("archived thread = %q, want thread-a", got)
	}
	source.archiveRelease <- struct{}{}
	if rpcErr := waitForSignal(t, archiveDone, "thread-a archive response"); rpcErr != nil {
		t.Fatalf("thread-a archive = %#v", rpcErr)
	}
	if got := waitForSignal(t, source.turnsStarted, "thread-a same-thread read after archive"); got != "thread-a" {
		t.Fatalf("same-thread read ran out of order: %q", got)
	}
	close(source.turnsRelease)
	if rpcErr := waitForSignal(t, sameDone, "thread-a read response"); rpcErr != nil {
		t.Fatalf("thread-a read = %#v", rpcErr)
	}

	// The still-queued thread-b archive now runs behind the same-thread read
	// and performs its own login check before reaching the archive RPC.
	waitForSignal(t, loginEntered, "thread-b login check")
	assertNoSignal(t, source.archiveStarted, "thread-b archive before its login result")
	loginGate <- true
	if got := waitForSignal(t, source.archiveStarted, "thread-b archive dispatch"); got != "thread-b" {
		t.Fatalf("queued archive thread = %q, want thread-b", got)
	}
	source.archiveRelease <- struct{}{}
	if rpcErr := waitForSignal(t, firstBDone, "thread-b archive response"); rpcErr != nil {
		t.Fatalf("thread-b archive = %#v", rpcErr)
	}
}

// Mirrors Rust #70011: a changed login or an expired preflight fails the
// archive with CloudRecoverySignInChanged and never invokes the archive RPC.
func TestCloudArchiveLoginCheckRejectsChangedOrStaleLoginLikeRust(t *testing.T) {
	t.Run("changed login", func(t *testing.T) {
		source := newArchiveLoginSource()
		var calls atomic.Int32
		client := connectArchiveLoginSource(t, source, func() bool {
			calls.Add(1)
			return false
		})
		_, rpcErr := waitForRequest(t, client, appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`), 2*time.Second)
		if rpcErr == nil || rpcErr.Message != signInAgainReason {
			t.Fatalf("changed-login archive = %#v, want %q", rpcErr, signInAgainReason)
		}
		if calls.Load() != 1 {
			t.Fatalf("login checks = %d, want one", calls.Load())
		}
		assertNoSignal(t, source.archiveStarted, "archive dispatch after changed login")
	})

	t.Run("timeout", func(t *testing.T) {
		previousTimeout := cloudArchiveLoginTimeout
		cloudArchiveLoginTimeout = 30 * time.Millisecond
		t.Cleanup(func() { cloudArchiveLoginTimeout = previousTimeout })
		source := newArchiveLoginSource()
		blocked := make(chan struct{})
		t.Cleanup(func() { close(blocked) })
		client := connectArchiveLoginSource(t, source, func() bool {
			<-blocked
			return true
		})
		_, rpcErr := waitForRequest(t, client, appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`), 2*time.Second)
		if rpcErr == nil || rpcErr.Message != signInAgainReason {
			t.Fatalf("timed-out archive = %#v, want %q", rpcErr, signInAgainReason)
		}
		assertNoSignal(t, source.archiveStarted, "archive dispatch after timed-out login")
	})
}

// Mirrors Rust #70011: shutdown wakes a blocked login check even with a full
// deferred queue, and the request callers are released by the closed client.
func TestCloudArchiveLoginCheckShutdownDrainsBlockedWaitLikeRust(t *testing.T) {
	source := newArchiveLoginSource()
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	client := connectArchiveLoginSource(t, source, func() bool {
		<-blocked
		return true
	})

	const pending = commandBufferSize + 3
	results := make(chan *RPCError, pending)
	for i := 0; i < pending; i++ {
		go func(index int) {
			_, rpcErr := client.Request(context.Background(), appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-`+string(rune('a'+index%26))+`"}`))
			results <- rpcErr
		}(i)
	}
	// Let the first archive enter the blocking login read and the others queue.
	time.Sleep(100 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		client.Close()
		close(done)
	}()
	waitForSignal(t, done, "client close")
	for i := 0; i < pending; i++ {
		rpcErr := waitForSignal(t, results, "closed archive response")
		if rpcErr == nil || rpcErr.Message != "cloud client is closed" {
			t.Fatalf("closed archive result = %#v, want closed error", rpcErr)
		}
	}
	assertNoSignal(t, source.archiveStarted, "archive dispatch after shutdown")
}

// Mirrors Rust #70011: an abandoned archive request must stop waiting for its
// login check and must never be dispatched after the caller cancels it.
func TestCloudArchiveLoginCheckCancelDoesNotDispatchArchiveLikeRust(t *testing.T) {
	source := newArchiveLoginSource()
	loginEntered := make(chan struct{}, 1)
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	client := connectArchiveLoginSource(t, source, func() bool {
		select {
		case loginEntered <- struct{}{}:
		default:
		}
		<-blocked
		return true
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(ctx, appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`))
		done <- rpcErr
	}()
	waitForSignal(t, loginEntered, "blocked login check")
	cancel()
	if rpcErr := waitForSignal(t, done, "cancelled archive response"); rpcErr == nil || !strings.Contains(rpcErr.Message, "context canceled") {
		t.Fatalf("cancelled archive = %#v, want context canceled", rpcErr)
	}
	assertNoSignal(t, source.archiveStarted, "archive dispatch after cancellation")
}

// Mirrors Rust #70011 command scope matrix: the bypass is intentionally a
// small explicit allowlist, and same/unscoped requests stay serialized.
func TestCloudArchiveBypassAllowlistAndScopeLikeRust(t *testing.T) {
	archive := &pendingRequest{method: appserver.MethodThreadArchive, params: json.RawMessage(`{"threadId":"a"}`)}
	allowed := []appserver.Method{
		appserver.MethodTurnInterrupt,
		appserver.MethodThreadRealtimeStop,
		appserver.MethodThreadRead,
		appserver.MethodThreadItemsList,
		appserver.MethodThreadTurnsList,
	}
	for _, method := range allowed {
		next := &pendingRequest{method: method, params: json.RawMessage(`{"threadId":"b"}`)}
		if !archiveCommandCanBypass(archive, next, nil) {
			t.Errorf("%s for another thread should bypass", method)
		}
		if archiveCommandCanBypass(archive, next, []*pendingRequest{{method: appserver.MethodThreadArchive, params: json.RawMessage(`{"threadId":"b"}`)}}) {
			t.Errorf("%s jumped ahead of an earlier command for thread b", method)
		}
		same := &pendingRequest{method: method, params: json.RawMessage(`{"threadId":"a"}`)}
		if archiveCommandCanBypass(archive, same, nil) {
			t.Errorf("%s for the archived thread should not bypass", method)
		}
	}
	for _, method := range []appserver.Method{appserver.MethodThreadSetName, appserver.MethodThreadResume, appserver.MethodThreadList, appserver.MethodThreadStart} {
		next := &pendingRequest{method: method, params: json.RawMessage(`{"threadId":"b"}`)}
		if archiveCommandCanBypass(archive, next, nil) {
			t.Errorf("%s must not bypass an archive wait", method)
		}
	}
	for _, method := range allowed {
		unscoped := &pendingRequest{method: method, params: json.RawMessage(`{}`)}
		if archiveCommandCanBypass(archive, unscoped, nil) {
			t.Errorf("%s without a thread scope must not bypass", method)
		}
	}
}

// Mirrors Rust #70011: a login preflight that finishes just after an unrelated
// request passes must be rechecked against the same budget before dispatch.
func TestCloudArchiveLoginRecheckUsesSameDeadlineLikeRust(t *testing.T) {
	source := newArchiveLoginSource()
	loginEntered := make(chan struct{}, 2)
	loginGate := make(chan bool, 2)
	client := connectArchiveLoginSource(t, source, func() bool {
		loginEntered <- struct{}{}
		return <-loginGate
	})

	archiveDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadArchive, json.RawMessage(`{"threadId":"thread-a"}`))
		archiveDone <- rpcErr
	}()
	waitForSignal(t, loginEntered, "first login check")

	readDone := make(chan *RPCError, 1)
	go func() {
		_, rpcErr := client.Request(context.Background(), appserver.MethodThreadTurnsList, json.RawMessage(`{"threadId":"thread-b","itemsView":"notLoaded"}`))
		readDone <- rpcErr
	}()
	waitForSignal(t, source.turnsStarted, "thread-b read starts")
	close(source.turnsRelease)
	if rpcErr := waitForSignal(t, readDone, "thread-b read completes"); rpcErr != nil {
		t.Fatalf("thread-b read = %#v", rpcErr)
	}

	// Complete the stale original check. The worker must start a fresh check
	// rather than reuse the stale true result.
	loginGate <- true
	waitForSignal(t, loginEntered, "recheck login start")
	assertNoSignal(t, source.archiveStarted, "archive dispatch before recheck result")
	loginGate <- true
	if got := waitForSignal(t, source.archiveStarted, "archive dispatch"); got != "thread-a" {
		t.Fatalf("archived thread = %q, want thread-a", got)
	}
	close(source.archiveRelease)
	if rpcErr := waitForSignal(t, archiveDone, "archive after stale check"); rpcErr != nil {
		t.Fatalf("archive = %#v", rpcErr)
	}
}
