package appserver

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"
)

// TestPTYCommandRejectsInvalidWorkingDirectoryLikeRust pins Rust #65872: a PTY
// launch whose requested working directory is missing or malformed must fail
// instead of starting the command in the user's home directory.
func TestPTYCommandRejectsInvalidWorkingDirectoryLikeRust(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	cases := []struct {
		name string
		dir  string
	}{
		{"missing", filepath.Join(t.TempDir(), "gone")},
		{"embedded nul", filepath.Join(t.TempDir(), "bad\x00dir")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := osexec.CommandContext(context.Background(), self, "-test.run=^$")
			cmd.Dir = tc.dir
			process, handle, startErr := startPTYCommand(context.Background(), cmd, nil)
			if startErr == nil {
				if handle != nil {
					_ = handle.Cleanup()
				}
				if process != nil {
					_ = process.Kill()
				}
				t.Fatalf("PTY launch in %q succeeded, want an error", tc.dir)
			}
		})
	}
}
