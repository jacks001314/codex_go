package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"codex_go/config"
	execserverclient "codex_go/execserver"
	"codex_go/features"
	"codex_go/plugin"
	"codex_go/session"
	"codex_go/turn"
)

// runtimeStepCapabilitySnapshot freezes the capability inputs captured for one
// sampling step. Environment updates replace the snapshot only when the next
// step begins, so model-visible skills and the skills tools observe the same
// roots for the step that is already running (Rust #50050).
type runtimeStepCapabilitySnapshot struct {
	mu                  sync.RWMutex
	roots               []SelectedCapabilityRoot
	disabledPluginIDs   []string
	pluginCapabilities  []plugin.CapabilitySummary
	pluginCatalogConfig plugin.PluginCatalogConfig
	threadPluginConfig  plugin.PluginsConfigToml
	pluginInstallations map[string]bool
	pluginSkillRoots    []plugin.EnabledSkillRoot
	sandboxContexts     map[string]*execserverclient.FileSystemSandboxContext
	// environmentExecutors freezes the executor generation selected for this
	// step. A nil map means no environment selection was captured; an entry
	// with a nil value records an explicitly unavailable executor.
	environmentExecutors map[string]*EnvironmentRecord
	discoveryV2Cache     *runtimeCapabilityDiscoveryV2Cache
	discoveryV2          *[]execserverclient.ExecutorCapabilityDiscoveryV2Snapshot
	// executorPluginsEnabled is nil until the snapshot is refreshed, so callers
	// can distinguish "not captured" from an explicit feature-off value.
	executorPluginsEnabled *bool
}

func newRuntimeStepCapabilitySnapshot(router *RuntimeRouter, threadID string, params *turn.TurnStartParams) *runtimeStepCapabilitySnapshot {
	return newRuntimeStepCapabilitySnapshotContext(context.Background(), router, threadID, params)
}

func newRuntimeStepCapabilitySnapshotContext(ctx context.Context, router *RuntimeRouter, threadID string, params *turn.TurnStartParams) *runtimeStepCapabilitySnapshot {
	snapshot := &runtimeStepCapabilitySnapshot{}
	if router != nil && router.threads != nil {
		snapshot.discoveryV2Cache = router.threads.capabilityDiscoveryV2Cache(threadID)
	}
	snapshot.refreshContext(ctx, router, threadID, params)
	return snapshot
}

func (r *RuntimeRouter) activeStepCapabilitySnapshot(threadID string) *runtimeStepCapabilitySnapshot {
	if r == nil || r.threads == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	active := r.threads.ActiveTurn(strings.TrimSpace(threadID))
	if active == nil {
		return nil
	}
	return active.StepCapabilities
}

func (s *runtimeStepCapabilitySnapshot) refresh(router *RuntimeRouter, threadID string, params *turn.TurnStartParams) {
	s.refreshContext(context.Background(), router, threadID, params)
}

