package model

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"codex_go/auth"
)

const (
	DefaultApprovalReviewPreferredModel      = "codex-auto-review"
	APIKeyApprovalReviewPreferredModel       = "gpt-5.6-luna"
	DefaultMemoryExtractionPreferredModel    = "gpt-6-luna"
	DefaultMemoryConsolidationPreferredModel = "gpt-6.1-terra"
)

type ProviderCapabilities struct {
	ImageGeneration bool
	WebSearch       bool
	// ExternalWebAccess reports whether hosted web search may access the live
	// web (Rust ProviderCapabilities::external_web_access, #50459).
	ExternalWebAccess bool
	// RemoteCompaction is the provider's remote context-compaction protocol.
	RemoteCompaction RemoteCompactionSupport
	// CustomToolGrammar reports whether the provider accepts Responses custom
	// tools whose format is a constrained grammar. OpenAI hosts that encoding;
	// other Responses-compatible servers may only accept free-form text
	// custom tools and reject the grammar form outright.
	CustomToolGrammar bool
}

func DefaultProviderCapabilities() ProviderCapabilities {
	return ProviderCapabilities{
		ImageGeneration:   true,
		WebSearch:         true,
		ExternalWebAccess: true,
		RemoteCompaction:  RemoteCompactionUnsupported,
		CustomToolGrammar: true,
	}
}

// authUsesAPIKey reports whether the resolved auth is an OpenAI API key, which
// can opt into model discovery (Rust #44392).
func authUsesAPIKey(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	return snapshot.Mode() == "api-key"
}

// AuthUsesAPIKey reports whether a resolved auth authenticates with an OpenAI
// API key (Rust CodexAuth::is_api_key_auth), so callers outside this package can
// classify the credential for the remote-model fetch metric (#46570).
func AuthUsesAPIKey(snapshot *auth.AuthDotJSON) bool {
	return authUsesAPIKey(snapshot)
}

type ProviderAccount struct {
	Type             string
	Email            string
	PlanType         string
	CredentialSource string
}

type ProviderAccountState struct {
	Account            *ProviderAccount
	RequiresOpenAIAuth bool
}

type RuntimeProvider interface {
	Info() ProviderInfo
	Capabilities() ProviderCapabilities
	ApprovalReviewPreferredModel() string
	MemoryExtractionPreferredModel() string
	MemoryConsolidationPreferredModel() string
	SupportsAttestation() bool
	AccountState() (ProviderAccountState, error)
	APIProvider() (APIProvider, error)
	// APIProviderAndAuth resolves routing and authentication from the same
	// credential snapshot so credential-dependent defaults cannot disagree with
	// the credentials that authenticate the request (Rust #57178).
	APIProviderAndAuth() (APIProvider, AuthHeaders, error)
	RuntimeBaseURL() (string, error)
	APIAuth() (AuthHeaders, error)
	// GatewayAuthManager returns the provider's gateway credential manager, or
	// nil when the provider has no gateway OAuth configuration. Hosts use it to
	// run an explicit login; configured setup failures stay errors (Rust #46490).
	GatewayAuthManager() (*auth.GatewayAuthManager, error)
	ModelsManager(configCatalog *ModelsResponse) ModelsManager
}

func CreateRuntimeProvider(info ProviderInfo, snapshot *auth.AuthDotJSON) RuntimeProvider {
	return CreateRuntimeProviderForID("", info, snapshot)
}

func CreateRuntimeProviderForID(providerID string, info ProviderInfo, snapshot *auth.AuthDotJSON) RuntimeProvider {
	if (&info).IsAmazonBedrock() {
		return &AmazonBedrockProvider{info: info, auth: snapshot}
	}
	if (&info).IsGCP() {
		return &GCPProvider{info: info, auth: snapshot}
	}
	configured := &ConfiguredProvider{providerID: providerID, info: info, auth: snapshot}
	if info.GatewayOAuth != nil {
		// Rust constructs the gateway credential manager eagerly and reports
		// setup failures when auth is requested, because the factory is
		// infallible.
		configured.rebuildGatewayAuth(auth.DefaultCodexHome())
	}
	return configured
}

func (p *ConfiguredProvider) rebuildGatewayAuth(codexHome string) {
	if p == nil {
		return
	}
	p.codexHome = codexHome
	p.gatewayAuth = nil
	p.gatewayExport = nil
	p.gatewayAuthErr = nil
	if p.info.GatewayOAuth == nil {
		return
	}
	if err := p.info.Validate(); err != nil {
		p.gatewayAuthErr = err
		return
	}
	manager, err := NewGatewayAuthManagerForConfig(p.info.GatewayOAuth, codexHome)
	if err != nil {
		p.gatewayAuthErr = err
		return
	}
	p.gatewayAuth = manager
	if p.info.GatewayOAuth.UsesCredentialExport() {
		p.gatewayExport = manager.export
	}
}

// WithCodexHome rebuilds this provider's gateway sessions for a host-specific
// CODEX_HOME. The runtime constructor uses auth.DefaultCodexHome; the
// app-server passes its ConfigService home explicitly.
func (p *ConfiguredProvider) WithCodexHome(codexHome string) *ConfiguredProvider {
	if p == nil {
		return nil
	}
	clone := *p
	clone.rebuildGatewayAuth(codexHome)
	return &clone
}

// CreateRuntimeProviderWithResidency builds a provider with the managed
// residency requirement already resolved (Rust sets the process-wide
// `enforce_residency` from config; Go threads the resolved value through).
func CreateRuntimeProviderWithResidency(providerID string, info ProviderInfo, snapshot *auth.AuthDotJSON, residency string) RuntimeProvider {
	provider := CreateRuntimeProviderForID(providerID, info, snapshot)
	if configured, ok := provider.(*ConfiguredProvider); ok {
		configured.SetManagedResidency(residency)
	}
	return provider
}

