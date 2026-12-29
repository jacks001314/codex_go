package turn

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/mcp"
	"codex_go/model"
	"codex_go/tool"
)

func TestMCPResourceToolsMatchRustSurface(t *testing.T) {
	registry := tool.NewRegistry()
	if err := registerMCPResourceHandlers(registry, mcp.NewMCPService(nil), nil); err != nil {
		t.Fatalf("registerMCPResourceHandlers() error = %v", err)
	}
	for _, name := range []string{"list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"} {
		spec, ok := registry.Spec(tool.PlainName(name))
		if !ok {
			t.Fatalf("missing MCP resource tool %q", name)
		}
		if spec.InputSchema["type"] != "object" || spec.InputSchema["additionalProperties"] != false {
			t.Fatalf("%s schema = %#v", name, spec.InputSchema)
		}
	}
	read, _ := registry.Spec(tool.PlainName("read_mcp_resource"))
	required, ok := read.InputSchema["required"].([]string)
	if !ok || len(required) != 2 || required[0] != "server" || required[1] != "uri" {
		t.Fatalf("read_mcp_resource required = %#v", read.InputSchema["required"])
	}
}

func TestMCPResourceListPreservesServerNamesAcrossInventory(t *testing.T) {
	service := mcp.NewMCPService(nil)
	service.SetServer(mcp.MCPServerStatus{Server: mcp.MCPServerInfo{Name: "zeta"}, Resources: []mcp.MCPResource{{URI: "file://z", Name: "z"}}})
	service.SetServer(mcp.MCPServerStatus{Server: mcp.MCPServerInfo{Name: "alpha"}, Resources: []mcp.MCPResource{{URI: "file://a", Name: "a"}}})
	h := &mcpResourceListExecutor{service: service}
	out, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`}})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var payload mcp.ListMCPResourcesPayload
	if err := json.Unmarshal([]byte(out.Body), &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(payload.Resources) != 2 || payload.Resources[0].Server != "alpha" || payload.Resources[1].Server != "zeta" {
		t.Fatalf("resources = %#v", payload.Resources)
	}
	if out.Data["mcpToolCall"] != true || out.Data["server"] != "codex" || out.Data["tool"] != "list_mcp_resources" {
		t.Fatalf("output data = %#v, want Rust-shaped mcp_tool_call marker", out.Data)
	}
	content, ok := out.Data["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("output content = %#v", out.Data["content"])
	}
}

func TestMCPResourceListRejectsCursorWithoutServerLikeRust(t *testing.T) {
	h := &mcpResourceListExecutor{service: mcp.NewMCPService(nil)}
	_, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cursor":"next"}`}})
	if err == nil || !strings.Contains(err.Error(), "cursor can only be used when a server is specified") {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestMCPResourceReadUsesThreadScopedRootsAndPayloadErrorsLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	seenThread := ""
	service.SetRootsProvider(mcp.MCPRootsProviderFunc(func(threadID string) []mcp.MCPRoot { seenThread = threadID; return nil }))
	h := &mcpResourceReadExecutor{service: service, threadID: "thread-live"}
	if _, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadCustom}}); err == nil || !strings.Contains(err.Error(), "unsupported payload") {
		t.Fatalf("unsupported payload error = %v", err)
	}
	if _, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"server":"docs","uri":"file://x"}`}}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if seenThread != "thread-live" {
		t.Fatalf("roots provider thread = %q", seenThread)
	}
}

// TestMCPResourceReadOriginCallIDSchemaGatedLikeRust covers Rust #70172: the
// optional origin_call_id parameter is only advertised when the caller passes
// the apps_resource_links gate, while required stays server/uri.
func TestMCPResourceReadOriginCallIDSchemaGatedLikeRust(t *testing.T) {
	off := &mcpResourceReadExecutor{service: mcp.NewMCPService(nil)}
	offSpec := off.Spec()
	offProps, _ := offSpec.InputSchema["properties"].(map[string]any)
	if _, present := offProps["origin_call_id"]; present {
		t.Fatalf("disabled schema unexpectedly exposes origin_call_id: %#v", offProps)
	}
	if got := offProps["server"].(map[string]any)["description"]; got != "MCP server name exactly as configured. Must match the 'server' field returned by list_mcp_resources." {
		t.Fatalf("disabled server description = %#v", got)
	}

	on := &mcpResourceReadExecutor{service: mcp.NewMCPService(nil), includeOriginCallID: true}
	onSpec := on.Spec()
	onProps, _ := onSpec.InputSchema["properties"].(map[string]any)
	originProp, ok := onProps["origin_call_id"].(map[string]any)
	if !ok || originProp["type"] != "string" {
		t.Fatalf("enabled schema missing origin_call_id: %#v", onProps)
	}
	if got := onProps["server"].(map[string]any)["description"]; got != "MCP server name exactly as configured." {
		t.Fatalf("enabled server description = %#v", got)
	}
	if got := onProps["uri"].(map[string]any)["description"]; got != "Resource URI from a resource listing or resource_link." {
		t.Fatalf("enabled uri description = %#v", got)
	}
	required, _ := onSpec.InputSchema["required"].([]string)
	if len(required) != 2 || required[0] != "server" || required[1] != "uri" {
		t.Fatalf("required = %#v, want server/uri only", onSpec.InputSchema["required"])
	}
}

func TestMCPResourceReadOriginCallIDRequiresCodexAppsLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	for _, test := range []struct {
		name    string
		enabled bool
		server  string
	}{
		{name: "feature off", enabled: false, server: "codex_apps"},
		{name: "other server", enabled: true, server: "docs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := &mcpResourceReadExecutor{service: service, threadID: "thread-1", includeOriginCallID: test.enabled}
			raw, _ := json.Marshal(map[string]any{"server": test.server, "uri": "package://one", "origin_call_id": "call-1"})
			_, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: string(raw)}})
			if err == nil || !strings.Contains(err.Error(), "origin_call_id requires codex_apps") {
				t.Fatalf("Execute() error = %v", err)
			}
		})
	}
}

func TestMCPResourceReadOriginCallIDRejectsMissingLinkLikeRust(t *testing.T) {
	service := mcp.NewMCPService(nil)
	h := &mcpResourceReadExecutor{service: service, threadID: "thread-1", includeOriginCallID: true}
	_, err := h.Execute(context.Background(), &tool.Invocation{Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"server":"codex_apps","uri":"package://one","origin_call_id":"expired"}`}})
	if err == nil || !strings.Contains(err.Error(), "resources/read failed:") || !strings.Contains(err.Error(), "expired or does not match") {
		t.Fatalf("Execute() error = %v", err)
	}
}

// TestMCPResourceReadOriginCallIDSchemaCreatesPropertiesLikeRust pins Rust
// #70172 get_or_insert_default: a catalog override with missing or non-map
// properties still receives origin_call_id.
func TestMCPResourceReadOriginCallIDSchemaCreatesPropertiesLikeRust(t *testing.T) {
	h := &mcpResourceReadExecutor{service: mcp.NewMCPService(nil), includeOriginCallID: true}
	overrideBytes, err := json.Marshal(map[string]any{"type": "object", "properties": "not-a-map", "required": []string{"uri"}})
	if err != nil {
		t.Fatalf("marshal override: %v", err)
	}
	override := string(overrideBytes)
	h.message = &model.ToolMessage{Parameters: &override}
	spec := h.Spec()
	props, ok := spec.InputSchema["properties"].(map[string]any)
	if !ok || props["origin_call_id"] == nil {
		t.Fatalf("schema properties = %#v, want created map with origin_call_id", spec.InputSchema["properties"])
	}
}
