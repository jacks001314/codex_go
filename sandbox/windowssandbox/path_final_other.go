//go:build !windows

package windowssandbox

import "errors"

// resolveFinalPath has no reparse points to follow outside Windows, so
// CanonicalizePath falls back to filepath.EvalSymlinks.
func resolveFinalPath(string) (string, error) {
	return "", errors.New("reparse point resolution is Windows-only")
}