func (s *runtimeStepCapabilitySnapshot) refreshContext(ctx context.Context, router *RuntimeRouter, threadID string, params *turn.TurnStartParams) {
	if s == nil {
		return
	}
	stepSelections := stepEnvironmentSelections(router, threadID, params)
	environmentExecutors := router.environmentRecordsForSelections(stepSelections)
	roots := router.readySelectedCapabilityRootsForStepWithExecutors(threadID, params, environmentExecutors)
	disabled := append([]string(nil), router.threadDisabledPluginIDs(threadID)...)
	var capabilities []plugin.CapabilitySummary
	var skillRoots []plugin.EnabledSkillRoot
	var sandboxContexts map[string]*execserverclient.FileSystemSandboxContext
	var discoveryV2 *[]execserverclient.ExecutorCapabilityDiscoveryV2Snapshot
	var executorPluginsEnabled *bool
	var catalogConfig plugin.PluginCatalogConfig
	var threadPluginConfig plugin.PluginsConfigToml
	var pluginInstallations map[string]bool
	if router != nil && router.services.Plugins != nil {
		capabilities = cloneRuntimePluginCapabilities(router.services.Plugins.EnabledCapabilities())
		capabilities = filterCanonicalDisabledConnectors(capabilities, router.canonicalDisabledConnectorIDs(disabled))
		skillRoots = cloneRuntimeEnabledSkillRoots(router.services.Plugins.EnabledSkillRoots())
	}
	// The snapshot belongs to the active turn, so its discovery sees that
	// turn's approved filesystem grants (Rust #60461). Turn-less refreshes keep
	// the session-scope view.
	stepTurnID := ""
	if router != nil && router.threads != nil {
		if active := router.threads.ActiveTurn(strings.TrimSpace(threadID)); active != nil {
			stepTurnID = strings.TrimSpace(active.TurnID)
		}
	}
	if router != nil {
		cfg, _ := router.effectiveConfigForTurn(params)
		sandboxContexts, _ = router.executorSkillSandboxContextsForTurn(cfg, turnCWD(params), threadID, stepTurnID, params)
		discoveryV2 = router.executorCapabilityDiscoveryV2ForStep(ctx, threadID, params, cfg, sandboxContexts, s.discoveryV2Cache)
		if discoveryV2 != nil && router.services.Plugins != nil && cfg != nil {
			executorCatalog := plugin.CatalogFromExecutorSnapshots(*discoveryV2)
			// Rust #56530 measures the executor plugin catalog when the
			// discovery it was projected from changes.
			router.recordExecutorPluginCatalog(threadID, executorCatalog)
			merged := plugin.MergePluginCatalogs(executorCatalog, router.services.Plugins.CloudPluginCatalog())
			policy := plugin.PluginsConfigTomlFromValues(cfg.Values)
			catalogConfig = router.pluginCatalogConfigForStep(cfg, params, policy)
			disabled = disabledPluginIDsForCatalog(merged, catalogConfig, policy, disabled)
			pluginInstallations = enabledExecutorPluginInstallations(merged, catalogConfig, policy, disabled)
			capabilities = plugin.MergeCapabilitySummaries(capabilities, merged.CapabilitySummariesWithConfig(catalogConfig, policy))
			threadPluginConfig = policy
			capabilities = filterDisabledPluginCapabilities(disabled, capabilities)
			capabilities = filterCanonicalDisabledConnectors(capabilities, executorCatalogDisabledConnectorIDs(merged, disabled))
		}
		enabled := cfg == nil || features.Enabled(cfg.FeatureSettings(), "plugins")
		executorPluginsEnabled = &enabled
	}

	s.mu.Lock()
	s.roots = roots
	s.disabledPluginIDs = disabled
	s.pluginCapabilities = capabilities
	s.pluginCatalogConfig = catalogConfig
	s.threadPluginConfig = threadPluginConfig
	s.pluginInstallations = pluginInstallations
	s.pluginSkillRoots = skillRoots
	s.sandboxContexts = sandboxContexts
	s.environmentExecutors = environmentExecutors
	s.discoveryV2 = discoveryV2
	s.executorPluginsEnabled = executorPluginsEnabled
	s.mu.Unlock()
}

func enabledExecutorPluginInstallations(catalog *plugin.PluginCatalog, config plugin.PluginCatalogConfig, thread plugin.PluginsConfigToml, disabled []string) map[string]bool {
	if catalog == nil {
		return nil
	}
	blocked := map[string]bool{}
	for _, id := range disabled {
		if id = strings.TrimSpace(id); id != "" {
			blocked[id] = true
		}
	}
	out := map[string]bool{}
	for _, entry := range catalog.Entries {
		allowedByCatalog := entry.IsAllowedBy(config, thread)
		identity := strings.TrimSpace(entry.ID.AsString())
		for _, location := range entry.Locations {
			if location.Kind != plugin.PluginSourceExecutor {
				continue
			}
			enabled := config.InstallationEnablement(location.EnvironmentID, location.PluginID, thread, allowedByCatalog) == plugin.PluginEnabled
			if blocked[strings.TrimSpace(location.PluginID)] || blocked[identity] {
				enabled = false
			}
			out[executorPluginInstallationKey(location.EnvironmentID, location.PluginID)] = enabled
		}
	}
	return out
}

