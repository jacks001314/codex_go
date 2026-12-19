package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	RemoteCatalogScopeGlobal    = "GLOBAL"
	RemoteCatalogScopeUser      = "USER"
	RemoteCatalogScopeWorkspace = "WORKSPACE"

	RemoteCreatedByMeMarketplaceName       = "created-by-me-remote"
	RemoteWorkspaceMarketplaceName         = "workspace-directory"
	RemoteWorkspaceSharedWithMeMarketplace = "workspace-shared-with-me"
	RemoteWorkspaceSharedWithMePrivate     = "workspace-shared-with-me-private"
	RemoteWorkspaceSharedWithMeUnlisted    = "workspace-shared-with-me-unlisted"

	remoteCatalogCacheDir    = "cache/remote_plugin_catalog"
	remoteCatalogPageLimit   = 100
	remoteCatalogCacheTTL    = 10 * time.Minute
	remoteCatalogHTTPTimeout = 15 * time.Second
)

// RemoteCatalogOptions configures one remote plugin catalog request.
type RemoteCatalogOptions struct {
	BaseURL      string
	AccessToken  string
	AccountID    string
	ProductSKU   string
	Scope        string
	Collection   string
	CodexHome    string
	HTTPClient   HTTPDoer
	ForceRefresh bool
	// RuntimeAuth resolves runtime request credentials per request when runtime
	// agent instances are enabled (Rust #59564).
	RuntimeAuth RuntimeAuthProvider
}

// RemoteCatalogRelease is the release metadata returned by the remote catalog.
type RemoteCatalogRelease struct {
	Version               *string                  `json:"version"`
	RequiresLocalExecutor *bool                    `json:"requires_local_executor"`
	DisplayName           string                   `json:"display_name"`
	Description           string                   `json:"description"`
	BundleDownloadURL     *string                  `json:"bundle_download_url"`
	BundleDownloadError   string                   `json:"-"`
	ReleaseID             string                   `json:"-"`
	Signing               json.RawMessage          `json:"signing"`
	AppManifest           json.RawMessage          `json:"app_manifest"`
	AppIDs                []string                 `json:"app_ids"`
	AppTemplates          []AppTemplateSummary     `json:"app_templates"`
	Keywords              []string                 `json:"keywords"`
	Interface             *PluginInterface         `json:"interface"`
	Skills                []RemoteCatalogSkill     `json:"skills"`
	OnboardingSkillName   *string                  `json:"onboarding_skill_name"`
	MCPServers            []RemoteCatalogMCPServer `json:"mcp_servers"`
}

// RemoteCatalogSkill is the skill summary embedded in a remote release.
type RemoteCatalogSkill struct {
	Name             string                   `json:"name"`
	Description      string                   `json:"description"`
	ShortDescription *string                  `json:"short_description"`
	Interface        *RemoteCatalogSkillIface `json:"interface"`
}

// RemoteCatalogSkillIface is the display metadata for one catalog skill.
type RemoteCatalogSkillIface struct {
	DisplayName      *string `json:"display_name"`
	ShortDescription *string `json:"short_description"`
	BrandColor       *string `json:"brand_color"`
	DefaultPrompt    *string `json:"default_prompt"`
	IconSmallURL     *string `json:"icon_small_url"`
	IconLargeURL     *string `json:"icon_large_url"`
}

// RemoteCatalogMCPServer identifies an MCP server in a remote release.
type RemoteCatalogMCPServer struct {
	Key string `json:"key"`
}

func (r *RemoteCatalogRelease) UnmarshalJSON(data []byte) error {
	type release RemoteCatalogRelease
	var resolved release
	wire := struct {
		*release
		ID            json.RawMessage `json:"id"`
		DownloadError json.RawMessage `json:"bundle_download_error"`
	}{release: &resolved}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	_ = json.Unmarshal(wire.ID, &resolved.ReleaseID)
	_ = json.Unmarshal(wire.DownloadError, &resolved.BundleDownloadError)
	resolved.BundleDownloadError = NormalizeBundleDownloadError(resolved.BundleDownloadError)
	*r = RemoteCatalogRelease(resolved)
	return nil
}

