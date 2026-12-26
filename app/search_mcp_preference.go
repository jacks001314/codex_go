package app

import (
	"encoding/json"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/features"
	codextea "codex_go/tui/tea"
)

func searchMCPPreferenceEnabledFromConfig(cfg *config.Config) bool {
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "prefer_search_mcp")
}

func loadInteractiveSearchMCPPreference(root *cli.RootOptions) bool {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil {
		return false
	}
	return searchMCPPreferenceEnabledFromConfig(loaded)
}

func pinInteractiveSearchMCPPreference(root *cli.RootOptions) {
	if root == nil || root.PreferSearchMCP != nil {
		return
	}
	enabled := loadInteractiveSearchMCPPreference(root)
	root.PreferSearchMCP = &enabled
}

// effectiveSearchMCPPreference returns the launch-owned TUI preference when
// the root has been pinned. Unpinned roots keep the existing configuration
// behavior so direct unit-test callers of helpers see the same defaults.
func effectiveSearchMCPPreference(root *cli.RootOptions) bool {
	if root != nil && root.PreferSearchMCP != nil {
		return *root.PreferSearchMCP
	}
	return loadInteractiveSearchMCPPreference(root)
}

// daemonSupportsSearchMCP mirrors Rust update_versions::daemon_supports_search_mcp.
// Rust parses both sides with semver::Version::parse (without trimming or a v
// prefix), then compares precedence. x/mod/semver uses a v-prefixed grammar and
// accepts some forms semver::Version rejects, so validate the strict grammar
// before delegating precedence comparison.
func daemonSupportsSearchMCP(client string, server string) bool {
	if server == "" {
		return false
	}
	if client == "0.0.0" {
		return server == client
	}
	if !isRustStrictSemver(client) || !isRustStrictSemver(server) {
		return false
	}
	return semver.Compare("v"+server, "v"+client) >= 0
}

// isRustStrictSemver validates the semver::Version grammar: strict
// MAJOR.MINOR.PATCH, an optional dot-separated prerelease, and optional
// dot-separated build metadata. Core and numeric prerelease identifiers reject
// leading zeroes, all integers fit in u64, no whitespace or v prefix is
// accepted, and prerelease/build segments must be non-empty ASCII identifiers.
func isRustStrictSemver(raw string) bool {
	if raw == "" {
		return false
	}
	coreAndPre := raw
	if before, after, ok := strings.Cut(raw, "+"); ok {
		if strings.Contains(after, "+") || !validRustSemverBuild(after) {
			return false
		}
		coreAndPre = before
	}
	if before, after, ok := strings.Cut(coreAndPre, "-"); ok {
		if !validRustSemverPrerelease(after) {
			return false
		}
		coreAndPre = before
	}
	parts := strings.Split(coreAndPre, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !validRustSemverNumeric(part) {
			return false
		}
	}
	return true
}

