package chatwidget

import (
	"testing"

	bottompane "codex_go/tui/bottom_pane"
)

func TestStatusLineGitSummaryContextRejectsSupersededResultLikeRust(t *testing.T) {
	state := NewStatusControlsState(StatusControlsRuntime{
		CWD:                      "/repo",
		ThreadID:                 "thread-a",
		PullRequestLookupMode:    "profile",
		PullRequestLookupProfile: "work",
	})
	result := state.SetupStatusLine([]bottompane.StatusLineItem{bottompane.StatusLinePullRequestNumber}, false)
	if !result.RequestGitSummary {
		t.Fatal("initial summary request missing")
	}

	state.Runtime.CWD = "/other"
	newer := state.RefreshStatusSurfaces()
	if !newer.RequestGitSummary || state.StatusLineGitSummaryCWD != "/other" || !state.StatusLineGitSummaryPending {
		t.Fatalf("new context = %#v state=%#v", newer, state)
	}
	if state.SetStatusLineGitSummaryForContext("/repo", "thread-a", "profile", "work", "", StatusLineGitSummary{
		PullRequest: &StatusLinePullRequest{Number: 7},
	}) {
		t.Fatal("superseded result was accepted")
	}
	if !state.StatusLineGitSummaryPending || state.StatusLineGitSummary != nil {
		t.Fatalf("superseded result cleared newer request: pending=%v summary=%#v", state.StatusLineGitSummaryPending, state.StatusLineGitSummary)
	}
}

func TestStatusLineGitSummaryContextTracksThreadAndProfileLikeRust(t *testing.T) {
	state := NewStatusControlsState(StatusControlsRuntime{
		CWD:                      "/repo",
		ThreadID:                 "thread-a",
		PullRequestLookupMode:    "profile",
		PullRequestLookupProfile: "work",
	})
	state.SetupStatusLine([]bottompane.StatusLineItem{bottompane.StatusLinePullRequestNumber}, false)
	if !state.SetStatusLineGitSummaryForContext("/repo", "thread-a", "profile", "work", "", StatusLineGitSummary{}) {
		t.Fatal("initial context result was rejected")
	}

	state.Runtime.ThreadID = "thread-b"
	if result := state.RefreshStatusSurfaces(); !result.RequestGitSummary {
		t.Fatal("thread change did not invalidate summary")
	}
	if state.SetStatusLineGitSummaryForContext("/repo", "thread-a", "profile", "work", "", StatusLineGitSummary{}) {
		t.Fatal("old thread result was accepted")
	}

	state.Runtime.PullRequestLookupProfile = "trusted"
	if result := state.RefreshStatusSurfaces(); !result.RequestGitSummary {
		t.Fatal("profile change did not invalidate summary")
	}
	if state.SetStatusLineGitSummaryForContext("/repo", "thread-b", "profile", "work", "", StatusLineGitSummary{}) {
		t.Fatal("old profile result was accepted")
	}
}

func TestStatusLineGitSummaryContextTracksReselectedProfilePermissionsLikeRust(t *testing.T) {
	state := NewStatusControlsState(StatusControlsRuntime{
		CWD:                      "/repo",
		ThreadID:                 "thread-a",
		PullRequestLookupMode:    "profile",
		PullRequestLookupProfile: "work",
		PullRequestLookupContext: "network-on",
	})
	state.SetupStatusLine([]bottompane.StatusLineItem{bottompane.StatusLinePullRequestNumber}, false)
	if !state.SetStatusLineGitSummaryForContext("/repo", "thread-a", "profile", "work", "network-on", StatusLineGitSummary{}) {
		t.Fatal("initial context result was rejected")
	}

	state.Runtime.PullRequestLookupContext = "network-off"
	if result := state.RefreshStatusSurfaces(); !result.RequestGitSummary {
		t.Fatal("reselected profile permissions did not invalidate summary")
	}
	if state.SetStatusLineGitSummaryForContext("/repo", "thread-a", "profile", "work", "network-on", StatusLineGitSummary{}) {
		t.Fatal("old permission snapshot result was accepted")
	}
}