// RemoteCatalogPlugin is one remote plugin directory entry.
type RemoteCatalogPlugin struct {
	ID                               string                       `json:"id"`
	Name                             string                       `json:"name"`
	CanonicalAppID                   *string                      `json:"canonical_app_id"`
	Scope                            string                       `json:"scope"`
	Discoverability                  string                       `json:"discoverability"`
	CreatorAccountUserID             *string                      `json:"creator_account_user_id"`
	CreatorName                      *string                      `json:"creator_name"`
	ShareURL                         *string                      `json:"share_url"`
	SharePrincipals                  []RemotePluginSharePrincipal `json:"share_principals"`
	CanPublishToWorkspace            *bool                        `json:"can_publish_to_workspace"`
	InstallationPolicy               PluginInstallPolicy          `json:"installation_policy"`
	InstallationPolicySource         *PluginInstallPolicySource   `json:"installation_policy_source"`
	MustShowInstallationInterstitial *bool                        `json:"must_show_installation_interstitial"`
	AuthenticationPolicy             PluginAuthPolicy             `json:"authentication_policy"`
	Availability                     PluginAvailability           `json:"status"`
	DisabledReason                   *PluginDisabledReason        `json:"disabled_reason"`
	EligiblePlanTypes                *[]string                    `json:"eligible_plan_types"`
	Release                          RemoteCatalogRelease         `json:"release"`
}

// RemotePluginSharePrincipal is one principal in a workspace plugin share.
type RemotePluginSharePrincipal struct {
	PrincipalType string `json:"principal_type"`
	PrincipalID   string `json:"principal_id"`
	Role          string `json:"role"`
	Name          string `json:"name"`
}

// CanonicalRemoteMarketplaceName derives the local marketplace from the
// Plugin Service response; caller-provided marketplace names are not trusted.
func CanonicalRemoteMarketplaceName(plugin RemoteCatalogPlugin) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(plugin.Scope)) {
	case RemoteCatalogScopeGlobal:
		return RemoteGlobalMarketplaceName, nil
	case RemoteCatalogScopeUser:
		return RemoteCreatedByMeMarketplaceName, nil
	case RemoteCatalogScopeWorkspace:
		switch strings.ToUpper(strings.TrimSpace(plugin.Discoverability)) {
		case "LISTED":
			return RemoteWorkspaceMarketplaceName, nil
		case "PRIVATE", "UNLISTED":
			return RemoteWorkspaceSharedWithMeMarketplace, nil
		default:
			return "", fmt.Errorf("workspace plugin %q did not include discoverability", plugin.ID)
		}
	default:
		return "", fmt.Errorf("remote plugin %q has unsupported scope %q", plugin.ID, plugin.Scope)
	}
}

type remoteCatalogPage struct {
	Plugins    []RemoteCatalogPlugin `json:"plugins"`
	Pagination struct {
		NextPageToken *string `json:"next_page_token"`
	} `json:"pagination"`
}

type remoteCatalogCacheFile struct {
	FetchedAt time.Time             `json:"fetched_at"`
	Plugins   []RemoteCatalogPlugin `json:"plugins"`
}

// RemoteMarketplaceNameForScope maps a catalog scope to the canonical
// marketplace name Rust uses for remote plugins.
func RemoteMarketplaceNameForScope(scope string) string {
	switch strings.ToUpper(strings.TrimSpace(scope)) {
	case RemoteCatalogScopeUser:
		return RemoteCreatedByMeMarketplaceName
	case RemoteCatalogScopeWorkspace:
		return RemoteWorkspaceMarketplaceName
	default:
		return RemoteGlobalMarketplaceName
	}
}

// RemoteCatalogScopeForMarketplace returns the catalog scope for a remote
// marketplace name.
func RemoteCatalogScopeForMarketplace(name string) (string, bool) {
	switch strings.TrimSpace(name) {
	case RemoteGlobalMarketplaceName:
		return RemoteCatalogScopeGlobal, true
	case RemoteCreatedByMeMarketplaceName:
		return RemoteCatalogScopeUser, true
	case RemoteWorkspaceMarketplaceName,
		RemoteWorkspaceSharedWithMeMarketplace,
		RemoteWorkspaceSharedWithMePrivate,
		RemoteWorkspaceSharedWithMeUnlisted:
		return RemoteCatalogScopeWorkspace, true
	default:
		return "", false
	}
}

