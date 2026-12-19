//go:build windows

package app

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

func systemRootExecutable(name string) string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", name)
}

func openTranscriptFileDefault(path string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	dir, err := windows.UTF16PtrFromString(systemRootExecutable(""))
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, nil, dir, windows.SW_SHOWNORMAL)
}

func openTranscriptFileBrowser(path string) error {
	fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
	command := exec.Command(systemRootExecutable("rundll32.exe"), "url.dll,FileProtocolHandler", fileURL)
	command.Dir = filepath.Dir(systemRootExecutable(""))
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return command.Start()
}

func revealTranscriptFile(path string) error {
	command := exec.Command(systemRootExecutable("explorer.exe"), "/select,", path)
	command.Dir = filepath.Dir(systemRootExecutable(""))
	return command.Start()
}
