package mcp

import "strings"

// Meta keys mirror Rust's mcp_tool_call.rs constants (#45805).
const (
	mcpToolUIMetaKey                    = "ui"
	mcpToolUIResourceURIMetaKey         = "ui/resourceUri"
	mcpToolOpenAIOutputTemplateMetaKey  = "openai/outputTemplate"
	mcpToolOpenAIUIMetaKey              = "openai/ui"
	mcpToolPreferredModelDisplayModeKey = "preferredModelDisplayMode"
)

// McpAppDisplayMode mirrors Rust's `McpAppDisplayMode`: how the client should
// present an MCP app widget for this invocation.
type McpAppDisplayMode string

const (
	// McpAppDisplayModeInline is the default when the descriptor declares no
	// preference or one the client does not support.
	McpAppDisplayModeInline McpAppDisplayMode = "inline"
	// McpAppDisplayModeFullscreen requests the fullscreen presentation.
	McpAppDisplayModeFullscreen McpAppDisplayMode = "fullscreen"
)

// McpAppUI mirrors Rust's `McpAppUi`: the UI resource captured from the invoked
// descriptor plus its preferred model display mode.
type McpAppUI struct {
	ResourceURI               string            `json:"resourceUri"`
	PreferredModelDisplayMode McpAppDisplayMode `json:"preferredModelDisplayMode"`
}

// MCPAppUIFromToolMeta mirrors Rust's `get_mcp_app_resource_uri` plus the
// `mcp_tool_metadata` display-mode mapping (#45805): the resource URI comes from
// `ui.resourceUri`, then `ui/resourceUri`, then `openai/outputTemplate`. Since
// Rust #48764 the presentation is only populated when the descriptor also
// declares an explicit `inline` or `fullscreen` preference; missing or
// unsupported preferences return nil so clients can apply resource display
// defaults. Use MCPAppResourceURIFromToolMeta to read the URI independently.
func MCPAppUIFromToolMeta(meta any) *McpAppUI {
	resourceURI := mcpToolUIResourceURI(meta)
	if resourceURI == "" {
		return nil
	}
	mode, explicit := mcpToolPreferredModelDisplayMode(meta)
	if !explicit {
		return nil
	}
	return &McpAppUI{
		ResourceURI:               resourceURI,
		PreferredModelDisplayMode: mode,
	}
}

// MCPAppResourceURIFromToolMeta returns the widget resource URI declared by a
// tool descriptor, independent of any display-mode preference (Rust #48764:
// `mcpAppResourceUri` is preserved even when `mcpAppUi` is unset).
func MCPAppResourceURIFromToolMeta(meta any) string {
	return mcpToolUIResourceURI(meta)
}

func mcpToolUIResourceURI(meta any) string {
	base := metadataMap(meta)
	if base == nil {
		return ""
	}
	if ui := metadataMap(base[mcpToolUIMetaKey]); ui != nil {
		if value, ok := ui["resourceUri"].(string); ok && value != "" {
			return value
		}
	}
	if value, ok := base[mcpToolUIResourceURIMetaKey].(string); ok && value != "" {
		return value
	}
	if value, ok := base[mcpToolOpenAIOutputTemplateMetaKey].(string); ok {
		return value
	}
	return ""
}

func mcpToolPreferredModelDisplayMode(meta any) (McpAppDisplayMode, bool) {
	base := metadataMap(meta)
	if base == nil {
		return "", false
	}
	ui := metadataMap(base[mcpToolOpenAIUIMetaKey])
	if ui == nil {
		return "", false
	}
	switch stringFromMetadata(ui[mcpToolPreferredModelDisplayModeKey]) {
	case string(McpAppDisplayModeInline):
		return McpAppDisplayModeInline, true
	case string(McpAppDisplayModeFullscreen):
		return McpAppDisplayModeFullscreen, true
	default:
		return "", false
	}
}