type ConfiguredProvider struct {
	providerID string
	info       ProviderInfo
	auth       *auth.AuthDotJSON
	// codexHome is the credential-store home this provider's gateway sessions
	// were built with (Rust process-shared gateway_auth is scoped by home).
	codexHome string
	// residency is the managed `enforce_residency` requirement applied to this
	// provider's requests and catalog identity (Rust Config::enforce_residency).
	residency string
	// gatewayAuth is the shared multi-session gateway credential manager,
	// eagerly constructed when the provider configures `gateway_oauth` (Rust #46490/#70217/#70221).
	gatewayAuth *GatewayAuthManager
	// gatewayExport supplies gateway tokens from a configured command instead
	// of browser OAuth (Rust #59787).
	gatewayExport *gatewayCredentialExport
	// gatewayAuthErr reports why the gateway manager could not be built; it is
	// surfaced when authentication is requested.
	gatewayAuthErr error
}

// SetManagedResidency records the managed residency requirement for this
// provider (Rust's process-wide `enforce_residency`, applied per config here).
func (p *ConfiguredProvider) SetManagedResidency(residency string) {
	if p == nil {
		return
	}
	p.residency = strings.TrimSpace(residency)
}

func (p *ConfiguredProvider) Info() ProviderInfo {
	return p.info
}

func (p *ConfiguredProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		ImageGeneration:   true,
		WebSearch:         true,
		ExternalWebAccess: p.info.ExternalWebAccess(),
		RemoteCompaction:  p.info.RemoteCompactionSupport(),
		CustomToolGrammar: p.info.SupportsCustomToolGrammar(),
	}
}

func (p *ConfiguredProvider) ApprovalReviewPreferredModel() string {
	// Rust c4f42d161a (#37103): API-key authenticated Guardian reviews use
	// Luna, while ChatGPT-authenticated reviews keep codex-auto-review.
	if p.auth != nil && p.auth.Mode() == "api-key" {
		return APIKeyApprovalReviewPreferredModel
	}
	return DefaultApprovalReviewPreferredModel
}

func (p *ConfiguredProvider) MemoryExtractionPreferredModel() string {
	return DefaultMemoryExtractionPreferredModel
}

func (p *ConfiguredProvider) MemoryConsolidationPreferredModel() string {
	return DefaultMemoryConsolidationPreferredModel
}

func (p *ConfiguredProvider) SupportsAttestation() bool {
	return p.auth != nil && (p.auth.BackendMode() == "chatgpt" || p.auth.Mode() == "agent-identity")
}

func (p *ConfiguredProvider) AccountState() (ProviderAccountState, error) {
	state := ProviderAccountState{RequiresOpenAIAuth: p.info.RequiresOpenAIAuth}
	if !p.info.RequiresOpenAIAuth || p.auth == nil {
		return state, nil
	}
	switch p.auth.Mode() {
	case "api-key":
		state.Account = &ProviderAccount{Type: "api-key"}
	case "bedrock-api-key":
		return ProviderAccountState{}, fmt.Errorf(BedrockAPIKeyUnsupportedMessage)
	case "chatgpt", "chatgptAuthTokens":
		account := auth.AccountFromAuth(p.auth)
		email := stringFromAny(p.auth.Tokens, "email")
		plan := stringFromAny(p.auth.Tokens, "plan_type")
		if account != nil {
			if account.Email != nil {
				email = *account.Email
			}
			if account.PlanType != "" && account.PlanType != auth.PlanUnknown {
				plan = string(account.PlanType)
			}
		}
		if strings.TrimSpace(plan) == "" {
			plan = string(auth.PlanUnknown)
		}
		state.Account = &ProviderAccount{
			Type:     "chatgpt",
			Email:    email,
			PlanType: plan,
		}
	case "personal-access-token", "agent-identity":
		account := auth.AccountFromAuth(p.auth)
		if account != nil {
			state.Account = &ProviderAccount{
				Type:     "chatgpt",
				PlanType: string(account.PlanType),
			}
			if account.Email != nil {
				state.Account.Email = *account.Email
			}
		} else {
			state.Account = &ProviderAccount{Type: p.auth.Mode()}
		}
	}
	return state, nil
}

func (p *ConfiguredProvider) APIProvider() (APIProvider, error) {
	apiProvider, err := ResolveAPIProvider(p.info, p.auth)
	if err != nil {
		return APIProvider{}, err
	}
	apiProvider.ApplyManagedResidency(p.residency)
	return apiProvider, nil
}

func (p *ConfiguredProvider) APIProviderAndAuth() (APIProvider, AuthHeaders, error) {
	apiProvider, err := p.APIProvider()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	authHeaders, err := p.APIAuth()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	applyOpenAIRequestVersionHeader(&apiProvider)
	return apiProvider, authHeaders, nil
}

func (p *ConfiguredProvider) RuntimeBaseURL() (string, error) {
	apiProvider, err := p.APIProvider()
	if err != nil {
		return "", err
	}
	return apiProvider.BaseURL, nil
}

func (p *ConfiguredProvider) APIAuth() (AuthHeaders, error) {
	primary, err := ResolveProviderAuth(p.auth, p.info)
	if err != nil {
		return AuthHeaders{}, err
	}
	if p.info.GatewayOAuth == nil {
		return primary, nil
	}
	if err := p.info.Validate(); err != nil {
		return AuthHeaders{}, err
	}
	if p.gatewayAuthErr != nil {
		return AuthHeaders{}, p.gatewayAuthErr
	}
	// Model discovery uses this same composed auth, so gateway tokens refresh
	// once for inference and discovery alike.
	return composeGatewayAuthRuntime(context.Background(), p.info.GatewayOAuth, p.gatewayAuth, primary)
}

