package auth

// Gateway credential manager.
//
// Rust parity: codex-rs/login/src/gateway_auth.rs (#46318). The manager owns
// gateway credentials, coordinates refresh and browser login through the shared
// OAuth operations, and keeps rotated credentials pending until persistence
// succeeds so a failed save cannot lose a newer external login.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex_go/keyring"
)

const (
	gatewayHTTPTimeout        = 20 * time.Second
	gatewayErrorBodyLimitByte = 8 * 1024
)

type gatewayRefreshPolicy struct {
	// rejectedAccessToken makes a stored token reusable only when it differs
	// from the token the failed request used.
	rejectedAccessToken string
	afterRejection      bool
	// withoutInteractiveLogin reports ErrGatewayLoginRequired instead of
	// opening a browser (Rust `without_interactive_login`).
	withoutInteractiveLogin bool
}

func (p gatewayRefreshPolicy) canReuse(token *gatewayStoredToken) bool {
	if token == nil || !gatewayTokenIsUsable(*token) {
		return false
	}
	if !p.afterRejection {
		return true
	}
	return token.AccessToken != p.rejectedAccessToken
}

type gatewayAuthCache struct {
	token   *gatewayStoredToken
	pending *gatewayStoredToken
}

// GatewayAuthManager resolves and persists an OAuth access token for a model
// provider. Callers hold one manager per provider configuration.
type GatewayAuthManager struct {
	config    GatewayAuthConfig
	codexHome string
	storage   *gatewayAuthStorage
	client    *http.Client
	// openBrowser is called with the authorization URL; nil prints the URL and
	// opens the system browser (Rust's authorize path).
	openBrowser func(string) error
	mu          sync.Mutex
	cache       gatewayAuthCache
	// control shares sign-in status and subscriptions with every manager for
	// the same codex home (Rust GatewayLoginControl).
	control *gatewayLoginControl
	// loginAttempt serializes caller-initiated browser sign-ins.
	loginAttempt atomic.Bool
	// ownerGeneration invalidates in-flight request bindings when the grant is
	// removed or replaced by a different authorization ID. Ordinary refresh of
	// the same grant leaves it unchanged (Rust OAuthSessionManager::binding).
	ownerGeneration atomic.Uint64
}

