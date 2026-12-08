//go:build windows

package windowssandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// TestProfileRootsExcludeSensitiveChildrenLikeRust covers Rust #66345
// (profile_roots_exclude_sensitive_children): one resolver drops the profile
// itself and the configured exclusions for read and write roots alike.
func TestProfileRootsExcludeSensitiveChildrenLikeRust(t *testing.T) {
	tmp := t.TempDir()
	userProfile := filepath.Join(tmp, "user-profile")
	documents := filepath.Join(userProfile, "Documents")
	appData := filepath.Join(userProfile, "AppData")
	sshChild := filepath.Join(userProfile, ".ssh", "config")
	tshChild := filepath.Join(userProfile, ".tsh", "keys")
	otherRoot := filepath.Join(tmp, "other-root")
	for _, dir := range []string{documents, appData, sshChild, tshChild, otherRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}

	roots := ResolveProfileRootsFor([]string{documents, appData, sshChild, tshChild, otherRoot}, userProfile)
	if want := []string{otherRoot, appData, documents}; !reflect.DeepEqual(roots, want) {
		t.Fatalf("resolved roots = %#v, want %#v", roots, want)
	}
}

// TestProfileRootsExcludeSSHConfigDependenciesLikeRust covers Rust #66345
// (profile_roots_exclude_ssh_config_dependencies): exclusions are enforced on
// canonical paths, so a junction to an SSH identity directory is dropped too.
func TestProfileRootsExcludeSSHConfigDependenciesLikeRust(t *testing.T) {
	tmp := t.TempDir()
	userProfile := filepath.Join(tmp, "user-profile")
	documents := filepath.Join(userProfile, "Documents")
	sshDir := filepath.Join(userProfile, ".ssh")
	keyDir := filepath.Join(userProfile, ".keys")
	includeDir := filepath.Join(userProfile, ".included")
	otherRoot := filepath.Join(tmp, "other-root")
	for _, dir := range []string{documents, sshDir, keyDir, includeDir, otherRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	writeFile := func(path string, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFile(filepath.Join(sshDir, "config"), "IdentityFile ~/.keys/id_ed25519\nInclude ~/.included/config\n")
	writeFile(filepath.Join(keyDir, "id_ed25519"), "")
	writeFile(filepath.Join(includeDir, "config"), "User git\n")

	alias := filepath.Join(tmp, "alias")
	if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, keyDir).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v (%s)", err, output)
	}

	roots := ResolveProfileRootsFor(
		[]string{userProfile, filepath.Join(keyDir, "id_ed25519"), includeDir, alias, otherRoot},
		userProfile,
	)
	if want := []string{otherRoot, documents}; !reflect.DeepEqual(roots, want) {
		t.Fatalf("resolved roots = %#v, want %#v", roots, want)
	}
}

// TestProfileRootsKeepExpandedChildSpellingLikeRust covers Rust #66345
// (profile_roots_keep_the_expanded_child_spelling): deduplication keeps the
// spelling of the entries discovered while expanding the profile.
func TestProfileRootsKeepExpandedChildSpellingLikeRust(t *testing.T) {
	tmp := t.TempDir()
	userProfile := filepath.Join(tmp, "user-profile")
	documents := filepath.Join(userProfile, "Documents")
	local := filepath.Join(userProfile, ".local")
	otherRoot := filepath.Join(tmp, "other-root")
	for _, dir := range []string{documents, local, otherRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}

	alias := filepath.Join(userProfile, "DOCUMENTS")
	roots := ResolveProfileRootsFor([]string{alias, userProfile, documents, otherRoot}, userProfile)
	if want := []string{otherRoot, local, documents}; !reflect.DeepEqual(roots, want) {
		t.Fatalf("resolved roots = %#v, want %#v", roots, want)
	}
}