// gatewayAuthTokenFunc adapts a bare resolver into the gateway token provider
// interface so a catalog can reuse the non-interactive resolution.
type gatewayAuthTokenFunc func(ctx context.Context) (string, error)

func (f gatewayAuthTokenFunc) ResolveAccessToken(ctx context.Context) (string, error) {
	return f(ctx)
}

// ProviderUsageAuth resolves the credentials for a usage read. For named
// sign-ins only gateway_sso is used, with openai_delivery stripped. The read
// never opens a browser, and named gateway usage does not require the primary
// provider credential.
func (p *ConfiguredProvider) ProviderUsageAuth(ctx context.Context) (AuthHeaders, error) {
	if p == nil {
		return AuthHeaders{}, errors.New("runtime provider is nil")
	}
	info := p.info
	if info.GatewayOAuth != nil && info.GatewayOAuth.IsNamed() {
		if info.GatewayOAuth.GatewayOAuthGatewaySSO() == nil {
			return AuthHeaders{}, errors.New("usage_url requires a gateway_oauth.gateway_sso sign-in")
		}
		if err := info.Validate(); err != nil {
			return AuthHeaders{}, err
		}
		usageInfo := info.GatewayOAuth.ForUsage(&info)
		info = *usageInfo
		primary := AuthHeaders{Headers: http.Header{}}
		// Rust read_provider_usage keeps only the gateway_sso sign-in for named
		// configs. Build a dedicated manager from that reduced config so other
		// named sessions (for example backend) are never resolved or delivered.
		manager, err := NewGatewayAuthManagerForConfig(info.GatewayOAuth, p.codexHome)
		if err != nil {
			return AuthHeaders{}, err
		}
		if manager == nil {
			return AuthHeaders{}, errors.New("gateway_oauth requires auth runtime configuration")
		}
		resolved, err := manager.WithoutInteractiveLogin().ResolveHeaders(ctx)
		if err != nil {
			return AuthHeaders{}, err
		}
		return combineGatewayHeaders(info.GatewayOAuth, resolved, primary)
	}
	primary, err := ResolveProviderAuth(p.auth, info)
	if err != nil {
		return AuthHeaders{}, err
	}
	if info.GatewayOAuth == nil {
		return primary, nil
	}
	manager := p.gatewayAuth
	if manager == nil {
		return AuthHeaders{}, errors.New("gateway_oauth requires auth runtime configuration")
	}
	resolved, err := manager.WithoutInteractiveLogin().ResolveHeaders(ctx)
	if err != nil {
		return AuthHeaders{}, err
	}
	return combineGatewayHeaders(info.GatewayOAuth, resolved, primary)
}

// catalogAuth mirrors Rust's without_interactive_login gateway manager (Rust
// #60414): a model catalog refresh reuses an existing gateway session and never
// starts an interactive login.
func (p *ConfiguredProvider) catalogAuth() (AuthHeaders, error) {
	primary, err := ResolveProviderAuth(p.auth, p.info)
	if err != nil {
		return AuthHeaders{}, err
	}
	if p.info.GatewayOAuth == nil {
		return primary, nil
	}
	if err := p.info.Validate(); err != nil {
		return AuthHeaders{}, err
	}
	if p.gatewayAuthErr != nil {
		return AuthHeaders{}, p.gatewayAuthErr
	}
	manager := p.gatewayAuth
	if manager != nil {
		manager = manager.WithoutInteractiveLogin()
	}
	return composeGatewayAuthRuntime(context.Background(), p.info.GatewayOAuth, manager, primary)
}

// RecoverFromUnauthorized refreshes provider-owned credentials after a 401
// (Rust ModelProvider::recover_from_unauthorized, #59816). A gateway credential
// export drops its cached token so the retry reruns the command; a browser
// OAuth gateway owns no local retry and reports NotConfigured.
func (p *ConfiguredProvider) RecoverFromUnauthorized(_ context.Context) (bool, error) {
	if p == nil || p.gatewayExport == nil {
		return false, nil
	}
	p.gatewayExport.invalidate()
	return true, nil
}

// providerUnauthorizedRecoverer is the optional RuntimeProvider hook the
// responses runner uses for a 401 retry.
type providerUnauthorizedRecoverer interface {
	RecoverFromUnauthorized(ctx context.Context) (bool, error)
}

// runtimeProviderUnauthorizedRecovery adapts a provider that owns credential
// recovery into the runner's retry hook.
func runtimeProviderUnauthorizedRecovery(provider RuntimeProvider) ProviderUnauthorizedRecoveryFunc {
	recoverer, ok := provider.(providerUnauthorizedRecoverer)
	if !ok {
		return nil
	}
	return recoverer.RecoverFromUnauthorized
}

func (p *ConfiguredProvider) GatewayAuthManager() (*auth.GatewayAuthManager, error) {
	if p == nil || p.info.GatewayOAuth == nil {
		return nil, nil
	}
	if p.gatewayAuthErr != nil {
		return nil, p.gatewayAuthErr
	}
	sessions := p.GatewayOAuthSessions()
	if len(sessions) == 0 {
		return nil, nil
	}
	return sessions[0], nil
}

// GatewayOAuthSessions returns every interactive OAuth session for the
// provider's gateway in prompt order (Rust GatewayAuthManager::oauth_sessions).
func (p *ConfiguredProvider) GatewayOAuthSessions() []*auth.GatewayAuthManager {
	if p == nil || p.gatewayAuth == nil || p.gatewayAuthErr != nil {
		return nil
	}
	return p.gatewayAuth.OAuthSessions()
}

