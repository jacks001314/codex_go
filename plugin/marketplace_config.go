package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"codex_go/utils"

	"github.com/pelletier/go-toml/v2"
)

const ConfigTOMLFilename = "config.toml"

func (s *PluginService) SetCodexHome(codexHome string) {
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return
	}
	s.mu.Lock()
	s.codexHome = codexHome
	s.mu.Unlock()
	s.SetMarketplaceInstallRoot(filepath.Join(codexHome, InstalledMarketplacesDir))
	s.SetMarketplaceConfigPath(filepath.Join(codexHome, ConfigTOMLFilename))
}

// CodexHome returns the Codex home this service mutates. Empty means the
// service has no shared remote-plugin mutation gate.
func (s *PluginService) CodexHome() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codexHome
}

func (s *PluginService) SetMarketplaceConfigPath(path string) {
	s.mu.Lock()
	s.marketplaceConfigPath = strings.TrimSpace(path)
	s.mu.Unlock()
	_ = s.ReloadConfig()
}

// ConfiguredPluginStates mirrors Rust's ConfiguredPluginStates (#70386):
// every non-`_default` entry in the effective [plugins] table is configured,
// regardless of bookkeeping keys such as installed/path. Enablement combines
// the entry's own enabled setting with the activation policy.
type ConfiguredPluginStates struct {
	configured map[string]bool
	enabled    map[string]bool
}

// configuredPluginStates is the package-internal spelling of the exported type.
type configuredPluginStates = ConfiguredPluginStates

func newConfiguredPluginStates() ConfiguredPluginStates {
	return ConfiguredPluginStates{
		configured: map[string]bool{},
		enabled:    map[string]bool{},
	}
}

// ConfiguredPluginStatesFromValues projects one config value map into the
// configured/enabled state pair used by marketplace listings (#70386).
func ConfiguredPluginStatesFromValues(values map[string]any) ConfiguredPluginStates {
	return configuredPluginStatesFromValues(values)
}

func configuredPluginStatesFromValues(values map[string]any) ConfiguredPluginStates {
	states := newConfiguredPluginStates()
	table, ok := values["plugins"].(map[string]any)
	if !ok {
		return states
	}
	policy := PluginsConfigTomlFromValues(values)
	for id, raw := range table {
		if isPluginDefaultConfigKey(id) {
			continue
		}
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		states.configured[id] = true
		if boolConfigValue(entry["enabled"], true) && policy.AllowsPlugin(id) {
			states.enabled[id] = true
		}
	}
	return states
}

func (s *PluginService) configuredPluginStatesLocked() configuredPluginStates {
	if s == nil {
		return newConfiguredPluginStates()
	}
	if s.configuredPluginStates.configured == nil && s.configuredPluginStates.enabled == nil {
		return newConfiguredPluginStates()
	}
	return s.configuredPluginStates
}

// MergeConfiguredPluginStates unions the request-wide states collected from
// every enabled repository scope (Rust PluginMarketplaceContext::list_marketplaces,
// #70386). Configuration is additive across scopes: a plugin configured in any
// scope is configured for the whole request.
func MergeConfiguredPluginStates(parts ...ConfiguredPluginStates) ConfiguredPluginStates {
	out := newConfiguredPluginStates()
	for _, part := range parts {
		for id, configured := range part.configured {
			if configured {
				out.configured[id] = true
			}
		}
		for id, enabled := range part.enabled {
			if enabled {
				out.enabled[id] = true
			}
		}
	}
	return out
}

func mergeConfiguredPluginStates(states configuredPluginStates) configuredPluginStates {
	return MergeConfiguredPluginStates(states)
}

