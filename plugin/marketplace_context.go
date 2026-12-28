package plugin

import (
	"encoding/json"
	"sort"
	"strings"
)

// MarketplaceConfigScope is one repository/global configuration scope used to
// resolve marketplaces for a plugin/list request. It mirrors Rust
// PluginMarketplaceScope.
type MarketplaceConfigScope struct {
	CWD    string
	Values map[string]any
	Reload MarketplaceConfigReload
}

// ResolveMarketplaceContext lists configured and auto-discovered marketplaces
// for all enabled scopes, preserving first-source precedence across scopes.
func (s *PluginService) ResolveMarketplaceContext(scopes []MarketplaceConfigScope, states ConfiguredPluginStates) ([]PluginMarketplaceEntry, []MarketplaceLoadErrorInfo) {
	entries, _, loadErrors := s.resolveMarketplaceContext(scopes, states)
	return entries, loadErrors
}

// resolveMarketplaceContext also returns the host-internal details, which keep
// the marketplace manifest fallback bytes needed to compare materialized Git
// and NPM sources during cache refresh (Rust #70614).
func (s *PluginService) resolveMarketplaceContext(scopes []MarketplaceConfigScope, states ConfiguredPluginStates) ([]PluginMarketplaceEntry, []PluginDetail, []MarketplaceLoadErrorInfo) {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return nil, nil, nil
	}
	selection := NewMarketplaceSelection()
	var entries []PluginMarketplaceEntry
	var details []PluginDetail
	var loadErrors []MarketplaceLoadErrorInfo
	for _, scope := range scopes {
		resolved, resolvedDetails, errs := s.resolveConfigMarketplacesForCWD(scope.Values, scope.CWD, selection, &states)
		entries = append(entries, resolved...)
		details = append(details, resolvedDetails...)
		loadErrors = append(loadErrors, errs...)
	}
	return entries, details, loadErrors
}

// NonCuratedCacheRefreshRequestForMarketplaces builds the request-wide refresh
// request from resolved marketplace entries, mirroring
// PluginMarketplaceContext::non_curated_cache_refresh_request (#70614).
func (s *PluginService) NonCuratedCacheRefreshRequestForMarketplaces(entries []PluginMarketplaceEntry, states ConfiguredPluginStates) (NonCuratedCacheRefreshRequest, bool) {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return NonCuratedCacheRefreshRequest{}, false
	}
	request := NonCuratedCacheRefreshRequest{
		Mode:    NonCuratedCacheRefreshIfVersionChanged,
		GitMode: PluginGitAutomatic,
	}
	for _, entry := range entries {
		if IsReservedMarketplaceName(entry.Name) {
			continue
		}
		marketplacePath := ""
		if entry.Path != nil {
			marketplacePath = strings.TrimSpace(*entry.Path)
		}
		if marketplacePath == "" {
			marketplacePath = strings.TrimSpace(entry.Name)
		}
		// Rust ConfiguredMarketplace.path is the AbsolutePathBuf of the
		// marketplace.json file; every non-curated marketplace contributes a
		// root even when no configured plugin is selected from it.
		request.Roots = append(request.Roots, marketplacePath)
		for _, pluginSummary := range entry.Plugins {
			id := strings.TrimSpace(pluginSummary.ID)
			if id == "" || !states.configured[id] {
				continue
			}
			source := clonePluginSource(pluginSummary.Source)
			localVersion := configuredPluginLocalVersion(pluginSummary)
			request.ConfiguredPluginSources = append(request.ConfiguredPluginSources, NonCuratedPluginSource{
				MarketplacePath: marketplacePath,
				PluginKey:       id,
				Source:          source,
				LocalVersion:    localVersion,
			})
		}
	}
	if len(request.ConfiguredPluginSources) == 0 {
		return NonCuratedCacheRefreshRequest{}, false
	}
	sort.Strings(request.Roots)
	// Deduplicate roots while keeping sorted order.
	roots := request.Roots[:0]
	for _, root := range request.Roots {
		if len(roots) == 0 || roots[len(roots)-1] != root {
			roots = append(roots, root)
		}
	}
	request.Roots = roots
	sort.SliceStable(request.ConfiguredPluginSources, func(i, j int) bool {
		if request.ConfiguredPluginSources[i].MarketplacePath == request.ConfiguredPluginSources[j].MarketplacePath {
			return request.ConfiguredPluginSources[i].PluginKey < request.ConfiguredPluginSources[j].PluginKey
		}
		return request.ConfiguredPluginSources[i].MarketplacePath < request.ConfiguredPluginSources[j].MarketplacePath
	})
	// The caller only passes the first-source entry for a duplicate ID;
	// retain that precedence for direct embedders passing combined entries.
	seen := map[string]bool{}
	deduped := request.ConfiguredPluginSources[:0]
	for _, source := range request.ConfiguredPluginSources {
		if seen[source.PluginKey] {
			continue
		}
		seen[source.PluginKey] = true
		deduped = append(deduped, source)
	}
	request.ConfiguredPluginSources = deduped
	return request, true
}

