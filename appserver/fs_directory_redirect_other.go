//go:build !windows

package appserver

import "os"

// isDirectoryRedirect reports whether path is a symlink.
func isDirectoryRedirect(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSymlink != 0, nil
}
