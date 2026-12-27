package mcp

import (
	"context"
	"strings"
	"time"
)

const searchModelSwitchTimeout = 2 * time.Second

// SelectSearchToolsForModel refreshes the Search MCP declarations for one
// sampling step after a model switch (Rust #66744). The result remains local
// to the returned tool slice: the shared Apps inventory, retained status, and
// catalog revision are never changed by this operation.
func (s *MCPService) SelectSearchToolsForModel(ctx context.Context, model string, tools []RuntimeToolInfo) ([]RuntimeToolInfo, error) {
	model = strings.TrimSpace(model)
	if s == nil || model == "" || len(tools) == 0 || !runtimeToolsContainSearchMCP(tools) {
		return append([]RuntimeToolInfo(nil), tools...), nil
	}
	name := CodexAppsServerName
	config, ok := s.ServerConfigForServer(name)
	if !ok || !isRunnableMCPConfig(&config) {
		return append([]RuntimeToolInfo(nil), tools...), nil
	}
	catalog, httpTarget, stdioTarget, err := s.clientToolCatalogForServer(name, &config)
	if err != nil || catalog == nil {
		return append([]RuntimeToolInfo(nil), tools...), err
	}
	initial := strings.TrimSpace(catalog.discoveryModelName())
	if initial == "" || initial == model {
		return append([]RuntimeToolInfo(nil), tools...), nil
	}
	revision := catalog.currentRevision()
	listed, cached := catalog.searchListingFor(model, revision)
	if !cached {
		timeout := searchModelSwitchTimeout
		if config.StartupTimeout > 0 && config.StartupTimeout < timeout {
			timeout = config.StartupTimeout
		}
		if config.ToolTimeout > 0 && config.ToolTimeout < timeout {
			timeout = config.ToolTimeout
		}
		if timeout <= 0 {
			timeout = searchModelSwitchTimeout
		}
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var all []MCPToolInfo
		if httpTarget != nil {
			if err := ValidateServerAuth(name, &config); err != nil {
				return append([]RuntimeToolInfo(nil), tools...), err
			}
			all, _, err = listMCPHTTPToolsWithContext(ctx, httpTarget, &httpClientCallOptions{
				ServerName:              name,
				DiscoveryModel:          model,
				DisableTransientRetries: true,
			})
		} else {
			all, _, err = listMCPStdioToolsWithContext(ctx, stdioTarget, &stdioCallOptions{
				ServerName:     name,
				DiscoveryModel: model,
			})
		}
		if err != nil {
			// A transient failure keeps the original Search declarations and
			// does not memoize the fallback, so a later step can retry.
			return append([]RuntimeToolInfo(nil), tools...), err
		}
		listed = make([]MCPToolInfo, 0)
		for i := range all {
			if isSearchMCPToolInfo(&all[i]) {
				listed = append(listed, all[i])
			}
		}
		catalog.storeSearchListing(model, revision, listed)
	}
	return replaceSearchRoutesFromListing(tools, model, listed), nil
}

func runtimeToolsContainSearchMCP(tools []RuntimeToolInfo) bool {
	for i := range tools {
		if strings.TrimSpace(tools[i].ConnectorID) == SearchMCPConnectorID && IsCodexAppsMCPServerName(tools[i].ServerName) {
			return true
		}
	}
	return false
}

func isSearchMCPToolInfo(tool *MCPToolInfo) bool {
	if tool == nil {
		return false
	}
	connector := ConnectorToolInfoFromMCPTool(CodexAppsServerName, tool)
	return connector != nil && strings.TrimSpace(connector.ConnectorID) == SearchMCPConnectorID
}

// replaceSearchRoutesFromListing updates only existing Search routes, by the
// original raw Tool.Name. Missing old routes are removed, new Search routes not
// present in the old tool set are not added, and all non-Search tools stay
// untouched (Rust #66744).
func replaceSearchRoutesFromListing(tools []RuntimeToolInfo, model string, listing []MCPToolInfo) []RuntimeToolInfo {
	byName := make(map[string]*MCPToolInfo, len(listing))
	for i := range listing {
		if name := strings.TrimSpace(listing[i].Name); name != "" {
			item := listing[i]
			byName[name] = &item
		}
	}
	out := make([]RuntimeToolInfo, 0, len(tools))
	for i := range tools {
		existing := cloneRuntimeToolInfo(&tools[i])
		if strings.TrimSpace(existing.ConnectorID) != SearchMCPConnectorID || !IsCodexAppsMCPServerName(existing.ServerName) {
			out = append(out, existing)
			continue
		}
		updated, ok := byName[strings.TrimSpace(existing.Tool.Name)]
		if !ok {
			continue
		}
		// Replace the definition fields while preserving the hosting metadata
		// and the globally normalized callable identity of the old route.
		definition, ok := runtimeToolInfoFromMCPToolInfo(CodexAppsServerName, existing.ServerName, *updated, existing.HostOwnedApps, existing.AgentPlugin, existing.PluginID)
		if !ok {
			continue
		}
		existing.Tool = definition.Tool
		existing.Meta = definition.Meta
		existing.ConnectorID = definition.ConnectorID
		existing.ConnectorName = definition.ConnectorName
		existing.ConnectorDescription = definition.ConnectorDescription
		existing.NamespaceDescription = definition.NamespaceDescription
		existing.PluginDisplayNames = definition.PluginDisplayNames
		existing.OpenAIFileInputOptionalFields = definition.OpenAIFileInputOptionalFields
		if updated.Meta != nil {
			existing.OpenAIFileInputOptionalFields = prepareOpenAIFileParamsForModel(&existing.Tool, updated.Meta)
		}
		out = append(out, existing)
	}
	if out == nil {
		return []RuntimeToolInfo{}
	}
	return out
}
