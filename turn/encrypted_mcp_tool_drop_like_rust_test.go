package turn

import (
	"strconv"
	"testing"

	"codex_go/jsonschema"
	"codex_go/mcp"
	"codex_go/tool"
)

// TestEncryptedMCPToolWithoutPreservedMarkerIsNotRegisteredLikeRust mirrors the
// Rust tool list: a tool whose encrypted schema cannot keep its markers within
// the budget is dropped from the registry instead of being declared plainly.
func TestEncryptedMCPToolWithoutPreservedMarkerIsNotRegisteredLikeRust(t *testing.T) {
	build := func(encrypted bool) map[string]any {
		enum := make([]any, 0, 1_000)
		for index := 0; index < 1_000; index++ {
			enum = append(enum, "value-"+strconv.Itoa(index))
		}
		metadata := map[string]any{"$ref": "#/$defs/metadata"}
		if encrypted {
			metadata["encrypted"] = true
		}
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"payload":  map[string]any{"type": "string", "enum": enum},
				"metadata": metadata,
			},
			"$defs": map[string]any{
				"metadata": map[string]any{
					"type":       "object",
					"properties": map[string]any{"value": map[string]any{"type": "string"}},
				},
			},
		}
	}
	register := func(encrypted bool, name string) *tool.Registry {
		registry := tool.NewRegistry()
		tools := []mcp.RuntimeToolInfo{{
			ServerName:   "encrypted-server",
			CallableName: name,
			Tool:         mcp.RuntimeTool{Name: name, Description: "Lookup", InputSchema: build(encrypted)},
		}}
		if err := registerMCPToolSet(registry, &ToolRegistryOptions{}, tools, tool.ExposureModelVisible); err != nil {
			t.Fatalf("registerMCPToolSet: %v", err)
		}
		return registry
	}
	if names := register(true, "encrypted_lookup").Names(); len(names) != 0 {
		t.Fatalf("encrypted tool was registered: %v", names)
	}
	if names := register(false, "plain_lookup").Names(); len(names) != 1 {
		t.Fatalf("unencrypted tool is missing: %v", names)
	}
}

// TestEncryptedHostOwnedAppsToolIsNotExposedWithoutAllowlistedConnectorLikeRust
// covers the exposure half of Rust #66308: even the host-owned Apps server of a
// connector configured with its plugin enabled stays out of the toolset while
// the encrypted-arguments allowlist is empty.
func TestEncryptedHostOwnedAppsToolIsNotExposedWithoutAllowlistedConnectorLikeRust(t *testing.T) {
	schema := func(encrypted bool) map[string]any {
		text := map[string]any{"type": "string"}
		if encrypted {
			text["encrypted"] = true
		}
		return map[string]any{"type": "object", "properties": map[string]any{"text": text}}
	}
	register := func(encrypted bool) *tool.Registry {
		registry := tool.NewRegistry()
		tools := []mcp.RuntimeToolInfo{{
			ServerName:    mcp.RuntimeCodexAppsMCPServerName,
			CallableName:  "lookup",
			ConnectorID:   "connector_openai_drive",
			HostOwnedApps: true,
			Tool:          mcp.RuntimeTool{Name: "lookup", Description: "Lookup", InputSchema: schema(encrypted)},
		}}
		// The owning plugin is explicitly enabled, which is everything Rust asks
		// of a connector beyond the allowlist entry itself.
		options := &ToolRegistryOptions{PluginsConfigValues: map[string]any{
			"plugins": map[string]any{"drive@openai-curated": map[string]any{"enabled": true}},
		}}
		if err := registerMCPToolSet(registry, options, tools, tool.ExposureModelVisible); err != nil {
			t.Fatalf("registerMCPToolSet: %v", err)
		}
		return registry
	}
	if names := register(true).Names(); len(names) != 0 {
		t.Fatalf("encrypted Apps tool was exposed: %v", names)
	}
	if names := register(false).Names(); len(names) != 1 {
		t.Fatalf("plaintext Apps tool is missing: %v", names)
	}
}

// TestSpecOverrideExecutorForwardsEncryptedInputSchemaLikeRust keeps the router's
// native-call retention reachable through the wrapper every MCP tool is
// registered with.
func TestSpecOverrideExecutorForwardsEncryptedInputSchemaLikeRust(t *testing.T) {
	inner := mcp.NewToolExecutor(&mcp.ToolExecutorOptions{
		ServerName: "encrypted-server",
		ToolInfo: &mcp.MCPToolInfo{
			Name: "lookup",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"text": map[string]any{"type": "string", "encrypted": true}},
			},
		},
	})
	wrapped := &specOverrideExecutor{Executor: inner, spec: inner.Spec()}
	schema, ok := wrapped.EncryptedInputSchema()
	if !ok || !jsonschema.HasEncryptedArguments(schema) {
		t.Fatalf("wrapped executor schema = %#v ok=%t, want the encrypted schema", schema, ok)
	}
}