// GatewayAuthRuntime returns the full multi-session gateway manager.
func (p *ConfiguredProvider) GatewayAuthRuntime() *GatewayAuthManager {
	if p == nil || p.gatewayAuthErr != nil {
		return nil
	}
	return p.gatewayAuth
}

func (p *ConfiguredProvider) ModelsManager(configCatalog *ModelsResponse) ModelsManager {
	if configCatalog != nil {
		// Rust #57770: a configured catalog is explicit configuration, so its
		// entries may still name a reviewer for a custom gateway.
		return NewStaticModelsManagerWithOrigin(*configCatalog, ModelOriginExplicitConfig)
	}
	if IsOSSProviderID(p.providerID) {
		return NewStaticModelsManager(OSSModelCatalog(p.providerID))
	}
	apiProvider, err := p.APIProvider()
	if err != nil {
		return NewStaticModelsManager(BundledModelsResponse())
	}
	// Rust #60414: a gateway-owned catalog reuses the existing session instead
	// of starting an interactive login; every other provider keeps APIAuth.
	authHeaders, err := p.APIAuth()
	if err == nil && SupportsGatewayCatalog(p.info) {
		authHeaders, err = p.catalogAuth()
	}
	if err != nil {
		return NewStaticModelsManager(BundledModelsResponse())
	}
	supportsAPIKeyModels := p.info.SupportsAPIKeyModels()
	// Rust `uses_api_key_auth`: an explicit provider key also opts the session
	// into API-key discovery, even when the picker itself uses ChatGPT (#46561).
	// Rust #60414 keeps an unrelated saved API key from gating a gateway-owned
	// model catalog that shares the provider's origin.
	usesAPIKeyAuth := UsesAPIKeyAuth(p.info, authUsesAPIKey(p.auth))
	if supportsAPIKeyModels && usesAPIKeyAuth && strings.TrimSpace(p.info.ModelCatalogURL) == "" && strings.TrimSpace(p.info.BaseURL) == "" {
		// Codex model metadata is served by the Codex backend, not the public
		// /v1/models API (Rust #44392). Inference keeps its own base URL.
		discoveryURL, err := ModelDiscoveryBaseURL(p.info, p.auth)
		if err != nil {
			return NewStaticModelsManager(BundledModelsResponse())
		}
		apiProvider.BaseURL = discoveryURL
	}
	endpoint := NewHTTPModelsEndpoint(&apiProvider, &authHeaders, nil)
	endpoint.CatalogURL = strings.TrimSpace(p.info.ModelCatalogURL)
	// Named sign-ins, openai_delivery and credential export must reject
	// redirects even when a caller supplies its own client.
	endpoint.RejectRedirects = p.info.GatewayOAuth != nil && p.info.GatewayOAuth.RejectsRedirects()
	customBaseURL := strings.TrimSpace(p.info.BaseURL) != ""
	// Rust #46561: a custom inference base URL alone must not opt API-key
	// sessions into remote catalog discovery; an explicit model_catalog_url is
	// required.
	disableAPIKeyDiscovery := usesAPIKeyAuth && customBaseURL && strings.TrimSpace(p.info.ModelCatalogURL) == ""
	return NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint:                        endpoint,
		UseRemoteCatalogAsSourceOfTruth: authHasChatGPTAccount(p.auth),
		Identity:                        ModelsCatalogIdentity(&p.info, p.auth, &authHeaders, p.residency),
		SupportsAPIKeyModels:            supportsAPIKeyModels,
		APIKeyAuth:                      usesAPIKeyAuth,
		DisableAPIKeyDiscovery:          disableAPIKeyDiscovery,
		ExplicitProviderCatalog:         strings.TrimSpace(p.info.ModelCatalogURL) != "",
		HasAuth:                         p.auth != nil,
		CommandAuth:                     p.info.HasCommandAuth(),
		// Rust #68087: a trusted Codex endpoint keeps tool search when the
		// model catalog has no entry for the requested slug.
		ToolSearchFallback: p.info.SupportsToolSearchFallback(p.providerID, authSnapshotUsesCodexBackend(p.auth)),
	})
}

type AmazonBedrockProvider struct {
	info ProviderInfo
	auth *auth.AuthDotJSON
}

var amazonBedrockMantleSupportedRegions = map[string]struct{}{
	"us-east-2":      {},
	"us-east-1":      {},
	"us-west-2":      {},
	"ap-southeast-3": {},
	"ap-south-1":     {},
	"ap-northeast-1": {},
	"eu-central-1":   {},
	"eu-west-1":      {},
	"eu-west-2":      {},
	"eu-south-1":     {},
	"eu-north-1":     {},
	"sa-east-1":      {},
}

// The bedrockEndpoint selector (catalog.go) decides whether the Amazon Bedrock
// provider targets the Mantle front door or the regional Bedrock Runtime
// endpoint; the URL and SigV4 service below hang off it (#38470 d5e256ceb2).

// bedrockEndpointForProviderName maps an Amazon Bedrock provider name onto the
// endpoint it targets, mirroring Rust AmazonBedrockModelProvider::new's
// selection through ModelProviderInfo::is_amazon_bedrock_runtime (d5e256ceb2).
func bedrockEndpointForProviderName(name string) bedrockEndpoint {
	if info := (ProviderInfo{Name: name}); info.IsAmazonBedrockRuntime() {
		return bedrockEndpointRuntime
	}
	return bedrockEndpointMantle
}

