package appserver

import (
	"strings"
	"sync"
	"testing"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
)

// managedReviewerCatalog is a provider catalog whose online refresh returns the
// authenticated response Rust #67735 reads for a managed reviewer.
type managedReviewerCatalog struct {
	mu          sync.Mutex
	entries     []model.CatalogModel
	refreshes   int
	failRefresh bool
	// refreshed holds the last successful online response. Cache-only reads do
	// not populate it, matching Rust #70352's RefreshedModelCatalog.
	refreshed []model.ModelInfo
}

func (m *managedReviewerCatalog) NeedsInitialization() bool     { return false }
func (m *managedReviewerCatalog) ModelListUpdates() <-chan bool { return nil }

func (m *managedReviewerCatalog) ListModels(strategy model.RefreshStrategy) []model.ModelPreset {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]model.ModelInfo, 0, len(m.entries))
	if strategy == model.RefreshOnline {
		m.refreshes++
		for _, entry := range m.entries {
			if entry.Origin == model.ModelOriginProvider {
				infos = append(infos, entry.Model)
			}
		}
		if m.failRefresh {
			m.refreshed = nil
		} else {
			m.refreshed = append([]model.ModelInfo(nil), infos...)
		}
	} else {
		for _, entry := range m.entries {
			infos = append(infos, entry.Model)
		}
	}
	return model.BuildAvailableModels(infos)
}

// RefreshedModelCatalog implements model.RefreshedModelCatalogReader. Only an
// online provider response populates the live snapshot.
func (m *managedReviewerCatalog) RefreshedModelCatalog() ([]model.ModelInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refreshed == nil {
		return nil, false
	}
	return append([]model.ModelInfo(nil), m.refreshed...), true
}

// setRefreshed preloads an online provider response for gate tests that call
// guardianManagedReviewer directly without the shared refresh path.
func (m *managedReviewerCatalog) setRefreshed(entries []model.CatalogModel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshed = nil
	for _, entry := range entries {
		if entry.Origin == model.ModelOriginProvider {
			m.refreshed = append(m.refreshed, entry.Model)
		}
	}
}

func (m *managedReviewerCatalog) RawModelCatalog(model.RefreshStrategy) model.ModelsResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]model.ModelInfo, 0, len(m.entries))
	for _, entry := range m.entries {
		infos = append(infos, entry.Model)
	}
	return model.ModelsResponse{Models: infos}
}

func (m *managedReviewerCatalog) ModelCatalogWithOrigins(model.RefreshStrategy) []model.CatalogModel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]model.CatalogModel(nil), m.entries...)
}

func (m *managedReviewerCatalog) GetRemoteModels() []model.ModelInfo {
	return m.RawModelCatalog(model.RefreshInMemory).Models
}

func (m *managedReviewerCatalog) GetDefaultModel(slug string, _ bool, _ model.RefreshStrategy) string {
	return slug
}

func (m *managedReviewerCatalog) GetModelInfo(slug string, _ *model.ModelsManagerConfig) model.ModelInfo {
	for _, entry := range m.ModelCatalogWithOrigins(model.RefreshInMemory) {
		if entry.Model.Slug == slug {
			return entry.Model
		}
	}
	return model.ModelInfo{Slug: slug}
}

func (m *managedReviewerCatalog) GetCatalogModel(slug string, _ *model.ModelsManagerConfig) model.CatalogModel {
	for _, entry := range m.ModelCatalogWithOrigins(model.RefreshInMemory) {
		if entry.Model.Slug == slug {
			return entry
		}
	}
	return model.CatalogModel{Model: model.ModelInfo{Slug: slug}}
}

func (m *managedReviewerCatalog) RefreshIfNewETag(model.ModelsETagHint) {}

func (m *managedReviewerCatalog) RefreshAfterAuthChange() {}

func (m *managedReviewerCatalog) CatalogIdentity() string { return "" }

