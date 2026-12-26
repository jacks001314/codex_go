package appserver

import (
	"strings"

	"codex_go/config"
	"codex_go/model"
)

func cloneBoolMap(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]bool, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// actorProviderForConfigWithHostTrust resolves the actor's provider and applies
// the host-only Guardian catalog trust opt-in (Rust #70352). It copies the
// capability struct so resolving a provider never mutates shared state.
func (r *RuntimeRouter) actorProviderForConfigWithHostTrust(cfg *config.Config, providerID string) *model.ProviderInfo {
	if cfg == nil {
		return nil
	}
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		providerID = firstNonEmpty(strings.TrimSpace(stringConfigValue(cfg, "model_provider")), model.OpenAIProviderID)
	}
	info, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || info == nil {
		return nil
	}
	if r != nil && r.services.TrustedGuardianCatalogProviders[providerID] {
		base := model.ProviderCapabilitiesOverride{}
		if info.Capabilities != nil {
			base = *info.Capabilities
		}
		base.TrustedGuardianCatalog = true
		info.Capabilities = &base
	}
	return info
}

// actorProviderHostTrustsGuardianCatalog reports the host's explicit opt-in
// for this actor provider (Rust #70352 host_trusts_guardian_catalog). It is
// what triggers the forced live refresh for a cache-only managed catalog.
func (r *RuntimeRouter) actorProviderHostTrustsGuardianCatalog(cfg *config.Config, providerID string) bool {
	provider := r.actorProviderForConfigWithHostTrust(cfg, providerID)
	return provider != nil && provider.HostTrustsGuardianCatalog()
}

// guardianManagedReviewer mirrors Rust #67735/#70352 reviewer_config::managed_reviewer:
// for an enterprise-managed Guardian policy, verify the parent model's reviewer
// assignment and read that reviewer's metadata from the live first-party
// catalog response the current credentials produced.
//
// A host can vouch for a custom provider's route to the first-party Guardian
// catalog (#70352). Cached reviewer metadata never authorizes a managed
// template: only a completed live refresh for this session's manager does.
// Every other routing shape (host-selected Guardian provider, custom provider
// endpoints or catalogs, non-provider model origins, non-Codex-backend
// credentials) keeps its existing reviewer metadata.
func (r *RuntimeRouter) guardianManagedReviewer(
	cfg *config.Config,
	parent *model.ModelInfo,
	parentOrigin model.ModelOrigin,
	selected *model.ModelInfo,
	selectedOrigin model.ModelOrigin,
	hostProviderSelected bool,
) *model.ModelInfo {
	providerID := ""
	if cfg != nil {
		providerID = strings.TrimSpace(stringConfigValue(cfg, "model_provider"))
	}
	return r.guardianManagedReviewerForProvider(cfg, providerID, parent, parentOrigin, selected, selectedOrigin, hostProviderSelected)
}

// guardianManagedReviewerForProvider is guardianManagedReviewer with the
// reviewed turn's captured provider id, which may override model_provider.
func (r *RuntimeRouter) guardianManagedReviewerForProvider(
	cfg *config.Config,
	providerID string,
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
	providerID = firstNonEmpty(strings.TrimSpace(providerID), strings.TrimSpace(stringConfigValue(cfg, "model_provider")), model.OpenAIProviderID)
	provider := r.actorProviderForConfigWithHostTrust(cfg, providerID)
	if provider == nil || !strings.EqualFold(strings.TrimSpace(provider.Name), model.OpenAIProviderName) {
		return nil
	}
	builtInRoute := providerID == model.OpenAIProviderID && strings.TrimSpace(provider.BaseURL) == ""
	if !(builtInRoute || provider.HostTrustsGuardianCatalog()) {
		return nil
	}
	if !providerUsesFirstPartyAuthPath(provider) {
		return nil
	}
	if strings.TrimSpace(provider.ModelCatalogURL) != "" {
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
	// exact reviewer from the live response for the current credentials.
	catalog, ok := r.guardianLiveModelCatalog(cfg)
	if !ok || len(catalog) == 0 {
		return nil
	}
	var liveParent *model.ModelInfo
	for index := range catalog {
		if strings.TrimSpace(catalog[index].Slug) == strings.TrimSpace(parent.Slug) {
			entry := catalog[index]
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
		if strings.TrimSpace(catalog[index].Slug) != assigned {
			continue
		}
		candidate := catalog[index]
		if reviewer == nil || candidate.Priority < reviewer.Priority {
			reviewer = &candidate
		}
	}
	return reviewer
}

// guardianAuthUsesCodexBackend reports whether the current credentials are
// backed by Codex services rather than a direct model API (Rust
// AuthMode::uses_codex_backend / AuthManager::current_auth_uses_codex_backend).
func (r *RuntimeRouter) guardianAuthUsesCodexBackend() bool {
	if r == nil {
		return false
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil || resolved == nil {
		return false
	}
	switch resolved.Auth.Mode() {
	case "chatgpt", "chatgptAuthTokens", "headers", "agent-identity", "personal-access-token":
		return true
	default:
		return false
	}
}

// guardianLiveModelCatalog returns the provider response that is still current
// for the manager's credentials. It never fetches: the session's single shared
// refresh performs the online fetch before this check (Rust #70352).
func (r *RuntimeRouter) guardianLiveModelCatalog(cfg *config.Config) ([]model.ModelInfo, bool) {
	manager := r.guardianSessionModelsManager(cfg)
	if manager == nil {
		return nil, false
	}
	return model.RefreshedModelCatalog(manager)
}

// guardianSessionModelsManager resolves the catalog manager for the reviewed
// session's provider/catalog pair, falling back to the startup service when the
// configuration cannot be keyed (Rust #70352 session.services.models_manager).
func (r *RuntimeRouter) guardianSessionModelsManager(cfg *config.Config) model.ModelsManager {
	if r == nil {
		return nil
	}
	if manager := r.modelsManagerForConfig(cfg); manager != nil {
		return manager
	}
	if r.services.Models != nil {
		return r.requireModels().Manager()
	}
	return nil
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