// bedrockServiceNameForEndpoint mirrors Rust mantle::aws_auth_config /
// runtime::aws_auth_config service selection (d5e256ceb2).
func bedrockServiceNameForEndpoint(endpoint bedrockEndpoint) string {
	if endpoint == bedrockEndpointRuntime {
		return AmazonBedrockRuntimeServiceName
	}
	return AmazonBedrockMantleServiceName
}

// endpoint mirrors Rust AmazonBedrockModelProvider::new's endpoint selection
// (d5e256ceb2): the provider is the Runtime variant exactly when its info is
// the `amazon-bedrock-runtime` provider, otherwise it is Mantle.
func (p *AmazonBedrockProvider) endpoint() bedrockEndpoint {
	return bedrockEndpointForProviderName(p.info.Name)
}

// bedrockBaseURLForRegion mirrors Rust runtime::base_url / mantle::base_url
// (d5e256ceb2): the Runtime endpoint is
// `https://bedrock-runtime.{region}.amazonaws.com/openai/v1` and, unlike the
// Mantle front door, has no supported-region allowlist; Mantle keeps
// `https://bedrock-mantle.{region}.api.aws/openai/v1` plus its region check.
func (p *AmazonBedrockProvider) bedrockBaseURLForRegion(region string) (string, error) {
	if p.endpoint() == bedrockEndpointRuntime {
		return amazonBedrockRuntimeBaseURL(region), nil
	}
	return amazonBedrockMantleBaseURL(region)
}

func (p *AmazonBedrockProvider) Info() ProviderInfo {
	return p.info
}

func (p *AmazonBedrockProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		ImageGeneration: false,
		// Rust AmazonBedrockModelProvider::capabilities: web search is available
		// on the Mantle endpoint and unsupported on the Bedrock Runtime endpoint;
		// live web access is disallowed and remote compaction v2 is supported.
		WebSearch:         p.info.Name == AmazonBedrockProviderName,
		ExternalWebAccess: false,
		RemoteCompaction:  RemoteCompactionV2,
		CustomToolGrammar: false,
	}
}

// The three preferred-model accessors mirror Rust
// AmazonBedrockModelProvider::{approval_review_preferred_model,
// memory_extraction_preferred_model, memory_consolidation_preferred_model}
// (codex-rs/model-provider/src/amazon_bedrock/mod.rs, #38470): the Mantle
// endpoint prefers the GPT-5.6 Luna/Terra slugs while the Bedrock Runtime
// endpoint prefers their `global.` cross-region variants.
func (p *AmazonBedrockProvider) ApprovalReviewPreferredModel() string {
	if p.info.IsAmazonBedrockRuntime() {
		return AmazonBedrockRuntimeGlobalGPT56LunaModelID
	}
	return AmazonBedrockGPT56LunaModelID
}

func (p *AmazonBedrockProvider) MemoryExtractionPreferredModel() string {
	if p.info.IsAmazonBedrockRuntime() {
		return AmazonBedrockRuntimeGlobalGPT56LunaModelID
	}
	return AmazonBedrockGPT56LunaModelID
}

func (p *AmazonBedrockProvider) MemoryConsolidationPreferredModel() string {
	if p.info.IsAmazonBedrockRuntime() {
		return AmazonBedrockRuntimeGlobalGPT56TerraModelID
	}
	return AmazonBedrockGPT56TerraModelID
}

func (p *AmazonBedrockProvider) SupportsAttestation() bool {
	return false
}

// GatewayAuthManager: gateway OAuth cannot be combined with AWS authentication,
// so the Bedrock provider never exposes one.
func (p *AmazonBedrockProvider) GatewayAuthManager() (*auth.GatewayAuthManager, error) {
	return nil, nil
}

func (p *AmazonBedrockProvider) AccountState() (ProviderAccountState, error) {
	source := "aws-managed"
	if p.auth != nil && (p.auth.Mode() == "bedrock-api-key" || p.auth.Mode() == "bedrock-access-keys") {
		source = "codex-managed"
	}
	return ProviderAccountState{
		Account:            &ProviderAccount{Type: "amazon-bedrock", CredentialSource: source},
		RequiresOpenAIAuth: false,
	}, nil
}

func (p *AmazonBedrockProvider) APIProvider() (APIProvider, error) {
	info := p.info
	if info.BaseURL == "" {
		baseURL, err := p.RuntimeBaseURL()
		if err != nil {
			return APIProvider{}, err
		}
		info.BaseURL = baseURL
	}
	return info.ToAPIProvider("")
}

func (p *AmazonBedrockProvider) APIProviderAndAuth() (APIProvider, AuthHeaders, error) {
	apiProvider, err := p.APIProvider()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	authHeaders, err := p.APIAuth()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	return apiProvider, authHeaders, nil
}

func (p *AmazonBedrockProvider) RuntimeBaseURL() (string, error) {
	region, err := p.resolveRegion()
	if err != nil {
		return "", err
	}
	return p.bedrockBaseURLForRegion(region)
}

func (p *AmazonBedrockProvider) RuntimeBaseURLNoError() string {
	region, err := p.resolveRegion()
	if err != nil || strings.TrimSpace(region) == "" {
		region = "us-east-1"
	}
	baseURL, err := p.bedrockBaseURLForRegion(region)
	if err != nil {
		baseURL, _ = p.bedrockBaseURLForRegion("us-east-1")
	}
	return baseURL
}

