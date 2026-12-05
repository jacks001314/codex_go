package app

import (
	"context"
	"log/slog"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/doctor"
	"codex_go/install"
	codexnetwork "codex_go/network"
	"codex_go/runtimeauth"
	"codex_go/statsig"
)

var startStatsigProcess = statsig.StartProcess

type statsigLaunchMode string

const (
	statsigLaunchEmbeddedCLI    statsigLaunchMode = "embedded-cli"
	statsigLaunchExec           statsigLaunchMode = "exec"
	statsigLaunchAppServer      statsigLaunchMode = "app-server"
	statsigLaunchLocalTUI       statsigLaunchMode = "local-tui"
	statsigLaunchRemoteTUI      statsigLaunchMode = "remote-tui"
	statsigLaunchSandbox        statsigLaunchMode = "sandbox"
	statsigLaunchExecServer     statsigLaunchMode = "exec-server"
	statsigLaunchRemoteExecutor statsigLaunchMode = "remote-executor"
)

func statsigLaunchIdentity(mode statsigLaunchMode) (statsig.Surface, statsig.IdentityKind) {
	switch mode {
	case statsigLaunchEmbeddedCLI:
		return statsig.SurfaceCLI, statsig.IdentityAccount
	case statsigLaunchExec:
		return statsig.SurfaceExec, statsig.IdentityLocalAccount
	case statsigLaunchAppServer:
		return statsig.SurfaceAppServer, statsig.IdentityAccount
	case statsigLaunchLocalTUI:
		return statsig.SurfaceTUI, statsig.IdentityLocalAccount
	case statsigLaunchRemoteTUI:
		return statsig.SurfaceTUI, statsig.IdentityInstallation
	case statsigLaunchSandbox:
		return statsig.SurfaceSandbox, statsig.IdentityLocalAccount
	case statsigLaunchExecServer:
		return statsig.SurfaceExecServer, statsig.IdentityLocalAccount
	case statsigLaunchRemoteExecutor:
		return statsig.SurfaceRemoteExecutor, statsig.IdentityInstallation
	default:
		return "", ""
	}
}

func startStatsigLaunch(ctx context.Context, loaded *config.Config, codexHome string, mode statsigLaunchMode) *statsig.Runtime {
	surface, identity := statsigLaunchIdentity(mode)
	if surface == "" || identity == "" {
		return nil
	}
	return startStatsigHost(ctx, loaded, codexHome, surface, identity)
}

// startStatsigHost centralizes the launch identity, policy-bound transport and
// normal-shutdown ownership shared by Codex surfaces (Rust #64001).
func startStatsigHost(ctx context.Context, loaded *config.Config, codexHome string, surface statsig.Surface, identity statsig.IdentityKind) *statsig.Runtime {
	if loaded == nil {
		return nil
	}
	if loaded.RequiresRemoteConfig() && loaded.CloudConfigLoader() == nil {
		// Rust only starts after ensure_config_server_applied succeeds. A local
		// config that merely declares the requirement must not evaluate against
		// stale or incomplete policy.
		return nil
	}
	options := statsig.StartOptions{
		Config:                 loaded,
		CodexHome:              codexHome,
		Surface:                surface,
		Identity:               identity,
		HTTPClient:             policyHTTPClient(loaded, codexnetwork.NewHTTPClient(loaded.RespectSystemProxyEnabled(), 0)),
		ChatGPTBaseURL:         loaded.ChatGPTBaseURL(),
		ExposureLoggingEnabled: statsigExposureLoggingEnabled(loaded, surface, identity),
		Version:                doctor.Version(),
	}
	if identity == statsig.IdentityAccount || identity == statsig.IdentityLocalAccount {
		store := auth.NewStoreWithOptions(codexHome, authStoreOptionsFromLoadedConfig(loaded))
		options.ResolveAuth = store.Resolve
		options.RuntimeAuth = statsigRuntimeAuthProvider(codexHome, loaded)
	}
	return startStatsigProcess(ctx, options)
}

func statsigRuntimeAuthProvider(codexHome string, loaded *config.Config) *runtimeauth.Provider {
	if loaded == nil || runtimeauth.ClassifyOpenAIDestination(loaded.ChatGPTBaseURL()) != runtimeauth.DestinationSupported {
		return nil
	}
	installationID, err := install.ResolveInstallationID(codexHome)
	if err != nil {
		return nil
	}
	resolvedMode, _ := loaded.RuntimeAuthMode()
	mode := runtimeauth.Mode(resolvedMode)
	return runtimeauth.ProviderForConfig(runtimeauth.ProviderOptions{
		Values:          loaded.Values,
		FeatureSettings: loaded.FeatureSettings(),
		CodexHome:       codexHome,
		InstallationID:  installationID,
		Harness:         "codex-go",
		HarnessVersion:  doctor.Version(),
		Mode:            &mode,
	})
}

func statsigExposureLoggingEnabled(loaded *config.Config, surface statsig.Surface, identity statsig.IdentityKind) bool {
	if loaded == nil || identity == statsig.IdentityInstallation {
		return false
	}
	if identity == statsig.IdentityLocalAccount && surface == statsig.SurfaceExecServer {
		// Rust deliberately provides no analytics default for the local
		// exec-server host, so an unset preference cannot authorize exposure.
		return false
	}
	return loaded.AnalyticsEnabled(true)
}

func finishStatsigHost(ctx context.Context, runtime *statsig.Runtime) {
	statsig.Finish(ctx, runtime)
}

func loadInteractiveStatsigConfig(root *cli.RootOptions) *config.Config {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil {
		slog.Debug("Statsig interactive config is unavailable", "error", err)
		return nil
	}
	return loaded
}
