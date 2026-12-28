package plugin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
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
	return s.refreshMarketplacePluginVersionCheckedWithMode(detail, requireCurrent, force, PluginGitAutomatic, reloads...)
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

// EffectivePluginsChange mirrors Rust codex_core_plugins::EffectivePluginsChange
// fields consumed by the app-server callback (#70614). A manual plugin/list
// refresh owns runtime invalidation once the batch completes, so background
// notifications set ManualRefreshPending to prevent duplicate MCP/Hook refresh.
type EffectivePluginsChange struct {
	ManualRefreshPending bool
}

// EffectivePluginsChangedCallback receives the change descriptor after a
// non-curated cache refresh. The legacy func() entry points adapt to it.
type EffectivePluginsChangedCallback func(EffectivePluginsChange)

// NonCuratedPluginSource mirrors Rust NonCuratedPluginSource. A manual refresh
// covers the same source set when roots, source descriptors and local versions
// match; Manual covers Automatic requests (#70614).
type NonCuratedPluginSource struct {
	MarketplacePath string
	PluginKey       string
	Source          PluginSource
	LocalVersion    *string
	// installedName preserves the catalog's plugin name for installed-store
	// refreshes whose source lacks an ID-derived marketplace name.
	installedName string
	// manifestFallback and localVersionFromMarketplace are host-internal and
	// mirror Rust MarketplacePluginManifestFallback for Git/NPM refresh checks.
	manifestFallback            []byte
	localVersionFromMarketplace *string
}

// NonCuratedCacheRefreshRequest is the Go port of the Rust worker request.
type NonCuratedCacheRefreshRequest struct {
	Roots                   []string
	ConfiguredPluginSources []NonCuratedPluginSource
	Mode                    NonCuratedCacheRefreshMode
	GitMode                 PluginGitMode
	// requireCurrent verifies the service catalog still contains the source
	// immediately before activation (Rust #61129/#70614 installed-store mode).
	requireCurrent bool
	// validate re-checks the request configuration before activation so a
	// concurrent config edit cannot publish stale plugin contents. It is
	// unexported and only used by in-process callers.
	validate func() error
	// legacyNotify preserves the pre-#70614 func() entry points, which notify
	// once after a queued replacement batch has fully drained.
	legacyNotify bool
}

type NonCuratedCacheRefreshMode int

const (
	NonCuratedCacheRefreshIfVersionChanged NonCuratedCacheRefreshMode = iota
	NonCuratedCacheRefreshForceReinstall
)

type PluginGitMode int

const (
	PluginGitAutomatic PluginGitMode = iota
	PluginGitManual
)

type nonCuratedPluginBatchOutcome struct {
	completedWithoutErrors bool
	cacheChanged           bool
}

type nonCuratedCacheRefreshCompletion struct {
	sequence        uint64
	changedSequence uint64
	closed          bool
}

// CloseNonCuratedCacheRefresh marks the completion channel closed so
// overlapping manual refreshes can exit before router shutdown completes.
func (s *PluginService) CloseNonCuratedCacheRefresh() {
	if s == nil {
		return
	}
	s.mu.Lock()
	state := s.cacheRefresh
	s.mu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	state.completion.closed = true
	notifyCacheRefreshWaitersLocked(state)
	state.mu.Unlock()
}

type nonCuratedCacheRefreshState struct {
	mu                        sync.Mutex
	pendingRequest            *NonCuratedCacheRefreshRequest
	pendingNotification       EffectivePluginsChangedCallback
	pendingNotificationLegacy bool
	lastRefreshed             *NonCuratedCacheRefreshRequest
	inFlight                  bool
	completion                nonCuratedCacheRefreshCompletion
	completionWaiters         map[chan struct{}]struct{}
}

func newNonCuratedCacheRefreshState() *nonCuratedCacheRefreshState {
	return &nonCuratedCacheRefreshState{completionWaiters: map[chan struct{}]struct{}{}}
}

func (s *PluginService) cacheRefreshState() *nonCuratedCacheRefreshState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheRefresh == nil {
		s.cacheRefresh = newNonCuratedCacheRefreshState()
	}
	return s.cacheRefresh
}

func nonCuratedCacheRefreshRootsEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func nonCuratedCacheRefreshRequestCovers(self, other *NonCuratedCacheRefreshRequest) bool {
	if self == nil || other == nil {
		return false
	}
	if !nonCuratedCacheRefreshRootsEqual(self.Roots, other.Roots) ||
		!reflect.DeepEqual(self.ConfiguredPluginSources, other.ConfiguredPluginSources) {
		return false
	}
	return self.GitMode == other.GitMode || self.GitMode == PluginGitManual
}

func notifyCacheRefreshWaitersLocked(state *nonCuratedCacheRefreshState) {
	for waiter := range state.completionWaiters {
		close(waiter)
		delete(state.completionWaiters, waiter)
	}
}

func (s *PluginService) scheduleNonCuratedPluginCacheRefresh(request NonCuratedCacheRefreshRequest, notify EffectivePluginsChangedCallback) bool {
	state := s.cacheRefreshState()
	shouldSpawn := false
	state.mu.Lock()
	if request.Mode == NonCuratedCacheRefreshIfVersionChanged && state.lastRefreshed != nil {
		for _, source := range request.ConfiguredPluginSources {
			for _, previous := range state.lastRefreshed.ConfiguredPluginSources {
				if previous.PluginKey == source.PluginKey &&
					reflect.DeepEqual(previous.LocalVersion, source.LocalVersion) &&
					(previous.MarketplacePath != source.MarketplacePath || !reflect.DeepEqual(previous.Source, source.Source)) {
					request.Mode = NonCuratedCacheRefreshForceReinstall
					break
				}
			}
		}
	}
	if request.Mode == NonCuratedCacheRefreshIfVersionChanged && state.pendingRequest != nil &&
		state.pendingRequest.Mode == NonCuratedCacheRefreshForceReinstall &&
		nonCuratedCacheRefreshRootsEqual(state.pendingRequest.Roots, request.Roots) {
		request.Mode = NonCuratedCacheRefreshForceReinstall
	}
	if !state.inFlight && request.Mode == NonCuratedCacheRefreshIfVersionChanged &&
		state.lastRefreshed != nil && nonCuratedCacheRefreshRequestCovers(state.lastRefreshed, &request) {
		state.mu.Unlock()
		return false
	}
	if notify != nil {
		state.pendingNotification = notify
		state.pendingNotificationLegacy = request.legacyNotify
	}
	if state.pendingRequest != nil && state.pendingRequest.Mode == request.Mode &&
		nonCuratedCacheRefreshRequestCovers(state.pendingRequest, &request) {
		state.mu.Unlock()
		return false
	}
	copyRequest := request
	state.pendingRequest = &copyRequest
	if !state.inFlight {
		state.inFlight = true
		shouldSpawn = true
	}
	state.mu.Unlock()
	if shouldSpawn {
		go s.runNonCuratedPluginCacheRefreshLoop()
	}
	return shouldSpawn
}

// RefreshNonCuratedPluginCache waits for the configured non-curated cache
// refresh to finish and reports whether any active cache version changed.
func (s *PluginService) RefreshNonCuratedPluginCache(request NonCuratedCacheRefreshRequest) bool {
	if len(request.ConfiguredPluginSources) == 0 {
		return false
	}
	// A manual list uses the caller's normal Git configuration and checks the
	// active version instead of forcing a same-version reinstall (Rust
	// refresh_non_curated_plugin_cache_for_context, #70614).
	request.Mode = NonCuratedCacheRefreshIfVersionChanged
	request.GitMode = PluginGitManual
	state := s.cacheRefreshState()
	state.mu.Lock()
	if state.completion.closed {
		state.mu.Unlock()
		return false
	}
	before := state.completion.changedSequence
	waiter := make(chan struct{})
	state.completionWaiters[waiter] = struct{}{}
	state.mu.Unlock()
	s.scheduleNonCuratedPluginCacheRefresh(request, nil)
	for {
		state.mu.Lock()
		if !state.inFlight {
			after := state.completion.changedSequence
			delete(state.completionWaiters, waiter)
			state.mu.Unlock()
			return after != before
		}
		state.mu.Unlock()
		<-waiter
		state.mu.Lock()
		if state.completion.closed {
			delete(state.completionWaiters, waiter)
			state.mu.Unlock()
			return false
		}
		waiter = make(chan struct{})
		state.completionWaiters[waiter] = struct{}{}
		state.mu.Unlock()
	}
}

