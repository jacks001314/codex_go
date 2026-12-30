package model

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"codex_go/auth"
)

func namedGatewaySettings(clientID string, header string) *GatewayOAuthSettings {
	return &GatewayOAuthSettings{
		AuthorizationURL: "https://issuer.example/authorize",
		TokenURL:         "https://issuer.example/token",
		ClientID:         clientID,
		CredentialsStore: "file",
		Delivery:         GatewayOAuthDelivery{Kind: "header", Name: header},
	}
}

func TestGatewayNamedConfigParsesAndSerializesLikeRust(t *testing.T) {
	values, err := ConfiguredProviderMap(map[string]any{"gateway": map[string]any{
		"name":     "Gateway",
		"base_url": "https://gateway.example/v1",
		"gateway_oauth": map[string]any{
			"gateway_sso": map[string]any{
				"authorization_url": "https://issuer.example/authorize",
				"token_url":         "https://issuer.example/token",
				"client_id":         "sso",
				"credentials_store": "file",
				"delivery":          map[string]any{"kind": "header", "name": "X-Gateway-SSO"},
			},
			"backend": map[string]any{
				"authorization_url": "https://issuer.example/authorize",
				"token_url":         "https://issuer.example/token",
				"client_id":         "backend",
				"credentials_store": "file",
				"delivery":          map[string]any{"kind": "header", "name": "X-Gateway-Backend"},
			},
		},
	}})
	if err != nil {
		t.Fatalf("ConfiguredProviderMap error = %v", err)
	}
	info := values["gateway"]
	if info.GatewayOAuth == nil || !info.GatewayOAuth.IsNamed() {
		t.Fatalf("gateway oauth = %#v, want named config", info.GatewayOAuth)
	}
	if info.GatewayOAuth.GatewayOAuthGatewaySSO() == nil || info.GatewayOAuth.GatewayOAuthGatewaySSO().ClientID != "sso" {
		t.Fatalf("gateway_sso = %#v", info.GatewayOAuth.GatewayOAuthGatewaySSO())
	}
	encoded, err := json.Marshal(info.GatewayOAuth)
	if err != nil {
		t.Fatalf("Marshal error = %v", err)
	}
	var decoded map[string]map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("named JSON = %s, error = %v", encoded, err)
	}
	if _, hasNamedWrapper := decoded["named"]; hasNamedWrapper {
		t.Fatalf("named JSON used named wrapper: %s", encoded)
	}
	if decoded["gateway_sso"]["client_id"] != "sso" || decoded["backend"]["client_id"] != "backend" {
		t.Fatalf("named JSON = %s", encoded)
	}
	identityA := ModelsCatalogIdentity(&info, nil, nil, "")
	reordered := info
	reordered.GatewayOAuth = &GatewayOAuthConfig{Named: map[string]*GatewayOAuthSettings{
		"backend":     namedGatewaySettings("backend", "X-Gateway-Backend"),
		"gateway_sso": namedGatewaySettings("sso", "X-Gateway-SSO"),
	}}
	if info.GatewayOAuth.Named["gateway_sso"].AuthorizationURL != reordered.GatewayOAuth.Named["gateway_sso"].AuthorizationURL {
		t.Fatal("fixture mismatch")
	}
	if identityB := ModelsCatalogIdentity(&reordered, nil, nil, ""); identityB != identityA {
		t.Fatal("named OAuth serialization must be stable across map insertion order")
	}
}

