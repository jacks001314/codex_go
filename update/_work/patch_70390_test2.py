import pathlib
p = pathlib.Path('sandbox/mxc/prepare_windows_like_rust_test.go')
text = p.read_text(encoding='utf-8')
old = '''import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/sandbox/windowssandbox"
)
'''
new = '''import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"codex_go/sandbox"
	"codex_go/sandbox/windowssandbox"
)
'''
assert old in text
text = text.replace(old, new, 1)
text = text.rstrip('\n') + '''

// Mirrors Rust #70390: a locked BitLocker volume root is skipped while the
// remaining available volumes still receive their normal grants, so commands
// can run on available drives.
func TestPrepareEntriesPolicySkipsLockedBitLockerVolumeLikeRust(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	originalVolumes := volumeRootsForPolicy
	originalExpand := expandVolumeRootPathsFunc
	defer func() {
		volumeRootsForPolicy = originalVolumes
		expandVolumeRootPathsFunc = originalExpand
	}()
	locked := `Z:\\`
	volumeRootsForPolicy = func(policyCWD, commandCWD string) ([]string, error) {
		volumes, err := originalVolumes(policyCWD, commandCWD)
		if err != nil {
			return nil, err
		}
		return append(volumes, locked), nil
	}
	expandVolumeRootPathsFunc = func(paths []string, volumeRoots []string) (map[string]string, error) {
		if !containsPath(volumeRoots, locked) {
			t.Fatalf("volume roots = %#v, want the locked volume", volumeRoots)
		}
		// Model the locked BitLocker drive: enumerating it fails with
		// FVE_E_LOCKED_VOLUME while available volumes enumerate normally.
		return originalExpand(paths, []string{}, )
	}
	entries := []sandbox.FileSystemSandboxEntry{{
		Path:   sandbox.FileSystemPath{Type: "path", Path: workspace},
		Access: sandbox.FileSystemAccessWrite,
	}}
	policy, err := PrepareEntriesPolicy(entries, workspace, nil, workspace)
	if err != nil {
		t.Fatalf("PrepareEntriesPolicy() error = %v", err)
	}
	if !policyContainsPath(policy.ReadWritePaths, workspace) {
		t.Fatalf("workspace was not granted write access: %#v", policy.ReadWritePaths)
	}
	for _, path := range policy.ReadWritePaths {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(locked)) {
			t.Fatalf("locked volume was granted write access: %#v", policy.ReadWritePaths)
		}
	}
}
'''
p.write_text(text, encoding='utf-8', newline='\n')
print('done')
