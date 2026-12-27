package appserver

import (
	"context"
	"strings"

	"codex_go/auth"
	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/turn"
)

func (r *RuntimeRouter) webSearchOptionsForTurn(cfg *config.Config, params *turn.TurnStartParams) (*turn.WebSearchOptions, error) {
	return r.webSearchOptionsForTurnWithMode(cfg, params, nil)
}

func (r *RuntimeRouter) webSearchOptionsForTurnWithMode(cfg *config.Config, params *turn.TurnStartParams, modeOverride *codexapi.WebSearchMode) (*turn.WebSearchOptions, error) {
	mode := webSearchModeFromConfig(cfg)
	wasExplicit := webSearchModeWasExplicit(cfg, params)
	if modeOverride != nil {
		mode = *modeOverride
		wasExplicit = true
	}
	if cfg == nil || turnStartReviewRuntime(params) || mode == codexapi.WebSearchModeDisabled {
		return nil, nil
	}
	modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params)
	if err != nil {
		return nil, err
	}
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), modelProviderConfig.ProviderID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil {
		return nil, err
	}
	if !providerInfo.IsOpenAI() && !providerInfo.UsesOpenAIActorAuthorization() && !providerInfo.SupportsStandaloneWebSearch {
		return nil, nil
	}
	var snapshot *auth.AuthDotJSON
	if providerInfo.RequiresOpenAIAuth {
		resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			return nil, nil
		}
		snapshot = &resolved.Auth
	}
	// Rust #66498: selecting Search MCP suppresses native search only when Apps
	// is enabled for the turn and managed settings do not require standalone
	// search. Otherwise native routing (including the hosted fallback) stays.
	if searchMCPNativeSearchSuppressed(cfg, snapshot) {
		return nil, nil
	}
	runtimeProvider := model.CreateRuntimeProviderForID(modelProviderConfig.ProviderID, *providerInfo, snapshot)
	capabilities := runtimeProvider.Capabilities()
	if modeOverride == nil {
		// Rust #62894: the turn's permission profile and the provider
		// capabilities decide the effective mode. A model-selected override is
		// already a restriction and keeps its own precedence.
		mode = webSearchModeForTurn(cfg, params, mode, wasExplicit, capabilities.ExternalWebAccess)
	} else {
		mode = mode.RestrictToProviderWebAccess(capabilities.ExternalWebAccess)
	}
	if mode == codexapi.WebSearchModeDisabled {
		return nil, nil
	}
	modelInfo := r.modelInfoForRuntimeWithConfig(modelProviderConfig.Model, cfg)
	if !appStandaloneWebSearchEnabled(capabilities, modelInfo, cfg.FeatureSettings()) {
		return nil, nil
	}
	apiProvider, authHeaders, err := runtimeProvider.APIProviderAndAuth()
	if err != nil {
		return nil, err
	}
	// Rust #58140: standalone web search routes through the thread's workspace
	// backend exactly like a model request, and a routed request never follows a
	// redirect because it carries an origin-scoped account-routing credential.
	// Rust resolves that routing inside WebSearchTool::run, so discovery runs
	// per search request and a failure fails the tool call rather than turn
	// preparation; PrepareRequest keeps the same timing here.
	var prepareRequest func(context.Context) (*turn.WebSearchRequestContext, error)
	if providerInfo.SupportsCodexBackendRoutes() && strings.EqualFold(strings.TrimSpace(providerInfo.Name), model.OpenAIProviderName) {
		baseProvider := apiProvider
		baseAuth := authHeaders
		prepareRequest = func(ctx context.Context) (*turn.WebSearchRequestContext, error) {
			routing, routingErr := r.workspaceRoutingForAccountRead(ctx, snapshot)
			if routingErr != nil {
				return nil, routingErr
			}
			prepared := &turn.WebSearchRequestContext{Provider: baseProvider, Auth: baseAuth}
			if routing == nil {
				return prepared, nil
			}
			// Copy the header map: routing mutates it and the shared base
			// provider must stay on the bootstrap origin for other requests.
			provider := baseProvider
			provider.Headers = baseProvider.Headers.Clone()
			if err := model.ApplyWorkspaceRouting(&provider, routing); err != nil {
				return nil, err
			}
			prepared.Provider = provider
			prepared.RejectRedirects = true
			return prepared, nil
		}
	}
	threadID := ""
	if params != nil {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	nodeReplAutoReviewRequired := modelInfo != nil && modelInfo.ComputerUseReviewRequired()
	metadata := turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
		SessionID:                  threadID,
		ThreadID:                   threadID,
		WindowID:                   r.windowIDForThread(threadID),
		RequestKind:                codexapi.ClientRequestTurn,
		Model:                      modelProviderConfig.Model,
		ReasoningEffort:            appReasoningEffortForTurn(cfg, params),
		NodeReplAutoReviewRequired: &nodeReplAutoReviewRequired,
		NodeReplDisabled:           &modelInfo.NodeReplDisabled,
		AnalyticsEnabled:           r.analyticsEnabledOptionForThread(threadID),
		Extra:                      turn.MergeClientMetadata(cfg.ResponsesAPIClientMetadata(), responsesMetadataFromTurnStart(params)),
		ResponsesAPIMetadata:       cfg.ResponsesAPIMetadata(),
	})
	return &turn.WebSearchOptions{
		SessionID:                threadID,
		Model:                    modelProviderConfig.Model,
		Originator:               turnOriginator(params),
		TurnMetadata:             metadata[codexapi.ClientCodexTurnMetadataHeader],
		Provider:                 apiProvider,
		Auth:                     authHeaders,
		HTTPClient:               r.httpClientForConfig(cfg),
		PrepareRequest:           prepareRequest,
		InputItems:               r.webSearchInputItemsForTurn(threadID, params),
		Settings:                 webSearchSettingsFromConfig(cfg, mode),
		MaxOutputTokens:          turn.WebSearchMaxOutputTokens(modelInfo, cfg.ToolOutputTokenLimit()),
		SupportsLiteratureSearch: modelIncludesExperimentalTool(modelInfo, turn.LiteratureSearchQueryToolName),
	}, nil
}

