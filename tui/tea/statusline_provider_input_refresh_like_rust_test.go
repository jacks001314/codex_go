package tea

import (
	"context"
	"errors"
	"testing"
	"time"
)

// compressStatuslineProviderRefreshClock shortens every Rust #65580 timing
// knob: the one-second refresh interval, the 300 ms input debounce, the
// five-second read deadline, and the retry delays.
func compressStatuslineProviderRefreshClock(t *testing.T, poll, debounce, deadline time.Duration, retries ...time.Duration) {
	t.Helper()
	pollBefore, debounceBefore := statuslineProviderPollInterval, statuslineProviderInputDebounce
	deadlineBefore, retriesBefore := statuslineProviderReadDeadline, statuslineProviderRetryDelays
	statuslineProviderPollInterval, statuslineProviderInputDebounce = poll, debounce
	statuslineProviderReadDeadline = deadline
	statuslineProviderRetryDelays = append([]time.Duration(nil), retries...)
	t.Cleanup(func() {
		statuslineProviderPollInterval, statuslineProviderInputDebounce = pollBefore, debounceBefore
		statuslineProviderReadDeadline, statuslineProviderRetryDelays = deadlineBefore, retriesBefore
	})
}

// statuslineProviderArmedDue reports the armed refresh instant under the
// reader's lock.
func statuslineProviderArmedDue(read *activeStatuslineProviderRead) time.Time {
	read.snapshotMu.Lock()
	defer read.snapshotMu.Unlock()
	return read.pollDue
}

// Rust #65580 recheck_statusline_input: a changed input arms a debounced
// refresh, and the periodic timer it replaced no longer starts a read.
func TestStatuslineProviderDebouncesInputChangesLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 5*time.Millisecond, time.Second, time.Millisecond, time.Millisecond)
	var snapshots []map[string]any
	model := statuslineProviderPollingModel(t,
		func(_ context.Context, request StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			snapshots = append(snapshots, request.Snapshot)
			return statuslineProviderContents(`"ready"`), nil
		})
	model.refreshStatusControls()
	if next := runProviderCmd(model, runProviderCmd(model, model.ensureProviderFooterCmd())); next == nil {
		t.Fatal("the successful read did not arm the periodic refresh")
	}
	read := model.statuslineProviderRead
	read.snapshotMu.Lock()
	periodicGeneration := read.pollGeneration
	read.snapshotMu.Unlock()

	model.rawOutput = true
	debounced := model.recheckStatuslineInputCmd()
	if debounced == nil {
		t.Fatal("a changed input did not arm a debounced refresh")
	}
	readCmd := runProviderCmd(model, debounced)
	if readCmd == nil {
		t.Fatal("the debounced refresh did not start a read")
	}
	runProviderCmd(model, readCmd)
	if len(snapshots) != 2 {
		t.Fatalf("reads = %d, want 2", len(snapshots))
	}
	if mode := statuslineSnapshotDisplayMode(t, snapshots[1]); mode != "raw" {
		t.Fatalf("debounced snapshot display mode = %#v, want raw", mode)
	}

	// The periodic tick armed before the change belongs to the older
	// generation, so it must not read again. Running the minute-long tick would
	// only block, so drive the message its generation would deliver.
	if next := model.applyStatuslineProviderPoll(statuslineProviderPollMsg{token: read.token, generation: periodicGeneration}); next != nil {
		t.Fatal("a superseded periodic refresh started another read")
	}
	if len(snapshots) != 2 {
		t.Fatalf("reads = %d, want the debounced refresh only", len(snapshots))
	}
}

// Rust #65580 keeps the periodic read as the ceiling: a change whose debounce
// lands after the refresh instant leaves the earlier periodic timer armed.
func TestStatuslineProviderPeriodicRefreshIsNotPostponedLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Second, 300*time.Millisecond, time.Second)
	newReader := func() (*activeStatuslineProviderRead, time.Time) {
		read := &activeStatuslineProviderRead{token: 7}
		base := time.Now()
		read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, base)
		read.noteReadCompleted(base)
		_ = read.scheduleRefresh(base.Add(statuslineProviderPollInterval))
		return read, base
	}

	read, base := newReader()
	early := base.Add(200 * time.Millisecond)
	if cmd := read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "raw"}}, early); cmd == nil {
		t.Fatal("a change before the periodic read did not re-arm it")
	}
	if due := statuslineProviderArmedDue(read); !due.Equal(early.Add(statuslineProviderInputDebounce)) {
		t.Fatalf("armed due = %s, want the debounced instant %s", due, early.Add(statuslineProviderInputDebounce))
	}

	// A change whose debounce lands after the last read's refresh instant keeps
	// the periodic timer instead of postponing it.
	read, base = newReader()
	late := base.Add(900 * time.Millisecond)
	if cmd := read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "raw"}}, late); cmd != nil {
		t.Fatal("a debounce after the periodic read re-armed a later refresh")
	}
	if due := statuslineProviderArmedDue(read); !due.Equal(base.Add(statuslineProviderPollInterval)) {
		t.Fatalf("armed due = %s, want the periodic instant %s", due, base.Add(statuslineProviderPollInterval))
	}
}