// FetchRemoteCatalogPlugins lists one remote directory scope, optionally
// filtered by collection, and caches the merged pages by scope/collection.
func FetchRemoteCatalogPlugins(ctx context.Context, opts *RemoteCatalogOptions) ([]RemoteCatalogPlugin, error) {
	if opts == nil {
		return nil, fmt.Errorf("remote catalog options are required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	token := strings.TrimSpace(opts.AccessToken)
	if baseURL == "" {
		return nil, fmt.Errorf("ChatGPT base URL is required for remote plugins")
	}
	if token == "" {
		return nil, fmt.Errorf("ChatGPT auth is required to load remote plugins")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	scope := strings.ToUpper(strings.TrimSpace(opts.Scope))
	if scope == "" {
		scope = RemoteCatalogScopeGlobal
	}
	if cachePath, ok := remoteCatalogCachePath(opts, baseURL, scope); ok && !opts.ForceRefresh {
		if cached, err := readRemoteCatalogCache(cachePath); err == nil && cached != nil {
			return cached, nil
		}
	}
	plugins, err := fetchRemoteCatalogPages(ctx, opts, baseURL, token, scope)
	if err != nil {
		return nil, err
	}
	if cachePath, ok := remoteCatalogCachePath(opts, baseURL, scope); ok {
		_ = writeRemoteCatalogCache(cachePath, plugins)
	}
	return plugins, nil
}

// BuildRemoteInstalledPluginDetail turns a materialized remote bundle into the
// complete installed inventory entry. The bundle manifest supplies local
// skills, hooks, apps and MCP declarations; the live catalog response supplies
// server-owned availability and install metadata.
func BuildRemoteInstalledPluginDetail(candidate RemoteCatalogPlugin, marketplaceName, root string) (PluginDetail, error) {
	name := strings.TrimSpace(candidate.Name)
	marketplaceName = strings.TrimSpace(marketplaceName)
	if name == "" || marketplaceName == "" {
		return PluginDetail{}, fmt.Errorf("remote plugin name and marketplace are required")
	}
	resolved, err := loadPluginManifest(root)
	if err != nil {
		return PluginDetail{}, err
	}
	var manifest *pluginManifestFile
	if resolved != nil {
		manifest = &resolved.Manifest
	}
	detail := marketplacePluginDetailFromManifest(name, marketplaceName, root, "", root,
		marketplaceManifestPlugin{Name: name, Keywords: append([]string(nil), candidate.Release.Keywords...)}, manifest)
	description := strings.TrimSpace(firstNonEmpty(candidate.Release.Description, detail.Summary.Description))
	detail.Summary.ID = pluginID(name, marketplaceName)
	detail.Summary.DisplayName = strings.TrimSpace(firstNonEmpty(candidate.Release.DisplayName, detail.Summary.DisplayName, name))
	detail.Summary.Description = description
	detail.Description = stringPtrIfNotEmpty(description)
	detail.Summary.RemotePluginID = strings.TrimSpace(candidate.ID)
	detail.Summary.Version = cloneStringPtr(candidate.Release.Version)
	detail.Summary.Availability = candidate.Availability
	detail.Summary.DisabledReason = candidate.DisabledReason
	detail.Summary.EligiblePlanTypes = cloneStringSlicePtr(candidate.EligiblePlanTypes)
	detail.Summary.InstallPolicy = candidate.InstallationPolicy
	detail.Summary.InstallPolicySource = candidate.InstallationPolicySource
	detail.Summary.MustShowInstallationInterstitial = candidate.MustShowInstallationInterstitial
	detail.Summary.AuthPolicy = candidate.AuthenticationPolicy
	detail.Summary.Source = PluginSource{Type: "remote", Path: root}
	detail.Summary.HasSkills = marketplacePluginHasSkillsForManifest(root, manifest)
	detail.Summary.Keywords = trimPluginInterfaceStrings(candidate.Release.Keywords)
	if detail.Summary.Keywords == nil {
		detail.Summary.Keywords = []string{}
	}
	detail.Summary.Installed = true
	detail.Summary.Enabled = true
	if candidate.Release.Interface != nil {
		iface := clonePluginInterface(*candidate.Release.Interface)
		if detail.Summary.DisplayName != "" {
			iface.DisplayName = stringPtrIfNotEmpty(detail.Summary.DisplayName)
		}
		detail.Summary.Interface = &iface
	}
	if len(candidate.Release.AppTemplates) > 0 {
		detail.AppTemplates = cloneAppTemplateSummaries(candidate.Release.AppTemplates)
	}
	if candidate.Release.OnboardingSkillName != nil {
		if onboarding := strings.TrimSpace(*candidate.Release.OnboardingSkillName); onboarding != "" {
			for i := range detail.Skills {
				if strings.TrimSpace(detail.Skills[i].Name) == onboarding {
					if detail.Skills[i].Path != nil {
						detail.onboardingSkillPath = *detail.Skills[i].Path
					}
					detail.OnboardingSkill = onboardingSkillForDetail(detail)
					break
				}
			}
		}
	}
	if len(candidate.Release.MCPServers) > 0 {
		servers := make([]string, 0, len(candidate.Release.MCPServers))
		seen := map[string]bool{}
		for _, server := range candidate.Release.MCPServers {
			if key := strings.TrimSpace(server.Key); key != "" && !seen[key] {
				seen[key] = true
				servers = append(servers, key)
			}
		}
		sort.Strings(servers)
		detail.MCPServers = servers
		detail.Summary.MCPServers = append([]string(nil), servers...)
	}
	detail.CanonicalAppID = cloneStringPtr(candidate.CanonicalAppID)
	detail.MarketplaceRoot = root
	detail.MarketplacePath = stringPtrIfNotEmpty(root)
	detail.ShareURL = cloneStringPtr(candidate.ShareURL)
	if strings.EqualFold(strings.TrimSpace(candidate.Scope), RemoteCatalogScopeWorkspace) {
		principals := make([]PluginSharePrincipal, 0, len(candidate.SharePrincipals))
		for _, principal := range candidate.SharePrincipals {
			principals = append(principals, PluginSharePrincipal{
				PrincipalType: strings.TrimSpace(principal.PrincipalType), PrincipalID: strings.TrimSpace(principal.PrincipalID),
				Role: strings.TrimSpace(principal.Role), Name: strings.TrimSpace(principal.Name),
			})
		}
		detail.Summary.ShareContext = &PluginShareContext{
			RemotePluginID: strings.TrimSpace(candidate.ID), RemoteVersion: cloneStringPtr(candidate.Release.Version),
			Discoverability: stringPtrIfNotEmpty(strings.ToUpper(strings.TrimSpace(candidate.Discoverability))),
			ShareURL:        cloneStringPtr(candidate.ShareURL), CreatorAccountUserID: cloneStringPtr(candidate.CreatorAccountUserID),
			CreatorName: cloneStringPtr(candidate.CreatorName), SharePrincipals: principals,
			CanPublishToWorkspace: cloneBoolPtr(candidate.CanPublishToWorkspace),
		}
	}
	return detail, nil
}

// FetchRemotePluginDetail fetches one remote plugin with its bundle download
// URL and app manifest populated.
func FetchRemotePluginDetail(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID string) (*RemoteCatalogPlugin, error) {
	if opts == nil {
		return nil, fmt.Errorf("remote catalog options are required")
	}
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return nil, fmt.Errorf("remote plugin id is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	token := strings.TrimSpace(opts.AccessToken)
	if baseURL == "" || token == "" {
		return nil, fmt.Errorf("ChatGPT auth is required for remote plugins")
	}
	client := opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, remoteCatalogHTTPTimeout)
	defer cancel()
	endpoint := baseURL + "/ps/plugins/" + url.PathEscape(remotePluginID) + "?includeDownloadUrls=true"
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	if accountID := strings.TrimSpace(opts.AccountID); accountID != "" {
		request.Header.Set("ChatGPT-Account-ID", accountID)
	}
	sku := strings.TrimSpace(opts.ProductSKU)
	if sku == "" {
		sku = CODEXProductSKU
	}
	request.Header.Set("OAI-Product-Sku", sku)
	if err := ApplyRuntimeAuth(requestCtx, request, opts.RuntimeAuth); err != nil {
		return nil, fmt.Errorf("authorize remote plugin request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch remote plugin detail: %w", err)
	}
	defer response.Body.Close()
	var detail RemoteCatalogPlugin
	decodeErr := json.NewDecoder(response.Body).Decode(&detail)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("remote plugin detail request failed with status %d", response.StatusCode)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode remote plugin detail: %w", decodeErr)
	}
	if detail.ID != remotePluginID {
		return nil, fmt.Errorf("remote plugin detail returned id %q, want %q", detail.ID, remotePluginID)
	}
	return &detail, nil
}

func fetchRemoteCatalogPages(ctx context.Context, opts *RemoteCatalogOptions, baseURL, token, scope string) ([]RemoteCatalogPlugin, error) {
	client := opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	var plugins []RemoteCatalogPlugin
	pageToken := ""
	for {
		endpoint, err := url.Parse(baseURL + "/ps/plugins/list")
		if err != nil {
			return nil, fmt.Errorf("parse remote plugin catalog endpoint: %w", err)
		}
		query := endpoint.Query()
		query.Set("scope", scope)
		query.Set("limit", fmt.Sprintf("%d", remoteCatalogPageLimit))
		if collection := strings.TrimSpace(opts.Collection); collection != "" {
			query.Set("collection", collection)
		}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		endpoint.RawQuery = query.Encode()
		requestCtx, cancel := context.WithTimeout(ctx, remoteCatalogHTTPTimeout)
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			cancel()
			return nil, err
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		if accountID := strings.TrimSpace(opts.AccountID); accountID != "" {
			request.Header.Set("ChatGPT-Account-ID", accountID)
		}
		sku := strings.TrimSpace(opts.ProductSKU)
		if sku == "" {
			sku = CODEXProductSKU
		}
		request.Header.Set("OAI-Product-Sku", sku)
		if err := ApplyRuntimeAuth(requestCtx, request, opts.RuntimeAuth); err != nil {
			cancel()
			return nil, fmt.Errorf("authorize remote plugin request: %w", err)
		}
		response, err := client.Do(request)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("fetch remote plugin catalog: %w", err)
		}
		var page remoteCatalogPage
		decodeErr := json.NewDecoder(response.Body).Decode(&page)
		_ = response.Body.Close()
		cancel()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil, fmt.Errorf("remote plugin catalog request failed with status %d", response.StatusCode)
		}
		if decodeErr != nil {
			return nil, fmt.Errorf("decode remote plugin catalog: %w", decodeErr)
		}
		plugins = append(plugins, page.Plugins...)
		if page.Pagination.NextPageToken == nil || strings.TrimSpace(*page.Pagination.NextPageToken) == "" {
			return plugins, nil
		}
		pageToken = strings.TrimSpace(*page.Pagination.NextPageToken)
	}
}

