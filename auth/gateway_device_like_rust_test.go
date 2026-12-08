package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Rust #59822: device sign-in presents the verification URL and code, polls
// while the issuer reports authorization_pending, and persists the grant.
func TestGatewayAuthManagerLoginWithDeviceCodeLikeRust(t *testing.T) {
	var tokenPolls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/device":
			_ = request.ParseForm()
			if request.Form.Get("client_id") != "client-1" {
				t.Errorf("device client_id = %q", request.Form.Get("client_id"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "device-1",
				"user_code":        "ABCD-1234",
				"verification_uri": server.URL + "/activate",
				"expires_in":       30,
				"interval":         1,
			})
		case "/token":
			_ = request.ParseForm()
			if request.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
				request.Form.Get("device_code") != "device-1" {
				t.Errorf("token form = %v", request.Form)
			}
			if tokenPolls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"device-token","token_type":"bearer","expires_in":3600,"refresh_token":"device-refresh"}`))
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	manager := NewGatewayAuthManager(GatewayAuthConfig{
		DeviceAuthorizationURL: server.URL + "/device",
		TokenURL:               server.URL + "/token",
		ClientID:               "client-1",
		CredentialsStore:       "file",
	}, t.TempDir(), server.Client(), newGatewayTestStore())
	var prompt GatewayDeviceCodePrompt
	if err := manager.LoginWithDeviceCode(context.Background(), func(value GatewayDeviceCodePrompt) {
		prompt = value
	}); err != nil {
		t.Fatalf("LoginWithDeviceCode() error = %v", err)
	}
	if prompt.UserCode != "ABCD-1234" || !strings.HasSuffix(prompt.VerificationURL, "/activate") {
		t.Fatalf("prompt = %#v", prompt)
	}
	if status, err := manager.Status(); err != nil || status.Kind != GatewayAuthStatusSucceeded {
		t.Fatalf("status = %#v, %v", status, err)
	}
	if tokenPolls.Load() != 2 {
		t.Fatalf("token polls = %d, want one pending poll then success", tokenPolls.Load())
	}
	token, err := manager.ResolveAccessTokenWithoutLogin(context.Background())
	if err != nil || token != "device-token" {
		t.Fatalf("stored token = %q, %v", token, err)
	}
}

// Rust #59822: denied and expired codes stop polling with a stable message.
func TestGatewayAuthManagerLoginWithDeviceCodeReportsDenialLikeRust(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/device":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "device-2",
				"user_code":        "DENY-0001",
				"verification_uri": server.URL + "/activate",
				"expires_in":       30,
				"interval":         1,
			})
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"access_denied"}`))
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	manager := NewGatewayAuthManager(GatewayAuthConfig{
		DeviceAuthorizationURL: server.URL + "/device",
		TokenURL:               server.URL + "/token",
		ClientID:               "client-1",
		CredentialsStore:       "file",
	}, t.TempDir(), server.Client(), newGatewayTestStore())
	err := manager.LoginWithDeviceCode(context.Background(), nil)
	if !errors.Is(err, ErrGatewayDeviceCodeDenied) {
		t.Fatalf("LoginWithDeviceCode() error = %v, want denied", err)
	}
}

// Rust #66372: a short code that carries terminal controls is rejected before
// it can reach the display.
func TestGatewayDeviceRejectsControlCharactersLikeRust(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code":      "device-3",
			"user_code":        "AB\x1b[2JCD",
			"verification_uri": server.URL + "/activate",
			"expires_in":       30,
			"interval":         1,
		})
	}))
	defer server.Close()
	manager := NewGatewayAuthManager(GatewayAuthConfig{
		DeviceAuthorizationURL: server.URL + "/device",
		TokenURL:               server.URL + "/token",
		ClientID:               "client-1",
		CredentialsStore:       "file",
	}, t.TempDir(), server.Client(), newGatewayTestStore())
	err := manager.LoginWithDeviceCode(context.Background(), func(GatewayDeviceCodePrompt) {
		t.Error("an unsafe code must never be shown")
	})
	if !errors.Is(err, ErrGatewayDeviceInvalidUserCode) {
		t.Fatalf("LoginWithDeviceCode() = %v, want the invalid user code", err)
	}
}

