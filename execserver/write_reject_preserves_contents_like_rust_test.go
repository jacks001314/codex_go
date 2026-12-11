package execserver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rust #66664 validates the opened destination before truncating it, so a
// rejected replacement write cannot destroy the existing file. A symlink leaf
// opened without following is the cross-platform way to reach that ordering.
func TestRejectedWritePreservesExistingContentsLikeRust(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "existing")
	link := filepath.Join(directory, "link")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := openRegularFileForWrite(link)
	if err == nil {
		t.Fatal("openRegularFileForWrite accepted a symlink leaf")
	}
	if contents, readErr := os.ReadFile(target); readErr != nil || string(contents) != "original" {
		t.Fatalf("target contents = %q (%v), want the original bytes", contents, readErr)
	}
	if writeErr := writeRegularFileContents(link, []byte("replacement"), false); writeErr == nil {
		t.Fatal("writeRegularFileContents accepted a symlink leaf without following it")
	}
	if contents, readErr := os.ReadFile(target); readErr != nil || string(contents) != "original" {
		t.Fatalf("target contents = %q (%v), want the original bytes after a rejected write", contents, readErr)
	}
}

// A replacement write that is allowed follows the leaf and truncates only after
// validation, so the replacement is the whole file.
func TestFollowedWriteReplacesContentsLikeRust(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "existing")
	link := filepath.Join(directory, "link")
	if err := os.WriteFile(target, []byte("original-with-a-long-tail"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := writeRegularFileContents(link, []byte("short"), true); err != nil {
		t.Fatalf("writeRegularFileContents(follow) error = %v", err)
	}
	if contents, err := os.ReadFile(target); err != nil || string(contents) != "short" {
		t.Fatalf("target contents = %q (%v), want the full replacement", contents, err)
	}
}

// Only FIFO destinations are rejected up front; a missing destination and a
// directory destination keep the previous behaviour.
func TestCopyDestinationFIFOCheckOnlyRejectsPipesLikeRust(t *testing.T) {
	directory := t.TempDir()
	if err := rejectCopyFIFODestination(filepath.Join(directory, "missing")); err != nil {
		t.Fatalf("missing destination error = %v, want nil", err)
	}
	if err := rejectCopyFIFODestination(directory); err != nil {
		t.Fatalf("directory destination error = %v, want nil", err)
	}
	if err := copyFile(directory, directory, 0o600); err == nil || errors.Is(err, os.ErrInvalid) && strings.Contains(err.Error(), "cannot copy a file into a FIFO") {
		t.Fatalf("copy(directory) error = %v, want a non-FIFO failure", err)
	}
}

// A destination that opens for writing but is not a regular file is rejected as
// invalid input, which is the check Rust #66664 moved ahead of truncation.
func TestWritableNonRegularDestinationIsRejectedLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name string
		open func(string) (*os.File, error)
	}{
		{"no-follow", openRegularFileForWrite},
		{"follow", openRegularFileForWriteFollowingSymlinks},
	} {
		file, err := testCase.open(os.DevNull)
		if file != nil {
			_ = file.Close()
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("%s open(%s) error = %v, want invalid input", testCase.name, os.DevNull, err)
		}
		if err == nil || !strings.Contains(err.Error(), "is not a file") {
			t.Fatalf("%s open(%s) error = %v, want the regular-file rejection", testCase.name, os.DevNull, err)
		}
	}
	if err := writeRegularFileContents(os.DevNull, []byte("x"), false); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("write to %s error = %v, want invalid input", os.DevNull, err)
	}
}
