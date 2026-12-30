package appserver

// Explicit gateway sign-in RPCs.
//
// Rust parity: codex-rs/app-server/src/request_processors/account_processor/
// gateway_oauth.rs plus gateway_oauth_notifications.rs (#47170/#47207). The
// sign-in shares credentials with inference, and cancellation is bound to the
// connection that started it.

import (
	"codex_go/network"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
	"codex_go/turn"
)

// GatewayOAuthStatus mirrors the app-server wire enum (camelCase).
type GatewayOAuthStatus string

const (
	GatewayOAuthStatusNotReady  GatewayOAuthStatus = "notReady"
	GatewayOAuthStatusStarted   GatewayOAuthStatus = "started"
	GatewayOAuthStatusSucceeded GatewayOAuthStatus = "succeeded"
	GatewayOAuthStatusFailed    GatewayOAuthStatus = "failed"
)

// GatewayOAuthChangedNotification forwards OAuth progress for the app's
// current gateway. auth_url is an authorization handoff and is only sent to the
// connection that started the login.
type GatewayOAuthChangedNotification struct {
	// LoginID correlates a device-authorization completion with the prompt that
	// started it; other notifications leave it null (Rust #60486).
	LoginID    *string            `json:"loginId"`
	AuthURL    *string            `json:"authUrl"`
	ProviderID string             `json:"providerId"`
	Status     GatewayOAuthStatus `json:"status"`
	Error      *string            `json:"error"`
}

// GatewayOAuthReadResponse is the current effective gateway policy and
// credential readiness; it never contains credentials.
type GatewayOAuthReadResponse struct {
	ProviderID   string `json:"providerId"`
	ProviderName string `json:"providerName"`
	Required     bool   `json:"required"`
	// SupportsDeviceAuth reports whether the provider configures a device
	// authorization endpoint (Rust #60486).
	SupportsDeviceAuth bool                `json:"supportsDeviceAuth"`
	Status             *GatewayOAuthStatus `json:"status"`
	Error              *string             `json:"error"`
}

// GatewayOAuthTarget identifies an explicit service to authorize instead of
// the selected model provider (Rust #62859). Only {"kind":"configServer"} is
// defined, and only the dedicated --startup-oauth connection may send it.
type GatewayOAuthTarget struct {
	Kind string `json:"kind"`
}

// GatewayOAuthTargetConfigServer authorizes the config server bundled with the
// application rather than a model provider gateway.
const GatewayOAuthTargetConfigServer = "configServer"

// StartupGatewayOAuthChangedNotification is the browser handoff on the
// dedicated --startup-oauth connection (Rust #62859). The regular
// account/gatewayOAuth/changed notification stays in use elsewhere.
type StartupGatewayOAuthChangedNotification struct {
	Target  GatewayOAuthTarget `json:"target"`
	Status  GatewayOAuthStatus `json:"status"`
	AuthURL string             `json:"authUrl"`
}

// GatewayOAuthReadParams selects the configured provider whose gateway
// credential readiness is read. A nil provider keeps the current provider
// (Rust #59819).
type GatewayOAuthReadParams struct {
	ModelProvider *string `json:"modelProvider,omitempty"`
}

// GatewayOAuthLoginParams selects the configured provider to authorize. The
// default provider and any thread's provider stay unchanged. Target is
// serialized as null when omitted, matching Rust's wire shape (Rust #62859).
type GatewayOAuthLoginParams struct {
	ModelProvider *string `json:"modelProvider,omitempty"`
	// Target is available only on --startup-oauth and is mutually exclusive
	// with ModelProvider; the regular login handler rejects it (Rust #62859).
	Target *GatewayOAuthTarget `json:"target"`
	// DeviceAuth asks for the device-authorization flow (Rust #60486).
	DeviceAuth bool `json:"deviceAuth,omitempty"`
}

// GatewayOAuthPrompt is the device-authorization prompt a caller must show
// before the grant is approved.
type GatewayOAuthPrompt struct {
	LoginID         string `json:"loginId"`
	VerificationURL string `json:"verificationUrl"`
	UserCode        string `json:"userCode"`
}

// GatewayOAuthLoginResponse carries a device prompt when one is needed and
// stays null when saved credentials already satisfy the gateway.
type GatewayOAuthLoginResponse struct {
	Prompt *GatewayOAuthPrompt `json:"prompt"`
}

type GatewayOAuthCancelResponse struct{}

// activeGatewayLogin tracks the one in-flight caller-initiated sign-in and the
// connection that owns it.
type activeGatewayLogin struct {
	connectionID string
	cancel       context.CancelFunc
	done         chan struct{}
}