// Rust #66372: only an issuer rejection of the device grant itself may fall back
// to a browser sign-in, and only when the caller opted in.
func TestGatewayDeviceBrowserFallbackRequiresOptInLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		status     int
		code       string
		fallback   bool
		wantSigned bool
	}{
		{name: "unsupported grant type", status: http.StatusBadRequest, code: "unsupported_grant_type", fallback: true, wantSigned: true},
		{name: "unauthorized client", status: http.StatusBadRequest, code: "unauthorized_client", fallback: true, wantSigned: true},
		{name: "no opt in", status: http.StatusBadRequest, code: "unauthorized_client", fallback: false},
		{name: "other rejection", status: http.StatusBadRequest, code: "access_denied", fallback: true},
		{name: "server error", status: http.StatusServiceUnavailable, code: "unsupported_grant_type", fallback: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var tokenRequests atomic.Int32
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch request.URL.Path {
				case "/device":
					w.WriteHeader(testCase.status)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": testCase.code})
				case "/token":
					_ = request.ParseForm()
					tokenRequests.Add(1)
					if request.Form.Get("grant_type") != "authorization_code" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":"unsupported_grant_type"}`))
						return
					}
					_, _ = w.Write([]byte(`{"access_token":"browser-token","token_type":"bearer","expires_in":3600,"refresh_token":"browser-refresh"}`))
				default:
					http.NotFound(w, request)
				}
			}))
			defer server.Close()
			manager := NewGatewayAuthManager(GatewayAuthConfig{
				AuthorizationURL:       server.URL + "/authorize",
				DeviceAuthorizationURL: server.URL + "/device",
				TokenURL:               server.URL + "/token",
				ClientID:               "client-1",
				CredentialsStore:       "file",
			}, t.TempDir(), server.Client(), newGatewayTestStore())
			attempt, err := manager.LoginIfRequired()
			if err != nil || attempt == nil {
				t.Fatalf("LoginIfRequired() = %v, %v", attempt, err)
			}
			defer func() { _ = attempt.Close() }()
			var fallback func(string)
			if testCase.fallback {
				fallback = func(authorizationURL string) {
					parsed, err := url.Parse(authorizationURL)
					if err != nil {
						t.Errorf("parse authorization url: %v", err)
						return
					}
					go func() {
						response, err := http.Get(parsed.Query().Get("redirect_uri") + "?code=browser-code&state=" + url.QueryEscape(parsed.Query().Get("state")))
						if err == nil {
							_, _ = io.ReadAll(response.Body)
							_ = response.Body.Close()
						}
					}()
				}
			}
			err = attempt.LoginWithDeviceCode(context.Background(), func(GatewayDeviceCodePrompt) {
				t.Error("an unexpected code was shown")
			}, fallback, GatewayLoginFailureMessage)
			if (err == nil) != testCase.wantSigned {
				t.Fatalf("LoginWithDeviceCode() = %v, want signed in = %v", err, testCase.wantSigned)
			}
			if testCase.wantSigned && tokenRequests.Load() != 1 {
				t.Fatalf("token requests = %d, want the browser grant", tokenRequests.Load())
			}
		})
	}
}

// Rust #59822: a non-loopback plain-HTTP verification URL is rejected.
func TestGatewayDeviceVerificationURLRejectsInsecureTargetsLikeRust(t *testing.T) {
	if _, err := validateGatewayDeviceVerificationURL("http://example.com/activate"); !errors.Is(err, ErrGatewayDeviceVerificationURL) {
		t.Fatalf("insecure URL error = %v", err)
	}
	if got, err := validateGatewayDeviceVerificationURL("https://issuer.example.com/activate"); err != nil || got == "" {
		t.Fatalf("https URL = %q, %v", got, err)
	}
	if got, err := validateGatewayDeviceVerificationURL("http://127.0.0.1:9000/activate"); err != nil || got == "" {
		t.Fatalf("loopback URL = %q, %v", got, err)
	}
}
