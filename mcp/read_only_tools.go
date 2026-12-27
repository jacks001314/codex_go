package mcp

import (
	"strings"

	"codex_go/codexapi"
)

// mcpReadOnlyToolsMetaKey mirrors Rust
// rmcp-client::READ_ONLY_TOOLS_META_KEY.
const mcpReadOnlyToolsMetaKey = "openai/readOnly"

// applyMCPReadOnlyToolsMeta mirrors Rust
// RmcpClient::apply_read_only_tools_meta: a read-only connection asks the
// server to filter discovery and re-check invocation for every tool request.
// The marker is forced to true, overriding a caller-supplied false, while other
// metadata, pagination, and arguments are preserved.
func applyMCPReadOnlyToolsMeta(params map[string]any, config *ServerConfig) {
	if params == nil || config == nil || !config.RequiresReadOnlyTools {
		return
	}
	params["_meta"] = mcpMetaWithReadOnlyTools(params["_meta"], config)
}

// mcpMetaWithReadOnlyTools adds the read-only marker to a request metadata
// value, so a resolver that rebuilds `_meta` cannot drop it (Rust
// apply_read_only_tools_meta).
func mcpMetaWithReadOnlyTools(meta any, config *ServerConfig) any {
	if config == nil || !config.RequiresReadOnlyTools {
		return meta
	}
	metaMap, _ := meta.(map[string]any)
	out := cloneAnyMap(metaMap)
	if out == nil {
		out = map[string]any{}
	}
	out[mcpReadOnlyToolsMetaKey] = true
	return out
}

// mcpListParamsForCursorWithConfig is the tools/list parameter builder: it adds
// the read-only marker on top of Rust's `PaginatedRequestParams`.
func mcpListParamsForCursorWithConfig(config *ServerConfig, cursor *string) map[string]any {
	return mcpListParamsForCursorWithConfigAndModel(config, cursor, "")
}

// mcpListParamsForCursorWithConfigAndModel adds the active model to every
// tools/list page for the trusted hosted Codex Apps registration (Rust #66744).
// The value is an object under x-codex-turn-metadata, matching the Rust
// serde_json::json!({"model": model}) payload.
func mcpListParamsForCursorWithConfigAndModel(config *ServerConfig, cursor *string, model string) map[string]any {
	params := mcpListParamsForCursor(cursor)
	applyMCPReadOnlyToolsMeta(params, config)
	if model = strings.TrimSpace(model); model != "" {
		meta, _ := params["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
		}
		meta = cloneAnyMap(meta)
		meta[codexapi.TurnMetadataHeader] = map[string]any{"model": model}
		params["_meta"] = meta
	}
	return params
}

// mcpToolCallParams builds a tools/call request the way Rust's
// CallToolRequestParams does - name, arguments, and the optional `_meta` - with
// the connection's read-only policy applied. Both transports share it so the
// policy cannot diverge between them.
func mcpToolCallParams(config *ServerConfig, tool string, arguments any, meta any) map[string]any {
	params := map[string]any{
		"name":      tool,
		"arguments": arguments,
	}
	if meta != nil {
		params["_meta"] = meta
	}
	applyMCPReadOnlyToolsMeta(params, config)
	return params
}
