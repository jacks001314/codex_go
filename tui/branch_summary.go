package tui

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

// Rust parity: codex-rs/tui/src/branch_summary.rs.

type BranchSummary struct {
	Branch    string
	Additions int
	Deletions int
}

func (s BranchSummary) HasChanges() bool {
	return s.Additions != 0 || s.Deletions != 0
}

type GitBranchDiffStats struct {
	Additions uint64
	Deletions uint64
}

type StatusLineGitSummary struct {
	PullRequest       *StatusLinePullRequest
	BranchChangeStats *GitBranchDiffStats
}

type StatusLinePullRequest struct {
	Number uint64
	URL    string
}

type PullRequestLookupMode string

const (
	PullRequestLookupSkip          PullRequestLookupMode = "skip"
	PullRequestLookupDaemonDefault PullRequestLookupMode = "daemon-default"
	PullRequestLookupProfile       PullRequestLookupMode = "profile"
)

// PullRequestLookup controls whether gh runs and which session permission
// profile the command host must apply (Rust #65607).
type PullRequestLookup struct {
	Mode              PullRequestLookupMode
	PermissionProfile string
	// Context identifies the resolved permission snapshot. It is not sent to
	// gh; status controls use it only to reject superseded async results.
	Context string
}

func SkipPullRequestLookup() PullRequestLookup {
	return PullRequestLookup{Mode: PullRequestLookupSkip}
}

func DaemonDefaultPullRequestLookup() PullRequestLookup {
	return PullRequestLookup{Mode: PullRequestLookupDaemonDefault}
}

func ProfilePullRequestLookup(profile string) PullRequestLookup {
	return PullRequestLookup{Mode: PullRequestLookupProfile, PermissionProfile: strings.TrimSpace(profile)}
}

// ReadStatusLineGitSummary keeps branch stats independent from PR discovery:
// a skipped or policy-rejected gh lookup never suppresses local Git changes.
func ReadStatusLineGitSummary(ctx context.Context, runner WorkspaceCommandRunner, cwd string, lookup PullRequestLookup) StatusLineGitSummary {
	summary := StatusLineGitSummary{}
	if runner == nil || strings.TrimSpace(cwd) == "" {
		return summary
	}
	if stats, ok := statusLineBranchDiffStats(ctx, runner, cwd); ok {
		summary.BranchChangeStats = &stats
	}
	if pullRequest, ok := statusLineOpenPullRequest(ctx, runner, cwd, lookup); ok {
		summary.PullRequest = pullRequest
	}
	return summary
}

func statusLineOpenPullRequest(ctx context.Context, runner WorkspaceCommandRunner, cwd string, lookup PullRequestLookup) (*StatusLinePullRequest, bool) {
	if lookup.Mode == PullRequestLookupSkip {
		return nil, false
	}
	output, err := runStatusGH(ctx, runner, cwd, lookup, "pr", "view", "--json", "number,url,state")
	if err != nil {
		return nil, false
	}
	if output.Success() {
		if pullRequest, ok := PullRequestFromViewOutput(output.Stdout); ok {
			return pullRequest, true
		}
	}
	head, ok := runStatusGitStdout(ctx, runner, cwd, "rev-parse", "HEAD")
	if !ok {
		return nil, false
	}
	reposOutput, err := runStatusGH(ctx, runner, cwd, lookup, "repo", "view", "--json", "nameWithOwner,parent")
	if err != nil || !reposOutput.Success() {
		return nil, false
	}
	repos, ok := RepoSearchOrderFromOutput(reposOutput.Stdout)
	if !ok {
		return nil, false
	}
	for _, repo := range repos {
		endpoint := "repos/" + repo + "/commits/" + strings.TrimSpace(head) + "/pulls"
		apiOutput, apiErr := runStatusGH(ctx, runner, cwd, lookup, "api", "-H", "Accept: application/vnd.github+json", endpoint)
		if apiErr != nil || !apiOutput.Success() {
			continue
		}
		if pullRequest, found := PullRequestFromAPIOutput(apiOutput.Stdout); found {
			return pullRequest, true
		}
	}
	return nil, false
}

func statusLineBranchDiffStats(ctx context.Context, runner WorkspaceCommandRunner, cwd string) (GitBranchDiffStats, bool) {
	mergeRef := ""
	remotes, _ := runStatusGitStdout(ctx, runner, cwd, "remote")
	for _, remote := range OrderedGitRemotes(remotes) {
		if symbolic, ok := runStatusGitStdout(ctx, runner, cwd, "symbolic-ref", "refs/remotes/"+remote+"/HEAD"); ok {
			candidate := strings.TrimSpace(symbolic)
			if candidate != "" {
				mergeRef = candidate
				break
			}
		}
	}
	if mergeRef == "" {
		for _, candidate := range []string{"refs/heads/main", "refs/heads/master"} {
			output, err := runStatusGit(ctx, runner, cwd, "show-ref", "--verify", "--quiet", candidate)
			if err == nil && output.Success() {
				mergeRef = candidate
				break
			}
		}
	}
	if mergeRef == "" {
		return GitBranchDiffStats{}, false
	}
	base, ok := runStatusGitStdout(ctx, runner, cwd, "merge-base", "HEAD", mergeRef)
	if !ok {
		return GitBranchDiffStats{}, false
	}
	output, err := runStatusGit(ctx, runner, cwd, "diff", "--numstat", strings.TrimSpace(base)+"...HEAD")
	if err != nil || !output.Success() {
		return GitBranchDiffStats{}, false
	}
	return ParseGitNumstat(output.Stdout), true
}

