package tea

import (
	"io"
	"time"

	"github.com/charmbracelet/x/term"

	codextui "codex_go/tui"
)

// replayInputReader serves the terminal bytes that the startup probe consumed
// before reading the TUI's real input, mirroring Rust's
// `crossterm::event::buffer_input(startup_replay_input(&buffer))`
// (codex-rs/tui/src/terminal_probe.rs). It keeps Bubble Tea's terminal setup
// intact by delegating Fd to the wrapped file, so raw mode and resize handling
// still target the real stdin.
//
// Rust #65159 additionally hands the probe's outstanding OSC 10/11 replies to
// the input parser so a delayed reply is not read as a key press. Bubble Tea owns
// the parser, so the reader withholds the ambiguous bytes instead and hands them
// on only once they disambiguate or the reply window closes.
type replayInputReader struct {
	pending []byte
	input   io.Reader
	// gate withholds a split color reply's leading Escape from the parser. It is
	// nil when the probe is not waiting for a reply, which keeps the plain
	// replay path free of timers and extra goroutines.
	gate *codextui.ColorReplyGate
	// buffered holds bytes read from input that the gate has not released.
	buffered []byte
	// released holds bytes the gate cleared for the parser.
	released []byte
	pump     *replayInputPump
}

var _ term.File = (*replayInputReader)(nil)

// newReplayInputReader returns input unchanged when the probe captured nothing.
func newReplayInputReader(pending []byte, input io.Reader) io.Reader {
	if len(pending) == 0 {
		return input
	}
	return &replayInputReader{pending: pending, input: input}
}

// newReplayInputReaderWithReplies also gates the outstanding color replies and
// their deadline (Rust #65159). Replayed bytes run through the gate too: a reply
// the probe only started lives in them.
func newReplayInputReaderWithReplies(pending []byte, input io.Reader, result codextui.TerminalStartupProbeResult) io.Reader {
	replies := result.PendingReplies
	open := replies.Any() && time.Now().Before(result.RepliesCloseAt)
	if len(pending) == 0 && !replies.Any() {
		return input
	}
	reader := &replayInputReader{pending: pending, input: input}
	if open {
		reader.gate = codextui.NewColorReplyGate(replies, result.RepliesCloseAt)
		reader.buffered = pending
		reader.pending = nil
	}
	return reader
}

// PendingColorReplies reports the startup color replies still outstanding and
// when their window closes. A closed window reports nothing: the reader stops
// withholding input at that instant.
func (r *replayInputReader) PendingColorReplies() (codextui.PendingColorReplies, time.Time) {
	if r == nil || r.gate == nil {
		return codextui.PendingColorReplies{}, time.Time{}
	}
	return r.gate.Pending(), r.gate.CloseAt()
}

// StartupReplayInput wraps input so bytes consumed by the startup probe are
// replayed first. Exported so launchers and tests can build the same reader the
// probe produces.
func StartupReplayInput(pending []byte, input io.Reader) io.Reader {
	return newReplayInputReader(pending, input)
}

// UnderlyingInput returns the terminal handle a startup-probe replay wrapper
// delegates to. Launch-time terminal checks must keep seeing the real handle:
// Rust decides whether to start the TUI from the raw `stdin.is_terminal()`
// before it installs the replayed input buffer, so a wrapper must not change
// that verdict.
func UnderlyingInput(input io.Reader) io.Reader {
	for {
		replayed, ok := input.(*replayInputReader)
		if !ok {
			return input
		}
		input = replayed.input
	}
}

func (r *replayInputReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.gate == nil {
		if len(r.pending) > 0 {
			n := copy(p, r.pending)
			r.pending = r.pending[n:]
			return n, nil
		}
		if r.input == nil {
			return 0, io.EOF
		}
		return r.input.Read(p)
	}
	for {
		if len(r.released) == 0 {
			release, _ := r.gate.Release(r.buffered, time.Now())
			if release > 0 {
				released := r.buffered[:release]
				r.buffered = r.buffered[release:]
				r.released = released
			}
		}
		if len(r.released) > 0 {
			n := copy(p, r.released)
			r.released = r.released[n:]
			return n, nil
		}
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
}

// fill waits for more terminal input, giving up early when the withheld bytes
// stop being viable at the reply deadline.
func (r *replayInputReader) fill() error {
	if r.input == nil {
		return io.EOF
	}
	if r.pump == nil {
		r.pump = startReplayInputPump(r.input)
	}
	if len(r.buffered) == 0 {
		r.buffered = nil
	}
	deadline := r.gate.CloseAt()
	if r.gate.Pending().Any() && time.Now().Before(deadline) {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case chunk, ok := <-r.pump.chunks:
			if !ok {
				return r.pump.outcome()
			}
			r.buffered = append(r.buffered, chunk...)
			return nil
		case <-timer.C:
			return nil
		}
	}
	chunk, ok := <-r.pump.chunks
	if !ok {
		return r.pump.outcome()
	}
	r.buffered = append(r.buffered, chunk...)
	return nil
}

const replayInputPumpChunkBytes = 4096

// replayInputPump reads the terminal on its own goroutine so a withheld reply
// prefix cannot block the deadline timer. Bubble Tea already reads through a
// cancelable pipe reader, so one more hop keeps the same blocking semantics.
type replayInputPump struct {
	chunks chan []byte
	err    error
}

func startReplayInputPump(input io.Reader) *replayInputPump {
	pump := &replayInputPump{chunks: make(chan []byte)}
	go func() {
		defer close(pump.chunks)
		buffer := make([]byte, replayInputPumpChunkBytes)
		for {
			n, err := input.Read(buffer)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buffer[:n])
				pump.chunks <- chunk
			}
			if err != nil {
				pump.err = err
				return
			}
		}
	}()
	return pump
}

func (p *replayInputPump) outcome() error {
	if p.err != nil {
		return p.err
	}
	return io.EOF
}

// Write forwards to the wrapped file; the TUI never writes to its input handle,
// so a non-writable input discards the bytes.
func (r *replayInputReader) Write(p []byte) (int, error) {
	if writer, ok := r.input.(io.Writer); ok {
		return writer.Write(p)
	}
	return len(p), nil
}

// Close intentionally leaves the caller-owned terminal open. Bubble Tea only
// needs this method so the wrapper preserves the terminal File interface.
func (r *replayInputReader) Close() error {
	return nil
}

func (r *replayInputReader) Fd() uintptr {
	if file, ok := r.input.(interface{ Fd() uintptr }); ok {
		return file.Fd()
	}
	return ^uintptr(0)
}
