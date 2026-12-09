//go:build windows

package gitutil

import (
	"errors"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

// TestStartGitTreeSuppressesConsoleWindowLikeRust pins the git tree spawn: the
// Job Object containment used to assign SysProcAttr outright, so `git` ran
// without CREATE_NO_WINDOW and every invocation popped a terminal window when
// the app server owned no console (Rust #48483). Containment and suppression
// must both be present.
func TestStartGitTreeSuppressesConsoleWindowLikeRust(t *testing.T) {
	respawn := func() *exec.Cmd { return exec.Command("cmd", "/c", "exit 0") }
	cmd := respawn()
	tree, err := startGitTree(cmd, respawn)
	if err != nil {
		t.Fatalf("startGitTree failed: %v", err)
	}
	defer tree.kill()

	flags := cmd.SysProcAttr.CreationFlags
	if flags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("creation flags = %#x, want CREATE_NO_WINDOW", flags)
	}
	if flags&windows.CREATE_SUSPENDED != 0 {
		t.Fatalf("creation flags = %#x, must not start suspended", flags)
	}
	if err := tree.wait(); err != nil {
		t.Fatalf("git tree wait failed: %v", err)
	}
}

// Mirrors Rust #66474: assignment failure keeps the original running child.
func TestStartGitTreeKeepsChildWhenAssignmentFailsLikeRust(t *testing.T) {
	original := assignGitProcessToJob
	assignGitProcessToJob = func(windows.Handle, windows.Handle) error {
		return errors.New("forced assignment failure")
	}
	defer func() { assignGitProcessToJob = original }()

	cmd := exec.Command("cmd", "/c", "echo background probe completed")
	tree, err := startGitTree(cmd, func() *exec.Cmd { return exec.Command("cmd", "/c", "exit 0") })
	if err != nil {
		t.Fatalf("startGitTree failed: %v", err)
	}
	if tree.job != 0 {
		t.Fatalf("job = %#x, want no containment", tree.job)
	}
	if tree.cmd != cmd {
		t.Fatal("assignment failure replaced the running child")
	}
	if err := tree.wait(); err != nil {
		t.Fatalf("git tree wait failed: %v", err)
	}
}
