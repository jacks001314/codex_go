package exec

import (
	"fmt"
	"strconv"
	"strings"

	"codex_go/apps"
	"codex_go/auth"
	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/features"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/session"
)

const searchMCPConnectorID = "connector_openai_search_service"

// resolveExecSearchMCPPreference applies Rust #66907's local CLI/exec default
// after the effective config and authentication have been resolved. Explicit
// launch configuration and explicit request values win over both a pinned TUI
// preference and the feature default. A persisted thread choice is restored
// afterwards and may be superseded by an active pinned true preference, matching
// the remote client's typed thread/resume override.
func resolveExecSearchMCPPreference(req *Request, cfg *config.Config, snapshot *auth.AuthDotJSON) {
	if cfg == nil || req == nil || req.OmitSearchMCPPreference {
		return
	}
	if _, present := cfg.UseSearchMcp(); present {
		return
	}
	if req.Root.PreferSearchMCP != nil {
		if *req.Root.PreferSearchMCP {
			cfg.Values[config.UseSearchMcpConfigKey] = true
		}
		return
	}
	if !features.Enabled(cfg.FeatureSettings(), "prefer_search_mcp") {
		return
	}
	// Search MCP is only a local CLI/exec default. Explicit remote exec keeps
	// the destination server's own routing.
	if strings.TrimSpace(req.Root.Remote) != "" || strings.TrimSpace(req.Exec.Remote) != "" {
		return
	}
	cfg.Values[config.UseSearchMcpConfigKey] = true
	if !execSupportsSearchMCP(cfg) {
		cfg.Values[config.UseSearchMcpConfigKey] = false
	}
}

// execExplicitLaunchSearchMCP reports an effective `use_search_mcp` supplied
// by launch config overrides or flags, as opposed to restored thread history.
func execExplicitLaunchSearchMCP(cfg *config.Config) bool {
	return cfg != nil && execValuesContainSearchMCP(cfg.Values)
}

func execValuesContainSearchMCP(values map[string]any) bool {
	if values == nil {
		return false
	}
	_, present := (&config.Config{Values: values}).UseSearchMcp()
	return present
}

// applyExecResumeSearchMCPPreference applies the #66907 dispatcher to resumed
// exec threads. CLI flags and config override a persisted thread choice; an
// explicit persisted true/false survives an unpinned launch; an active pinned
// true preference overrides only a persisted false. Pinned false does not force
// an override and never turns off an explicit launch choice.
func applyExecResumeSearchMCPPreference(req *Request, cfg *config.Config, launchCfg *config.Config, record *session.Record) {
	if cfg == nil || req == nil || req.OmitSearchMCPPreference || record == nil {
		return
	}
	explicit := launchCfg != nil && execValuesContainSearchMCP(launchCfg.Values)
	if explicit {
		// Launch configuration (CLI flags or -c overrides) is authoritative and
		// must not be overridden by a pinned TUI preference or saved history.
		selected, _ := launchCfg.UseSearchMcp()
		if cfg.Values == nil {
			cfg.Values = map[string]any{}
		}
		cfg.Values[config.UseSearchMcpConfigKey] = selected
	} else if !execValuesContainSearchMCP(cfg.Values) {
		// resolveExecSearchMCPPreference already applied the active feature
		// default or pinned true. Only when neither is present does the saved
		// per-thread choice get restored.
		execRestoreSavedSearchMCPConfig(cfg, record)
	}
	if !explicit && req.Root.PreferSearchMCP != nil && *req.Root.PreferSearchMCP {
		if cfg.Values == nil {
			cfg.Values = map[string]any{}
		}
		cfg.Values[config.UseSearchMcpConfigKey] = true
	}
	if selected, present := cfg.UseSearchMcp(); present && selected && !execSupportsSearchMCP(cfg) {
		cfg.Values[config.UseSearchMcpConfigKey] = false
	}
}

func execSearchMCPConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	selected, present := cfg.UseSearchMcp()
	if !present || !selected {
		return cfg
	}
	if !execSupportsSearchMCP(cfg) {
		cfg.Values[config.UseSearchMcpConfigKey] = false
	}
	return cfg
}

func execSupportsSearchMCP(cfg *config.Config) bool {
	if cfg == nil || execConfiguredModelProviderID(cfg) != model.OpenAIProviderID {
		return false
	}
	if strings.TrimRight(cfg.ChatGPTBaseURL(), "/") != strings.TrimRight(config.DefaultChatGPTBaseURL, "/") {
		return false
	}
	if cfg.WebSearchModePreference() == codexapi.WebSearchModeDisabled {
		return false
	}
	if webSearch := execWebSearchToolConfig(cfg); webSearch != nil {
		if value, ok := webSearch["location"]; ok && value != nil {
			return false
		}
		if value, ok := webSearch["context_size"]; ok && value != nil {
			return false
		}
	}
	policies := apps.NewAppToolPolicyEvaluatorWithRequirements(
		apps.AppsConfigFromValues(cfg.Values),
		appsRequirementsForExecConfig(cfg),
	)
	return policies.Policy(apps.AppToolPolicyInput{
		ConnectorID:     searchMCPConnectorID,
		ToolName:        "search_service.web_run",
		ToolTitle:       "web_run",
		DestructiveHint: &[]bool{false}[0],
		OpenWorldHint:   &[]bool{true}[0],
	}).Enabled
}

func execConfiguredModelProviderID(cfg *config.Config) string {
	return firstNonEmpty(
		strings.TrimSpace(stringConfigValue(cfg, "model_provider")),
		strings.TrimSpace(stringConfigValue(cfg, "modelProvider")),
		model.OpenAIProviderID,
	)
}

func appsRequirementsForExecConfig(cfg *config.Config) apps.AppsRequirements {
	if cfg == nil || cfg.Requirements == nil {
		return nil
	}
	return cfg.Requirements.Apps
}