// syncConfiguredPluginStatesFromConfig reloads the in-memory configured plugin
// states from the service config file after an install, uninstall or
// marketplace removal changed it. Rust re-reads config on every listing; Go
// keeps a cached projection, so mutations refresh it here.
func (s *PluginService) syncConfiguredPluginStatesFromConfig() {
	if s == nil {
		return
	}
	s.mu.Lock()
	configPath := s.marketplaceConfigPath
	home := s.codexHome
	policy := s.marketplacePolicy
	s.mu.Unlock()
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return
	}
	if policy != nil {
		if filtered, ok := policy.FilterPluginConfig(home, values); ok {
			values = filtered
		}
	}
	states := configuredPluginStatesFromValues(values)
	s.mu.Lock()
	s.configuredPluginStates = states
	s.mu.Unlock()
}

// SetConfiguredPluginStates publishes the request-wide configured/enabled state
// union collected from every repository config scope. It mirrors Rust
// PluginMarketplaceContext::list_marketplaces (#70386) and keeps ResolveConfigMarketplacesWithSelection
// consistent with the listing the router already assembled.
func (s *PluginService) SetConfiguredPluginStates(states configuredPluginStates) {
	if s == nil {
		return
	}
	merged := mergeConfiguredPluginStates(states)
	s.mu.Lock()
	s.configuredPluginStates = merged
	s.mu.Unlock()
}

// configuredPluginStateScope converts one repository config scope into the
// configured/enabled state pair used by marketplace listings.
func configuredPluginStateScope(values map[string]any) configuredPluginStates {
	return configuredPluginStatesFromValues(values)
}

func (s *PluginService) ReloadConfig() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	configPath := s.marketplaceConfigPath
	installRoot := s.marketplaceInstallRoot
	manifests := s.manifests
	now := s.now
	codexHome := s.codexHome
	marketplacePolicy := s.marketplacePolicy
	s.mu.Unlock()
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return err
	}
	if marketplacePolicy != nil {
		if filtered, ok := marketplacePolicy.FilterPluginConfig(codexHome, values); ok {
			values = filtered
		}
	}
	marketplaces := configuredMarketplacesFromConfig(values, installRoot, now)
	states := configuredPluginStatesFromValues(values)
	plugins := configuredPluginsFromConfig(values, manifests)
	// Config entries commonly carry only enabled/installed state. Enrich them
	// from their configured marketplace before publishing runtime capabilities,
	// otherwise local managed plugins lose their execution root and skills.
	loadedPlugins, _ := loadMarketplacePlugins(marketplaces, manifests)
	plugins = mergePluginDetails(plugins, loadedPlugins, PluginsConfigTomlFromValues(values))
	plugins = s.preferActiveConfiguredPluginRoots(plugins)
	// #52220: the activation policy comes from the same config values, so
	// details discovered from a marketplace but absent from the configured
	// table obey `plugins._default` exactly like configured ones.
	policy := PluginsConfigTomlFromValues(values)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activationPolicy = policy
	s.configuredPluginStates = states
	for _, marketplace := range marketplaces {
		if _, ok := s.marketplaces[marketplace.Name]; !ok {
			s.marketplaces[marketplace.Name] = marketplace
		}
	}
	for _, detail := range plugins {
		if !detail.Summary.Installed {
			continue
		}
		if detail.Summary.ID != "" {
			s.plugins[detail.Summary.ID] = cloneDetail(detail)
		}
	}
	return nil
}

// ResolveConfigMarketplaces maps a config value map into the marketplaces it
// declares (`[marketplaces]`), loading each one's plugin manifests. This mirrors
// Rust PluginRequestProcessor::list_marketplaces_for_config over the effective
// config stack (#40954). Marketplaces declared in config but not yet materialized
// (no manifest on disk) are silently skipped rather than cloned here.
func (s *PluginService) ResolveConfigMarketplaces(values map[string]any) ([]PluginMarketplaceEntry, []MarketplaceLoadErrorInfo) {
	return s.ResolveConfigMarketplacesWithSelection(values, nil)
}

