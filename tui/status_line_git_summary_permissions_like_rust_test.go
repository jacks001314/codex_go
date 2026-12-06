package tui

import (
	"context"
	"strings"
	"testing"
)

type statusSummaryRecordingRunner struct {
	commands []WorkspaceCommand
	outputs  map[string]WorkspaceCommandOutput
}

func (r *statusSummaryRecordingRunner) RunWorkspaceCommand(_ context.Context, command WorkspaceCommand) (WorkspaceCommandOutput, error) {
	r.commands = append(r.commands, command)
	if output, ok := r.outputs[strings.Join(command.Argv, " ")]; ok {
		return output, nil
	}
	return WorkspaceCommandOutput{ExitCode: 1}, nil
}

func TestStatusLineBranchChangesSkipPullRequestLookupLikeRust(t *testing.T) {
	runner := &statusSummaryRecordingRunner{outputs: map[string]WorkspaceCommandOutput{
		"git remote": {Stdout: "origin\n"},
		"git symbolic-ref refs/remotes/origin/HEAD":    {Stdout: "refs/remotes/origin/main\n"},
		"git merge-base HEAD refs/remotes/origin/main": {Stdout: "base\n"},
		"git diff --numstat base...HEAD":               {Stdout: "12\t3\tmain.go\n"},
	}}

	summary := ReadStatusLineGitSummary(context.Background(), runner, "/repo", SkipPullRequestLookup())
	if summary.PullRequest != nil || summary.BranchChangeStats == nil ||
		summary.BranchChangeStats.Additions != 12 || summary.BranchChangeStats.Deletions != 3 {
		t.Fatalf("summary = %#v", summary)
	}
	for _, command := range runner.commands {
		if command.Argv[0] == "gh" {
			t.Fatalf("branch-changes-only lookup ran gh: %#v", command)
		}
	}
}

func TestStatusLinePullRequestFallbackCarriesProfileLikeRust(t *testing.T) {
	runner := &statusSummaryRecordingRunner{outputs: map[string]WorkspaceCommandOutput{
		"gh pr view --json number,url,state": {ExitCode: 1},
		"git rev-parse HEAD":                 {Stdout: "head-sha\n"},
		"gh repo view --json nameWithOwner,parent": {
			Stdout: `{"nameWithOwner":"fork/repo","parent":{"nameWithOwner":"upstream/repo"}}`,
		},
		"gh api -H Accept: application/vnd.github+json repos/upstream/repo/commits/head-sha/pulls": {
			Stdout: `[{"number":42,"html_url":"https://example.test/pull/42","state":"open"}]`,
		},
	}}

	summary := ReadStatusLineGitSummary(context.Background(), runner, "/repo", ProfilePullRequestLookup(":danger-full-access"))
	if summary.PullRequest == nil || summary.PullRequest.Number != 42 {
		t.Fatalf("pull request = %#v", summary.PullRequest)
	}
	ghCount := 0
	for _, command := range runner.commands {
		if command.Argv[0] != "gh" {
			if command.PermissionProfile != "" {
				t.Fatalf("git command carried profile: %#v", command)
			}
			continue
		}
		ghCount++
		if command.PermissionProfile != ":danger-full-access" {
			t.Fatalf("gh profile = %q", command.PermissionProfile)
		}
		if value := command.Env["GIT_ALLOW_PROTOCOL"]; value == nil || *value != "" {
			t.Fatalf("GIT_ALLOW_PROTOCOL = %#v", value)
		}
	}
	if ghCount != 3 {
		t.Fatalf("gh command count = %d, want 3", ghCount)
	}
}