// NewGatewayAuthManager builds a manager with a redirect-free HTTP client: token
// grants never follow redirects and never carry request logs.
func NewGatewayAuthManager(config GatewayAuthConfig, codexHome string, client *http.Client, store keyring.Store) *GatewayAuthManager {
	if client == nil {
		client = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	manager := &GatewayAuthManager{
		config:    config,
		codexHome: codexHome,
		storage:   newGatewayAuthStorage(codexHome, store, config.CredentialsStore),
		client:    client,
	}
	manager.control = gatewayLoginControlFor(codexHome, manager)
	return manager
}

// Config returns the immutable OAuth configuration of this session.
func (m *GatewayAuthManager) Config() GatewayAuthConfig {
	if m == nil {
		return GatewayAuthConfig{}
	}
	return m.config
}

// SharesCredentialsWith reports whether the session addresses the same stored
// grant as config (Rust OAuthSessionManager::shares_credentials_with).
func (m *GatewayAuthManager) SharesCredentialsWith(config GatewayAuthConfig) bool {
	return m != nil && m.config.SharesCredentials(config)
}

func (m *GatewayAuthManager) invalidateOwner() {
	if m != nil {
		m.ownerGeneration.Add(1)
	}
}

// OAuthSessionBinding captures the session generation that supplied a request's
// credentials. Logout and replacement grants invalidate it; same-grant refresh
// does not (Rust OAuthSessionBinding).
type OAuthSessionBinding struct {
	manager    *GatewayAuthManager
	generation uint64
}

// IsCurrent reports whether the session is still on the generation captured by
// this binding.
func (b OAuthSessionBinding) IsCurrent() bool {
	return b.manager != nil && b.manager.ownerGeneration.Load() == b.generation
}

// Binding captures the current session generation.
func (m *GatewayAuthManager) Binding() OAuthSessionBinding {
	if m == nil {
		return OAuthSessionBinding{}
	}
	return OAuthSessionBinding{manager: m, generation: m.ownerGeneration.Load()}
}

// ResolveBoundAccessToken resolves an access token and captures its session
// generation coherently with the resolved credential.
func (m *GatewayAuthManager) ResolveBoundAccessToken(ctx context.Context) (string, OAuthSessionBinding, error) {
	token, err := m.resolve(ctx, gatewayRefreshPolicy{})
	if err != nil {
		return "", OAuthSessionBinding{}, err
	}
	return token, m.Binding(), nil
}

// ResolveBoundAccessTokenWithoutLogin is the non-interactive variant used by
// background consumers such as catalog refresh and usage reads.
func (m *GatewayAuthManager) ResolveBoundAccessTokenWithoutLogin(ctx context.Context) (string, OAuthSessionBinding, error) {
	token, err := m.resolve(ctx, gatewayRefreshPolicy{withoutInteractiveLogin: true})
	if err != nil {
		return "", OAuthSessionBinding{}, err
	}
	return token, m.Binding(), nil
}

// NeedsLogin reports whether an explicit sign-in should be prompted. A usable
// saved token normally means no prompt, but a prior failed/not-ready observation
// for that same credential forces reconnect (Rust OAuthSessionManager::needs_login).
func (m *GatewayAuthManager) NeedsLogin(ctx context.Context) (bool, error) {
	token, err := m.ResolveAccessTokenWithoutLogin(ctx)
	if err == nil && token != "" {
		status := m.snapshotStatus()
		return status.Kind == GatewayAuthStatusFailed || status.Kind == GatewayAuthStatusNotReady, nil
	}
	if errors.Is(err, ErrGatewayLoginRequired) {
		return true, nil
	}
	return false, err
}

// ResolveAccessToken returns a cached access token or refreshes/authorizes when
// it is no longer usable.
func (m *GatewayAuthManager) ResolveAccessToken(ctx context.Context) (string, error) {
	return m.resolve(ctx, gatewayRefreshPolicy{})
}

// ResolveAccessTokenWithoutLogin resolves a cached or refreshable access token
// but never opens a browser. Missing credentials report ErrGatewayLoginRequired
// so background consumers can prompt explicitly (Rust without_interactive_login).
func (m *GatewayAuthManager) ResolveAccessTokenWithoutLogin(ctx context.Context) (string, error) {
	return m.resolve(ctx, gatewayRefreshPolicy{withoutInteractiveLogin: true})
}

// RefreshAccessToken recovers after a request rejected rejectedAccessToken,
// reusing a usable replacement from storage or refreshing/authorizing.
func (m *GatewayAuthManager) RefreshAccessToken(ctx context.Context, rejectedAccessToken string) (string, error) {
	return m.resolve(ctx, gatewayRefreshPolicy{afterRejection: true, rejectedAccessToken: rejectedAccessToken})
}

// Logout removes the persisted grant and its in-memory copy without contacting
// the issuer, then publishes NotReady so subscribers prompt for a new sign-in
// (Rust OAuthSessionManager::logout). It reports whether a stored grant
// existed.
func (m *GatewayAuthManager) Logout(ctx context.Context) (bool, error) {
	if m == nil {
		return false, errors.New("provider OAuth manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	lock, err := lockGatewayCredentials(m.codexHome)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.release() }()
	removed, err := m.storage.delete(m.CredentialID())
	if err != nil {
		return false, err
	}
	m.invalidateOwner()
	m.mu.Lock()
	m.cache.token = nil
	m.cache.pending = nil
	m.mu.Unlock()
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, "")
	return removed, nil
}

// GatewayCredentials is one resolved access token together with the identity
// of the exact OAuth grant that supplied it (Rust OAuthRequestCredentials).
type GatewayCredentials struct {
	AccessToken     string
	AuthorizationID string
}

// CredentialID returns the stable storage identity of this OAuth grant scope:
// one entry per codex home, issuer, client, resource, and scope set
// (Rust OAuthSessionManager::credential_id).
func (m *GatewayAuthManager) CredentialID() string {
	if m == nil {
		return ""
	}
	return gatewayCredentialID(m.codexHome, m.config)
}

// AuthorizationID identifies the persisted sign-in without refreshing an
// expired access token. Refresh preserves this ID; explicit login creates a
// new one (Rust OAuthSessionManager::authorization_id).
func (m *GatewayAuthManager) AuthorizationID(ctx context.Context) (string, error) {
	if m == nil {
		return "", errors.New("provider OAuth manager is unavailable")
	}
	if err := validateGatewayAuthConfig(m.config); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cache.token == nil && m.cache.pending == nil {
		token, err := m.loadToken()
		if err != nil {
			return "", err
		}
		m.cache.token = token
	}
	token := m.cache.pending
	if token == nil {
		token = m.cache.token
	}
	if token == nil || strings.TrimSpace(token.AuthorizationID) == "" {
		return "", ErrGatewayLoginRequired
	}
	return token.AuthorizationID, nil
}

// setCachedToken replaces cached.token and invalidates existing bindings when
// an existing grant is removed or replaced by a different authorization ID.
// The first load and a refresh of the same grant keep bindings valid (Rust
// OAuthSessionManager::set_cached_token).
func (m *GatewayAuthManager) setCachedToken(token *gatewayStoredToken) {
	previous := m.cache.token
	if previous != nil && (token == nil || token.AuthorizationID != previous.AuthorizationID) {
		m.invalidateOwner()
	}
	m.cache.token = token
}

// ResolveCredentialsWithoutLogin resolves a cached or refreshable access token
// but never opens a browser, returning the grant identity captured with it.
func (m *GatewayAuthManager) ResolveCredentialsWithoutLogin(ctx context.Context) (GatewayCredentials, error) {
	accessToken, err := m.ResolveAccessTokenWithoutLogin(ctx)
	if err != nil {
		return GatewayCredentials{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, token := range []*gatewayStoredToken{m.cache.pending, m.cache.token} {
		if token != nil && token.AccessToken == accessToken {
			return GatewayCredentials{AccessToken: accessToken, AuthorizationID: token.AuthorizationID}, nil
		}
	}
	return GatewayCredentials{AccessToken: accessToken}, nil
}

func (m *GatewayAuthManager) resolve(ctx context.Context, policy gatewayRefreshPolicy) (string, error) {
	if m == nil {
		return "", errors.New("provider OAuth manager is unavailable")
	}
	if err := validateGatewayAuthConfig(m.config); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Rust resolve_credentials_with_browser reloads storage when the cache is
	// empty or the current credential has a terminal NotReady/Failed observation,
	// so a persisted replacement can clear a failed-save or rejected-token state.
	if m.cache.pending == nil && (m.cache.token == nil || m.snapshotTerminalStatus()) {
		token, err := m.loadToken()
		if err != nil {
			return "", err
		}
		if !gatewayTokensEqual(token, m.cache.token) {
			m.setCachedToken(token)
		}
	}
	if m.cache.pending == nil && !policy.afterRejection && policy.canReuse(m.cache.token) {
		if !m.terminalStatusMatchesCredential(m.cache.token) {
			m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, gatewayTokenFingerprint(m.cache.token))
		}
		return m.cache.token.AccessToken, nil
	}
	token, authorize, err := m.refresh(ctx, policy)
	if err != nil {
		return "", err
	}
	if !authorize {
		m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, token)
		return token, nil
	}
	if policy.withoutInteractiveLogin {
		// Rust login_required_error: a request that needs sign-in re-prompts even
		// after an earlier NotReady notification was dismissed.
		if !m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, gatewayTokenFingerprint(m.cache.token)) && m.control != nil {
			m.control.broadcast(GatewayAuthStatusChange{
				Config: m.config,
				Status: GatewayAuthStatus{Kind: GatewayAuthStatusNotReady},
			})
		}
		return "", ErrGatewayLoginRequired
	}
	// Rust #47170: a request that needs the browser flow reports NotReady before
	// the interactive authorization starts, so clients can prompt explicitly.
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, gatewayTokenFingerprint(m.cache.token))
	return m.authorize(ctx)
}

