package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/features"
	modelpkg "codex_go/model"
	codexnetwork "codex_go/network"
	codextui "codex_go/tui"
	"codex_go/tui/onboarding"
	codextea "codex_go/tui/tea"
)

func runInteractiveEntry(ctx context.Context, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	// Rust #47417: settle the terminal identity before onboarding or the first
	// TUI frame so `tui.alternate_screen = "auto"` can keep native scrollback
	// for Apple Terminal over SSH throughout startup.
	stdin = codextea.PrepareTerminal(stdin, stdout)
	if shouldRunInteractiveAuthOnboarding(root, stdin, stdout) {
		cancelled, err := maybeRunGovCloudGuidance(ctx, root, stdin, stdout)
		if err != nil {
			return err
		}
		if cancelled {
			return nil
		}
	}
	if shouldRunInteractiveAuthOnboarding(root, stdin, stdout) {
		remoteEndpoint, err := resolveInteractiveRemoteEndpoint(root)
		if err == nil && remoteEndpoint == nil {
			shouldExit, onboardingErr := runInteractiveAuthOnboarding(ctx, root, stdin, stdout)
			if onboardingErr != nil {
				return onboardingErr
			}
			if shouldExit {
				return nil
			}
		}
	}
	updated, err := runInteractiveUpdatePromptIfNeeded(ctx, root, stdin, stdout, stderr)
	if err != nil {
		return err
	}
	if updated {
		// Rust #58766: an accepted startup update hands off before any
		// app-server connection, so the launch observation must say so instead
		// of being omitted or reported unconfirmed.
		recordInteractiveUpdateHandoffTelemetry(root)
		return nil
	}
	return runInteractive(ctx, root, stdin, stdout, stderr)
}

func shouldRunInteractiveAuthOnboarding(root *cli.RootOptions, stdin io.Reader, stdout io.Writer) bool {
	if !shouldRunInteractiveTUI(stdin, stdout) || strings.TrimSpace(os.Getenv("TERM")) == "dumb" {
		return false
	}
	if root == nil {
		return true
	}
	return strings.TrimSpace(root.Prompt) == ""
}

func runInteractiveAuthOnboarding(ctx context.Context, root *cli.RootOptions, stdin io.Reader, stdout io.Writer) (bool, error) {
	options, shouldShow, err := interactiveAuthOnboardingOptions(root)
	if err != nil || !shouldShow {
		return false, err
	}
	result, err := onboarding.RunAuthFlow(ctx, *options, stdin, stdout)
	if err != nil {
		return false, err
	}
	return result.ShouldExit, nil
}

// setupWizardPossible mirrors Rust startup_orchestration's wizard probe
// (Rust #65578): a provider that still requires OpenAI auth, on the openai
// provider, with a provider setup wizard enabled would show the wizard to a
// logged-out launch, so the daemon's launch eligibility cannot be decided from
// configuration alone.
func setupWizardPossible(loaded *config.Config) bool {
	if loaded == nil {
		return false
	}
	providerID := strings.TrimSpace(interactiveStringFromConfig(loaded.Values, "model_provider"))
	provider, err := modelpkg.ProviderForConfigID(
		loaded.Values,
		providerID,
		interactiveStringFromConfig(loaded.Values, "openai_base_url"),
	)
	if err != nil || !provider.RequiresOpenAIAuth {
		return false
	}
	// Rust's should_show_provider_setup_wizard keeps both wizards on the
	// embedded openai provider; a custom provider stays excluded.
	effectiveProviderID := providerID
	if effectiveProviderID == "" {
		effectiveProviderID = modelpkg.OpenAIProviderID
	}
	if effectiveProviderID != modelpkg.OpenAIProviderID {
		return false
	}
	settings := loaded.FeatureSettings()
	return features.Enabled(settings, "gcp_setup_wizard") || features.Enabled(settings, "gateway_setup_wizard")
}

// gcpSetupWizardRequestedThisLaunch records that the GCP setup wizard will run.
// Rust #59068 keeps that wizard on the embedded server while the Bedrock wizard
// may use the local daemon.
var gcpSetupWizardRequestedThisLaunch bool