func (s *PluginService) runNonCuratedPluginCacheRefreshLoop() {
	state := s.cacheRefreshState()
	for {
		state.mu.Lock()
		request := state.pendingRequest
		state.mu.Unlock()
		if request == nil {
			state.mu.Lock()
			state.inFlight = false
			state.completion.sequence++
			notifyCacheRefreshWaitersLocked(state)
			state.mu.Unlock()
			return
		}
		outcome := s.refreshNonCuratedPluginBatch(*request)
		state.mu.Lock()
		if outcome.completedWithoutErrors {
			copyRequest := *request
			state.lastRefreshed = &copyRequest
		}
		complete := state.pendingRequest == request
		notify := state.pendingNotification
		legacyNotify := state.pendingNotificationLegacy
		manualPending := false
		if complete {
			state.pendingRequest = nil
			state.pendingNotification = nil
			state.pendingNotificationLegacy = false
			state.inFlight = false
		}
		state.completion.sequence++
		if outcome.cacheChanged {
			state.completion.changedSequence++
			manualPending = len(state.completionWaiters) > 0
		}
		notifyCacheRefreshWaitersLocked(state)
		state.mu.Unlock()
		// Rust notifies after every changed pass. The legacy func() entry
		// points wait for the whole queue so existing callers see one event.
		notifyNow := outcome.cacheChanged && notify != nil && (complete || !legacyNotify)
		if notifyNow {
			notify(EffectivePluginsChange{ManualRefreshPending: manualPending})
		}
		if complete {
			return
		}
	}
}

func (s *PluginService) refreshNonCuratedPluginBatch(request NonCuratedCacheRefreshRequest) nonCuratedPluginBatchOutcome {
	if len(request.ConfiguredPluginSources) == 0 {
		return nonCuratedPluginBatchOutcome{completedWithoutErrors: true}
	}
	if request.validate != nil {
		if err := request.validate(); err != nil {
			slog.Warn("failed to validate plugin configuration before cache refresh", "error", err)
			return nonCuratedPluginBatchOutcome{completedWithoutErrors: false}
		}
	}
	changed := false
	hadErrors := false
	for _, source := range request.ConfiguredPluginSources {
		if IsReservedMarketplaceName(pluginMarketplaceFromID(source.PluginKey)) {
			continue
		}
		updated, err := s.refreshNonCuratedPluginSource(source, request.Mode == NonCuratedCacheRefreshForceReinstall, request.GitMode, request.requireCurrent)
		if err != nil {
			slog.Warn("failed to refresh plugin cache", "plugin", source.PluginKey, "error", err)
			hadErrors = true
			continue
		}
		changed = changed || updated
	}
	return nonCuratedPluginBatchOutcome{completedWithoutErrors: !hadErrors, cacheChanged: changed}
}

// refreshNonCuratedPluginSource materializes one request source from the
// marketplaces discovered for a specific cwd, then stores the versioned tree.
// Local sources are copied directly; Git and NPM sources are materialized.
func (s *PluginService) refreshNonCuratedPluginSource(source NonCuratedPluginSource, force bool, gitMode PluginGitMode, requireCurrent bool) (bool, error) {
	detail, err := s.detailForNonCuratedSource(source)
	if err != nil {
		return false, err
	}
	if detail == nil {
		return false, nil
	}
	return s.refreshMarketplacePluginVersionCheckedWithMode(detail, requireCurrent, force, gitMode)
}

