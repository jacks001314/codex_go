package turn

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"codex_go/mcp"
	"codex_go/model"
	"codex_go/tool"
)

// registerMCPResourceHandlers mirrors Rust #47677 add_mcp_resource_tools: the
// three built-in resource helpers take their catalog entries from
// model_messages.tools.mcp_resources for the current model.
func registerMCPResourceHandlers(registry *tool.Registry, service *mcp.MCPService, messages *model.McpResourceToolMessages, threadID ...string) error {
	return registerMCPResourceHandlersWithNamespace(registry, service, messages, mcpResourceToolNamespaceFunctions, threadID...)
}

// MCP resource tool namespaces (Rust #67955). Models that advertise
// `deferred_mcp_resource_tools` get the three helpers grouped under
// `mcp_utils` so tool search and Code Mode can discover them instead of the
// model carrying them as direct functions every step.
const (
	mcpResourceToolsNamespace = "mcp_utils"
	// DeferredMCPResourceToolsCapability is the model opt-in Rust #67955 reads
	// from `model_info.experimental_supported_tools`.
	DeferredMCPResourceToolsCapability   = "deferred_mcp_resource_tools"
	listMCPResourcesToolName             = "list_mcp_resources"
	listMCPResourceTemplatesToolName     = "list_mcp_resource_templates"
	readMCPResourceToolName              = "read_mcp_resource"
	mcpResourceToolsNamespaceDescription = "Discover MCP resources and resource templates, and read resource contents."
)

type mcpResourceToolNamespace int

const (
	mcpResourceToolNamespaceFunctions mcpResourceToolNamespace = iota
	mcpResourceToolNamespaceMcpUtils
)

func (n mcpResourceToolNamespace) toolName(name string) tool.ToolName {
	if n == mcpResourceToolNamespaceMcpUtils {
		return tool.NamespacedName(mcpResourceToolsNamespace, name)
	}
	return tool.PlainName(name)
}

// applyNamespace stamps the namespace description and discoverable exposure a
// grouped resource tool needs; direct functions keep their previous shape.
func (n mcpResourceToolNamespace) applyNamespace(spec tool.Spec) tool.Spec {
	if n == mcpResourceToolNamespaceMcpUtils {
		spec.NamespaceDescription = mcpResourceToolsNamespaceDescription
		spec.Exposure = tool.ExposureDiscoverable
	}
	return spec
}

func registerMCPResourceHandlersWithNamespace(registry *tool.Registry, service *mcp.MCPService, messages *model.McpResourceToolMessages, namespace mcpResourceToolNamespace, threadID ...string) error {
	return registerMCPResourceHandlersWithOptions(registry, service, messages, namespace, false, threadID...)
}

// registerMCPResourceHandlersWithOptions also carries the Rust #70172
// apps_resource_links gate that exposes origin_call_id on read_mcp_resource.
func registerMCPResourceHandlersWithOptions(registry *tool.Registry, service *mcp.MCPService, messages *model.McpResourceToolMessages, namespace mcpResourceToolNamespace, includeOriginCallID bool, threadID ...string) error {
	if service == nil {
		return nil
	}
	id := ""
	if len(threadID) > 0 {
		id = strings.TrimSpace(threadID[0])
	}
	listMessages := (*model.ToolMessage)(nil)
	templateMessages := (*model.ToolMessage)(nil)
	readMessages := (*model.ToolMessage)(nil)
	if messages != nil {
		listMessages = messages.ListMCPResources
		templateMessages = messages.ListMCPResourceTemplates
		readMessages = messages.ReadMCPResource
	}
	for _, executor := range []tool.Executor{
		&mcpResourceListExecutor{service: service, threadID: id, message: listMessages, namespace: namespace}, &mcpResourceListExecutor{service: service, templates: true, threadID: id, message: templateMessages, namespace: namespace}, &mcpResourceReadExecutor{service: service, threadID: id, message: readMessages, namespace: namespace, includeOriginCallID: includeOriginCallID},
	} {
		if err := registry.Register(executor); err != nil {
			return err
		}
	}
	return nil
}

// mcpResourceToolNamespaceFor mirrors Rust #67955 add_mcp_resource_tools: a
// model opts in through `experimental_supported_tools`, and an MCP server that
// already claims `mcp_utils` keeps the helpers as direct functions so the
// namespace never mixes built-ins with third-party tools.
func mcpResourceToolNamespaceFor(options *ToolRegistryOptions) mcpResourceToolNamespace {
	if options == nil {
		return mcpResourceToolNamespaceFunctions
	}
	optedIn := false
	for _, supported := range options.ExperimentalSupportedTools {
		if supported == DeferredMCPResourceToolsCapability {
			optedIn = true
			break
		}
	}
	if !optedIn {
		return mcpResourceToolNamespaceFunctions
	}
	for _, info := range options.MCPTools {
		if strings.TrimSpace(info.CallableNamespace) == mcpResourceToolsNamespace {
			return mcpResourceToolNamespaceFunctions
		}
	}
	return mcpResourceToolNamespaceMcpUtils
}

