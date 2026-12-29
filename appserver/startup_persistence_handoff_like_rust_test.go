package appserver

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"codex_go/session"
)

// Rust #70552: startup persistence must not hold the manager mutex while the
// writer acquisition is pending. Cancelling the waiter and startup leaves the
// acquisition owned by the handoff; cleanup waits for it before discarding the
// writer exactly once.
func TestCancelledStartupWaitsForPendingWriterBeforeDiscardingItLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	record := &session.Record{
		ID:        "thread-startup-handoff",
		SessionID: "thread-startup-handoff",
		Metadata:  session.Metadata{HistoryMode: string(ThreadHistoryPaginated)},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("store.Create() error = %v", err)
	}
	manager := NewThreadManager(nil)
	release := make(chan struct{})
	openStarted := make(chan struct{})
	openCalls := 0
	manager.openLiveThreadHook = func(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error) {
		openCalls++
		close(openStarted)
		<-release
		return session.OpenLiveThread(store, record, true)
	}

	ctx, cancel := context.WithCancel(context.Background())
	acquireDone := make(chan error, 1)
	go func() { acquireDone <- manager.RetainLiveThreadContext(ctx, store, record) }()
	<-openStarted

	// The acquisition is pending. Manager reads must not block on a held mutex.
	readDone := make(chan bool, 1)
	go func() { readDone <- manager.HasLiveThread(session.ThreadID(record.ID)) }()
	select {
	case live := <-readDone:
		if live {
			t.Fatal("pending startup was already visible as live")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("liveThreadsMu was held while the writer acquisition was pending")
	}

	// Cancel the waiter. The pending acquisition stays owned and cleanup starts
	// in the background.
	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if err := <-acquireDone; !errors.Is(err, context.Canceled) && err == nil {
		t.Fatalf("RetainLiveThreadContext() after cancel = %v, want cancellation", err)
	}
	if openCalls != 1 {
		t.Fatalf("writer acquisitions = %d, want 1", openCalls)
	}
	select {
	case <-waitCtx.Done():
		t.Fatal("cleanup abandoned the pending writer before release")
	case <-time.After(25 * time.Millisecond):
	}

	close(release)
	if err := manager.waitStartupCleanups(waitCtx); err != nil {
		t.Fatalf("waitStartupCleanups() error = %v", err)
	}
	if manager.HasLiveThread(session.ThreadID(record.ID)) {
		t.Fatal("cancelled startup was registered as live")
	}
	writer, err := session.NewStore(root).AcquireWriter(session.ThreadID(record.ID))
	if err != nil {
		t.Fatalf("writer was not released after cancelled-startup cleanup: %v", err)
	}
	_ = writer.Close()
}

func TestCancelledStartupWaitForWriterDoesNotBlockOtherThreadsLikeRust(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	first := &session.Record{ID: "thread-startup-first", SessionID: "thread-startup-first", Metadata: session.Metadata{HistoryMode: string(ThreadHistoryPaginated)}}
	second := &session.Record{ID: "thread-startup-second", SessionID: "thread-startup-second", Metadata: session.Metadata{HistoryMode: string(ThreadHistoryPaginated)}}
	for _, record := range []*session.Record{first, second} {
		if err := store.Create(record); err != nil {
			t.Fatalf("store.Create(%s) error = %v", session.ThreadID(record.ID), err)
		}
	}
	manager := NewThreadManager(nil)
	release := make(chan struct{})
	started := make(chan struct{})
	manager.openLiveThreadHook = func(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error) {
		if session.ThreadID(record.ID) == first.ID {
			close(started)
			<-release
		}
		return session.OpenLiveThread(store, record, true)
	}
	ctx, cancel := context.WithCancel(context.Background())
	acquireDone := make(chan error, 1)
	go func() { acquireDone <- manager.RetainLiveThreadContext(ctx, store, first) }()
	<-started
	cancel()
	if err := <-acquireDone; !errors.Is(err, context.Canceled) && err == nil {
		t.Fatalf("first startup after cancel = %v, want cancellation", err)
	}
	// A different thread must register immediately while the cancelled one's
	// acquisition is still pending.
	otherDone := make(chan error, 1)
	go func() { otherDone <- manager.RetainLiveThread(store, second) }()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatalf("other RetainLiveThread() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("independent thread startup waited on the cancelled pending writer")
	}
	close(release)
	if err := manager.waitStartupCleanups(context.Background()); err != nil {
		t.Fatalf("waitStartupCleanups() error = %v", err)
	}
	if err := manager.CloseLiveThreads(); err != nil {
		t.Fatalf("CloseLiveThreads() error = %v", err)
	}
}