func TestGatewayNamedValidationAndOrderingLikeRust(t *testing.T) {
	provider := ProviderInfo{
		Name:    "Gateway",
		BaseURL: "https://gateway.example/v1",
		GatewayOAuth: &GatewayOAuthConfig{Named: map[string]*GatewayOAuthSettings{
			"z":           namedGatewaySettings("z", "X-Z"),
			"gateway_sso": namedGatewaySettings("sso", "X-SSO"),
			"a":           namedGatewaySettings("a", "X-A"),
		}},
	}
	if err := provider.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	runtimeManager, err := NewGatewayAuthManagerForConfig(provider.GatewayOAuth, t.TempDir())
	if err != nil {
		t.Fatalf("NewGatewayAuthManagerForConfig error = %v", err)
	}
	sessions := runtimeManager.OAuthSessions()
	if len(sessions) != 3 {
		t.Fatalf("sessions = %d, want 3", len(sessions))
	}
	wantOrder := []string{"sso", "a", "z"}
	for i, session := range sessions {
		if session.Config().ClientID != wantOrder[i] {
			t.Fatalf("session[%d] client = %q, want %q", i, session.Config().ClientID, wantOrder[i])
		}
	}
	collision := provider
	collision.GatewayOAuth = &GatewayOAuthConfig{Named: map[string]*GatewayOAuthSettings{
		"a": namedGatewaySettings("a", "X-Same"),
		"b": namedGatewaySettings("b", "X-Same"),
	}}
	if err := collision.Validate(); err == nil || !strings.Contains(err.Error(), "Multiple credentials use") {
		t.Fatalf("header collision error = %v", err)
	}
	gcp := provider
	gcp.Name = GCPProviderName
	if err := gcp.Validate(); err == nil || !strings.Contains(err.Error(), "Named gateway sign-ins") {
		t.Fatalf("GCP named error = %v", err)
	}
	shared := provider
	first := namedGatewaySettings("same", "X-First")
	second := namedGatewaySettings("same", "X-Second")
	port := uint16(1455)
	second.RedirectPort = &port
	shared.GatewayOAuth = &GatewayOAuthConfig{Named: map[string]*GatewayOAuthSettings{"a": first, "b": second}}
	if err := shared.Validate(); err == nil || !strings.Contains(err.Error(), "same redirect_port and device_authorization_url") {
		t.Fatalf("shared grant flow error = %v", err)
	}
}

func TestGatewayNamedSharedGrantMergesDeliveriesAndUsageOnlySSO(t *testing.T) {
	home := t.TempDir()
	// Seed one file-backed grant for the shared client.
	storeDir := filepath.Join(home, "secrets")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		t.Fatalf("mkdir error = %v", err)
	}
	first := namedGatewaySettings("shared", "X-First")
	second := namedGatewaySettings("shared", "X-Second")
	provider := ProviderInfo{
		Name:    "Gateway",
		BaseURL: "https://gateway.example/v1",
		GatewayOAuth: &GatewayOAuthConfig{Named: map[string]*GatewayOAuthSettings{
			"gateway_sso": first,
			"backend":     second,
		}},
	}
	manager, err := NewGatewayAuthManagerForConfig(provider.GatewayOAuth, home)
	if err != nil {
		t.Fatalf("NewGatewayAuthManagerForConfig error = %v", err)
	}
	sessions := manager.OAuthSessions()
	if len(sessions) != 1 {
		t.Fatalf("shared grant sessions = %d, want 1", len(sessions))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	headers, err := manager.ResolveHeaders(ctx)
	if err == nil || headers != nil {
		t.Fatalf("canceled resolve = %#v, %v", headers, err)
	}
	if !errors.Is(err, auth.ErrGatewayLoginRequired) && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "Gateway OAuth authentication failed") {
		t.Fatalf("canceled resolve error = %v", err)
	}
	// Usage provider keeps only gateway_sso.
	usage := provider.GatewayOAuth.ForUsage(&provider)
	if usage == nil || usage.GatewayOAuth == nil || usage.GatewayOAuth.IsNamed() {
		t.Fatalf("usage provider = %#v", usage)
	}
	if usage.GatewayOAuth.ClientID != "shared" || usage.GatewayOAuth.Delivery.Name != "X-First" {
		t.Fatalf("usage oauth = %#v", usage.GatewayOAuth)
	}
	if usage.EnvKey != "" || usage.HTTPHeaders != nil {
		t.Fatal("usage provider retained unrelated primary headers")
	}
}

