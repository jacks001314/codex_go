//go:build windows

package appserver

import (
	"golang.org/x/sys/windows"
)

// isDirectoryRedirect reports whether path is a reparse point (symlink or
// junction). Go's Lstat reports junctions as plain directories, while Rust's
// no-follow metadata flags them as symlinks, so both must be treated the same
// way here.
func isDirectoryRedirect(path string) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attributes, err := windows.GetFileAttributes(name)
	if err != nil {
		return false, err
	}
	return attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}