// modelIncludesExperimentalTool reports whether the catalog model lists the
// capability in experimental_supported_tools (Rust #57542).
func modelIncludesExperimentalTool(modelInfo *model.ModelInfo, name string) bool {
	if modelInfo == nil || strings.TrimSpace(name) == "" {
		return false
	}
	for _, supported := range modelInfo.ExperimentalSupportedTools {
		if strings.TrimSpace(supported) == name {
			return true
		}
	}
	return false
}

// hostedWebSearchToolAllowed mirrors Rust hosted_model_tool_specs (#65815,
// #66498): neither the hosted Responses web_search tool nor the standalone
// executor is emitted when Search MCP can take over, and hosted search also
// gives way to the standalone executor whenever one is registered.
func hostedWebSearchToolAllowed(cfg *config.Config, standaloneRegistered bool, capabilities model.ProviderCapabilities, info *model.ModelInfo, snapshot *auth.AuthDotJSON) bool {
	if searchMCPNativeSearchSuppressed(cfg, snapshot) || standaloneRegistered {
		return false
	}
	return info != nil && !info.UseResponsesLite && capabilities.WebSearch
}

// searchMCPNativeSearchSuppressed reports Rust #66498's suppress_native_search:
// an explicit Search MCP selection hides native search only when Apps is enabled
// for the selected Codex-backend session and managed requirements do not force
// standalone web search.
func searchMCPNativeSearchSuppressed(cfg *config.Config, snapshot *auth.AuthDotJSON) bool {
	if cfg == nil || !searchMCPSelected(cfg) || !cfg.OrchestratorMCPEnabled() {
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
	return authUsesCodexBackend(snapshot)
}

func appStandaloneWebSearchEnabled(capabilities model.ProviderCapabilities, info *model.ModelInfo, featureSettings map[string]bool) bool {
	if info == nil || !capabilities.WebSearch {
		return false
	}
	return info.UseResponsesLite || features.Enabled(featureSettings, "standalone_web_search")
}

func (r *RuntimeRouter) webSearchInputItemsForTurn(threadID string, params *turn.TurnStartParams) []any {
	historyItems, _ := r.historyInputItemsForTurn(threadID)
	items := append([]any(nil), historyItems...)
	if params == nil {
		return items
	}
	var occurred []turn.TurnUserInput
	if len(params.Input) > 0 {
		occurred = params.Input
	}
	if current := userMessageInputItemFromTurnUserInputs(promptFromTurnStart(params), occurred, userInputResponseItemID(userItemUUIDFromTurnStartWithService(params, r.services.Turns))); current != nil {
		items = append(items, current)
	}
	return items
}

func webSearchSettingsFromConfig(cfg *config.Config, mode codexapi.WebSearchMode) *codexapi.SearchSettings {
	return codexapi.SearchSettingsForMode(mode, webSearchToolConfig(cfg))
}

// webSearchModeFromConfig mirrors Rust resolve_web_search_mode (#62894): the
// explicit setting wins, then the legacy feature flags, then the opt-in indexed
// default, then the managed requirement default.
func webSearchModeFromConfig(cfg *config.Config) codexapi.WebSearchMode {
	if cfg == nil {
		return codexapi.WebSearchModeCached
	}
	return cfg.WebSearchModePreference()
}

// webSearchModeWasExplicit reports whether the turn selected the web search
// mode explicitly (Rust Config::web_search_mode_was_explicit plus a
// request-level `web_search` override).
func webSearchModeWasExplicit(cfg *config.Config, params *turn.TurnStartParams) bool {
	if params != nil {
		for key, value := range params.Config {
			if value != nil && config.CanonicalizeKey(strings.TrimSpace(key)) == "web_search" {
				return true
			}
		}
	}
	return cfg.WebSearchModeWasExplicit()
}

// webSearchModeForTurn mirrors Rust resolve_web_search_mode_for_turn: a
// full-access turn promotes cached/live to live, an implicit indexed default
// follows that promotion, and an explicit indexed selection keeps its
// precedence. Modes the provider cannot use fall back to cached.
func webSearchModeForTurn(cfg *config.Config, params *turn.TurnStartParams, preferred codexapi.WebSearchMode, wasExplicit, externalWebAccess bool) codexapi.WebSearchMode {
	if cfg == nil {
		return preferred
	}
	cwd := ""
	if params != nil {
		cwd = strings.TrimSpace(params.CWD)
	}
	return config.ResolveWebSearchModeForTurn(
		preferred,
		wasExplicit,
		turnUsesFullAccessPermissionProfile(cfg, cwd, params),
		cfg.AllowedWebSearchModes(),
		externalWebAccess,
	)
}

// turnUsesFullAccessPermissionProfile mirrors Rust's
// `matches!(permission_profile, PermissionProfile::Disabled)`: the search-mode
// promotion follows the turn's permission profile, independent of the approval
// policy.
func turnUsesFullAccessPermissionProfile(cfg *config.Config, cwd string, params *turn.TurnStartParams) bool {
	resolution, err := turnSandboxPermissionProfile(cfg, cwd, params)
	if err != nil || resolution == nil || resolution.Profile == nil {
		return false
	}
	return resolution.Profile.Disabled
}

func responsesMetadataFromTurnStart(params *turn.TurnStartParams) map[string]string {
	if params == nil {
		return nil
	}
	return params.ResponsesAPIMetadata
}

func webSearchToolConfig(cfg *config.Config) map[string]any {
	if cfg == nil || cfg.Values == nil {
		return nil
	}
	tools, ok := cfg.Values["tools"].(map[string]any)
	if !ok {
		return nil
	}
	webSearch, _ := tools["web_search"].(map[string]any)
	return webSearch
}

func locationFromWebSearchToolConfig(webSearch map[string]any) *codexapi.ApproximateLocation {
	location, ok := webSearch["location"].(map[string]any)
	if !ok || len(location) == 0 {
		return nil
	}
	country := stringPtrIfNotEmpty(stringFromMapAny(location, "country"))
	region := stringPtrIfNotEmpty(stringFromMapAny(location, "region"))
	city := stringPtrIfNotEmpty(stringFromMapAny(location, "city"))
	timezone := stringPtrIfNotEmpty(stringFromMapAny(location, "timezone"))
	if country == nil && region == nil && city == nil && timezone == nil {
		return nil
	}
	return &codexapi.ApproximateLocation{
		Type:     codexapi.LocationApproximate,
		Country:  country,
		Region:   region,
		City:     city,
		Timezone: timezone,
	}
}

func stringFromMapAny(values map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func stringSliceFromMapAny(values map[string]any, keys ...string) []string {
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			continue
		}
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
		}
	}
	return nil
}