func (m *managedReviewerCatalog) refreshCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refreshes
}

const managedReviewerParent = "guardian-parent-a"

func managedReviewerConfig(t *testing.T, policy string) *config.Config {
	t.Helper()
	managed := policy
	requirements := &config.ConfigRequirements{GuardianPolicyConfig: &managed}
	cfg := &config.Config{
		Values:       map[string]any{"model_provider": model.OpenAIProviderID},
		Requirements: requirements,
	}
	if err := cfg.ApplyGuardianPolicy(&config.GuardianPolicySnapshot{
		Binding:      &config.CloudConfigBundleBinding{},
		Requirements: requirements,
	}); err != nil {
		t.Fatalf("ApplyGuardianPolicy() error = %v", err)
	}
	return cfg
}

func managedReviewerRouter(t *testing.T, cfg *config.Config, catalog model.ModelsManager) *RuntimeRouter {
	t.Helper()
	home := t.TempDir()
	clearAuthEnvAppserver(t)
	if err := auth.NewStore(home).Save(auth.AuthDotJSON{
		AuthMode: "chatgptAuthTokens",
		Tokens: map[string]any{
			"access_token": "managed-reviewer-token",
			"account_id":   "account-1",
		},
	}); err != nil {
		t.Fatalf("save auth: %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		Account: auth.NewAccountManager(),
		Config:  config.NewConfigService(home),
		Models:  model.NewModelService(catalog),
	})
	// Route the session manager to the fixture so the resolver's online refresh
	// and origin lookups stay in memory.
	if key, ok := threadModelCatalogKey(cfg); ok {
		router.threadModelsMu.Lock()
		if router.threadModels == nil {
			router.threadModels = map[string]model.ModelsManager{}
		}
		router.threadModels[key] = catalog
		router.threadModelsMu.Unlock()
	} else {
		t.Fatal("fixture config produced no thread model catalog key")
	}
	return router
}

func managedReviewerEntries(parentOverride, reviewerTemplate string) []model.CatalogModel {
	template := reviewerTemplate
	reviewer := model.ModelInfo{
		Slug:           model.DefaultApprovalReviewPreferredModel,
		Priority:       2,
		Visibility:     model.VisibilityList,
		SupportedInAPI: true,
		ModelMessages: &model.ModelMessages{
			AutoReview: &model.AutoReviewMessages{
				Policy:         stringPtrIfNotEmpty("Catalog policy."),
				PolicyTemplate: stringPtrIfNotEmpty(template),
			},
		},
	}
	return []model.CatalogModel{
		{Model: model.ModelInfo{Slug: managedReviewerParent, AutoReviewModelOverride: parentOverride}, Origin: model.ModelOriginProvider},
		{Model: reviewer, Origin: model.ModelOriginProvider},
		{Model: model.ModelInfo{Slug: "bundled-reviewer", Priority: 1}, Origin: model.ModelOriginBundled},
	}
}

