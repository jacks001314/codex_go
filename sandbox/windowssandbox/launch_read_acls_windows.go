//go:build windows

package windowssandbox

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/windows"
)

const (
	launchReadAccessMask  = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE
	launchReadInheritance = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
)

// resolveLaunchReadACLSubjects is a seam for tests that cannot depend on the
// machine-wide sandbox users group existing.
var resolveLaunchReadACLSubjects = ResolveLaunchReadACLSubjects

// LaunchReadACLSubjects holds the principals a launch read grant targets
// (Rust `read_acl_subjects`).
type LaunchReadACLSubjects struct {
	SandboxGroupSID string
	RXSubjectSIDs   []string
}

// ResolveLaunchReadACLSubjects resolves the sandbox users group plus the
// well-known read principals the background helper uses.
func ResolveLaunchReadACLSubjects() (LaunchReadACLSubjects, error) {
	sandboxGroupSID, err := lookupSIDString(sandboxUsersGroupName)
	if err != nil {
		return LaunchReadACLSubjects{}, err
	}
	var subjects LaunchReadACLSubjects
	subjects.SandboxGroupSID = sandboxGroupSID
	for _, name := range []string{"Users", "Authenticated Users", "Everyone"} {
		sid, err := lookupSIDString(name)
		if err != nil {
			return LaunchReadACLSubjects{}, err
		}
		subjects.RXSubjectSIDs = append(subjects.RXSubjectSIDs, sid)
	}
	return subjects, nil
}

func lookupSIDString(name string) (string, error) {
	sid, _, _, err := windows.LookupSID("", name)
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}

// GrantReadACLsForLaunch mirrors Rust `setup_provisioning::grant_read_acls`
// called from launch setup with `fail_on_error = false` (#66296). A busy
// background helper no longer leaves the first command unable to read a private
// working directory: these grants are best effort and never hold up the launch.
// Only subject resolution and read failures propagate, exactly as the Rust
// call site's `?` does.
func GrantReadACLsForLaunch(readRoots []string, log io.Writer) error {
	if len(readRoots) == 0 {
		return nil
	}
	subjects, err := resolveLaunchReadACLSubjects()
	if err != nil {
		return err
	}
	refreshErrors := ApplyLaunchReadACLs(readRoots, subjects, log)
	if len(refreshErrors) > 0 {
		logLaunchReadACL(log, fmt.Sprintf("launch read ACL run completed with errors: %v", refreshErrors))
	}
	return nil
}

// ApplyLaunchReadACLs grants the sandbox users group read/execute on every root
// that does not already allow one of the read principals, and reports per-path
// failures without stopping (Rust #66296 keeps the helper's best-effort shape).
func ApplyLaunchReadACLs(readRoots []string, subjects LaunchReadACLSubjects, log io.Writer) []string {
	var refreshErrors []string
	for _, root := range readRoots {
		if _, err := os.Stat(root); err != nil {
			if os.IsNotExist(err) {
				logLaunchReadACL(log, fmt.Sprintf("read root %s missing; skipping", root))
				continue
			}
			message := fmt.Sprintf("read stat failed on %s: %v", root, err)
			refreshErrors = append(refreshErrors, message)
			logLaunchReadACL(log, message+"; continuing")
			continue
		}
		if launchReadMaskAllows(root, subjects.RXSubjectSIDs, log, &refreshErrors) {
			continue
		}
		if launchReadMaskAllows(root, []string{subjects.SandboxGroupSID}, log, &refreshErrors) {
			continue
		}
		logLaunchReadACL(log, fmt.Sprintf("granting read ACE to %s for sandbox users", root))
		request := ACLRequest{Path: root, SID: subjects.SandboxGroupSID, Mask: launchReadAccessMask}
		if err := EnsureAllowMaskACEsWithInheritance(request, launchReadInheritance); err != nil {
			message := fmt.Sprintf("grant read ACE failed on %s for sandbox_group: %v", root, err)
			refreshErrors = append(refreshErrors, message)
			logLaunchReadACL(log, message)
		}
	}
	return refreshErrors
}

func launchReadMaskAllows(root string, sids []string, log io.Writer, refreshErrors *[]string) bool {
	for _, sid := range sids {
		has, err := PathMaskAllows(ACLRequest{Path: root, SID: sid, Mask: launchReadAccessMask}, true)
		if err != nil {
			message := fmt.Sprintf("read mask check failed on %s: %v", root, err)
			*refreshErrors = append(*refreshErrors, message)
			logLaunchReadACL(log, message+"; continuing")
			continue
		}
		if has {
			return true
		}
	}
	return false
}

func logLaunchReadACL(log io.Writer, line string) {
	if log == nil {
		return
	}
	_, _ = fmt.Fprintln(log, line)
}
