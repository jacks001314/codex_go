package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// Rust parity: codex-rs/tui/src/sidebar_file.rs (#68987). A transcript click
// establishes file identity before handing the path to the desktop and checks
// it again immediately before launch. The guard file stays open through the
// handoff so the path cannot be replaced by a different object.
var errTranscriptFileChanged = errors.New("File changed. Reopen preview.")

var transcriptFileActionFor = codextui.TerminalFileLinkActionFor

type transcriptFileGuard struct {
	path string
	file *os.File
	info os.FileInfo
}

func openTranscriptFile(request codextea.TranscriptFileOpenRequest) error {
	if strings.TrimSpace(request.CWD) == "" {
		return errors.New("File previews require a workspace on the app-server host")
	}
	path, err := resolveRemotePreviewPath(request.Path, request.CWD)
	if err != nil {
		return err
	}
	if !nativeTranscriptPath(path) {
		return errors.New("File previews require a path on this host")
	}
	native := filepath.FromSlash(path)
	action, ok := transcriptFileActionFor(native, false)
	if !ok || action != request.Action {
		return errors.New("This file is not available for a desktop action")
	}
	guard, err := inspectTranscriptFile(native, request.Action)
	if err != nil {
		return err
	}
	defer guard.file.Close()
	if err := guard.verify(request.Action); err != nil {
		return err
	}
	return performTranscriptFileActionHook(guard.path, request.Action)
}

func nativeTranscriptPath(path string) bool {
	switch runtime.GOOS {
	case "windows":
		return filepath.IsAbs(path) && strings.HasPrefix(filepath.Clean(path), `\\`) == false
	case "darwin", "linux", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos", "aix":
		return strings.HasPrefix(path, "/")
	default:
		return filepath.IsAbs(path)
	}
}

func inspectTranscriptFile(path string, action codextui.TerminalFileLinkAction) (*transcriptFileGuard, error) {
	if err := validateTranscriptFilePath(path); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := validateTranscriptFileInfo(path, before, action); err != nil {
		return nil, err
	}
	file, err := openTranscriptFileNoFollow(path)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !os.SameFile(before, opened) {
		file.Close()
		return nil, errTranscriptFileChanged
	}
	if err := validateTranscriptFileInfo(path, opened, action); err != nil {
		file.Close()
		return nil, err
	}
	return &transcriptFileGuard{path: path, file: file, info: opened}, nil
}

func (g *transcriptFileGuard) verify(action codextui.TerminalFileLinkAction) error {
	if g == nil || g.file == nil || g.info == nil {
		return errTranscriptFileChanged
	}
	if err := validateTranscriptFilePath(g.path); err != nil {
		return err
	}
	current, err := os.Lstat(g.path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(g.info, current) {
		return errTranscriptFileChanged
	}
	if err := validateTranscriptFileInfo(g.path, current, action); err != nil {
		return err
	}
	opened, err := g.file.Stat()
	if err != nil || !os.SameFile(g.info, opened) || opened.Size() != g.info.Size() || !opened.ModTime().Equal(g.info.ModTime()) {
		return errTranscriptFileChanged
	}
	if err := verifyTranscriptParentPath(g.path); err != nil {
		return err
	}
	return nil
}

func verifyTranscriptParentPath(path string) error {
	parent := filepath.Dir(path)
	for {
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() {
			return errTranscriptFileChanged
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	return nil
}

func validateTranscriptFilePath(path string) error {
	if path == "" || strings.ContainsRune(path, '\x00') {
		return errors.New("Invalid file path")
	}
	name := filepath.Base(path)
	if strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("File name contains control characters")
	}
	return validateTranscriptFilePathPlatform(path)
}

func validateTranscriptFileInfo(path string, info os.FileInfo, action codextui.TerminalFileLinkAction) error {
	if info == nil || !info.Mode().IsRegular() {
		return errTranscriptFileChanged
	}
	if action != codextui.TerminalFileReveal && (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 != 0) {
		return errors.New("Cannot open executable files")
	}
	if strings.ContainsFunc(filepath.Base(path), unicode.IsControl) {
		return errors.New("File name contains control characters")
	}
	return validateTranscriptFileInfoPlatform(path, info, action)
}

var performTranscriptFileActionHook = performTranscriptFileAction

func performTranscriptFileAction(path string, action codextui.TerminalFileLinkAction) error {
	switch action {
	case codextui.TerminalFileOpenDefault:
		return openTranscriptFileDefault(path)
	case codextui.TerminalFileOpenBrowser:
		return openTranscriptFileBrowser(path)
	case codextui.TerminalFileReveal:
		return revealTranscriptFile(path)
	default:
		return errors.New("Desktop action unavailable")
	}
}