func interactiveAuthOnboardingOptions(root *cli.RootOptions) (*onboarding.AuthFlowOptions, bool, error) {
	gcpSetupWizardRequestedThisLaunch = false
	if root != nil && (root.Shared.OSS || strings.TrimSpace(root.Shared.OSSProvider) != "") {
		return nil, false, nil
	}
	codexHome := auth.DefaultCodexHome()
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
	if err != nil {
		return nil, false, fmt.Errorf("failed to load configuration for login: %w", err)
	}
	providerID := interactiveStringFromConfig(loaded.Values, "model_provider")
	provider, err := modelpkg.ProviderForConfigID(loaded.Values, providerID, interactiveStringFromConfig(loaded.Values, "openai_base_url"))
	if err != nil {
		return nil, false, err
	}
	if !provider.RequiresOpenAIAuth {
		return nil, false, nil
	}
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	resolved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
	if err != nil {
		return nil, false, fmt.Errorf("failed to check login status: %w", err)
	}
	if resolved != nil && resolved.Auth.Mode() != "unknown" {
		return nil, false, nil
	}
	noAltScreen := interactiveNoAltScreenFromValues(root, loaded.Values, codextui.TerminalAppOverSSH())
	options := &onboarding.AuthFlowOptions{
		CodexHome:        codexHome,
		StoreOptions:     storeOptions,
		ChatGPTAllowed:   loaded.IsLoginMethodAllowed(config.ForcedLoginMethodChatGPT),
		APIKeyAllowed:    loaded.IsLoginMethodAllowed(config.ForcedLoginMethodAPI),
		ForcedWorkspaces: loaded.EffectiveChatGPTWorkspaces(),
		NoAltScreen:      noAltScreen,
	}
	// Rust #57626 should_show_bedrock_setup_wizard: the wizard is available
	// whenever the effective provider is `openai`, whether it was selected
	// explicitly or left implicit. A custom provider stays excluded even when it
	// requires OpenAI auth, so the id comparison is the gate and
	// RequiresOpenAIAuth alone is not.
	effectiveProviderID := strings.TrimSpace(providerID)
	if effectiveProviderID == "" {
		effectiveProviderID = modelpkg.OpenAIProviderID
	}
	if features.Enabled(loaded.FeatureSettings(), "bedrock_setup_wizard") && effectiveProviderID == modelpkg.OpenAIProviderID {
		discover, setup, loginAPIKey, loginAccessKeys, checkGovCloud := interactiveBedrockCallbacks(codexHome)
		options.BedrockAllowed = true
		options.BedrockDiscover = discover
		options.BedrockSetup = setup
		options.BedrockLoginAPIKey = loginAPIKey
		options.BedrockLoginAccessKeys = loginAccessKeys
		options.BedrockCheckGovCloud = checkGovCloud
	}
	// Rust #57857 should_show_provider_setup_wizard(Feature::GcpSetupWizard):
	// the Google Cloud Vertex AI wizard follows the same embedded/openai gate as
	// Bedrock but is opt-in behind its own feature flag.
	if features.Enabled(loaded.FeatureSettings(), "gcp_setup_wizard") && effectiveProviderID == modelpkg.OpenAIProviderID {
		gcpSetupWizardRequestedThisLaunch = true
		options.GcpAllowed = true
		options.GcpSetup = interactiveGcpCallbacks(codexHome)
	}
	// Rust binds the local application policy to the embedded login flow
	// (tui/src/lib.rs `bind_bootstrap_auth`): the login runs before the effective
	// policy - which can depend on a cloud fetch - exists, so the locally loaded
	// rules are the ones that authorize it. An unrestricted local policy keeps
	// the auth package's own default client.
	if client := policyHTTPClient(loaded, codexnetwork.NewHTTPClient(loaded.RespectSystemProxyEnabled(), 30*time.Second)); client != nil {
		options.HTTPClient = client
	}
	return options, true, nil
}
