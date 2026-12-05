package app

import (
	"context"
	"testing"

	"codex_go/config"
	"codex_go/runtimeauth"
	"codex_go/statsig"
)

func TestStatsigLaunchModesLikeRust(t *testing.T) {
	tests := []struct {
		name     string
		mode     statsigLaunchMode
		surface  statsig.Surface
		identity statsig.IdentityKind
	}{
		{name: "embedded CLI", mode: statsigLaunchEmbeddedCLI, surface: statsig.SurfaceCLI, identity: statsig.IdentityAccount},
		{name: "exec", mode: statsigLaunchExec, surface: statsig.SurfaceExec, identity: statsig.IdentityLocalAccount},
		{name: "app server", mode: statsigLaunchAppServer, surface: statsig.SurfaceAppServer, identity: statsig.IdentityAccount},
		{name: "connected local TUI", mode: statsigLaunchLocalTUI, surface: statsig.SurfaceTUI, identity: statsig.IdentityLocalAccount},
		{name: "connected remote TUI", mode: statsigLaunchRemoteTUI, surface: statsig.SurfaceTUI, identity: statsig.IdentityInstallation},
		{name: "sandbox", mode: statsigLaunchSandbox, surface: statsig.SurfaceSandbox, identity: statsig.IdentityLocalAccount},
		{name: "exec server", mode: statsigLaunchExecServer, surface: statsig.SurfaceExecServer, identity: statsig.IdentityLocalAccount},
		{name: "remote executor", mode: statsigLaunchRemoteExecutor, surface: statsig.SurfaceRemoteExecutor, identity: statsig.IdentityInstallation},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			surface, identity := statsigLaunchIdentity(test.mode)
			if surface != test.surface || identity != test.identity {
				t.Fatalf("statsigLaunchIdentity(%q) = (%q, %q), want (%q, %q)", test.mode, surface, identity, test.surface, test.identity)
			}
		})
	}
	surface, identity := statsigLaunchIdentity("unknown")
	if surface != "" || identity != "" {
		t.Fatalf("unknown launch identity = (%q, %q), want disabled", surface, identity)
	}
}

func TestStartStatsigHostIdentityAndManagedConfigGuardLikeRust(t *testing.T) {
	previous := startStatsigProcess
	defer func() { startStatsigProcess = previous }()
	var calls []statsig.StartOptions
	startStatsigProcess = func(_ context.Context, options statsig.StartOptions) *statsig.Runtime {
		calls = append(calls, options)
		return nil
	}

	required := &config.Config{
		Values:       map[string]any{"features": map[string]any{"statsig_gates": true}},
		Requirements: &config.ConfigRequirements{ConfigServer: &config.ConfigServer{}},
	}
	if runtime := startStatsigHost(context.Background(), required, t.TempDir(), statsig.SurfaceAppServer, statsig.IdentityAccount); runtime != nil {
		t.Fatal("unapplied required config server started Statsig")
	}
	if len(calls) != 0 {
		t.Fatalf("unapplied required config server calls = %d, want 0", len(calls))
	}

	home := t.TempDir()
	loaded := &config.Config{Values: map[string]any{
		"features":         map[string]any{"statsig_gates": true},
		"chatgpt_base_url": "https://chatgpt.example/backend-api/",
	}}
	startStatsigHost(context.Background(), loaded, home, statsig.SurfaceExecServer, statsig.IdentityAccount)
	startStatsigHost(context.Background(), loaded, home, statsig.SurfaceRemoteExecutor, statsig.IdentityInstallation)
	if len(calls) != 2 {
		t.Fatalf("start calls = %d, want 2", len(calls))
	}
	account := calls[0]
	if account.CodexHome != home || account.Surface != statsig.SurfaceExecServer || account.Identity != statsig.IdentityAccount || account.ResolveAuth == nil || account.HTTPClient == nil || account.ChatGPTBaseURL != "https://chatgpt.example/backend-api/" || account.Version == "" {
		t.Fatalf("account options = %#v", account)
	}
	installation := calls[1]
	if installation.Surface != statsig.SurfaceRemoteExecutor || installation.Identity != statsig.IdentityInstallation || installation.ResolveAuth != nil || installation.RuntimeAuth != nil || installation.HTTPClient == nil || installation.ExposureLoggingEnabled {
		t.Fatalf("installation options = %#v", installation)
	}
	if !account.ExposureLoggingEnabled {
		t.Fatal("serving-account exposure logging defaulted off")
	}

	startStatsigHost(context.Background(), loaded, home, statsig.SurfaceExecServer, statsig.IdentityLocalAccount)
	if calls[2].ExposureLoggingEnabled {
		t.Fatal("local exec-server exposure logging defaulted on")
	}
	loaded.Values["analytics"] = map[string]any{"enabled": false}
	startStatsigHost(context.Background(), loaded, home, statsig.SurfaceTUI, statsig.IdentityLocalAccount)
	if calls[3].ExposureLoggingEnabled {
		t.Fatal("analytics opt-out enabled local TUI exposures")
	}
	loaded.Values["analytics"] = map[string]any{"enabled": true}
	startStatsigHost(context.Background(), loaded, home, statsig.SurfaceTUI, statsig.IdentityLocalAccount)
	if !calls[4].ExposureLoggingEnabled {
		t.Fatal("analytics opt-in did not enable local TUI exposures")
	}

	runtimeLoaded := &config.Config{Values: map[string]any{
		"features": map[string]any{
			"statsig_gates":           true,
			"runtime_agent_instances": true,
		},
		"chatgpt_base_url": "https://chatgpt.com/backend-api/",
	}}
	requiredMode := config.RuntimeAuthModeAssertionOnly
	runtimeLoaded.Requirements = &config.ConfigRequirements{RuntimeAuthMode: &requiredMode}
	startStatsigHost(context.Background(), runtimeLoaded, home, statsig.SurfaceAppServer, statsig.IdentityAccount)
	if calls[5].ResolveAuth == nil || calls[5].RuntimeAuth == nil {
		t.Fatalf("account Statsig runtime auth was not wired: %+v", calls[5])
	}
	provider, ok := calls[5].RuntimeAuth.(*runtimeauth.Provider)
	if !ok || provider.Mode != runtimeauth.ModeAssertionOnly {
		t.Fatalf("Statsig runtime auth mode = %#v, want managed assertion-only", calls[5].RuntimeAuth)
	}
}
