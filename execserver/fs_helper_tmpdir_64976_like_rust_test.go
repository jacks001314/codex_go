package execserver

import (
	"strings"
	"testing"

	"codex_go/sandbox"
	"codex_go/utils"
)

// Rust #64976: a relative TMPDIR is resolved against the executor's cwd before
// the Linux fs helper starts at the filesystem root. The policy uses the
// resolved path while the helper keeps the original TMPDIR for scratch files.
func TestFSHelperResolvesRelativeTmpdirFromExecutorCWDLikeRust(t *testing.T) {
	tmpdir := t.TempDir()
	uri, err := utils.FromHostNativePath(tmpdir)
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	directories := []string{uri.String()}
	profile := tmpdirPermissionProfile(t)

	resolved, applied, err := resolveFSHelperRelativeTmpdir("linux", map[string]string{"TMPDIR": "cache"}, &FileSystemSandboxContext{}, profile, directories)
	if err != nil {
		t.Fatalf("resolveFSHelperRelativeTmpdir() error = %v", err)
	}
	if !applied {
		t.Fatal("expected the relative TMPDIR to be resolved")
	}
	if sandbox.HasTmpdirEntry(*resolved) {
		t.Fatal("resolved policy still carries a symbolic :tmpdir entry")
	}
	found := false
	for _, entry := range resolved.RuntimeFileSystemEntries() {
		if entry.Path.Type == "path" && entry.Path.Path == tmpdir && entry.Access == sandbox.FileSystemAccessWrite {
			found = true
		}
	}
	if !found {
		t.Fatalf("resolved policy = %#v, want a write entry for %s", resolved.RuntimeFileSystemEntries(), tmpdir)
	}
}

// A request whose temporary directories no longer match the executor is
// rejected instead of anchoring :tmpdir somewhere else.
func TestFSHelperRejectsStaleTemporaryDirectoriesLikeRust(t *testing.T) {
	tmpdir := t.TempDir()
	uri, err := utils.FromHostNativePath(tmpdir)
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	staleURI, err := utils.FromHostNativePath(t.TempDir())
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	_, _, err = resolveFSHelperRelativeTmpdir("linux", map[string]string{"TMPDIR": "cache"},
		&FileSystemSandboxContext{TemporaryDirectories: []string{staleURI.String()}}, tmpdirPermissionProfile(t), []string{uri.String()})
	if err == nil || !strings.Contains(err.Error(), "temporary directories do not match the executor") {
		t.Fatalf("error = %v, want the stale temporary-directory rejection", err)
	}
	_, _, err = resolveFSHelperRelativeTmpdir("linux", map[string]string{"TMPDIR": "cache"}, &FileSystemSandboxContext{}, tmpdirPermissionProfile(t), nil)
	if err == nil || !strings.Contains(err.Error(), "cannot resolve relative TMPDIR on the executor") {
		t.Fatalf("error = %v, want the unresolved TMPDIR rejection", err)
	}
}

// Only a relative TMPDIR with a :tmpdir rule on Linux needs rewriting.
func TestFSHelperKeepsTmpdirPolicyOtherwiseLikeRust(t *testing.T) {
	directories := []string{"file:///tmp/executor/cache"}
	for _, tc := range []struct {
		name    string
		goos    string
		tmpdir  string
		profile *sandbox.PermissionProfile
	}{
		{name: "darwin", goos: "darwin", tmpdir: "cache", profile: tmpdirPermissionProfile(t)},
		{name: "absolute TMPDIR", goos: "linux", tmpdir: t.TempDir(), profile: tmpdirPermissionProfile(t)},
		{name: "no :tmpdir rule", goos: "linux", tmpdir: "cache", profile: pointerTo(sandbox.ReadOnlyPermissionProfile())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, applied, err := resolveFSHelperRelativeTmpdir(tc.goos, map[string]string{"TMPDIR": tc.tmpdir}, &FileSystemSandboxContext{}, tc.profile, directories)
			if err != nil {
				t.Fatalf("resolveFSHelperRelativeTmpdir() error = %v", err)
			}
			if applied {
				t.Fatal("policy should not have been rewritten")
			}
			if resolved != tc.profile {
				t.Fatal("policy identity changed")
			}
		})
	}
}

func tmpdirPermissionProfile(t *testing.T) *sandbox.PermissionProfile {
	t.Helper()
	profile, err := sandbox.ParseRuntimePermissionProfileJSON(`{"type":"managed","network":"restricted","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"special","value":{"kind":"tmpdir"}},"access":"write"}]}}`)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	return profile
}

func pointerTo[T any](value T) *T {
	return &value
}
