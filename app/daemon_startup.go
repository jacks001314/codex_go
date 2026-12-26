package app

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/doctor"
)

// Local daemon launch policy (Rust tui/src/daemon_startup.rs and
// app_server_target_for_launch, #46088).
//
// An interactive launch may reuse the shared local background server only when
// the launch is eligible and a compatible daemon is reachable. An explicit
// --remote always wins, --no-daemon never probes, and ineligible launches stay
// embedded. Every automatic launch still falls back to embedded mode when no
// daemon answers (Rust `AppServerTarget::LocalDaemon { allow_embedded_fallback }`).

const (
	// daemonFailureHint mirrors Rust daemon_startup::FAILURE_HINT.
	daemonFailureHint = "To work without the background server, rerun the same command with --no-daemon (including resume or fork and its arguments)."

	// daemonNoDaemonWithRemote mirrors the Rust rejection text.
	daemonNoDaemonWithRemote = "--no-daemon cannot be used with --remote."
	// daemonNoDaemonWithQueue mirrors the Rust rejection text.
	daemonNoDaemonWithQueue = "--no-daemon cannot be used with codex queue. Queuing must discover the shared server to avoid writing through a separate server."
	// daemonNoDaemonWithAgents mirrors the Rust rejection text.
	daemonNoDaemonWithAgents = "--no-daemon cannot be used with codex agents. The agents overview requires a shared server. Use codex --no-daemon to work without it."
)

// daemonServerFeatureKeys mirrors Rust daemon_startup::SERVER_FEATURES: shared
// services and threadless MCP operations need daemon compatibility checks.
var daemonServerFeatureKeys = map[string]bool{
	"api_key_model_discovery":        true,
	"code_mode_host":                 true,
	"auth_elicitation":               true,
	"mcp_oauth_refresh_coordination": true,
}

// daemonAllowedFeatureKeys mirrors Rust daemon_startup::allowed_feature: the
// feature keys a client may set on a shared-server launch.
var daemonAllowedFeatureKeys = map[string]bool{
	// Client gates and per-thread settings already forwarded in thread requests.
	"daemon_auto_start":                true,
	"transcript_v2":                    true,
	"prefer_search_mcp":                true,
	"standalone_web_search":            true,
	"app_server_websocket_compression": true,
	"worktrees":                        true,
	"realtime_conversation":            true,
	// Shared services and threadless MCP operations need daemon compatibility checks.
	"api_key_model_discovery":        true,
	"code_mode_host":                 true,
	"auth_elicitation":               true,
	"mcp_oauth_refresh_coordination": true,
	// Removed flags still passed by older launch scripts.
	"remote_models":                      true,
	"request_rule":                       true,
	"responses_websockets_v2":            true,
	"workspace_owner_usage_nudge":        true,
	"tool_search_always_defer_mcp_tools": true,
	"remote_compaction_v2":               true,
	"multi_agent_mode":                   true,
	// Go's own aliases that older launch scripts may still pass.
	"use_legacy_landlock": true,
}

// daemonStartupExclusion reports why this launch must not reuse the shared
// background server, or "" when reuse is allowed (Rust
// daemon_startup::exclusion).
func daemonStartupExclusion(root *cli.RootOptions, agentsOverview bool) string {
	return daemonStartupExclusionForOverrides(root, daemonRawLaunchOverrides(root), agentsOverview)
}

// daemonStartupExclusionForOverrides is daemonStartupExclusion with the
// configuration branch evaluated against an explicit override list. A launch
// re-runs it after dropping its own `-c`/`--config` entries to learn whether
// those entries alone kept the shared server away (Rust #65578).
func daemonStartupExclusionForOverrides(root *cli.RootOptions, raw []string, agentsOverview bool) string {
	if root == nil {
		return ""
	}
	if exclusion := daemonLaunchFlagExclusion(root, agentsOverview); exclusion != "" {
		return exclusion
	}
	return daemonConfigExclusionForOverrides(root, raw)
}

