//go:build !windows && !darwin && !linux

package app

import "errors"

func openTranscriptFileDefault(string) error { return errors.New("Desktop actions unavailable") }
func openTranscriptFileBrowser(string) error { return errors.New("Desktop actions unavailable") }
func revealTranscriptFile(string) error      { return errors.New("Desktop actions unavailable") }
