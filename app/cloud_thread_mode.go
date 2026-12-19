package app

import (
	"errors"
	"strings"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
)

// Rust #57267: codex-rs/tui/src/app_server_session.rs:361 ThreadParamsMode names
// the transport that owns a conversation's execution settings. The transport,
// not a CLI flag or a URL heuristic, selects the mode.
type ThreadParamsMode int

const (
	// ThreadParamsModeEmbedded runs the app server in this installation (Rust
	// AppServerTarget::Embedded and LocalDaemon). The client may send its
	// configured settings as request overrides.
	ThreadParamsModeEmbedded ThreadParamsMode = iota
	// ThreadParamsModeRemote talks to an app server on another host
	// (AppServerTarget::Remote). The client still owns the request overrides.
	ThreadParamsModeRemote
	// ThreadParamsModeCloud is a native hosted session: the server owns the
	// execution settings and the workspace.
	ThreadParamsModeCloud
)

func (m ThreadParamsMode) String() string {
	switch m {
	case ThreadParamsModeEmbedded:
		return "embedded"
	case ThreadParamsModeRemote:
		return "remote"
	case ThreadParamsModeCloud:
		return "cloud"
	default:
		return "unknown"
	}
}

// ThreadSettingsOwner mirrors Rust thread_settings_owner
// (app_server_session.rs:368): it identifies which side supplies execution
// settings for a conversation.
type ThreadSettingsOwner int

const (
	// ThreadSettingsOwnerClient lets the client send configured settings as
	// request overrides.
	ThreadSettingsOwnerClient ThreadSettingsOwner = iota
	// ThreadSettingsOwnerServer retains the server's settings unless they change
	// through a dedicated API.
	ThreadSettingsOwnerServer
)

// SettingsOwner mirrors Rust ThreadParamsMode::settings_owner
// (app_server_session.rs:388-394).
func (m ThreadParamsMode) SettingsOwner() ThreadSettingsOwner {
	if m == ThreadParamsModeCloud {
		return ThreadSettingsOwnerServer
	}
	return ThreadSettingsOwnerClient
}

// UsesRemoteWorkspace mirrors Rust uses_remote_workspace
// (app_server_session.rs:692): the workspace lives on the server, so client
// config paths must not be forwarded.
func (m ThreadParamsMode) UsesRemoteWorkspace() bool {
	return m == ThreadParamsModeRemote || m == ThreadParamsModeCloud
}

// cloudSideChatForkUnavailableMessage is the exact Rust bail text when a Cloud
// conversation is forked as a side chat (Rust #69107 fork_thread).
const cloudSideChatForkUnavailableMessage = "Cloud side chats are unavailable."

// cloudForkConfigurationUnsupportedMessage is the exact Rust bail text for a
// Cloud fork whose position or configuration the hosted backend cannot honour
// (Rust #69107 fork_thread: a cutoff turn, a deferred goal continuation, or an
// explicit permission mode).
const cloudForkConfigurationUnsupportedMessage = "Cloud does not support this fork position or configuration."

// cloudUserShellCommandUnavailableMessage is the exact Rust rejection text for
// RunUserShellCommand in a Cloud conversation (thread_routing.rs).
const cloudUserShellCommandUnavailableMessage = "Shell commands starting with ! are unavailable in Cloud conversations."

// cloudSideChatForkError mirrors the side-chat guard at the top of Rust's
// AppServerSession::fork_thread: a Cloud conversation can fork, but only as a
// regular conversation (Rust #69107).
func cloudSideChatForkError(mode ThreadParamsMode) error {
	if mode == ThreadParamsModeCloud {
		return errors.New(cloudSideChatForkUnavailableMessage)
	}
	return nil
}

// cloudConfigRequirementsUnsupported mirrors the bootstrap tolerance at
// codex-rs/tui/src/app_server_session.rs:824-833: a native hosted transport may
// answer configRequirements/read with "method not found", and that absence is
// distinct from an authoritative response without requirements. Every other
// mode and every other error stays fatal.
func cloudConfigRequirementsUnsupported(mode ThreadParamsMode, err error) bool {
	if mode != ThreadParamsModeCloud || err == nil {
		return false
	}
	var rpcErr *remoteRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return rpcErr.Code == appserver.JSONRPCMethodNotFoundErrorCode
}

// appServerTransportKind names the app-server connection backing a TUI session.
// Rust's AppServerTarget (codex-rs/tui/src/lib.rs) has the same three shapes,
// plus AppServerClient::Cloud for hosted sessions.
type appServerTransportKind int

const (
	appServerTransportEmbedded appServerTransportKind = iota
	appServerTransportRemote
	appServerTransportCloud
)

// threadParamsModeForTransport mirrors how Rust constructs AppServerSession:
// the transport decides the mode (app_server_session.rs:491-498).
func threadParamsModeForTransport(kind appServerTransportKind) ThreadParamsMode {
	switch kind {
	case appServerTransportRemote:
		return ThreadParamsModeRemote
	case appServerTransportCloud:
		return ThreadParamsModeCloud
	default:
		return ThreadParamsModeEmbedded
	}
}

// interactiveAppServerTransport mirrors Rust AppServerTarget::thread_params_mode
// (lib.rs:400-406): the hosted `--remote cloud` target is Cloud, any other
// explicit remote is Remote, and everything else runs embedded.
func interactiveAppServerTransport(root *cli.RootOptions) appServerTransportKind {
	if interactiveRemoteSelectsCloud(root) {
		return appServerTransportCloud
	}
	if interactiveRemoteEndpointIsExplicitRemote(root) {
		return appServerTransportRemote
	}
	return appServerTransportEmbedded
}

// threadParamsModeForLaunch is the launch-path mode decision.
func threadParamsModeForLaunch(root *cli.RootOptions) ThreadParamsMode {
	return threadParamsModeForTransport(interactiveAppServerTransport(root))
}

// endpointAppServerTransport resolves the transport from an already-opened
// endpoint. It is the fallback for clients created without launch options.
func endpointAppServerTransport(endpoint *appserverdaemon.RemoteAppServerEndpoint) appServerTransportKind {
	if endpoint != nil && endpoint.Kind == appserverdaemon.RemoteEndpointCloud {
		return appServerTransportCloud
	}
	if endpoint == nil || interactiveRemoteEndpointIsLocal(endpoint) {
		return appServerTransportEmbedded
	}
	return appServerTransportRemote
}

// threadParamsModeForEndpoint resolves the mode for clients opened from an
// endpoint alone.
func threadParamsModeForEndpoint(endpoint *appserverdaemon.RemoteAppServerEndpoint) ThreadParamsMode {
	return threadParamsModeForTransport(endpointAppServerTransport(endpoint))
}

// interactiveRemoteSelectsCloud reports whether the launch address selects the
// hosted Cloud backend (Rust AppServerTarget::Cloud for `--remote cloud`).
func interactiveRemoteSelectsCloud(root *cli.RootOptions) bool {
	if root == nil {
		return false
	}
	trimmed := strings.TrimSpace(root.Remote)
	return strings.EqualFold(trimmed, "cloud") || strings.HasPrefix(strings.ToLower(trimmed), "cloud://")
}