// daemonLaunchFlagExclusion reports the exclusion reasons that read the launch's
// flags rather than its configuration overrides.
func daemonLaunchFlagExclusion(root *cli.RootOptions, agentsOverview bool) string {
	if root.Shared.NoDaemon {
		return "--no-daemon"
	}
	if root.Shared.OSS || strings.TrimSpace(root.Shared.OSSProvider) != "" {
		return "--oss"
	}
	if auth.IsWorkloadIdentitySelected() {
		return "workload identity"
	}
	if strings.TrimSpace(os.Getenv(appserver.CodexExecServerURLEnvVar)) != "" {
		return "executor selection (CODEX_EXEC_SERVER_URL)"
	}
	if agentsOverview {
		return ""
	}
	if strings.TrimSpace(root.Shared.Profile) != "" {
		return "--profile"
	}
	return ""
}

// daemonConfigExclusion mirrors Rust daemon_startup::config_exclusion: the
// launch's configuration overrides must be replayable by a shared server.
// Go's interactive path has no configuration-loader overrides, so that Rust
// input has no Go counterpart.
func daemonConfigExclusion(root *cli.RootOptions) string {
	return daemonConfigExclusionForOverrides(root, daemonRawLaunchOverrides(root))
}

// daemonConfigExclusionForOverrides is daemonConfigExclusion over an explicit
// raw override list.
func daemonConfigExclusionForOverrides(root *cli.RootOptions, raw []string) string {
	if !daemonOverridesAreReplayable(daemonParseLaunchOverrides(raw)) {
		return daemonConfigOverrideExclusion
	}
	if root.StrictConfig {
		return "--strict-config"
	}
	if root.Shared.DangerouslyBypassHookTrust {
		return "--dangerously-bypass-hook-trust"
	}
	return ""
}

// daemonParseLaunchOverrides parses a raw override list; an unparseable override
// cannot be replayed by the server.
func daemonParseLaunchOverrides(raw []string) []config.Override {
	overrides, err := config.ParseOverrides(raw)
	if err != nil {
		return []config.Override{{Path: "", Value: nil}}
	}
	return overrides
}

// daemonConfigOverrideExclusion is Rust's config-exclusion reason for launch
// overrides a shared server cannot replay.
const daemonConfigOverrideExclusion = "command-line configuration overrides (-c, --enable, --disable, or --search)"

// daemonConfigExclusionWithoutSearch is daemonConfigExclusion applied to the
// overrides before --search is mapped to web_search (Rust #57268).
func daemonConfigExclusionWithoutSearch(root *cli.RootOptions) string {
	overrides, err := config.ParseOverrides(daemonRawLaunchOverridesWithoutSearch(root))
	if err != nil || !daemonOverridesAreReplayable(overrides) {
		return daemonConfigOverrideExclusion
	}
	if root != nil && root.StrictConfig {
		return "--strict-config"
	}
	if root != nil && root.Shared.DangerouslyBypassHookTrust {
		return "--dangerously-bypass-hook-trust"
	}
	return ""
}

// daemonSearchForcesEmbedded reports whether --search is the only configuration
// exclusion preventing shared-daemon use (Rust #57268).
func daemonSearchForcesEmbedded(root *cli.RootOptions) bool {
	if root == nil || !root.Shared.Search {
		return false
	}
	return daemonConfigExclusionWithoutSearch(root) == ""
}

// daemonRawLaunchOverrides renders the launch's configuration overrides the way
// Rust's CliConfigOverrides does: `-c` plus the `--enable`/`--disable` feature
// flags and `--search`'s web-search mode.
func daemonRawLaunchOverrides(root *cli.RootOptions) []string {
	raw := daemonRawLaunchOverridesWithoutSearch(root)
	if root == nil || !root.Shared.Search {
		return raw
	}
	return append(raw, `web_search="live"`)
}

// daemonRawLaunchOverridesWithoutSearch is the launch's configuration overrides
// before the legacy --search flag is mapped to web_search. Rust #57268 compares
// these against the full set to tell whether --search alone forces embedded
// mode.
func daemonRawLaunchOverridesWithoutSearch(root *cli.RootOptions) []string {
	if root == nil {
		return nil
	}
	raw := append([]string(nil), root.ConfigOverrides...)
	for _, feature := range root.EnableFeatures {
		raw = append(raw, "features."+strings.TrimSpace(feature)+"=true")
	}
	for _, feature := range root.DisableFeatures {
		raw = append(raw, "features."+strings.TrimSpace(feature)+"=false")
	}
	return raw
}

