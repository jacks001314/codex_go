package app

import (
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/features"
	codexnetwork "codex_go/network"
)

// localSettingsHTTPClientFactory mirrors Rust LocalSettings::http_client_factory
// (#70165, #70164, #38056). The embedded TUI builds its environment, MCP, model
// catalog and runner clients from this single client-owned factory so the
// launch preferences and the live application network policy stay aligned.
func localSettingsHTTPClientFactory(owner *config.EmbeddedNetworkPolicy, root *cli.RootOptions) *codexnetwork.HTTPClientFactory {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		// Keep the caller's live network policy when config loading fails. The
		// conservative defaults match Rust's client preferences: ignore the
		// system proxy unless explicitly enabled, keep the fallback capability
		// off, and never opt into process-scoped PSP cookies.
		factory := codexnetwork.NewHTTPClientFactory(codexnetwork.HTTPClientOptions{ProtectSensitiveHeaders: true, RespectSystemProxy: false, SystemProxyFallback: false})
		if owner != nil {
			factory = factory.WithNetworkPolicy(owner.Effective())
		} else {
			factory = factory.WithNetworkPolicy(codexnetwork.UnmanagedNetworkPolicy())
		}
		return factory
	}
	settings := loaded.FeatureSettings()
	options := codexnetwork.HTTPClientOptions{
		RespectSystemProxy:      features.Enabled(settings, "respect_system_proxy"),
		SystemProxyFallback:     features.Enabled(settings, "system_proxy_fallback"),
		ProtectSensitiveHeaders: true,
	}
	if features.Enabled(settings, "psp") {
		options.ChatGPTCookies = []string{"oai-chat-psp=true"}
	}
	factory := codexnetwork.NewHTTPClientFactory(options)
	if owner != nil {
		factory = factory.WithNetworkPolicy(owner.Effective())
	} else {
		factory = factory.WithNetworkPolicy(loaded.NetworkPolicy())
	}
	return factory
}