// gatewayOAuthProvider resolves the effective provider's gateway credential
// manager. A nil manager means the selected provider does not use gateway OAuth.
func (r *RuntimeRouter) gatewayOAuthProvider(modelProvider string) (string, string, []*auth.GatewayAuthManager, error) {
	r.ensureGatewayOAuthStatusWatcher()
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{})
	if err != nil {
		return "", "", nil, errors.New("failed to load gateway configuration: " + err.Error())
	}
	explicit := strings.TrimSpace(modelProvider)
	providerID := firstNonEmpty(explicit, stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
	if explicit != "" {
		// Rust #59819 validates an explicit selector against current managed
		// policy without changing the default or any thread's provider.
		if err := r.validateGatewayOAuthProviderSelection(cfg, explicit); err != nil {
			return "", "", nil, err
		}
	}
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || providerInfo == nil {
		return providerID, "", nil, errors.New("failed to load gateway configuration: unknown model provider")
	}
	provider := model.CreateRuntimeProviderWithResidency(providerID, *providerInfo, nil, managedResidencyForConfig(cfg))
	if configured, ok := provider.(*model.ConfiguredProvider); ok {
		// App-server sessions own a ConfigService CODEX_HOME, which can differ
		// from the process environment used by the runtime constructor.
		configured = configured.WithCodexHome(r.codexHomeForRollout())
		provider = configured
	}
	configured, ok := provider.(*model.ConfiguredProvider)
	if !ok {
		if _, err := provider.GatewayAuthManager(); err != nil {
			return providerID, providerInfo.Name, nil, err
		}
		return providerID, providerInfo.Name, nil, nil
	}
	if err := configuredGatewayError(configured); err != nil {
		return providerID, providerInfo.Name, nil, err
	}
	if manager := configured.GatewayAuthRuntime(); manager != nil {
		r.gatewayClientsMu.Lock()
		if r.gatewayClients == nil {
			r.gatewayClients = map[string]*model.GatewayAuthManager{}
		}
		r.gatewayClients[providerID] = manager
		r.gatewayClientsMu.Unlock()
	}
	return providerID, providerInfo.Name, configured.GatewayOAuthSessions(), nil
}

// configuredGatewayError preserves the setup error returned by
// ConfiguredProvider.GatewayAuthManager without exposing internals.
func configuredGatewayError(provider *model.ConfiguredProvider) error {
	_, err := provider.GatewayAuthManager()
	return err
}

// validateGatewayOAuthProviderSelection applies the managed provider
// requirement and the configured-provider catalog to an explicit selector.
func (r *RuntimeRouter) validateGatewayOAuthProviderSelection(cfg *config.Config, providerID string) error {
	requirements, err := r.managedModelProviderRequirements()
	if err != nil {
		return configLoadInvalidRequest(err)
	}
	if requirements != nil && requirements.ModelProvider != nil && *requirements.ModelProvider != providerID {
		return configLoadInvalidRequest(&ModelProviderError{
			Kind:                  ModelProviderPolicyConflict,
			ModelProvider:         providerID,
			RequiredModelProvider: *requirements.ModelProvider,
		})
	}
	providers, err := model.ProvidersFromConfigForCWD(configValues(cfg), stringConfigValue(cfg, "openai_base_url"), "")
	if err != nil {
		return configLoadInvalidRequest(err)
	}
	if _, ok := providers[providerID]; !ok {
		return configLoadInvalidRequest(&ModelProviderError{Kind: ModelProviderNotConfigured, ModelProvider: providerID})
	}
	return nil
}

// decodeGatewayOAuthLoginParams decodes the optional login parameters once so
// provider selection, the startup target and device authorization stay
// consistent (Rust #62859).
func decodeGatewayOAuthLoginParams(request *Request) (GatewayOAuthLoginParams, error) {
	if request == nil {
		return GatewayOAuthLoginParams{}, nil
	}
	raw := strings.TrimSpace(string(request.Params))
	if raw == "" || raw == "null" {
		return GatewayOAuthLoginParams{}, nil
	}
	var params GatewayOAuthLoginParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return GatewayOAuthLoginParams{}, jsonRPCInvalidRequest("Invalid params: " + err.Error())
	}
	return params, nil
}

// gatewayOAuthProviderSelection decodes the optional modelProvider parameter.
// An absent, null, or empty selector keeps the current provider.
func gatewayOAuthProviderSelection(request *Request) (string, error) {
	params, err := decodeGatewayOAuthLoginParams(request)
	if err != nil {
		return "", err
	}
	if params.ModelProvider == nil {
		return "", nil
	}
	return strings.TrimSpace(*params.ModelProvider), nil
}

// gatewayOAuthLoginDeviceAuth decodes the optional deviceAuth flag.
func gatewayOAuthLoginDeviceAuth(request *Request) (bool, error) {
	params, err := decodeGatewayOAuthLoginParams(request)
	if err != nil {
		return false, err
	}
	return params.DeviceAuth, nil
}