// daemonLaunchOverrides parses the launch's configuration overrides.
func daemonLaunchOverrides(root *cli.RootOptions) []config.Override {
	return daemonParseLaunchOverrides(daemonRawLaunchOverrides(root))
}

// daemonOverridesAreReplayable mirrors Rust's replayability predicate: only the
// unstable-features-warning switch and known feature keys may be set, every
// value must be a boolean (or a non-empty table of boolean features), and no
// shared-server feature may be disabled.
func daemonOverridesAreReplayable(overrides []config.Override) bool {
	for _, override := range overrides {
		switch override.Path {
		case "suppress_unstable_features_warning":
			if _, ok := override.Value.(bool); !ok {
				return false
			}
		case "features":
			table, ok := override.Value.(map[string]any)
			if !ok || len(table) == 0 {
				return false
			}
			for name, value := range table {
				if !daemonAllowedFeatureKeys[strings.TrimSpace(name)] {
					return false
				}
				if _, ok := value.(bool); !ok {
					return false
				}
			}
		default:
			name, ok := strings.CutPrefix(override.Path, "features.")
			if !ok || !daemonAllowedFeatureKeys[strings.TrimSpace(name)] {
				return false
			}
			if _, ok := override.Value.(bool); !ok {
				return false
			}
		}
	}
	return !daemonServerFeatureDisabled(overrides)
}

// daemonServerFeatureDisabled mirrors Rust's `server_features(...).values().any(|enabled| !enabled)`:
// a launch that disables a shared-server feature cannot reuse a daemon that may
// rely on it.
func daemonServerFeatureDisabled(overrides []config.Override) bool {
	for _, override := range overrides {
		if override.Path == "features" {
			if table, ok := override.Value.(map[string]any); ok {
				for name, value := range table {
					if !daemonServerFeatureKeys[strings.TrimSpace(name)] {
						continue
					}
					if enabled, ok := value.(bool); ok && !enabled {
						return true
					}
				}
			}
			continue
		}
		name, ok := strings.CutPrefix(override.Path, "features.")
		if !ok || !daemonServerFeatureKeys[strings.TrimSpace(name)] {
			continue
		}
		if enabled, ok := override.Value.(bool); ok && !enabled {
			return true
		}
	}
	return false
}

// localDaemonEndpointForLaunch returns the shared background server endpoint
// this launch should target, or nil to run embedded. socketPath is the
// daemon's control socket; a launch only targets it when the launch is eligible
// and a compatible daemon answers.
func localDaemonEndpointForLaunch(root *cli.RootOptions, agentsOverview bool, socketPath string) *appserverdaemon.RemoteAppServerEndpoint {
	return localDaemonEndpointForLaunchWithProbe(root, agentsOverview, socketPath, func(path string) error {
		_, err := appserverdaemon.ProbeAppServerVersionOnSocket(path, appserverdaemon.ControlSocketProbeTimeout)
		return err
	})
}

// localDaemonEndpointForLaunchWithProbe is the injectable form of
// localDaemonEndpointForLaunch: the probe reports whether a compatible daemon
// answers on the socket.
func localDaemonEndpointForLaunchWithProbe(root *cli.RootOptions, agentsOverview bool, socketPath string, probe func(string) error) *appserverdaemon.RemoteAppServerEndpoint {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil
	}
	if daemonStartupExclusion(root, agentsOverview) != "" {
		return nil
	}
	if probe == nil || probe(socketPath) != nil {
		return nil
	}
	return appserverdaemon.NewUnixSocketEndpoint(socketPath)
}

// defaultLocalDaemonSocketPath is the control socket of the shared local
// background server for this codex home.
func defaultLocalDaemonSocketPath() string {
	return appserver.AppServerControlSocketPath(auth.DefaultCodexHome())
}

// daemonAutoStartFeature reports whether automatic background-server startup
// applies. Rust #58940 retired the feature flag: eligible launches always start
// or reuse the daemon, and --no-daemon remains the only launch opt-out.
var daemonAutoStartFeature = func(*cli.RootOptions) bool { return true }

