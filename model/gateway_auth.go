package model

// Composes primary provider credentials with independently managed gateway OAuth
// credentials.
//
// Rust parity: model-provider/src/combined_auth.rs,
// model-provider/src/gateway_auth.rs and
// model-provider/src/shared_state.rs::gateway_auth (#46490, #70217, #70221,
// #70412).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"weak"

	"golang.org/x/net/http/httpguts"

	"codex_go/auth"
)

// gatewayAuthTokenProvider resolves the gateway access token for a provider.
type gatewayAuthTokenProvider interface {
	ResolveAccessToken(ctx context.Context) (string, error)
}

type gatewayTokenResolver func(ctx context.Context) (string, error)

func (f gatewayTokenResolver) ResolveAccessToken(ctx context.Context) (string, error) {
	return f(ctx)
}

// gatewayAuthConfigFromInfo maps one OAuth settings entry onto the auth runtime
// configuration.
func cloneGatewayStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func gatewayAuthConfigFromSettings(settings *GatewayOAuthSettings) auth.GatewayAuthConfig {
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

// gatewayAuthConfigFromInfo maps a single OAuth config onto the OAuth runtime
// configuration.
func gatewayAuthConfigFromInfo(config *GatewayOAuthConfig) auth.GatewayAuthConfig {
	if config == nil {
		return auth.GatewayAuthConfig{}
	}
	if config.IsNamed() {
		if settings := config.GatewayOAuthGatewaySSO(); settings != nil {
			return gatewayAuthConfigFromSettings(settings)
		}
		return auth.GatewayAuthConfig{}
	}
	if settings := config.GatewayOAuthGatewaySSO(); settings != nil {
		return gatewayAuthConfigFromSettings(settings)
	}
	resource := ""
	if config.Resource != nil {
		resource = strings.TrimSpace(*config.Resource)
	}
	return auth.GatewayAuthConfig{
		AuthorizationURL:       strings.TrimSpace(config.AuthorizationURL),
		DeviceAuthorizationURL: strings.TrimSpace(config.DeviceAuthorizationURL),
		TokenURL:               strings.TrimSpace(config.TokenURL),
		ClientID:               strings.TrimSpace(config.ClientID),
		Resource:               resource,
		Scopes:                 append([]string(nil), config.Scopes...),
		RedirectPort:           config.RedirectPort,
		CredentialsStore:       strings.TrimSpace(config.CredentialsStore),
	}
}

type gatewayManagerEntry struct {
	config    auth.GatewayAuthConfig
	codexHome string
	manager   weak.Pointer[auth.GatewayAuthManager]
}

var (
	gatewayManagersMu sync.Mutex
	gatewayManagers   []gatewayManagerEntry
)

// sharedGatewayAuthManagerByConfig mirrors Rust `process_shared_state().gateway_auth`:
// matching provider instances and model discovery share one credential manager,
// so they observe the same refreshed tokens. The registry keeps weak references
// and drops dead entries, so a manager nobody holds is recreated on demand.
func sharedGatewayAuthManagerByConfig(oauth auth.GatewayAuthConfig, codexHome string) (*auth.GatewayAuthManager, error) {
	runtimeHome := strings.TrimSpace(codexHome)
	gatewayManagersMu.Lock()
	defer gatewayManagersMu.Unlock()
	live := gatewayManagers[:0]
	for _, entry := range gatewayManagers {
		if entry.manager.Value() != nil {
			live = append(live, entry)
		}
	}
	gatewayManagers = live
	for _, entry := range gatewayManagers {
		if entry.codexHome != runtimeHome || !gatewayAuthConfigEqual(entry.config, oauth) {
			continue
		}
		if manager := entry.manager.Value(); manager != nil {
			return manager, nil
		}
	}
	manager := auth.NewGatewayAuthManager(oauth, runtimeHome, nil, nil)
	gatewayManagers = append(gatewayManagers, gatewayManagerEntry{
		config:    oauth,
		codexHome: runtimeHome,
		manager:   weak.Make(manager),
	})
	return manager, nil
}

// sharedGatewayAuthManager keeps the single-OAuth helper used by older callers.
func sharedGatewayAuthManager(config *GatewayOAuthConfig, codexHome string) (*auth.GatewayAuthManager, error) {
	if config == nil {
		return nil, nil
	}
	if config.IsNamed() {
		if settings := config.GatewayOAuthGatewaySSO(); settings != nil {
			return sharedGatewayAuthManagerByConfig(gatewayAuthConfigFromSettings(settings), codexHome)
		}
		return nil, nil
	}
	if config.UsesCredentialExport() {
		return nil, nil
	}
	return sharedGatewayAuthManagerByConfig(gatewayAuthConfigFromInfo(config), codexHome)
}

func gatewayAuthConfigEqual(left auth.GatewayAuthConfig, right auth.GatewayAuthConfig) bool {
	return left.Equal(right)
}

// GatewaySignIn is one OAuth session plus every header delivery that consumes
// its grant. Two named sign-ins can share a grant while writing distinct headers.
type GatewaySignIn struct {
	Session    *auth.GatewayAuthManager
	Deliveries []GatewayOAuthDelivery
}

// GatewayAuthStatusAggregate mirrors Rust provider_status: Started wins while any
// sign-in is in progress, otherwise the last Failed message, otherwise NotReady
// until every session succeeds.
func GatewayAuthStatusAggregate(statuses []auth.GatewayAuthStatus) (auth.GatewayAuthStatus, bool) {
	if len(statuses) == 0 {
		return auth.GatewayAuthStatus{}, false
	}
	result := statuses[0]
	for _, next := range statuses[1:] {
		switch {
		case result.Kind == auth.GatewayAuthStatusStarted || next.Kind == auth.GatewayAuthStatusStarted:
			result = auth.GatewayAuthStatus{Kind: auth.GatewayAuthStatusStarted}
		case next.Kind == auth.GatewayAuthStatusFailed:
			result = next
		case result.Kind == auth.GatewayAuthStatusFailed:
			// preserve the earlier failure unless this next one is also Failed
		case result.Kind == auth.GatewayAuthStatusNotReady || next.Kind == auth.GatewayAuthStatusNotReady:
			result = auth.GatewayAuthStatus{Kind: auth.GatewayAuthStatusNotReady}
		default:
			result = next
		}
	}
	return result, true
}

// GatewayAuthManager resolves and composes all gateway credentials for a
// provider. It mirrors Rust model-provider/src/gateway_auth.rs (#70217/#70221).
type GatewayAuthManager struct {
	signIns          []GatewaySignIn
	export           *gatewayCredentialExport
	exportDelivery   GatewayOAuthDelivery
	allowInteractive bool
}

// GatewayHeaders is the ordered set of gateway headers and the session bindings
// that supplied them for one request.
type GatewayHeaders struct {
	Headers  []gatewayResolvedHeader
	Bindings []auth.OAuthSessionBinding
}

type gatewayResolvedHeader struct {
	Name  string
	Value string
}

func (h *GatewayHeaders) CheckSessions() error {
	for _, binding := range h.Bindings {
		if !binding.IsCurrent() {
			return errors.New("Gateway sign-in changed. Please retry the request.")
		}
	}
	return nil
}

// NewGatewayAuthManagerForConfig builds the multi-sign-in runtime manager from a
// validated provider config (Rust GatewayAuthManager::new).
func NewGatewayAuthManagerForConfig(config *GatewayOAuthConfig, codexHome string) (*GatewayAuthManager, error) {
	manager := &GatewayAuthManager{allowInteractive: true}
	if config == nil {
		return manager, nil
	}
	if config.UsesCredentialExport() {
		manager.export = newGatewayCredentialExport(config.CredentialExport)
		manager.exportDelivery = config.Delivery.Effective()
		return manager, nil
	}
	add := func(settings *GatewayOAuthSettings) error {
		if settings == nil {
			return nil
		}
		oauth := gatewayAuthConfigFromSettings(settings)
		session, err := sharedGatewayAuthManagerByConfig(oauth, codexHome)
		if err != nil {
			return errors.New("failed to create provider OAuth HTTP client")
		}
		delivery := settings.Delivery.Effective()
		for i := range manager.signIns {
			if manager.signIns[i].Session.SharesCredentialsWith(oauth) {
				if !manager.signIns[i].Session.Config().Equal(oauth) {
					return errors.New("Sign-ins sharing a credential must use the same redirect_port and device_authorization_url")
				}
				manager.signIns[i].Deliveries = append(manager.signIns[i].Deliveries, delivery)
				return nil
			}
		}
		manager.signIns = append(manager.signIns, GatewaySignIn{Session: session, Deliveries: []GatewayOAuthDelivery{delivery}})
		return nil
	}
	if config.IsNamed() {
		if sso := config.Named[GatewayOAuthGatewaySSO]; sso != nil {
			if err := add(sso); err != nil {
				return nil, err
			}
		}
		names := make([]string, 0, len(config.Named))
		for name := range config.Named {
			if name != GatewayOAuthGatewaySSO {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if err := add(config.Named[name]); err != nil {
				return nil, err
			}
		}
		return manager, nil
	}
	if settings := config.SingleSettings(); settings != nil {
		if err := add(settings); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

// OAuthSessions returns every required interactive OAuth session in prompt order
// (gateway_sso first, then remaining named entries sorted by name).
func (m *GatewayAuthManager) OAuthSessions() []*auth.GatewayAuthManager {
	if m == nil {
		return nil
	}
	out := make([]*auth.GatewayAuthManager, 0, len(m.signIns))
	for _, signIn := range m.signIns {
		if signIn.Session != nil {
			out = append(out, signIn.Session)
		}
	}
	return out
}

// WithoutInteractiveLogin returns a shallow copy that reuses the same sessions
// while disabling browser sign-in (Rust without_interactive_login).
func (m *GatewayAuthManager) WithoutInteractiveLogin() *GatewayAuthManager {
	if m == nil {
		return nil
	}
	clone := *m
	clone.allowInteractive = false
	return &clone
}

// ResolveHeaders resolves all credentials and returns their headers and session
// bindings. It checks bindings again after every session has resolved.
func (m *GatewayAuthManager) ResolveHeaders(ctx context.Context) (*GatewayHeaders, error) {
	if m == nil {
		return nil, errors.New("gateway_oauth requires auth runtime configuration")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := &GatewayHeaders{}
	if m.export != nil {
		token, err := m.export.ResolveAccessToken(ctx)
		if err != nil {
			return nil, errors.New("Gateway OAuth authentication failed; check the gateway configuration and credential store.")
		}
		name, value, err := gatewayAuthHeaderForDelivery(m.exportDelivery, token)
		if err != nil {
			return nil, err
		}
		resolved.Headers = append(resolved.Headers, gatewayResolvedHeader{Name: name, Value: value})
		return resolved, nil
	}
	for _, signIn := range m.signIns {
		var token string
		var binding auth.OAuthSessionBinding
		var err error
		if m.allowInteractive {
			token, binding, err = signIn.Session.ResolveBoundAccessToken(ctx)
		} else {
			token, binding, err = signIn.Session.ResolveBoundAccessTokenWithoutLogin(ctx)
		}
		if err != nil {
			if errors.Is(err, auth.ErrGatewayLoginRequired) || errors.Is(err, auth.ErrGatewayLoginInProgress) {
				return nil, err
			}
			return nil, errors.New("Gateway OAuth authentication failed; check the gateway configuration and credential store.")
		}
		resolved.Bindings = append(resolved.Bindings, binding)
		for _, delivery := range signIn.Deliveries {
			name, value, err := gatewayAuthHeaderForDelivery(delivery, token)
			if err != nil {
				return nil, err
			}
			resolved.Headers = append(resolved.Headers, gatewayResolvedHeader{Name: name, Value: value})
		}
	}
	if err := resolved.CheckSessions(); err != nil {
		return nil, err
	}
	return resolved, nil
}

func gatewayAuthHeaderForDelivery(delivery GatewayOAuthDelivery, token string) (string, string, error) {
	if token == "" {
		return "", "", errors.New("gateway OAuth returned an empty token")
	}
	delivery = delivery.Effective()
	switch delivery.Kind {
	case "header":
		name := strings.TrimSpace(delivery.Name)
		if !httpguts.ValidHeaderFieldName(name) {
			return "", "", errors.New("invalid gateway header")
		}
		value := delivery.HeaderScheme() + " " + token
		if !httpguts.ValidHeaderFieldValue(value) {
			return "", "", errors.New("invalid gateway OAuth token header")
		}
		return http.CanonicalHeaderKey(name), value, nil
	case "cookie":
		if !validCookieOAuthToken(token) {
			return "", "", errors.New("gateway OAuth token is not a valid cookie value")
		}
		value := strings.TrimSpace(delivery.Name) + "=" + token
		if !httpguts.ValidHeaderFieldValue(value) {
			return "", "", errors.New("invalid gateway OAuth token header")
		}
		return "Cookie", value, nil
	default:
		return "", "", errors.New("invalid gateway header")
	}
}

// gatewayAuthHeader mirrors Rust `gateway_header` for the single-OAuth helper.
func gatewayAuthHeader(config *GatewayOAuthConfig, token string) (string, string, error) {
	delivery := GatewayOAuthDelivery{Kind: "header", Name: "Authorization", Scheme: "Bearer"}
	if config != nil {
		delivery = config.Delivery
	}
	return gatewayAuthHeaderForDelivery(delivery, token)
}

// composeGatewayAuth mirrors Rust `compose_auth`: gateway headers are attached
// while primary authentication stays authoritative. Existing single-OAuth
// callers can still pass a token provider directly.
func composeGatewayAuth(ctx context.Context, config *GatewayOAuthConfig, provider gatewayAuthTokenProvider, primary AuthHeaders) (AuthHeaders, error) {
	if config == nil {
		return primary, nil
	}
	if provider == nil {
		return AuthHeaders{}, errors.New("gateway_oauth requires auth runtime configuration")
	}
	token, err := provider.ResolveAccessToken(ctx)
	if err != nil {
		if errors.Is(err, auth.ErrGatewayLoginRequired) || errors.Is(err, auth.ErrGatewayLoginInProgress) {
			return AuthHeaders{}, err
		}
		return AuthHeaders{}, errors.New("Gateway OAuth authentication failed; check the gateway configuration and credential store.")
	}
	if config.IsNamed() {
		return AuthHeaders{}, errors.New("named gateway_oauth requires the multi-session auth runtime")
	}
	name, value, err := gatewayAuthHeader(config, token)
	if err != nil {
		return AuthHeaders{}, err
	}
	if headerExists(primary.Headers, name) {
		return AuthHeaders{}, fmt.Errorf("The model provider already sets the %s header. Choose a different header or cookie in gateway_oauth.delivery for the gateway token.", name)
	}
	resolved := &GatewayHeaders{Headers: []gatewayResolvedHeader{{Name: name, Value: value}}}
	return combineGatewayHeaders(config, resolved, primary)
}

type gatewayTokenFunc func(context.Context) (string, error)

func (f gatewayTokenFunc) ResolveAccessToken(ctx context.Context) (string, error) { return f(ctx) }

// combineGatewayHeaders applies already-resolved gateway headers and optional
// openai_delivery to primary auth. It keeps the header checks shared between
// the runtime manager and single-provider tests.
func combineGatewayHeaders(config *GatewayOAuthConfig, resolved *GatewayHeaders, primary AuthHeaders) (AuthHeaders, error) {
	headers := http.Header{}
	for key, values := range primary.Headers {
		headers[key] = append([]string(nil), values...)
	}
	openaiHeader := ""
	if delivery := config.EffectiveOpenAIDelivery(); delivery != nil {
		if strings.TrimSpace(delivery.Kind) != "header" || !httpguts.ValidHeaderFieldName(delivery.Name) {
			return AuthHeaders{}, errors.New("gateway_oauth.openai_delivery needs a valid custom header")
		}
		openaiHeader = http.CanonicalHeaderKey(delivery.Name)
	}
	if openaiHeader != "" {
		authorization := headers.Get("Authorization")
		if authorization == "" {
			return AuthHeaders{}, errors.New("No OpenAI credential is available for gateway_oauth.openai_delivery.")
		}
		if headers.Get(openaiHeader) != "" {
			return AuthHeaders{}, fmt.Errorf("The request already sets Authorization or %s, which gateway_oauth.openai_delivery needs.", openaiHeader)
		}
		headers.Del("Authorization")
		headers.Set(openaiHeader, authorization)
	}
	if resolved != nil {
		for _, header := range resolved.Headers {
			if headers.Get(header.Name) != "" {
				return AuthHeaders{}, fmt.Errorf("The request already sets the %s header. Choose a different header or cookie in gateway_oauth.delivery for the gateway token.", header.Name)
			}
			headers.Set(header.Name, header.Value)
		}
		primary.GatewayBindings = resolved.Bindings
	}
	primary.Headers = headers
	return primary, nil
}

// composeGatewayAuthRuntime resolves all OAuth sign-ins (or a credential export)
// and applies gateway + openai_delivery headers to the primary auth.
func composeGatewayAuthRuntime(ctx context.Context, config *GatewayOAuthConfig, manager *GatewayAuthManager, primary AuthHeaders) (AuthHeaders, error) {
	if config == nil {
		return primary, nil
	}
	if manager == nil {
		return AuthHeaders{}, errors.New("gateway_oauth requires auth runtime configuration")
	}
	resolved, err := manager.ResolveHeaders(ctx)
	if err != nil {
		return AuthHeaders{}, err
	}
	return combineGatewayHeaders(config, resolved, primary)
}

// composeGatewayAuthWithValue is a lightweight helper kept for tests that pass a
// single token provider into the single-OAuth path.
func composeGatewayAuthWithValue(ctx context.Context, config *GatewayOAuthConfig, provider gatewayAuthTokenProvider, primary AuthHeaders) (AuthHeaders, error) {
	_ = ctx
	if config == nil || provider == nil {
		return primary, nil
	}
	return composeGatewayAuth(ctx, config, provider, primary)
}

func validCookieOAuthToken(token string) bool {
	for index := 0; index < len(token); index++ {
		value := token[index]
		switch {
		case value == 0x21, value >= 0x23 && value <= 0x2b, value >= 0x2d && value <= 0x3a,
			value >= 0x3c && value <= 0x5b, value >= 0x5d && value <= 0x7e:
			continue
		default:
			return false
		}
	}
	return true
}