func (s *PluginService) detailForNonCuratedSource(source NonCuratedPluginSource) (*PluginDetail, error) {
	name := pluginNameFromID(source.PluginKey)
	if strings.TrimSpace(source.installedName) != "" {
		name = strings.TrimSpace(source.installedName)
	}
	detail := &PluginDetail{
		Summary: PluginSummary{
			ID:              strings.TrimSpace(source.PluginKey),
			Name:            name,
			MarketplaceName: pluginMarketplaceFromID(source.PluginKey),
			Installed:       true,
			Enabled:         true,
			Source:          clonePluginSource(source.Source),
		},
	}
	if source.MarketplacePath != "" {
		detail.MarketplacePath = stringPtrIfNotEmpty(source.MarketplacePath)
		detail.MarketplaceRoot = marketplaceRootForManifest("", source.MarketplacePath)
	}
	detail.manifestFallback = append([]byte(nil), source.manifestFallback...)
	if len(source.manifestFallback) > 0 && source.LocalVersion == nil {
		detail.Summary.Version = cloneStringPtr(source.localVersionFromMarketplace)
	}
	if strings.EqualFold(strings.TrimSpace(source.Source.Type), "local") {
		detail.Summary.Source.Type = "local"
		detail.Summary.Source.Path = resolveMarketplacePluginPath(detail.MarketplaceRoot, source.Source.Path)
	}
	return detail, nil
}

