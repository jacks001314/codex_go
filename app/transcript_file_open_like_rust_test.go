package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

func TestOpenTranscriptFileRejectsReplacementBeforeLaunchLikeRust(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "report.pdf")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	action, ok := codextui.TerminalFileLinkActionFor(path, false)
	if !ok {
		t.Fatal("pdf was not classified")
	}
	guard, err := inspectTranscriptFile(path, action)
	if err != nil {
		t.Fatalf("inspectTranscriptFile() error = %v", err)
	}
	defer guard.file.Close()
	if err := os.Remove(path); err != nil {
		// Windows keeps the opened handle pinned, which is the stronger form
		// of the same guarantee; replace a sibling file is still a mismatch.
		if writeErr := os.WriteFile(path, []byte("replacement"), 0o644); writeErr == nil {
			if verifyErr := guard.verify(action); !errors.Is(verifyErr, errTranscriptFileChanged) {
				t.Fatalf("verify after replacement = %v, want %v", verifyErr, errTranscriptFileChanged)
			}
			return
		}
		t.Skipf("holding the file prevents replacement on this platform: %v", err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := guard.verify(action); !errors.Is(err, errTranscriptFileChanged) {
		t.Fatalf("verify after replacement = %v, want %v", err, errTranscriptFileChanged)
	}
}

func TestOpenTranscriptFileNameMustMatchActionLikeRust(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.md")
	if err := os.WriteFile(path, []byte("# notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := openTranscriptFile(codextea.TranscriptFileOpenRequest{
		ThreadID: "thread-a",
		CWD:      root,
		Path:     "notes.md",
		Action:   codextui.TerminalFileOpenDefault,
	})
	if err == nil {
		t.Fatal("source/Markdown action mismatch was accepted")
	}
}

func TestOpenTranscriptFileRejectsExecutableOpenLikeRust(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable permission bits do not exist on Windows")
	}
	root := t.TempDir()
	path := filepath.Join(root, "report.html")
	if err := os.WriteFile(path, []byte("<h1>report</h1>"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := inspectTranscriptFile(path, codextui.TerminalFileOpenBrowser)
	if err == nil {
		t.Fatal("executable HTML was accepted for desktop open")
	}
}

func TestOpenTranscriptFileSuccessInvokesAfterIdentityCheckLikeRust(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "report.pdf")
	if err := os.WriteFile(path, []byte("pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	previous := performTranscriptFileActionHook
	defer func() { performTranscriptFileActionHook = previous }()
	performTranscriptFileActionHook = func(got string, action codextui.TerminalFileLinkAction) error {
		called = true
		if got != path || action != codextui.TerminalFileOpenDefault {
			t.Fatalf("hook = %q, %q", got, action)
		}
		return nil
	}
	if err := openTranscriptFile(codextea.TranscriptFileOpenRequest{
		ThreadID: "thread-a",
		CWD:      root,
		Path:     "report.pdf",
		Action:   codextui.TerminalFileOpenDefault,
	}); err != nil {
		t.Fatalf("openTranscriptFile() error = %v", err)
	}
	if !called {
		t.Fatal("desktop action hook was not called")
	}
}

func TestOpenTranscriptFileRejectsReplacedParentLikeRust(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows denies renaming a directory while the file handle is pinned;
		// the Unix test exercises the replacement detection branch directly.
		t.Skip("holding the file prevents parent replacement on Windows")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "docs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "report.pdf")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	action, ok := codextui.TerminalFileLinkActionFor(path, false)
	if !ok {
		t.Fatal("pdf was not classified")
	}
	guard, err := inspectTranscriptFile(path, action)
	if err != nil {
		t.Fatalf("inspectTranscriptFile() error = %v", err)
	}
	defer guard.file.Close()
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := guard.verify(action); !errors.Is(err, errTranscriptFileChanged) {
		t.Fatalf("verify after parent replacement = %v, want %v", err, errTranscriptFileChanged)
	}
}
