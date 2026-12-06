package app

import (
	"context"

	"codex_go/appserverdaemon"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// interactiveLocalStatusLineGitSummaryReader resolves status-line Git metadata
// in the embedded session's workspace.
func interactiveLocalStatusLineGitSummaryReader() codextea.StatusLineGitSummaryReaderFunc {
	runner := codextui.LocalWorkspaceCommandRunner{}
	return func(cwd string, lookup codextui.PullRequestLookup) (codextui.StatusLineGitSummary, error) {
		return codextui.ReadStatusLineGitSummary(context.Background(), runner, cwd, lookup), nil
	}
}

// interactiveRemoteStatusLineGitSummaryReader resolves metadata through the
// attached local daemon. A fresh request client owns each summary read because
// the TUI request loop only retains the response it is currently awaiting.
func interactiveRemoteStatusLineGitSummaryReader(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.StatusLineGitSummaryReaderFunc {
	if !interactiveRemoteEndpointIsLocal(endpoint) {
		return nil
	}
	return func(cwd string, lookup codextui.PullRequestLookup) (codextui.StatusLineGitSummary, error) {
		runner := &remoteTUIDiffRunner{ctx: ctx, endpoint: endpoint}
		defer runner.close()
		return codextui.ReadStatusLineGitSummary(ctx, runner, cwd, lookup), nil
	}
}
