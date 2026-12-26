package plugin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// pluginDetailHasRefreshableGitSource keeps cache refreshes on remote sources
// whose current tree may be compared with a newly staged one. Local plugins
// have nothing to fetch, and an installed Git plugin must be checked even when
// its existing cache manifest is readable.
func pluginDetailHasRefreshableGitSource(detail *PluginDetail) bool {
	if detail == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(detail.Summary.Source.Type)) {
	case "git", "git-subdir":
		return strings.TrimSpace(detail.Summary.Source.URL) != ""
	default:
		return false
	}
}

// refreshMarketplacePluginVersion downloads to staging and preserves the active
// tree when the publisher changes content without changing its version.
func (s *PluginService) refreshMarketplacePluginVersion(detail *PluginDetail) (bool, error) {
	return s.refreshMarketplacePluginVersionChecked(detail, false, false)
}
func (s *PluginService) refreshMarketplacePluginVersionChecked(detail *PluginDetail, requireCurrent bool, force bool, reloads ...MarketplaceConfigReload) (bool, error) {
	if !pluginDetailHasRefreshableGitSource(detail) {
		return false, nil
	}
	source, subdir, err := parsedMarketplacePluginSource(&detail.Summary.Source)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	root, materializer := s.marketplaceInstallRoot, s.marketplacePluginMaterializer
	policy := s.marketplacePolicy
	codexHome := s.codexHome
	s.mu.Unlock()
	if materializer == nil {
		return false, fmt.Errorf("marketplace plugin materializer is not configured")
	}
	normalized, err := policy.ValidateGitSource(source.URL, source.RefName)
	if err != nil {
		return false, err
	}
	if normalized != nil {
		source = normalized
	}
	if git, ok := materializer.(*GitMarketplaceMaterializer); ok {
		isolated := *git
		isolated.Automatic = true
		isolated.CodexHome = codexHome
		materializer = &isolated
	}
	destination := marketplacePluginInstallDestination(root, detail.Summary.MarketplaceName, detail.Summary.Name)
	subdir = marketplacePluginSubdirForMaterialization(subdir, destination)
	current := s.readPluginManifestForRootCached(materializedMarketplacePluginRoot(destination, subdir))
	staged, err := newMarketplaceStagingDir(root)
	if err != nil {
		return false, err
	}
	defer staged.Close()
	candidate := filepath.Join(staged.Path(), "candidate")
	if err := materializer.MaterializeMarketplacePlugin(source, candidate); err != nil {
		return false, err
	}
	manifest := readPluginManifestForRoot(materializedMarketplacePluginRoot(candidate, subdir), disabledManifestCache())
	if manifest == nil {
		return false, fmt.Errorf("refreshed plugin %q has no supported manifest", detail.Summary.ID)
	}
	if !force && current != nil && current.Version == manifest.Version {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return false, err
	}
	for _, reload := range reloads {
		if reload != nil {
			if err := ensureConfiguredPluginUnchanged(reload, *detail); err != nil {
				return false, err
			}
		}
	}
	if requireCurrent {
		s.mu.Lock()
		active, ok := s.plugins[detail.Summary.ID]
		valid := ok && active.Summary.Installed && reflect.DeepEqual(active.Summary.Source, detail.Summary.Source)
		s.mu.Unlock()
		if !valid {
			return false, fmt.Errorf("plugin source changed while refresh was pending")
		}
	}
	if err := s.installRefreshedCandidateIntoStoreWithHome(detail, codexHome, candidate, subdir, force); err != nil {
		return false, err
	}
	if err := replaceMarketplaceDestination(candidate, destination); err != nil {
		return false, err
	}
	return true, nil
}

func (s *PluginService) installRefreshedCandidateIntoStoreWithHome(detail *PluginDetail, codexHome string, candidate string, subdir string, force bool) error {
	if s == nil || detail == nil || strings.TrimSpace(codexHome) == "" {
		return nil
	}
	store, err := NewPluginStore(codexHome)
	if err != nil {
		return err
	}
	pid, err := ParsePluginId(detail.Summary.ID)
	if err != nil || pid == nil {
		return fmt.Errorf("invalid refreshed plugin id %q", detail.Summary.ID)
	}
	sourceRoot := materializedMarketplacePluginRoot(candidate, subdir)
	version, err := PluginVersionForSourceWithFallbackManifest(sourceRoot, detail.manifestFallback)
	if err != nil {
		return err
	}
	if !force {
		if active, ok := store.ActivePluginVersion(pid); ok && active == version {
			return nil
		}
	}
	_, err = store.InstallWithVersionAndFallbackManifest(sourceRoot, pid, version, detail.manifestFallback)
	return err
}