// ResolveConfigMarketplacesWithSelection is ResolveConfigMarketplaces plus the
// request-wide selection shared across project scopes. It applies marketplace
// path and plugin ID precedence before reading plugin manifests, mirroring
// Rust #61686.
func (s *PluginService) ResolveConfigMarketplacesWithSelection(values map[string]any, selection *MarketplaceSelection) ([]PluginMarketplaceEntry, []MarketplaceLoadErrorInfo) {
	return s.ResolveConfigMarketplacesWithStates(values, selection, nil)
}

// ResolveConfigMarketplacesWithStates is ResolveConfigMarketplacesWithSelection
// with the request-wide configured plugin state union supplied by the caller
// (Rust PluginMarketplaceContext::list_marketplaces, #70386). A nil states
// value falls back to the configured table in values.
func (s *PluginService) ResolveConfigMarketplacesWithStates(values map[string]any, selection *MarketplaceSelection, states *ConfiguredPluginStates) ([]PluginMarketplaceEntry, []MarketplaceLoadErrorInfo) {
	if s == nil || len(values) == 0 || !s.HasLocalMarketplaceProvider() {
		return nil, nil
	}
	s.mu.Lock()
	installRoot := s.marketplaceInstallRoot
	manifests := s.manifests
	now := s.now
	codexHome := s.codexHome
	marketplacePolicy := s.marketplacePolicy
	restrictionProduct := s.restrictionProduct
	s.mu.Unlock()
	if marketplacePolicy != nil {
		if filtered, ok := marketplacePolicy.FilterPluginConfig(codexHome, values); ok {
			values = filtered
		}
	}
	marketplaces := configuredMarketplacesFromConfig(values, installRoot, now)
	if len(marketplaces) == 0 {
		return nil, nil
	}
	sort.SliceStable(marketplaces, func(i int, j int) bool {
		if marketplaces[i].RootPath == marketplaces[j].RootPath {
			return marketplaces[i].Name < marketplaces[j].Name
		}
		return marketplaces[i].RootPath < marketplaces[j].RootPath
	})
	resolvedStates := configuredPluginStatesFromValues(values)
	if states != nil {
		resolvedStates = *states
	}
	return loadConfiguredMarketplacePlugins(marketplaces, manifests, selection, restrictionProduct, resolvedStates, codexHome)
}

// ResolveConfigMarketplacesForCWD resolves configured marketplaces plus the
// supported marketplace manifests discovered under home, cwd, or the nearest
// Git root (Rust discover_marketplace_paths_from_roots).
func (s *PluginService) ResolveConfigMarketplacesForCWD(values map[string]any, cwd string, selection *MarketplaceSelection, states *ConfiguredPluginStates) ([]PluginMarketplaceEntry, []MarketplaceLoadErrorInfo) {
	entries, _, loadErrors := s.resolveConfigMarketplacesForCWD(values, cwd, selection, states)
	return entries, loadErrors
}

func (s *PluginService) resolveConfigMarketplacesForCWD(values map[string]any, cwd string, selection *MarketplaceSelection, states *ConfiguredPluginStates) ([]PluginMarketplaceEntry, []PluginDetail, []MarketplaceLoadErrorInfo) {
	if s == nil || len(values) == 0 || !s.HasLocalMarketplaceProvider() {
		return nil, nil, nil
	}
	s.mu.Lock()
	installRoot := s.marketplaceInstallRoot
	manifests := s.manifests
	now := s.now
	codexHome := s.codexHome
	marketplacePolicy := s.marketplacePolicy
	restrictionProduct := s.restrictionProduct
	s.mu.Unlock()
	if marketplacePolicy != nil {
		if filtered, ok := marketplacePolicy.FilterPluginConfig(codexHome, values); ok {
			values = filtered
		}
	}
	roots := make([]string, 0, 2)
	if home := pluginUserHomeDir(); home != "" {
		roots = append(roots, home)
	}
	if strings.TrimSpace(cwd) != "" {
		roots = append(roots, strings.TrimSpace(cwd))
	}
	marketplaces := configuredMarketplacesFromConfigWithRoots(values, installRoot, now, roots)
	if len(marketplaces) == 0 {
		return nil, nil, nil
	}
	sort.SliceStable(marketplaces, func(i int, j int) bool {
		if marketplaces[i].RootPath == marketplaces[j].RootPath {
			return marketplaces[i].Name < marketplaces[j].Name
		}
		return marketplaces[i].RootPath < marketplaces[j].RootPath
	})
	resolvedStates := configuredPluginStatesFromValues(values)
	if states != nil {
		resolvedStates = *states
	}
	return loadConfiguredMarketplacePluginDetails(marketplaces, manifests, selection, restrictionProduct, resolvedStates, codexHome)
}

