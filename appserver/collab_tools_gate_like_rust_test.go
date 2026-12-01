package appserver

import (
	"testing"

	"codex_go/agent"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// TestCollabToolsGateMatchesRustLikeRust covers Rust's `collab_tools_enabled`
// after #53617: `features.multi_agent_v2.disable_native_tools` hides the
// native collaboration tools for every V2 thread (root included) while the V2
// runtime and its instructions stay enabled for host-provided tools.
func TestCollabToolsGateMatchesRustLikeRust(t *testing.T) {
	cases := []struct {
		name               string
		version            agent.MultiAgentVersion
		depthLimited       bool
		disableNativeTools bool
		v2SubagentTools    bool
		v3SubagentTools    bool
		want               bool
	}{
		{name: "v1 root", version: agent.VersionV1, want: true},
		{name: "v1 depth limited", version: agent.VersionV1, depthLimited: true, want: false},
		{name: "v2 root", version: agent.VersionV2, v2SubagentTools: true, v3SubagentTools: true, want: true},
		{name: "v2 root native tools disabled", version: agent.VersionV2, disableNativeTools: true, v2SubagentTools: true, v3SubagentTools: true, want: false},
		{name: "v2 subagent without v2 model", version: agent.VersionV2, v3SubagentTools: true, want: false},
		{name: "v2 subagent with v2 model", version: agent.VersionV2, v2SubagentTools: true, v3SubagentTools: true, want: true},
		{name: "v2 subagent native tools disabled", version: agent.VersionV2, disableNativeTools: true, v2SubagentTools: true, v3SubagentTools: true, want: false},
		{name: "v2 ignores the depth limit", version: agent.VersionV2, depthLimited: true, v2SubagentTools: true, v3SubagentTools: true, want: true},
		{name: "v3 root", version: agent.VersionV3, v2SubagentTools: true, v3SubagentTools: true, want: true},
		{name: "v3 subagent without delegation support", version: agent.VersionV3, v3SubagentTools: true, want: true},
		{name: "v3 subagent with disabled model", version: agent.VersionV3, want: false},
		{name: "v3 native tools disabled", version: agent.VersionV3, disableNativeTools: true, v3SubagentTools: true, want: false},
		{name: "unset version", version: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeCollabToolsEnabled(tc.version, tc.depthLimited, tc.disableNativeTools, tc.v2SubagentTools, tc.v3SubagentTools); got != tc.want {
				t.Fatalf("runtimeCollabToolsEnabled(%q, %v, %v, %v, %v) = %v, want %v", tc.version, tc.depthLimited, tc.disableNativeTools, tc.v2SubagentTools, tc.v3SubagentTools, got, tc.want)
			}
		})
	}
}

// TestV3SubagentReportingToolsSurviveAModelWithoutDelegationLikeRust mirrors
// Rust #65076: a V3 worker keeps send_message/stop_agent unless its model
// explicitly disables multi-agent support.
func TestV3SubagentReportingToolsSurviveAModelWithoutDelegationLikeRust(t *testing.T) {
	manager := model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{
		{Slug: "catalog-v1", DisplayName: "catalog-v1", Visibility: model.VisibilityVisible, SupportedInAPI: true, MultiAgentVersion: "v1"},
		{Slug: "catalog-disabled", DisplayName: "catalog-disabled", Visibility: model.VisibilityVisible, SupportedInAPI: true, MultiAgentVersion: "disabled"},
		{Slug: "catalog-unspecified", DisplayName: "catalog-unspecified", Visibility: model.VisibilityVisible, SupportedInAPI: true},
	}})
	router := NewRuntimeRouter(RuntimeServices{Models: model.NewModelService(manager)})
	cfg := &config.Config{Values: map[string]any{}}
	tests := []struct {
		name  string
		model string
		want  bool
	}{
		{name: "v1 model", model: "catalog-v1", want: true},
		{name: "disabled model", model: "catalog-disabled", want: false},
		{name: "unspecified model", model: "catalog-unspecified", want: true},
		{name: "unknown model", model: "unknown-model", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			record := &session.Record{Metadata: session.Metadata{Model: tc.model, AgentPath: "/root/child", AgentDepth: 1}}
			if got := runtimeV3SubagentToolsEnabled(router, record, cfg); got != tc.want {
				t.Fatalf("runtimeV3SubagentToolsEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestV3WorkerToolOptionsMatchRust gates the wiring that makes the V3 worker
// contract reach the tool plan: the turn version and source are set even when
// delegation is hidden, and only a V3 worker without delegation support loses
// spawn_agent (Rust #65076).
func TestV3WorkerToolOptionsMatchRust(t *testing.T) {
	tests := []struct {
		name              string
		version           agent.MultiAgentVersion
		nativeDisabled    bool
		nonRoot           bool
		catalogVersion    agent.MultiAgentVersion
		delegationAllowed bool
		wantDelegationOff bool
	}{
		{name: "v3 worker reports without delegation", version: agent.VersionV3, nonRoot: true, delegationAllowed: false, wantDelegationOff: true},
		{name: "v3 worker with delegation support", version: agent.VersionV3, nonRoot: true, catalogVersion: agent.VersionV3, delegationAllowed: true},
		{name: "v3 root keeps delegation", version: agent.VersionV3, delegationAllowed: true},
		{name: "v3 worker with native tools disabled", version: agent.VersionV3, nonRoot: true, nativeDisabled: true, delegationAllowed: false, wantDelegationOff: true},
		{name: "v2 worker keeps the v2 surface", version: agent.VersionV2, nonRoot: true, delegationAllowed: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			options := &turn.ToolRegistryOptions{}
			configureMultiAgentToolOptions(options, tc.version, tc.nativeDisabled, tc.nonRoot, tc.catalogVersion, tc.delegationAllowed)
			if options.AgentVersion != tc.version || options.NonRootAgent != tc.nonRoot ||
				options.AgentNativeToolsDisabled != tc.nativeDisabled || options.AgentCatalogVersion != tc.catalogVersion {
				t.Fatalf("tool options = %#v", options)
			}
			if options.AgentDisableDelegation != tc.wantDelegationOff {
				t.Fatalf("AgentDisableDelegation = %v, want %v", options.AgentDisableDelegation, tc.wantDelegationOff)
			}
		})
	}
}

// TestDisableNativeToolsKeepsV2RuntimeLikeRust checks the configuration half:
// the option is parsed from `features.multi_agent_v2.disable_native_tools`
// without disabling the surrounding V2 runtime settings.
func TestDisableNativeToolsKeepsV2RuntimeLikeRust(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"features": map[string]any{"multi_agent_v2": map[string]any{
		"disable_native_tools": true,
		"wait_agent_enabled":   true,
	}}}}
	v2, err := cfg.MultiAgentV2Config(0)
	if err != nil {
		t.Fatalf("MultiAgentV2Config() error = %v", err)
	}
	if !v2.DisableNativeTools || !v2.WaitAgentEnabled {
		t.Fatalf("v2 config = %#v, want disable_native_tools and wait_agent_enabled", v2)
	}
}