// daemonAutoStartRequested mirrors Rust's `auto_start_daemon` decision in
// startup_orchestration.rs: every eligible launch starts or reuses the shared
// server unless it opts out with --no-daemon.
// Rust #46529 resolved the worktree configuration before daemon selection and
// allowed worktree sessions to auto-start the shared server, so --worktree is
// no longer an exclusion here. The agents overview and remote-workspace inputs
// are handled by the callers that own them.
func daemonAutoStartRequested(root *cli.RootOptions) bool {
	if root != nil && root.Shared.NoDaemon {
		return false
	}
	return daemonAutoStartFeature(root)
}

// daemonAutoStartStart starts (or attaches to) the shared background server and
// returns its control socket path.
var daemonAutoStartStart = func(root *cli.RootOptions) (string, error) {
	runner := appserverdaemon.NewLifecycleRunnerForCodexHome(auth.DefaultCodexHome(), "")
	// Rust #55442: automatic startup preserves the daemon's saved feature
	// settings. An explicit launch toggle is a mismatch the pre-TUI recovery
	// screen confirms before anything is persisted.
	output, err := runner.StartWithFeatures(daemonAutoStartFeatures(root))
	// The TUI owns the foreground observation and records what the auto-start
	// reached (Rust startup_orchestration::daemon_telemetry::record_start).
	recordDaemonStartTelemetry(root, output, err)
	if err != nil {
		return "", err
	}
	if output == nil {
		return "", errors.New("the shared background server did not report a control socket")
	}
	if err := requireCurrentDaemonVersion(output, doctor.Version()); err != nil {
		return "", err
	}
	return strings.TrimSpace(output.SocketPath), nil
}

// requireCurrentDaemonVersion prevents an updated CLI from silently reusing a
// pinned daemon from another release. The app-server protocol moves with the
// CLI; unlike a negotiated remote server, the local managed daemon must be the
// exact package version selected by this process.
func requireCurrentDaemonVersion(output *appserverdaemon.LifecycleOutput, cliVersion string) error {
	cliVersion = strings.TrimSpace(cliVersion)
	if output == nil || cliVersion == "" {
		return nil
	}
	for label, version := range map[string]*string{
		"managed daemon":     output.ManagedCodexVersion,
		"running app server": output.AppServerVersion,
	} {
		if version == nil || strings.TrimSpace(*version) == cliVersion {
			continue
		}
		return fmt.Errorf(
			"%s version %s does not match CLI version %s; run `gcode app-server daemon update --from-cli --yes` or use `--no-daemon`",
			label, strings.TrimSpace(*version), cliVersion,
		)
	}
	return nil
}

// daemonAutoStartFeatures is the feature set automatic startup hands the
// managed daemon. Rust #55442 calls `start_with_features(&Default::default())`,
// so saved daemon settings survive until a recovery restart explicitly persists
// a confirmed mismatch.
func daemonAutoStartFeatures(*cli.RootOptions) map[string]bool {
	return nil
}

