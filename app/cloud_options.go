package app

// Rust #65586 keeps Cloud selection on the CLI that opens threads; Rust #69107
// extends it to fork. The hosted backend owns permissions, the environment, and
// the model of a saved conversation, so explicit local settings it cannot
// enforce are rejected before connecting.

import (
	"errors"
	"fmt"
	"strings"

	"codex_go/cli"
	"codex_go/config"
)

// mergedSessionCloudOptions mirrors Rust's CloudOptions::inherit: the root
// selection reaches a resume or fork command, and the subcommand's own
// environment wins when both name one.
func mergedSessionCloudOptions(opts *cli.SessionOptions, root *cli.RootOptions) (bool, string, bool) {
	enabled := false
	environment := ""
	environmentSet := false
	if root != nil {
		enabled = root.Cloud
		environment = root.CloudEnvironment
		environmentSet = root.CloudEnvironmentSet
	}
	if opts != nil {
		enabled = enabled || opts.Cloud
		if opts.CloudEnvironmentSet {
			environment = opts.CloudEnvironment
			environmentSet = true
		}
	}
	return enabled, environment, environmentSet
}

// validateCloudOptions mirrors Rust CloudOptions::validate: reject explicit
// execution settings the native Cloud backend cannot enforce. When the command
// opens a saved conversation (resume or fork), Cloud manages the environment
// and model, so naming either is refused too.
func validateCloudOptions(cloud bool, environment string, environmentSet bool, shared cli.SharedOptions, overrides []string, useSavedSettings bool) error {
	if !cloud {
		if environmentSet {
			return errors.New("--env requires --cloud")
		}
		return nil
	}
	if shared.OSS || strings.TrimSpace(shared.OSSProvider) != "" ||
		strings.TrimSpace(shared.Profile) != "" || strings.TrimSpace(shared.Sandbox) != "" ||
		shared.DangerouslyBypassApprovalsAndSandbox || shared.DangerouslyBypassHookTrust ||
		shared.Worktree || len(shared.AddDirs) > 0 {
		return errors.New("--cloud cannot apply local provider, profile, permission, or worktree options")
	}
	if environmentSet && strings.TrimSpace(environment) == "" {
		return errors.New("--env requires a saved environment ID")
	}
	parsed, err := config.ParseOverrides(overrides)
	if err != nil {
		return err
	}
	modelOverridden := false
	for _, override := range parsed {
		switch override.Path {
		case "model":
			modelOverridden = true
		case "forced_login_method", "forced_chatgpt_workspace_id", "cli_auth_credentials_store", "features.tui_multi_backend":
		default:
			if strings.HasPrefix(override.Path, "tui.") {
				continue
			}
			return fmt.Errorf("--cloud cannot enforce the local config override %s", override.Path)
		}
	}
	if useSavedSettings && (environmentSet || strings.TrimSpace(shared.Model) != "" || modelOverridden) {
		return errors.New("Cloud manages the environment and model when you resume or fork")
	}
	return nil
}

// validateCloudPermissions mirrors the server-managed permission gate in Rust
// startup_orchestration: approval settings and web search are the server's.
func validateCloudPermissions(cloud bool, shared cli.SharedOptions) error {
	if !cloud {
		return nil
	}
	if strings.TrimSpace(shared.ApprovalPolicy) != "" || shared.ApproveForMe || shared.Search {
		return errors.New("--cloud uses server-managed permissions and web search")
	}
	return nil
}

// validateInteractiveCloudOptions validates the Cloud selection of a TUI launch
// or a session command. Session commands always open a saved conversation.
func validateInteractiveCloudOptions(cloud bool, environment string, environmentSet bool, shared cli.SharedOptions, overrides []string, useSavedSettings bool, includeNonInteractive bool) error {
	if err := validateCloudOptions(cloud, environment, environmentSet, shared, overrides, useSavedSettings); err != nil {
		return err
	}
	if err := validateCloudPermissions(cloud, shared); err != nil {
		return err
	}
	if cloud && includeNonInteractive {
		return errors.New("--include-non-interactive is not supported with --cloud")
	}
	return nil
}

// sessionCloudSharedOptions merges the root and subcommand shared options the
// way Rust's merge_interactive_cli_flags does: the subcommand wins, and a
// flag supplied at either scope counts.
func sessionCloudSharedOptions(opts *cli.SessionOptions, root *cli.RootOptions) cli.SharedOptions {
	var merged cli.SharedOptions
	if root != nil {
		merged = root.Shared
	}
	if opts == nil {
		return merged
	}
	sub := opts.Shared
	merged.OSS = merged.OSS || sub.OSS
	merged.ApproveForMe = merged.ApproveForMe || sub.ApproveForMe
	merged.Search = merged.Search || sub.Search
	merged.DangerouslyBypassApprovalsAndSandbox = merged.DangerouslyBypassApprovalsAndSandbox || sub.DangerouslyBypassApprovalsAndSandbox
	merged.DangerouslyBypassHookTrust = merged.DangerouslyBypassHookTrust || sub.DangerouslyBypassHookTrust
	merged.Worktree = merged.Worktree || sub.Worktree
	if strings.TrimSpace(sub.OSSProvider) != "" {
		merged.OSSProvider = sub.OSSProvider
	}
	if strings.TrimSpace(sub.Profile) != "" {
		merged.Profile = sub.Profile
	}
	if strings.TrimSpace(sub.Sandbox) != "" {
		merged.Sandbox = sub.Sandbox
	}
	if strings.TrimSpace(sub.ApprovalPolicy) != "" {
		merged.ApprovalPolicy = sub.ApprovalPolicy
	}
	if strings.TrimSpace(sub.Model) != "" {
		merged.Model = sub.Model
	}
	if len(sub.AddDirs) > 0 {
		merged.AddDirs = sub.AddDirs
	}
	return merged
}

// sessionCloudConfigOverrides combines the root and subcommand `-c` overrides,
// which is the set Rust validates after prepend_config_flags.
func sessionCloudConfigOverrides(opts *cli.SessionOptions, root *cli.RootOptions) []string {
	overrides := []string(nil)
	if root != nil {
		overrides = append(overrides, root.ConfigOverrides...)
	}
	if opts != nil {
		overrides = append(overrides, opts.ConfigOverrides...)
	}
	return overrides
}

// validateSessionCloudOptions applies the Cloud option rules to a resume or
// fork command: both open a saved conversation, so Cloud owns its environment
// and model (Rust #69107).
func validateSessionCloudOptions(opts *cli.SessionOptions, root *cli.RootOptions) error {
	cloud, environment, environmentSet := mergedSessionCloudOptions(opts, root)
	shared := sessionCloudSharedOptions(opts, root)
	overrides := sessionCloudConfigOverrides(opts, root)
	includeNonInteractive := opts != nil && opts.IncludeNonInteractive
	return validateInteractiveCloudOptions(cloud, environment, environmentSet, shared, overrides, true, includeNonInteractive)
}