func runStatusGitStdout(ctx context.Context, runner WorkspaceCommandRunner, cwd string, args ...string) (string, bool) {
	output, err := runStatusGit(ctx, runner, cwd, args...)
	return output.Stdout, err == nil && output.Success()
}

func runStatusGit(ctx context.Context, runner WorkspaceCommandRunner, cwd string, args ...string) (WorkspaceCommandOutput, error) {
	argv := append([]string{"git"}, args...)
	return runner.RunWorkspaceCommand(ctx, NewWorkspaceCommand(cwd, argv...))
}

func runStatusGH(ctx context.Context, runner WorkspaceCommandRunner, cwd string, lookup PullRequestLookup, args ...string) (WorkspaceCommandOutput, error) {
	argv := append([]string{"gh"}, args...)
	command := NewWorkspaceCommand(cwd, argv...).WithEnv("GH_PROMPT_DISABLED", "1").WithEnv("GIT_TERMINAL_PROMPT", "0")
	if lookup.Mode == PullRequestLookupProfile {
		command.PermissionProfile = strings.TrimSpace(lookup.PermissionProfile)
		command = command.WithEnv("GIT_ALLOW_PROTOCOL", "")
	}
	return runner.RunWorkspaceCommand(ctx, command)
}

type DefaultBranch struct {
	MergeRef string
}

func ParseGitNumstat(stdout string) GitBranchDiffStats {
	var stats GitBranchDiffStats
	for _, line := range strings.Split(stdout, "\n") {
		columns := strings.Split(line, "\t")
		if len(columns) < 2 {
			continue
		}
		stats.Additions += parseGitNumstatColumn(columns[0])
		stats.Deletions += parseGitNumstatColumn(columns[1])
	}
	return stats
}

func OrderedGitRemotes(stdout string) []string {
	remotes := []string{}
	for _, line := range strings.Split(stdout, "\n") {
		remote := strings.TrimSpace(line)
		if remote != "" {
			remotes = append(remotes, remote)
		}
	}
	for i, remote := range remotes {
		if remote == "origin" {
			copy(remotes[1:i+1], remotes[0:i])
			remotes[0] = "origin"
			break
		}
	}
	return remotes
}

func DefaultBranchFromSymbolicRefOutput(stdout string, remote string, refExists func(string) bool) (DefaultBranch, bool) {
	remote = strings.TrimSpace(remote)
	trimmed := strings.TrimSpace(stdout)
	prefix := "refs/remotes/" + remote + "/"
	if remote == "" || !strings.HasPrefix(trimmed, prefix) {
		return DefaultBranch{}, false
	}
	if refExists != nil && !refExists(trimmed) {
		return DefaultBranch{}, false
	}
	return DefaultBranch{MergeRef: trimmed}, true
}

func DefaultBranchFromRemoteShowOutput(stdout string, remote string, refExists func(string) bool) (DefaultBranch, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return DefaultBranch{}, false
	}
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "HEAD branch:")
		if !ok {
			continue
		}
		name := strings.TrimSpace(rest)
		if name == "" {
			continue
		}
		remoteRef := "refs/remotes/" + remote + "/" + name
		if refExists != nil && !refExists(remoteRef) {
			return DefaultBranch{}, false
		}
		return DefaultBranch{MergeRef: remoteRef}, true
	}
	return DefaultBranch{}, false
}

func DefaultBranchLocal(refExists func(string) bool) (DefaultBranch, bool) {
	for _, candidate := range []string{"main", "master"} {
		localRef := "refs/heads/" + candidate
		if refExists == nil || refExists(localRef) {
			return DefaultBranch{MergeRef: localRef}, true
		}
	}
	return DefaultBranch{}, false
}

func PullRequestFromViewOutput(stdout string) (*StatusLinePullRequest, bool) {
	var payload struct {
		Number uint64 `json:"number"`
		URL    string `json:"url"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		return nil, false
	}
	if !strings.EqualFold(payload.State, "open") {
		return nil, false
	}
	return &StatusLinePullRequest{Number: payload.Number, URL: payload.URL}, true
}

func PullRequestFromAPIOutput(stdout string) (*StatusLinePullRequest, bool) {
	var payload []struct {
		Number uint64 `json:"number"`
		URL    string `json:"html_url"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		return nil, false
	}
	for _, item := range payload {
		if strings.EqualFold(item.State, "open") {
			return &StatusLinePullRequest{Number: item.Number, URL: item.URL}, true
		}
	}
	return nil, false
}

func RepoSearchOrderFromOutput(stdout string) ([]string, bool) {
	var payload struct {
		NameWithOwner *string `json:"nameWithOwner"`
		Parent        *struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"parent"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		return nil, false
	}
	repos := []string{}
	if payload.Parent != nil && strings.TrimSpace(payload.Parent.NameWithOwner) != "" {
		repos = append(repos, strings.TrimSpace(payload.Parent.NameWithOwner))
	}
	if payload.NameWithOwner != nil {
		name := strings.TrimSpace(*payload.NameWithOwner)
		if name != "" && !stringSliceContains(repos, name) {
			repos = append(repos, name)
		}
	}
	if len(repos) == 0 {
		return nil, false
	}
	return repos, true
}

func parseGitNumstatColumn(value string) uint64 {
	parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func stringSliceContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