// TestGuardianManagedReviewerUsesLiveCatalogLikeRust pins #67735: an
// enterprise-managed policy verifies the parent's assignment against the live
// first-party catalog and reads the reviewer's metadata from that response.
func TestGuardianManagedReviewerUsesLiveCatalogLikeRust(t *testing.T) {
	cfg := managedReviewerConfig(t, "Managed policy.")
	catalog := &managedReviewerCatalog{entries: managedReviewerEntries("", "Live template\n{{ tenant_policy_config }}")}
	router := managedReviewerRouter(t, cfg, catalog)
	catalog.setRefreshed(catalog.entries)
	parent := &model.ModelInfo{Slug: managedReviewerParent}
	selected := &model.ModelInfo{Slug: model.DefaultApprovalReviewPreferredModel}

	reviewer := router.guardianManagedReviewer(cfg, parent, model.ModelOriginProvider, selected, model.ModelOriginProvider, false)
	if reviewer == nil || reviewer.ModelMessages == nil || reviewer.ModelMessages.AutoReview == nil {
		t.Fatalf("managed reviewer = %#v, want the live reviewer metadata", reviewer)
	}
	if got := stringPtrValue(reviewer.ModelMessages.AutoReview.PolicyTemplate); got != "Live template\n{{ tenant_policy_config }}" {
		t.Fatalf("reviewer template = %q", got)
	}
	if catalog.refreshCount() != 0 {
		t.Fatal("managed reviewer resolution must read the live catalog without fetching")
	}
	// A cache-only load cannot authorize a managed template; the session's
	// shared refresh must have populated the live catalog first (#70352).
	routerWithoutLive := managedReviewerRouter(t, cfg, &managedReviewerCatalog{entries: catalog.entries})
	if got := routerWithoutLive.guardianManagedReviewer(cfg, parent, model.ModelOriginProvider, selected, model.ModelOriginProvider, false); got != nil {
		t.Fatalf("managed reviewer without live catalog = %#v, want nil", got)
	}

	// The verified template keeps its tenant-policy slot for managed rules,
	// while a user-configured catalog template without that provenance keeps the
	// bundled trusted template (#60646).
	verified := guardianReviewInstructionsFor(cfg, reviewer.ModelMessages.AutoReview, GuardianConversationHistoryRetrieval, false, true)
	if !strings.Contains(verified, "Live template") {
		t.Fatalf("verified managed template was dropped: %q", verified)
	}
	unverified := guardianReviewInstructionsFor(cfg, reviewer.ModelMessages.AutoReview, GuardianConversationHistoryRetrieval, false, false)
	if strings.Contains(unverified, "Live template") || !strings.Contains(unverified, "# Execution Environment") {
		t.Fatalf("unverified catalog template replaced the managed template: %q", unverified)
	}
}

// TestGuardianManagedReviewerGateLikeRust covers the routing shapes that keep
// their cached reviewer metadata.
func TestGuardianManagedReviewerGateLikeRust(t *testing.T) {
	const liveTemplate = "Live template\n{{ tenant_policy_config }}"
	for _, testCase := range []struct {
		name           string
		host           bool
		parentOrigin   model.ModelOrigin
		selectedOrigin model.ModelOrigin
		parentOverride string
		liveOverride   string
		withoutBinding bool
	}{
		{name: "host provider selected", host: true, parentOrigin: model.ModelOriginProvider, selectedOrigin: model.ModelOriginProvider},
		{name: "no enterprise binding", parentOrigin: model.ModelOriginProvider, selectedOrigin: model.ModelOriginProvider, withoutBinding: true},
		{name: "bundled reviewer", parentOrigin: model.ModelOriginProvider, selectedOrigin: model.ModelOriginBundled},
		{name: "stale parent assignment", parentOrigin: model.ModelOriginProvider, selectedOrigin: model.ModelOriginProvider, liveOverride: "reviewer-B"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := managedReviewerConfig(t, "Managed policy.")
			if testCase.withoutBinding {
				cleared := &config.Config{
					Values:       map[string]any{"model_provider": model.OpenAIProviderID},
					Requirements: cfg.Requirements,
				}
				cfg = cleared
			}
			catalog := &managedReviewerCatalog{entries: managedReviewerEntries(testCase.liveOverride, liveTemplate)}
			catalog.setRefreshed(catalog.entries)
			router := managedReviewerRouter(t, managedReviewerConfig(t, "Managed policy."), catalog)
			parent := &model.ModelInfo{Slug: managedReviewerParent, AutoReviewModelOverride: testCase.parentOverride}
			selected := &model.ModelInfo{Slug: model.DefaultApprovalReviewPreferredModel}
			if got := router.guardianManagedReviewer(cfg, parent, testCase.parentOrigin, selected, testCase.selectedOrigin, testCase.host); got != nil {
				t.Fatalf("managed reviewer = %#v, want cached metadata", got)
			}
		})
	}
}