func pluginUserHomeDir() string {
	for _, key := range []string{"HOME", "USERPROFILE"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" && filepath.IsAbs(value) {
			return value
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return strings.TrimSpace(home)
	}
	return ""
}

func recordMarketplaceConfig(configPath string, marketplace *Marketplace) error {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" || marketplace == nil {
		return nil
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return err
	}
	marketplaces := ensureMarketplaceConfigTable(values)
	entry := map[string]any{
		"last_updated": marketplaceConfigTimestamp(marketplace.AddedAt),
		"source_type":  marketplace.SourceType,
		"source":       marketplaceConfigSource(marketplace),
	}
	if marketplace.RefName != nil && strings.TrimSpace(*marketplace.RefName) != "" {
		entry["ref"] = strings.TrimSpace(*marketplace.RefName)
	}
	if marketplace.LastRevision != nil && strings.TrimSpace(*marketplace.LastRevision) != "" {
		entry["last_revision"] = strings.TrimSpace(*marketplace.LastRevision)
	}
	if len(marketplace.SparsePaths) > 0 {
		entry["sparse_paths"] = append([]string(nil), marketplace.SparsePaths...)
	}
	if existing, ok := marketplaces[marketplace.Name].(map[string]any); ok {
		oldSource, sourceOK := existing["source"].(string)
		sameSource := sourceOK && oldSource == marketplaceConfigSource(marketplace)
		if sourceOK && marketplace.SourceType == string(MarketplaceSourceLocal) {
			sameSource = utils.PathsMatchAfterNormalization(oldSource, marketplaceConfigSource(marketplace))
		}
		if existing["source_type"] == marketplace.SourceType && sameSource {
			if value, present := existing["auto_update"]; present {
				entry["auto_update"] = value
			}
		}
	}
	marketplaces[marketplace.Name] = entry
	return writeMarketplaceConfig(configPath, values)
}

// removeMarketplaceConfig drops a user marketplace entry and reports whether
// the entry existed, mirroring Rust's RemoveMarketplaceConfigOutcome::Removed
// versus NotFound distinction.
func removeMarketplaceConfig(configPath string, marketplaceName string) (bool, error) {
	configPath = strings.TrimSpace(configPath)
	marketplaceName = strings.TrimSpace(marketplaceName)
	if configPath == "" || marketplaceName == "" {
		return false, nil
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return false, err
	}
	marketplaces, ok := values["marketplaces"].(map[string]any)
	if !ok {
		return false, nil
	}
	if _, ok := marketplaces[marketplaceName]; !ok {
		return false, nil
	}
	delete(marketplaces, marketplaceName)
	if len(marketplaces) == 0 {
		delete(values, "marketplaces")
	}
	if err := writeMarketplaceConfig(configPath, values); err != nil {
		return false, err
	}
	return true, nil
}

