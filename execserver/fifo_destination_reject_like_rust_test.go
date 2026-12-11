//go:build !windows

package execserver

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Rust #66664: writes and copies must reject a FIFO destination instead of
// waiting for a reader, in every write mode.
func TestFileWritesAndCopiesRejectFIFOWithoutBlockingLikeRust(t *testing.T) {
	directory := t.TempDir()
	fifo := filepath.Join(directory, "named-pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo() error = %v", err)
	}
	source := filepath.Join(directory, "source")
	if err := os.WriteFile(source, []byte("must not be copied"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	disabled := false
	write := func(followSymlinks *bool) error {
		_, err := writeFile(context.Background(), &FSWriteFileParams{
			Path:           fifo,
			DataBase64:     base64.StdEncoding.EncodeToString([]byte("must not be written")),
			FollowSymlinks: followSymlinks,
		})
		return err
	}
	copyOperation := func() error {
		return copyFile(source, fifo, 0o600)
	}
	for _, operation := range []struct {
		name string
		run  func() error
	}{
		{"no-follow write", func() error { return write(&disabled) }},
		{"write", func() error { return write(nil) }},
		{"copy", copyOperation},
	} {
		done := make(chan error, 1)
		go func(run func() error) { done <- run() }(operation.run)
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s accepted a FIFO destination", operation.name)
			}
			if operation.name == "copy" && !strings.Contains(err.Error(), "cannot copy a file into a FIFO") {
				t.Fatalf("%s error = %v, want the FIFO rejection", operation.name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s waited for a FIFO reader", operation.name)
		}
	}

	// With a reader present the open succeeds, so the rejection comes from the
	// regular-file validation and stays an invalid-input error.
	reader, err := os.OpenFile(fifo, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open FIFO reader: %v", err)
	}
	defer reader.Close()
	writeErr := write(nil)
	if writeErr == nil {
		t.Fatal("write accepted a FIFO with a reader")
	}
	if !errors.Is(writeErr, os.ErrInvalid) {
		t.Fatalf("write error = %v, want invalid input", writeErr)
	}
	info, err := os.Lstat(fifo)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO was replaced: %v %v", info, err)
	}
}
