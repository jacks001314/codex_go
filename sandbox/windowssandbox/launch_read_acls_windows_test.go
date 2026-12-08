//go:build windows

package windowssandbox

import (
	"bytes"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/windows"
)

const (
	testUsersSID         = "S-1-5-32-545"
	testAuthenticatedSID = "S-1-5-11"
	testSystemSID        = "S-1-5-18"
)

// TestApplyLaunchReadACLsGrantsReadToSandboxGroupLikeRust ports Rust #66296:
// launch setup grants read/execute to the sandbox users group even when the
// background read ACL helper has not reached the path yet, and a path that
// already allows a read principal is left alone.
func TestApplyLaunchReadACLsGrantsReadToSandboxGroupLikeRust(t *testing.T) {
	root := t.TempDir()
	systemSID, err := windows.StringToSid(testSystemSID)
	if err != nil {
		t.Fatalf("StringToSid() error = %v", err)
	}
	entry := windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(systemSID),
		},
	}
	dacl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry}, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries() error = %v", err)
	}
	if err := setDACL(root, dacl); err != nil {
		t.Fatalf("setDACL() error = %v", err)
	}

	subjects := LaunchReadACLSubjects{
		SandboxGroupSID: testUsersSID,
		RXSubjectSIDs:   []string{testAuthenticatedSID},
	}
	before, err := PathMaskAllows(ACLRequest{Path: root, SID: subjects.SandboxGroupSID, Mask: launchReadAccessMask}, true)
	if err != nil {
		t.Fatalf("PathMaskAllows(before) error = %v", err)
	}
	if before {
		t.Fatal("private root already allowed the sandbox group read")
	}

	var log bytes.Buffer
	if failures := ApplyLaunchReadACLs([]string{root}, subjects, &log); len(failures) != 0 {
		t.Fatalf("ApplyLaunchReadACLs() failures = %#v, log = %s", failures, log.String())
	}
	after, err := PathMaskAllows(ACLRequest{Path: root, SID: subjects.SandboxGroupSID, Mask: launchReadAccessMask}, true)
	if err != nil {
		t.Fatalf("PathMaskAllows(after) error = %v", err)
	}
	if !after {
		t.Fatalf("launch read grant did not take effect, log = %s", log.String())
	}

	// A second run sees the existing grant and adds nothing.
	_, beforeSecond, err := fileDACL(root)
	if err != nil {
		t.Fatalf("fileDACL() error = %v", err)
	}
	if failures := ApplyLaunchReadACLs([]string{root}, subjects, &log); len(failures) != 0 {
		t.Fatalf("second ApplyLaunchReadACLs() failures = %#v", failures)
	}
	_, afterSecond, err := fileDACL(root)
	if err != nil {
		t.Fatalf("fileDACL() error = %v", err)
	}
	if beforeSecond != nil && afterSecond != nil {
		if got, want := afterSecond.AceCount, beforeSecond.AceCount; got != want {
			t.Fatalf("second run changed the DACL: %d ACEs, want %d", got, want)
		}
	}

	// A root that disappeared is skipped instead of failing the launch.
	if failures := ApplyLaunchReadACLs([]string{filepath.Join(root, "missing")}, subjects, &log); len(failures) != 0 {
		t.Fatalf("missing root failures = %#v", failures)
	}
	runtime.KeepAlive(systemSID)
	runtime.KeepAlive(entry)
}
