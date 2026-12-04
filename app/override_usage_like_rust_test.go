package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/cli"
	"codex_go/config"
)

// TestDaemonEligibilityOverrideLabelLikeRust ports
// startup_orchestration_tests::embedded_override_classification_needs_no_wizard_auth:
// the label distinguishes overrides that only block discovery from those that
// block automatic startup, and a possible setup wizard makes the auto-start
// impact unknown.
func TestDaemonEligibilityOverrideLabelLikeRust(t *testing.T) {
	eligibility := daemonEligibility{
		excluded:                true,
		overridesBlockDiscovery: true,
	}
	if got := eligibility.overrideLabel("in_process"); got != "discovery_only" {
		t.Fatalf("overrideLabel() = %q, want discovery_only", got)
	}
	eligibility.overridesMayBlockAutoStart = true
	if got := eligibility.overrideLabel("in_process"); got != "auto_start" {
		t.Fatalf("overrideLabel() = %q, want auto_start", got)
	}
	eligibility.wizardPossible = true
	if eligibility.needsWizardAuth() {
		t.Fatal("needsWizardAuth() = true for an excluded launch")
	}
	if got := eligibility.overrideLabel("in_process"); got != "auto_start_unknown" {
		t.Fatalf("overrideLabel() = %q, want auto_start_unknown", got)
	}
	if got := eligibility.overrideLabel("unconfirmed"); got != "none" {
		t.Fatalf("overrideLabel(unconfirmed) = %q, want none", got)
	}
	plain := daemonEligibility{}
	if got := plain.overrideLabel("in_process"); got != "none" {
		t.Fatalf("overrideLabel() without overrides = %q, want none", got)
	}
	if plain.needsWizardAuth() {
		t.Fatal("needsWizardAuth() = true without a possible wizard")
	}
}

// TestDaemonEligibilityClassifiesExplicitOverridesLikeRust keeps the
// classification driven by the launch's own `-c` entries: an override the shared
// server cannot replay is what excludes the launch, and dropping only that entry
// clears the exclusion.
func TestDaemonEligibilityClassifiesExplicitOverridesLikeRust(t *testing.T) {
	previousDetector := daemonWSLDrvfsDetector
	daemonWSLDrvfsDetector = func(string) bool { return false }
	t.Cleanup(func() { daemonWSLDrvfsDetector = previousDetector })

	root := &cli.RootOptions{ConfigOverrides: []string{`web_search="live"`}}
	eligibility := newDaemonEligibility(root, nil)
	if !eligibility.excluded || !eligibility.overridesBlockDiscovery || !eligibility.overridesMayBlockAutoStart {
		t.Fatalf("eligibility = %#v, want an override-only automatic-start block", eligibility)
	}
	if got := eligibility.overrideLabel("in_process"); got != "auto_start" {
		t.Fatalf("overrideLabel() = %q, want auto_start", got)
	}
	if got := newDaemonEligibility(&cli.RootOptions{}, nil).overrideLabel("in_process"); got != "none" {
		t.Fatalf("overrideLabel() without overrides = %q, want none", got)
	}
	// A launch flag exclusion survives dropping the explicit overrides, so the
	// overrides are not the sole reason the shared server stays away.
	noDaemon := newDaemonEligibility(&cli.RootOptions{Shared: cli.SharedOptions{NoDaemon: true}}, nil)
	if noDaemon.overridesBlockDiscovery {
		t.Fatal("--no-daemon launch blamed its overrides for the exclusion")
	}
	// Rust keeps the classification on an implicit connection only: a launch
	// that named a remote endpoint or selected an OSS provider never reaches the
	// shared local server, so its overrides cannot be the reason it stays away.
	remote := newDaemonEligibility(&cli.RootOptions{Remote: "ws://127.0.0.1:8000", ConfigOverrides: []string{`web_search="live"`}}, nil)
	if remote.overridesBlockDiscovery {
		t.Fatal("explicit remote launch blamed its overrides for the exclusion")
	}
	cloud := newDaemonEligibility(&cli.RootOptions{Cloud: true, ConfigOverrides: []string{`web_search="live"`}}, nil)
	if cloud.overridesBlockDiscovery {
		t.Fatal("--cloud launch blamed its overrides for the exclusion")
	}
	oss := newDaemonEligibility(&cli.RootOptions{Shared: cli.SharedOptions{OSS: true}, ConfigOverrides: []string{`web_search="live"`}}, nil)
	if oss.overridesBlockDiscovery {
		t.Fatal("--oss launch blamed its overrides for the exclusion")
	}
}

