package auth

// Gateway device-code authorization (Rust #59822 login/src/oauth/device.rs):
// terminals that cannot open a browser present a verification URL and short
// code, then poll the token endpoint until the issuer approves the request.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const gatewayDeviceResponseLimitBytes = 64 * 1024

// GatewayDeviceCodePrompt is the URL and short code a user must approve.
type GatewayDeviceCodePrompt struct {
	VerificationURL         string
	VerificationURLComplete string
	UserCode                string
}

var (
	// ErrGatewayDeviceCodeDenied reports that the user rejected the request.
	ErrGatewayDeviceCodeDenied = errors.New("Device authorization was denied; start sign-in again when ready")
	// ErrGatewayDeviceCodeExpired reports that the short code ran out.
	ErrGatewayDeviceCodeExpired = errors.New("Device authorization expired; start sign-in again")
	// ErrGatewayDeviceVerificationURL reports an unsafe verification target.
	ErrGatewayDeviceVerificationURL = errors.New("The authorization server returned an invalid device verification URL")
	// ErrGatewayDeviceGrantUnsupported reports an issuer that rejects the device
	// grant itself (unsupported_grant_type/unauthorized_client). It is the only
	// device failure a caller may answer with a browser sign-in (Rust #66372
	// device_grant_error maps exactly those two to io::ErrorKind::Unsupported).
	ErrGatewayDeviceGrantUnsupported = errors.New("The authorization server does not support device authorization")
	// ErrGatewayDeviceInvalidUserCode reports a short code that cannot be shown.
	ErrGatewayDeviceInvalidUserCode = errors.New("The authorization server returned an invalid user code")
)

type gatewayDeviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// SupportsDeviceAuthorization reports whether the provider configured a
// device authorization endpoint, which the app-server advertises as
// supportsDeviceAuth (Rust #60486).
func (m *GatewayAuthManager) SupportsDeviceAuthorization() bool {
	return m != nil && strings.TrimSpace(m.config.DeviceAuthorizationURL) != ""
}

// LoginWithDeviceCode runs the caller-initiated device sign-in. onPrompt
// receives the verification URL and code; completion means the credential was
// saved and is visible to existing request consumers. The credential is reserved
// for this process for the whole approval (#62079).
func (m *GatewayAuthManager) LoginWithDeviceCode(ctx context.Context, onPrompt func(GatewayDeviceCodePrompt)) error {
	attempt, err := m.reserveLogin()
	if err != nil {
		return err
	}
	defer func() { _ = attempt.Close() }()
	return attempt.LoginWithDeviceCode(ctx, onPrompt, nil, GatewayLoginFailureMessage)
}

// loginWithDeviceCode is the sign-in body shared by the direct entry point and a
// held reservation. browserFallback opts in to a browser sign-in when the issuer
// rejects the device grant itself (Rust #66372 authorize_with_device_code).
func (m *GatewayAuthManager) loginWithDeviceCode(ctx context.Context, onPrompt func(GatewayDeviceCodePrompt), browserFallback func(string), failureMessage string) error {
	if strings.TrimSpace(m.config.DeviceAuthorizationURL) == "" {
		return errors.New("The configured gateway does not specify gateway_oauth.device_authorization_url")
	}
	if !m.beginLoginAttempt() {
		return ErrGatewayLoginInProgress
	}
	defer m.endLoginAttempt()
	if ctx == nil {
		ctx = context.Background()
	}
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusStarted}, "")
	m.mu.Lock()
	defer m.mu.Unlock()
	accessToken, err := m.authorizeDevice(ctx, onPrompt)
	// Only an issuer that rejects the device grant itself is recoverable, and the
	// retry runs before the failure is mapped so the cause is still recognizable.
	// The browser sign-in runs under the same reservation and cache lock.
	if err != nil && browserFallback != nil && errors.Is(err, ErrGatewayDeviceGrantUnsupported) {
		accessToken, err = m.authorizeWithURL(ctx, browserFallback)
	}
	if err != nil {
		err = gatewaySignInFailure(ctx, err, failureMessage)
		m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusFailed, Message: err.Error()}, "")
		return err
	}
	m.publishStatus(GatewayAuthStatus{Kind: GatewayAuthStatusSucceeded}, accessToken)
	return nil
}

// authorizeDevice requests a device code, hands the prompt to the caller, polls
// for approval and persists the resulting grant.
func (m *GatewayAuthManager) authorizeDevice(ctx context.Context, onPrompt func(GatewayDeviceCodePrompt)) (string, error) {
	authorization, err := m.requestDeviceAuthorization(ctx)
	if err != nil {
		return "", err
	}
	// A short code that carries control characters must never reach the display.
	if strings.ContainsFunc(authorization.UserCode, unicode.IsControl) {
		return "", ErrGatewayDeviceInvalidUserCode
	}
	verification, err := validateGatewayDeviceVerificationURL(authorization.VerificationURI)
	if err != nil {
		return "", err
	}
	complete := ""
	if strings.TrimSpace(authorization.VerificationURIComplete) != "" {
		if candidate, completeErr := validateGatewayDeviceVerificationURL(authorization.VerificationURIComplete); completeErr == nil {
			complete = candidate
		}
	}
	if onPrompt != nil {
		onPrompt(GatewayDeviceCodePrompt{
			VerificationURL:         verification,
			VerificationURLComplete: complete,
			UserCode:                strings.TrimSpace(authorization.UserCode),
		})
	}
	response, err := m.pollDeviceToken(ctx, authorization)
	if err != nil {
		return "", err
	}
	lock, err := lockGatewayCredentials(m.codexHome)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.release() }()
	stored, err := m.loadToken()
	if err != nil {
		return "", err
	}
	m.setCachedToken(stored)
	pending, err := response.intoStored(nil)
	if err != nil {
		return "", err
	}
	m.cache.pending = &pending
	return m.persistPending()
}