func (p *AmazonBedrockProvider) APIAuth() (AuthHeaders, error) {
	headers := p.info.BuildHeaderMap()
	if p.info.Auth != nil {
		resolved, err := ResolveProviderCommandAuth(context.Background(), p.info.Auth)
		if err != nil {
			return AuthHeaders{}, err
		}
		for name, values := range resolved.Headers {
			for _, value := range values {
				headers.Add(name, value)
			}
		}
		return AuthHeaders{Headers: headers}, nil
	}
	if p.auth != nil && p.auth.Mode() == "bedrock-api-key" {
		if token := bedrockAPIKeyValue(p.auth.BedrockAPIKey); token != "" {
			headers.Set("Authorization", "Bearer "+token)
		}
		return AuthHeaders{Headers: headers}, nil
	}
	if p.auth != nil && p.auth.Mode() == "bedrock-access-keys" {
		keys := bedrockAccessKeysValue(p.auth.BedrockAccessKeys)
		if keys == nil {
			return AuthHeaders{}, errors.New("Amazon Bedrock access-key auth is incomplete")
		}
		awsConfig := p.awsAuthConfig()
		if strings.TrimSpace(awsConfig.Region) == "" {
			awsConfig.Region = strings.TrimSpace(keys.Region)
		}
		awsContext, err := auth.LoadAWSAuthContextWithProvider(awsConfig, staticAWSAccessKeysProvider{keys: auth.AWSAccessKeys{
			AccessKeyID:     keys.AccessKeyID,
			SecretAccessKey: keys.SecretAccessKey,
			SessionToken:    keys.SessionToken,
		}})
		if err != nil {
			return AuthHeaders{}, fmt.Errorf("failed to resolve Amazon Bedrock access-key auth: %w", err)
		}
		return AuthHeaders{
			Headers: headers,
			SignRequest: func(_ context.Context, request *http.Request, body []byte) (*SignedRequest, error) {
				return signBedrockRequest(awsContext, request, body, p.endpoint())
			},
		}, nil
	}
	if token := strings.TrimSpace(os.Getenv(AmazonBedrockBearerTokenEnv)); token != "" {
		headers.Set("Authorization", "Bearer "+token)
		region, err := p.resolveRegion()
		if err != nil {
			return AuthHeaders{}, fmt.Errorf("Amazon Bedrock bearer token auth requires model_providers.amazon-bedrock.aws.region, AWS_REGION, or AWS_DEFAULT_REGION")
		}
		if _, err := p.bedrockBaseURLForRegion(region); err != nil {
			return AuthHeaders{}, err
		}
		return AuthHeaders{Headers: headers}, nil
	}
	awsConfig := p.awsAuthConfig()
	var awsContext *auth.AWSAuthContext
	var err error
	if config, ok := p.credentialExportConfig(); ok {
		awsContext, err = auth.LoadAWSAuthContextWithProviderAndOptions(awsConfig, credentialExportProviderForConfig(config), awsAuthLoadOptions())
	} else {
		awsContext, err = auth.LoadAWSAuthContextWithOptions(awsConfig, awsAuthLoadOptions())
	}
	if err != nil {
		return AuthHeaders{}, fmt.Errorf("failed to resolve Amazon Bedrock auth: %w", err)
	}
	return AuthHeaders{
		Headers: headers,
		SignRequest: func(_ context.Context, request *http.Request, body []byte) (*SignedRequest, error) {
			return signBedrockRequest(awsContext, request, body, p.endpoint())
		},
	}, nil
}

type staticAWSAccessKeysProvider struct {
	keys auth.AWSAccessKeys
}

func (p staticAWSAccessKeysProvider) Credentials(context.Context) (auth.AWSAccessKeys, error) {
	return p.keys, nil
}

func bedrockAccessKeysValue(value any) *auth.BedrockAccessKeysAuth {
	if value == nil {
		return nil
	}
	if keys, ok := value.(*auth.BedrockAccessKeysAuth); ok {
		return keys
	}
	if keys, ok := value.(auth.BedrockAccessKeysAuth); ok {
		return &keys
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var keys auth.BedrockAccessKeysAuth
	if err := json.Unmarshal(encoded, &keys); err != nil {
		return nil
	}
	if strings.TrimSpace(keys.AccessKeyID) == "" || strings.TrimSpace(keys.SecretAccessKey) == "" {
		return nil
	}
	return &keys
}

func (p *AmazonBedrockProvider) ModelsManager(configCatalog *ModelsResponse) ModelsManager {
	if configCatalog != nil {
		catalog := WithDefaultOnlyServiceTier(*configCatalog)
		// Rust #57770: config_model_catalog is ExplicitConfig, the provider's own
		// Bedrock catalogs are Provider.
		return NewStaticModelsManagerWithOrigin(catalog, ModelOriginExplicitConfig)
	}
	// Rust AmazonBedrockModelProvider::default_model_catalog (#38470): the
	// Bedrock Runtime endpoint serves its own cross-region catalog, not the
	// Mantle slugs.
	if p.info.IsAmazonBedrockRuntime() {
		return NewStaticModelsManagerWithOrigin(AmazonBedrockRuntimeModelCatalog(), ModelOriginProvider)
	}
	// Rust #47657: only a GovCloud Mantle front door is restricted to the
	// GPT-5.6 Terra/Luna catalog; every other Mantle endpoint keeps the full
	// shared catalog.
	if isAmazonBedrockGovCloudMantleEndpoint(p.info.BaseURL) {
		return NewStaticModelsManagerWithOrigin(AmazonBedrockGovCloudModelCatalog(), ModelOriginProvider)
	}
	return NewStaticModelsManagerWithOrigin(AmazonBedrockModelCatalog(), ModelOriginProvider)
}

// isAmazonBedrockGovCloudMantleEndpoint mirrors the GovCloud host test inside
// Rust's AmazonBedrockModelProvider::default_model_catalog
// (codex-rs/model-provider/src/amazon_bedrock/mod.rs, #47657): the restricted
// catalog applies only when the provider's base URL parses and its host starts
// with `bedrock-mantle.us-gov-` and ends with `.api.aws`. The host is compared
// lowercased, matching `url::Url::host_str`.
func isAmazonBedrockGovCloudMantleEndpoint(baseURL string) bool {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return false
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return strings.HasPrefix(host, "bedrock-mantle.us-gov-") && strings.HasSuffix(host, ".api.aws")
}

func stringFromAny(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return value
}

func bedrockAPIKeyValue(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case map[string]string:
		return strings.TrimSpace(typed["api_key"])
	case map[string]any:
		if token, ok := typed["api_key"].(string); ok {
			return strings.TrimSpace(token)
		}
	}
	return ""
}