func remoteCatalogCachePath(opts *RemoteCatalogOptions, baseURL, scope string) (string, bool) {
	home := strings.TrimSpace(opts.CodexHome)
	if home == "" {
		return "", false
	}
	productSKU := strings.TrimSpace(opts.ProductSKU)
	if productSKU == "" {
		productSKU = CODEXProductSKU
	}
	key := strings.Join([]string{
		baseURL,
		strings.TrimSpace(opts.AccountID),
		scope,
		strings.TrimSpace(opts.Collection),
		productSKU,
	}, "\x00")
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(home, remoteCatalogCacheDir, hex.EncodeToString(sum[:])+".json"), true
}

func readRemoteCatalogCache(path string) ([]RemoteCatalogPlugin, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if time.Since(info.ModTime()) > remoteCatalogCacheTTL {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cached remoteCatalogCacheFile
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, err
	}
	return cached.Plugins, nil
}

func writeRemoteCatalogCache(path string, plugins []RemoteCatalogPlugin) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(remoteCatalogCacheFile{FetchedAt: time.Now().UTC(), Plugins: plugins}, "", "  ")
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

// RemotePluginInstallMutationResult distinguishes an explicit empty app list
// from a response that omitted app_ids_needing_auth.
type RemotePluginInstallMutationResult struct {
	AppsNeedingAuth []string
}