func validRustSemverNumeric(raw string) bool {
	if raw == "" {
		return false
	}
	if len(raw) > 1 && raw[0] == '0' {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseUint(raw, 10, 64)
	return err == nil
}

func validRustSemverPrerelease(raw string) bool {
	if raw == "" {
		return false
	}
	for _, segment := range strings.Split(raw, ".") {
		if !validRustSemverIdentifier(segment) {
			return false
		}
		if allASCII(rawIsDigit, segment) && !validRustSemverNumeric(segment) {
			return false
		}
	}
	return true
}

func validRustSemverBuild(raw string) bool {
	if raw == "" {
		return false
	}
	for _, segment := range strings.Split(raw, ".") {
		if !validRustSemverIdentifier(segment) {
			return false
		}
	}
	return true
}

func validRustSemverIdentifier(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func rawIsDigit(c byte) bool { return c >= '0' && c <= '9' }

func allASCII(predicate func(byte) bool, raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if !predicate(raw[i]) {
			return false
		}
	}
	return true
}

// isLocalDaemonSearchMCPTarget matches Rust AppServerTarget::LocalDaemon:
// automatic local daemons and explicit --remote attachments naming the verified
// default daemon socket, gated by the launch-owned preference. Explicit
// loopback WebSockets and arbitrary Unix sockets remain Remote.
func isLocalDaemonSearchMCPTarget(root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint) bool {
	if endpoint == nil || endpoint.Kind == appserverdaemon.RemoteEndpointCloud {
		return false
	}
	if !effectiveSearchMCPPreference(root) {
		return false
	}
	if root != nil && strings.TrimSpace(root.Remote) != "" {
		_, verified := verifiedLocalDaemonEndpoint(endpoint)
		return verified
	}
	return endpoint.Kind == appserverdaemon.RemoteEndpointUnixSocket
}

// applySearchMCPPreference implements Rust #66907's request default. Only an
// omitted protocol field receives the default; explicit true/false values win.
func applySearchMCPPreference(params any) any {
	if params == nil {
		return params
	}
	switch typed := params.(type) {
	case appserver.ThreadStartParams:
		if searchMCPThreadStartEligible(&typed) && typed.UseSearchMcp == nil {
			typed.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return typed
	case *appserver.ThreadStartParams:
		if typed == nil {
			return typed
		}
		clone := *typed
		if searchMCPThreadStartEligible(&clone) && clone.UseSearchMcp == nil {
			clone.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return &clone
	case appserver.ThreadResumeParams:
		if typed.UseSearchMcp == nil {
			typed.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return typed
	case *appserver.ThreadResumeParams:
		if typed == nil {
			return typed
		}
		clone := *typed
		if clone.UseSearchMcp == nil {
			clone.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return &clone
	case appserver.ThreadForkParams:
		if !typed.ExperimentalPredictionMode && typed.UseSearchMcp == nil {
			typed.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return typed
	case *appserver.ThreadForkParams:
		if typed == nil {
			return typed
		}
		clone := *typed
		if !clone.ExperimentalPredictionMode && clone.UseSearchMcp == nil {
			clone.UseSearchMcp = searchMCPBoolPtr(true)
		}
		return &clone
	default:
		return params
	}
}

func searchMCPBoolPtr(v bool) *bool { return &v }

func searchMCPThreadStartEligible(params *appserver.ThreadStartParams) bool {
	if params == nil {
		return false
	}
	return !params.ThreadStartSkipsSearchMCPPreference()
}

// searchMCPRequestParams mirrors Rust RemoteAppServerRequestHandle::prefers_search_mcp.
func (c *remoteAppServerTUIClient) searchMCPRequestParams(params any) any {
	if c == nil || !c.preferSearchMcp {
		return params
	}
	return applySearchMCPPreference(params)
}

// encodeSearchMCPParams is a testable seam around JSON request encoding.
func encodeSearchMCPParams(c *remoteAppServerTUIClient, params any) ([]byte, error) {
	return json.Marshal(c.searchMCPRequestParams(params))
}

// sessionSearchMCPPreferenceRoot merges a session subcommand's config
// overrides into a launch root and pins features.prefer_search_mcp before any
// remote request or fork is prepared.
func sessionSearchMCPPreferenceRoot(root *cli.RootOptions, opts *cli.SessionOptions) *cli.RootOptions {
	merged := interactiveSessionRoot(root, opts)
	if opts != nil {
		if strings.TrimSpace(opts.Remote) != "" {
			merged.Remote = opts.Remote
		}
		if strings.TrimSpace(opts.RemoteAuthEnv) != "" {
			merged.RemoteAuthEnv = opts.RemoteAuthEnv
		}
		merged.Cloud = merged.Cloud || opts.Cloud
		if opts.CloudEnvironmentSet {
			merged.CloudEnvironment = opts.CloudEnvironment
			merged.CloudEnvironmentSet = true
		} else if strings.TrimSpace(opts.CloudEnvironment) != "" {
			merged.CloudEnvironment = opts.CloudEnvironment
		}
	}
	pinInteractiveSearchMCPPreference(merged)
	return merged
}

// restoreSearchMCPFeatureSettings keeps the pinned local preference out of
// server-owned feature state rendered by the TUI picker. The active client
// preference lives on RootOptions for the full TUI lifetime.
func restoreSearchMCPFeatureSettings(settings *codextea.SettingsWriteResult, root *cli.RootOptions) {
	if settings == nil {
		return
	}
	if settings.FeatureSettings == nil {
		settings.FeatureSettings = map[string]bool{}
	}
	if effectiveSearchMCPPreference(root) {
		settings.FeatureSettings[searchMCPPreferenceFeatureKey] = true
	} else {
		delete(settings.FeatureSettings, searchMCPPreferenceFeatureKey)
	}
}
