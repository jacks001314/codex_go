//go:build !windows

package rollout

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Rust #70646: on Unix, new rollout logs and session_index.jsonl are created
// with 0600 and new rollout directories with 0700 under umask 022, while
// reopening logs, appending entries, and removing session names leave existing
// permissions unchanged.
func TestRolloutSessionFilesArePrivateOnCreationLikeRust(t *testing.T) {
	const childEnv = "CODEX_GO_TEST_ROLLOUT_PERMISSIONS_CHILD"
	if os.Getenv(childEnv) == "" {
		// Use a subprocess so the fixed umask cannot affect other tests.
		command := exec.Command(
			"/bin/sh", "-c", `umask 022; exec "$@"`, "sh",
			os.Args[0], "-test.run=^TestRolloutSessionFilesArePrivateOnCreationLikeRust$", "-test.v",
		)
		command.Env = append(os.Environ(), childEnv+"=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("child test failed: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "--- PASS: TestRolloutSessionFilesArePrivateOnCreationLikeRust") {
			t.Fatalf("child test did not run:\n%s", output)
		}
		return
	}

	mode := func(path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		return info.Mode().Perm()
	}
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-1", Now: fixedTime()})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	rolloutPath := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := mode(rolloutPath); got != 0o600 {
		t.Fatalf("rollout mode = %o, want 600", got)
	}
	for directory := filepath.Dir(rolloutPath); directory != home; directory = filepath.Dir(directory) {
		if got := mode(directory); got != 0o700 {
			t.Fatalf("directory %s mode = %o, want 700", directory, got)
		}
	}

	sessions := filepath.Join(home, SessionsSubdir)
	if err := os.Chmod(sessions, 0o750); err != nil {
		t.Fatalf("chmod sessions: %v", err)
	}
	if err := os.Chmod(rolloutPath, 0o640); err != nil {
		t.Fatalf("chmod rollout: %v", err)
	}
	resumed, err := Resume(rolloutPath)
	if err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if err := resumed.AppendItem(Item{Type: "user_message", Data: map[string]any{"text": "again"}}); err != nil {
		t.Fatalf("AppendItem() error = %v", err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := mode(sessions); got != 0o750 {
		t.Fatalf("existing sessions mode = %o, want 750", got)
	}
	if got := mode(rolloutPath); got != 0o640 {
		t.Fatalf("existing rollout mode = %o, want 640", got)
	}

	second, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-2", Now: fixedTime()})
	if err != nil {
		t.Fatalf("NewRecorder() for second thread error = %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("Close() second error = %v", err)
	}
	if got := mode(sessions); got != 0o750 {
		t.Fatalf("sessions mode after second rollout = %o, want 750", got)
	}
	if got := mode(second.Path()); got != 0o600 {
		t.Fatalf("second rollout mode = %o, want 600", got)
	}

	indexPath := filepath.Join(home, SessionIndexFilename)
	if err := AppendThreadName(home, "thread-1", "kept"); err != nil {
		t.Fatalf("AppendThreadName() error = %v", err)
	}
	if got := mode(indexPath); got != 0o600 {
		t.Fatalf("session index mode = %o, want 600", got)
	}
	for _, existingMode := range []os.FileMode{0o600, 0o640} {
		if err := os.Chmod(indexPath, existingMode); err != nil {
			t.Fatalf("chmod index: %v", err)
		}
		if err := AppendThreadName(home, "thread-removed", "removed"); err != nil {
			t.Fatalf("AppendThreadName() error = %v", err)
		}
		if got := mode(indexPath); got != existingMode {
			t.Fatalf("session index mode after append = %o, want %o", got, existingMode)
		}
		if err := RemoveThreadNameEntries(home, "thread-removed"); err != nil {
			t.Fatalf("RemoveThreadNameEntries() error = %v", err)
		}
		if got := mode(indexPath); got != existingMode {
			t.Fatalf("session index mode after remove = %o, want %o", got, existingMode)
		}
	}
}