// InstallRemotePluginMutation performs the remote install mutation and returns
// the app ids that need authentication.
func InstallRemotePluginMutation(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID string) ([]string, error) {
	result, err := InstallRemotePluginMutationWithResult(ctx, opts, remotePluginID, "")
	if err != nil {
		return nil, err
	}
	return result.AppsNeedingAuth, nil
}

// InstallRemotePluginMutationWithAttempt performs the remote install mutation
// with an optional Plugin Service install attempt id.
func InstallRemotePluginMutationWithAttempt(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID string, installAttemptID string) ([]string, error) {
	result, err := InstallRemotePluginMutationWithResult(ctx, opts, remotePluginID, installAttemptID)
	if err != nil {
		return nil, err
	}
	return result.AppsNeedingAuth, nil
}

// InstallRemotePluginMutationWithResult preserves the omitted-vs-empty app list
// distinction required by the app-server install response.
func InstallRemotePluginMutationWithResult(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID string, installAttemptID string) (*RemotePluginInstallMutationResult, error) {
	_, apps, err := remotePluginMutation(ctx, opts, remotePluginID, "install", true, strings.TrimSpace(installAttemptID))
	if err != nil {
		return nil, err
	}
	return &RemotePluginInstallMutationResult{AppsNeedingAuth: apps}, nil
}

