package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLoadProjectInstructionsTimesOutOnStalledReadLikeRust covers Rust #66435:
// a stalled read of a discovered project instruction file fails with the
// environment and path instead of hanging session startup.
func TestLoadProjectInstructionsTimesOutOnStalledReadLikeRust(t *testing.T) {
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

	started := time.Now()
	_, err := LoadProjectInstructions(InstructionsLoadConfig{
		CWD:           root,
		MaxBytes:      4096,
		EnvironmentID: "local",
		Timeout:       40 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("LoadProjectInstructions() error = nil, want a deadline error")
	}
	if !strings.Contains(err.Error(), "reading `"+agentsPath+"`") {
		t.Fatalf("error = %q, want the stalled instruction path", err)
	}
	if !strings.Contains(err.Error(), "in environment `local`") || !strings.Contains(err.Error(), "Timed out after ") {
		t.Fatalf("error = %q, want the environment and deadline text", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("LoadProjectInstructions() waited %s, want it to end at the deadline", elapsed)
	}
}

// TestLoadProjectInstructionsTimesOutOnStalledDiscoveryLikeRust covers the
// discovery half of Rust #66435: when the stall happens before any file is read,
// the error names the directory discovery started from.
func TestLoadProjectInstructionsTimesOutOnStalledDiscoveryLikeRust(t *testing.T) {
	root := t.TempDir()
	release := make(chan struct{})
	originalStat := instructionsStat
	instructionsStat = func(string) (os.FileInfo, error) {
		<-release
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		instructionsStat = originalStat
		close(release)
	})

	_, err := LoadProjectInstructions(InstructionsLoadConfig{
		CWD:      root,
		MaxBytes: 4096,
		Timeout:  40 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("LoadProjectInstructions() error = nil, want a deadline error")
	}
	if !strings.Contains(err.Error(), "looking for project instructions from `"+root+"`") {
		t.Fatalf("error = %q, want the discovery directory", err)
	}
	if !strings.Contains(err.Error(), "in environment `local`") {
		t.Fatalf("error = %q, want the default local environment label", err)
	}
}
