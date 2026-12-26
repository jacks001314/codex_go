package appserver

import (
	"strings"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
	"codex_go/turn"
)

// hostTrustedReviewerConfig builds a managed Guardian policy config for either
// the built-in OpenAI route or a host-trusted custom provider (#70352). The
// custom provider name stays "OpenAI" and requires first-party auth, matching
// the Rust suite's managed route fixture.
func hostTrustedReviewerConfig(t *testing.T, providerID, baseURL, extraPolicy string) *config.Config {
	t.Helper()
	managed := "Workspace policy."
	req := &config.ConfigRequirements{GuardianPolicyConfig: &managed}
	if extraPolicy != "" {
		req.GuardianExtraPolicy = &extraPolicy
	}
	values := map[string]any{"model_provider": providerID}
	if providerID != model.OpenAIProviderID {
		values["model_providers"] = map[string]any{
			providerID: map[string]any{
				"name":                 model.OpenAIProviderName,
				"base_url":             baseURL,
				"requires_openai_auth": true,
			},
		}
	}
	cfg := &config.Config{Values: values, Requirements: req}
	if err := cfg.ApplyGuardianPolicy(&config.GuardianPolicySnapshot{
		Binding:      &config.CloudConfigBundleBinding{},
		Requirements: req,
	}); err != nil {
		t.Fatalf("ApplyGuardianPolicy() error = %v", err)
	}
	return cfg
}

func hostTrustedReviewerRouter(t *testing.T, home string, cfg *config.Config, catalog *managedReviewerCatalog, trustedProviders ...string) *RuntimeRouter {
	t.Helper()
	clearAuthEnvAppserver(t)
	if err := auth.NewStore(home).Save(auth.AuthDotJSON{AuthMode: "headers"}); err != nil {
		t.Fatalf("save headers auth: %v", err)
	}
	trusted := map[string]bool{}
	for _, id := range trustedProviders {
		trusted[id] = true
	}
	router := NewRuntimeRouter(RuntimeServices{
		Account:                         auth.NewAccountManager(),
		Config:                          config.NewConfigService(home),
		Models:                          model.NewModelService(catalog),
		ThreadStatus:                    NewThreadStatusManager(),
		TrustedGuardianCatalogProviders: trusted,
	})
	key, ok := threadModelCatalogKey(cfg)
	if !ok {
		t.Fatal("fixture config produced no thread model catalog key")
	}
	router.threadModelsMu.Lock()
	router.startupModelsKey = key
	router.threadModelsMu.Unlock()
	return router
}

func registerHostTrustedReviewerTurn(t *testing.T, router *RuntimeRouter, cfg *config.Config, providerID, threadID, turnID string) {
	t.Helper()
	if err := router.registerActiveRuntimeTurn(threadID, turnID, func() {}, time.Now().UnixMilli(), &turn.TurnStartParams{
		ThreadID: threadID,
		Model:    managedReviewerParent,
	}); err != nil {
		t.Fatalf("register active turn: %v", err)
	}
	router.updateActiveRuntimeTurnAnalytics(threadID, turnID, "", &appTurnRunConfig{
		Model:       managedReviewerParent,
		ProviderID:  providerID,
		Config:      cfg,
		ModelOrigin: model.ModelOriginProvider,
	})
}

// TestGuardianHostTrustedCatalogRefreshesAndAuthorizesTemplateLikeRust mirrors
// Rust #70352 host_catalog: a host-trusted custom route with a prewarmed/cache
// only catalog performs exactly one live refresh for the session, then
// authorizes the live managed reviewer template. The second lookup reuses the
// completed attempt and live catalog.
func TestGuardianHostTrustedCatalogRefreshesAndAuthorizesTemplateLikeRust(t *testing.T) {
	home := t.TempDir()
	const providerID = "hostcustom"
	cfg := hostTrustedReviewerConfig(t, providerID, "https://hostcustom.test/v1", "Workspace extra.")
	catalog := &managedReviewerCatalog{entries: managedReviewerEntries("", "Live template: {{ tenant_policy_config }}\nExtra: {{ extra_policy }}")}
	router := hostTrustedReviewerRouter(t, home, cfg, catalog, providerID)
	const threadID, turnID = "thread-host-catalog-success", "turn-host-catalog-success"
	registerHostTrustedReviewerTurn(t, router, cfg, providerID, threadID, turnID)

	if _, ok := model.RefreshedModelCatalog(catalog); ok {
		t.Fatal("fixture started with a live catalog; the forced refresh would not be observable")
	}
	plan := router.guardianReviewPlanForTurn(threadID, turnID)
	if got := catalog.refreshCount(); got != 1 {
		t.Fatalf("refresh count = %d, want exactly one live refresh", got)
	}
	if plan.Selection.Model != model.DefaultApprovalReviewPreferredModel {
		t.Fatalf("selection = %#v, want the cached preferred reviewer", plan.Selection)
	}
	if !strings.Contains(plan.Instructions, "Live template: Workspace policy.") ||
		!strings.Contains(plan.Instructions, "Extra: Workspace extra.") {
		t.Fatalf("live managed template did not reach the reviewer: %q", plan.Instructions)
	}
	if strings.Contains(plan.Instructions, "You are judging one planned coding-agent action.") {
		t.Fatalf("verified live template fell back to bundled template: %q", plan.Instructions)
	}

	again := router.guardianReviewPlanForTurn(threadID, turnID)
	if got := catalog.refreshCount(); got != 1 {
		t.Fatalf("refresh count after second lookup = %d, want 1", got)
	}
	if !strings.Contains(again.Instructions, "Live template: Workspace policy.") {
		t.Fatalf("second lookup lost the live template: %q", again.Instructions)
	}
}

