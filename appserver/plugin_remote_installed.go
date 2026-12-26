package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/features"
	"codex_go/plugin"
)

const (
	remoteInstalledGlobalMarketplace          = "openai-curated-remote"
	remoteInstalledUserMarketplace            = "created-by-me-remote"
	remoteInstalledWorkspaceMarketplace       = "workspace-directory"
	remoteInstalledWorkspaceSharedMarketplace = "workspace-shared-with-me"
)

var remoteInstalledPluginSyncFailures = struct {
	sync.Mutex
	failedRemote                []string
	failedMaterializationRemote []string
}{}

type remoteInstalledPluginPage struct {
	Plugins    []remoteInstalledPlugin `json:"plugins"`
	Pagination struct {
		NextPageToken *string `json:"next_page_token"`
	} `json:"pagination"`
}

type remoteInstalledPlugin struct {
	ID                 string                       `json:"id"`
	Name               string                       `json:"name"`
	CanonicalAppID     *string                      `json:"canonical_app_id"`
	Scope              string                       `json:"scope"`
	Discoverability    string                       `json:"discoverability"`
	InstalledAt        *time.Time                   `json:"installed_at"`
	Enabled            bool                         `json:"enabled"`
	Availability       plugin.PluginAvailability    `json:"status"`
	DisabledReason     *plugin.PluginDisabledReason `json:"disabled_reason"`
	EligiblePlanTypes  *[]string                    `json:"eligible_plan_types"`
	DisabledSkillNames []string                     `json:"disabled_skill_names"`
	Release            plugin.RemoteCatalogRelease  `json:"release"`
}

func (r *RuntimeRouter) startInstalledRemotePluginSync() {
	go func() {
		_, _ = r.reconcileInstalledRemotePlugins(context.Background())
	}()
}

// reconcileInstalledRemotePlugins performs one installed remote-plugin
// synchronization pass and returns whether the cache was refreshed plus any
// fatal error. It is the synchronous body used by both startup/background sync
// and plugin/reconcile.
func (r *RuntimeRouter) reconcileInstalledRemotePlugins(ctx context.Context) (bool, error) {
	if r == nil || r.services.Plugins == nil || r.services.Config == nil {
		return false, nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		if err != nil {
			return false, fmt.Errorf("read config for installed remote plugins: %w", err)
		}
		return false, nil
	}
	cfg := config.NewConfigFromRead(read)
	if !features.Enabled(cfg.FeatureSettings(), "plugins") || !features.Enabled(cfg.FeatureSettings(), "remote_plugin") {
		return false, nil
	}
	if r.services.WorkspaceCodexPluginsEnabled != nil && !*r.services.WorkspaceCodexPluginsEnabled {
		return false, nil
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		return false, nil
	}
	snapshot := r.accountAuthSnapshot(codexHome)
	authIdentity := remoteInstalledPluginsAuthIdentityFromSnapshot(snapshot)
	token := appDirectoryAuthToken(snapshot)
	if token == "" {
		return false, nil
	}
	accountID := auth.AccountIDFromAuthForRestrictions(snapshot)
	baseURL := strings.TrimRight(cfg.ChatGPTBaseURL(), "/")
	productSKU := strings.TrimSpace(stringFromMap(read.Config, "apps_mcp_product_sku"))
	client := r.accountHTTPClient()
	generation, releaseSync, ok := tryAcquireRemoteInstalledPluginSync(codexHome)
	if !ok {
		return false, nil
	}
	defer releaseSync()
	if ctx == nil {
		ctx = context.Background()
	}
	detailsByMarketplace, err := fetchInstalledRemotePluginDetails(ctx, client, baseURL, token, accountID, productSKU, codexHome)
	if err != nil {
		return false, err
	}
	if !remoteInstalledPluginGenerationCurrent(codexHome, generation) ||
		remoteInstalledPluginsAuthIdentityFromSnapshot(r.accountAuthSnapshot(codexHome)) != authIdentity {
		return false, nil
	}
	for marketplaceName, details := range detailsByMarketplace {
		for index := range details {
			details[index].CanonicalAppAuthIdentity = remoteInstalledPluginsAuthIdentityKey(authIdentity)
		}
		detailsByMarketplace[marketplaceName] = details
	}
	changed := false
	var metadataChangeIDs []string
	for _, marketplaceName := range []string{
		remoteInstalledGlobalMarketplace,
		remoteInstalledUserMarketplace,
		remoteInstalledWorkspaceMarketplace,
		remoteInstalledWorkspaceSharedMarketplace,
	} {
		marketplaceChanged, changeID := r.services.Plugins.ReplaceInstalledRemotePluginsWithChanges(marketplaceName, detailsByMarketplace[marketplaceName])
		if marketplaceChanged {
			changed = true
		}
		if changeID != "" {
			metadataChangeIDs = append(metadataChangeIDs, changeID)
		}
	}
	// Rust #46309: a display-only metadata refresh publishes the new payload for
	// display consumers but keeps live MCP sessions and cached skill resources,
	// so the derived caches are cleared only when behavior changed. Rust #60505
	// tags the refresh with InstalledPluginMetadata and the change id when the
	// invalidation came from installed-plugin metadata.
	if changed {
		reason := mcpRefreshReasonEffectivePluginsChanged
		changeID := ""
		if len(metadataChangeIDs) > 0 {
			reason = mcpRefreshReasonInstalledPluginMetadata
			changeID = strings.Join(metadataChangeIDs, ",")
		}
		r.effectivePluginsChangedFor(reason, changeID)
	}
	return true, nil
}

