package exec

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"codex_go/codexapi"
	"codex_go/gitutil"
)

// execWorkspaceMetadata collects the Git snapshot Rust publishes in turn
// metadata for the repository containing cwd. HEAD, remotes, and status are
// independent observations, so collect them concurrently and only trust a
// status result whose HEAD agrees with the independent lookup.
func execWorkspaceMetadata(ctx context.Context, cwd string) map[string]codexapi.ClientWorkspaceMetadata {
	repoRoot, err := gitutil.DiscoverGitRoot(ctx, cwd)
	if err != nil || strings.TrimSpace(repoRoot) == "" {
		return nil
	}
	repoRoot = filepath.Clean(filepath.FromSlash(repoRoot))

	var (
		head    gitutil.GitHeadState
		remotes map[string]string
		status  *gitutil.GitWorktreeStatus
	)
	var group sync.WaitGroup
	group.Add(3)
	go func() {
		defer group.Done()
		head = gitutil.GetHeadState(ctx, cwd)
	}()
	go func() {
		defer group.Done()
		remotes = gitutil.GetGitRemoteURLsAssumeGitRepo(ctx, cwd)
	}()
	go func() {
		defer group.Done()
		status, _ = gitutil.GetWorktreeStatusInRepo(ctx, cwd, repoRoot)
	}()
	group.Wait()

	workspace := codexapi.ClientWorkspaceMetadata{AssociatedRemoteURLs: remotes}
	if head.Kind == gitutil.GitHeadCommit {
		workspace.LatestGitCommitHash = head.Commit
	}
	if status != nil && execWorkspaceStatusMatchesHead(status, head) {
		if workspace.LatestGitCommitHash == "" && status.HeadCommitHash != nil {
			workspace.LatestGitCommitHash = *status.HeadCommitHash
		}
		hasChanges := status.HasChanges
		workspace.HasChanges = &hasChanges
	}
	if len(workspace.AssociatedRemoteURLs) == 0 && workspace.LatestGitCommitHash == "" && workspace.HasChanges == nil {
		return nil
	}
	return map[string]codexapi.ClientWorkspaceMetadata{repoRoot: workspace}
}

func execWorkspaceStatusMatchesHead(status *gitutil.GitWorktreeStatus, head gitutil.GitHeadState) bool {
	if status == nil {
		return false
	}
	switch head.Kind {
	case gitutil.GitHeadCommit:
		return status.HeadCommitHash != nil && *status.HeadCommitHash == head.Commit
	case gitutil.GitHeadMissing:
		return status.HeadCommitHash == nil
	default:
		return true
	}
}