// execAuthUsesCodexBackend mirrors Rust's Codex backend credential modes.
func execAuthUsesCodexBackend(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens", "headers", "personal-access-token", "agent-identity":
		return true
	default:
		return false
	}
}

func (r *Runner) searchMCPOptionsForRun(
	cfg *config.Config,
	resolvedAuth *auth.ResolvedAuth,
	providerID string,
	modelID string,
	threadID string,
	permissions *config.SandboxPermissionProfileResolution,
	forceLive bool,
	ephemeral bool,
) *mcp.SearchMCPOptions {
	selected, present := cfg.UseSearchMcp()
	if !present {
		return nil
	}
	selection := selected
	mode := execWebSearchMode(cfg, forceLive)
	externalWebAccess := true
	if providerID = strings.TrimSpace(providerID); providerID == "" {
		if id, err := effectiveProvider(nil, cfg); err == nil {
			providerID = id
		}
	}
	var snapshot *auth.AuthDotJSON
	if resolvedAuth != nil {
		snapshot = &resolvedAuth.Auth
	}
	if provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url")); err == nil {
		runtimeProvider := model.CreateRuntimeProviderForID(providerID, *provider, snapshot)
		externalWebAccess = runtimeProvider.Capabilities().ExternalWebAccess
	}
	mode = config.ResolveWebSearchModeForTurn(
		mode,
		forceLive || cfg.WebSearchModeWasExplicit(),
		permissions != nil && permissions.Profile != nil && permissions.Profile.Disabled,
		cfg.AllowedWebSearchModes(),
		externalWebAccess,
	)
	allowedDomains := []string(nil)
	if webSearch := execWebSearchToolConfig(cfg); webSearch != nil {
		if value, ok := webSearch["allowed_domains"]; ok {
			allowedDomains = execStringSliceFromAny(value)
		} else if value, ok := webSearch["allowedDomains"]; ok {
			allowedDomains = execStringSliceFromAny(value)
		}
	}
	options := &mcp.SearchMCPOptions{
		UseSearchMCP:   &selection,
		WebSearchMode:  string(mode),
		AllowedDomains: allowedDomains,
		Ephemeral:      ephemeral,
		AppsDisabled:   !execSearchMCPAppsEnabled(cfg, snapshot),
	}
	if err := execCheckSearchWebRunPolicy(cfg); err != nil {
		options.PolicyError = err.Error()
	}
	_ = modelID
	_ = threadID
	return options
}

func execSearchMCPAppsEnabled(cfg *config.Config, snapshot *auth.AuthDotJSON) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "apps") || !cfg.OrchestratorMCPEnabled() {
		return false
	}
	return execAuthUsesCodexBackend(snapshot)
}

func execCheckSearchWebRunPolicy(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	if allowed := cfg.AllowedWebSearchModes(); len(allowed) > 0 {
		allDisabled := true
		for _, mode := range allowed {
			if mode != "disabled" {
				allDisabled = false
				break
			}
		}
		if allDisabled {
			return fmt.Errorf("Web search is disabled by admin policy")
		}
	}
	selected, ok := cfg.UseSearchMcp()
	if !ok {
		return nil
	}
	if !selected {
		return fmt.Errorf("Client selected native web search")
	}
	if cfg.WebSearchModePreference() == "disabled" {
		return fmt.Errorf("Web search is disabled")
	}
	if features.Enabled(cfg.FeatureSettings(), "standalone_web_search") {
		return fmt.Errorf("Search settings require native web search")
	}
	return nil
}

// execNativeSearchSuppressed mirrors Rust #66498's suppress_native_search:
// an explicit managed selection hides native search only when Apps is enabled
// for a Codex-backend session and requirements do not force standalone search.
func execNativeSearchSuppressed(cfg *config.Config, snapshot *auth.AuthDotJSON) bool {
	if cfg == nil || !cfg.OrchestratorMCPEnabled() {
		return false
	}
	if selected, present := cfg.UseSearchMcp(); !present || !selected {
		return false
	}
	if !features.Enabled(cfg.FeatureSettings(), "apps") {
		return false
	}
	if cfg.Requirements != nil {
		if required, ok := cfg.Requirements.FeatureRequirements["standalone_web_search"]; ok && required {
			return false
		}
	}
	return execAuthUsesCodexBackend(snapshot)
}

func execStringSliceFromAny(value any) []string {
	switch typed := value.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				if text = strings.TrimSpace(text); text != "" {
					out = append(out, text)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func ensureExecRecordExtra(extra map[string]any) map[string]any {
	if extra == nil {
		return map[string]any{}
	}
	return extra
}

// execRestoreSavedSearchMCPConfig restores the persisted per-thread choice
// before the local feature default is considered, so an explicit saved false
// keeps native search across resume and fork (Rust #66907 + thread config
// snapshot persistence).
func execRestoreSavedSearchMCPConfig(cfg *config.Config, record *session.Record) {
	if cfg == nil || record == nil || record.Metadata.Extra == nil {
		return
	}
	overrides, _ := record.Metadata.Extra["config"].(map[string]any)
	if len(overrides) == 0 {
		return
	}
	raw, ok := overrides[config.UseSearchMcpConfigKey]
	if !ok {
		return
	}
	if _, present := cfg.UseSearchMcp(); present {
		return
	}
	switch value := raw.(type) {
	case bool:
		if cfg.Values == nil {
			cfg.Values = map[string]any{}
		}
		cfg.Values[config.UseSearchMcpConfigKey] = value
	case string:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			if cfg.Values == nil {
				cfg.Values = map[string]any{}
			}
			cfg.Values[config.UseSearchMcpConfigKey] = parsed
		}
	}
}