// reloadRefreshedPluginDetail rebuilds a refreshed plugin from the store's
// active version when one exists. Non-curated cache refreshes install there,
// so the host does not need a second clone under .tmp/marketplaces.
func (s *PluginService) reloadRefreshedPluginDetail(detail *PluginDetail) (*PluginDetail, error) {
	if detail == nil {
		return nil, fmt.Errorf("%w: plugin detail is required", ErrInvalidPluginRequest)
	}
	codexHome := strings.TrimSpace(s.CodexHome())
	if codexHome != "" {
		if store, err := NewPluginStore(codexHome); err == nil && store != nil {
			if pid, parseErr := ParsePluginId(detail.Summary.ID); parseErr == nil && pid != nil {
				if version, ok := store.ActivePluginVersion(pid); ok && version != "" {
					if manifest := readPluginManifestForRoot(store.PluginRoot(pid, version), s.manifests); manifest != nil {
						marketplaceCategory := ""
						if detail.Summary.Interface != nil {
							marketplaceCategory = strings.TrimSpace(detail.Summary.Interface.Category)
						}
						read := marketplacePluginDetailFromManifest(
							detail.Summary.Name,
							detail.Summary.MarketplaceName,
							detail.MarketplaceRoot,
							firstNonEmptyStringPointer(detail.MarketplacePath),
							store.PluginRoot(pid, version),
							marketplaceManifestPlugin{Name: detail.Summary.Name},
							manifest,
						)
						read.Summary.ID = detail.Summary.ID
						read.Summary.Source = clonePluginSource(detail.Summary.Source)
						read.Summary.LocalVersion = stringPtrIfNotEmpty(version)
						read.Summary.InstalledPath = store.CachedPluginPath(detail.Summary.ID, &version)
						read.Summary.Interface = pluginInterfaceWithMarketplaceCategory(read.Summary.Interface, marketplaceCategory)
						read.MarketplacePath = detail.MarketplacePath
						read.MarketplaceRoot = detail.MarketplaceRoot
						read.materializedRoot = store.PluginRoot(pid, version)
						read.manifestFallback = append([]byte(nil), detail.manifestFallback...)
						return &read, nil
					}
				}
			}
		}
	}
	return s.reloadMarketplacePluginDetailAfterRefresh(detail)
}

// StartNonCuratedCacheRefresh checks each installed configured source once per
// service lifetime. Duplicate list calls share the pending work.
func (s *PluginService) StartNonCuratedCacheRefresh(onChanged func()) bool {
	return s.StartNonCuratedCacheRefreshWithMode(false, onChanged)
}

// StartNonCuratedCacheRefreshWithMode forces same-version reinstall when requested.
func (s *PluginService) StartNonCuratedCacheRefreshWithMode(force bool, onChanged func()) bool {
	return s.startNonCuratedCacheRefresh(force, nil, nil, onChanged)
}

// StartConfiguredPluginCacheRefresh derives refresh requests from the effective
// config, including installations not yet loaded into the service catalog.
func (s *PluginService) StartConfiguredPluginCacheRefresh(values map[string]any, force bool, reload MarketplaceConfigReload, onChanged func()) bool {
	if reload == nil {
		return false
	}
	s.mu.Lock()
	policy, home := s.marketplacePolicy, s.codexHome
	s.mu.Unlock()
	filter := func(values map[string]any) map[string]any {
		if policy != nil {
			if filtered, ok := policy.FilterPluginConfig(home, values); ok {
				return filtered
			}
		}
		return values
	}
	originalReload := reload
	reload = func() (map[string]any, error) {
		current, err := originalReload()
		if err != nil {
			return nil, err
		}
		return filter(current), nil
	}
	details := configuredPluginsFromConfig(filter(values), disabledManifestCache())
	if details == nil {
		details = []PluginDetail{}
	}
	return s.startNonCuratedCacheRefresh(force, details, reload, onChanged)
}

