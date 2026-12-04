package app

import (
	"strings"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
)

// Rust parity: codex-rs/utils/cli/src/override_usage.rs and its call sites in
// cli/src/main.rs, exec/src/lib.rs and tui/src/main.rs (#65578). One launch
// records a single override-usage observation, taken from the explicit
// `-c`/`--config` entries the caller typed, before dedicated flags expand into
// configuration entries.

// launchCommandTag mirrors Rust's startup command match: a resume or fork
// launch reports its own command, the agents dashboard reports `agents`, and
// every other TUI launch reports `tui`.
func launchCommandTag(parsed *cli.Parsed) string {
	if parsed == nil {
		return "tui"
	}
	switch parsed.Command {
	case cli.CommandResume:
		return "resume"
	case cli.CommandFork:
		return "fork"
	case cli.CommandAgents:
		return "agents"
	default:
		return "tui"
	}
}

// launchCommandForRoot reports the bounded command tag the dispatch captured. A
// root built outside the CLI dispatch (tests, embedded hosts) reports a plain
// TUI launch.
func launchCommandForRoot(root *cli.RootOptions) string {
	if root == nil || strings.TrimSpace(root.LaunchCommand) == "" {
		return "tui"
	}
	return strings.TrimSpace(root.LaunchCommand)
}

// captureLaunchOverrideUsage reads the launch's explicit overrides. The frozen
// schema keys are validated by validateCommandOverrides before dispatch, so an
// unknown path here only means the launch reports no usage.
func captureLaunchOverrideUsage(root *cli.RootOptions) config.OverrideUsage {
	if root == nil {
		return config.OverrideUsage{}
	}
	usage, err := config.CaptureOverrideUsage(root.ConfigOverrides)
	if err != nil {
		return config.OverrideUsage{}
	}
	return usage
}

// daemonEligibility mirrors Rust's startup_orchestration::DaemonEligibility:
// whether the launch is excluded from the shared server, whether the explicit
// overrides alone caused that exclusion, whether they could also block
// automatic startup, and whether a setup wizard could change the answer.
type daemonEligibility struct {
	excluded                   bool
	overridesBlockDiscovery    bool
	overridesMayBlockAutoStart bool
	wizardPossible             bool
}

// newDaemonEligibility classifies one launch. The explicit overrides are the
// launch's own `-c`/`--config` prefix, so the entries after it are the ones the
// dedicated flags expanded into.
func newDaemonEligibility(root *cli.RootOptions, loaded *config.Config) daemonEligibility {
	// The agents dashboard is the one launch Rust exempts from the `--profile`
	// exclusion, and its command tag is what selects it.
	agentsOverview := launchCommandForRoot(root) == "agents"
	exclusion := daemonStartupExclusion(root, agentsOverview)
	explicit := 0
	var remaining []string
	if root != nil {
		explicit = len(root.ConfigOverrides)
		raw := daemonRawLaunchOverrides(root)
		if explicit <= len(raw) {
			remaining = raw[explicit:]
		}
	}
	// The exclusion policy reports only the first reason, so a launch whose own
	// `-c` entries caused it is classified by re-running the check without them.
	// Rust keeps that classification for an implicit connection whose provider
	// is not a launch-selected OSS provider.
	overridesBlockDiscovery := implicitDaemonConnection(root) &&
		exclusion != "" &&
		explicit > 0 &&
		!customOSSProviderSelected(root) &&
		daemonStartupExclusionForOverrides(root, remaining, agentsOverview) == ""
	autoStartDaemon := daemonAutoStartRequested(root)
	wizardPossible := autoStartDaemon &&
		(exclusion == "" || overridesBlockDiscovery) &&
		setupWizardPossible(loaded)
	codexHome := auth.DefaultCodexHome()
	return daemonEligibility{
		excluded:                exclusion != "",
		overridesBlockDiscovery: overridesBlockDiscovery,
		overridesMayBlockAutoStart: autoStartDaemon &&
			overridesBlockDiscovery &&
			!usesWSLDrvfs(codexHome),
		wizardPossible: wizardPossible,
	}
}

// implicitDaemonConnection reports Rust's `implicit_connection`: the launch named
// no remote endpoint and did not ask for the hosted Cloud backend, so the shared
// local server would be the default.
func implicitDaemonConnection(root *cli.RootOptions) bool {
	return root != nil && !root.Cloud && strings.TrimSpace(root.Remote) == ""
}

// customOSSProviderSelected reports Rust's `custom_oss_provider`: an OSS provider
// chosen on the command line keeps the launch embedded whatever its overrides
// are, so the overrides are not what kept the shared server away.
func customOSSProviderSelected(root *cli.RootOptions) bool {
	if root == nil {
		return false
	}
	return root.Shared.OSS || strings.TrimSpace(root.Shared.OSSProvider) != ""
}

// needsWizardAuth mirrors Rust's `wizard_possible && !excluded`.
func (e daemonEligibility) needsWizardAuth() bool {
	return e.wizardPossible && !e.excluded
}

// overrideLabel mirrors Rust's DaemonEligibility::override_label: only an
// embedded launch whose exclusion the explicit overrides caused reports a
// non-`none` value, and a possible setup wizard makes the auto-start impact
// unknown.
func (e daemonEligibility) overrideLabel(appServerMode string) string {
	switch {
	case appServerMode != "in_process" || !e.overridesBlockDiscovery:
		return "none"
	case !e.overridesMayBlockAutoStart:
		return "discovery_only"
	case e.wizardPossible:
		return "auto_start_unknown"
	default:
		return "auto_start"
	}
}
