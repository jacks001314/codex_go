package appserver

import (
	"sort"
	"strings"

	"codex_go/config"
	"codex_go/turn"
)

// mergeSortedUniqueStrings merges two requirement lists into a stable sorted
// union. Turn MCP requirements are order-independent, so sorting keeps the
// accumulated state deterministic for tests and diagnostics.
func mergeSortedUniqueStrings(existing []string, additions []string) []string {
	if len(existing) == 0 && len(additions) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(existing)+len(additions))
	merged := make([]string, 0, len(existing)+len(additions))
	for _, list := range [][]string{existing, additions} {
		for _, value := range list {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			merged = append(merged, value)
		}
	}
	sort.Strings(merged)
	return merged
}

func mcpRequirementsEqualStrings(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// turnMCPRequirementsAllowed mirrors the turn-start restrictions: isolated
// sessions never start configured MCP servers, and Guardian review turns do
// not inherit user MCP requirements.
func (r *RuntimeRouter) turnMCPRequirementsAllowed(threadID string, params *turn.TurnStartParams) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	if r.threadIsIsolatedByID(threadID) {
		return false
	}
	if params != nil && r.guardianReviewTurn(threadID, params) {
		return false
	}
	return true
}

// recordTurnMCPRequirements accumulates MCP requirements accepted for the live
// turn (Rust #70068 keeps McpStartupRequirements in the turn worker). Initial
// turn assembly records its requirements without bumping the revision. An
// accepted steer merges its mentions and bumps the revision so the runtime
// rebuilds the model-visible tool plan and asks the MCP service for the updated
// status before the following sampling attempt.
func (r *RuntimeRouter) recordTurnMCPRequirements(threadID string, turnID string, addServers []string, addPlugins []string, bumpRevision bool) {
	if r == nil || r.threads == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		return
	}
	if !r.turnMCPRequirementsAllowed(threadID, active.Params) {
		return
	}
	r.threads.UpdateTurn(threadID, turnID, func(current *activeRuntimeTurn) {
		if current == nil || current.TurnID != turnID {
			return
		}
		if !r.turnMCPRequirementsAllowed(threadID, current.Params) {
			return
		}
		current.RequiredMCPServers = mergeSortedUniqueStrings(current.RequiredMCPServers, addServers)
		current.RequiredPlugins = mergeSortedUniqueStrings(current.RequiredPlugins, addPlugins)
		if bumpRevision {
			// A steer re-checks every accumulated requirement (Rust #70088
			// reconnects an initial requirement during final flush), so bumping
			// on every accepted steer is deliberate even without new mentions.
			current.MCPPlanRevision++
		}
	})
}

// turnMCPRequirementsForContext returns the turn's accumulated requirements,
// falling back to the initial parameters when the turn is not registered (for
// example lightweight unit tests that call the instruction helper directly).
func (r *RuntimeRouter) turnMCPRequirementsForContext(threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams) ([]string, []string) {
	if active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID)); active != nil {
		return append([]string(nil), active.RequiredMCPServers...), append([]string(nil), active.RequiredPlugins...)
	}
	return r.requiredMCPServersForTurn(threadID, cfg, params), r.requiredPluginsForTurn(threadID, cfg, params)
}

func (r *RuntimeRouter) turnMCPPlanRevision(threadID string, turnID string) uint64 {
	if active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID)); active != nil {
		return active.MCPPlanRevision
	}
	return 0
}

// accumulateTurnMCPRequirementsForSteerItems extracts the user-visible text of
// accepted steer input items and merges every MCP requirement those items name
// into the live turn. Developer or tool-output items are ignored so only user
// input can widen startup requirements.
func (r *RuntimeRouter) accumulateTurnMCPRequirementsForSteerItems(threadID string, turnID string, items []any) {
	if r == nil || r.threads == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		return
	}
	if !r.turnMCPRequirementsAllowed(threadID, active.Params) {
		return
	}
	text := steerUserTextFromInputItems(items)
	var servers []string
	var plugins []string
	if text != "" {
		params := cloneTurnStartParams(active.Params)
		if params == nil {
			params = &turn.TurnStartParams{}
		}
		params.ThreadID = threadID
		params.Prompt = text
		params.Input = nil
		if cfg, err := r.effectiveConfigForTurn(params); err == nil {
			servers = r.requiredMCPServersForTurn(threadID, cfg, params)
			plugins = r.requiredPluginsForTurn(threadID, cfg, params)
		}
	}
	r.recordTurnMCPRequirements(threadID, turnID, servers, plugins, true)
}

func steerUserTextFromInputItems(items []any) string {
	parts := make([]string, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || item == nil {
			continue
		}
		if itemType := strings.TrimSpace(stringFromAny(item["type"])); itemType != "" && !strings.EqualFold(itemType, "message") {
			continue
		}
		role := strings.TrimSpace(stringFromAny(item["role"]))
		if role != "" && !strings.EqualFold(role, "user") {
			continue
		}
		text := strings.TrimSpace(textFromInputItemContent(item["content"]))
		if text == "" {
			text = strings.TrimSpace(stringFromAny(item["text"]))
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}
