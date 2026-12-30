package auth

// Gateway sign-in status and login control.
//
// Rust parity: codex-rs/login/src/gateway_auth_login.rs (#47170) and the
// app-server gateway sign-in RPCs (#47207). One control object is shared by
// every manager for the same CODEX_HOME, so a login started for one provider
// configuration stays visible to readers created after a configuration change.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"weak"
)

// ErrGatewayLoginInProgress mirrors Rust GatewayAuthError::LoginInProgress: only
// one browser sign-in may run at a time.
var ErrGatewayLoginInProgress = errors.New("provider OAuth login is already in progress")

// ErrGatewayLoginRequired mirrors Rust OAuthSessionError::LoginRequired: the
// credential needs an interactive sign-in before it can be used. Background
// consumers treat this as rejected access, unlike a sign-in already in flight.
var ErrGatewayLoginRequired = errors.New("Gateway sign-in required. Choose Sign in or Reconnect, then retry your request")

// ErrGatewayLoginCanceled mirrors Rust's canceled sign-in error text.
var ErrGatewayLoginCanceled = errors.New("Gateway sign-in was canceled")

type GatewayAuthStatusKind string

const (
	GatewayAuthStatusNotReady  GatewayAuthStatusKind = "notReady"
	GatewayAuthStatusStarted   GatewayAuthStatusKind = "started"
	GatewayAuthStatusSucceeded GatewayAuthStatusKind = "succeeded"
	GatewayAuthStatusFailed    GatewayAuthStatusKind = "failed"
)

// GatewayAuthStatus is the readiness and browser-authorization progress for one
// gateway credential (Rust login::GatewayAuthStatus).
type GatewayAuthStatus struct {
	Kind    GatewayAuthStatusKind
	Message string
}

// GatewayAuthStatusChange is a credential status change scoped to the
// configured OAuth account (Rust GatewayAuthStatusChange).
type GatewayAuthStatusChange struct {
	Config GatewayAuthConfig
	Status GatewayAuthStatus
}

// terminal reports whether the status replaces a stored credential observation
// (Rust's NotReady | Failed terminal arm).
func (s GatewayAuthStatus) terminal() bool {
	return s.Kind == GatewayAuthStatusNotReady || s.Kind == GatewayAuthStatusFailed
}

// GatewayAuthConfigEqual compares two complete gateway login configurations,
// including the credential store, callback port, and device endpoint.
func GatewayAuthConfigEqual(left, right GatewayAuthConfig) bool {
	return left.Equal(right)
}

type gatewayStatusObservation struct {
	status     GatewayAuthStatus
	hasStatus  bool
	credential string
}

func (m *GatewayAuthManager) statusKey() string {
	if m == nil {
		return ""
	}
	return m.CredentialID() + "|" + m.config.CredentialsStore
}

type gatewayLoginControl struct {
	mu sync.Mutex
	// observations are keyed by credential ID + store so different gateway
	// sessions in one host do not overwrite each other's status.
	observations map[string]gatewayStatusObservation

	subscribers    map[int]chan GatewayAuthStatusChange
	nextSubscriber int
}

var (
	gatewayLoginControlsMu sync.Mutex
	gatewayLoginControls   []gatewayLoginControlEntry
)

type gatewayLoginControlEntry struct {
	codexHome string
	control   *gatewayLoginControl
	// manager keeps the entry alive only while some manager or subscriber uses
	// it; the control is otherwise recreated on demand (Rust's retain).
	manager weak.Pointer[GatewayAuthManager]
}

// gatewayLoginControlFor returns the control shared by every manager for this
// codex home, creating it on first use.
func gatewayLoginControlFor(codexHome string, manager *GatewayAuthManager) *gatewayLoginControl {
	home := strings.TrimSpace(codexHome)
	gatewayLoginControlsMu.Lock()
	defer gatewayLoginControlsMu.Unlock()
	live := gatewayLoginControls[:0]
	for _, entry := range gatewayLoginControls {
		useful := entry.manager.Value() != nil || entry.control.subscriberCount() > 0
		if useful {
			live = append(live, entry)
		}
	}
	gatewayLoginControls = live
	for _, entry := range gatewayLoginControls {
		if entry.codexHome == home {
			return entry.control
		}
	}
	control := &gatewayLoginControl{observations: map[string]gatewayStatusObservation{}, subscribers: map[int]chan GatewayAuthStatusChange{}}
	var pointer weak.Pointer[GatewayAuthManager]
	if manager != nil {
		pointer = weak.Make(manager)
	}
	gatewayLoginControls = append(gatewayLoginControls, gatewayLoginControlEntry{
		codexHome: home,
		control:   control,
		manager:   pointer,
	})
	return control
}

func (c *gatewayLoginControl) subscriberCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.subscribers)
}

// SubscribeStatus returns a channel receiving status changes and a function
// releasing the subscription.
func (m *GatewayAuthManager) SubscribeStatus() (<-chan GatewayAuthStatusChange, func()) {
	if m == nil || m.control == nil {
		closed := make(chan GatewayAuthStatusChange)
		close(closed)
		return closed, func() {}
	}
	return subscribeGatewayLoginControl(m.control)
}