// TestGuardianHostTrustedCatalogFailedRefreshKeepsTemplateIneligibleLikeRust
// mirrors Rust #70352 host_fetch_error: the session still attempts exactly one
// refresh even though a cached reviewer exists, and a failed fetch never
// authorizes the cached template. The bundled trusted template is used instead.
func TestGuardianHostTrustedCatalogFailedRefreshKeepsTemplateIneligibleLikeRust(t *testing.T) {
	home := t.TempDir()
	const providerID = "hostcustom"
	cfg := hostTrustedReviewerConfig(t, providerID, "https://hostcustom.test/v1", "")
	catalog := &managedReviewerCatalog{
		entries:     managedReviewerEntries("", "captured template: {{ tenant_policy_config }}"),
		failRefresh: true,
	}
	router := hostTrustedReviewerRouter(t, home, cfg, catalog, providerID)
	const threadID, turnID = "thread-host-catalog-failure", "turn-host-catalog-failure"
	registerHostTrustedReviewerTurn(t, router, cfg, providerID, threadID, turnID)

	plan := router.guardianReviewPlanForTurn(threadID, turnID)
	if got := catalog.refreshCount(); got != 1 {
		t.Fatalf("refresh count = %d, want exactly one attempt", got)
	}
	if plan.Selection.Model != model.DefaultApprovalReviewPreferredModel {
		t.Fatalf("selection = %#v, want the cached preferred reviewer", plan.Selection)
	}
	if strings.Contains(plan.Instructions, "captured template:") {
		t.Fatalf("failed refresh authorized the cached template: %q", plan.Instructions)
	}
	if !strings.Contains(plan.Instructions, "Workspace policy.") ||
		!strings.Contains(plan.Instructions, "You are judging one planned coding-agent action.") {
		t.Fatalf("failed refresh did not keep the bundled trusted template: %q", plan.Instructions)
	}
	_ = router.guardianReviewPlanForTurn(threadID, turnID)
	if got := catalog.refreshCount(); got != 1 {
		t.Fatalf("refresh count after failed attempt = %d, want 1", got)
	}
}

// TestGuardianCustomRouteWithoutHostTrustSkipsRefreshLikeRust mirrors Rust
// #70352 custom_route: an untrusted custom provider with a cached reviewer
// performs no refresh and cannot supply a managed template. A cached reviewer
// remains selectable, while the bundled trusted template carries the policy.
func TestGuardianCustomRouteWithoutHostTrustSkipsRefreshLikeRust(t *testing.T) {
	home := t.TempDir()
	const providerID = "hostcustom"
	cfg := hostTrustedReviewerConfig(t, providerID, "https://hostcustom.test/v1", "")
	catalog := &managedReviewerCatalog{entries: managedReviewerEntries("", "captured template: {{ tenant_policy_config }}")}
	router := hostTrustedReviewerRouter(t, home, cfg, catalog)
	const threadID, turnID = "thread-custom-route-untrusted", "turn-custom-route-untrusted"
	registerHostTrustedReviewerTurn(t, router, cfg, providerID, threadID, turnID)

	plan := router.guardianReviewPlanForTurn(threadID, turnID)
	if got := catalog.refreshCount(); got != 0 {
		t.Fatalf("refresh count = %d, want 0 for an untrusted custom route", got)
	}
	if plan.Selection.Model != model.DefaultApprovalReviewPreferredModel {
		t.Fatalf("selection = %#v, want the cached preferred reviewer", plan.Selection)
	}
	if strings.Contains(plan.Instructions, "captured template:") {
		t.Fatalf("untrusted custom route supplied the managed template: %q", plan.Instructions)
	}
	if !strings.Contains(plan.Instructions, "Workspace policy.") ||
		!strings.Contains(plan.Instructions, "You are judging one planned coding-agent action.") {
		t.Fatalf("untrusted custom route did not keep the bundled trusted template: %q", plan.Instructions)
	}
}

