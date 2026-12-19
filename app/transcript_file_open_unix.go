//go:build unix

package app

import (
	"os"

	"golang.org/x/sys/unix"

	codextui "codex_go/tui"
)

func openTranscriptFileNoFollow(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func validateTranscriptFilePathPlatform(string) error { return nil }
func validateTranscriptFileInfoPlatform(string, os.FileInfo, codextui.TerminalFileLinkAction) error {
	return nil
}
