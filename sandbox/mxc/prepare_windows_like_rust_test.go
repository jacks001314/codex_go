//go:build windows

package mxc

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"codex_go/sandbox/windowssandbox"
)

// Mirrors Rust #57985: only writable volume roots are expanded into their
// current children; read-only volume roots stay recursive on their own.
func TestOnlyWriteVolumeRootsExpandLikeRust(t *testing.T) {
	volume := t.TempDir()
	child := filepath.Join(volume, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	write, err := expandVolumeRootPaths([]string{volume}, []string{volume})
	if err != nil {
		t.Fatalf("expandVolumeRootPaths() error = %v", err)
	}
	if _, ok := write[canonicalKeyForTest(child)]; !ok {
		t.Fatalf("write expansion must include the child: %#v", write)
	}
	read := expandReadVolumeRoots([]string{volume})
	if len(read) != 1 {
		t.Fatalf("read roots must not be expanded: %#v", read)
	}
	if _, ok := read[canonicalKeyForTest(child)]; ok {
		t.Fatalf("read expansion must not include the child: %#v", read)
	}
}

func canonicalKeyForTest(path string) string {
	return windowssandbox.CanonicalPathKey(path)
}

// Mirrors Rust #57783: default reads keep local volumes and cwd shares but drop
// unrelated network shares without probing them.
func TestImplicitReadRootsExcludeUnrelatedSharesLikeRust(t *testing.T) {
	original := driveTypeOfRoot
	defer func() { driveTypeOfRoot = original }()
	driveTypeOfRoot = func(root string) uint32 {
		if root == `Z:\` {
			return driveRemote
		}
		return 3 // DRIVE_FIXED
	}
	roots := ImplicitReadRoots([]string{`C:\`, `Z:\`}, `C:\work`, `C:\work\repo`)
	if len(roots) != 1 || roots[0] != `C:\` {
		t.Fatalf("implicit roots = %#v, want only the local volume", roots)
	}
	roots = ImplicitReadRoots([]string{`C:\`, `Z:\`}, `Z:\share\project`, `Z:\share\project\repo`)
	if len(roots) != 2 {
		t.Fatalf("implicit roots for a cwd share = %#v", roots)
	}
}

// Mirrors Rust #58168: a deny path below missing directories gets its parents
// created while the denied path itself stays absent.
func TestDenyParentsAreCreatedLikeRust(t *testing.T) {
	root := t.TempDir()
	denied := filepath.Join(root, "missing", "parent", "secret")
	if err := ensureDenyParentDirectories([]string{denied}); err != nil {
		t.Fatalf("ensure deny parents: %v", err)
	}
	if info, err := os.Stat(filepath.Dir(denied)); err != nil || !info.IsDir() {
		t.Fatalf("deny parent was not created: %v", err)
	}
	if _, err := os.Stat(denied); !os.IsNotExist(err) {
		t.Fatalf("deny path itself must stay absent: %v", err)
	}
	for _, directory := range []string{filepath.Join(root, "missing"), filepath.Join(root, "missing", "parent")} {
		sentinel := filepath.Join(directory, ".chatgptcreated")
		contents, err := os.ReadFile(sentinel)
		if err != nil || len(contents) != 0 {
			t.Fatalf("sentinel %s = %q, %v; want empty", sentinel, contents, err)
		}
	}
	if err := ensureDenyParentDirectories([]string{`C:\`}); err != nil {
		t.Fatalf("volume-root deny path must be left alone: %v", err)
	}
}

func TestDenyParentSentinelPreservesExistingContentsLikeRust(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "existing")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(directory, ".chatgptcreated")
	if err := os.WriteFile(sentinel, []byte("preserve existing contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureDenyParentDirectories([]string{filepath.Join(directory, "secret")}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(sentinel)
	if err != nil || string(contents) != "preserve existing contents" {
		t.Fatalf("sentinel = %q, %v; want preserved contents", contents, err)
	}
}

func TestDenyParentRejectsReservedSentinelNameLikeRust(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	for _, name := range []string{".chatgptcreated", ".CHATGPTCREATED", ".chatgptcreated. "} {
		denied := filepath.Join(missing, name, "secret")
		err := ensureDenyParentDirectories([]string{denied})
		if err == nil || !strings.Contains(err.Error(), "reserved directory name .chatgptcreated") {
			t.Fatalf("error for %q = %v", name, err)
		}
		if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
			t.Fatalf("reserved name %q created a parent: %v", name, statErr)
		}
	}
}

// Mirrors Rust #70390: a locked BitLocker volume (FVE_E_LOCKED_VOLUME) is
// classified as an inaccessible volume, alongside the other unavailable-volume
// codes Windows reports for drive letters without readable media.
func TestInaccessibleVolumeClassifiesLockedBitLockerLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "locked bitlocker", err: syscall.Errno(0x80310000), want: true},
		{name: "bad netpath", err: windows.ERROR_BAD_NETPATH, want: true},
		{name: "connection unavail", err: windows.ERROR_CONNECTION_UNAVAIL, want: true},
		{name: "device not connected", err: windows.ERROR_DEVICE_NOT_CONNECTED, want: true},
		{name: "not ready", err: windows.ERROR_NOT_READY, want: true},
		{name: "no media in drive", err: windows.ERROR_NO_MEDIA_IN_DRIVE, want: true},
		{name: "unrecognized volume", err: windows.ERROR_UNRECOGNIZED_VOLUME, want: true},
		{name: "network unreachable", err: windows.ERROR_NETWORK_UNREACHABLE, want: true},
		{name: "host unreachable", err: windows.ERROR_HOST_UNREACHABLE, want: true},
		{name: "wrapped locked volume", err: &os.PathError{Op: "readdir", Path: `E:\`, Err: syscall.Errno(0x80310000)}, want: true},
		{name: "permission denied", err: os.ErrPermission, want: true},
		{name: "missing", err: os.ErrNotExist, want: true},
		{name: "io device error", err: windows.ERROR_DEVICE_HARDWARE_ERROR, want: false},
		{name: "nil", err: nil, want: false},
	} {
		if got := inaccessibleVolume(tc.err); got != tc.want {
			t.Fatalf("inaccessibleVolume(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Mirrors Rust #70390: an unavailable volume root (for example a locked
// BitLocker drive) is pruned and never fails policy preparation, while an
// available volume keeps its generated child grants.
func TestPruneUnavailableVolumeRootsLikeRust(t *testing.T) {
	available := t.TempDir()
	child := filepath.Join(available, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "locked-drive")
	write := pathSet{}
	write.add(available)
	write.add(missing)
	write.add(child)
	pruneUnavailableVolumeRoots(&write, []string{available, missing})
	if !write.has(available) {
		t.Fatalf("available volume was pruned: %#v", write.paths)
	}
	if !write.has(child) {
		t.Fatalf("ordinary child was pruned: %#v", write.paths)
	}
	if write.has(missing) {
		t.Fatalf("unavailable volume root was kept: %#v", write.paths)
	}
}

// Mirrors Rust #44289/#70390: expansion drops inaccessible volume roots
// instead of failing the whole policy, and still expands available volumes.
func TestExpandVolumeRootPathsSkipsUnavailableVolumeLikeRust(t *testing.T) {
	available := t.TempDir()
	child := filepath.Join(available, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "locked-drive")
	expanded, err := expandVolumeRootPaths(
		[]string{available, missing, child},
		[]string{available, missing},
	)
	if err != nil {
		t.Fatalf("expandVolumeRootPaths() error = %v", err)
	}
	if _, ok := expanded[canonicalKeyForTest(child)]; !ok {
		t.Fatalf("available volume children were not expanded: %#v", expanded)
	}
	if _, ok := expanded[canonicalKeyForTest(missing)]; ok {
		t.Fatalf("unavailable volume root kept a grant: %#v", expanded)
	}
}
