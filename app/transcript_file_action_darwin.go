//go:build darwin

package app

import (
	"net/url"
	"os/exec"
	"path/filepath"
)

func openTranscriptFileDefault(path string) error {
	return exec.Command("/usr/bin/open", "--", path).Start()
}
func openTranscriptFileBrowser(path string) error {
	u := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
	return exec.Command("/usr/bin/open", "--", u).Start()
}
func revealTranscriptFile(path string) error {
	return exec.Command("/usr/bin/open", "-R", "--", path).Start()
}
