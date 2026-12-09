package prompt

// Mirrors Rust #66604: slow project-instruction discovery or reads used to
// exhaust a ten-second deadline and fail thread startup or a turn, so discovery
// and reads across the selected environments now share five minutes.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectInstructionsTimeoutMatchesRustLikeRust(t *testing.T) {
	if ProjectInstructionsTimeout != 5*time.Minute {
		t.Fatalf("ProjectInstructionsTimeout = %s, want five minutes (Rust #66604)", ProjectInstructionsTimeout)
	}
}

// The deadline message reports the timeout actually in force, so raising the
// shared budget also changes what a stalled load tells the user.
func TestStalledInstructionLoadReportsTheEffectiveDeadlineLikeRust(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	agentsPath := filepath.Join(root, "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	release := make(chan struct{})
	originalRead := instructionsReadFile
	instructionsReadFile = func(string) ([]byte, error) {
		<-release
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		instructionsReadFile = originalRead
		close(release)
	})

	_, err := LoadProjectInstructions(InstructionsLoadConfig{
		CWD:           root,
		MaxBytes:      4096,
		EnvironmentID: "local",
		Timeout:       2 * time.Second,
	})
	if err == nil {
		t.Fatal("LoadProjectInstructions() error = nil, want a deadline error")
	}
	if !strings.Contains(err.Error(), "Timed out after 2s reading `"+agentsPath+"`") {
		t.Fatalf("error = %q, want the deadline at the configured timeout", err)
	}
	if !strings.Contains(err.Error(), "Check file access, make any cloud files available offline, and try again.") {
		t.Fatalf("error = %q, want the file-access guidance", err)
	}
}
