//go:build !windows

package appserver

import "path/filepath"

// resolveRealPath resolves symlinks on platforms where Lstat reports them.
func resolveRealPath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