// SubscribeGatewayAuthStatus subscribes to every gateway credential status
// change for codexHome. Like Rust gateway_oauth_notifications::spawn, the
// subscription is scoped to the home's shared login control and also covers
// managers created after configuration reloads.
func SubscribeGatewayAuthStatus(codexHome string) (<-chan GatewayAuthStatusChange, func()) {
	control := gatewayLoginControlFor(codexHome, nil)
	return subscribeGatewayLoginControl(control)
}

func subscribeGatewayLoginControl(control *gatewayLoginControl) (<-chan GatewayAuthStatusChange, func()) {
	if control == nil {
		closed := make(chan GatewayAuthStatusChange)
		close(closed)
		return closed, func() {}
	}
	control.mu.Lock()
	id := control.nextSubscriber
	control.nextSubscriber++
	channel := make(chan GatewayAuthStatusChange, 16)
	control.subscribers[id] = channel
	control.mu.Unlock()
	return channel, func() {
		control.mu.Lock()
		if existing, ok := control.subscribers[id]; ok {
			delete(control.subscribers, id)
			close(existing)
		}
		control.mu.Unlock()
	}
}

// publishStatus records a status observation and reports whether it changed.
// Rust's deduplicated publisher compares only the status itself; Started clears
// the observation's credential and other statuses retain it to support terminal
// credential matching (see terminalStatusMatchesCredential).
func (m *GatewayAuthManager) publishStatus(status GatewayAuthStatus, credential string) bool {
	if m == nil || m.control == nil {
		return false
	}
	control := m.control
	control.mu.Lock()
	if control.observations == nil {
		control.observations = map[string]gatewayStatusObservation{}
	}
	key := m.statusKey()
	observation, exists := control.observations[key]
	changed := !exists || !observation.hasStatus || observation.status != status
	if status.Kind == GatewayAuthStatusStarted {
		credential = ""
	}
	control.observations[key] = gatewayStatusObservation{status: status, credential: credential, hasStatus: true}
	control.mu.Unlock()
	if changed {
		control.broadcast(GatewayAuthStatusChange{Config: m.config, Status: status})
	}
	return changed
}

func (c *gatewayLoginControl) broadcast(change GatewayAuthStatusChange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, channel := range c.subscribers {
		select {
		case channel <- change:
		default:
		}
	}
}

// snapshotStatus returns the last observed status, downgrading an expired
// success so a stale observation cannot hide a missing credential (Rust
// snapshot_status).
func (m *GatewayAuthManager) snapshotStatus() GatewayAuthStatus {
	if m == nil || m.control == nil {
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}
	}
	control := m.control
	key := m.statusKey()
	control.mu.Lock()
	observation, exists := control.observations[key]
	if !exists || !observation.hasStatus {
		control.mu.Unlock()
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}
	}
	status := observation.status
	expired := false
	if status.Kind == GatewayAuthStatusSucceeded {
		usable := false
		if token, err := m.loadToken(); err == nil && token != nil {
			usable = gatewayTokenIsUsable(*token)
		}
		if !usable {
			status = GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}
			observation.status = status
			control.observations[key] = observation
			expired = true
		}
	}
	control.mu.Unlock()
	if expired {
		control.broadcast(GatewayAuthStatusChange{Config: m.config, Status: status})
	}
	return status
}

// terminalStatusMatchesCredential reports whether the current credential
// already has a terminal NotReady/Failed observation. Rust resolve keeps that
// terminal status instead of overwriting it with Succeeded (OAuthSessionManager).
func (m *GatewayAuthManager) terminalStatusMatchesCredential(token *gatewayStoredToken) bool {
	if m == nil || m.control == nil {
		return false
	}
	control := m.control
	key := m.statusKey()
	control.mu.Lock()
	defer control.mu.Unlock()
	observation, exists := control.observations[key]
	if !exists || !observation.hasStatus || !observation.status.terminal() {
		return false
	}
	return observation.credential == gatewayTokenFingerprint(token)
}

// StatusKey identifies this manager's credential observation slot (credential
// ID + credential store). Hosts use it to keep one status subscription per
// shared OAuth session.
func (m *GatewayAuthManager) StatusKey() string {
	if m == nil {
		return ""
	}
	return m.statusKey()
}

// SnapshotStatus returns the last observed status, atomically downgrading a
// previously successful observation whose stored token is no longer usable and
// notifying subscribers of the transition (Rust OAuthSessionManager::snapshot_status).
func (m *GatewayAuthManager) SnapshotStatus() GatewayAuthStatus {
	return m.snapshotStatus()
}

// snapshotTerminalStatus reports whether the last observation for this
// credential is NotReady or Failed without publishing anything.
func (m *GatewayAuthManager) snapshotTerminalStatus() bool {
	if m == nil || m.control == nil {
		return false
	}
	control := m.control
	key := m.statusKey()
	control.mu.Lock()
	defer control.mu.Unlock()
	observation, exists := control.observations[key]
	return exists && observation.hasStatus && observation.status.terminal()
}

