//go:build linux

package app

import "errors"

// Rust uses zbus to pass an open descriptor to org.freedesktop.portal.OpenURI
// and keeps inotify watches until the portal response. Go currently has no
// D-Bus client dependency, so falling back to the sidebar reader is safer than
// launching a pathname through xdg-open after a TOCTOU gap.
func openTranscriptFileDefault(string) error {
	return errors.New("Desktop portal unavailable")
}
func openTranscriptFileBrowser(string) error {
	return errors.New("Desktop portal unavailable")
}
func revealTranscriptFile(string) error {
	return errors.New("Desktop portal unavailable")
}