// gatewayOAuthCredentialProviderIDs lists every configured provider whose
// gateway OAuth configuration shares the selected provider's credential, so a
// sign-in reports readiness for all of them (Rust #59819).
func gatewayOAuthCredentialProviderIDs(values map[string]any, openAIBaseURL string, providerID string) []string {
	providers, err := model.ProvidersFromConfigForCWD(values, openAIBaseURL, "")
	if err != nil {
		return nil
	}
	base, ok := providers[providerID]
	if !ok || base.GatewayOAuth == nil {
		return nil
	}
	baseSessions := gatewayOAuthShareConfigs(base.GatewayOAuth)
	if len(baseSessions) == 0 {
		return nil
	}
	ids := make([]string, 0, len(providers))
	for id, info := range providers {
		if info.GatewayOAuth == nil || !gatewayOAuthSharesAny(info.GatewayOAuth, baseSessions) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func gatewayOAuthShareConfigs(config *model.GatewayOAuthConfig) []auth.GatewayAuthConfig {
	if config == nil {
		return nil
	}
	var out []auth.GatewayAuthConfig
	if config.IsNamed() {
		for _, settings := range config.Named {
			out = append(out, gatewayOAuthSettingsAuthConfig(settings))
		}
		return out
	}
	if settings := config.SingleSettings(); settings != nil {
		return []auth.GatewayAuthConfig{gatewayOAuthSettingsAuthConfig(settings)}
	}
	if config.CredentialExport != nil {
		return nil
	}
	return out
}

func gatewayOAuthSettingsAuthConfig(settings *model.GatewayOAuthSettings) auth.GatewayAuthConfig {
	if settings == nil {
		return auth.GatewayAuthConfig{}
	}
	resource := ""
	if settings.Resource != nil {
		resource = strings.TrimSpace(*settings.Resource)
	}
	return auth.GatewayAuthConfig{
		AuthorizationURL:       strings.TrimSpace(settings.AuthorizationURL),
		DeviceAuthorizationURL: strings.TrimSpace(settings.DeviceAuthorizationURL),
		TokenURL:               strings.TrimSpace(settings.TokenURL),
		ClientID:               strings.TrimSpace(settings.ClientID),
		Resource:               resource,
		Scopes:                 append([]string(nil), settings.Scopes...),
		RedirectPort:           settings.RedirectPort,
		CredentialsStore:       strings.TrimSpace(settings.CredentialsStore),
	}
}

func gatewayOAuthSharesAny(config *model.GatewayOAuthConfig, targets []auth.GatewayAuthConfig) bool {
	for _, candidate := range gatewayOAuthShareConfigs(config) {
		for _, target := range targets {
			if candidate.SharesCredentials(target) {
				return true
			}
		}
	}
	return false
}

func (r *RuntimeRouter) handleGatewayOAuthRead(request *Request) (*GatewayOAuthReadResponse, error) {
	selection, err := gatewayOAuthProviderSelection(request)
	if err != nil {
		return nil, err
	}
	providerID, providerName, sessions, err := r.gatewayOAuthProvider(selection)
	if err != nil {
		return nil, err
	}
	if len(sessions) == 0 {
		return &GatewayOAuthReadResponse{ProviderID: providerID, ProviderName: providerName}, nil
	}
	statuses := make([]auth.GatewayAuthStatus, 0, len(sessions))
	pending := make([]*auth.GatewayAuthManager, 0, len(sessions))
	for _, session := range sessions {
		status, err := session.Status()
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
		if status.Kind != auth.GatewayAuthStatusSucceeded {
			pending = append(pending, session)
		}
	}
	supportsDevice := false
	if len(sessions) == 1 {
		supportsDevice = sessions[0].SupportsDeviceAuthorization()
	} else if len(pending) == 1 {
		supportsDevice = pending[0].SupportsDeviceAuthorization()
	}
	aggregate, _ := model.GatewayAuthStatusAggregate(statuses)
	wireStatus := gatewayOAuthWireStatus(aggregate)
	response := &GatewayOAuthReadResponse{
		ProviderID:         providerID,
		ProviderName:       providerName,
		Required:           true,
		SupportsDeviceAuth: supportsDevice,
		Status:             &wireStatus,
	}
	if strings.TrimSpace(aggregate.Message) != "" {
		message := aggregate.Message
		response.Error = &message
	}
	return response, nil
}

func gatewayOAuthWireStatus(status auth.GatewayAuthStatus) GatewayOAuthStatus {
	switch status.Kind {
	case auth.GatewayAuthStatusStarted:
		return GatewayOAuthStatusStarted
	case auth.GatewayAuthStatusSucceeded:
		return GatewayOAuthStatusSucceeded
	case auth.GatewayAuthStatusFailed:
		return GatewayOAuthStatusFailed
	default:
		return GatewayOAuthStatusNotReady
	}
}

func gatewayOAuthAllSignedIn(sessions []*auth.GatewayAuthManager) bool {
	statuses := make([]auth.GatewayAuthStatus, 0, len(sessions))
	for _, session := range sessions {
		status, err := session.Status()
		if err != nil {
			return false
		}
		statuses = append(statuses, status)
	}
	aggregate, ok := model.GatewayAuthStatusAggregate(statuses)
	return ok && aggregate.Kind == auth.GatewayAuthStatusSucceeded
}

func gatewayOAuthPendingSignIns(ctx context.Context, sessions []*auth.GatewayAuthManager) ([]*auth.GatewayAuthManager, error) {
	pending := make([]*auth.GatewayAuthManager, 0, len(sessions))
	for _, session := range sessions {
		needsLogin, err := session.NeedsLogin(ctx)
		if err != nil {
			return nil, jsonRPCInvalidRequest("Could not check saved Gateway sign-in")
		}
		if needsLogin {
			pending = append(pending, session)
		}
	}
	return pending, nil
}

// gatewayOAuthBrowserSignIns mirrors Rust browser_sign_ins: if multiple saved
// sign-ins are not all ready, prompt only those that actually need a login;
// when all saved credentials are ready, an explicit login reconnect prompts all.
func gatewayOAuthBrowserSignIns(ctx context.Context, sessions []*auth.GatewayAuthManager) ([]*auth.GatewayAuthManager, error) {
	if len(sessions) > 1 && !gatewayOAuthAllSignedIn(sessions) {
		return gatewayOAuthPendingSignIns(ctx, sessions)
	}
	return sessions, nil
}

func gatewayOAuthFinishLogin(sessions []*auth.GatewayAuthManager) (*GatewayOAuthLoginResponse, error) {
	if len(sessions) > 1 && !gatewayOAuthAllSignedIn(sessions) {
		return nil, errors.New("Another gateway sign-in is required. Sign in again.")
	}
	return &GatewayOAuthLoginResponse{}, nil
}

// gatewayOAuthProviderSummary resolves the active provider's gateway OAuth
// sessions and provider metadata for status subscriptions and usage reads.
// Unlike gatewayOAuthProvider it never validates an explicit provider selector.
func (r *RuntimeRouter) gatewayOAuthProviderSummary() (string, string, *model.ProviderInfo, []*auth.GatewayAuthManager, error) {
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{})
	if err != nil {
		return "", "", nil, nil, errors.New("failed to load gateway configuration: " + err.Error())
	}
	providerID := firstNonEmpty(stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || providerInfo == nil {
		return providerID, "", nil, nil, errors.New("failed to load gateway configuration: unknown model provider")
	}
	provider := model.CreateRuntimeProviderWithResidency(providerID, *providerInfo, nil, managedResidencyForConfig(cfg))
	if configured, ok := provider.(*model.ConfiguredProvider); ok {
		configured = configured.WithCodexHome(r.codexHomeForRollout())
		provider = configured
	}
	configured, ok := provider.(*model.ConfiguredProvider)
	if !ok {
		if _, err := provider.GatewayAuthManager(); err != nil {
			return providerID, providerInfo.Name, providerInfo, nil, err
		}
		return providerID, providerInfo.Name, providerInfo, nil, nil
	}
	if err := configuredGatewayError(configured); err != nil {
		return providerID, providerInfo.Name, providerInfo, nil, err
	}
	return providerID, providerInfo.Name, providerInfo, configured.GatewayOAuthSessions(), nil
}

// logoutGateway clears the selected provider's gateway credentials (Rust
// AccountRequestProcessor::logout_gateway, #69954). It reserves every unique
// credential login lock first, so an in-flight sign-in in another process is
// left alone. Configuration failures only block logout when the startup config
// selected gateway OAuth or a cached gateway client exists; a broken unrelated
// config must not prevent a normal primary-account logout.
func (r *RuntimeRouter) logoutGateway() error {
	providerID, _, _, sessions, err := r.gatewayOAuthProviderSummary()
	if err != nil {
		// Regular account logout must still work with a broken config unless the
		// startup config or a previously created gateway client selected OAuth.
		if !r.gatewayOAuthStartupConfigUsesGateway() && !r.hasCachedGatewayOAuthClient() {
			return nil
		}
		return err
	}
	if len(sessions) == 0 {
		return nil
	}
	reservations := make([]*auth.GatewayLoginAttempt, 0, len(sessions))
	seen := map[string]bool{}
	for _, session := range sessions {
		credentialID := session.CredentialID()
		if credentialID == "" || seen[credentialID] {
			continue
		}
		attempt, reserveErr := session.TryStartLogin()
		if reserveErr != nil {
			for _, held := range reservations {
				_ = held.Close()
			}
			return fmt.Errorf("gateway logout failed: %w", reserveErr)
		}
		reservations = append(reservations, attempt)
		seen[credentialID] = true
	}
	defer func() {
		for _, held := range reservations {
			_ = held.Close()
		}
	}()
	// Reserve all sessions before deleting any grant so a locked later session
	// does not leave the provider partially logged out.
	for _, session := range sessions {
		if _, logoutErr := session.Logout(context.Background()); logoutErr != nil {
			return fmt.Errorf("gateway logout failed: %w", logoutErr)
		}
	}
	_ = providerID
	return nil
}

func (r *RuntimeRouter) gatewayOAuthStartupConfigUsesGateway() bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	values, err := config.Load(r.services.Config.CodexHome())
	if err != nil || values == nil {
		return false
	}
	info, err := model.ProviderForConfigID(values.Values, firstNonEmpty(stringConfigValue(values, "model_provider"), model.OpenAIProviderID), stringConfigValue(values, "openai_base_url"))
	return err == nil && info != nil && info.GatewayOAuth != nil
}

func (r *RuntimeRouter) hasCachedGatewayOAuthClient() bool {
	if r == nil {
		return false
	}
	r.gatewayClientsMu.Lock()
	defer r.gatewayClientsMu.Unlock()
	return len(r.gatewayClients) > 0
}

// readGatewayUsage implements Rust read_provider_usage + account usage::read.
// Every failure maps to the exact app-server error text, and the whole read
// (including credential resolution) is bounded by the 5s usage timeout.
func (r *RuntimeRouter) readGatewayUsage(providerID string, providerInfo *model.ProviderInfo) (*auth.GetAccountRateLimitsResponse, error) {
	if providerInfo == nil {
		return nil, errors.New("missing usage_url")
	}
	if strings.TrimSpace(providerInfo.UsageURL) == "" {
		return nil, errors.New("missing usage_url")
	}
	usageInfo := providerInfo
	if providerInfo.GatewayOAuth != nil && providerInfo.GatewayOAuth.IsNamed() {
		usageInfo = providerInfo.GatewayOAuth.ForUsage(providerInfo)
	}
	if usageInfo == nil {
		return nil, errors.New("usage_url requires a gateway_oauth.gateway_sso sign-in")
	}
	if err := usageInfo.Validate(); err != nil {
		return nil, err
	}
	type usageResult struct {
		response *auth.GetAccountRateLimitsResponse
		err      error
	}
	result := make(chan usageResult, 1)
	go func() {
		response, err := r.readGatewayUsageWithTimeout(providerID, providerInfo, usageInfo)
		result <- usageResult{response: response, err: err}
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case out := <-result:
		return out.response, out.err
	case <-timer.C:
		return nil, errors.New("Gateway usage request timed out")
	}
}

func (r *RuntimeRouter) readGatewayUsageWithTimeout(providerID string, providerInfo, usageInfo *model.ProviderInfo) (*auth.GetAccountRateLimitsResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var primarySnapshot *auth.AuthDotJSON
	if usageInfo.UsesFirstPartyAuthPath() {
		resolved, resolveErr := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
		if resolveErr != nil {
			return nil, errors.New("Could not resolve provider credentials for usage")
		}
		if resolved == nil {
			return nil, errors.New("Sign in to your primary account to read gateway usage")
		}
		primarySnapshot = &resolved.Auth
	}
	provider := model.CreateRuntimeProviderWithResidency(providerID, *usageInfo, primarySnapshot, managedResidencyForConfig(r.effectiveConfigForSessionTelemetry()))
	if primarySnapshot == nil && usageInfo.HasCommandAuth() {
		provider = model.CreateRuntimeProviderForID(providerID, *usageInfo, nil)
	}
	configured, ok := provider.(*model.ConfiguredProvider)
	if !ok {
		return nil, errors.New("Could not initialize gateway authentication")
	}
	configured = configured.WithCodexHome(r.codexHomeForRollout())
	if err := configuredGatewayError(configured); err != nil {
		return nil, errors.New("Could not initialize gateway authentication")
	}
	authHeaders, err := configured.ProviderUsageAuth(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Gateway usage request timed out")
		}
		return nil, errors.New("Gateway credentials unavailable. Sign in to the gateway and try again.")
	}
	apiProvider, err := configured.APIProvider()
	if err != nil {
		return nil, errors.New("Could not resolve the usage provider")
	}
	requestURL, err := url.Parse(strings.TrimSpace(usageInfo.UsageURL))
	if err != nil || requestURL.Scheme == "" || requestURL.Host == "" {
		return nil, errors.New("Could not fetch gateway usage")
	}
	if len(apiProvider.QueryParams) > 0 {
		query := requestURL.Query()
		for key, value := range apiProvider.QueryParams {
			query.Set(key, value)
		}
		requestURL.RawQuery = query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, errors.New("Could not fetch gateway usage")
	}
	request.Header.Set("Accept", "application/json")
	if err := authHeaders.Apply(ctx, request, nil); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Gateway usage request timed out")
		}
		return nil, errors.New("Could not fetch gateway usage")
	}
	base := r.accountHTTPClient()
	if policyDoer, ok := base.(*network.PolicyHTTPDoer); ok {
		if standard, ok := policyDoer.HTTPClient(); ok {
			base = standard
		}
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if standard, ok := base.(*http.Client); ok {
		client.Transport = standard.Transport
		client.Jar = standard.Jar
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Gateway usage request timed out")
		}
		return nil, errors.New("Could not fetch gateway usage")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		if r != nil && r.gatewayEnrolledUsageUnavailable(providerID) {
			return nil, gatewayUsageUnavailable(providerID)
		}
		return nil, errors.New("Gateway usage request failed (HTTP 404)")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("Gateway usage request failed (HTTP %d)", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Gateway usage request timed out")
		}
		return nil, errors.New("Could not fetch gateway usage")
	}
	if len(body) > 64*1024 {
		return nil, errors.New("Invalid monthly usage response from the gateway")
	}
	spend, ok := model.DecodeCurrentUserSpend(body)
	if !ok {
		return nil, errors.New("Invalid monthly usage response from the gateway")
	}
	return gatewayUsageResponse(providerID, providerInfo.Name, spend), nil
}