func (m *GatewayAuthManager) persistPending() (string, error) {
	token := m.cache.pending
	if token == nil {
		return "", errors.New("provider OAuth credentials are missing")
	}
	if err := m.saveToken(token); err != nil {
		return "", err
	}
	accessToken := token.AccessToken
	m.setCachedToken(token)
	m.cache.pending = nil
	return accessToken, nil
}

// refresh returns either a usable access token or the instruction to authorize.
// It runs under the credential lock so concurrent configurations serialize.
func (m *GatewayAuthManager) refresh(ctx context.Context, policy gatewayRefreshPolicy) (string, bool, error) {
	lock, err := lockGatewayCredentials(m.codexHome)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = lock.release() }()
	// Recovery always rereads under the cross-process lock before choosing a
	// token; even a replacement from storage must differ from the token this
	// request already had rejected.
	for attempt := 0; attempt < 2; attempt++ {
		stored, err := m.loadToken()
		if err != nil {
			return "", false, err
		}
		if !gatewayTokensEqual(stored, m.cache.token) {
			m.setCachedToken(stored)
			m.cache.pending = nil
		}
		if m.cache.pending != nil {
			accessToken, err := m.persistPending()
			if err != nil {
				return "", false, err
			}
			return accessToken, false, nil
		}
		if policy.canReuse(m.cache.token) {
			return m.cache.token.AccessToken, false, nil
		}
		refreshToken := ""
		if m.cache.token != nil {
			refreshToken = strings.TrimSpace(m.cache.token.RefreshToken)
		}
		if refreshToken == "" {
			break
		}
		var response gatewayTokenResponse
		oauthErr := m.oauth().refresh(ctx, refreshTokenGrant{
			refreshToken: refreshToken,
			resource:     m.config.Resource,
		}, &response)
		if oauthErr == nil {
			stored, err := response.intoStored(m.cache.token)
			if err != nil {
				return "", false, err
			}
			m.cache.pending = &stored
			accessToken, err := m.persistPending()
			if err != nil {
				return "", false, err
			}
			return accessToken, false, nil
		}
		var typed *oauthError
		_ = errors.As(oauthErr, &typed)
		rejection := typed.rejected()
		if rejection != nil && rejection.statusCode == http.StatusBadRequest && refreshGrantRejected(rejection.errorCode) {
			// Some public clients receive refresh tokens despite being unable to
			// use that grant: reauthorize after the explicit rejection, and pick
			// up updates from clients that predate the credential lock.
			stored, err := m.loadToken()
			if err != nil {
				return "", false, err
			}
			if gatewayTokensEqual(stored, m.cache.token) {
				break
			}
			continue
		}
		return "", false, gatewayEndpointError(typed, m.config, "refresh_token", "")
	}
	stored, err := m.loadToken()
	if err != nil {
		return "", false, err
	}
	if !gatewayTokensEqual(stored, m.cache.token) {
		m.setCachedToken(stored)
		m.cache.pending = nil
		if policy.canReuse(m.cache.token) {
			return m.cache.token.AccessToken, false, nil
		}
	}
	return "", true, nil
}

