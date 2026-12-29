package mcp

import (
	"encoding/json"
	"strings"
)

// MCPToolAccountError reports an invalid explicit Apps account selector.
type MCPToolAccountError struct{}

func (MCPToolAccountError) Error() string {
	return "This app tool requires a non-empty string link_id argument"
}

// resolveMCPToolAccount mirrors Rust #42054 / mcp_tool_call/account.rs: a
// Codex Apps tool that requires an explicit account selector must receive a
// non-empty string link_id argument (kept verbatim, only trim-checked); other
// Apps tools use the top-level catalog `link_id` metadata entry.
func resolveMCPToolAccount(toolInfo *MCPToolInfo, arguments any) (string, error) {
	if toolInfo == nil {
		return "", nil
	}
	if requiresExplicitLinkID(toolInfo) {
		linkID := linkIDFromArguments(arguments)
		if linkID == "" {
			return "", MCPToolAccountError{}
		}
		return linkID, nil
	}
	if catalog, ok := catalogLinkID(toolInfo); ok {
		return catalog, nil
	}
	return "", nil
}

func codexAppsToolMeta(meta any) map[string]any {
	base := metadataMap(meta)
	if base == nil {
		return nil
	}
	for _, key := range []string{"_codex_apps", "codex_apps", "codexApps"} {
		if nested := metadataMap(base[key]); nested != nil {
			return nested
		}
	}
	return nil
}

func linkIDFromArguments(arguments any) string {
	switch value := arguments.(type) {
	case map[string]any:
		linkID, ok := value["link_id"].(string)
		if !ok || strings.TrimSpace(linkID) == "" {
			return ""
		}
		return linkID
	case json.RawMessage:
		var decoded map[string]any
		if json.Unmarshal(value, &decoded) == nil {
			return linkIDFromArguments(decoded)
		}
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			return linkIDFromArguments(decoded)
		}
	}
	return ""
}