func (r *RuntimeRouter) gatewayEnrolledUsageUnavailable(providerID string) bool {
	// Rust only synthesizes the managed gateway usage endpoint for an enrolled
	// provider named "gateway"; explicit usage_url 404s remain request errors.
	if r == nil || strings.TrimSpace(providerID) != "gateway" {
		return false
	}
	requirements := r.requireConfig().Requirements()
	return requirements != nil && requirements.Requirements != nil && requirements.Requirements.GatewayEnrolled()
}

func gatewayUsageUnavailable(providerID string) error {
	return &gatewayUsageUnavailableError{providerID: providerID}
}

type gatewayUsageUnavailableError struct{ providerID string }

func (e *gatewayUsageUnavailableError) Error() string {
	return "usage is unavailable for model provider `" + strings.TrimSpace(e.providerID) + "`"
}
func (e *gatewayUsageUnavailableError) Unwrap() error { return ErrJSONRPCInvalidRequest }
func (e *gatewayUsageUnavailableError) JSONRPCErrorData() map[string]any {
	return map[string]any{"reason": "usageUnavailable"}
}

func gatewayUsageResponse(providerID, providerName string, spend model.CurrentUserSpend) *auth.GetAccountRateLimitsResponse {
	id := strings.TrimSpace(providerID)
	name := strings.TrimSpace(providerName)
	limit := spend.LimitUSD
	if limit == "" {
		limit = "unlimited"
	}
	remaining := int32(100)
	if spend.UsedPercent != nil {
		remaining = 100 - *spend.UsedPercent
	}
	reached := spend.Reached
	snapshot := auth.RateLimitSnapshot{
		LimitID:   &id,
		LimitName: &name,
		IndividualLimit: &auth.SpendControlLimitSnapshot{
			Unit:             auth.SpendControlUnitUSD,
			Limit:            limit,
			Used:             spend.UsedUSD,
			RemainingPercent: remaining,
			ResetsAt:         spend.ResetsAt,
		},
		SpendControlReached: &reached,
	}
	return &auth.GetAccountRateLimitsResponse{
		RateLimits:          snapshot,
		RateLimitsByLimitID: map[string]auth.RateLimitSnapshot{id: snapshot},
	}
}

