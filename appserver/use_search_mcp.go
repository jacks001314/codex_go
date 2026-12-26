package appserver

import (
	"fmt"
	"reflect"
	"strings"

	"codex_go/apps"
	"codex_go/auth"
	"codex_go/config"
	"codex_go/features"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// searchMCPConnectorID is the Codex Apps connector that hosts web_run
// (Rust codex-api/src/search.rs SEARCH_MCP_CONNECTOR_ID).
const searchMCPConnectorID = "connector_openai_search_service"

// threadConfigOverridesWithUseSearchMcp folds the typed useSearchMcp protocol
// field into the thread's persisted config override snapshot. Rust stores the
// selection in ConfigOverrides rather than the user configuration layer, so the
// value survives thread/resume and thread/fork just like the other typed
// overrides.
func threadConfigOverridesWithUseSearchMcp(values map[string]any, useSearchMcp *bool) map[string]any {
	if useSearchMcp == nil {
		return values
	}
	out := cloneAnyMap(values)
	if out == nil {
		out = map[string]any{}
	}
	out[config.UseSearchMcpConfigKey] = *useSearchMcp
	return out
}

// searchMCPSelected reports whether the client explicitly chose the MCP search
// backend. Omitted routing keeps the existing native/standalone behavior.
func searchMCPSelected(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	selected, ok := cfg.UseSearchMcp()
	return ok && selected
}

func (r *RuntimeRouter) searchMCPOptionsForTurn(cfg *config.Config, params *turn.TurnStartParams) *mcp.SearchMCPOptions {
	selected, present := cfg.UseSearchMcp()
	if !present {
		return nil
	}
	selection := selected
	mode := webSearchModeFromConfig(cfg)
	externalWebAccess := true
	if modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params); err == nil {
		if providerInfo, err := model.ProviderForConfigID(configValues(cfg), modelProviderConfig.ProviderID, stringConfigValue(cfg, "openai_base_url")); err == nil {
			runtimeProvider := model.CreateRuntimeProviderForID(modelProviderConfig.ProviderID, *providerInfo, r.searchMCPAuthSnapshot(cfg, params))
			externalWebAccess = runtimeProvider.Capabilities().ExternalWebAccess
		}
	}
	mode = webSearchModeForTurn(cfg, params, mode, webSearchModeWasExplicit(cfg, params), externalWebAccess)
	threadID := ""
	ephemeral := false
	if params != nil {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	if threadID != "" {
		ephemeral = r.threadIsEphemeral(threadID)
	}
	options := &mcp.SearchMCPOptions{
		UseSearchMCP:  &selection,
		WebSearchMode: string(mode),
		Ephemeral:     ephemeral,
		AppsDisabled:  !r.searchMCPAppsEnabled(cfg, params),
	}
	if webSearch := webSearchToolConfig(cfg); webSearch != nil {
		options.AllowedDomains = stringSliceFromMapAny(webSearch, "allowed_domains", "allowedDomains")
	}
	if err := checkSearchWebRunPolicy(cfg); err != nil {
		options.PolicyError = err.Error()
	}
	return options
}

// searchMCPAppsEnabled mirrors Rust TurnContext::apps_enabled: Apps must be
// enabled for a Codex-backend credential and orchestrator MCP must be on.
func (r *RuntimeRouter) searchMCPAppsEnabled(cfg *config.Config, params *turn.TurnStartParams) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "apps") || !cfg.OrchestratorMCPEnabled() {
		return false
	}
	if !authUsesCodexBackend(r.searchMCPAuthSnapshot(cfg, params)) {
		return false
	}
	return true
}

func (r *RuntimeRouter) searchMCPAuthSnapshot(cfg *config.Config, params *turn.TurnStartParams) *auth.AuthDotJSON {
	if r == nil {
		return nil
	}
	if cfg != nil {
		if modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params); err == nil {
			if providerInfo, err := model.ProviderForConfigID(configValues(cfg), modelProviderConfig.ProviderID, stringConfigValue(cfg, "openai_base_url")); err == nil && providerInfo.RequiresOpenAIAuth {
				if resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout()); err == nil && resolved != nil {
					return &resolved.Auth
				}
				return nil
			}
		}
	}
	if resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout()); err == nil && resolved != nil {
		return &resolved.Auth
	}
	return nil
}

// supportsSearchMCP mirrors Rust ConfigManager::supports_search_mcp (#66701):
// a requested Search MCP backend falls back to native search when the resolved
// configuration cannot run it.
func supportsSearchMCP(cfg *config.Config) bool {
	if cfg == nil || configuredModelProviderID(cfg) != model.OpenAIProviderID {
		return false
	}
	if strings.TrimRight(cfg.ChatGPTBaseURL(), "/") != strings.TrimRight(config.DefaultChatGPTBaseURL, "/") {
		return false
	}
	if cfg.WebSearchModePreference() == "disabled" {
		return false
	}
	if webSearch := webSearchToolConfig(cfg); webSearch != nil {
		if value, ok := webSearch["location"]; ok && value != nil {
			return false
		}
		if value, ok := webSearch["context_size"]; ok && value != nil {
			return false
		}
	}
	return appToolPolicyEvaluatorFor(cfg).Policy(apps.AppToolPolicyInput{
		ConnectorID:     searchMCPConnectorID,
		ToolName:        "search_service.web_run",
		ToolTitle:       "web_run",
		DestructiveHint: &[]bool{false}[0],
		OpenWorldHint:   &[]bool{true}[0],
	}).Enabled
}

func normalizeSearchMCPConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	selected, present := cfg.UseSearchMcp()
	if !present || !selected || supportsSearchMCP(cfg) {
		return cfg
	}
	if cfg.Values == nil {
		cfg.Values = map[string]any{}
	}
	cfg.Values[config.UseSearchMcpConfigKey] = false
	return cfg
}

func (r *RuntimeRouter) normalizedThreadConfigOverrides(record *session.Record, overrides map[string]any, modelID string, providerID string, cwd string) map[string]any {
	if r == nil || len(overrides) == 0 {
		return overrides
	}
	selected, present := overrides[config.UseSearchMcpConfigKey].(bool)
	if !present {
		if raw, ok := overrides[config.UseSearchMcpConfigKey].(string); ok {
			selected, present = strings.EqualFold(strings.TrimSpace(raw), "true"), true
		}
	}
	if !present || !selected {
		return overrides
	}
	threadID := ""
	if record != nil {
		threadID = string(record.ID)
	}
	params := &turn.TurnStartParams{ThreadID: threadID, CWD: cwd, Model: modelID, Config: cloneAnyMap(overrides)}
	if providerID = strings.TrimSpace(providerID); providerID != "" {
		params.Config["model_provider"] = providerID
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return overrides
	}
	if selectedAfter, ok := cfg.UseSearchMcp(); ok && selectedAfter {
		return overrides
	}
	out := cloneAnyMap(overrides)
	if out == nil {
		out = map[string]any{}
	}
	out[config.UseSearchMcpConfigKey] = false
	return out
}

func (r *RuntimeRouter) normalizeThreadConfigRecordByID(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return
	}
	before := threadRecordConfigOverrides(record)
	r.normalizeThreadConfigRecord(record)
	after := threadRecordConfigOverrides(record)
	if reflect.DeepEqual(before, after) {
		return
	}
	_ = r.runtimeSaveThreadRecord(record)
}

func (r *RuntimeRouter) normalizeThreadConfigRecord(record *session.Record) {
	if r == nil || record == nil {
		return
	}
	overrides := threadRecordConfigOverrides(record)
	if len(overrides) == 0 {
		return
	}
	normalized := r.normalizedThreadConfigOverrides(record, overrides, record.Metadata.Model, record.Metadata.ModelProvider, record.Metadata.CWD)
	if normalized == nil {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra["config"] = normalized
}

// checkSearchWebRunPolicy mirrors Rust core/src/search_mcp.rs
// check_web_run_policy for calls that route to the managed search MCP.
func checkSearchWebRunPolicy(cfg *config.Config) error {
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

// checkRawSearchWebRun mirrors Rust search_mcp::check_raw_web_run: a direct
// app-server mcpServer/tool/call may reach web_run only while the thread leaves
// the backend unspecified; the managed MCP path belongs to a model step.
func (r *RuntimeRouter) checkRawSearchWebRun(threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return err
	}
	cfg, err := r.configForThreadRecord(record, nil)
	if err != nil {
		return err
	}
	if err := checkSearchWebRunPolicy(cfg); err != nil {
		return err
	}
	if _, selected := cfg.UseSearchMcp(); selected {
		return fmt.Errorf("Search MCP requires an executing model step")
	}
	return nil
}

// isSearchWebRunTool reports whether an MCP call routes to the search MCP's
// web_run action (Rust search_mcp::registered_route_can_run_web_search).
func isSearchWebRunTool(server string, tool string, meta any) bool {
	server = strings.TrimSpace(server)
	tool = strings.TrimSpace(tool)
	if !strings.EqualFold(server, mcp.RuntimeCodexAppsMCPServerName) {
		return false
	}
	if action, ok := searchMCPResourceAction(codexAppsResourceURI(meta)); ok && action == "web_run" {
		return true
	}
	namespace, action, ok := strings.Cut(tool, ".")
	if !ok || action != "web_run" {
		return false
	}
	return namespace == "search_service" || strings.HasPrefix(namespace, "search_service__service")
}

func isRegisteredSearchWebRunTool(info *mcp.RuntimeToolInfo) bool {
	if info == nil || !info.HostOwnedApps ||
		!strings.EqualFold(strings.TrimSpace(info.ServerName), mcp.RuntimeCodexAppsMCPServerName) ||
		strings.TrimSpace(info.ConnectorID) != searchMCPConnectorID {
		return false
	}
	toolName := strings.TrimSpace(info.Tool.Name)
	if index := strings.LastIndex(toolName, "."); index >= 0 {
		toolName = toolName[index+1:]
	}
	return toolName == "web_run"
}

// searchMCPResourceAction extracts the action segment from a Codex Apps
// resource URI shaped connector_openai_search_service/{target}/{action}.
func searchMCPResourceAction(uri string) (string, bool) {
	segments := strings.Split(strings.Trim(strings.TrimSpace(uri), "/"), "/")
	if len(segments) != 3 || segments[0] != searchMCPConnectorID || segments[1] == "" || segments[2] == "" {
		return "", false
	}
	return segments[2], true
}

// codexAppsResourceURI reads the trusted `_codex_apps.resource_uri` metadata
// from a decoded tool-call payload.
func codexAppsResourceURI(meta any) string {
	values, ok := meta.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{mcp.MCPToolCodexAppsMetaKey, "codex_apps", "codexApps"} {
		entry, ok := values[key].(map[string]any)
		if !ok {
			continue
		}
		if uri, ok := entry["resource_uri"].(string); ok {
			return uri
		}
	}
	return ""
}