func recordInstalledPluginConfig(configPath string, detail *PluginDetail) error {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" || detail == nil || strings.TrimSpace(detail.Summary.ID) == "" {
		return nil
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return err
	}
	plugins := ensurePluginConfigTable(values)
	entry := map[string]any{
		"installed":   detail.Summary.Installed,
		"enabled":     detail.Summary.Enabled,
		"marketplace": detail.Summary.MarketplaceName,
		"name":        detail.Summary.Name,
	}
	if path := pluginDetailConfigPath(detail); path != "" {
		entry["path"] = path
	}
	if detail.MarketplacePath != nil && strings.TrimSpace(*detail.MarketplacePath) != "" {
		entry["marketplace_path"] = strings.TrimSpace(*detail.MarketplacePath)
	}
	source := detail.Summary.Source
	if strings.TrimSpace(source.Type) != "" {
		entry["source_type"] = strings.TrimSpace(source.Type)
	}
	if strings.TrimSpace(source.URL) != "" {
		entry["source"] = strings.TrimSpace(source.URL)
	}
	if source.RefName != nil && strings.TrimSpace(*source.RefName) != "" {
		entry["ref"] = strings.TrimSpace(*source.RefName)
	}
	if source.SHA != nil && strings.TrimSpace(*source.SHA) != "" {
		entry["sha"] = strings.TrimSpace(*source.SHA)
	}
	plugins[detail.Summary.ID] = entry
	return writeMarketplaceConfig(configPath, values)
}

func removeInstalledPluginConfig(configPath string, pluginID string) error {
	configPath = strings.TrimSpace(configPath)
	pluginID = strings.TrimSpace(pluginID)
	if configPath == "" || pluginID == "" {
		return nil
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return err
	}
	plugins, ok := values["plugins"].(map[string]any)
	if !ok {
		return nil
	}
	if isPluginDefaultConfigKey(pluginID) {
		// #52220: the activation default is not an installation, so a
		// removal request must never drop it (Rust
		// core-plugins/src/marketplace_policy.rs:238-243 retains it).
		return nil
	}
	delete(plugins, pluginID)
	if len(plugins) == 0 {
		delete(values, "plugins")
	}
	return writeMarketplaceConfig(configPath, values)
}

func removeInstalledPluginConfigsForMarketplace(configPath string, marketplaceName string) error {
	configPath = strings.TrimSpace(configPath)
	marketplaceName = strings.TrimSpace(marketplaceName)
	if configPath == "" || marketplaceName == "" {
		return nil
	}
	values, err := readMarketplaceConfig(configPath)
	if err != nil {
		return err
	}
	plugins, ok := values["plugins"].(map[string]any)
	if !ok {
		return nil
	}
	for id, raw := range plugins {
		if isPluginDefaultConfigKey(id) {
			continue
		}
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if stringConfigValue(entry["marketplace"]) == marketplaceName || pluginMarketplaceFromID(id) == marketplaceName {
			delete(plugins, id)
		}
	}
	if len(plugins) == 0 {
		delete(values, "plugins")
	}
	return writeMarketplaceConfig(configPath, values)
}

func readMarketplaceConfig(configPath string) (map[string]any, error) {
	data, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	values := map[string]any{}
	if len(data) == 0 {
		return values, nil
	}
	if err := toml.Unmarshal(data, &values); err != nil {
		return nil, err
	}
	return values, nil
}

func writeMarketplaceConfig(configPath string, values map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return err
	}
	data, err := toml.Marshal(values)
	if err != nil {
		return err
	}
	return os.WriteFile(configPath, data, 0o600)
}

func ensureMarketplaceConfigTable(values map[string]any) map[string]any {
	if values == nil {
		values = map[string]any{}
	}
	if marketplaces, ok := values["marketplaces"].(map[string]any); ok {
		return marketplaces
	}
	marketplaces := map[string]any{}
	values["marketplaces"] = marketplaces
	return marketplaces
}

func ensurePluginConfigTable(values map[string]any) map[string]any {
	if values == nil {
		values = map[string]any{}
	}
	if plugins, ok := values["plugins"].(map[string]any); ok {
		return plugins
	}
	plugins := map[string]any{}
	values["plugins"] = plugins
	return plugins
}