func (r *RuntimeRouter) currentUsageProvider() (string, *model.ProviderInfo, error) {
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{})
	if err != nil || cfg == nil {
		return "", nil, errors.New("failed to load gateway configuration")
	}
	providerID := firstNonEmpty(stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
	info, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || info == nil {
		return providerID, nil, errors.New("unknown model provider")
	}
	if strings.TrimSpace(info.UsageURL) == "" {
		return providerID, nil, nil
	}
	return providerID, info, nil
}

func (r *RuntimeRouter) handleGatewayOAuthLogin(request *Request) (*GatewayOAuthLoginResponse, error) {
	connectionID := ""
	if request != nil {
		connectionID = strings.TrimSpace(request.ConnectionID)
	}
	params, err := decodeGatewayOAuthLoginParams(request)
	if err != nil {
		return nil, err
	}
	if params.Target != nil {
		return nil, jsonRPCInvalidRequest("Explicit gateway OAuth targets are available only during startup")
	}
	selection := ""
	if params.ModelProvider != nil {
		selection = strings.TrimSpace(*params.ModelProvider)
	}
	deviceAuth := params.DeviceAuth
	providerID, _, sessions, err := r.gatewayOAuthProvider(selection)
	if err != nil {
		return nil, err
	}
	if len(sessions) == 0 {
		if selection != "" {
			return nil, jsonRPCInvalidRequest("The selected provider does not use gateway OAuth")
		}
		return nil, jsonRPCInvalidRequest("The current provider does not use gateway OAuth")
	}
	// Rust: primary OpenAI auth must exist before starting an explicit gateway login.
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{})
	if err == nil && cfg != nil {
		if providerInfo, providerErr := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url")); providerErr == nil && providerInfo != nil &&
			providerInfo.RequiresOpenAIAuth && strings.TrimSpace(providerInfo.EnvKey) == "" && strings.TrimSpace(providerInfo.ExperimentalBearerToken) == "" && providerInfo.Auth == nil {
			if account := r.requireAccount(); account == nil || account.AuthSnapshot() == nil {
				return nil, jsonRPCInvalidRequest("Sign in to your primary account before signing in to the gateway")
			}
		}
	}
	credentialProviders := []string{providerID}
	if cfg != nil {
		if shared := gatewayOAuthCredentialProviderIDs(configValues(cfg), stringConfigValue(cfg, "openai_base_url"), providerID); len(shared) > 0 {
			credentialProviders = shared
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	active := &activeGatewayLogin{connectionID: connectionID, cancel: cancel, done: make(chan struct{})}
	r.gatewayLoginMu.Lock()
	if r.gatewayLogin != nil {
		r.gatewayLoginMu.Unlock()
		cancel()
		return nil, jsonRPCInvalidRequest("Gateway sign-in is already in progress")
	}
	r.gatewayLogin = active
	r.gatewayLoginMu.Unlock()
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			r.gatewayLoginMu.Lock()
			if r.gatewayLogin == active {
				r.gatewayLogin = nil
			}
			r.gatewayLoginMu.Unlock()
			close(active.done)
		})
	}
	if deviceAuth {
		return r.loginGatewayWithDeviceCode(ctx, cancel, release, sessions, providerID, connectionID, credentialProviders)
	}
	defer release()
	pending, err := gatewayOAuthBrowserSignIns(ctx, sessions)
	if err != nil {
		return nil, err
	}
	for _, session := range pending {
		loginErr := session.LoginWithBrowser(ctx, func(url string) {
			authURL := url
			r.notifyToConnection(connectionID, NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
				AuthURL:    &authURL,
				ProviderID: providerID,
				Status:     GatewayOAuthStatusStarted,
			})
		})
		if loginErr != nil {
			message := loginErr.Error()
			for _, id := range credentialProviders {
				r.notify(NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
					ProviderID: id,
					Status:     GatewayOAuthStatusFailed,
					Error:      &message,
				})
			}
			return nil, errors.New(message)
		}
	}
	response, finishErr := gatewayOAuthFinishLogin(sessions)
	if finishErr != nil {
		message := finishErr.Error()
		for _, id := range credentialProviders {
			r.notify(NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
				ProviderID: id,
				Status:     GatewayOAuthStatusFailed,
				Error:      &message,
			})
		}
		return nil, finishErr
	}
	for _, id := range credentialProviders {
		r.notify(NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
			ProviderID: id,
			Status:     GatewayOAuthStatusSucceeded,
		})
	}
	return response, nil
}