// UninstallRemotePluginMutation disables one remote plugin server-side.
func UninstallRemotePluginMutation(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID string) error {
	_, _, err := remotePluginMutation(ctx, opts, remotePluginID, "uninstall", false, "")
	return err
}

func remotePluginMutation(ctx context.Context, opts *RemoteCatalogOptions, remotePluginID, action string, wantEnabled bool, installAttemptID string) (bool, []string, error) {
	if opts == nil {
		return false, nil, fmt.Errorf("remote catalog options are required")
	}
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return false, nil, fmt.Errorf("remote plugin id is required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	token := strings.TrimSpace(opts.AccessToken)
	if baseURL == "" || token == "" {
		return false, nil, fmt.Errorf("ChatGPT auth is required for remote plugins")
	}
	client := opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	endpoint := baseURL + "/ps/plugins/" + url.PathEscape(remotePluginID) + "/" + action
	if action == "install" {
		endpoint += "?includeAppsNeedingAuth=true"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, remoteCatalogHTTPTimeout)
	defer cancel()
	var requestBody io.Reader
	if action == "install" && installAttemptID != "" {
		encoded, err := json.Marshal(struct {
			InstallAttemptID string `json:"install_attempt_id"`
		}{InstallAttemptID: installAttemptID})
		if err != nil {
			return false, nil, fmt.Errorf("encode remote plugin install request: %w", err)
		}
		requestBody = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, requestBody)
	if err != nil {
		return false, nil, err
	}
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	if accountID := strings.TrimSpace(opts.AccountID); accountID != "" {
		request.Header.Set("ChatGPT-Account-ID", accountID)
	}
	sku := strings.TrimSpace(opts.ProductSKU)
	if sku == "" {
		sku = CODEXProductSKU
	}
	request.Header.Set("OAI-Product-Sku", sku)
	if err := ApplyRuntimeAuth(requestCtx, request, opts.RuntimeAuth); err != nil {
		return false, nil, fmt.Errorf("authorize remote plugin request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return false, nil, fmt.Errorf("remote plugin %s failed: %w", action, err)
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false, nil, fmt.Errorf("remote plugin %s failed with status %d: %s", action, response.StatusCode, strings.TrimSpace(string(body)))
	}
	if readErr != nil {
		return false, nil, readErr
	}
	var mutation struct {
		ID                string          `json:"id"`
		Enabled           *bool           `json:"enabled"`
		AppIDsNeedingAuth json.RawMessage `json:"app_ids_needing_auth"`
	}
	if err := json.Unmarshal(body, &mutation); err != nil {
		return false, nil, fmt.Errorf("decode remote plugin %s response: %w", action, err)
	}
	if mutation.ID != remotePluginID {
		return false, nil, fmt.Errorf("remote plugin %s returned id %q, want %q", action, mutation.ID, remotePluginID)
	}
	if mutation.Enabled == nil || *mutation.Enabled != wantEnabled {
		return false, nil, fmt.Errorf("remote plugin %s returned enabled=%v", action, mutation.Enabled)
	}
	if len(mutation.AppIDsNeedingAuth) == 0 || string(mutation.AppIDsNeedingAuth) == "null" {
		return false, nil, nil
	}
	var appIDs []string
	if err := json.Unmarshal(mutation.AppIDsNeedingAuth, &appIDs); err != nil {
		return false, nil, fmt.Errorf("decode remote plugin %s app ids: %w", action, err)
	}
	return true, appIDs, nil
}