func bedrockAPIKeyRegion(value any) string {
	switch typed := value.(type) {
	case map[string]string:
		return strings.TrimSpace(typed["region"])
	case map[string]any:
		if region, ok := typed["region"].(string); ok {
			return strings.TrimSpace(region)
		}
	}
	return ""
}

func (p *AmazonBedrockProvider) resolveRegion() (string, error) {
	if p.auth != nil && p.auth.Mode() == "bedrock-api-key" {
		if region := bedrockAPIKeyRegion(p.auth.BedrockAPIKey); region != "" {
			return region, nil
		}
	}
	region, err := auth.ResolveAWSRegionWithOptions(p.awsAuthConfig(), awsAuthLoadOptions())
	if err != nil {
		return "", err
	}
	return region, nil
}

// awsAuthConfig mirrors Rust mantle::aws_auth_config / runtime::aws_auth_config
// (d5e256ceb2): the SigV4 service is endpoint-specific, `bedrock-mantle` for the
// Mantle front door and `bedrock` for the regional Bedrock Runtime endpoint.
func (p *AmazonBedrockProvider) awsAuthConfig() *auth.AWSAuthConfig {
	config := &auth.AWSAuthConfig{Service: bedrockServiceNameForEndpoint(p.endpoint())}
	if p != nil && p.info.AWS != nil {
		config.Profile = strings.TrimSpace(p.info.AWS.Profile)
		config.Region = strings.TrimSpace(p.info.AWS.Region)
	}
	return config
}

// credentialExportConfig returns the configured Bedrock credential-export
// command, if any (Rust #44028).
func (p *AmazonBedrockProvider) credentialExportConfig() (ProviderCredentialExportInfo, bool) {
	return bedrockCredentialExportConfig(p.info.AWS)
}

func bedrockCredentialExportConfig(info *ProviderAWSAuthInfo) (ProviderCredentialExportInfo, bool) {
	if info == nil || info.CredentialExport == nil {
		return ProviderCredentialExportInfo{}, false
	}
	return *info.CredentialExport, true
}

func amazonBedrockMantleBaseURL(region string) (string, error) {
	region = strings.TrimSpace(region)
	if _, ok := amazonBedrockMantleSupportedRegions[region]; !ok {
		return "", fmt.Errorf("Amazon Bedrock Mantle does not support region `%s`", region)
	}
	return fmt.Sprintf("https://bedrock-mantle.%s.api.aws/openai/v1", region), nil
}

// amazonBedrockRuntimeBaseURL mirrors Rust runtime::base_url (d5e256ceb2):
// the regional `bedrock-runtime` OpenAI-compatible endpoint. Unlike the Mantle
// front door this endpoint has no supported-region allowlist upstream, so no
// region check is applied here.
func amazonBedrockRuntimeBaseURL(region string) string {
	return fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com/openai/v1", strings.TrimSpace(region))
}

// signBedrockRequest signs an Amazon Bedrock OpenAI-compatible request with
// SigV4. Rust BedrockSigV4AuthProvider::apply_auth (d5e256ceb2) only strips the
// snake_case compatibility headers for the Mantle endpoint, because the Mantle
// front door does not preserve them before SigV4 verification; the Bedrock
// Runtime endpoint keeps them.
func signBedrockRequest(context *auth.AWSAuthContext, request *http.Request, body []byte, endpoint bedrockEndpoint) (*SignedRequest, error) {
	if request == nil {
		return &SignedRequest{Body: body}, nil
	}
	if endpoint == bedrockEndpointMantle {
		removeHeadersNotPreservedByBedrockMantle(request.Header)
	}
	removeCompressionHeadersForPreparedBedrockBody(request.Header)
	payloadHash := sha256.Sum256(body)
	request.Header.Set("X-Amz-Content-Sha256", fmt.Sprintf("%x", payloadHash[:]))
	signed, err := context.Sign(&auth.AWSAuthRequestToSign{
		Method:  request.Method,
		URL:     request.URL.String(),
		Headers: request.Header,
		Body:    body,
	})
	if err != nil {
		return nil, err
	}
	request.Header = signed.Headers
	if signed.URL != "" {
		if parsed, err := url.Parse(signed.URL); err == nil {
			request.URL = parsed
		}
	}
	if request.URL != nil {
		request.Host = request.URL.Host
	}
	return &SignedRequest{Body: body}, nil
}

func removeHeadersNotPreservedByBedrockMantle(headers http.Header) {
	for key := range headers {
		if strings.Contains(key, "_") {
			headers.Del(key)
		}
	}
}

func removeCompressionHeadersForPreparedBedrockBody(headers http.Header) {
	if headers == nil {
		return
	}
	headers.Del("Content-Encoding")
	headers.Del("Content-Length")
}

func authHasChatGPTAccount(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens", "personal-access-token", "agent-identity":
		return true
	default:
		return false
	}
}

// GCPProvider is the runtime provider for Google Cloud Vertex AI's
// OpenAI-compatible endpoint (Rust model-provider gcp::GcpModelProvider).
type GCPProvider struct {
	info ProviderInfo
	auth *auth.AuthDotJSON
}