// loginGatewayWithDeviceCode starts the device flow for exactly one pending
// session, answers with its prompt, and reports the correlated completion.
func (r *RuntimeRouter) loginGatewayWithDeviceCode(
	ctx context.Context,
	cancel context.CancelFunc,
	release func(),
	sessions []*auth.GatewayAuthManager,
	providerID string,
	connectionID string,
	credentialProviders []string,
) (*GatewayOAuthLoginResponse, error) {
	anyDevice := false
	for _, session := range sessions {
		if session.SupportsDeviceAuthorization() {
			anyDevice = true
			break
		}
	}
	if !anyDevice {
		cancel()
		release()
		return nil, jsonRPCInvalidRequest("The gateway does not support device authorization")
	}
	pending := make([]*auth.GatewayAuthManager, 0, len(sessions))
	for _, session := range sessions {
		needsLogin, err := session.NeedsLogin(ctx)
		if err != nil {
			cancel()
			release()
			return nil, jsonRPCInvalidRequest("Could not check saved Gateway sign-in")
		}
		if needsLogin {
			pending = append(pending, session)
		}
	}
	if len(pending) == 0 {
		cancel()
		release()
		return gatewayOAuthFinishLogin(sessions)
	}
	if len(pending) > 1 {
		cancel()
		release()
		return nil, jsonRPCInvalidRequest("Use browser sign-in to authorize multiple gateway credentials")
	}
	session := pending[0]
	if !session.SupportsDeviceAuthorization() {
		cancel()
		release()
		return nil, jsonRPCInvalidRequest("The gateway does not support device authorization")
	}
	loginID := uuid.NewString()
	prompts := make(chan GatewayOAuthPrompt, 1)
	go func() {
		defer release()
		loginErr := session.LoginWithDeviceCode(ctx, func(prompt auth.GatewayDeviceCodePrompt) {
			select {
			case prompts <- GatewayOAuthPrompt{LoginID: loginID, VerificationURL: prompt.VerificationURL, UserCode: prompt.UserCode}:
			default:
			}
		})
		if loginErr == nil {
			_, finishErr := gatewayOAuthFinishLogin(sessions)
			if finishErr != nil {
				loginErr = finishErr
			}
		}
		status := GatewayOAuthStatusSucceeded
		var message *string
		if loginErr != nil {
			status = GatewayOAuthStatusFailed
			text := loginErr.Error()
			message = &text
		}
		r.notifyToConnection(connectionID, NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
			LoginID:    &loginID,
			ProviderID: providerID,
			Status:     status,
			Error:      message,
		})
		for _, id := range credentialProviders {
			if id == providerID {
				continue
			}
			r.notify(NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
				ProviderID: id,
				Status:     status,
				Error:      message,
			})
		}
	}()
	select {
	case prompt := <-prompts:
		return &GatewayOAuthLoginResponse{Prompt: &prompt}, nil
	case <-ctx.Done():
		return nil, jsonRPCInvalidRequest("Gateway sign-in cancelled")
	}
}

