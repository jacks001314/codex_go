package app

import (
	"context"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
)

// Rust parity: codex-rs/tui/src/app_server_session/thread_list.rs
// `discovery_originators` (#65164).
//
// A hosted app-server can mix Cloud tasks with CLI sessions and GitHub code
// reviews, so TUI thread discovery asks only for the clients the desktop lists.
// Every other handle keeps the unfiltered listing, which is why this returns nil
// instead of an empty filter.

// hostedDiscoveryOriginators returns the originators the hosted backend is
// asked for (Rust #65164: `["codex_cloud", "codex_work_cca"]`). A fresh slice
// keeps callers from aliasing the shared list into request params.
func hostedDiscoveryOriginators() []string {
	return []string{"codex_cloud", "codex_work_cca"}
}

// discoveryOriginatorsForEndpoint reports the discovery allowlist for an opened
// endpoint, or nil when the connection is not the hosted Cloud backend.
func discoveryOriginatorsForEndpoint(endpoint *appserverdaemon.RemoteAppServerEndpoint) []string {
	if endpointAppServerTransport(endpoint) != appServerTransportCloud {
		return nil
	}
	return hostedDiscoveryOriginators()
}

// discoveryOriginatorsForClient is Rust's `discovery_originators(handle)`.
func discoveryOriginatorsForClient(client *remoteAppServerTUIClient) []string {
	if client == nil {
		return nil
	}
	return discoveryOriginatorsForEndpoint(client.endpoint)
}

// discoverThreads is Rust's `AppServerSession::discover_threads`: discovery
// stamps the hosted allowlist onto the request itself, so pinned sections,
// overview pages, mention search, the resume picker and the latest-session
// lookup cannot drift from one another. Rust assigns the field rather than
// merging, so a caller's own filter never survives.
func (c *remoteAppServerTUIClient) discoverThreads(ctx context.Context, params appserver.ThreadListParams) (*appserver.ThreadListResponse, error) {
	params.Originators = discoveryOriginatorsForClient(c)
	return remoteThreadListWithCwdFallback(ctx, c, params)
}
