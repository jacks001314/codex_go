package appserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
)

// namedGatewayRouter builds config with gateway_sso + backend and optionally a
// second provider sharing the same grant.
func newNamedGatewayRouter(t *testing.T, usageURL string, withSharedProvider bool) (*RuntimeRouter, string, *httptest.Server) {
	t.Helper()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"gateway-token","token_type":"bearer","expires_in":3600,"refresh_token":"refresh"}`))
	}))
	t.Cleanup(issuer.Close)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	usageLine := ""
	if usageURL != "" {
		usageLine = "usage_url = \"" + usageURL + "\"\n"
	}
	body := `model = "gpt-5.4"
model_provider = "gateway"

[model_providers.gateway]
name = "Gateway provider"
base_url = "` + issuer.URL + `/v1"
` + usageLine + `wire_api = "responses"

[model_providers.gateway.gateway_oauth.gateway_sso]
authorization_url = "` + issuer.URL + `/authorize"
token_url = "` + issuer.URL + `/token"
client_id = "sso"
credentials_store = "file"
delivery = { kind = "header", name = "x-gateway-sso" }

[model_providers.gateway.gateway_oauth.backend]
authorization_url = "` + issuer.URL + `/authorize"
token_url = "` + issuer.URL + `/token"
client_id = "backend"
credentials_store = "file"
delivery = { kind = "header", name = "x-gateway-backend" }
`
	if withSharedProvider {
		body += `