func (s *PluginService) startNonCuratedCacheRefresh(force bool, configured []PluginDetail, reload MarketplaceConfigReload, onChanged func()) bool {
	s.mu.Lock()
	var pending []PluginDetail
	if s.cacheRefreshPending == nil {
		s.cacheRefreshPending = map[string]bool{}
	}
	if s.cacheRefreshChecked == nil {
		s.cacheRefreshChecked = map[string]bool{}
	}
	candidates := configured
	if candidates == nil {
		for _, detail := range s.plugins {
			candidates = append(candidates, cloneDetail(detail))
		}
	}
	for _, detail := range candidates {
		// A direct cache refresh (without an explicit configured list) targets
		// installed plugins. Configured refresh callers pass a non-nil list even
		// for plugins that the store has not installed yet (#70386).
		if configured == nil && !detail.Summary.Installed {
			continue
		}
		if IsReservedMarketplaceName(detail.Summary.MarketplaceName) || !pluginDetailHasRefreshableGitSource(&detail) {
			continue
		}
		raw, _ := json.Marshal(detail.Summary.Source)
		key := detail.Summary.ID + string(raw)
		if _, running := s.cacheRefreshPending[key]; running {
			// Preserve a forced request that arrived after this download began.
			s.cacheRefreshPending[key] = s.cacheRefreshPending[key] || force
			continue
		}
		if !force && s.cacheRefreshChecked[key] {
			continue
		}
		s.cacheRefreshPending[key] = false
		pending = append(pending, cloneDetail(detail))
	}
	s.mu.Unlock()
	if len(pending) == 0 {
		return false
	}
	go func() {
		changed := false
		for _, detail := range pending {
			raw, _ := json.Marshal(detail.Summary.Source)
			key := detail.Summary.ID + string(raw)
			refreshForce := force
			for {
				updated, err := s.refreshMarketplacePluginVersionChecked(&detail, reload == nil, refreshForce, reload)
				if err == nil && updated {
					refreshed, loadErr := s.reloadRefreshedPluginDetail(&detail)
					if loadErr != nil {
						slog.Warn("failed to reload plugin detail after refresh", "plugin", detail.Summary.ID, "error", loadErr)
					} else {
						s.mu.Lock()
						active, ok := s.plugins[detail.Summary.ID]
						if reload != nil {
							active = detail
							ok = true
						}
						if ok && reflect.DeepEqual(active.Summary.Source, detail.Summary.Source) {
							refreshed.Summary.Installed = active.Summary.Installed
							refreshed.Summary.Enabled = active.Summary.Enabled
							refreshed.Summary.ID = active.Summary.ID
							refreshed.Summary.Source = active.Summary.Source
							s.plugins[active.Summary.ID] = *refreshed
						}
						s.mu.Unlock()
					}
				}
				s.mu.Lock()
				rerun := s.cacheRefreshPending[key]
				if rerun {
					s.cacheRefreshPending[key] = false
				} else {
					delete(s.cacheRefreshPending, key)
				}
				if err == nil {
					s.cacheRefreshChecked[key] = true
				}
				s.mu.Unlock()
				if err != nil {
					slog.Warn("failed to refresh plugin cache", "plugin", detail.Summary.ID, "error", err)
				}
				changed = changed || (err == nil && updated)
				if !rerun {
					break
				}
				refreshForce = true
			}
		}
		if changed && onChanged != nil {
			onChanged()
		}
	}()
	return true
}

// ensureConfiguredPluginUnchanged rejects removed installations and source edits
// after a background download, before its staging tree becomes active.
func ensureConfiguredPluginUnchanged(reload MarketplaceConfigReload, expected PluginDetail) error {
	values, err := reload()
	if err != nil {
		return fmt.Errorf("reload plugin configuration: %w", err)
	}
	for _, current := range configuredPluginsFromConfig(values, disabledManifestCache()) {
		if current.Summary.ID == expected.Summary.ID && reflect.DeepEqual(current.Summary.Source, expected.Summary.Source) {
			return nil
		}
	}
	return fmt.Errorf("configured plugin %q changed while refresh was pending", expected.Summary.ID)
}