func (r *RuntimeRouter) accountAuthSnapshot(codexHome string) *auth.AuthDotJSON {
	if r != nil && r.services.Account != nil {
		if snapshot := r.services.Account.AuthSnapshot(); snapshot != nil {
			return snapshot
		}
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil || resolved == nil {
		return nil
	}
	return &resolved.Auth
}

func fetchInstalledRemotePluginDetails(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, baseURL string, token string, accountID string, productSKU string, codexHome string) (map[string][]plugin.PluginDetail, error) {
	clearRemoteInstalledPluginSyncFailures()
	// The archive signing-key request uses the same resolved credentials as
	// the installed-plugin listing (Rust #63487).
	signingHeaders := http.Header{}
	signingHeaders.Set("Authorization", "Bearer "+token)
	if strings.TrimSpace(accountID) != "" {
		signingHeaders.Set("ChatGPT-Account-ID", accountID)
	}
	sku := strings.TrimSpace(productSKU)
	if sku == "" {
		sku = plugin.CODEXProductSKU
	}
	signingHeaders.Set("OAI-Product-Sku", sku)
	// One cache per materialization pass: every plugin that shares the Plugin
	// Service endpoint and credentials reuses the same key listing (Rust #63490).
	signingKeys := &plugin.SigningKeyCache{}
	installed := map[string]remoteInstalledPlugin{}
	for _, scope := range []string{"GLOBAL", "USER", "WORKSPACE"} {
		pageToken := ""
		for {
			endpoint, err := url.Parse(baseURL + "/ps/plugins/installed")
			if err != nil {
				return nil, fmt.Errorf("parse installed plugins endpoint: %w", err)
			}
			query := endpoint.Query()
			query.Set("scope", scope)
			query.Set("includeDownloadUrls", "true")
			if pageToken != "" {
				query.Set("pageToken", pageToken)
			}
			endpoint.RawQuery = query.Encode()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
			if err != nil {
				return nil, fmt.Errorf("create installed plugins request: %w", err)
			}
			request.Header.Set("Authorization", "Bearer "+token)
			if strings.TrimSpace(accountID) != "" {
				request.Header.Set("ChatGPT-Account-ID", accountID)
			}
			sku := strings.TrimSpace(productSKU)
			if sku == "" {
				sku = plugin.CODEXProductSKU
			}
			request.Header.Set("OAI-Product-Sku", sku)
			response, err := client.Do(request)
			if err != nil {
				return nil, fmt.Errorf("fetch installed plugins: %w", err)
			}
			var page remoteInstalledPluginPage
			decodeErr := json.NewDecoder(response.Body).Decode(&page)
			_ = response.Body.Close()
			if response.StatusCode < 200 || response.StatusCode >= 300 || decodeErr != nil {
				if decodeErr != nil {
					return nil, fmt.Errorf("decode installed plugins response: %w", decodeErr)
				}
				return nil, fmt.Errorf("fetch installed plugins: HTTP %d", response.StatusCode)
			}
			for _, candidate := range page.Plugins {
				id := strings.TrimSpace(candidate.ID)
				name := strings.TrimSpace(candidate.Name)
				if id == "" || name == "" {
					return nil, fmt.Errorf("installed plugins response contains an incomplete plugin snapshot")
				}
				if err := plugin.ValidatePluginSegment(name, "plugin name"); err != nil {
					return nil, fmt.Errorf("installed plugin %q has an invalid local cache name: %w", id, err)
				}
				marketplaceName := remoteInstalledMarketplaceForPlugin(scope, candidate)
				installed[marketplaceName+"\x00"+id] = candidate
			}
			if page.Pagination.NextPageToken == nil || strings.TrimSpace(*page.Pagination.NextPageToken) == "" {
				break
			}
			pageToken = strings.TrimSpace(*page.Pagination.NextPageToken)
		}
	}
	keys := make([]string, 0, len(installed))
	for key := range installed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	detailsByMarketplace := map[string][]plugin.PluginDetail{}
	installedNamesByMarketplace := map[string]map[string]struct{}{}
	for _, key := range keys {
		candidate := installed[key]
		marketplaceName := strings.SplitN(key, "\x00", 2)[0]
		name := strings.TrimSpace(candidate.Name)
		if installedNamesByMarketplace[marketplaceName] == nil {
			installedNamesByMarketplace[marketplaceName] = map[string]struct{}{}
		}
		installedNamesByMarketplace[marketplaceName][name] = struct{}{}
		root, err := ensureRemoteInstalledPluginCacheWithKeys(ctx, client, codexHome, marketplaceName, candidate, remotePluginArchiveSigningContext{ServiceBaseURL: baseURL, Headers: signingHeaders}, signingKeys)
		if err != nil || root == "" {
			if candidate.Enabled {
				recordRemoteInstalledPluginMaterializationFailure(candidate.ID)
			}
			root = firstNonEmpty(root, filepath.Join(codexHome, "plugins", "cache", marketplaceName, name))
		}
		if !candidate.Enabled {
			continue
		}
		var installedAt *int64
		if candidate.InstalledAt != nil {
			seconds := candidate.InstalledAt.Unix()
			installedAt = &seconds
		}
		pluginKey := name + "@" + marketplaceName
		summary := plugin.PluginSummary{
			ID:                pluginKey,
			Name:              name,
			DisplayName:       firstNonEmpty(strings.TrimSpace(candidate.Release.DisplayName), name),
			Description:       strings.TrimSpace(candidate.Release.Description),
			MarketplaceName:   marketplaceName,
			RemotePluginID:    strings.TrimSpace(candidate.ID),
			Version:           cloneStringPtrAppserver(candidate.Release.Version),
			Availability:      candidate.Availability,
			DisabledReason:    candidate.DisabledReason,
			EligiblePlanTypes: candidate.EligiblePlanTypes,
			HasSkills:         remotePluginCacheHasSkills(root),
			Installed:         true,
			InstalledAt:       installedAt,
			Enabled:           true,
		}
		// Rust #70617: remote installed summaries report the version and package
		// root from one local installation only when its persisted remote identity
		// matches the catalog row.
		if store, storeErr := plugin.NewPluginStore(codexHome); storeErr == nil && store != nil {
			if installation, ok := store.MatchingRemoteInstallation(pluginKey, strings.TrimSpace(candidate.ID)); ok {
				summary.LocalVersion = stringPtrIfNotEmptyAppserver(installation.Version)
				summary.InstalledPath = stringPtrIfNotEmptyAppserver(installation.Root)
			}
		}
		detailsByMarketplace[marketplaceName] = append(detailsByMarketplace[marketplaceName], plugin.PluginDetail{
			MarketplaceName: marketplaceName,
			MarketplaceRoot: root,
			Summary:         summary,
			CanonicalAppID:  cloneStringPtrAppserver(candidate.CanonicalAppID),
		})
	}
	if err := removeStaleRemoteInstalledPluginCaches(codexHome, installedNamesByMarketplace); err != nil {
		return nil, fmt.Errorf("remove stale remote installed plugin caches: %w", err)
	}
	return detailsByMarketplace, nil
}

func clearRemoteInstalledPluginSyncFailures() {
	remoteInstalledPluginSyncFailures.Lock()
	remoteInstalledPluginSyncFailures.failedRemote = nil
	remoteInstalledPluginSyncFailures.failedMaterializationRemote = nil
	remoteInstalledPluginSyncFailures.Unlock()
}

func recordRemoteInstalledPluginMaterializationFailure(remotePluginID string) {
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return
	}
	remoteInstalledPluginSyncFailures.Lock()
	remoteInstalledPluginSyncFailures.failedMaterializationRemote = append(remoteInstalledPluginSyncFailures.failedMaterializationRemote, remotePluginID)
	remoteInstalledPluginSyncFailures.Unlock()
}

