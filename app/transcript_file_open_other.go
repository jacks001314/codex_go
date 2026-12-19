//go:build !unix && !windows

package app

import (
	"errors"
	"os"

	codextui "codex_go/tui"
)

func openTranscriptFileNoFollow(string) (*os.File, error) {
	return nil, errors.New("Desktop actions unavailable")
}
func validateTranscriptFilePathPlatform(string) error { return nil }
func validateTranscriptFileInfoPlatform(string, os.FileInfo, codextui.TerminalFileLinkAction) error {
	return nil
}