func refreshGrantRejected(errorCode string) bool {
	switch errorCode {
	case "invalid_grant", "unauthorized_client", "unsupported_grant_type":
		return true
	default:
		return false
	}
}

func gatewayTokensEqual(left *gatewayStoredToken, right *gatewayStoredToken) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.AccessToken != right.AccessToken ||
		left.AuthorizationID != right.AuthorizationID ||
		left.RefreshToken != right.RefreshToken {
		return false
	}
	switch {
	case left.ExpiresAt == nil && right.ExpiresAt == nil:
		return true
	case left.ExpiresAt == nil || right.ExpiresAt == nil:
		return false
	default:
		return *left.ExpiresAt == *right.ExpiresAt
	}
}

func (m *GatewayAuthManager) loadToken() (*gatewayStoredToken, error) {
	value, ok, err := m.storage.load(gatewayCredentialID(m.codexHome, m.config))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	var token gatewayStoredToken
	if err := json.Unmarshal([]byte(value), &token); err != nil {
		return nil, errors.New("stored provider OAuth credentials are invalid")
	}
	return &token, nil
}

func (m *GatewayAuthManager) saveToken(token *gatewayStoredToken) error {
	encoded, err := json.Marshal(token)
	if err != nil {
		return errors.New("failed to encode provider OAuth credentials")
	}
	return m.storage.save(gatewayCredentialID(m.codexHome, m.config), string(encoded))
}