// interactiveDaemonEndpoint selects the interactive launch's app-server target
// (Rust startup_orchestration.rs, #46088 for reuse and #46117 for the opt-in
// auto-start):
//
//   - an ineligible launch (--no-daemon, --oss, workload identity, executor
//     selection, --profile, non-replayable overrides, strict config, bypass hook
//     trust) stays embedded and never probes or starts the shared server;
//   - an eligible launch starts the shared server and requires its connection:
//     a failure surfaces the `--no-daemon` guidance instead of silently falling
//     back to embedded mode;
//   - Rust #46529: a `--worktree` launch resolves its worktree configuration
//     first and then takes the same automatic-start path as any other launch;
//   - otherwise a reachable shared server is reused, with embedded fallback.
func interactiveDaemonEndpoint(root *cli.RootOptions) (*appserverdaemon.RemoteAppServerEndpoint, error) {
	if daemonStartupExclusion(root, false) != "" {
		return nil, nil
	}
	// Rust #49855: an elevated local Windows session selects embedded mode
	// before daemon discovery or startup, so it neither starts nor reuses the
	// shared background server.
	if daemonElevatedLaunchExcluded(root, false) {
		return nil, nil
	}
	// Rust #59068: GCP setup resolves credential paths and runs gcloud in the
	// launch environment, so it keeps the embedded server. The Bedrock wizard
	// works against the local daemon and discovers credentials in the server
	// environment instead.
	if daemonAutoStartRequested(root) && gcpSetupWizardRequestedThisLaunch {
		daemonAutoStartExclusionReason = gcpSignInExclusion
		return nil, nil
	}
	if !daemonAutoStartRequested(root) {
		return localDaemonEndpointForLaunch(root, false, defaultLocalDaemonSocketPath()), nil
	}
	// Rust #50555: a Windows-mounted WSL CODEX_HOME (DrvFS/9p) does not reliably
	// support the managed daemon's Unix-style state, so automatic startup stays
	// embedded and reports the exclusion.
	if daemonWSLDrvfsDetector(auth.DefaultCodexHome()) {
		daemonAutoStartExclusionReason = wslDrvfsExclusion
		return nil, nil
	}
	socketPath, err := daemonAutoStartStart(root)
	if err != nil {
		// Rust #48491: a Windows launcher that forbids detaching a background
		// process does not block the CLI. Automatic startup uses the embedded
		// server and reports the exclusion; every other launch failure stays
		// fatal with the --no-daemon guidance.
		if appserverdaemon.IsDetachedLaunchRestricted(err) {
			daemonAutoStartExclusionReason = detachedLaunchRestrictionExclusion
			return nil, nil
		}
		return nil, fmt.Errorf("%w\n%s", err, daemonFailureHint)
	}
	if socketPath == "" {
		return nil, errors.New("the shared background server did not report a control socket\n" + daemonFailureHint)
	}
	return appserverdaemon.NewUnixSocketEndpoint(socketPath), nil
}

// gcpSignInExclusion is the exclusion reason Rust reports when the GCP setup
// wizard needs the embedded server (Rust #59068 daemon_startup exclusion).
const gcpSignInExclusion = "GCP sign-in"

// detachedLaunchRestrictionExclusion is the exclusion reason Rust reports when
// the Windows launcher forbids detaching the shared background server.
const detachedLaunchRestrictionExclusion = "this Windows launcher"

// wslDrvfsExclusion is the exclusion reason Rust reports for a Windows-mounted
// WSL CODEX_HOME (Rust daemon_startup::WSL_DRVFS_EXCLUSION, #50555).
const wslDrvfsExclusion = "a Windows-mounted WSL CODEX_HOME (DrvFS/9p)"

// elevatedLaunchWarning is Rust #49855's ELEVATED_LAUNCH_WARNING text: the
// shared background server refuses elevated launchers, so an administrator
// session runs embedded and tells the user how to re-enable the shared server.
const elevatedLaunchWarning = "Running as administrator: shared background server disabled. To enable it, restart Codex in a terminal without administrator permissions."

// daemonElevationDetector is the elevation probe seam (Rust
// app_server_daemon::is_elevated, #49855). Tests replace it to exercise the
// elevated exclusion without an administrator token; off Windows the default
// probe is always false, matching the Rust `#[cfg(windows)]` gate.
var daemonElevationDetector = appserverdaemon.IsElevated

// daemonElevatedLaunchExcluded mirrors the Rust #49855 startup guard: an
// elevated local session without an explicit remote, without --no-daemon and
// without the agents overview must not discover or start the shared background
// server, because its clients would inherit administrator privileges.
func daemonElevatedLaunchExcluded(root *cli.RootOptions, agentsOverview bool) bool {
	if agentsOverview {
		return false
	}
	if root != nil && (root.Shared.NoDaemon || strings.TrimSpace(root.Remote) != "") {
		return false
	}
	return daemonElevationDetector()
}

// daemonWSLDrvfsDetector is the DrvFS probe seam (Rust uses_wsl_drvfs); tests
// replace it to exercise the exclusion without a real WSL mount.
var daemonWSLDrvfsDetector = usesWSLDrvfs

// daemonAutoStartExclusionReason records an exclusion automatic startup
// discovered at runtime (Rust startup_orchestration's `daemon_exclusion`), such
// as a restrictive Windows launcher. It is set by interactiveDaemonEndpoint and
// reported by daemonAutoStartExclusionWarning.
var daemonAutoStartExclusionReason string

