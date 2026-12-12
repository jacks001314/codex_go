package execserver

// Gate for Rust #67263: the exec-server processes up to 32 requests per
// connection by default, so a long-running request no longer delays unrelated
// work on the same connection. `--concurrent-requests 1` still selects
// sequential dispatch for clients and tests that rely on it.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConcurrentRequestsDefaultLikeRust(t *testing.T) {
	if DefaultConcurrentRequests != 32 {
		t.Fatalf("DefaultConcurrentRequests = %d, want Rust's 32", DefaultConcurrentRequests)
	}
	server := NewServer()
	if got := server.concurrentRequestsLimit(); got != DefaultConcurrentRequests {
		t.Fatalf("default limit = %d, want %d", got, DefaultConcurrentRequests)
	}
	// A zero-value server (a session handoff or a test literal) keeps the CLI
	// default instead of falling back to one request at a time.
	if got := (&Server{}).concurrentRequestsLimit(); got != DefaultConcurrentRequests {
		t.Fatalf("zero-value limit = %d, want %d", got, DefaultConcurrentRequests)
	}
	server.SetConcurrentRequests(0)
	if got := server.concurrentRequestsLimit(); got != 1 {
		t.Fatalf("limit after SetConcurrentRequests(0) = %d, want 1", got)
	}
	server.SetConcurrentRequests(8)
	if got := server.concurrentRequestsLimit(); got != 8 {
		t.Fatalf("limit after SetConcurrentRequests(8) = %d, want 8", got)
	}
}

// stdioReplyLog collects complete reply lines without blocking the server, so a
// pipelined request can be answered while the test is still writing.
type stdioReplyLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *stdioReplyLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.Split(string(data), "\n")...)
	return len(data), nil
}

func (l *stdioReplyLog) nextReplyID(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		l.mu.Lock()
		for len(l.lines) > 0 {
			line := l.lines[0]
			l.lines = l.lines[1:]
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			var envelope struct {
				ID     *int   `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
				t.Fatalf("reply JSON error = %v: %s", err, trimmed)
			}
			if envelope.Method != "" || envelope.ID == nil {
				continue
			}
			l.mu.Unlock()
			return fmt.Sprint(*envelope.ID)
		}
		l.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for an exec-server reply")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stdioDispatchSession starts a server over in-memory pipes with the requested
// dispatch limit and returns a writer for pipelined requests, the reply log and
// a cleanup func.
func stdioDispatchSession(t *testing.T, limit int) (io.WriteCloser, *stdioReplyLog, func()) {
	t.Helper()
	server := NewServer()
	server.SetConcurrentRequests(limit)
	stdinReader, stdinWriter := io.Pipe()
	replies := &stdioReplyLog{}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(context.Background(), stdinReader, replies)
	}()
	cleanup := func() {
		_ = stdinWriter.Close()
		select {
		case <-serveDone:
		case <-time.After(10 * time.Second):
			t.Error("Serve() did not stop")
		}
	}
	return stdinWriter, replies, cleanup
}

// pipelinedDispatchInput is a start, a read that waits for that command's
// output, and an unrelated request that must not queue behind the read.
func pipelinedDispatchInput(t *testing.T, processID string) []string {
	t.Helper()
	shell, args := waitOutputCommand()
	argv := quote(shell)
	for _, arg := range args {
		argv += "," + quote(arg)
	}
	return []string{
		`{"id":1,"method":"initialize","params":{"clientName":"dispatch-test"}}`,
		`{"method":"initialized","params":{}}`,
		fmt.Sprintf(`{"id":2,"method":"process/start","params":{"processId":%q,"argv":[%s],"cwd":%s,"env":{},"tty":false,"pipeStdin":false}}`, processID, argv, quote(mustCurrentPathURI(t))),
		fmt.Sprintf(`{"id":3,"method":"process/read","params":{"processId":%q,"afterSeq":0,"waitMs":1500}}`, processID),
		`{"id":4,"method":"process/terminate","params":{"processId":"proc-missing"}}`,
	}
}

func writeDispatchLines(t *testing.T, writer io.Writer, lines []string) {
	t.Helper()
	if _, err := io.WriteString(writer, strings.Join(lines, "\n")+"\n"); err != nil {
		t.Fatalf("write pipelined requests error = %v", err)
	}
}

// TestConcurrentRequestDispatchReusesConnectionLikeRust pipelines a request
// behind a read that waits for output and expects the unrelated reply first:
// that is the behavior Rust enables by default in #67263.
func TestConcurrentRequestDispatchReusesConnectionLikeRust(t *testing.T) {
	writer, replies, cleanup := stdioDispatchSession(t, DefaultConcurrentRequests)
	defer cleanup()
	writeDispatchLines(t, writer, pipelinedDispatchInput(t, "proc-concurrent"))

	if id := replies.nextReplyID(t); id != "1" {
		t.Fatalf("first reply id = %s, want the initialize reply", id)
	}
	first := replies.nextReplyID(t)
	second := replies.nextReplyID(t)
	if first != "4" || second != "3" {
		t.Fatalf("reply order after start = %s,%s; want the unrelated request (4) to answer before the waiting read (3)", first, second)
	}
}

// TestConcurrentRequestsOneKeepsSequentialDispatchLikeRust checks the opt-out:
// with a limit of 1 every request waits for the previous one, which is what
// `--concurrent-requests 1` selects.
func TestConcurrentRequestsOneKeepsSequentialDispatchLikeRust(t *testing.T) {
	writer, replies, cleanup := stdioDispatchSession(t, 1)
	defer cleanup()
	writeDispatchLines(t, writer, pipelinedDispatchInput(t, "proc-sequential"))

	for _, want := range []string{"1", "2", "3", "4"} {
		if id := replies.nextReplyID(t); id != want {
			t.Fatalf("reply id = %s, want %s: sequential dispatch answers in arrival order", id, want)
		}
	}
}