// A transport connection context is propagated into thread/resume. Cancelling
// it for a cold paginated resume returns cancellation to the client while the
// cancelled startup cleanup still owns and later releases the pending writer.
func TestResumeRequestCancellationHandsOffPendingPersistenceLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	defer func() { _ = router.Close() }()
	router.threads.EnableProcessLiveThreadReuse()
	router.SetRequestTransport("stdio")

	// A cold resume reads the persisted snapshot before acquiring persistence.
	// Start from a real resumed thread so it is materialized, then cancel the
	// second cold resume at the writer acquisition.
	first := requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{HistoryMode: ThreadHistoryPaginated})
	initial := router.Handle(first)
	if initial.Error != nil {
		t.Fatalf("initial thread/start error = %+v", initial.Error)
	}
	threadID := initial.Result.(*ThreadStartResponse).Thread.ID
	if err := store.Save(&session.Record{
		ID:        session.ThreadID(threadID),
		SessionID: threadID,
		Metadata:  session.Metadata{HistoryMode: string(ThreadHistoryPaginated)},
		Items:     []session.Item{{ID: "seed", Type: "message", Role: "user", Text: "seed"}},
	}); err != nil {
		t.Fatalf("store.Save(seed) error = %v", err)
	}
	if err := router.threads.CloseLiveThreads(); err != nil {
		t.Fatalf("CloseLiveThreads(seed) error = %v", err)
	}

	release := make(chan struct{})
	started := make(chan struct{})
	var writerStarted chan struct{}
	router.threads.openLiveThreadHook = func(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error) {
		close(started)
		<-release
		guard, err := session.OpenLiveThread(store, record, true)
		if err == nil && writerStarted != nil {
			close(writerStarted)
		}
		return guard, err
	}

	req := requestWithParams(t, IntID(2), MethodThreadResume, ThreadResumeParams{
		ThreadID:     threadID,
		ExcludeTurns: true,
	})
	req.ConnectionID = "stdio"
	ctx, cancel := context.WithCancel(context.Background())
	replies := make(chan *Response, 1)
	go func() { replies <- router.HandleContext(ctx, req) }()
	<-started
	cancel()

	select {
	case resp := <-replies:
		if resp.Error == nil || resp.Error.Message == "" {
			t.Fatalf("thread/resume after cancellation = %#v, want an error", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("thread/resume did not return after its connection context was cancelled")
	}
	if router.threads.HasLiveThread(session.ThreadID(threadID)) {
		close(release)
		t.Fatal("cancelled resume registered a live thread")
	}
	// Cleanup is still waiting for the pending writer. The hook itself has not
	// completed, so no writer exists yet; once released, cleanup must acquire
	// and discard it rather than leak it.
	select {
	case <-time.After(25 * time.Millisecond):
	}
	writerStarted = make(chan struct{})
	close(release)
	select {
	case <-writerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("pending writer acquisition did not finish after release")
	}
	if err := router.threads.waitStartupCleanups(context.Background()); err != nil {
		t.Fatalf("waitStartupCleanups() error = %v", err)
	}
	writer, err := store.AcquireWriter(session.ThreadID(threadID))
	if err != nil {
		t.Fatalf("writer was not released after cancelled resume cleanup: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close() error = %v", err)
	}
}

// A real stdio EOF cancels the connection request scope before draining. A
// thread/start waiting for its writer acquisition therefore returns to the
// transport, marks no live thread, and the headless cleanup discards the writer
// only after that acquisition completes.
func TestStdioEOFHandsOffPendingStartupPersistenceLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), DefaultCWD: t.TempDir()})
	defer func() { _ = router.Close() }()
	router.SetRequestTransport("stdio")

	release := make(chan struct{})
	started := make(chan struct{})
	var startedID session.ThreadID
	var startedMu sync.Mutex
	router.threads.openLiveThreadHook = func(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error) {
		startedMu.Lock()
		startedID = record.ID
		startedMu.Unlock()
		close(started)
		<-release
		return session.OpenLiveThread(store, record, true)
	}

	stdinReader, stdinWriter := io.Pipe()
	stdout := &stdioTestBuffer{}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveJSONLineConnectionContext(router, context.Background(), stdinReader, stdout, nil)
	}()
	go func() {
		_, _ = stdinWriter.Write([]byte(
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"clientInfo":{"name":"stdio-cancel","version":"1.0.0"}}}` + "\n" +
				`{"jsonrpc":"2.0","id":1,"method":"thread/start","params":{}}` + "\n",
		))
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("thread/start did not reach persistence acquisition; output = %q", stdout.String())
	}
	if err := stdinWriter.Close(); err != nil {
		t.Fatalf("close stdin error = %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serve error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stdio drain waited for the pending writer acquisition instead of handing it off")
	}
	if router.threads.LiveThreadCount() != 0 {
		t.Fatalf("live thread count after cancelled startup = %d, want 0", router.threads.LiveThreadCount())
	}
	close(release)
	if err := router.threads.waitStartupCleanups(context.Background()); err != nil {
		t.Fatalf("waitStartupCleanups() error = %v", err)
	}
	startedMu.Lock()
	threadID := startedID
	startedMu.Unlock()
	if threadID == "" {
		t.Fatal("thread/start did not report its reserved thread ID")
	}
	// Cleanup has discarded the writer, so the same thread can be opened again.
	writer, err := store.AcquireWriter(threadID)
	if err != nil {
		t.Fatalf("AcquireWriter(%s) after cancelled startup cleanup error = %v", threadID, err)
	}
	_ = writer.Close()
}
