package appserver

import (
	"encoding/json"
	"sort"
	"strings"

	"codex_go/agent"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
)

const (
	modelCatalogMaxRenderedBytes = 1000
	modelCatalogMaxDescription   = 250
	modelCatalogOmittedNotice    = "Additional model choices omitted.\n"
	modelCatalogOpenTag          = "<model_catalog>"
	modelCatalogCloseTag         = "</model_catalog>"
)

// modelCatalogWorldStateInputItem keeps spawn_agent model choices in an
// append-only developer section instead of rewriting tool definitions when the
// catalog refreshes (Rust #49560).
func (r *RuntimeRouter) modelCatalogWorldStateInputItem(threadID string, cfg *config.Config) (any, error) {
	return r.modelCatalogWorldStateInputItemWithFreshWindow(threadID, cfg, false)
}

func (r *RuntimeRouter) modelCatalogWorldStateInputItemWithFreshWindow(threadID string, cfg *config.Config, freshWindow bool) (any, error) {
	if r == nil || !modelCatalogWorldStateEnabled(cfg) {
		return nil, nil
	}
	agentsConfig, err := cfg.AgentsConfig(r.configBaseDirForAgents())
	if err != nil {
		return nil, err
	}
	version := r.runtimeMultiAgentVersionForThread(threadID, cfg, agentsConfig)
	if !version.UsesV2Runtime() {
		return nil, nil
	}
	v2Config, err := cfg.MultiAgentV2Config(agentsConfig.MaxConcurrentThreadsPerSession)
	if err != nil {
		return nil, err
	}
	if !v2Config.ExposeSpawnAgentModelOverrides {
		return nil, nil
	}
	limit := uint32(model.MaxSpawnAgentModelOverrides)
	response, err := r.requireModels().List(&model.ModelListParams{
		Limit: &limit,
		// Rust #60049/#49560: the section renders the catalog the turn already
		// loaded (turn_context.available_models); reloading from disk could
		// publish a stale choice list next to fresher tools.
		RefreshStrategy: string(model.RefreshInMemory),
	})
	if err != nil {
		return nil, err
	}
	catalog := renderModelCatalog(response.Data, version)
	if catalog == "" {
		catalog = "No picker-visible model overrides are currently loaded.\n"
	}
	// Rust's ModelCatalogState body owns the leading newline and hashes the
	// rendered fragment (markers included), so the persisted snapshot is a
	// WorldStateHash rather than the catalog text.
	body := "\n" + catalog
	fingerprint := session.TextWorldStateFragmentHash(contextfrag.RoleDeveloper, modelCatalogOpenTag+body+modelCatalogCloseTag)
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(fingerprint)
	if err != nil {
		return nil, err
	}
	encoded := json.RawMessage(data)
	if !freshWindow && string(state.ModelCatalog) == string(encoded) {
		return nil, nil
	}
	state.ModelCatalog = encoded
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	rendered := contextfrag.Render(contextfrag.NewSimpleFragment(
		contextfrag.RoleDeveloper,
		modelCatalogOpenTag,
		modelCatalogCloseTag,
		body,
	))
	return buildRenderedMessage(rendered), nil
}

func renderModelCatalog(models []model.ModelSummary, version agent.MultiAgentVersion) string {
	compatible := make([]model.ModelSummary, 0, len(models))
	for _, info := range models {
		if info.Hidden {
			continue
		}
		if info.MultiAgentVersion != nil && strings.TrimSpace(*info.MultiAgentVersion) != string(version) {
			continue
		}
		compatible = append(compatible, info)
	}
	sort.SliceStable(compatible, func(i, j int) bool {
		return compatible[i].Model < compatible[j].Model
	})
	if len(compatible) > model.MaxSpawnAgentModelOverrides {
		compatible = compatible[:model.MaxSpawnAgentModelOverrides]
	}
	var builder strings.Builder
	// Rust reserves the marker bytes and separators before fitting each line
	// (MAX_RENDERED_BYTES minus markers and separators).
	bodyBudget := modelCatalogMaxRenderedBytes - len(modelCatalogOpenTag) - len(modelCatalogCloseTag) - 2
	for _, info := range compatible {
		description := []rune(info.Description)
		if len(description) > modelCatalogMaxDescription {
			description = append(description[:modelCatalogMaxDescription], '…')
		}
		line := "- `" + info.Model + "`: " + string(description)
		if len(info.SupportedReasoningEfforts) > 0 {
			efforts := make([]string, 0, len(info.SupportedReasoningEfforts))
			for _, effort := range info.SupportedReasoningEfforts {
				value := effort.ReasoningEffort
				if effort.ReasoningEffort == info.DefaultReasoningEffort {
					value += " (default)"
				}
				efforts = append(efforts, value)
			}
			line += " Reasoning efforts: " + strings.Join(efforts, ", ") + "."
		}
		if len(info.ServiceTiers) > 0 {
			tiers := make([]string, 0, len(info.ServiceTiers))
			for _, tier := range info.ServiceTiers {
				tiers = append(tiers, tier.ID)
			}
			line += " Service tiers: " + strings.Join(tiers, ", ") + "."
		}
		line = escapeModelCatalogText(line) + "\n"
		if builder.Len()+len(line)+len(modelCatalogOmittedNotice) > bodyBudget {
			builder.WriteString(modelCatalogOmittedNotice)
			break
		}
		builder.WriteString(line)
	}
	return builder.String()
}

func escapeModelCatalogText(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(value)
}

// modelCatalogWorldStateEnabled mirrors Rust's world-state gate for the model
// catalog section: the catalog is rendered only when
// `model_catalog_in_context` is on and `hide_model_catalog_in_context` is off
// (Rust #49560, #66478). With the #66478 defaults the prompt therefore omits the
// catalog and the model calls `list_agent_models` instead.
func modelCatalogWorldStateEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	settings := cfg.FeatureSettings()
	return features.Enabled(settings, "model_catalog_in_context") &&
		!features.Enabled(settings, "hide_model_catalog_in_context")
}