type mcpResourceListExecutor struct {
	service   *mcp.MCPService
	templates bool
	threadID  string
	message   *model.ToolMessage
	namespace mcpResourceToolNamespace
}

func (h *mcpResourceListExecutor) Spec() tool.Spec {
	name := "list_mcp_resources"
	description := "Lists resources provided by MCP servers. Resources allow servers to share data that provides context to language models, such as files, database schemas, or application-specific information. Prefer resources over web search when possible."
	cursor := "Opaque cursor from a previous list_mcp_resources call; omit for the first page."
	if h.templates {
		name = "list_mcp_resource_templates"
		description = "Lists resource templates provided by MCP servers. Parameterized resource templates allow servers to share data that provides context to language models, such as files, database schemas, or application-specific information. Prefer resource templates over web search when possible."
		cursor = "Opaque cursor from a previous list_mcp_resource_templates call; omit for the first page."
	}
	// Rust's MCP resource list handlers override
	// `supports_parallel_tool_calls` with true.
	return h.namespace.applyNamespace(applyMCPResourceCatalogMessage(tool.Spec{Name: h.namespace.toolName(name), Description: description, Parallel: true, InputSchema: map[string]any{"type": "object", "properties": map[string]any{"server": map[string]any{"type": "string", "description": "MCP server name. Omit to list resources from every configured server."}, "cursor": map[string]any{"type": "string", "description": cursor}}, "additionalProperties": false}}, h.message))
}
func (h *mcpResourceListExecutor) Execute(ctx context.Context, inv *tool.Invocation) (*tool.Output, error) {
	_ = ctx
	if inv == nil {
		return nil, fmt.Errorf("%w: invocation is nil", tool.ErrToolInvalidCall)
	}
	if inv.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel(h.Spec().Name.Name + " handler received unsupported payload")
	}
	var a struct {
		Server string `json:"server"`
		Cursor string `json:"cursor"`
	}
	if err := inv.DecodeArguments(&a); err != nil {
		return nil, err
	}
	server := strings.TrimSpace(a.Server)
	if server == "" && strings.TrimSpace(a.Cursor) != "" {
		return nil, tool.RespondToModel("cursor can only be used when a server is specified")
	}
	detail := &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailFull}
	params := &mcp.MCPListServerStatusParams{Detail: detail}
	// Rust #60423: an aggregate discovery read reports dormant servers by name
	// instead of launching them, while an explicit server query still reads that
	// server's resources.
	params.SkipDeferredStartup = server == ""
	if h.threadID != "" {
		params.ThreadID = &h.threadID
	}
	status, err := h.service.ListStatusChecked(params)
	if err != nil {
		return nil, err
	}
	deferred := mcpDeferredServerNames(status.Data, server)
	if h.templates {
		m := map[string][]mcp.MCPResourceTemplate{}
		for _, s := range status.Data {
			if server == "" || s.Server.Name == server {
				m[s.Server.Name] = append(m[s.Server.Name], s.ResourceTemplates...)
			}
		}
		return marshalMCPResourceTool(mcp.MCPResourceTemplatesFromAllServersWithDeferred(m, deferred), effectiveResourceServer(server), h.Spec().Name.Name)
	}
	m := map[string][]mcp.MCPResource{}
	for _, s := range status.Data {
		if server == "" || s.Server.Name == server {
			m[s.Server.Name] = append(m[s.Server.Name], s.Resources...)
		}
	}
	return marshalMCPResourceTool(mcp.MCPResourcesFromAllServersWithDeferred(m, deferred), effectiveResourceServer(server), h.Spec().Name.Name)
}

