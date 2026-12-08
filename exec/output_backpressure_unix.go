//go:build unix

package exec

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"codex_go/prompt"
)

// outputPollInterval bounds one wait for writability so a cancelled run cannot
// sit in the poll even when the reader never drains the pipe again.
const outputPollInterval = 100 * time.Millisecond

// WrapOutputBackpressure keeps a line intact when stdout or stderr is a
// non-blocking descriptor whose pipe is full (Rust #66219). A duplicated or
// inherited descriptor keeps O_NONBLOCK, so a partial write used to fail with
// EAGAIN and drop the rest of the line. The wrapper waits for the descriptor to
// become writable and resumes at the unwritten byte without changing the flag.
// Writers that are not *os.File, or that expose no descriptor, pass through.
func WrapOutputBackpressure(ctx context.Context, w io.Writer) io.Writer {
	file, ok := w.(*os.File)
	if !ok || file == nil {
		return w
	}
	conn, err := file.SyscallConn()
	if err != nil {
		return w
	}
	return &backpressureWriter{ctx: ctx, file: file, conn: conn}
}

// backpressureWriter retries the unwritten remainder of every write. The writes
// stay inside SyscallConn.Control so the descriptor is never switched to
// blocking mode, which Fd() would do and which would hide the backpressure.
type backpressureWriter struct {
	ctx  context.Context
	file *os.File
	conn syscallRawConn
}

// syscallRawConn narrows *os.File's RawConn to the one operation used here.
type syscallRawConn interface {
	Control(func(fd uintptr)) error
}

func (w *backpressureWriter) Write(p []byte) (int, error) {
	if w == nil || w.conn == nil {
		return w.file.Write(p)
	}
	written := 0
	var writeErr error
	ctrlErr := w.conn.Control(func(fd uintptr) {
		written, writeErr = writeWithBackpressure(w.ctx, int(fd), p)
	})
	if ctrlErr != nil {
		return written, ctrlErr
	}
	return written, writeErr
}

// writeWithBackpressure writes all of p, waiting for writability whenever the
// descriptor reports EAGAIN (Rust's write_line helper).
func writeWithBackpressure(ctx context.Context, fd int, p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if ctx != nil {
			select {
			case <-ctx.Done():
				return written, ctx.Err()
			default:
			}
		}
		n, err := unix.Write(fd, p[written:])
		written += n
		switch {
		case err == nil && n == 0:
			return written, io.ErrShortWrite
		case err == nil:
		case errors.Is(err, unix.EINTR):
		case errors.Is(err, unix.EAGAIN):
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			if _, pollErr := unix.Poll(fds, int(outputPollInterval/time.Millisecond)); pollErr != nil && !errors.Is(pollErr, unix.EINTR) {
				return written, pollErr
			}
		default:
			return written, err
		}
	}
	return written, nil
}

// IsTerminal keeps the process stream recognizable as a terminal so color and
// other TTY decisions still see the real descriptor.
func (w *backpressureWriter) IsTerminal() bool {
	if w == nil || w.file == nil {
		return false
	}
	return prompt.IsTerminalFile(w.file)
}

// Close releases the process stream. The wrapper never owns the descriptor, so
// the underlying file stays open for the rest of the process.
func (w *backpressureWriter) Close() error { return nil }