// TestForkLaunchKeepsExplicitOverridesFirstLikeRust ports
// config_override_args_tests::fork_keeps_explicit_overrides_in_a_single_prefix_for_usage_counting:
// the caller's own entries stay a counted prefix ahead of the configuration
// entries dedicated flags expand into.
func TestForkLaunchKeepsExplicitOverridesFirstLikeRust(t *testing.T) {
	parsed, err := cli.Parse([]string{"--disable", "unified_exec", "fork", "--last", "-c", "model=example"})
	if err != nil {
		t.Fatalf("cli.Parse() error = %v", err)
	}
	// The fork launch runs the TUI with both scopes merged: the caller's own
	// `-c` entries stay a counted prefix ahead of the entries dedicated flags
	// expand into, so dropping them isolates the overrides' daemon impact.
	launchRoot := interactiveSessionRoot(&parsed.Root, &parsed.Session)
	usage := captureLaunchOverrideUsage(launchRoot)
	if usage.ExplicitEntries() != 1 {
		t.Fatalf("ExplicitEntries() = %d, want 1", usage.ExplicitEntries())
	}
	if got := usage.Keys(); len(got) != 1 || got[0] != "model" {
		t.Fatalf("Keys() = %#v, want [model]", got)
	}
	if got := daemonRawLaunchOverrides(launchRoot); len(got) != 2 || got[0] != "model=example" || got[1] != "features.unified_exec=false" {
		t.Fatalf("daemonRawLaunchOverrides() = %#v, want the explicit entry first", got)
	}
	if tag := launchCommandTag(parsed); tag != "fork" {
		t.Fatalf("launchCommandTag() = %q, want fork", tag)
	}
}

// TestInteractiveLaunchRecordsOverrideUsageLikeRust covers the interactive half
// of Rust #65578: the TUI launch observation is followed by one counter for the
// launch and one per distinct canonical key, tagged with the bounded command and
// the embedded daemon classification.
func TestInteractiveLaunchRecordsOverrideUsageLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	// The provider setup wizards are stable and enabled by default, so a launch
	// that could show one reports the auto-start impact as unknown (Rust #65578).
	// Disabling them keeps this case on the plain auto-start classification.
	content := "[analytics]\nenabled = true\n\n[features]\ngcp_setup_wizard = false\ngateway_setup_wizard = false\n\n[otel.metrics_exporter.otlp-http]\nendpoint = \"http://127.0.0.1:4318/v1/metrics\"\nprotocol = \"json\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	previousDetector := daemonWSLDrvfsDetector
	daemonWSLDrvfsDetector = func(string) bool { return false }
	t.Cleanup(func() { daemonWSLDrvfsDetector = previousDetector })
	sink := &recordingTUISink{}
	previousSink := openTUIMetricSink
	openTUIMetricSink = func(*config.Config) (tuiMetricSink, func(), bool) { return sink, func() {}, true }
	t.Cleanup(func() { openTUIMetricSink = previousSink })

	root := &cli.RootOptions{ConfigOverrides: []string{"model=example"}, LaunchCommand: "fork"}
	startInteractiveTUITelemetry(root, "auto_start", "in_process", nil).close()

	var launches, keys int
	for _, call := range sink.all {
		switch call.name {
		case config.OverrideUsageLaunchMetric:
			launches++
			if call.tags["command"] != "fork" || call.tags["sole_daemon_exclusion"] != "auto_start" || call.tags["keys"] != "single" {
				t.Fatalf("launch tags = %#v", call.tags)
			}
		case config.OverrideUsageKeyMetric:
			keys++
			if call.tags["key"] != "model" {
				t.Fatalf("key tags = %#v", call.tags)
			}
		}
	}
	if launches != 1 || keys != 1 {
		t.Fatalf("override observations = %d launch / %d key", launches, keys)
	}
}

// TestDispatchRejectsUnknownLegacyOverridesLikeRust keeps Rust's dispatch-time
// frozen-schema check: an override path the schema does not know fails the
// launch with the dedicated-flag guidance, while the same launch without it
// reaches its command.
func TestDispatchRejectsUnknownLegacyOverridesLikeRust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	err := Run(context.Background(), []string{"-c", "not_a_real_field=1", "features", "list"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "unknown configuration field") {
		t.Fatalf("dispatch error = %v, want the dedicated-flag guidance", err)
	}
	if err := Run(context.Background(), []string{"features", "list"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("dispatch without the override error = %v, want the feature list", err)
	}
}