func (r *RuntimeRouter) handleGatewayOAuthCancel(request *Request) (*GatewayOAuthCancelResponse, error) {
	connectionID := ""
	if request != nil {
		connectionID = strings.TrimSpace(request.ConnectionID)
	}
	r.gatewayLoginMu.Lock()
	active := r.gatewayLogin
	if active == nil {
		r.gatewayLoginMu.Unlock()
		return &GatewayOAuthCancelResponse{}, nil
	}
	if active.connectionID != connectionID {
		r.gatewayLoginMu.Unlock()
		return nil, jsonRPCInvalidRequest("Gateway sign-in belongs to another connection")
	}
	active.cancel()
	done := active.done
	r.gatewayLoginMu.Unlock()
	<-done
	return &GatewayOAuthCancelResponse{}, nil
}

type gatewayOAuthStatusSubscriptionState struct {
	mu      sync.Mutex
	stop    chan struct{}
	cancel  []func()
	stopped bool
}

// ensureGatewayOAuthStatusWatcher starts one status subscription per router
// (scoped by CODEX_HOME), mirroring Rust gateway_oauth_notifications::spawn.
// The home-scoped subscription also observes managers created after config
// reloads, and avoids duplicate notifications when several providers share a
// credential.
func (r *RuntimeRouter) ensureGatewayOAuthStatusWatcher() {
	if r == nil {
		return
	}
	r.gatewayOAuthStatusMu.Lock()
	if r.gatewayOAuthStatus != nil {
		r.gatewayOAuthStatusMu.Unlock()
		return
	}
	state := &gatewayOAuthStatusSubscriptionState{stop: make(chan struct{})}
	r.gatewayOAuthStatus = state
	r.gatewayOAuthStatusMu.Unlock()
	home := r.codexHomeForRollout()
	if strings.TrimSpace(home) == "" {
		home = auth.DefaultCodexHome()
	}
	channel, unsubscribe := auth.SubscribeGatewayAuthStatus(home)
	state.mu.Lock()
	if state.stopped {
		state.mu.Unlock()
		unsubscribe()
		return
	}
	state.cancel = append(state.cancel, unsubscribe)
	stop := state.stop
	state.mu.Unlock()
	go func() {
		defer unsubscribe()
		for {
			select {
			case change, ok := <-channel:
				if !ok {
					return
				}
				r.handleGatewayOAuthStatusChange(change)
			case <-stop:
				return
			}
		}
	}()
}

