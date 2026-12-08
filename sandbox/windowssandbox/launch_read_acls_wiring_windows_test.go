//go:build windows

package windowssandbox

import (
	"os"
	"strings"
	"testing"
)

// The launch path grants reads through the daily sandbox log entry point, so a
// busy background helper cannot leave the first command blind (Rust #66296).
func TestGrantLaunchReadACLsUsesTheDailySandboxLogLikeRust(t *testing.T) {
	root := t.TempDir()
	private := t.TempDir()
	sandboxDir := t.TempDir()

	original := resolveLaunchReadACLSubjects
	resolveLaunchReadACLSubjects = func() (LaunchReadACLSubjects, error) {
		return LaunchReadACLSubjects{SandboxGroupSID: testUsersSID, RXSubjectSIDs: []string{testAuthenticatedSID}}, nil
	}
	t.Cleanup(func() { resolveLaunchReadACLSubjects = original })

	subjects, err := resolveLaunchReadACLSubjects()
	if err != nil {
		t.Fatalf("resolver error = %v", err)
	}
	before, err := PathMaskAllows(ACLRequest{Path: private, SID: subjects.SandboxGroupSID, Mask: launchReadAccessMask}, true)
	if err != nil {
		t.Fatalf("PathMaskAllows(before) error = %v", err)
	}
	if before {
		t.Fatal("private root already allowed the sandbox group read")
	}

	if err := grantLaunchReadACLs(sandboxDir, []string{private, root}); err != nil {
		t.Fatalf("grantLaunchReadACLs() error = %v", err)
	}
	after, err := PathMaskAllows(ACLRequest{Path: private, SID: subjects.SandboxGroupSID, Mask: launchReadAccessMask}, true)
	if err != nil {
		t.Fatalf("PathMaskAllows(after) error = %v", err)
	}
	if !after {
		t.Fatal("launch read grant did not reach the private root")
	}

	logBytes, err := os.ReadFile(CurrentLogFilePathForBaseDir(sandboxDir))
	if err != nil {
		t.Fatalf("ReadFile(daily log) error = %v", err)
	}
	if !strings.Contains(string(logBytes), "granting read ACE") {
		t.Fatalf("daily sandbox log = %q, want the grant line", string(logBytes))
	}

	// No launch reads means no log churn.
	if err := grantLaunchReadACLs(sandboxDir, nil); err != nil {
		t.Fatalf("empty grantLaunchReadACLs() error = %v", err)
	}
}
