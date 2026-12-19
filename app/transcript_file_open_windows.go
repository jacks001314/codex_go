//go:build windows

package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"golang.org/x/sys/windows"

	codextui "codex_go/tui"
)

func openTranscriptFileNoFollow(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

func validateTranscriptFilePathPlatform(path string) error {
	clean := filepath.Clean(path)
	if len(clean) < 3 || clean[1] != ':' || (clean[2] != '\\' && clean[2] != '/') {
		return errors.New("Desktop actions require a fixed local drive")
	}
	root, err := windows.UTF16PtrFromString(clean[:3])
	if err != nil {
		return err
	}
	if windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return errors.New("Desktop actions require a fixed local drive")
	}
	volume := filepath.VolumeName(clean)
	parts := strings.Split(strings.TrimPrefix(clean[len(volume):], `\`), `\`)
	current := volume + `\`
	for _, part := range parts {
		if part == "" {
			continue
		}
		if strings.ContainsAny(part, ":,\"") || strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") ||
			strings.ContainsFunc(part, unicode.IsControl) {
			return errors.New("Unsupported file name for desktop action")
		}
		current = filepath.Join(current, part)
		attributes, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(current))
		if err != nil {
			return err
		}
		if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return errors.New("Cannot open a reparse point")
		}
	}
	return nil
}

func validateTranscriptFileInfoPlatform(path string, info os.FileInfo, _ codextui.TerminalFileLinkAction) error {
	if info == nil || !info.Mode().IsRegular() {
		return errTranscriptFileChanged
	}
	attributes, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil {
		return err
	}
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errTranscriptFileChanged
	}
	return nil
}