// ImplicitAppLinkIDPrefix is the Codex Apps service's reserved prefix for
// implicit account links (Rust #42134).
const ImplicitAppLinkIDPrefix = "implicit_link::"

// IsImplicitAppLinkID reports whether a resolved app link ID is implicit.
func IsImplicitAppLinkID(linkID string) bool {
	return strings.HasPrefix(strings.TrimSpace(linkID), ImplicitAppLinkIDPrefix)
}

// MCPToolCallLinkID returns the trusted `_codex_apps` link id for a Codex Apps
// tool call, when the descriptor carries one (Rust's MCP_TOOL_LINK_ID_META_KEY).
func MCPToolCallLinkID(meta any) string {
	base := metadataMap(meta)
	if base == nil {
		return ""
	}
	for _, key := range []string{"_codex_apps", "codex_apps", "codexApps"} {
		if nested := metadataMap(base[key]); nested != nil {
			if value := stringFromMetadata(nested["link_id"]); value != "" {
				return value
			}
		}
	}
	return ""
}

func stringFromMetadata(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

// MCPAppUIFromMetadataMap decodes a captured widget presentation map (item data
// or rollout JSON) back into the typed form, reporting nil when it carries no
// resource URI.
func MCPAppUIFromMetadataMap(value map[string]any) *McpAppUI {
	if value == nil {
		return nil
	}
	resourceURI := ""
	for _, key := range []string{"resourceUri", "resource_uri"} {
		if text := stringFromMetadata(value[key]); text != "" {
			resourceURI = text
			break
		}
	}
	if resourceURI == "" {
		return nil
	}
	mode := McpAppDisplayModeInline
	for _, key := range []string{"preferredModelDisplayMode", "preferred_model_display_mode"} {
		if stringFromMetadata(value[key]) == string(McpAppDisplayModeFullscreen) {
			mode = McpAppDisplayModeFullscreen
			break
		}
	}
	return &McpAppUI{ResourceURI: resourceURI, PreferredModelDisplayMode: mode}
}

// ApplyMCPAppOutputMetadata records the MCP app presentation and the trusted
// Codex Apps identity captured for one call on the tool output's data map
// (Rust #45805 plus `McpToolCallItemMetadata::from_tool_metadata`): the widget
// presentation comes from the invoked descriptor, while the connector, link,
// app, and action identity may only be contributed by the codex_apps server.
// linkID is the account selector resolved for this call; when empty, the
// catalog-provided identity is used for legacy Apps tools.
func ApplyMCPAppOutputMetadata(data map[string]any, server string, toolMeta any, connectorID string, connectorName string, pluginID string, linkID string) {
	if data == nil {
		return
	}
	if resourceURI := MCPAppResourceURIFromToolMeta(toolMeta); resourceURI != "" {
		// Rust #48764: the legacy resource URI is preserved independently of
		// the presentation so clients can apply resource display defaults.
		data["mcp_app_resource_uri"] = resourceURI
	}
	if appUI := MCPAppUIFromToolMeta(toolMeta); appUI != nil {
		data["mcp_app_ui"] = *appUI
	}
	// Rust carries the owning plugin id for every server, not only the trusted
	// apps server.
	if value := strings.TrimSpace(pluginID); value != "" {
		data["plugin_id"] = value
	}
	if !IsCodexAppsMCPServerName(strings.TrimSpace(server)) {
		return
	}
	if strings.TrimSpace(connectorID) != "" {
		data["connector_id"] = connectorID
	}
	if strings.TrimSpace(connectorName) != "" {
		data["connector_name"] = connectorName
	}
	value := linkID
	if strings.TrimSpace(value) == "" {
		if catalog, ok := catalogLinkID(&MCPToolInfo{Meta: toolMeta}); ok {
			value = catalog
		}
	}
	if strings.TrimSpace(value) != "" {
		data["link_id"] = value
	}
	if value := mcpToolCallActionName(toolMeta); value != "" {
		data["action_name"] = value
	}
}