// Rust #65580 retries a timed-out read with the latest input, and the reply
// that arrives after the deadline is discarded.
func TestStatuslineProviderRetriesTimedOutReadWithLatestInputLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 0, 10*time.Millisecond, 60*time.Millisecond, 60*time.Millisecond)
	read := &activeStatuslineProviderRead{token: 9}
	read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, time.Now())
	var snapshots []map[string]any
	msg := readStatuslineProviderResource(context.Background(),
		func(_ context.Context, request StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			snapshots = append(snapshots, request.Snapshot)
			if len(snapshots) == 1 {
				read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "raw"}}, time.Now())
				time.Sleep(30 * time.Millisecond)
				return statuslineProviderContents(`"late"`), nil
			}
			return statuslineProviderContents(`"retried"`), nil
		},
		StatuslineProviderResourceRequest{ThreadID: "thread-provider", Server: "fixture"},
		read)
	if msg.err != nil {
		t.Fatalf("read error = %v", msg.err)
	}
	if len(snapshots) != 2 {
		t.Fatalf("attempts = %d, want the timeout and one retry", len(snapshots))
	}
	if mode := statuslineSnapshotDisplayMode(t, snapshots[1]); mode != "raw" {
		t.Fatalf("retry snapshot display mode = %#v, want the latest input", mode)
	}
	if len(msg.contents) != 1 || msg.contents[0].Text != `"retried"` {
		t.Fatalf("contents = %#v, want the retry reply", msg.contents)
	}
}

// Rust #65580 retries a timed-out read only if it returns during the delay.
func TestStatuslineProviderStopsWhenATimedOutReadReturnsTooLateLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 0, 10*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond)
	read := &activeStatuslineProviderRead{token: 11}
	read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, time.Now())
	attempts := 0
	msg := readStatuslineProviderResource(context.Background(),
		func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			attempts++
			time.Sleep(120 * time.Millisecond)
			return statuslineProviderContents(`"late"`), nil
		},
		StatuslineProviderResourceRequest{ThreadID: "thread-provider", Server: "fixture"},
		read)
	if !errors.Is(msg.err, errStatuslineProviderReadTimeout) {
		t.Fatalf("read error = %v, want the timeout", msg.err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want the hung read to stop the reader", attempts)
	}
}

// Rust #65580 retries an app-server rejection after one and then two seconds
// and stops once the retry budget is spent.
func TestStatuslineProviderGivesUpAfterRetryBudgetLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 0, time.Second, time.Millisecond, time.Millisecond)
	read := &activeStatuslineProviderRead{token: 13}
	read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, time.Now())
	attempts := 0
	msg := readStatuslineProviderResource(context.Background(),
		func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			attempts++
			return nil, NewStatuslineProviderRPCError(errors.New("provider rejected the read"))
		},
		StatuslineProviderResourceRequest{ThreadID: "thread-provider", Server: "fixture"},
		read)
	if attempts != 3 {
		t.Fatalf("attempts = %d, want the first attempt plus two retries", attempts)
	}
	var rejected *StatuslineProviderRPCError
	if !errors.As(msg.err, &rejected) {
		t.Fatalf("read error = %v, want the app-server rejection", msg.err)
	}
}

// Rust #65580 recovers a rejected read on the retry.
func TestStatuslineProviderRecoversFromRejectionLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 0, time.Second, time.Millisecond, time.Millisecond)
	read := &activeStatuslineProviderRead{token: 15}
	read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, time.Now())
	attempts := 0
	msg := readStatuslineProviderResource(context.Background(),
		func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			attempts++
			if attempts == 1 {
				return nil, NewStatuslineProviderRPCError(errors.New("provider rejected the read"))
			}
			return statuslineProviderContents(`"recovered"`), nil
		},
		StatuslineProviderResourceRequest{ThreadID: "thread-provider", Server: "fixture"},
		read)
	if msg.err != nil {
		t.Fatalf("read error = %v", msg.err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want one retry", attempts)
	}
	if len(msg.contents) != 1 || msg.contents[0].Text != `"recovered"` {
		t.Fatalf("contents = %#v, want the retried reply", msg.contents)
	}
}

// Rust #65580 Classification: a transport failure is not retried.
func TestStatuslineProviderTransportFailureIsNotRetriedLikeRust(t *testing.T) {
	compressStatuslineProviderRefreshClock(t, time.Minute, 0, time.Second, time.Millisecond, time.Millisecond)
	read := &activeStatuslineProviderRead{token: 17}
	read.noteSnapshot(map[string]any{"app": map[string]any{"display_mode": "standard"}}, time.Now())
	attempts := 0
	msg := readStatuslineProviderResource(context.Background(),
		func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error) {
			attempts++
			return nil, errors.New("connection reset")
		},
		StatuslineProviderResourceRequest{ThreadID: "thread-provider", Server: "fixture"},
		read)
	if msg.err == nil || attempts != 1 {
		t.Fatalf("attempts = %d error = %v, want one attempt and an error", attempts, msg.err)
	}
}