func disabledPluginIDsForCatalog(catalog *plugin.PluginCatalog, config plugin.PluginCatalogConfig, thread plugin.PluginsConfigToml, explicit []string) []string {
	out := append([]string(nil), explicit...)
	seen := map[string]bool{}
	for _, id := range out {
		seen[strings.TrimSpace(id)] = true
	}
	if catalog == nil {
		return out
	}
	for _, entry := range catalog.Entries {
		allowedByCatalog := entry.IsAllowedBy(config, thread)
		for _, location := range entry.Locations {
			if location.Kind != plugin.PluginSourceExecutor ||
				config.InstallationEnablement(location.EnvironmentID, location.PluginID, thread, allowedByCatalog) != plugin.PluginDisabledForThread {
				continue
			}
			id := strings.TrimSpace(location.PluginID)
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func executorPluginInstallationKey(environmentID string, pluginID string) string {
	return strings.TrimSpace(environmentID) + "\x00" + strings.TrimSpace(pluginID)
}

func (r *RuntimeRouter) pluginCatalogConfigForStep(cfg *config.Config, params *turn.TurnStartParams, thread plugin.PluginsConfigToml) plugin.PluginCatalogConfig {
	executors := map[string]plugin.EnvironmentPluginsConfig{}
	if params != nil {
		for _, selection := range params.Environments {
			state, err := environmentConfigStateFromAnyMap(selection)
			if err != nil || state.Kind != EnvironmentConfigReady || state.Config == nil {
				continue
			}
			executors[selectionEnvironmentID(selection)] = cloneEnvironmentPluginsConfig(state.Config.Plugins)
		}
	}
	combined := clonePluginCatalogValues(cfg.Values, executors)
	policy := plugin.NewMarketplacePolicy(nil)
	if cfg.Requirements != nil {
		policy = plugin.NewMarketplacePolicy(cfg.Requirements.Marketplaces)
	}
	home := ""
	if r != nil && r.services.Config != nil {
		home = r.services.Config.CodexHome()
	}
	filtered, _ := policy.FilterPluginConfig(home, combined)
	allowed := map[string]bool{}
	if table, ok := filtered["plugins"].(map[string]any); ok {
		for id := range table {
			if id != plugin.PluginsDefaultConfigKey {
				allowed[id] = true
			}
		}
	}
	return plugin.NewPluginCatalogConfig(thread, executors, allowed)
}

func clonePluginCatalogValues(values map[string]any, executors map[string]plugin.EnvironmentPluginsConfig) map[string]any {
	out := make(map[string]any, len(values)+1)
	for key, value := range values {
		out[key] = value
	}
	plugins := map[string]any{}
	if existing, ok := values["plugins"].(map[string]any); ok {
		for id, value := range existing {
			plugins[id] = value
		}
	}
	for _, settings := range executors {
		for id := range settings.Plugins {
			if _, exists := plugins[id]; !exists {
				plugins[id] = map[string]any{}
			}
		}
	}
	out["plugins"] = plugins
	return out
}

func executorCatalogDisabledConnectorIDs(catalog *plugin.PluginCatalog, disabled []string) map[string]struct{} {
	if catalog == nil || len(disabled) == 0 {
		return nil
	}
	blockedPlugins := map[string]bool{}
	for _, id := range disabled {
		blockedPlugins[strings.TrimSpace(id)] = true
	}
	connectors := map[string]struct{}{}
	seenConnectors := map[string]bool{}
	for _, entry := range catalog.Entries {
		ownerDisabled := blockedPlugins[strings.TrimSpace(entry.ID.AsString())]
		for _, location := range entry.Locations {
			if location.Kind == plugin.PluginSourceExecutor && blockedPlugins[strings.TrimSpace(location.PluginID)] {
				ownerDisabled = true
				break
			}
		}
		for _, connectorID := range entry.ConnectorIDs {
			connectorID = strings.TrimSpace(connectorID)
			if connectorID == "" || seenConnectors[connectorID] {
				continue
			}
			seenConnectors[connectorID] = true
			if ownerDisabled {
				connectors[connectorID] = struct{}{}
			}
		}
	}
	return connectors
}

func (s *runtimeStepCapabilitySnapshot) view() ([]SelectedCapabilityRoot, []string, []plugin.CapabilitySummary, []plugin.EnabledSkillRoot) {
	if s == nil {
		return nil, nil, nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSelectedCapabilityRoots(s.roots),
		append([]string(nil), s.disabledPluginIDs...),
		cloneRuntimePluginCapabilities(s.pluginCapabilities),
		cloneRuntimeEnabledSkillRoots(s.pluginSkillRoots)
}

func (s *runtimeStepCapabilitySnapshot) selectedRoots() []SelectedCapabilityRoot {
	roots, _, _, _ := s.view()
	return roots
}

func (s *runtimeStepCapabilitySnapshot) capabilities() []plugin.CapabilitySummary {
	_, _, capabilities, _ := s.view()
	return capabilities
}

func (s *runtimeStepCapabilitySnapshot) enabledPluginSkillRoots() ([]plugin.EnabledSkillRoot, []string) {
	_, disabled, _, roots := s.view()
	return roots, disabled
}

func (s *runtimeStepCapabilitySnapshot) disabledPluginIDsSnapshot() []string {
	_, disabled, _, _ := s.view()
	return disabled
}

func (s *runtimeStepCapabilitySnapshot) executorPluginEnabled(environmentID string, pluginID string) bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	enabled, known := s.pluginInstallations[executorPluginInstallationKey(environmentID, pluginID)]
	return !known || enabled
}

// executorPluginCatalog projects the step's V2 discovery snapshots. A nil
// result means no V2 inventory was supplied (legacy discovery); an empty
// catalog is a complete empty inventory (Rust #55301).
func (s *runtimeStepCapabilitySnapshot) executorPluginCatalog() *plugin.PluginCatalog {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	snapshots := s.discoveryV2
	s.mu.RUnlock()
	if snapshots == nil {
		return nil
	}
	return plugin.CatalogFromExecutorSnapshots(*snapshots)
}

func (s *runtimeStepCapabilitySnapshot) executorPluginCatalogConfig() (plugin.PluginCatalogConfig, plugin.PluginsConfigToml) {
	if s == nil {
		return plugin.PluginCatalogConfig{}, plugin.PluginsConfigToml{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pluginCatalogConfig.Clone(), clonePluginsConfigToml(s.threadPluginConfig)
}

func clonePluginsConfigToml(config plugin.PluginsConfigToml) plugin.PluginsConfigToml {
	out := plugin.PluginsConfigToml{Plugins: map[string]plugin.PluginConfig{}}
	if config.Default != nil {
		value := *config.Default
		out.Default = &value
	}
	for id, setting := range config.Plugins {
		out.Plugins[id] = setting
	}
	return out
}

func (s *runtimeStepCapabilitySnapshot) environmentExecutor(environmentID string) (*EnvironmentRecord, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.environmentExecutors == nil {
		return nil, false
	}
	record, ok := s.environmentExecutors[strings.TrimSpace(environmentID)]
	return record, ok
}

func (s *runtimeStepCapabilitySnapshot) environmentExecutorsCaptured() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.environmentExecutors != nil
}
func (s *runtimeStepCapabilitySnapshot) executorSandboxContexts() map[string]*execserverclient.FileSystemSandboxContext {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneExecutorSkillSandboxContexts(s.sandboxContexts)
}

func (s *runtimeStepCapabilitySnapshot) executorCapabilityDiscoveryV2() []execserverclient.ExecutorCapabilityDiscoveryV2Snapshot {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.discoveryV2 == nil {
		return nil
	}
	return execserverclient.CloneExecutorCapabilityDiscoveryV2Snapshots(*s.discoveryV2)
}

func (s *runtimeStepCapabilitySnapshot) executorCapabilityDiscoveryV2Enabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.discoveryV2 != nil
}

func (s *runtimeStepCapabilitySnapshot) executorPluginsEnabledForStep() (bool, bool) {
	if s == nil {
		return false, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.executorPluginsEnabled == nil {
		return false, false
	}
	return *s.executorPluginsEnabled, true
}

// readySelectedCapabilityRootsForStep resolves the roots visible to a sampling
// step from the thread's retained roots and the step's environment selections.
// Thread roots are restricted to selected environments first, then refreshed by
// any ready attachment roots reported by the environment manager.
func (r *RuntimeRouter) readySelectedCapabilityRootsForStep(threadID string, params *turn.TurnStartParams) []SelectedCapabilityRoot {
	return r.readySelectedCapabilityRootsForStepWithExecutors(threadID, params, nil)
}

func (r *RuntimeRouter) readySelectedCapabilityRootsForStepWithExecutors(threadID string, params *turn.TurnStartParams, captured map[string]*EnvironmentRecord) []SelectedCapabilityRoot {
	if r == nil || strings.TrimSpace(threadID) == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return nil
	}
	threadRoots := threadSelectedCapabilityRoots(record)
	attachmentRoots := readyAttachmentRootsFromSelections(record)
	if params != nil && params.Environments != nil {
		threadRoots = restrictCapabilityRootsToSelections(threadRoots, params.Environments)
		attachmentRoots = readyAttachmentRootsFromEnvironmentSelections(params.Environments)
	}
	merged := combineSelectedCapabilityRoots(threadRoots, attachmentRoots)
	seen := make(map[string]struct{}, len(merged))
	unique := make([]SelectedCapabilityRoot, 0, len(merged))
	for _, root := range merged {
		if _, duplicate := seen[strings.TrimSpace(root.ID)]; duplicate {
			continue
		}
		seen[strings.TrimSpace(root.ID)] = struct{}{}
		unique = append(unique, root)
	}
	stepSelections := stepEnvironmentSelections(r, threadID, params)
	if r.services.Environment == nil || stepSelections == nil || (params != nil && params.Environments == nil) {
		return unique
	}
	if captured == nil {
		captured = r.environmentRecordsForSelections(stepSelections)
	}
	return r.services.Environment.InspectSelectedCapabilityRootsWithCapturedRecords(unique, captured).ReadyRoots
}

func stepEnvironmentSelections(router *RuntimeRouter, threadID string, params *turn.TurnStartParams) []map[string]any {
	if params != nil && params.Environments != nil {
		return params.Environments
	}
	if router != nil {
		return router.threadEnvironmentSelections(threadID)
	}
	return nil
}

func readyAttachmentRootsFromEnvironmentSelections(selections []map[string]any) []SelectedCapabilityRoot {
	var roots []SelectedCapabilityRoot
	for _, selection := range selections {
		state, err := environmentConfigStateFromAnyMap(selection)
		if err != nil || state.Kind != EnvironmentConfigReady || state.Config == nil {
			continue
		}
		roots = append(roots, cloneSelectedCapabilityRoots(state.Config.SelectedCapabilityRoots)...)
	}
	return roots
}

func cloneRuntimeEnabledSkillRoots(roots []plugin.EnabledSkillRoot) []plugin.EnabledSkillRoot {
	if roots == nil {
		return nil
	}
	return append([]plugin.EnabledSkillRoot(nil), roots...)
}

func cloneRuntimePluginCapabilities(capabilities []plugin.CapabilitySummary) []plugin.CapabilitySummary {
	if capabilities == nil {
		return nil
	}
	out := make([]plugin.CapabilitySummary, len(capabilities))
	for i, capability := range capabilities {
		out[i] = capability
		out[i].MCPServers = append([]string(nil), capability.MCPServers...)
		out[i].AppConnectors = append([]string(nil), capability.AppConnectors...)
		out[i].Apps = append([]plugin.AppSummary(nil), capability.Apps...)
		out[i].AppTemplates = append([]plugin.AppTemplateSummary(nil), capability.AppTemplates...)
	}
	return out
}

func cloneExecutorSkillSandboxContexts(contexts map[string]*execserverclient.FileSystemSandboxContext) map[string]*execserverclient.FileSystemSandboxContext {
	if contexts == nil {
		return nil
	}
	out := make(map[string]*execserverclient.FileSystemSandboxContext, len(contexts))
	for environmentID, context := range contexts {
		if context == nil {
			out[environmentID] = nil
			continue
		}
		copy := *context
		copy.Permissions = append(json.RawMessage(nil), context.Permissions...)
		copy.WorkspaceRoots = append([]string(nil), context.WorkspaceRoots...)
		out[environmentID] = &copy
	}
	return out
}
