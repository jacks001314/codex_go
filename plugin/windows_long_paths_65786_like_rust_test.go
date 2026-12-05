package plugin

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPluginGitCommandsEnableLongPathsOnWindowsLikeRust(t *testing.T) {
	args := []string{"reset", "--hard", "HEAD"}
	got := pluginGitCommandArgs(args)
	if runtime.GOOS == "windows" {
		want := []string{"-c", "core.longpaths=true", "reset", "--hard", "HEAD"}
		if !slices.Equal(got, want) {
			t.Fatalf("plugin Git args = %#v, want %#v", got, want)
		}
		return
	}
	if !slices.Equal(got, args) {
		t.Fatalf("plugin Git args = %#v, want unchanged %#v", got, args)
	}
}

func TestPluginGitRestoresAndCleansPathsLongerThanWindowsMAXPATHLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows core.longpaths behavior")
	}
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if err := runMarketplaceGit(&root, false, args...); err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
	}

	run("init", "--quiet")
	run("config", "core.longpaths", "true")
	nested := filepath.Join("plugins", strings.Repeat("a", 128), strings.Repeat("b", 128))
	dir := filepath.Join(root, nested)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tracked := filepath.Join(dir, "tracked")
	untracked := filepath.Join(dir, "untracked")
	if err := os.WriteFile(tracked, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "fixture")
	// The process-level override must win over a checkout that disables long paths.
	run("config", "core.longpaths", "false")
	if err := os.Remove(tracked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untracked, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	run("reset", "--hard", "HEAD")
	run("clean", "-fd")
	contents, err := os.ReadFile(tracked)
	if err != nil || string(contents) != "content" {
		t.Fatalf("restored tracked file = %q, error = %v", contents, err)
	}
	if _, err := os.Stat(untracked); !os.IsNotExist(err) {
		t.Fatalf("untracked long-path file still exists, stat error = %v", err)
	}
}