// requestDeviceAuthorization posts the device authorization request.
func (m *GatewayAuthManager) requestDeviceAuthorization(ctx context.Context) (gatewayDeviceAuthorization, error) {
	endpoint := strings.TrimSpace(m.config.DeviceAuthorizationURL)
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return gatewayDeviceAuthorization{}, errors.New("Invalid device authorization URL")
	}
	form := url.Values{}
	form.Set("client_id", m.config.ClientID)
	if scope := strings.Join(m.config.Scopes, " "); strings.TrimSpace(scope) != "" {
		form.Set("scope", scope)
	}
	// The configured OAuth resource binds the grant to that audience on both the
	// authorization and token requests (Rust #62079 device authorization).
	if resource := strings.TrimSpace(m.config.Resource); resource != "" {
		form.Set("resource", resource)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := m.client.Do(request)
	if err != nil {
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, gatewayDeviceResponseLimitBytes))
	if err != nil {
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		// Only a client rejection of the device grant can warrant a browser
		// fallback, so every other failure keeps the opaque message.
		if gatewayDeviceGrantRejected(response.StatusCode, gatewayDeviceErrorCodeInBody(body)) {
			return gatewayDeviceAuthorization{}, ErrGatewayDeviceGrantUnsupported
		}
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	var authorization gatewayDeviceAuthorization
	if err := json.Unmarshal(body, &authorization); err != nil {
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	if strings.TrimSpace(authorization.DeviceCode) == "" || strings.TrimSpace(authorization.UserCode) == "" || strings.TrimSpace(authorization.VerificationURI) == "" {
		return gatewayDeviceAuthorization{}, errors.New("Device authorization request failed")
	}
	return authorization, nil
}

// pollDeviceToken polls the token endpoint until approval, denial or expiry.
func (m *GatewayAuthManager) pollDeviceToken(ctx context.Context, authorization gatewayDeviceAuthorization) (gatewayTokenResponse, error) {
	interval := time.Duration(authorization.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(authorization.ExpiresIn) * time.Second)
	if authorization.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}
	for {
		if time.Now().After(deadline) {
			return gatewayTokenResponse{}, ErrGatewayDeviceCodeExpired
		}
		var response gatewayTokenResponse
		parameters := [][2]string{
			{"grant_type", "urn:ietf:params:oauth:grant-type:device_code"},
			{"client_id", m.config.ClientID},
			{"device_code", authorization.DeviceCode},
		}
		if resource := strings.TrimSpace(m.config.Resource); resource != "" {
			parameters = append(parameters, [2]string{"resource", resource})
		}
		err := m.oauth().exchange(ctx, parameters, []string{authorization.DeviceCode}, &response)
		if err == nil {
			return response, nil
		}
		if ctx.Err() != nil {
			return gatewayTokenResponse{}, ctx.Err()
		}
		switch code := gatewayDeviceErrorCode(err); code {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return gatewayTokenResponse{}, ErrGatewayDeviceCodeDenied
		case "expired_token":
			return gatewayTokenResponse{}, ErrGatewayDeviceCodeExpired
		case "unsupported_grant_type", "unauthorized_client":
			if gatewayDeviceGrantRejected(gatewayDeviceErrorStatus(err), code) {
				return gatewayTokenResponse{}, ErrGatewayDeviceGrantUnsupported
			}
			return gatewayTokenResponse{}, errors.New("Device authorization failed")
		default:
			return gatewayTokenResponse{}, errors.New("Device authorization failed")
		}
		select {
		case <-ctx.Done():
			return gatewayTokenResponse{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// gatewayDeviceErrorCode returns the issuer's error code without exposing the
// rest of the response.
func gatewayDeviceErrorCode(err error) string {
	var typed *oauthError
	if !errors.As(err, &typed) || typed.rejection == nil {
		return ""
	}
	return strings.TrimSpace(typed.rejection.errorCode)
}

// gatewayDeviceErrorStatus returns the issuer's HTTP status for a rejected token
// request.
func gatewayDeviceErrorStatus(err error) int {
	var typed *oauthError
	if !errors.As(err, &typed) || typed.rejection == nil {
		return 0
	}
	return typed.rejection.statusCode
}

// gatewayDeviceErrorCodeInBody returns the OAuth error code an error body names.
func gatewayDeviceErrorCodeInBody(body []byte) string {
	var rejection struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &rejection); err != nil {
		return ""
	}
	return strings.TrimSpace(rejection.Error)
}

// gatewayDeviceGrantRejected reports a client rejection of the device grant
// itself, which is the only device failure a browser sign-in may recover from.
// Rust #66372 keeps an OAuth error body only for 200/400/401/403, so a server
// error never counts as a grant rejection however it is worded.
func gatewayDeviceGrantRejected(statusCode int, errorCode string) bool {
	switch statusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
	default:
		return false
	}
	switch strings.TrimSpace(errorCode) {
	case "unsupported_grant_type", "unauthorized_client":
		return true
	default:
		return false
	}
}

// validateGatewayDeviceVerificationURL accepts https targets and http targets
// on the loopback interface only.
func validateGatewayDeviceVerificationURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if _, err := validateOAuthEndpoint(trimmed, "device verification URL"); err != nil {
		return "", ErrGatewayDeviceVerificationURL
	}
	return trimmed, nil
}