func (r *RuntimeRouter) stopGatewayOAuthStatusWatcher() {
	if r == nil {
		return
	}
	r.gatewayOAuthStatusMu.Lock()
	state := r.gatewayOAuthStatus
	r.gatewayOAuthStatus = nil
	r.gatewayOAuthStatusMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	if state.stopped {
		state.mu.Unlock()
		return
	}
	state.stopped = true
	close(state.stop)
	cancel := state.cancel
	state.cancel = nil
	state.mu.Unlock()
	for _, fn := range cancel {
		fn()
	}
}

func (r *RuntimeRouter) handleGatewayOAuthStatusChange(change auth.GatewayAuthStatusChange) {
	if r == nil {
		return
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{})
	if err != nil || cfg == nil {
		return
	}
	providers, err := model.ProvidersFromConfigForCWD(configValues(cfg), stringConfigValue(cfg, "openai_base_url"), "")
	if err != nil {
		return
	}
	ids := make([]string, 0, len(providers))
	for id := range providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		info := providers[id]
		if info.GatewayOAuth == nil {
			continue
		}
		provider := model.CreateRuntimeProviderWithResidency(id, info, nil, managedResidencyForConfig(cfg))
		configured, ok := provider.(*model.ConfiguredProvider)
		if !ok {
			continue
		}
		configured = configured.WithCodexHome(r.codexHomeForRollout())
		sessions := configured.GatewayOAuthSessions()
		if len(sessions) == 0 {
			continue
		}
		shares := false
		for _, session := range sessions {
			if session.SharesCredentialsWith(change.Config) {
				shares = true
				break
			}
		}
		if !shares {
			continue
		}
		statuses := make([]auth.GatewayAuthStatus, 0, len(sessions))
		for _, session := range sessions {
			if session.SharesCredentialsWith(change.Config) {
				statuses = append(statuses, change.Status)
			} else {
				statuses = append(statuses, session.SnapshotStatus())
			}
		}
		aggregate, ok := model.GatewayAuthStatusAggregate(statuses)
		if !ok {
			continue
		}
		wire := gatewayOAuthWireStatus(aggregate)
		var message *string
		if strings.TrimSpace(aggregate.Message) != "" {
			text := aggregate.Message
			message = &text
		}
		r.notify(NotificationGatewayOAuthChanged, &GatewayOAuthChangedNotification{
			ProviderID: id,
			Status:     wire,
			Error:      message,
		})
	}
}

// cancelGatewayLoginForConnection cancels the in-flight sign-in owned by a
// closed connection (Rust gateway_connection_closed).
// cancelGatewayLogin cancels any active gateway sign-in and waits until its
// slot is released, matching Rust AccountRequestProcessor::cancel_gateway_login.
func (r *RuntimeRouter) cancelGatewayLogin() {
	if r == nil {
		return
	}
	r.gatewayLoginMu.Lock()
	active := r.gatewayLogin
	if active == nil {
		r.gatewayLoginMu.Unlock()
		return
	}
	active.cancel()
	done := active.done
	r.gatewayLoginMu.Unlock()
	<-done
}

func (r *RuntimeRouter) cancelGatewayLoginForConnection(connectionID string) {
	if r == nil {
		return
	}
	connectionID = strings.TrimSpace(connectionID)
	r.gatewayLoginMu.Lock()
	active := r.gatewayLogin
	r.gatewayLoginMu.Unlock()
	if active != nil && active.connectionID == connectionID {
		active.cancel()
	}
}
