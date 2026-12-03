package app

import (
	"testing"

	"codex_go/appserver"
	"codex_go/cli"
	codextui "codex_go/tui"
)

// Rust #65236: a replacement session on a remote app server keeps the host's
// reviewer. The client only forwards a reviewer it selected at launch, so an
// unset client leaves the host's configured reviewer in charge, and an explicit
// launch selection still replaces it.
func TestRemoteReplacementSessionKeepsHostReviewerLikeRust(t *testing.T) {
	valuesFor := func(overrides ...string) map[string]any {
		t.Helper()
		values, err := remoteConfigValues(&cli.RootOptions{ConfigOverrides: overrides}, cli.SharedOptions{})
		if err != nil {
			t.Fatalf("remoteConfigValues(%v): %v", overrides, err)
		}
		return values
	}
	if values := valuesFor(); values["approvals_reviewer"] != nil {
		t.Fatalf("unset client forwarded a reviewer: %#v", values["approvals_reviewer"])
	}
	if values := valuesFor("approvals_reviewer=user"); values["approvals_reviewer"] != "user" {
		t.Fatalf("explicit launch reviewer = %#v, want user", values["approvals_reviewer"])
	}

	// The host reports "user" even though the client's own eligible default is
	// auto_review, and that answer becomes the session reviewer a replacement
	// session keeps.
	hostReviewer := "user"
	settings := remoteTUISettingsFromStartedThread(&appserver.ThreadStartResponse{
		Thread:            &appserver.Thread{ID: "thread-1"},
		ApprovalsReviewer: &hostReviewer,
	})
	if settings == nil {
		t.Fatal("started settings = nil")
	}
	if settings.ApprovalsReviewer != hostReviewer {
		t.Fatalf("session reviewer = %q, want %q", settings.ApprovalsReviewer, hostReviewer)
	}
	if got := remoteApprovalsReviewer(&codextui.State{ApprovalsReviewer: settings.ApprovalsReviewer}); got != hostReviewer {
		t.Fatalf("replacement session reviewer = %q, want %q", got, hostReviewer)
	}
}