func marketplaceConfigTimestamp(value time.Time) string {
	if value.IsZero() {
		value = time.Now()
	}
	return value.UTC().Format(time.RFC3339)
}

func marketplaceConfigSource(marketplace *Marketplace) string {
	source := strings.TrimSpace(marketplace.SourceURL)
	if marketplace.SourceType == string(MarketplaceSourceGit) && marketplace.RefName != nil {
		refSuffix := "#" + strings.TrimSpace(*marketplace.RefName)
		source = strings.TrimSuffix(source, refSuffix)
	}
	return source
}

func configuredMarketplacesFromConfig(values map[string]any, installRoot string, now func() time.Time) []Marketplace {
	return configuredMarketplacesFromConfigWithRoots(values, installRoot, now, nil)
}

// configuredMarketplacesFromConfigWithRoots adds repository marketplaces
// discovered from each requested cwd to the [marketplaces] table entries,
// mirroring Rust discover_marketplace_paths_from_roots. Configured roots keep
// precedence on duplicate paths and names; discovered roots are deterministic.
func configuredMarketplacesFromConfigWithRoots(values map[string]any, installRoot string, now func() time.Time, additionalRoots []string) []Marketplace {
	out := make([]Marketplace, 0, len(additionalRoots))
	seenPaths := map[string]bool{}
	seenNames := map[string]bool{}
	appendMarketplace := func(marketplace Marketplace, configured bool) {
		if marketplace.RootPath == "" || marketplace.Name == "" {
			return
		}
		pathKey := cleanPluginPathForCompare(marketplace.RootPath)
		if pathKey == "" {
			pathKey = marketplace.RootPath
		}
		if seenPaths[pathKey] || seenNames[marketplace.Name] {
			return
		}
		if !configured {
			manifestPath := findMarketplaceManifestPath(marketplace.RootPath)
			if manifestPath == "" {
				return
			}
		}
		seenPaths[pathKey] = true
		seenNames[marketplace.Name] = true
		out = append(out, marketplace)
	}
	if table, ok := values["marketplaces"].(map[string]any); ok {
		names := make([]string, 0, len(table))
		for name := range table {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			raw := table[name]
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			sourceType := stringConfigValue(entry["source_type"])
			source := stringConfigValue(entry["source"])
			refName := stringPtrIfNotEmpty(stringConfigValue(entry["ref"]))
			rootPath := source
			if sourceType == string(MarketplaceSourceGit) {
				rootPath = filepath.Join(installRoot, sanitize(name))
			}
			if strings.TrimSpace(rootPath) == "" {
				continue
			}
			addedAt := timeConfigValue(entry["last_updated"])
			if addedAt.IsZero() {
				if now == nil {
					addedAt = time.Now()
				} else {
					addedAt = now()
				}
			}
			appendMarketplace(Marketplace{
				Name:         name,
				SourceURL:    source,
				SourceType:   sourceType,
				RefName:      refName,
				LastRevision: stringPtrIfNotEmpty(stringConfigValue(entry["last_revision"])),
				SparsePaths:  stringSliceConfigValue(entry["sparse_paths"]),
				RootPath:     filepath.Clean(rootPath),
				AddedAt:      addedAt.UTC(),
			}, true)
		}
	}
	for _, root := range additionalRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		discoveredRoots := []string{root}
		if gitRoot := discoverGitRepoRoot(root); gitRoot != "" {
			discoveredRoots = append(discoveredRoots, gitRoot)
		}
		for _, candidate := range discoveredRoots {
			manifestPath := findMarketplaceManifestPath(candidate)
			if manifestPath == "" {
				continue
			}
			manifestRoot := marketplaceRootForManifest(candidate, manifestPath)
			name := marketplaceNameFromManifestFile(manifestPath)
			if name == "" {
				name = filepath.Base(manifestRoot)
			}
			appendMarketplace(Marketplace{
				Name:       name,
				SourceType: string(MarketplaceSourceLocal),
				SourceURL:  manifestRoot,
				RootPath:   filepath.Clean(manifestRoot),
				AddedAt:    nowForMarketplaceConfig(now),
			}, false)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RootPath == out[j].RootPath {
			return out[i].Name < out[j].Name
		}
		return out[i].RootPath < out[j].RootPath
	})
	return out
}

