package appserver

import (
	"context"
	"fmt"
	"strings"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/features"
	"codex_go/plugin"
)

type remotePluginInstallOutcome struct {
	Detail          *plugin.PluginDetail
	Response        *plugin.PluginInstallResponse
	EffectiveChange bool
	Telemetry       plugin.PluginInstallTelemetry
}

func (r *RuntimeRouter) installRemotePluginForRequest(ctx context.Context, params *plugin.PluginInstallParams) (*remotePluginInstallOutcome, error) {
	if r == nil || r.services.Config == nil || r.services.Plugins == nil {
		return nil, fmt.Errorf("%w: remote plugin install requires plugin and config services", plugin.ErrInvalidPluginRequest)
	}
	if r.services.WorkspaceCodexPluginsEnabled != nil && !*r.services.WorkspaceCodexPluginsEnabled {
		return nil, fmt.Errorf("%w: remote plugin install is disabled", plugin.ErrInvalidPluginRequest)
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return nil, err
	}
	if read == nil {
		return nil, fmt.Errorf("%w: config is empty", plugin.ErrInvalidPluginRequest)
	}
	cfg := config.NewConfigFromRead(read)
	if !features.Enabled(cfg.FeatureSettings(), "plugins") {
		return nil, fmt.Errorf("%w: remote plugin install is not enabled", plugin.ErrInvalidPluginRequest)
	}
	remoteID := strings.TrimSpace(params.PluginName)
	if remoteID == "" {
		remoteID = strings.TrimSpace(params.PluginID)
	}
	if !plugin.IsValidRemotePluginID(remoteID) {
		return nil, fmt.Errorf("%w: invalid remote plugin id %q", plugin.ErrInvalidPluginRequest, remoteID)
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	snapshot := r.accountAuthSnapshot(codexHome)
	token := appDirectoryAuthToken(snapshot)
	if token == "" {
		return nil, fmt.Errorf("%w: ChatGPT auth is required to install remote plugins", plugin.ErrInvalidPluginRequest)
	}
	options := &plugin.RemoteCatalogOptions{
		BaseURL: strings.TrimRight(cfg.ChatGPTBaseURL(), "/"), AccessToken: token,
		AccountID:  auth.AccountIDFromAuthForRestrictions(snapshot),
		ProductSKU: strings.TrimSpace(stringFromMap(read.Config, "apps_mcp_product_sku")),
		CodexHome:  codexHome, HTTPClient: plugin.HTTPDoer(r.accountHTTPClient()),
		RuntimeAuth: r.requirePlugins().RuntimeAuthProvider(),
	}
	detail, err := plugin.FetchRemotePluginDetail(ctx, options, remoteID)
	if err != nil {
		return nil, err
	}
	if detail.Availability == plugin.PluginDisabledByAdmin {
		return nil, fmt.Errorf("%w: remote plugin %q is disabled by admin", plugin.ErrInvalidPluginRequest, remoteID)
	}
	if detail.InstallationPolicy == plugin.InstallBlocked {
		return nil, fmt.Errorf("%w: remote plugin %q is not available for install", plugin.ErrInvalidPluginRequest, remoteID)
	}
	marketplaceName, err := plugin.CanonicalRemoteMarketplaceName(*detail)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", plugin.ErrInvalidPluginRequest, err)
	}
	if detail.Release.Version == nil || strings.TrimSpace(*detail.Release.Version) == "" {
		return nil, fmt.Errorf("%w: remote plugin %q did not provide a release version", plugin.ErrInvalidPluginRequest, remoteID)
	}
	version := strings.TrimSpace(*detail.Release.Version)
	if err := validateRemotePluginVersion(version); err != nil {
		return nil, err
	}
	release := plugin.AcquireRemoteInstalledPluginCacheMutation(codexHome)
	defer release()
	bundleRoot, verification, err := InstallRemotePluginBundleWithVerification(ctx, r.accountHTTPClient(), &RemotePluginBundleInstallParams{
		CodexHome: codexHome, MarketplaceName: marketplaceName, PluginName: detail.Name,
		Version: version, RemotePluginID: detail.ID,
		BundleDownloadURL:   stringValueOrEmpty(detail.Release.BundleDownloadURL),
		BundleDownloadError: detail.Release.BundleDownloadError, Scope: detail.Scope, ReleaseID: detail.Release.ReleaseID,
		Signing: detail.Release.Signing, AppManifest: detail.Release.AppManifest, Catalog: options,
	})
	if err != nil {
		return nil, err
	}
	mutation, err := plugin.InstallRemotePluginMutationWithResult(ctx, options, remoteID, strings.TrimSpace(params.InstallAttemptID))
	if err != nil {
		return nil, err
	}
	installed, err := plugin.BuildRemoteInstalledPluginDetail(*detail, marketplaceName, bundleRoot)
	if err != nil {
		return nil, err
	}
	currentRead, readErr := r.services.Config.Read(&config.ConfigReadParams{})
	if readErr != nil || currentRead == nil {
		currentRead = nil
	}
	stored, err := r.requirePlugins().RegisterRemoteInstall(installed)
	if err != nil {
		return nil, err
	}
	response := &plugin.PluginInstallResponse{AuthPolicy: detail.AuthenticationPolicy}
	if currentRead != nil && pluginAppsNeedingAuth(currentRead.Config, config.NewConfigFromRead(currentRead), stored.Summary.ID, mutation, usesChatGPTAuth(snapshot)) {
		response.AppsNeedingAuth = appsForRemoteInstall(mutation.AppsNeedingAuth)
	}
	r.services.Plugins.ClearRecommendedPluginsCache()
	return &remotePluginInstallOutcome{Detail: stored, Response: response, EffectiveChange: true,
		Telemetry: plugin.PluginInstallTelemetryInstalled(verification)}, nil
}

func stringValueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func pluginAppsNeedingAuth(values map[string]any, cfg *config.Config, pluginIDValue string, mutation *plugin.RemotePluginInstallMutationResult, chatGPTAuth bool) bool {
	if !chatGPTAuth || mutation == nil || len(mutation.AppsNeedingAuth) == 0 || !features.Enabled(cfg.FeatureSettings(), "apps") {
		return false
	}
	return plugin.PluginsConfigTomlFromValues(values).AllowsPlugin(pluginIDValue)
}

func usesChatGPTAuth(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	mode := snapshot.Mode()
	return mode == "chatgpt" || mode == "chatgptAuthTokens"
}

func appsForRemoteInstall(appIDs []string) []plugin.AppSummary {
	out := make([]plugin.AppSummary, 0, len(appIDs))
	for _, id := range appIDs {
		out = append(out, plugin.AppSummary{ID: id, Name: id})
	}
	return out
}