// daemonAutoStartExclusionWarning mirrors Rust startup_orchestration.rs: when
// the opt-in auto-start would apply but the launch is excluded, the TUI reports
// the exclusion so the user knows why the shared server is not in use.
// `--no-daemon` disables auto-start itself and is never reported as an
// exclusion, and an explicit `--remote` app server owns the workspace.
func daemonAutoStartExclusionWarning(root *cli.RootOptions) string {
	if root == nil || strings.TrimSpace(root.Remote) != "" {
		return ""
	}
	if !daemonAutoStartFeature(root) {
		return ""
	}
	reason := daemonAutoStartExclusionReason
	if reason == "" {
		reason = daemonStartupExclusion(root, false)
	}
	if reason == "" || reason == "--no-daemon" {
		return ""
	}
	return fmt.Sprintf("Running without the shared background server: %s requires embedded mode.", reason)
}

// daemonStartupWarning returns the warning an interactive launch reports about
// the shared background server, or "" when it reports none. Rust #49855 gives
// the elevated-session warning precedence over the auto-start exclusion warning
// (`elevated_warning.map(str::to_string).or(compatibility_warning).or_else(..)`).
func daemonStartupWarning(root *cli.RootOptions) string {
	if daemonElevatedLaunchExcluded(root, false) {
		return elevatedLaunchWarning
	}
	if daemonCompatibilityWarningText != "" {
		return daemonCompatibilityWarningText
	}
	return daemonAutoStartExclusionWarning(root)
}

// interactiveRootNoDaemon reports whether either the root flags or the
// subcommand flags requested --no-daemon (Rust merges the subcommand CLI into
// the interactive CLI).
func interactiveRootNoDaemon(root *cli.RootOptions, subcommand *cli.SharedOptions) bool {
	if root != nil && root.Shared.NoDaemon {
		return true
	}
	return subcommand != nil && subcommand.NoDaemon
}

// agentsSharedOptions exposes an agents command's shared flags for the
// daemon-eligibility check, including the hidden agents-only --no-daemon.
func agentsSharedOptions(opts *cli.AgentsOptions) *cli.SharedOptions {
	if opts == nil {
		return nil
	}
	shared := opts.Shared
	if opts.NoDaemon {
		shared.NoDaemon = true
	}
	return &shared
}

// explicitDefaultDaemonSocketPath reports whether an explicit attachment names
// the default daemon control socket. Rust #54421 gates the local classification
// on that equality before it verifies the endpoint (startup_orchestration.rs:
// `Some(RemoteAppServerEndpoint::UnixSocket { socket_path }) if
// default_daemon_socket == Some(socket_path)`).
func explicitDefaultDaemonSocketPath(endpoint *appserverdaemon.RemoteAppServerEndpoint) (string, bool) {
	if endpoint == nil || endpoint.Kind != appserverdaemon.RemoteEndpointUnixSocket {
		return "", false
	}
	socketPath := strings.TrimSpace(endpoint.SocketPath)
	if socketPath == "" || socketPath != defaultLocalDaemonSocketPath() {
		return "", false
	}
	return socketPath, true
}

// verifiedLocalDaemonEndpoint mirrors Rust #54421's verified explicit attachment:
// the default daemon socket classifies as local only when it validates as the
// daemon's private socket, so a socket bound directly at the advertised path (for
// example an SSH forward) keeps remote workspace behavior.
func verifiedLocalDaemonEndpoint(endpoint *appserverdaemon.RemoteAppServerEndpoint) (string, bool) {
	socketPath, requested := explicitDefaultDaemonSocketPath(endpoint)
	if !requested {
		return "", false
	}
	return appserver.VerifiedLocalDaemonSocket(socketPath)
}

// ExplicitLocalDaemonSocketUnavailableError mirrors Rust startup_orchestration.rs:
// an explicit attachment requires the server to be present, so a missing socket
// is not silently reclassified as a remote workspace during a daemon restart.
const ExplicitLocalDaemonSocketUnavailableError = "the requested app-server socket is not available"
