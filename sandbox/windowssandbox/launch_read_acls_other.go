//go:build !windows

package windowssandbox

import "io"

// GrantReadACLsForLaunch is a no-op outside Windows; the Windows sandbox has no
// read ACL helper to synchronize with there (Rust #66296 is Windows-only).
func GrantReadACLsForLaunch(readRoots []string, log io.Writer) error {
	return nil
}