// mcpDeferredServerNames collects the servers an aggregate listing reported as
// dormant. A single-server query keeps the field empty, matching Rust #60423's
// from_server payload.
func mcpDeferredServerNames(statuses []mcp.MCPServerStatus, server string) []string {
	if strings.TrimSpace(server) != "" {
		return nil
	}
	names := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status.RuntimeStatus == nil || *status.RuntimeStatus != mcp.MCPConnectionNotStarted {
			continue
		}
		name := strings.TrimSpace(status.Name)
		if name == "" {
			name = strings.TrimSpace(status.Server.Name)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

type mcpResourceReadExecutor struct {
	service             *mcp.MCPService
	threadID            string
	message             *model.ToolMessage
	namespace           mcpResourceToolNamespace
	includeOriginCallID bool
}

func (h *mcpResourceReadExecutor) Spec() tool.Spec {
	serverDescription := "MCP server name exactly as configured. Must match the 'server' field returned by list_mcp_resources."
	uriDescription := "Resource URI to read. Must be one of the URIs returned by list_mcp_resources."
	if h.includeOriginCallID {
		serverDescription = "MCP server name exactly as configured."
		uriDescription = "Resource URI from a resource listing or resource_link."
	}
	properties := map[string]any{
		"server": map[string]any{"type": "string", "description": serverDescription},
		"uri":    map[string]any{"type": "string", "description": uriDescription},
	}
	spec := tool.Spec{Name: h.namespace.toolName(readMCPResourceToolName), Description: "Read a specific resource from an MCP server given the server name and resource URI.", Parallel: true, InputSchema: map[string]any{"type": "object", "properties": properties, "required": []string{"server", "uri"}, "additionalProperties": false}}
	spec = applyMCPResourceCatalogMessage(spec, h.message)
	if h.includeOriginCallID {
		// Rust #70172: the schema gate survives catalog message overrides, so
		// insert origin_call_id after applyMCPResourceCatalogMessage. Rust's
		// get_or_insert_default creates the properties object when a catalog
		// override omitted or replaced it with a non-map value.
		properties, ok := spec.InputSchema["properties"].(map[string]any)
		if !ok || properties == nil {
			properties = map[string]any{}
			if spec.InputSchema == nil {
				spec.InputSchema = map[string]any{}
			}
			spec.InputSchema["properties"] = properties
		}
		properties["origin_call_id"] = map[string]any{
			"type":        "string",
			"description": "For a resource_link with origin_call_id, copy that ID and URI and use server 'codex_apps'. Omit for listed resources.",
		}
	}
	return h.namespace.applyNamespace(spec)
}
func (h *mcpResourceReadExecutor) Execute(ctx context.Context, inv *tool.Invocation) (*tool.Output, error) {
	_ = ctx
	if inv == nil {
		return nil, fmt.Errorf("%w: invocation is nil", tool.ErrToolInvalidCall)
	}
	if inv.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("read_mcp_resource handler received unsupported payload")
	}
	var a mcp.ReadMCPResourceArgs
	if err := inv.DecodeArguments(&a); err != nil {
		return nil, err
	}
	if err := a.Validate(); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	params := &mcp.MCPResourceReadParams{Server: a.Server, URI: a.URI}
	if h.threadID != "" {
		params.ThreadID = &h.threadID
	}
	var (
		r   *mcp.MCPResourceReadResponse
		err error
	)
	if a.OriginCallID != nil {
		if !h.includeOriginCallID || strings.TrimSpace(a.Server) != mcp.RuntimeCodexAppsMCPServerName {
			return nil, tool.RespondToModel("origin_call_id requires codex_apps")
		}
		params.OriginCallID = *a.OriginCallID
		if h.threadID == "" {
			return nil, tool.RespondToModel("resources/read failed: originCallId requires threadId")
		}
		r, err = h.service.ReadResourceForLink(*a.OriginCallID, params)
	} else {
		r, err = h.service.ReadResource(params)
	}
	if err != nil {
		return nil, tool.RespondToModel(fmt.Sprintf("resources/read failed: %v", err))
	}
	return marshalMCPResourceTool(mcp.ReadResourcePayloadFromResponse(a.Server, r), a.Server, h.Spec().Name.Name)
}

// effectiveResourceServer mirrors Rust's default "codex" pseudo-server for the
// applyMCPResourceCatalogMessage mirrors Rust mcp_resource_spec::with_model_messages
// (#47677): description and parameter overrides apply independently, and an
// invalid parameter override keeps the bundled schema with a warning.
func applyMCPResourceCatalogMessage(spec tool.Spec, message *model.ToolMessage) tool.Spec {
	if message == nil {
		return spec
	}
	if message.Description != nil {
		spec.Description = *message.Description
	}
	if message.Parameters != nil {
		schema, err := tool.ParseCatalogParameters(*message.Parameters)
		if err != nil {
			slog.Warn(
				"Invalid catalog tool parameters; using bundled parameters",
				"tool", spec.Name.Key(),
				"reason", err,
			)
		} else {
			spec.InputSchema = schema
		}
	}
	return spec
}

// built-in list_mcp_resources/list_mcp_resource_templates tools.
func effectiveResourceServer(requested string) string {
	if strings.TrimSpace(requested) != "" {
		return strings.TrimSpace(requested)
	}
	return "codex"
}

func marshalMCPResourceTool(v any, server string, toolName string) (*tool.Output, error) {
	b, e := json.Marshal(v)
	if e != nil {
		return nil, e
	}
	return &tool.Output{
		Success: true,
		Body:    string(b),
		Data: map[string]any{
			"mcpToolCall": true,
			"server":      server,
			"tool":        toolName,
			"content":     []any{map[string]any{"type": "text", "text": string(b)}},
		},
	}, nil
}