func (s *PluginService) refreshMarketplacePluginVersionCheckedWithMode(detail *PluginDetail, requireCurrent bool, force bool, gitMode PluginGitMode, reloads ...MarketplaceConfigReload) (bool, error) {
	if detail == nil {
		return false, nil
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
	sourceType := strings.ToLower(strings.TrimSpace(detail.Summary.Source.Type))
	switch sourceType {
	case "", "local":
		return s.refreshLocalMarketplacePluginVersionChecked(detail, requireCurrent, force, reloads...)
	case "git", "git-subdir":
		if strings.TrimSpace(detail.Summary.Source.URL) == "" {
			return false, nil
		}
		return s.refreshRemoteMarketplacePluginVersionChecked(detail, requireCurrent, force, gitMode, reloads...)
	case "npm":
		if strings.TrimSpace(detail.Summary.Source.Package) == "" {
			return false, nil
		}
		return s.refreshNpmMarketplacePluginVersionChecked(detail, requireCurrent, force, reloads...)
	default:
		return false, nil
	}
}

func (s *PluginService) refreshLocalMarketplacePluginVersionChecked(detail *PluginDetail, requireCurrent bool, force bool, reloads ...MarketplaceConfigReload) (bool, error) {
	sourceRoot := strings.TrimSpace(detail.Summary.Source.Path)
	if sourceRoot == "" {
		return false, nil
	}
	codexHome := strings.TrimSpace(s.CodexHome())
	if codexHome == "" {
		return false, nil
	}
	store, err := NewPluginStore(codexHome)
	if err != nil {
		return false, err
	}
	pid, err := ParsePluginId(detail.Summary.ID)
	if err != nil || pid == nil {
		return false, fmt.Errorf("invalid refreshed plugin id %q", detail.Summary.ID)
	}
	version, err := PluginVersionForSourceWithFallbackManifest(sourceRoot, detail.manifestFallback)
	if err != nil {
		return false, err
	}
	if !force {
		if active, ok := store.ActivePluginVersion(pid); ok && active == version {
			return false, nil
		}
	}
	for _, reload := range reloads {
		if reload != nil {
			if err := ensureConfiguredPluginUnchanged(reload, *detail); err != nil {
				return false, err
			}
		}
	}
	if _, err := store.InstallWithVersionAndFallbackManifest(sourceRoot, pid, version, detail.manifestFallback); err != nil {
		return false, err
	}
	s.reloadAndPublishRefreshedPlugin(detail, store, pid, version)
	return true, nil
}

func (s *PluginService) refreshRemoteMarketplacePluginVersionChecked(detail *PluginDetail, requireCurrent bool, force bool, gitMode PluginGitMode, reloads ...MarketplaceConfigReload) (bool, error) {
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
		isolated.Automatic = gitMode != PluginGitManual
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
	if err := s.installRefreshedCandidateIntoStoreWithHome(detail, codexHome, candidate, subdir, force); err != nil {
		return false, err
	}
	if err := replaceMarketplaceDestination(candidate, destination); err != nil {
		return false, err
	}
	if codexHome != "" {
		refreshed, reloadErr := s.reloadRefreshedPluginDetail(detail)
		if reloadErr != nil {
			refreshed = detail
		} else {
			refreshed.Summary.LocalVersion = cloneStringPtr(detail.Summary.LocalVersion)
		}
		s.mu.Lock()
		active, exists := s.plugins[detail.Summary.ID]
		if exists {
			refreshed.Summary.Installed = active.Summary.Installed
			refreshed.Summary.Enabled = active.Summary.Enabled
			refreshed.Summary.ID = active.Summary.ID
			refreshed.Summary.Source = clonePluginSource(active.Summary.Source)
		} else {
			refreshed.Summary.ID = detail.Summary.ID
			refreshed.Summary.Source = clonePluginSource(detail.Summary.Source)
			refreshed.Summary.Installed = true
			refreshed.Summary.Enabled = detail.Summary.Enabled
		}
		if refreshed.Summary.Version == nil || *refreshed.Summary.Version == "" {
			if manifest != nil {
				refreshed.Summary.Version = stringPtrIfNotEmpty(manifest.Version)
			}
		}
		s.plugins[detail.Summary.ID] = cloneDetail(*refreshed)
		s.mu.Unlock()
	}
	return true, nil
}

func (s *PluginService) refreshNpmMarketplacePluginVersionChecked(detail *PluginDetail, requireCurrent bool, force bool, reloads ...MarketplaceConfigReload) (bool, error) {
	codexHome := strings.TrimSpace(s.CodexHome())
	if codexHome == "" {
		return false, fmt.Errorf("codex home is required to materialize npm plugin sources")
	}
	source := detail.Summary.Source
	version := ""
	if source.Version != nil {
		version = strings.TrimSpace(*source.Version)
	}
	registry := ""
	if source.Registry != nil {
		registry = strings.TrimSpace(*source.Registry)
	}
	materialized, err := MaterializeNpmPluginSource(codexHome, strings.TrimSpace(source.Package), version, registry)
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(materialized.StagingDir)
	manifest := readPluginManifestForRoot(materialized.PluginRoot, disabledManifestCache())
	if manifest == nil {
		return false, fmt.Errorf("refreshed plugin %q has no supported manifest", detail.Summary.ID)
	}
	store, err := NewPluginStore(codexHome)
	if err != nil {
		return false, err
	}
	pid, err := ParsePluginId(detail.Summary.ID)
	if err != nil || pid == nil {
		return false, fmt.Errorf("invalid refreshed plugin id %q", detail.Summary.ID)
	}
	pluginVersion, err := PluginVersionForSourceWithFallbackManifest(materialized.PluginRoot, detail.manifestFallback)
	if err != nil {
		return false, err
	}
	if !force {
		if active, ok := store.ActivePluginVersion(pid); ok && active == pluginVersion {
			return false, nil
		}
	}
	for _, reload := range reloads {
		if reload != nil {
			if err := ensureConfiguredPluginUnchanged(reload, *detail); err != nil {
				return false, err
			}
		}
	}
	if _, err := store.InstallWithVersionAndFallbackManifest(materialized.PluginRoot, pid, pluginVersion, detail.manifestFallback); err != nil {
		return false, err
	}
	s.reloadAndPublishRefreshedPlugin(detail, store, pid, pluginVersion)
	return true, nil
}

func (s *PluginService) reloadAndPublishRefreshedPlugin(detail *PluginDetail, store *PluginStore, pid *PluginId, version string) {
	refreshed, err := s.reloadRefreshedPluginDetail(detail)
	if err != nil {
		slog.Warn("failed to reload plugin detail after refresh", "plugin", detail.Summary.ID, "error", err)
		return
	}
	s.mu.Lock()
	active, ok := s.plugins[detail.Summary.ID]
	if !ok {
		active = cloneDetail(*detail)
		ok = true
	}
	if ok && reflect.DeepEqual(active.Summary.Source, detail.Summary.Source) {
		refreshed.Summary.Installed = true
		refreshed.Summary.Enabled = active.Summary.Enabled
		if refreshed.Summary.Enabled == false && active.Summary.Enabled {
			refreshed.Summary.Enabled = true
		}
		refreshed.Summary.ID = active.Summary.ID
		refreshed.Summary.Source = clonePluginSource(active.Summary.Source)
		refreshed.Summary.LocalVersion = stringPtrIfNotEmpty(version)
		refreshed.Summary.InstalledPath = store.CachedPluginPath(active.Summary.ID, stringPtrIfNotEmpty(version))
		s.plugins[active.Summary.ID] = cloneDetail(*refreshed)
	}
	s.mu.Unlock()
}

// StartNonCuratedCacheRefresh checks each installed configured source once per
// service lifetime. Duplicate list calls share the pending work.
func (s *PluginService) StartNonCuratedCacheRefresh(onChanged func()) bool {
	return s.StartNonCuratedCacheRefreshWithMode(false, onChanged)
}

// StartNonCuratedCacheRefreshWithMode forces same-version reinstall when requested.
func (s *PluginService) StartNonCuratedCacheRefreshWithMode(force bool, onChanged func()) bool {
	return s.startNonCuratedCacheRefreshLegacy(force, nil, nil, adaptLegacyPluginChangeCallback(onChanged))
}

func (s *PluginService) startNonCuratedCacheRefreshLegacy(force bool, configured []PluginDetail, reload MarketplaceConfigReload, onChanged EffectivePluginsChangedCallback) bool {
	return s.startNonCuratedCacheRefreshMode(force, configured, reload, onChanged, true)
}

// StartNonCuratedCacheRefreshWithCallback preserves the EffectivePluginsChange
// callback shape used by app-server (#70614).
func (s *PluginService) StartNonCuratedCacheRefreshWithCallback(force bool, onChanged EffectivePluginsChangedCallback) bool {
	return s.startNonCuratedCacheRefresh(force, nil, nil, onChanged)
}

func adaptLegacyPluginChangeCallback(onChanged func()) EffectivePluginsChangedCallback {
	if onChanged == nil {
		return nil
	}
	var once sync.Once
	return func(EffectivePluginsChange) { once.Do(onChanged) }
}

// StartConfiguredPluginCacheRefresh derives refresh requests from the effective
// config, including installations not yet loaded into the service catalog.
func (s *PluginService) StartConfiguredPluginCacheRefresh(values map[string]any, force bool, reload MarketplaceConfigReload, onChanged func()) bool {
	return s.startConfiguredPluginCacheRefreshWithCallback(values, force, reload, adaptLegacyPluginChangeCallback(onChanged), true)
}

// StartConfiguredPluginCacheRefreshWithCallback is StartConfiguredPluginCacheRefresh
// with the #70614 change descriptor callback.
func (s *PluginService) StartConfiguredPluginCacheRefreshWithCallback(values map[string]any, force bool, reload MarketplaceConfigReload, onChanged EffectivePluginsChangedCallback) bool {
	return s.startConfiguredPluginCacheRefreshWithCallback(values, force, reload, onChanged, false)
}

func (s *PluginService) startConfiguredPluginCacheRefreshWithCallback(values map[string]any, force bool, reload MarketplaceConfigReload, onChanged EffectivePluginsChangedCallback, legacyNotify bool) bool {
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
	return s.startNonCuratedCacheRefreshMode(force, details, reload, onChanged, legacyNotify)
}

func (s *PluginService) startNonCuratedCacheRefresh(force bool, configured []PluginDetail, reload MarketplaceConfigReload, onChanged EffectivePluginsChangedCallback) bool {
	return s.startNonCuratedCacheRefreshMode(force, configured, reload, onChanged, false)
}

func (s *PluginService) startNonCuratedCacheRefreshMode(force bool, configured []PluginDetail, reload MarketplaceConfigReload, onChanged EffectivePluginsChangedCallback, legacyNotify bool) bool {
	if s == nil || !s.HasLocalMarketplaceProvider() {
		return false
	}
	candidates := configured
	if candidates == nil {
		s.mu.Lock()
		candidates = make([]PluginDetail, 0, len(s.plugins))
		for _, detail := range s.plugins {
			candidates = append(candidates, cloneDetail(detail))
		}
		s.mu.Unlock()
	}
	if len(candidates) == 0 {
		return false
	}
	request := NonCuratedCacheRefreshRequest{Mode: NonCuratedCacheRefreshIfVersionChanged, GitMode: PluginGitAutomatic, requireCurrent: reload == nil, legacyNotify: legacyNotify}
	if force {
		request.Mode = NonCuratedCacheRefreshForceReinstall
	}
	for _, detail := range candidates {
		if configured == nil && !detail.Summary.Installed {
			continue
		}
		if IsReservedMarketplaceName(detail.Summary.MarketplaceName) || !pluginDetailHasRefreshableSource(&detail) {
			continue
		}
		// The configured-scope flow already validates its reload closure before
		// activation; installed-store refresh validates against the live catalog.
		marketplacePath := ""
		if detail.MarketplacePath != nil {
			marketplacePath = *detail.MarketplacePath
		}
		request.Roots = append(request.Roots, marketplacePath)
		source := clonePluginSource(detail.Summary.Source)
		if strings.EqualFold(strings.TrimSpace(source.Type), "local") && strings.TrimSpace(source.Path) == "" {
			source.Path = pluginRootFromManifestPath(detail.ManifestPath)
		}
		request.ConfiguredPluginSources = append(request.ConfiguredPluginSources, NonCuratedPluginSource{
			MarketplacePath: marketplacePath,
			PluginKey:       detail.Summary.ID,
			Source:          source,
			LocalVersion:    nonCuratedRequestLocalVersion(&detail),
			installedName:   detail.Summary.Name,
		})
	}
	if len(request.ConfiguredPluginSources) == 0 {
		return false
	}
	sort.Strings(request.Roots)
	sort.SliceStable(request.ConfiguredPluginSources, func(i, j int) bool {
		if request.ConfiguredPluginSources[i].MarketplacePath == request.ConfiguredPluginSources[j].MarketplacePath {
			return request.ConfiguredPluginSources[i].PluginKey < request.ConfiguredPluginSources[j].PluginKey
		}
		return request.ConfiguredPluginSources[i].MarketplacePath < request.ConfiguredPluginSources[j].MarketplacePath
	})
	if reload != nil {
		request.validate = func() error {
			current, err := reload()
			if err != nil {
				return fmt.Errorf("reload plugin configuration: %w", err)
			}
			currentDetails := map[string]PluginDetail{}
			for _, detail := range configuredPluginsFromConfig(current, disabledManifestCache()) {
				if detail.Summary.ID != "" {
					currentDetails[detail.Summary.ID] = detail
				}
			}
			for _, expected := range configured {
				id := expected.Summary.ID
				if id == "" {
					continue
				}
				matched, ok := currentDetails[id]
				if !ok {
					return fmt.Errorf("configured plugin %q changed while refresh was pending", id)
				}
				if explicitConfigSource(expected) && !sameConfiguredSource(matched.Summary.Source, expected.Summary.Source) {
					return fmt.Errorf("configured plugin %q changed while refresh was pending", id)
				}
			}
			return nil
		}
	}
	return s.scheduleNonCuratedPluginCacheRefresh(request, onChanged)
}

// pluginDetailHasRefreshableSource reports whether a configured non-curated
// source can be materialized/installed by the cache refresh worker. Local
// sources refresh from the discovered marketplace tree, while Git and NPM
// sources are fetched.
func pluginDetailHasRefreshableSource(detail *PluginDetail) bool {
	if detail == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(detail.Summary.Source.Type)) {
	case "", "local":
		return strings.TrimSpace(detail.Summary.Source.Path) != "" || pluginRootFromManifestPath(detail.ManifestPath) != ""
	case "git", "git-subdir":
		return strings.TrimSpace(detail.Summary.Source.URL) != ""
	case "npm":
		return strings.TrimSpace(detail.Summary.Source.Package) != ""
	default:
		return false
	}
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

func firstNonEmptyStringPtrOrValue(preferred *string, fallback *string) *string {
	if preferred != nil {
		return preferred
	}
	return fallback
}

func nonCuratedRequestLocalVersion(detail *PluginDetail) *string {
	if detail == nil {
		return nil
	}
	if len(detail.manifestFallback) > 0 {
		var fallback struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(detail.manifestFallback, &fallback) == nil && strings.TrimSpace(fallback.Version) != "" {
			return stringPtrIfNotEmpty(fallback.Version)
		}
	}
	if !pluginSourceIsInstallMaterialized(&detail.Summary.Source) {
		return stringPtrIfNotEmpty(stringPtrValue(detail.Summary.Version))
	}
	return nil
}
