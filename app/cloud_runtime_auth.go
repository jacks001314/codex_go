package app

import (
	"net/http"

	"codex_go/chatgptapi"
	"codex_go/config"
	"codex_go/install"
	"codex_go/runtimeauth"
)

// runtimeAuthProviderForCloud resolves runtime credentials per request when the
// runtime agent instance feature is enabled (Rust #59572). Custom or otherwise
// untrusted destinations keep their own authentication, and a host without an
// installation id falls back to static headers.
func runtimeAuthProviderForCloud(codexHome string, cfg *config.Config, baseURL string) chatgptapi.CloudRuntimeAuth {
	if cfg == nil || runtimeauth.ClassifyOpenAIDestination(baseURL) != runtimeauth.DestinationSupported {
		return nil
	}
	installationID, err := install.ResolveInstallationID(codexHome)
	if err != nil {
		return nil
	}
	// Rust #60014: a managed `features.runtime_agent_instances.mode`
	// requirement wins over the configured mode.
	resolvedMode, _ := cfg.RuntimeAuthMode()
	mode := runtimeauth.Mode(resolvedMode)
	provider := runtimeauth.ProviderForConfig(runtimeauth.ProviderOptions{
		Values:          cfg.Values,
		FeatureSettings: cfg.FeatureSettings(),
		CodexHome:       codexHome,
		InstallationID:  installationID,
		Harness:         "codex-go",
		Mode:            &mode,
	})
	if provider == nil {
		return nil
	}
	return provider
}

func mergeHTTPHeadersLocal(dst http.Header, src http.Header) {
	for key, values := range src {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