func takeRemoteInstalledPluginSyncFailures() ([]string, []string) {
	remoteInstalledPluginSyncFailures.Lock()
	failedRemote := append([]string(nil), remoteInstalledPluginSyncFailures.failedRemote...)
	failedMaterialization := append([]string(nil), remoteInstalledPluginSyncFailures.failedMaterializationRemote...)
	remoteInstalledPluginSyncFailures.failedRemote = nil
	remoteInstalledPluginSyncFailures.failedMaterializationRemote = nil
	remoteInstalledPluginSyncFailures.Unlock()
	return failedRemote, failedMaterialization
}

func remoteInstalledMarketplaceForPlugin(requestedScope string, candidate remoteInstalledPlugin) string {
	scope := strings.ToUpper(strings.TrimSpace(candidate.Scope))
	if scope == "" {
		scope = requestedScope
	}
	switch scope {
	case "USER":
		return remoteInstalledUserMarketplace
	case "WORKSPACE":
		if discoverability := strings.ToUpper(strings.TrimSpace(candidate.Discoverability)); discoverability == "PRIVATE" || discoverability == "UNLISTED" {
			return remoteInstalledWorkspaceSharedMarketplace
		}
		return remoteInstalledWorkspaceMarketplace
	default:
		return remoteInstalledGlobalMarketplace
	}
}

func remotePluginCacheHasSkills(root string) bool {
	entries, err := os.ReadDir(filepath.Join(root, "skills"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if info, err := os.Stat(filepath.Join(root, "skills", entry.Name(), SkillFilename)); err == nil && !info.IsDir() {
				return true
			}
		}
	}
	if info, err := os.Stat(filepath.Join(root, "skills", SkillFilename)); err == nil && !info.IsDir() {
		return true
	}
	return false
}
