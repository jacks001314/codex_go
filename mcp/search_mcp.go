package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// SearchMCPConnectorID identifies the host-owned Search connector.
	SearchMCPConnectorID = "connector_openai_search_service"
	// SearchMCPContextKey is the request metadata entry consumed by Search.
	SearchMCPContextKey = "openai/search_context"
)

// SearchMCPOptions captures the issuing step's Search MCP policy.
type SearchMCPOptions struct {
	UseSearchMCP   *bool
	WebSearchMode  string
	AllowedDomains []string
	Ephemeral      bool
	PolicyError    string
	AppsDisabled   bool
}

func (e *ToolExecutor) applySearchMCPAdmission(meta any) (any, error) {
	if e == nil {
		return meta, nil
	}
	route := searchMCPRouteCanRunWebSearch(e.resolvedServerName(), e.resolvedRemoteToolName(), e.toolInfo.Meta)
	if !route && e.hostOwnedApps && e.connectorID == SearchMCPConnectorID && searchMCPLastToolSegment(e.toolInfo.Name) == "web_run" {
		route = true
	}
	if !route {
		return meta, nil
	}
	options := e.searchMCP
	if options == nil || options.UseSearchMCP == nil {
		return meta, nil
	}
	if options.PolicyError != "" {
		return nil, errors.New(options.PolicyError)
	}
	if !*options.UseSearchMCP {
		return nil, errors.New("Client selected native web search")
	}
	if options.AppsDisabled {
		return nil, errors.New("Apps MCP is disabled")
	}
	if !e.trustedSearchMCPRegistration() {
		return nil, errors.New("Search MCP requires a host-owned Apps connector and Search registration")
	}
	if uri := strings.TrimSpace(mcpToolCallResourceURI(e.toolInfo.Meta)); uri != "" {
		if action, ok := searchMCPResourceAction(uri); !ok || action != "web_run" {
			return nil, errors.New("Search resource URI does not match registered action")
		}
	}
	return applySearchMCPContext(meta, options)
}

func (e *ToolExecutor) trustedSearchMCPRegistration() bool {
	if e == nil || !e.hostOwnedApps || !IsCodexAppsMCPServerName(e.resolvedServerName()) {
		return false
	}
	return e.connectorID == SearchMCPConnectorID && searchMCPLastToolSegment(e.toolInfo.Name) == "web_run"
}

func searchMCPLastToolSegment(name string) string {
	trimmed := strings.TrimSpace(name)
	if index := strings.LastIndex(trimmed, "."); index >= 0 {
		return trimmed[index+1:]
	}
	return trimmed
}

func searchMCPRouteCanRunWebSearch(server, toolName string, meta any) bool {
	if !IsCodexAppsMCPServerName(strings.TrimSpace(server)) {
		return false
	}
	if action, ok := searchMCPResourceAction(mcpToolCallResourceURI(meta)); ok && action == "web_run" {
		return true
	}
	namespace, action, ok := strings.Cut(strings.TrimSpace(toolName), ".")
	return ok && action == "web_run" && (namespace == "search_service" || strings.HasPrefix(namespace, "search_service__service"))
}

func searchMCPResourceAction(uri string) (string, bool) {
	segments := strings.Split(strings.Trim(strings.TrimSpace(uri), "/"), "/")
	if len(segments) != 3 || segments[0] != SearchMCPConnectorID || segments[1] == "" || segments[2] == "" {
		return "", false
	}
	return segments[2], true
}

func applySearchMCPContext(meta any, options *SearchMCPOptions) (any, error) {
	object, ok := meta.(map[string]any)
	if !ok || object == nil {
		return nil, errors.New("Missing MCP request metadata")
	}
	object = cloneAnyMap(object)
	outer, outerPresent := object[SearchMCPContextKey]
	delete(object, SearchMCPContextKey)
	turnMetadata, ok := object[MCPToolTurnMetadataMetaKey].(map[string]any)
	if !ok || turnMetadata == nil {
		return nil, errors.New("Missing MCP turn metadata")
	}
	turnMetadata = cloneAnyMap(turnMetadata)
	request, err := decodeSearchMCPMetadataObject(turnMetadata["mcp_request_meta"])
	if err != nil {
		return nil, err
	}
	if _, nestedPresent := request[SearchMCPContextKey]; outerPresent && nestedPresent {
		return nil, fmt.Errorf("Ambiguous MCP request metadata entry %s", SearchMCPContextKey)
	}
	incomingValue := outer
	if nested, present := request[SearchMCPContextKey]; present {
		incomingValue = nested
	}
	incoming, err := decodeSearchMCPMetadataObject(incomingValue)
	if err != nil {
		return nil, err
	}
	policy, err := searchMCPPolicy(options, incoming)
	if err != nil {
		return nil, err
	}
	encodedPolicy, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	request[SearchMCPContextKey] = string(encodedPolicy)
	encodedRequest, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	turnMetadata["mcp_request_meta"] = string(encodedRequest)
	object[MCPToolTurnMetadataMetaKey] = turnMetadata
	return object, nil
}

func decodeSearchMCPMetadataObject(value any) (map[string]any, error) {
	switch typed := value.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return cloneAnyMap(typed), nil
	case string:
		var decoded map[string]any
		if err := json.Unmarshal([]byte(typed), &decoded); err != nil {
			return nil, fmt.Errorf("Invalid MCP request metadata object: %w", err)
		}
		if decoded == nil {
			return nil, errors.New("Invalid MCP request metadata object")
		}
		return decoded, nil
	default:
		return nil, errors.New("Invalid MCP request metadata object")
	}
}

func searchMCPPolicy(options *SearchMCPOptions, incoming map[string]any) (map[string]any, error) {
	persistent := true
	if value, present := incoming["session_persistent"]; present {
		parsed, ok := value.(bool)
		if !ok {
			return nil, errors.New("Invalid Search persistence")
		}
		persistent = parsed
	}
	mode := strings.TrimSpace(options.WebSearchMode)
	policy := map[string]any{
		"mode":                     mode,
		"is_web_access_restricted": mode == "cached",
		"session_persistent":       !options.Ephemeral && persistent,
	}
	for _, key := range []string{"session_ttl_seconds", "session_expires_at", "blocked_domains"} {
		if value, present := incoming[key]; present {
			policy[key] = value
		}
	}
	inherited, inheritedPresent, err := searchMCPStringList(incoming, "allowed_domains")
	if err != nil {
		return nil, err
	}
	switch {
	case inheritedPresent && len(inherited) == 0:
		policy["allowed_domains"] = []string{}
	case len(options.AllowedDomains) > 0:
		policy["allowed_domains"] = append([]string(nil), options.AllowedDomains...)
	case inheritedPresent:
		policy["allowed_domains"] = inherited
	}
	return policy, nil
}

func searchMCPStringList(values map[string]any, key string) ([]string, bool, error) {
	value, present := values[key]
	if !present {
		return nil, false, nil
	}
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...), true, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, true, errors.New("Invalid Search allowlist")
			}
			out = append(out, text)
		}
		return out, true, nil
	default:
		return nil, true, errors.New("Invalid Search allowlist")
	}
}
