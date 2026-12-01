package plugin

import (
	"path/filepath"
	"runtime"
	"testing"
)

// Rust #64893 (core-plugins/src/plugin_bundle_archive_tests.rs
// `rejects_nested_drive_prefixes`): a nested drive prefix in a tar entry makes
// the Windows filesystem call replace the destination instead of nesting under
// the staging directory, so every component must be colon-free.
func TestBundleArchiveRejectsNestedDrivePrefixesLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive prefixes only escape the extraction root on Windows")
	}
	staging := filepath.Join(t.TempDir(), "staging")
	for _, entry := range []string{"package/C:../file", `package\d:\file`} {
		if _, err := checkedTarOutputPathForBundle(staging, entry); err == nil {
			t.Fatalf("entry %q was accepted", entry)
		}
	}
	// An ordinary nested entry still extracts under the destination.
	output, err := checkedTarOutputPathForBundle(staging, "package/plugin.json")
	if err != nil {
		t.Fatalf("ordinary entry rejected: %v", err)
	}
	if want := filepath.Join(staging, "package", "plugin.json"); output != want {
		t.Fatalf("output path = %q, want %q", output, want)
	}
}