func (s *PluginService) nonCuratedCacheRefreshRequestForDetails(details []PluginDetail, states ConfiguredPluginStates) (NonCuratedCacheRefreshRequest, bool) {
	entries := make([]PluginMarketplaceEntry, 0, len(details))
	for _, detail := range details {
		summary := cloneSummary(detail.Summary)
		entryIndex := -1
		for i := range entries {
			if entries[i].Name == detail.MarketplaceName {
				entryIndex = i
				break
			}
		}
		if entryIndex < 0 {
			entries = append(entries, PluginMarketplaceEntry{Name: detail.MarketplaceName})
			entryIndex = len(entries) - 1
		}
		entries[entryIndex].Plugins = append(entries[entryIndex].Plugins, summary)
	}
	request, ok := s.NonCuratedCacheRefreshRequestForMarketplaces(entries, states)
	if !ok {
		return NonCuratedCacheRefreshRequest{}, false
	}
	// Restore manifest fallback contents for version comparison.
	for i := range request.ConfiguredPluginSources {
		for _, detail := range details {
			if detail.Summary.ID != request.ConfiguredPluginSources[i].PluginKey {
				continue
			}
			request.ConfiguredPluginSources[i].manifestFallback = append([]byte(nil), detail.manifestFallback...)
			request.ConfiguredPluginSources[i].localVersionFromMarketplace = configuredPluginLocalVersionFromDetail(detail)
			break
		}
	}
	return request, true
}

func configuredPluginLocalVersion(summary PluginSummary) *string {
	if pluginSourceIsInstallMaterialized(&summary.Source) {
		// Materialized sources use the marketplace entry's manifest fallback
		// version for cache comparison; the installed store version is only
		// used for display (Rust #70614).
		return cloneStringPtr(summary.Version)
	}
	if summary.Version != nil {
		return cloneStringPtr(summary.Version)
	}
	return cloneStringPtr(summary.LocalVersion)
}

func configuredPluginLocalVersionFromDetail(detail PluginDetail) *string {
	if pluginSourceIsInstallMaterialized(&detail.Summary.Source) {
		if len(detail.manifestFallback) > 0 {
			manifest := parseMarketplaceFallbackManifest("/", detail.manifestFallback, disabledManifestCache())
			if manifest != nil && strings.TrimSpace(manifest.Version) != "" {
				return stringPtrIfNotEmpty(manifest.Version)
			}
			var raw struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(detail.manifestFallback, &raw); err == nil && strings.TrimSpace(raw.Version) != "" {
				return stringPtrIfNotEmpty(raw.Version)
			}
		}
		return nil
	}
	if detail.Summary.Version != nil {
		return cloneStringPtr(detail.Summary.Version)
	}
	return cloneStringPtr(detail.Summary.LocalVersion)
}

// MarketplaceScopesChanged reports whether any plugin in the request is still
// configured across the given scopes and whether explicitly configured source
// metadata still matches the request.
func MarketplaceScopesChanged(scopes []MarketplaceConfigScope, request NonCuratedCacheRefreshRequest) error {
	configured := map[string]bool{}
	for _, scope := range scopes {
		values := scope.Values
		if scope.Reload != nil {
			current, err := scope.Reload()
			if err != nil {
				return err
			}
			values = current
		}
		states := ConfiguredPluginStatesFromValues(values)
		for id, ok := range states.configured {
			if ok {
				configured[id] = true
			}
		}
		for id, detail := range configuredDetailsByID(values) {
			for _, source := range request.ConfiguredPluginSources {
				if source.PluginKey != id {
					continue
				}
				if explicitConfigSource(detail) {
					if !sameConfiguredSource(detail.Summary.Source, source.Source) {
						return &configuredPluginChangedError{id: id}
					}
				}
			}
		}
	}
	for _, source := range request.ConfiguredPluginSources {
		if source.PluginKey != "" && !configured[source.PluginKey] {
			return &configuredPluginChangedError{id: source.PluginKey}
		}
	}
	return nil
}

type configuredPluginChangedError struct {
	id string
}

func (e *configuredPluginChangedError) Error() string {
	return "configured plugin \"" + e.id + "\" changed while refresh was pending"
}

func configuredDetailsByID(values map[string]any) map[string]PluginDetail {
	out := map[string]PluginDetail{}
	for _, detail := range configuredPluginsFromConfig(values, disabledManifestCache()) {
		out[detail.Summary.ID] = detail
	}
	return out
}

func explicitConfigSource(detail PluginDetail) bool {
	// The structured detail loses whether enabled-only config omitted source.
	// A non-default Local path or a remote URL/Package is only populated from
	// explicit config metadata in configuredPluginsFromConfig. Source.Type is
	// defaulted to "local" when omitted, so an empty Path means metadata-only.
	source := detail.Summary.Source
	switch strings.ToLower(strings.TrimSpace(source.Type)) {
	case "local", "":
		return strings.TrimSpace(source.Path) != ""
	case "git", "git-subdir":
		return strings.TrimSpace(source.URL) != ""
	case "npm":
		return strings.TrimSpace(source.Package) != ""
	default:
		return true
	}
}