func TestGatewayOAuthConfigRejectsMixedExportDeterministically(t *testing.T) {
	for i := 0; i < 50; i++ {
		_, err := gatewayOAuthConfigFromConfig(map[string]any{
			"credential_export": map[string]any{"command": "cmd"},
			"delivery":          map[string]any{"kind": "header", "name": "X-Gateway"},
			"client_id":         "client",
		})
		if err == nil || !strings.Contains(err.Error(), "choose one gateway credential source") {
			t.Fatalf("mixed export error = %v", err)
		}
	}
	keys := make([]string, 0, 3)
	for k := range map[string]bool{"z": true, "a": true, "m": true} {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "a,m,z" {
		t.Fatal("unexpected sort")
	}
}

func TestDecodeCurrentUserSpendLikeRust(t *testing.T) {
	cases := []struct {
		name, used, limit string
		reached           bool
		wantLimit         string
		wantPct           *int32
	}{
		{"capped", "78.42", `{"amount":"100.00","unit":"usd"}`, false, "100.00", int32Ptr(78)},
		{"rounded", "74.60", `{"amount":"100.00","unit":"usd"}`, false, "100.00", int32Ptr(75)},
		{"near", "8.95", `{"amount":"10.00","unit":"usd"}`, false, "10.00", int32Ptr(90)},
		{"uncapped", "70.00", `null`, false, "", nil},
		{"over", "101.99", `{"amount":"100.00","unit":"usd"}`, true, "100.00", int32Ptr(100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(strings.Replace(strings.Replace(strings.Replace(
				`{"reached":REACHED,"usage_periods":[{"period":"month","period_start":1793491200,"period_end":1796083200,"current_usage_amount":{"amount":"USED","unit":"usd"},"effective_usage_limit":LIMIT}]}`,
				"REACHED", boolText(tc.reached), 1), "USED", tc.used, 1), "LIMIT", tc.limit, 1))
			spend, ok := DecodeCurrentUserSpend(raw)
			if !ok {
				t.Fatalf("DecodeCurrentUserSpend(%s) failed", raw)
			}
			if spend.UsedUSD != tc.used || spend.LimitUSD != tc.wantLimit || spend.Reached != tc.reached {
				t.Fatalf("spend = %+v", spend)
			}
			if (spend.UsedPercent == nil) != (tc.wantPct == nil) || (spend.UsedPercent != nil && *spend.UsedPercent != *tc.wantPct) {
				got := int32(-1)
				if spend.UsedPercent != nil {
					got = *spend.UsedPercent
				}
				want := int32(-1)
				if tc.wantPct != nil {
					want = *tc.wantPct
				}
				t.Fatalf("percent = %d, want %d", got, want)
			}
		})
	}
	bad := []string{
		`{"reached":false,"usage_periods":[]}`,
		`{"reached":false,"usage_periods":[{"period":"day","period_start":1,"period_end":2,"current_usage_amount":{"amount":"1.00","unit":"usd"},"effective_usage_limit":null}]}`,
		`{"reached":false,"usage_periods":[{"period":"month","period_start":1,"period_end":2,"current_usage_amount":{"amount":"-1.00","unit":"usd"},"effective_usage_limit":null}]}`,
		`{"reached":false,"usage_periods":[{"period":"month","period_start":1,"period_end":2,"current_usage_amount":{"amount":"1.0","unit":"usd"},"effective_usage_limit":null}]}`,
		`{"reached":false,"usage_periods":[{"period":"month","period_start":1,"period_end":2,"current_usage_amount":{"amount":"1.00","unit":"usd"}}]}`,
		`{"reached":false,"usage_periods":[{"period":"month","period_start":-9223372036854775808,"period_end":0,"current_usage_amount":{"amount":"1.00","unit":"usd"},"effective_usage_limit":null}]}`,
	}
	for _, raw := range bad {
		if _, ok := DecodeCurrentUserSpend([]byte(raw)); ok {
			t.Fatalf("accepted malformed usage %s", raw)
		}
	}
}

func int32Ptr(v int32) *int32 { return &v }
func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
