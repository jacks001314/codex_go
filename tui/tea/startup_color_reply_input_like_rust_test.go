package tea

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	codextui "codex_go/tui"
)

// Rust parity: #65159's PTY cases in
// codex-rs/tui/tests/suite/startup_color_replay_tests.rs and
// startup_idle_escape_tests.rs. Go withholds the ambiguous bytes from Bubble
// Tea's parser instead of extending a crossterm timeout, so these tests drive
// the same reader the probe installs and check what reaches the parser.

// stepReader hands the reader one chunk per Write, so a test decides exactly
// when the rest of a split reply arrives.
type stepReader struct {
	chunks chan []byte
	rest   []byte
	closed chan struct{}
	once   sync.Once
}

func newStepReader() *stepReader {
	return &stepReader{chunks: make(chan []byte, 8), closed: make(chan struct{})}
}

func (r *stepReader) send(data string) {
	r.chunks <- []byte(data)
}

// close releases a blocked Read so the parser goroutine can shut down.
func (r *stepReader) close() {
	r.once.Do(func() { close(r.closed) })
}

func (r *stepReader) Read(p []byte) (int, error) {
	if len(r.rest) == 0 {
		select {
		case chunk := <-r.chunks:
			r.rest = chunk
		case <-r.closed:
			return 0, io.EOF
		}
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

type readOutcome struct {
	data string
	err  error
}

func startRead(reader io.Reader) <-chan readOutcome {
	out := make(chan readOutcome, 1)
	go func() {
		buffer := make([]byte, 256)
		n, err := reader.Read(buffer)
		out <- readOutcome{data: string(buffer[:n]), err: err}
	}()
	return out
}

func awaitRead(t *testing.T, pending <-chan readOutcome, timeout time.Duration) readOutcome {
	t.Helper()
	select {
	case outcome := <-pending:
		return outcome
	case <-time.After(timeout):
		t.Fatal("input reader did not release the expected bytes")
		return readOutcome{}
	}
}

func TestStartupColorReplySplitAcrossHandoffIsHeldLikeRust(t *testing.T) {
	scripted := newStepReader()
	result := codextui.TerminalStartupProbeResult{
		Leftover:       []byte("before-color-\x1b]"),
		PendingReplies: codextui.PendingColorReplies{Background: true},
		RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
	}
	reader := newReplayInputReaderWithReplies(result.Leftover, scripted, result)

	// The typed prefix the probe already saw is replayed before anything else.
	if got := awaitRead(t, startRead(reader), 2*time.Second); got.data != "before-color-" {
		t.Fatalf("replayed prefix = %q, want the typed bytes only", got.data)
	}

	waiting := startRead(reader)
	select {
	case got := <-waiting:
		t.Fatalf("split reply prefix reached the parser: %q", got.data)
	case <-time.After(80 * time.Millisecond):
	}

	scripted.send("11;rgb:0000/0000/0000\x07after-color")
	got := awaitRead(t, waiting, 2*time.Second)
	want := "\x1b]11;rgb:0000/0000/0000\x07after-color"
	if got.data != want {
		t.Fatalf("continuation = %q, want %q", got.data, want)
	}
}

func TestStartupColorReplyStartedInLiveReaderIsHeldLikeRust(t *testing.T) {
	scripted := newStepReader()
	result := codextui.TerminalStartupProbeResult{
		PendingReplies: codextui.PendingColorReplies{Foreground: true, Background: true},
		RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
	}
	reader := newReplayInputReaderWithReplies(nil, scripted, result)

	scripted.send("\x1b")
	waiting := startRead(reader)
	select {
	case got := <-waiting:
		t.Fatalf("late reply prefix reached the parser: %q", got.data)
	case <-time.After(80 * time.Millisecond):
	}

	scripted.send("]10;rgb:ffff")
	select {
	case got := <-waiting:
		t.Fatalf("unterminated late reply reached the parser: %q", got.data)
	case <-time.After(80 * time.Millisecond):
	}

	scripted.send("\x07\x1b]11;rgb:0000\x1b\\after-color")
	got := awaitRead(t, waiting, 2*time.Second)
	want := "\x1b]10;rgb:ffff\x07\x1b]11;rgb:0000\x1b\\after-color"
	if got.data != want {
		t.Fatalf("late reply = %q, want %q", got.data, want)
	}
	if pending, _ := reader.(*replayInputReader).PendingColorReplies(); pending.Any() {
		t.Fatalf("answered replies stayed pending: %+v", pending)
	}
}

func TestStartupColorReplyIdleEscapeReleasesAtWindowLikeRust(t *testing.T) {
	scripted := newStepReader()
	result := codextui.TerminalStartupProbeResult{
		PendingReplies: codextui.PendingColorReplies{Background: true},
		RepliesCloseAt: time.Now().Add(250 * time.Millisecond),
	}
	reader := newReplayInputReaderWithReplies(nil, scripted, result)

	scripted.send("\x1b")
	waiting := startRead(reader)
	select {
	case got := <-waiting:
		t.Fatalf("idle escape released inside the reply window: %q", got.data)
	case <-time.After(120 * time.Millisecond):
	}

	// A terminal that never answers must not strand the Escape.
	got := awaitRead(t, waiting, 3*time.Second)
	if got.data != "\x1b" {
		t.Fatalf("expired window released %q, want the idle escape", got.data)
	}
}

func TestStartupColorReplyIdleEscapeKeepsLaterTypingLikeRust(t *testing.T) {
	scripted := newStepReader()
	result := codextui.TerminalStartupProbeResult{
		PendingReplies: codextui.PendingColorReplies{Background: true},
		RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
	}
	reader := newReplayInputReaderWithReplies(nil, scripted, result)

	scripted.send("\x1b")
	started := time.Now()
	waiting := startRead(reader)
	select {
	case got := <-waiting:
		t.Fatalf("idle escape resolved before the typing that disambiguates it: %q", got.data)
	case <-time.After(60 * time.Millisecond):
	}

	// "O" rules out a reply, so the Escape resolves as a key immediately instead
	// of waiting out the two-second window.
	scripted.send("Open")
	got := awaitRead(t, waiting, 2*time.Second)
	if got.data != "\x1bOpen" {
		t.Fatalf("idle escape with typing = %q, want the escape and later typing", got.data)
	}
	if elapsed := time.Since(started); elapsed >= codextui.ColorReplyWindow {
		t.Fatalf("typing waited out the reply window: %v", elapsed)
	}
}

func TestStartupColorReplyGateOnlyArmsForOutstandingRepliesLikeRust(t *testing.T) {
	scripted := newStepReader()
	answered := codextui.TerminalStartupProbeResult{
		Leftover:       []byte("x"),
		RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
	}
	reader := newReplayInputReaderWithReplies(answered.Leftover, scripted, answered)
	if pending, _ := reader.(*replayInputReader).PendingColorReplies(); pending.Any() {
		t.Fatalf("gate armed without outstanding replies: %+v", pending)
	}
	if got := awaitRead(t, startRead(reader), time.Second); got.data != "x" {
		t.Fatalf("replay without replies = %q, want the leftover bytes", got.data)
	}

	expired := codextui.TerminalStartupProbeResult{
		PendingReplies: codextui.PendingColorReplies{Foreground: true, Background: true},
		RepliesCloseAt: time.Now().Add(-time.Millisecond),
	}
	reader = newReplayInputReaderWithReplies(nil, newStepReader(), expired)
	if pending, _ := reader.(*replayInputReader).PendingColorReplies(); pending.Any() {
		t.Fatalf("gate armed after its window closed: %+v", pending)
	}
}

// TestStartupColorReplyNeverBecomesAKeyPressLikeRust runs the reader into the
// real Bubble Tea input parser: the failure #65159 fixed is a bogus key press
// followed by the reply payload leaking into the composer.
func TestStartupColorReplyNeverBecomesAKeyPressLikeRust(t *testing.T) {
	events, stop := streamTerminalEvents(t, func(scripted *stepReader) io.Reader {
		result := codextui.TerminalStartupProbeResult{
			Leftover:       []byte("before-color-\x1b]"),
			PendingReplies: codextui.PendingColorReplies{Background: true},
			RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
		}
		scripted.send("11;rgb:0000/0000/0000\x07after-color")
		return newReplayInputReaderWithReplies(result.Leftover, scripted, result)
	})
	defer stop()

	collected := drainTerminalEvents(events, 400*time.Millisecond)
	text, colored, escaped := summarizeTerminalEvents(collected)
	if escaped {
		t.Fatalf("startup reply prefix became an escape key press: %q", text)
	}
	if strings.Contains(text, ";rgb:") {
		t.Fatalf("reply payload leaked into the composer: %q", text)
	}
	if text != "before-color-after-color" {
		t.Fatalf("composer received %q, want the typed bytes in order", text)
	}
	if !colored {
		t.Fatal("late background reply never reached the palette")
	}
}

func TestStartupColorReplySplitByParserTimeoutStaysIntactLikeRust(t *testing.T) {
	events, stop := streamTerminalEvents(t, func(scripted *stepReader) io.Reader {
		result := codextui.TerminalStartupProbeResult{
			PendingReplies: codextui.PendingColorReplies{Foreground: true, Background: true},
			RepliesCloseAt: time.Now().Add(codextui.ColorReplyWindow),
		}
		reader := newReplayInputReaderWithReplies(nil, scripted, result)
		scripted.send("\x1b")
		time.Sleep(80 * time.Millisecond)
		scripted.send("]11;rgb:0000/0000/0000\x07typed")
		return reader
	})
	defer stop()

	collected := drainTerminalEvents(events, 400*time.Millisecond)
	text, colored, escaped := summarizeTerminalEvents(collected)
	if escaped {
		t.Fatalf("late reply prefix became an escape key press: %q", text)
	}
	if strings.Contains(text, ";rgb:") || text != "typed" {
		t.Fatalf("composer received %q, want only the typing", text)
	}
	if !colored {
		t.Fatal("late background reply never reached the palette")
	}
}

// streamTerminalEvents pipes a scripted reader into the parser Bubble Tea uses.
func streamTerminalEvents(t *testing.T, build func(*stepReader) io.Reader) (<-chan uv.Event, func()) {
	t.Helper()
	scripted := newStepReader()
	reader := build(scripted)
	terminal := uv.NewTerminalReader(reader, "")
	terminal.EscTimeout = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan uv.Event, 128)
	streamed := make(chan struct{})
	go func() {
		defer close(streamed)
		_ = terminal.StreamEvents(ctx, events)
	}()
	stop := func() {
		cancel()
		scripted.close()
		select {
		case <-streamed:
		case <-time.After(2 * time.Second):
			t.Error("input parser did not stop")
		}
	}
	return events, stop
}

func drainTerminalEvents(events <-chan uv.Event, wait time.Duration) []uv.Event {
	var collected []uv.Event
	deadline := time.After(wait)
	for {
		select {
		case event := <-events:
			collected = append(collected, event)
		case <-deadline:
			return collected
		}
	}
}

func summarizeTerminalEvents(events []uv.Event) (text string, colored bool, escaped bool) {
	var builder strings.Builder
	for _, event := range events {
		switch event := event.(type) {
		case uv.KeyPressEvent:
			if event.Code == uv.KeyEsc {
				escaped = true
			}
			builder.WriteString(event.Text)
		case uv.BackgroundColorEvent, uv.ForegroundColorEvent:
			colored = true
		}
	}
	return builder.String(), colored, escaped
}
