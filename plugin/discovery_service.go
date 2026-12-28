package plugin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (s *PluginService) localMarketplacesLocked(includeOpenAICurated bool) []Marketplace {
	marketplaces := make([]Marketplace, 0, len(s.marketplaces))
	for _, marketplace := range s.marketplaces {
		if !includeOpenAICurated && isOpenAICuratedMarketplaceName(marketplace.Name) {
			continue
		}
		marketplaces = append(marketplaces, marketplace)
	}
	if includeOpenAICurated {
		marketplaces = appendImplicitCuratedMarketplace(marketplaces, s.implicitCuratedMarketplaceLocked())
	}
	if s.marketplacePolicy != nil && s.marketplacePolicy.IsRestricted() {
		marketplaces = s.filterMarketplacesByPolicyLocked(marketplaces)
	} else {
		var curated *Marketplace
		if includeOpenAICurated {
			curated = s.implicitCuratedMarketplaceLocked()
		}
		marketplaces = filterReservedMarketplaceSpoofs(marketplaces, curated)
	}
	marketplaces = routeMarketplaces(marketplaces, s.targetCuratedMarketplace)
	sort.SliceStable(marketplaces, func(i, j int) bool { return marketplaces[i].Name < marketplaces[j].Name })
	return marketplaces
}

func (s *PluginService) localDiscoveryMarketplaces(includeOpenAICurated bool) MarketplaceDiscoveryOutcome {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return MarketplaceDiscoveryOutcome{}
	}
	s.mu.Lock()
	marketplaces := s.localMarketplacesLocked(includeOpenAICurated)
	s.mu.Unlock()
	return MarketplaceDiscoveryOutcome{Marketplaces: marketplaces}
}

func (s *PluginService) localDiscoveryInstalledPlugins(includeOpenAICurated bool) MarketplaceDiscoveryOutcome {
	return s.localDiscoveryMarketplaces(includeOpenAICurated)
}

func (s *PluginService) localDiscoverySearch(includeOpenAICurated bool) MarketplaceDiscoveryOutcome {
	return s.localDiscoveryMarketplaces(includeOpenAICurated)
}

func (s *PluginService) localDiscoverySuggestions(ctx context.Context, input *PluginDiscoveryInput) ([]DiscoverableInfo, error) {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return nil, nil
	}
	s.mu.Lock()
	marketplaces := s.localMarketplacesLocked(true)
	storedDetails := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		storedDetails = append(storedDetails, cloneDetail(detail))
	}
	target := s.targetCuratedMarketplace
	policy := s.activationPolicy
	s.mu.Unlock()
	loadedDetails, _ := loadMarketplacePlugins(marketplaces, s.manifests)
	details := routePluginDetails(mergePluginDetails(storedDetails, loadedDetails, policy), target)
	details = s.materializeInstalledDiscoverableDetailsBestEffort(details)
	out := make([]DiscoverableInfo, 0, len(details))
	for i := range details {
		detail := &details[i]
		summary := detail.Summary
		if summary.ID == "" || summary.InstallPolicy == InstallBlocked {
			continue
		}
		if summary.Installed {
			out = append(out, discoverableConnectorCandidatesFromDetail(detail)...)
			continue
		}
		if input != nil && input.RequireConfiguredOrAllowlist &&
			!shouldSuggestPlugin(summary.ID, "", false, input) {
			continue
		}
		out = append(out, discoverablePluginCandidateFromDetail(detail))
	}
	out = dedupeDiscoverableCandidates(out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func shouldSuggestPlugin(id string, remoteID string, matchesInstalledApp bool, input *PluginDiscoveryInput) bool {
	if input == nil {
		return true
	}
	disabled := stringSetForDiscovery(input.DisabledPluginIDs)
	configured := stringSetForDiscovery(input.ConfiguredPluginIDs)
	if discoveryIDMatches(disabled, id, remoteID) {
		return false
	}
	if discoveryIDMatches(configured, id, remoteID) {
		return true
	}
	if matchesInstalledApp {
		return true
	}
	return isToolSuggestAllowlistID(id)
}

func stringSetForDiscovery(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			set[value] = true
		}
	}
	return set
}

func discoveryIDMatches(set map[string]bool, id string, remoteID string) bool {
	if len(set) == 0 {
		return false
	}
	id = strings.TrimSpace(id)
	remoteID = strings.TrimSpace(remoteID)
	return (id != "" && set[id]) || (remoteID != "" && set[remoteID])
}

func isToolSuggestAllowlistID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if parsed, err := ParsePluginId(id); err == nil && parsed != nil && IsToolSuggestFallbackPlugin(parsed) {
		return true
	}
	initAllowlistSet()
	return allowlistSet[id]
}