// Status reads credential readiness without refreshing credentials, opening a
// browser, or waiting for a login (Rust GatewayAuthManager::status).
func (m *GatewayAuthManager) Status() (GatewayAuthStatus, error) {
	if m == nil {
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, errors.New("provider OAuth manager is unavailable")
	}
	if err := validateGatewayAuthConfig(m.config); err != nil {
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, err
	}
	if m.control != nil {
		key := m.statusKey()
		m.control.mu.Lock()
		observation, exists := m.control.observations[key]
		started := exists && observation.hasStatus && observation.status.Kind == GatewayAuthStatusStarted
		terminal := GatewayAuthStatus{}
		hasTerminal := exists && observation.hasStatus && observation.status.terminal()
		terminalCredential := observation.credential
		if hasTerminal {
			terminal = observation.status
		}
		m.control.mu.Unlock()
		if started {
			return GatewayAuthStatus{Kind: GatewayAuthStatusStarted}, nil
		}
		stored, err := m.loadToken()
		if err != nil {
			return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, err
		}
		fingerprint := gatewayTokenFingerprint(stored)
		usable := stored != nil && gatewayTokenIsUsable(*stored)
		if usable && (!hasTerminal || fingerprint != terminalCredential) {
			// Only a persisted replacement supersedes a failed-save baseline or
			// a rejected token.
			m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, fingerprint)
			return GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, nil
		}
		if hasTerminal {
			return terminal, nil
		}
		m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, fingerprint)
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, nil
	}
	stored, err := m.loadToken()
	if err != nil {
		return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, err
	}
	if stored != nil && gatewayTokenIsUsable(*stored) {
		return GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, nil
	}
	return GatewayAuthStatus{Kind: GatewayAuthStatusNotReady}, nil
}

// gatewayTokenFingerprint identifies a stored credential in status
// observations without retaining the secret itself.
func gatewayTokenFingerprint(token *gatewayStoredToken) string {
	if token == nil {
		return ""
	}
	return token.AccessToken
}

// LoginWithBrowser runs the caller-initiated browser sign-in. onURL receives the
// authorization URL for the caller to hand to the client; completion means the
// credential was saved and is visible to existing request consumers (Rust
// GatewayAuthManager::login_with_browser). The credential is reserved for this
// process for the whole approval, so a concurrent attempt fails instead of
// racing the same grant (#62079).
func (m *GatewayAuthManager) LoginWithBrowser(ctx context.Context, onURL func(string)) error {
	attempt, err := m.reserveLogin()
	if err != nil {
		return err
	}
	defer func() { _ = attempt.Close() }()
	return attempt.LoginWithBrowser(ctx, onURL, GatewayLoginFailureMessage)
}

// TryStartLogin reserves this credential's sign-in without changing the saved
// grant (Rust OAuthSessionManager::try_start_login). The caller must Close the
// returned reservation when done.
func (m *GatewayAuthManager) TryStartLogin() (*GatewayLoginAttempt, error) {
	return m.reserveLogin()
}

// reserveLogin validates the configuration and reserves this credential's
// sign-in for the caller.
func (m *GatewayAuthManager) reserveLogin() (*GatewayLoginAttempt, error) {
	if m == nil {
		return nil, errors.New("provider OAuth manager is unavailable")
	}
	if err := validateGatewayAuthConfig(m.config); err != nil {
		return nil, err
	}
	lock, err := tryLockGatewayLogin(m.codexHome, m.CredentialID())
	if err != nil {
		return nil, err
	}
	return &GatewayLoginAttempt{manager: m, lock: lock}, nil
}

// loginWithBrowser is the sign-in body shared by the direct entry point and a
// held reservation.
func (m *GatewayAuthManager) loginWithBrowser(ctx context.Context, onURL func(string), failureMessage string) error {
	if !m.beginLoginAttempt() {
		return ErrGatewayLoginInProgress
	}
	defer m.endLoginAttempt()
	if ctx == nil {
		ctx = context.Background()
	}
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusStarted}, "")
	// The cache mutex is held for the whole sign-in, so concurrent inference
	// resolves wait for the credential instead of racing a second browser flow
	// (Rust holds cached_token.lock_owned() across login_with_browser).
	m.mu.Lock()
	defer m.mu.Unlock()
	accessToken, err := m.authorizeWithURL(ctx, onURL)
	if err != nil {
		err = gatewaySignInFailure(ctx, err, failureMessage)
		m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusFailed, Message: err.Error()}, "")
		return err
	}
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, accessToken)
	return nil
}

func (m *GatewayAuthManager) beginLoginAttempt() bool {
	return m.loginAttempt.CompareAndSwap(false, true)
}

func (m *GatewayAuthManager) endLoginAttempt() {
	m.loginAttempt.Store(false)
}
