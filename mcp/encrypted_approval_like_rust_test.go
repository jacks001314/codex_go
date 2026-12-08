package mcp

import (
	"context"
	"testing"

	"codex_go/plugin"
	"codex_go/sandbox"
	"codex_go/tool"
)

// TestEncryptedMCPToolCallBlockedWithoutAllowlistedConnectorLikeRust mirrors
// Rust mcp_tool_approval_policy: a text-only approval would show the reviewer
// only ciphertext, so an encrypted call is refused while the connector
// allowlist is empty - even for the host-owned Apps server of an enabled plugin.
func TestEncryptedMCPToolCallBlockedWithoutAllowlistedConnectorLikeRust(t *testing.T) {
	enabled := true
	plugins := plugin.PluginsConfigToml{Plugins: map[string]plugin.PluginConfig{
		"drive@openai-curated": {Enabled: &enabled},
	}}
	build := func(encrypted bool, hostOwned bool) *ToolExecutor {
		text := map[string]any{"type": "string"}
		if encrypted {
			text["encrypted"] = true
		}
		return NewToolExecutor(&ToolExecutorOptions{
			Service:       NewMCPService(nil),
			ServerName:    RuntimeCodexAppsMCPServerName,
			ConnectorID:   "connector_openai_drive",
			HostOwnedApps: hostOwned,
			ToolName:      tool.NamespacedName(RuntimeCodexAppsMCPServerName, "lookup"),
			ToolInfo: &MCPToolInfo{
				Name:        "lookup",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{"text": text}},
			},
			ToolApproval: &ToolApprovalOptions{
				Handler: MCPToolApprovalHandlerFunc(func(context.Context, *MCPToolApprovalRequest) (MCPToolApprovalOutcome, error) {
					return MCPToolApprovalOutcome{Decision: MCPToolApprovalApprove}, nil
				}),
				ApprovalPolicy: sandbox.ApprovalOnRequest,
				PluginsConfig:  &plugins,
			},
		})
	}
	for _, hostOwned := range []bool{true, false} {
		denied, err := build(true, hostOwned).approveToolCallIfNeeded(context.Background(), "call-1", nil, "")
		if err != nil {
			t.Fatalf("hostOwned=%t: approveToolCallIfNeeded error = %v", hostOwned, err)
		}
		if denied == nil || denied.Success || denied.Body != MCPToolCallBlockedByAppConfigurationMessage {
			t.Fatalf("hostOwned=%t: denied = %#v, want the blocked-by-configuration output", hostOwned, denied)
		}
	}
	denied, err := build(false, true).approveToolCallIfNeeded(context.Background(), "call-1", nil, "")
	if err != nil {
		t.Fatalf("plaintext: approveToolCallIfNeeded error = %v", err)
	}
	if denied != nil {
		t.Fatalf("plaintext tool was blocked: %#v", denied)
	}
}
