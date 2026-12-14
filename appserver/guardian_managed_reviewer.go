package appserver

import (
	"strings"

	"codex_go/config"
	"codex_go/model"
)

// guardianManagedReviewer mirrors Rust #67735 reviewer_config::managed_reviewer:
// for an enterprise-managed Guardian policy, verify the parent model's reviewer
// assignment and read that reviewer's metadata from the same live first-party
// catalog response the current credentials produce.
//
// Cached reviewer metadata can be stale: a catalog refresh can change the policy
// template or the denial threshold even when the reviewer slug stays the same.
// Every other routing shape (host-selected Guardian provider, custom provider
// endpoints or catalogs, non-provider model origins, non-ChatGPT credentials)
// keeps its existing reviewer metadata.
func (r *RuntimeRouter) guardianManagedReviewer(
	cfg *config.Config,
	parent *model.ModelInfo,
	parentOrigin model.ModelOrigin,
	selected *model.ModelInfo,
	selectedOrigin model.ModelOrigin,
	hostProviderSelected bool,
) *model.ModelInfo {
	if r == nil || cfg == nil || parent == nil || selected == nil {
		return nil
	}
	if hostProviderSelected {
		return nil
	}
	// Only a policy that this machine received from an enterprise-managed bundle
	// can hand reviewer metadata to the model catalog (Rust
	// RequirementSource::EnterpriseManaged).
	if cfg.GuardianPolicyBinding() == nil {
		return nil
	}
	managedPolicy, ok := managedGuardianPolicyRequirement(cfg)
	if !ok {
		return nil
	}
	if effectivePolicy, ok := cfg.GuardianPolicyConfig(); !ok || strings.TrimSpace(effectivePolicy) != managedPolicy {
		return nil
	}
	if firstNonEmpty(strings.TrimSpace(stringConfigValue(cfg, "model_provider")), model.OpenAIProviderID) != model.OpenAIProviderID {
		return nil
	}
	provider := providerInfoForConfig(cfg)
	if provider == nil || !strings.EqualFold(strings.TrimSpace(provider.Name), model.OpenAIProviderName) {
		return nil
	}
	if !providerUsesFirstPartyAuthPath(provider) {
		return nil
	}
	if strings.TrimSpace(provider.BaseURL) != "" || strings.TrimSpace(provider.ModelCatalogURL) != "" {
		return nil
	}
	if strings.TrimSpace(stringConfigValue(cfg, "model_catalog_json")) != "" {
		return nil
	}
	if parentOrigin != model.ModelOriginProvider || selectedOrigin != model.ModelOriginProvider {
		return nil
	}
	if !r.guardianAuthUsesCodexBackend() {
		return nil
	}
	// Provider metadata can come from disk. Verify the assignment and read the
	// exact reviewer from one response for the current credentials.
	catalog := r.guardianLiveModelCatalog(cfg)
	if len(catalog) == 0 {
		return nil
	}
	var liveParent *model.ModelInfo
	for index := range catalog {
		if catalog[index].Model.Slug == strings.TrimSpace(parent.Slug) {
			entry := catalog[index].Model
			liveParent = &entry
			break
		}
	}
	if liveParent == nil {
		return nil
	}
	assigned := strings.TrimSpace(liveParent.AutoReviewModelOverride)
	if assigned == "" {
		assigned = strings.TrimSpace(r.guardianReviewPreferredModel(cfg, nil))
	}
	if strings.TrimSpace(liveParent.AutoReviewModelOverride) != strings.TrimSpace(parent.AutoReviewModelOverride) {
		return nil
	}
	if assigned != strings.TrimSpace(selected.Slug) {
		return nil
	}
	// Rust keeps the lowest-priority entry when the response repeats the slug.
	var reviewer *model.ModelInfo
	for index := range catalog {
		if strings.TrimSpace(catalog[index].Model.Slug) != assigned {
			continue
		}
		candidate := catalog[index].Model
		if reviewer == nil || candidate.Priority < reviewer.Priority {
			reviewer = &candidate
		}
	}
	return reviewer
}

// guardianAuthUsesCodexBackend reports whether the current credentials are the
// ChatGPT credentials the first-party backend accepts (Rust
// AuthManager::current_auth_uses_codex_backend).
func (r *RuntimeRouter) guardianAuthUsesCodexBackend() bool {
	if r == nil {
		return false
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil || resolved == nil {
		return false
	}
	switch resolved.Auth.Mode() {
	case "chatgpt", "chatgptAuthTokens":
		return true
	default:
		return false
	}
}

// guardianLiveModelCatalog refreshes the reviewer's provider catalog for the
// current credentials and returns the refreshed entries. Rust's
// ModelsManager::refreshed_model_catalog performs the same online fetch before
// reading the in-memory catalog.
func (r *RuntimeRouter) guardianLiveModelCatalog(cfg *config.Config) []model.CatalogModel {
	manager := r.modelsManagerForConfig(cfg)
	if manager == nil && r.services.Models != nil {
		manager = r.requireModels().Manager()
	}
	if manager == nil {
		return nil
	}
	manager.ListModels(model.RefreshOnline)
	return manager.ModelCatalogWithOrigins(model.RefreshInMemory)
}

// guardianCatalogModelOrigin reports the local catalog origin of a model so the
// managed-reviewer gate can require provider-advertised parent and reviewer
// entries (Rust ModelOrigin::Provider).
func (r *RuntimeRouter) guardianCatalogModelOrigin(cfg *config.Config, modelID string) model.ModelOrigin {
	modelID = strings.TrimSpace(modelID)
	if r == nil || modelID == "" {
		return ""
	}
	manager := r.modelsManagerForConfig(cfg)
	if manager != nil {
		return manager.GetCatalogModel(modelID, modelConfigForAppTurn(cfg)).Origin
	}
	if r.services.Models == nil {
		return ""
	}
	entry := r.requireModels().CatalogInfo(&model.ModelInfoReadParams{
		Model:  modelID,
		Config: modelConfigForAppTurn(cfg),
	})
	if entry == nil {
		return ""
	}
	return entry.Origin
}
