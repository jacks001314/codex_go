package exec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"codex_go/gitutil"
)

func TestExecWorkspaceMetadataCollectsRustTurnSnapshot(t *testing.T) {
	requireExecGit(t)
	home := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	repo := t.TempDir()
	runExecGit(t, repo, "init", "-q")
	runExecGit(t, repo, "config", "user.email", "codex@example.invalid")
	runExecGit(t, repo, "config", "user.name", "Codex Test")
	runExecGit(t, repo, "remote", "add", "origin", "https://alice:secret@example.invalid/org/repo.git")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	runExecGit(t, repo, "add", "tracked.txt")
	runExecGit(t, repo, "commit", "-qm", "initial")
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	workspaces := execWorkspaceMetadata(context.Background(), filepath.Join(repo, "."))
	if len(workspaces) != 1 {
		t.Fatalf("workspaces = %#v, want one repository", workspaces)
	}
	workspace, ok := workspaces[repo]
	if !ok {
		t.Fatalf("workspace key = %#v, want %q", workspaces, repo)
	}
	if workspace.AssociatedRemoteURLs["origin"] != "https://example.invalid/org/repo.git" {
		t.Fatalf("remote urls = %#v", workspace.AssociatedRemoteURLs)
	}
	if workspace.LatestGitCommitHash == "" || workspace.HasChanges == nil || !*workspace.HasChanges {
		t.Fatalf("workspace = %#v, want HEAD and dirty state", workspace)
	}
}

func TestExecWorkspaceStatusMatchesIndependentHead(t *testing.T) {
	first := "1111111111111111111111111111111111111111"
	second := "2222222222222222222222222222222222222222"
	status := &gitutil.GitWorktreeStatus{HeadCommitHash: &first, HasChanges: true}
	if !execWorkspaceStatusMatchesHead(status, gitutil.GitHeadState{Kind: gitutil.GitHeadCommit, Commit: first}) {
		t.Fatal("matching HEAD was rejected")
	}
	if execWorkspaceStatusMatchesHead(status, gitutil.GitHeadState{Kind: gitutil.GitHeadCommit, Commit: second}) {
		t.Fatal("conflicting HEAD was accepted")
	}
	if execWorkspaceStatusMatchesHead(status, gitutil.GitHeadState{Kind: gitutil.GitHeadMissing}) {
		t.Fatal("committed status matched an unborn HEAD")
	}
}

func requireExecGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func runExecGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}