func (m *GatewayAuthManager) oauth() *oauthClient {
	return newOAuthClient(m.client, tokenEndpoint{
		url:            m.config.TokenURL,
		clientID:       m.config.ClientID,
		encoding:       tokenEncodingForm,
		timeout:        gatewayHTTPTimeout,
		errorBodyLimit: errorBodyLimit{bytes: gatewayErrorBodyLimitByte},
	})
}

// authorize runs the authorization-code grant with PKCE and the loopback
// callback listener.
func (m *GatewayAuthManager) authorize(ctx context.Context) (string, error) {
	return m.authorizeWithURL(ctx, nil)
}

// authorizeWithURL is authorize with a caller-owned URL handoff: onURL receives
// the authorization URL instead of the configured browser opener, which is what
// the app-server's explicit gateway sign-in uses (Rust #47207).
func (m *GatewayAuthManager) authorizeWithURL(ctx context.Context, onURL func(string)) (string, error) {
	pkce, err := generatePKCE()
	if err != nil {
		return "", err
	}
	state, err := generateOAuthState()
	if err != nil {
		return "", err
	}
	redirectPort := uint16(0)
	if m.config.RedirectPort != nil {
		redirectPort = *m.config.RedirectPort
	}
	listener, err := newGatewayCallbackListener(redirectPort, state)
	if err != nil {
		return "", err
	}
	redirectURI := listener.redirectURL()
	authorizationURL, err := buildAuthorizationURL(authorizationRequest{
		endpoint:    m.config.AuthorizationURL,
		clientID:    m.config.ClientID,
		redirectURI: redirectURI,
		scope:       strings.Join(m.config.Scopes, " "),
		resource:    m.config.Resource,
		pkce:        pkce,
		state:       state,
	})
	if err != nil {
		listener.close()
		return "", errors.New("invalid provider OAuth authorization endpoint")
	}
	openBrowser := m.openBrowser
	if openBrowser == nil {
		openBrowser = defaultGatewayBrowserOpener
	}
	if onURL != nil {
		// The caller owns the handoff: the app-server forwards the URL to the
		// initiating connection instead of opening a local browser.
		onURL(authorizationURL)
	} else if err := openBrowser(authorizationURL); err != nil {
		fmt.Fprintln(os.Stderr, "Browser launch failed; open the URL above manually.")
	}
	code, err := listener.wait(ctx)
	if err != nil {
		return "", err
	}
	// Wait for user interaction without holding the store lock, then serialize
	// issuance and persistence with refreshes.
	lock, err := lockGatewayCredentials(m.codexHome)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.release() }()
	// The caller (resolve) holds the cache mutex for the whole operation, so the
	// authorize flow updates the cache without re-locking it.
	stored, err := m.loadToken()
	if err != nil {
		return "", err
	}
	m.setCachedToken(stored)
	var response gatewayTokenResponse
	if oauthErr := m.oauth().exchangeCode(ctx, authorizationCodeGrant{
		code:        code,
		redirectURI: redirectURI,
		pkce:        pkce,
		resource:    m.config.Resource,
	}, &response); oauthErr != nil {
		var typed *oauthError
		_ = errors.As(oauthErr, &typed)
		return "", gatewayEndpointError(typed, m.config, "authorization_code", redirectURI)
	}
	pending, err := response.intoStored(nil)
	if err != nil {
		return "", err
	}
	m.cache.pending = &pending
	return m.persistPending()
}

func defaultGatewayBrowserOpener(authorizationURL string) error {
	fmt.Fprintf(os.Stderr, "Authorize the model provider by opening this URL:\n%s\n\n", authorizationURL)
	return OpenBrowser(authorizationURL)
}