func (p *GCPProvider) Info() ProviderInfo { return p.info }

func (p *GCPProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		ImageGeneration:   false,
		WebSearch:         false,
		ExternalWebAccess: false,
		RemoteCompaction:  RemoteCompactionV2,
		CustomToolGrammar: false,
	}
}

func (p *GCPProvider) ApprovalReviewPreferredModel() string { return "gpt-6-luna" }

func (p *GCPProvider) MemoryExtractionPreferredModel() string { return "gpt-6-luna" }

func (p *GCPProvider) MemoryConsolidationPreferredModel() string { return "gpt-6.1-terra" }

func (p *GCPProvider) SupportsAttestation() bool { return false }

func (p *GCPProvider) AccountState() (ProviderAccountState, error) {
	return ProviderAccountState{
		Account:            &ProviderAccount{Type: "gcp"},
		RequiresOpenAIAuth: false,
	}, nil
}

func (p *GCPProvider) RuntimeBaseURL() (string, error) {
	if baseURL := strings.TrimSpace(p.info.BaseURL); baseURL != "" {
		return baseURL, nil
	}
	return GCPRuntimeBaseURL(&p.info, os.Getenv(GCPProjectEnvVar), os.Getenv(GCPLocationEnvVar))
}

func (p *GCPProvider) APIProvider() (APIProvider, error) {
	baseURL, err := p.RuntimeBaseURL()
	if err != nil {
		return APIProvider{}, err
	}
	info := p.info
	info.BaseURL = baseURL
	return info.ToAPIProvider("")
}

func (p *GCPProvider) APIProviderAndAuth() (APIProvider, AuthHeaders, error) {
	apiProvider, err := p.APIProvider()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	authHeaders, err := p.APIAuth()
	if err != nil {
		return APIProvider{}, AuthHeaders{}, err
	}
	return apiProvider, authHeaders, nil
}

func (p *GCPProvider) APIAuth() (AuthHeaders, error) {
	headers, err := ResolveProviderAuth(p.auth, p.info)
	if err != nil || len(headers.Headers) == 0 {
		return AuthHeaders{}, errors.New("Google Cloud credentials are unavailable or expired. Run `gcloud auth application-default login` to reauthenticate")
	}
	return headers, nil
}

func (p *GCPProvider) GatewayAuthManager() (*auth.GatewayAuthManager, error) {
	return nil, nil
}

func (p *GCPProvider) ModelsManager(configCatalog *ModelsResponse) ModelsManager {
	// Rust GcpModelProvider::models_manager (#57770): a configured catalog is
	// ExplicitConfig, the provider's own Vertex catalog is Provider.
	origin := ModelOriginProvider
	var catalog ModelsResponse
	if configCatalog != nil {
		// Rust #68303: a configured catalog is authoritative, so the Vertex
		// allowlist only trims the bundled one and a custom slug stays the
		// default instead of silently disappearing after switching to GCP.
		catalog = cloneModelsResponse(*configCatalog)
		origin = ModelOriginExplicitConfig
	} else {
		bundled := BundledModelsResponse()
		allowed := map[string]struct{}{
			"gpt-6-astra": {}, "gpt-6-luna": {}, "gpt-6.1-sol": {}, "gpt-6.1-terra": {},
			"gpt-6.2-sol": {}, "gpt-6.2-astra": {}, "gpt-6.3-astra": {},
		}
		catalog = ModelsResponse{Models: make([]ModelInfo, 0, len(bundled.Models))}
		for _, item := range bundled.Models {
			if _, ok := allowed[item.Slug]; !ok {
				continue
			}
			catalog.Models = append(catalog.Models, item)
		}
	}
	for i := range catalog.Models {
		model := &catalog.Models[i]
		// Rust #67276: Vertex has no `disabled` reasoning effort, so Persistent
		// is not offered, and GPT-6.3 Astra launches with text and image only.
		removePersistentReasoningEffort(model)
		// Vertex does not support Fast, advertised as `fast` or `priority`.
		model.AdditionalSpeedTiers = removeFastServiceTiers(model.AdditionalSpeedTiers)
		model.ServiceTiers = removeFastServiceTiers(model.ServiceTiers)
		if len(model.ServiceTierDefinitions) > 0 {
			definitions := make([]ModelServiceTier, 0, len(model.ServiceTierDefinitions))
			for _, definition := range model.ServiceTierDefinitions {
				if isFastServiceTierValue(definition.ID) {
					continue
				}
				definitions = append(definitions, definition)
			}
			model.ServiceTierDefinitions = definitions
		}
		if isFastServiceTierValue(model.DefaultServiceTier) {
			model.DefaultServiceTier = ""
		}
		if model.Slug == "gpt-6.3-astra" {
			model.InputModalities = removeStringValue(model.InputModalities, "audio")
		}
		// Vertex disables the standalone apply_patch tool (Rust #66292);
		// Responses Lite and the catalog's tool mode are honored as configured,
		// so Code Mode models expose tools through functions.exec.
		model.ApplyPatchToolType = ""
	}
	return NewStaticModelsManagerWithOrigin(catalog, origin)
}

// isFastServiceTierValue reports whether a tier names Fast, which Rust accepts
// as either `fast` or `priority`.
func isFastServiceTierValue(tier string) bool {
	return normalizeServiceTierRequestValue(tier) == "priority"
}

func removeFastServiceTiers(tiers []string) []string {
	if len(tiers) == 0 {
		return tiers
	}
	kept := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		if isFastServiceTierValue(tier) {
			continue
		}
		kept = append(kept, tier)
	}
	return kept
}