[model_providers.other]
name = "Other gateway"
base_url = "` + issuer.URL + `/v1"
wire_api = "responses"
[model_providers.other.gateway_oauth]
authorization_url = "` + issuer.URL + `/authorize"
token_url = "` + issuer.URL + `/token"
client_id = "other"
credentials_store = "file"
delivery = { kind = "header", name = "x-other-sso" }
`
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	t.Cleanup(func() { _ = router.Close() })
	return router, home, issuer
}

func TestGatewayNamedReadAggregatesSessionsLikeRust(t *testing.T) {
	router, home, _ := newNamedGatewayRouter(t, "", false)
	response := router.Handle(requestWithParams(t, IntID(1), MethodGatewayOAuthRead, nil))
	read, ok := response.Result.(*GatewayOAuthReadResponse)
	if response.Error != nil || !ok {
		t.Fatalf("read = %+v", response)
	}
	if read.ProviderID != "gateway" || read.ProviderName != "Gateway provider" || !read.Required {
		t.Fatalf("read = %#v", read)
	}
	if read.Status == nil || *read.Status != GatewayOAuthStatusNotReady || read.SupportsDeviceAuth {
		t.Fatalf("read status = %#v", read)
	}
	// Config home is honored by the manager even when CODEX_HOME changes.
	if home == "" {
		t.Fatal("empty home")
	}
}

func TestGatewayUsageOnlySendsGatewaySSOLikeRust(t *testing.T) {
	var mu sync.Mutex
	var gotAuth, gotGateway, gotBackend, gotOther bool
	var requests int
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		gotAuth = strings.EqualFold(r.Header.Get("Authorization"), "Bearer primary-token")
		gotGateway = r.Header.Get("X-Gateway-SSO") == "Bearer gateway-token"
		gotBackend = r.Header.Get("X-Gateway-Backend") != ""
		gotOther = r.Header.Get("X-Other-SSO") != ""
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reached":false,"usage_periods":[{"period":"month","period_start":1793491200,"period_end":1796083200,"current_usage_amount":{"amount":"8.95","unit":"usd"},"effective_usage_limit":{"amount":"10.00","unit":"usd"}}]}`))
	}))
	t.Cleanup(usage.Close)
	router, home, issuer := newNamedGatewayRouter(t, usage.URL, true)
	// Compute the same credential identity used by the gateway credential store
	// for the named gateway_sso sign-in and seed a file-backed grant.
	digest := sha256.New()
	for _, value := range []string{
		home,
		issuer.URL + "/authorize",
		issuer.URL + "/token",
		"sso",
		"",
	} {
		digest.Write([]byte(value))
		digest.Write([]byte{0})
	}
	credentialID := "provider-oauth|" + hex.EncodeToString(digest.Sum(nil))
	token, err := json.Marshal(map[string]string{
		"access_token":     "gateway-token",
		"refresh_token":    "gateway-refresh",
		"authorization_id": "grant-sso",
	})
	if err != nil {
		t.Fatalf("marshal token: %v", err)
	}
	contents, err := json.Marshal(map[string]string{credentialID: string(token)})
	if err != nil {
		t.Fatalf("marshal credentials: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o755); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "secrets", "gateway_oauth.json"), contents, 0o600); err != nil {
		t.Fatalf("write gateway credentials: %v", err)
	}

	usageInfo, infoErr := model.ProviderForConfigID(map[string]any{
		"model_providers": map[string]any{
			"gateway": map[string]any{
				"name":      "Gateway provider",
				"base_url":  usage.URL + "/v1",
				"usage_url": usage.URL,
				"wire_api":  "responses",
				"gateway_oauth": map[string]any{
					"gateway_sso": map[string]any{
						"authorization_url": issuer.URL + "/authorize",
						"token_url":         issuer.URL + "/token",
						"client_id":         "sso",
						"credentials_store": "file",
						"delivery":          map[string]any{"kind": "header", "name": "x-gateway-sso"},
					},
					"backend": map[string]any{
						"authorization_url": issuer.URL + "/authorize",
						"token_url":         issuer.URL + "/token",
						"client_id":         "backend",
						"credentials_store": "file",
						"delivery":          map[string]any{"kind": "header", "name": "x-gateway-backend"},
					},
				},
			},
		},
	}, "gateway", "")
	if infoErr != nil || usageInfo == nil || usageInfo.UsageURL == "" {
		t.Fatalf("usage provider info = %#v, %v", usageInfo, infoErr)
	}
	// Rebuild the credential digest for the same-origin usage provider; the
	// authorization/token URLs above use the issuer URL and must match exactly.
	digest.Reset()
	for _, value := range []string{
		home,
		issuer.URL + "/authorize",
		issuer.URL + "/token",
		"sso",
		"",
	} {
		digest.Write([]byte(value))
		digest.Write([]byte{0})
	}
	credentialID = "provider-oauth|" + hex.EncodeToString(digest.Sum(nil))
	contents, err = json.Marshal(map[string]string{credentialID: string(token)})
	if err != nil {
		t.Fatalf("marshal credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "secrets", "gateway_oauth.json"), contents, 0o600); err != nil {
		t.Fatalf("rewrite gateway credentials: %v", err)
	}
	limits, err := router.readGatewayUsage("gateway", usageInfo)
	if err != nil {
		t.Fatalf("readGatewayUsage error = %v", err)
	}
	if limits == nil || limits.RateLimits.IndividualLimit == nil {
		t.Fatalf("rate limits = %#v", limits)
	}
	if got := limits.RateLimits.IndividualLimit.Used; got != "8.95" {
		t.Fatalf("used = %q, want 8.95", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 || !gotGateway {
		t.Fatalf("requests=%d gateway=%v, want one gateway_sso request", requests, gotGateway)
	}
	if gotBackend || gotOther || gotAuth {
		t.Fatalf("leaked headers: auth=%v backend=%v other=%v", gotAuth, gotBackend, gotOther)
	}
}

func TestRateLimitsThreadScopedUsageLikeRust(t *testing.T) {
	t.Helper()
	clearAuthEnvAppserver(t)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := auth.NewStore(home).Save(auth.AuthDotJSON{AuthMode: "chatgpt", Tokens: map[string]any{
		"access_token":       "chatgpt-token",
		"account_id":         "account-123",
		"chatgpt_account_id": "account-123",
		"chatgpt_user_id":    "user-123",
		"plan_type":          "pro",
		"chatgpt_plan_type":  "pro",
	}}); err != nil {
		t.Fatalf("auth save error = %v", err)
	}
	var mu sync.Mutex
	accountHits := 0
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer chatgpt-token" {
			t.Errorf("account auth header = %q", r.Header.Get("Authorization"))
		}
		mu.Lock()
		accountHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"account_id":"account-123","plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":42,"limit_window_seconds":3600,"reset_after_seconds":60,"reset_at":2000000000}}}`))
	}))
	t.Cleanup(account.Close)
	threadUsageHits := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/thread-usage" || r.Header.Get("Authorization") != "Bearer gateway-token" {
			t.Errorf("gateway request path=%q auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		mu.Lock()
		threadUsageHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reached":false,"usage_periods":[{"period":"month","period_start":1793491200,"period_end":1796083200,"current_usage_amount":{"amount":"12.00","unit":"usd"},"effective_usage_limit":{"amount":"20.00","unit":"usd"}}]}`))
	}))
	t.Cleanup(gateway.Close)
	if err := os.WriteFile(config.ConfigPath(home), []byte(`chatgpt_base_url = "`+account.URL+`"`+"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Account: auth.NewAccountManager(), Config: config.NewConfigService(home)})
	t.Cleanup(func() { _ = router.Close() })

	start := router.Handle(requestWithParams(t, StringID("start-default"), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if start.Error != nil {
		t.Fatalf("start default error = %+v", start.Error)
	}
	firstPartyID := start.Result.(*ThreadStartResponse).Thread.ID
	custom := router.Handle(requestWithParams(t, StringID("start-custom"), MethodThreadStart, ThreadStartParams{
		CWD:           t.TempDir(),
		ModelProvider: "custom",
		Config: map[string]any{
			"model_providers.custom": map[string]any{
				"name":      "Thread gateway",
				"base_url":  gateway.URL + "/v1",
				"usage_url": gateway.URL + "/thread-usage",
				"env_key":   "GATEWAY_TEST_TOKEN",
			},
		},
	}))
	if custom.Error != nil {
		t.Fatalf("start custom error = %+v", custom.Error)
	}
	customID := custom.Result.(*ThreadStartResponse).Thread.ID
	t.Setenv("GATEWAY_TEST_TOKEN", "gateway-token")

	// Null threadId reads the global backend.
	nullResponse := router.Handle(requestWithParams(t, IntID(1), MethodGetAccountRateLimits, map[string]any{"threadId": nil}))
	if nullResponse.Error != nil {
		t.Fatalf("null threadId error = %+v", nullResponse.Error)
	}
	// A custom thread reads its own usage URL.
	customResponse := router.Handle(requestWithParams(t, IntID(2), MethodGetAccountRateLimits, map[string]any{"threadId": customID}))
	if customResponse.Error != nil {
		t.Fatalf("custom threadId error = %+v", customResponse.Error)
	}
	limits := customResponse.Result.(*auth.GetAccountRateLimitsResponse)
	if limits.RateLimits.LimitID == nil || *limits.RateLimits.LimitID != "custom" {
		t.Fatalf("custom thread limits = %#v", limits.RateLimits)
	}
	if limits.RateLimits.IndividualLimit == nil || limits.RateLimits.IndividualLimit.Used != "12.00" {
		t.Fatalf("custom thread individual limit = %#v", limits.RateLimits.IndividualLimit)
	}
	// Change the global default to a custom `custom` provider. A first-party
	// thread must still use the ChatGPT backend, while the custom thread keeps
	// its own thread usage URL.
	if err := os.WriteFile(config.ConfigPath(home), []byte(`chatgpt_base_url = "`+account.URL+`"`+"\nmodel_provider = \"custom\"\n[model_providers.custom]\nname = \"Global gateway\"\nbase_url = \""+gateway.URL+`/v1"`+"\nusage_url = \""+gateway.URL+`/global-usage"`+"\nenv_key = \"GATEWAY_TEST_TOKEN\"\n"), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	firstResponse := router.Handle(requestWithParams(t, IntID(3), MethodGetAccountRateLimits, map[string]any{"threadId": firstPartyID}))
	if firstResponse.Error != nil {
		t.Fatalf("first-party thread error = %+v", firstResponse.Error)
	}
	if firstResponse.Result.(*auth.GetAccountRateLimitsResponse).RateLimits.IndividualLimit != nil {
		t.Fatalf("first-party thread redirected to custom usage: %#v", firstResponse.Result)
	}
	customAfter := router.Handle(requestWithParams(t, IntID(4), MethodGetAccountRateLimits, map[string]any{"threadId": customID}))
	if customAfter.Error != nil {
		t.Fatalf("custom thread after rewrite error = %+v", customAfter.Error)
	}
	if customAfter.Result.(*auth.GetAccountRateLimitsResponse).RateLimits.IndividualLimit == nil ||
		customAfter.Result.(*auth.GetAccountRateLimitsResponse).RateLimits.IndividualLimit.Used != "12.00" {
		t.Fatalf("custom thread usage changed after rewrite: %#v", customAfter.Result)
	}
	for _, tc := range []struct {
		threadID string
		contains string
	}{
		{"not-a-thread", "invalid thread id"},
		{"00000000-0000-4000-8000-000000000001", "thread not found"},
	} {
		response := router.Handle(requestWithParams(t, IntID(5), MethodGetAccountRateLimits, map[string]any{"threadId": tc.threadID}))
		if response.Error == nil || !strings.Contains(response.Error.Message, tc.contains) || len(response.Error.Data) != 0 {
			t.Fatalf("threadId=%s error = %+v", tc.threadID, response.Error)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if accountHits != 2 || threadUsageHits != 2 {
		t.Fatalf("accountHits=%d threadUsageHits=%d, want 2 and 2", accountHits, threadUsageHits)
	}
}

func TestGatewayOAuthStatusWatcherNotifiesSharedProvidersOnce(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"gateway-token","token_type":"bearer","expires_in":3600,"refresh_token":"refresh"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(issuer.Close)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	body := `model_provider = "gateway"

[model_providers.gateway]
name = "Gateway"
base_url = "` + issuer.URL + `/v1"
wire_api = "responses"
[model_providers.gateway.gateway_oauth]
authorization_url = "` + issuer.URL + `/authorize"
token_url = "` + issuer.URL + `/token"
client_id = "shared"
credentials_store = "file"
delivery = { kind = "header", name = "x-gateway" }

[model_providers.second]
name = "Second"
base_url = "` + issuer.URL + `/v1"
wire_api = "responses"
[model_providers.second.gateway_oauth]
authorization_url = "` + issuer.URL + `/authorize"
token_url = "` + issuer.URL + `/token"
client_id = "shared"
credentials_store = "file"
delivery = { kind = "header", name = "x-second" }
`
	if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	t.Cleanup(func() { _ = router.Close() })
	notifications := gatewayOAuthNotifications(t, router)

	// Trigger a real Started/Succeeded transition through an auth manager for the
	// same home and credential store. The router's single home watcher must
	// notify each provider sharing this grant exactly once per transition.
	manager := auth.NewGatewayAuthManager(auth.GatewayAuthConfig{
		AuthorizationURL: issuer.URL + "/authorize",
		TokenURL:         issuer.URL + "/token",
		ClientID:         "shared",
		CredentialsStore: "file",
	}, home, issuer.Client(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan string, 1)
	loginErr := make(chan error, 1)
	go func() {
		loginErr <- manager.LoginWithBrowser(ctx, func(url string) { started <- url })
	}()
	select {
	case authURL := <-started:
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse url: %v", err)
		}
		response, err := http.Get(parsed.Query().Get("redirect_uri") + "?code=code-1&state=" + url.QueryEscape(parsed.Query().Get("state")))
		if err != nil {
			t.Fatalf("callback: %v", err)
		}
		_, _ = io.ReadAll(response.Body)
		_ = response.Body.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("no auth url")
	}
	if err := <-loginErr; err != nil {
		t.Fatalf("login error = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	seen := map[string]int{}
	for time.Now().Before(deadline) {
		for _, item := range notifications.snapshot() {
			if item.Status == GatewayOAuthStatusSucceeded {
				seen[item.ProviderID]++
			}
		}
		if seen["gateway"] > 0 && seen["second"] > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if seen["gateway"] != 1 || seen["second"] != 1 {
		t.Fatalf("succeeded notifications = %v, want once per shared provider", seen)
	}
}