// TestGuardianManagedTemplateRequiresConfiguredPolicySlotsLikeRust covers Rust
// #70352's template filter: a live managed template missing the tenant slot or
// a configured extra-policy slot is rejected and the bundled trusted template
// is rendered instead.
func TestGuardianManagedTemplateRequiresConfiguredPolicySlotsLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		extra    string
		template string
		wantLive bool
	}{
		{name: "missing tenant slot", template: "Missing tenant {{ extra_policy }}", wantLive: false},
		{name: "missing extra slot when extra configured", extra: "Workspace extra.", template: "Live template: {{ tenant_policy_config }}", wantLive: false},
		{name: "both slots present", extra: "Workspace extra.", template: "Live template: {{ tenant_policy_config }}\nExtra: {{ extra_policy }}", wantLive: true},
		{name: "tenant slot without extra policy", template: "Live template: {{ tenant_policy_config }}", wantLive: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			const providerID = "hostcustom"
			cfg := hostTrustedReviewerConfig(t, providerID, "https://hostcustom.test/v1", testCase.extra)
			catalog := &managedReviewerCatalog{entries: managedReviewerEntries("", testCase.template)}
			router := hostTrustedReviewerRouter(t, home, cfg, catalog, providerID)
			const threadID, turnID = "thread-template-slots", "turn-template-slots"
			registerHostTrustedReviewerTurn(t, router, cfg, providerID, threadID, turnID)

			plan := router.guardianReviewPlanForTurn(threadID, turnID)
			hasLive := strings.Contains(plan.Instructions, "Live template")
			if hasLive != testCase.wantLive {
				t.Fatalf("instructions has live template = %v, want %v: %q", hasLive, testCase.wantLive, plan.Instructions)
			}
			if !strings.Contains(plan.Instructions, "Workspace policy.") {
				t.Fatalf("managed tenant policy missing from instructions: %q", plan.Instructions)
			}
			if testCase.extra != "" && !strings.Contains(plan.Instructions, testCase.extra) {
				t.Fatalf("managed extra policy missing from instructions: %q", plan.Instructions)
			}
		})
	}
}

// TestGuardianReviewerCatalogRefreshGateLikeRust covers Rust #70352's combined
// refresh gate: a cache-only host-trusted managed catalog forces one refresh
// even when a cached reviewer is present, while the custom catalog, provider
// catalog URL, and Guardian-session guards still win.
func TestGuardianReviewerCatalogRefreshGateLikeRust(t *testing.T) {
	cachedReviewer := model.ApprovalReviewModel{
		DefaultReviewModelID:      model.DefaultApprovalReviewPreferredModel,
		ModelOverridden:           true,
		CatalogContainsAutoReview: true,
	}
	cases := []struct {
		name        string
		selection   model.ApprovalReviewModel
		customJSON  bool
		providerURL string
		guardian    bool
		needsLive   bool
		wantRefresh bool
	}{
		{name: "host cache-only managed with cached reviewer", selection: cachedReviewer, needsLive: true, wantRefresh: true},
		{name: "untrusted custom route with cached reviewer", selection: cachedReviewer, needsLive: false, wantRefresh: false},
		{name: "host trust with explicit model catalog", selection: cachedReviewer, customJSON: true, needsLive: true, wantRefresh: false},
		{name: "host trust with provider catalog URL", selection: cachedReviewer, providerURL: "https://example.test/models", needsLive: true, wantRefresh: false},
		{name: "host trust in basic guardian session", selection: cachedReviewer, guardian: true, needsLive: true, wantRefresh: false},
		{name: "built-in missing default without host trust", selection: model.ApprovalReviewModel{DefaultReviewModelID: model.DefaultApprovalReviewPreferredModel}, wantRefresh: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			provider := &model.ProviderInfo{Name: model.OpenAIProviderName, ModelCatalogURL: testCase.providerURL}
			got := guardianReviewCatalogRefreshNeeded(testCase.selection, testCase.customJSON, provider, testCase.guardian, testCase.needsLive)
			if got != testCase.wantRefresh {
				t.Fatalf("refresh needed = %v, want %v", got, testCase.wantRefresh)
			}
		})
	}
}

// TestGuardianCodexBackendAuthModesLikeRust covers Rust AuthMode::uses_codex_backend:
// managed reviewer metadata accepts all Codex-backend credential modes, while
// direct model API credentials (API key / Bedrock) do not.
func TestGuardianCodexBackendAuthModesLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		auth auth.AuthDotJSON
		want bool
	}{
		{auth: auth.AuthDotJSON{AuthMode: "headers"}, want: true},
		{auth: auth.AuthDotJSON{AuthMode: "agentIdentity", AgentIdentity: "header.payload.signature"}, want: true},
		{auth: auth.AuthDotJSON{AuthMode: "personalAccessToken", PersonalAccessToken: "pat-test"}, want: true},
		{auth: auth.AuthDotJSON{AuthMode: "chatgptAuthTokens", Tokens: map[string]any{"access_token": "token", "account_id": "acct"}}, want: true},
		{auth: auth.AuthDotJSON{AuthMode: "api-key", OpenAIAPIKey: "sk-test"}, want: false},
	} {
		home := t.TempDir()
		clearAuthEnvAppserver(t)
		if err := auth.NewStore(home).Save(testCase.auth); err != nil {
			t.Fatalf("save auth %q: %v", testCase.auth.AuthMode, err)
		}
		router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
		if got := router.guardianAuthUsesCodexBackend(); got != testCase.want {
			t.Fatalf("mode %q: guardianAuthUsesCodexBackend() = %v, want %v", testCase.auth.AuthMode, got, testCase.want)
		}
	}
}