func sameConfiguredSource(left, right PluginSource) bool {
	if !strings.EqualFold(strings.TrimSpace(left.Type), strings.TrimSpace(right.Type)) {
		return false
	}
	if strings.TrimSpace(left.URL) != strings.TrimSpace(right.URL) {
		return false
	}
	if strings.TrimSpace(left.Path) != strings.TrimSpace(right.Path) {
		return false
	}
	if strings.TrimSpace(left.Package) != strings.TrimSpace(right.Package) {
		return false
	}
	return strings.TrimSpace(stringPtrValue(left.RefName)) == strings.TrimSpace(stringPtrValue(right.RefName)) &&
		strings.TrimSpace(stringPtrValue(left.SHA)) == strings.TrimSpace(stringPtrValue(right.SHA))
}

// RefreshNonCuratedPluginCacheForScopes resolves the request-wide marketplaces
// and synchronously refreshes configured non-curated plugins (Rust
// refresh_non_curated_plugin_cache_for_context + PluginGitMode::Manual).
func (s *PluginService) RefreshNonCuratedPluginCacheForScopes(scopes []MarketplaceConfigScope, states ConfiguredPluginStates) bool {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return false
	}
	request, ok := s.refreshRequestForScopes(scopes, states)
	if !ok {
		return false
	}
	request.Mode = NonCuratedCacheRefreshIfVersionChanged
	request.GitMode = PluginGitManual
	return s.RefreshNonCuratedPluginCache(request)
}

// StartNonCuratedCacheRefreshForScopes resolves the request-wide marketplaces
// and schedules a background refresh for configured non-curated plugins.
func (s *PluginService) StartNonCuratedCacheRefreshForScopes(scopes []MarketplaceConfigScope, states ConfiguredPluginStates, onChanged EffectivePluginsChangedCallback) bool {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return false
	}
	request, ok := s.refreshRequestForScopes(scopes, states)
	if !ok {
		return false
	}
	request.Mode = NonCuratedCacheRefreshIfVersionChanged
	request.GitMode = PluginGitAutomatic
	return s.scheduleNonCuratedPluginCacheRefresh(request, onChanged)
}

func (s *PluginService) refreshRequestForScopes(scopes []MarketplaceConfigScope, states ConfiguredPluginStates) (NonCuratedCacheRefreshRequest, bool) {
	_, details, _ := s.resolveMarketplaceContext(scopes, states)
	request, ok := s.nonCuratedCacheRefreshRequestForDetails(details, states)
	if !ok {
		return NonCuratedCacheRefreshRequest{}, false
	}
	request.validate = func() error { return MarketplaceScopesChanged(scopes, request) }
	return request, true
}

// RefreshInstalledNonCuratedPluginCache synchronously refreshes the installed
// non-curated sources on a router without a Config service. It mirrors the
// sync branch of plugin/list for direct PluginService embedders.
func (s *PluginService) RefreshInstalledNonCuratedPluginCache(force bool) bool {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return false
	}
	request, ok := s.installedNonCuratedCacheRefreshRequest(force)
	if !ok {
		return false
	}
	request.GitMode = PluginGitManual
	return s.RefreshNonCuratedPluginCache(request)
}

func (s *PluginService) installedNonCuratedCacheRefreshRequest(force bool) (NonCuratedCacheRefreshRequest, bool) {
	request := NonCuratedCacheRefreshRequest{Mode: NonCuratedCacheRefreshIfVersionChanged, GitMode: PluginGitAutomatic}
	if force {
		request.Mode = NonCuratedCacheRefreshForceReinstall
	}
	s.mu.Lock()
	for _, detail := range s.plugins {
		if !detail.Summary.Installed || IsReservedMarketplaceName(detail.Summary.MarketplaceName) || !pluginDetailHasRefreshableSource(&detail) {
			continue
		}
		marketplacePath := ""
		if detail.MarketplacePath != nil {
			marketplacePath = *detail.MarketplacePath
		}
		source := clonePluginSource(detail.Summary.Source)
		if strings.EqualFold(strings.TrimSpace(source.Type), "local") && strings.TrimSpace(source.Path) == "" {
			source.Path = pluginRootFromManifestPath(detail.ManifestPath)
		}
		request.Roots = append(request.Roots, marketplacePath)
		request.ConfiguredPluginSources = append(request.ConfiguredPluginSources, NonCuratedPluginSource{
			MarketplacePath: marketplacePath,
			PluginKey:       detail.Summary.ID,
			Source:          source,
			LocalVersion:    cloneStringPtr(detail.Summary.Version),
		})
	}
	s.mu.Unlock()
	if len(request.ConfiguredPluginSources) == 0 {
		return NonCuratedCacheRefreshRequest{}, false
	}
	sort.Strings(request.Roots)
	sort.SliceStable(request.ConfiguredPluginSources, func(i, j int) bool {
		return request.ConfiguredPluginSources[i].PluginKey < request.ConfiguredPluginSources[j].PluginKey
	})
	return request, true
}
