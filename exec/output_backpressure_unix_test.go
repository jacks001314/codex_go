//go:build unix

package exec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestExecOutputKeepsLineIntactThroughFullPipe mirrors Rust #66219: a message
// larger than the pipe capacity still reaches the reader intact exactly once
// when the inherited output descriptor is non-blocking.
func TestExecOutputKeepsLineIntactThroughFullPipe(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer func() { _ = reader.Close() }()
	defer func() { _ = writer.Close() }()
	fd := int(writer.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatalf("SetNonblock() error = %v", err)
	}
	wrapped := WrapOutputBackpressure(context.Background(), writer)
	payload := bytes.Repeat([]byte("{\"type\":\"item.completed\"}\n"), 4096)
	if len(payload) <= 65536 {
		t.Fatalf("payload = %d bytes, want more than the pipe capacity", len(payload))
	}

	done := make(chan error, 1)
	go func() {
		_, writeErr := wrapped.Write(payload)
		done <- writeErr
	}()
	received := make(chan []byte, 1)
	go func() {
		buffer := make([]byte, 0, len(payload))
		chunk := make([]byte, 8192)
		for len(buffer) < len(payload) {
			n, readErr := reader.Read(chunk)
			if n > 0 {
				buffer = append(buffer, chunk[:n]...)
			}
			if readErr != nil {
				break
			}
		}
		received <- buffer
	}()

	select {
	case <-time.After(20 * time.Second):
		t.Fatal("blocked write never completed")
	case writeErr := <-done:
		if writeErr != nil {
			t.Fatalf("Write() error = %v", writeErr)
		}
	}
	select {
	case <-time.After(5 * time.Second):
		t.Fatal("reader never finished")
	case buffer := <-received:
		if !bytes.Equal(buffer, payload) {
			t.Fatalf("received %d bytes, want %d intact bytes", len(buffer), len(payload))
		}
	}
}

// TestExecOutputBackpressureStopsOnCancellation pins the interruptible wait: a
// cancelled run must stop waiting for a reader that never drains the pipe.
func TestExecOutputBackpressureStopsOnCancellation(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer func() { _ = reader.Close() }()
	defer func() { _ = writer.Close() }()
	fd := int(writer.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatalf("SetNonblock() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapped := WrapOutputBackpressure(ctx, writer)
	payload := bytes.Repeat([]byte("x"), 1<<20)

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := wrapped.Write(payload); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write() error = %v, want context.Canceled", err)
	}
}
