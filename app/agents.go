package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/session"
)

// runAgentsCommand mirrors Rust #39114 `codex agents`: open the agent command
// center against a local background app server, an embedded app server, or a
// server supplied with --remote, without creating a new session. On an
// interactive terminal the full-screen agents-overview dashboard
// (#39094/#39112) is opened; otherwise the active session list is rendered as a
// text overview.
func runAgentsCommand(ctx context.Context, opts *cli.AgentsOptions, root *cli.RootOptions, stdout, stderr io.Writer) error {
	return runAgentsCommandWithIO(ctx, opts, root, os.Stdin, stdout, stderr)
}

// agentsOverviewApproveForMe reports Rust #65563's `--approve-for-me` preset for
// the command center. Unlike the interactive launch, which scopes the preset to
// the initial conversation, the overview keeps it for every session it starts.
func agentsOverviewApproveForMe(root *cli.RootOptions, opts *cli.AgentsOptions) bool {
	if opts != nil && opts.Shared.ApproveForMe {
		return true
	}
	return root != nil && root.Shared.ApproveForMe
}

func runAgentsCommandWithIO(ctx context.Context, opts *cli.AgentsOptions, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	// Rust #70165: the overview uses the same launch-owned client preference
	// as the TUI, including the local daemon and embedded paths.
	pinInteractiveSearchMCPPreference(root)
	// Rust #58239: `codex agents` follows the normal daemon startup rules, so
	// --no-daemon (including the agents-only spelling) opens the command center
	// against an embedded app server. Only --remote conflicts: the target cannot
	// be both embedded and remote.
	noDaemon := interactiveRootNoDaemon(root, agentsSharedOptions(opts))
	if noDaemon {
		// Rust #58239 keeps the overview on a shared server: both spellings of
		// --no-daemon are rejected before any session or server work starts.
		return interactiveFatalExit(stderr, daemonNoDaemonWithAgents)
	}
	remoteRoot := &cli.RootOptions{}
	if root != nil {
		*remoteRoot = *root
	}
	cwdOverride := ""
	if opts != nil {
		if strings.TrimSpace(opts.Remote) != "" {
			remoteRoot.Remote = opts.Remote
		}
		if strings.TrimSpace(opts.RemoteAuthEnv) != "" {
			remoteRoot.RemoteAuthEnv = opts.RemoteAuthEnv
		}
		cwdOverride = strings.TrimSpace(opts.Cwd)
	}
	if strings.TrimSpace(remoteRoot.Remote) != "" || strings.TrimSpace(remoteRoot.RemoteAuthEnv) != "" {
		pinInteractiveSearchMCPPreference(remoteRoot)
		endpoint, err := resolveInteractiveRemoteEndpoint(remoteRoot)
		if err != nil {
			return err
		}
		if shouldRunInteractiveTUI(stdin, stdout) {
			client, err := openRemoteSessionClientWithRoot(ctx, endpoint, remoteRoot)
			if err != nil {
				return err
			}
			source := newRemoteAgentsDashboardSource(client, cwdOverride)
			source.approveForMe = agentsOverviewApproveForMe(root, opts)
			defer source.Close()
			// A remote workspace owns its sandbox and checkouts, so linked
			// worktree grouping stays off (Rust #43279).
			result, err := runAgentsDashboard(ctx, source, opts, stdin, stdout, interactiveKeymapConfig(remoteRoot), false)
			if err != nil {
				return err
			}
			return writeAgentsOpenedSession(ctx, result, endpoint, stdout)
		}
		return runRemoteAgentsOverview(ctx, endpoint, remoteRoot, stdout)
	}
	if shouldRunInteractiveTUI(stdin, stdout) {
		var source agentsDashboardSource
		if noDaemon {
			// Rust #58239: an embedded session owns its app server, so the
			// dashboard acts on this process's sessions instead of probing or
			// starting the shared daemon.
			embedded := newEmbeddedAgentsDashboardSource(newAgentsDashboardStore(), nil)
			embedded.approveForMe = agentsOverviewApproveForMe(root, opts)
			embedded.preferSearchMcp = effectiveSearchMCPPreference(root)
			source = embedded
		} else {
			var err error
			source, err = newAgentsDashboardSourceForLocal(ctx, root)
			if err != nil {
				return err
			}
		}
		defer source.Close()
		// Rust #54175: the retired `worktrees` flag no longer gates linked
		// checkout grouping, so the local dashboard always groups by repository.
		result, err := runAgentsDashboard(ctx, source, opts, stdin, stdout, interactiveKeymapConfig(root), true)
		if err != nil {
			return err
		}
		return writeAgentsOpenedSession(ctx, result, nil, stdout)
	}
	return runLocalAgentsOverview(stdout)
}

func runLocalAgentsOverview(stdout io.Writer) error {
	return runLocalAgentsOverviewWithStore(newAgentsDashboardStore(), stdout)
}

func runLocalAgentsOverviewWithStore(store *session.Store, stdout io.Writer) error {
	if store == nil {
		return errors.New("session store is nil")
	}
	records, err := listSessionsByArchived(store, false)
	if err != nil {
		return err
	}
	writeAgentsOverviewHeader(stdout)
	for i := range records {
		name := strings.TrimSpace(records[i].Title)
		if name == "" {
			name = strings.TrimSpace(string(records[i].ID))
		}
		updated := records[i].UpdatedAt.UTC().Format(time.RFC3339)
		writeAgentsOverviewRow(stdout, string(records[i].ID), name, strings.TrimSpace(records[i].Metadata.Source), updated)
	}
	return nil
}

func runRemoteAgentsOverview(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, stdout io.Writer) error {
	client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	params := remoteThreadListParams(&cli.SessionOptions{IncludeNonInteractive: true}, false, 100)
	var response appserver.ThreadListResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadList, params, &response); err != nil {
		return err
	}
	writeAgentsOverviewHeader(stdout)
	for i := range response.Data {
		writeAgentsOverviewRow(stdout, response.Data[i].ID, remoteThreadDisplayName(&response.Data[i]), remoteThreadSource(string(response.Data[i].Source)), remoteThreadUpdated(response.Data[i].UpdatedAt))
	}
	return nil
}

func writeAgentsOverviewHeader(stdout io.Writer) {
	fmt.Fprintln(stdout, "Active sessions:")
	fmt.Fprintf(stdout, "%-40s %-32s %-14s %s\n", "ID", "Name", "Source", "Updated")
}

func writeAgentsOverviewRow(stdout io.Writer, id string, name string, source string, updated string) {
	fmt.Fprintf(stdout, "%-40s %-32s %-14s %s\n", id, name, source, updated)
}

func remoteThreadSource(source string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return "unknown"
	}
	return source
}

func remoteThreadUpdated(updatedAt int64) string {
	return time.Unix(updatedAt, 0).UTC().Format(time.RFC3339)
}