func nowForMarketplaceConfig(now func() time.Time) time.Time {
	if now != nil {
		return now().UTC()
	}
	return time.Now().UTC()
}

func marketplaceNameFromManifestFile(manifestPath string) string {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return ""
	}
	var manifest marketplaceManifestFile
	if err := json.Unmarshal(data, &manifest); err != nil {
		return ""
	}
	return strings.TrimSpace(manifest.Name)
}

func discoverGitRepoRoot(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if info, statErr := os.Stat(abs); statErr != nil {
		return ""
	} else if !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	for current := abs; ; {
		gitPath := filepath.Join(current, ".git")
		if info, statErr := os.Stat(gitPath); statErr == nil {
			if !info.IsDir() {
				return current
			}
			if _, headErr := os.Stat(filepath.Join(gitPath, "HEAD")); headErr == nil {
				return current
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func configuredPluginsFromConfig(values map[string]any, cache *manifestCache) []PluginDetail {
	table, ok := values["plugins"].(map[string]any)
	if !ok {
		return nil
	}
	// #52220: `plugins._default` carries the activation default for
	// installed plugins and is not itself a plugin id (Rust
	// config/src/types.rs:1059-1072). The loop below must not turn it into
	// a detail named `_default`.
	policy := PluginsConfigTomlFromValues(values)
	out := make([]PluginDetail, 0, len(table))
	for id, raw := range table {
		if isPluginDefaultConfigKey(id) {
			continue
		}
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := firstNonEmpty(stringConfigValue(entry["name"]), pluginNameFromID(id))
		marketplaceName := firstNonEmpty(stringConfigValue(entry["marketplace"]), pluginMarketplaceFromID(id))
		pluginRoot := stringConfigValue(entry["path"])
		marketplacePath := stringConfigValue(entry["marketplace_path"])
		sourceType := firstNonEmpty(stringConfigValue(entry["source_type"]), "local")
		sourcePath := ""
		if sourceType != "local" && !strings.EqualFold(sourceType, "local") {
			sourcePath = configuredRemoteSourceSubdir(pluginRoot, marketplaceName, name)
		}
		plugin := marketplaceManifestPlugin{
			Name: name,
			Source: marketplacePluginSource{
				Source: sourceType,
				Path:   sourcePath,
				URL:    stringConfigValue(entry["source"]),
				Ref:    stringPtrIfNotEmpty(stringConfigValue(entry["ref"])),
				SHA:    stringPtrIfNotEmpty(stringConfigValue(entry["sha"])),
			},
		}
		manifest := readPluginManifestForRoot(pluginRoot, cache)
		detail := marketplacePluginDetailFromManifest(name, marketplaceName, "", marketplacePath, pluginRoot, plugin, manifest)
		detail.Summary.ID = id
		detail.Summary.Installed = boolConfigValue(entry["installed"], true)
		// Rust core-plugins/src/loader.rs:184-187 combines source enablement
		// with the policy as `enabled.unwrap_or(true) && allows_plugin(id)`,
		// so configuration can narrow an installation but never activate one
		// disabled at its source.
		detail.Summary.Enabled = boolConfigValue(entry["enabled"], true) && policy.AllowsPlugin(id)
		if detail.MarketplaceName == "" {
			detail.MarketplaceName = marketplaceName
		}
		out = append(out, detail)
	}
	return out
}

// configuredRemoteSourceSubdir recovers the marketplace-declared subdirectory
// for a configured Git/NPM plugin. Recorded config normally stores the relative
// subdirectory itself. Older configs that stored the materialized plugin root
// (<marketplace>/<plugin>/<subdir>) are reduced back to that tail so refresh
// clones the repository and reads the same subdirectory as the marketplace.
func configuredRemoteSourceSubdir(configPath string, marketplaceName string, pluginName string) string {
	configPath = strings.TrimSpace(configPath)
	marketplaceName = strings.TrimSpace(marketplaceName)
	pluginName = strings.TrimSpace(pluginName)
	if configPath == "" || marketplaceName == "" || pluginName == "" {
		return strings.TrimSpace(configPath)
	}
	if !filepath.IsAbs(configPath) {
		return filepath.ToSlash(filepath.Clean(configPath))
	}
	cleaned := filepath.Clean(configPath)
	anchor := string(filepath.Separator) + filepath.Join(marketplaceName, pluginName)
	index := strings.LastIndex(cleaned, anchor)
	if index < 0 {
		return ""
	}
	rest := strings.TrimPrefix(cleaned[index+len(anchor):], string(filepath.Separator))
	if rest == "" {
		return ""
	}
	return filepath.ToSlash(rest)
}

func (s *PluginService) preferActiveConfiguredPluginRoots(details []PluginDetail) []PluginDetail {
	if s == nil || len(details) == 0 {
		return details
	}
	store, err := NewPluginStore(s.CodexHome())
	if err != nil {
		return details
	}
	out := make([]PluginDetail, 0, len(details))
	for _, detail := range details {
		pluginID, parseErr := ParsePluginId(detail.Summary.ID)
		root, ok := store.ActivePluginRoot(pluginID)
		if parseErr == nil && ok {
			manifest := readPluginManifestForRoot(root, s.manifests)
			if manifest == nil && marketplacePluginHasSkills(root) {
				manifest = &pluginManifestFile{
					Name:         detail.Summary.Name,
					Version:      filepath.Base(root),
					ManifestPath: filepath.Join(root, ".codex-plugin", "plugin.json"),
					SkillsPath:   filepath.Join(root, "skills"),
				}
			}
			if manifest != nil {
				cached := marketplacePluginDetailFromManifest(
					detail.Summary.Name,
					detail.Summary.MarketplaceName,
					detail.MarketplaceRoot,
					firstNonEmptyStringPointer(detail.MarketplacePath),
					root,
					marketplaceManifestPlugin{Name: detail.Summary.Name},
					manifest,
				)
				cached.Summary.ID = detail.Summary.ID
				cached.Summary.Installed = detail.Summary.Installed
				cached.Summary.Enabled = detail.Summary.Enabled
				detail = cached
			}
		}
		out = append(out, detail)
	}
	return out
}

func firstNonEmptyStringPointer(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func pluginDetailConfigPath(detail *PluginDetail) string {
	if detail == nil {
		return ""
	}
	if path := strings.TrimSpace(detail.Summary.Source.Path); path != "" {
		return path
	}
	return pluginRootFromManifestPath(detail.ManifestPath)
}

func pluginNameFromID(id string) string {
	name, _, ok := strings.Cut(strings.TrimSpace(id), "@")
	if !ok {
		return strings.TrimSpace(id)
	}
	return name
}

func pluginMarketplaceFromID(id string) string {
	_, marketplace, ok := strings.Cut(strings.TrimSpace(id), "@")
	if !ok {
		return ""
	}
	return marketplace
}

func stringConfigValue(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

func boolConfigValue(value any, fallback bool) bool {
	switch v := value.(type) {
	case bool:
		return v
	default:
		return fallback
	}
}

func stringSliceConfigValue(value any) []string {
	switch v := value.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := stringConfigValue(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func timeConfigValue(value any) time.Time {
	text := stringConfigValue(value)
	if text == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
