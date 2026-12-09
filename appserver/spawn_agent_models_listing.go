package appserver

import (
	"codex_go/agent"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
)

// spawnAgentModelsListing mirrors Rust's `agent_model_listing`
// (codex-rs/core/src/tools/handlers/list_agent_models.rs, #66478): the current
// picker-visible spawn choices, with service tiers filtered by the session's
// spawn-tier setting and feature flags. The listing is resolved per call so a
// catalog refresh reaches the model without rewriting tool definitions.
func (r *RuntimeRouter) spawnAgentModelsListing(cfg *config.Config, version agent.MultiAgentVersion) func() string {
	return func() string {
		presets := r.requireModels().Presets(model.RefreshInMemory)
		if len(presets) == 0 {
			return model.SpawnAgentModelsDescription(nil, string(version))
		}
		exposeServiceTier := false
		settings := map[string]bool(nil)
		if cfg != nil {
			settings = cfg.FeatureSettings()
			if agentsConfig, err := cfg.AgentsConfig(r.configBaseDirForAgents()); err == nil {
				if v2Config, err := cfg.MultiAgentV2Config(agentsConfig.MaxConcurrentThreadsPerSession); err == nil {
					exposeServiceTier = v2Config.ExposeSpawnAgentServiceTier
				}
			}
		}
		filtered := make([]model.ModelPreset, 0, len(presets))
		for _, preset := range presets {
			filtered = append(filtered, filterSpawnAgentServiceTiers(preset, exposeServiceTier, settings))
		}
		return model.SpawnAgentModelsDescription(filtered, string(version))
	}
}

// filterSpawnAgentServiceTiers mirrors the `retain` in Rust's
// `agent_model_listing`: a tier survives only when the spawn argument exposes
// service tiers and the session's feature settings allow that tier.
func filterSpawnAgentServiceTiers(preset model.ModelPreset, expose bool, settings map[string]bool) model.ModelPreset {
	if len(preset.ServiceTiers) == 0 {
		return preset
	}
	if !expose {
		preset.ServiceTiers = nil
		return preset
	}
	kept := make([]string, 0, len(preset.ServiceTiers))
	for _, tier := range preset.ServiceTiers {
		if features.ServiceTierEnabled(settings, tier) {
			kept = append(kept, tier)
		}
	}
	preset.ServiceTiers = kept
	return preset
}