func (s *PluginService) remoteDiscoverySuggestions(ctx context.Context, input *PluginDiscoveryInput, sources MarketplaceSources) ([]DiscoverableInfo, error) {
	if s == nil || !sources.Remote || sources.RemoteMarketplace() == "" {
		return nil, nil
	}
	if endpointCandidates, ok := s.suggestedDiscoverableCandidates(ctx); ok {
		disabled := map[string]bool{}
		if input != nil {
			disabled = stringSetForDiscovery(input.DisabledPluginIDs)
		}
		filtered := make([]DiscoverableInfo, 0, len(endpointCandidates))
		for _, candidate := range endpointCandidates {
			if discoveryIDMatches(disabled, candidate.ID, candidate.RemotePluginID) {
				continue
			}
			filtered = append(filtered, candidate)
		}
		return filtered, nil
	}
	plugins, _ := s.cachedRemoteDiscoveryPlugins()
	if len(plugins) == 0 {
		return nil, nil
	}
	installedRemoteIDs, installedLocalConnectors := s.remoteDiscoveryInstalledState(sources)
	installedApps := map[string]bool{}
	for _, id := range installedLocalConnectors {
		if id = strings.TrimSpace(id); id != "" {
			installedApps[id] = true
		}
	}
	if input != nil {
		for _, id := range input.LoadedAppConnectorIDs {
			if id = strings.TrimSpace(id); id != "" {
				installedApps[id] = true
			}
		}
	}
	disabled := map[string]bool{}
	if input != nil {
		disabled = stringSetForDiscovery(input.DisabledPluginIDs)
	}
	out := make([]DiscoverableInfo, 0, len(plugins))
	for _, candidate := range plugins {
		remoteID := strings.TrimSpace(candidate.ID)
		name := strings.TrimSpace(candidate.Name)
		if remoteID == "" || name == "" {
			continue
		}
		configID := pluginID(name, RemoteGlobalMarketplaceName)
		if installedRemoteIDs[remoteID] || installedRemoteIDs[configID] {
			continue
		}
		if candidate.InstallationPolicy == InstallBlocked || candidate.Availability == PluginDisabledByAdmin {
			continue
		}
		matchesInstalledApp := false
		for _, appID := range candidate.Release.AppIDs {
			if installedApps[strings.TrimSpace(appID)] {
				matchesInstalledApp = true
				break
			}
		}
		if input != nil && input.RequireConfiguredOrAllowlist &&
			!shouldSuggestPlugin(configID, remoteID, matchesInstalledApp, input) {
			continue
		}
		if discoveryIDMatches(disabled, configID, remoteID) {
			continue
		}
		out = append(out, DiscoverableInfo{
			ID:              configID,
			RemotePluginID:  remoteID,
			Name:            strings.TrimSpace(firstNonEmpty(candidate.Release.DisplayName, name)),
			Description:     strings.TrimSpace(candidate.Release.Description),
			ToolType:        "plugin",
			HasSkills:       len(candidate.Release.Skills) > 0,
			MCPServerNames:  remoteMCPServerNames(candidate.Release.MCPServers),
			AppConnectorIDs: append([]string(nil), candidate.Release.AppIDs...),
		})
	}
	out = dedupeDiscoverableCandidates(out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func remoteMCPServerNames(servers []RemoteCatalogMCPServer) []string {
	if len(servers) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(servers))
	for _, server := range servers {
		name := strings.TrimSpace(server.Key)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (s *PluginService) remoteDiscoveryInstalledState(sources MarketplaceSources) (map[string]bool, []string) {
	installed := map[string]bool{}
	if s == nil {
		return installed, nil
	}
	s.mu.Lock()
	details := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		details = append(details, cloneDetail(detail))
	}
	s.mu.Unlock()
	for _, detail := range details {
		if !detail.Summary.Installed {
			continue
		}
		if id := strings.TrimSpace(detail.Summary.RemotePluginID); id != "" {
			installed[id] = true
		}
		if detail.Summary.MarketplaceName == RemoteGlobalMarketplaceName || detail.Summary.MarketplaceName == RemoteCreatedByMeMarketplaceName ||
			detail.Summary.MarketplaceName == RemoteWorkspaceMarketplaceName || strings.HasPrefix(detail.Summary.MarketplaceName, "workspace-shared-with-me") {
			installed[strings.TrimSpace(detail.Summary.ID)] = true
		}
	}
	if !sources.Local {
		return installed, nil
	}
	seen := map[string]bool{}
	connectors := []string{}
	for i := range details {
		detail := &details[i]
		if !detail.Summary.Installed || !detail.Summary.Enabled {
			continue
		}
		for _, candidate := range discoverableConnectorCandidatesFromDetail(detail) {
			for _, id := range candidate.AppConnectorIDs {
				id = strings.TrimSpace(id)
				if id != "" && !seen[id] {
					seen[id] = true
					connectors = append(connectors, id)
				}
			}
		}
	}
	sort.Strings(connectors)
	return installed, connectors
}

func (s *PluginService) cachedRemoteDiscoveryPlugins() ([]RemoteCatalogPlugin, error) {
	home := strings.TrimSpace(s.CodexHome())
	if home == "" {
		return nil, nil
	}
	entries, err := filepath.Glob(filepath.Join(home, remoteCatalogCacheDir, "*.json"))
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var merged []RemoteCatalogPlugin
	seen := map[string]bool{}
	for _, path := range entries {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			continue
		}
		var cached remoteCatalogCacheFile
		if json.Unmarshal(data, &cached) != nil {
			continue
		}
		for _, plugin := range cached.Plugins {
			if strings.EqualFold(strings.TrimSpace(plugin.Scope), RemoteCatalogScopeGlobal) || strings.TrimSpace(plugin.Scope) == "" {
				id := strings.TrimSpace(plugin.ID)
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				merged = append(merged, plugin)
			}
		}
	}
	return merged, nil
}
