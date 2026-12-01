package turn

import (
	"context"
	"strings"
	"testing"

	"codex_go/agent"
	"codex_go/tool"
)

// TestV3WorkerKeepsReportingToolsLikeRust mirrors Rust #65076
// (`finalize_tool_router` and `add_collaboration_tools`): a V3 worker reports
// results with send_message and releases its slot with stop_agent, so both
// stay registered even when direct messages are disabled, while a worker whose
// model does not allow delegation loses only spawn_agent.
func TestV3WorkerKeepsReportingToolsLikeRust(t *testing.T) {
	base := DefaultToolRegistryOptions(t.TempDir())
	base.CodexVersion = "test"
	base.EnableAgents = true
	base.AgentVersion = agent.VersionV3
	base.AgentNamespace = agent.MultiAgentV2Namespace
	base.NonRootAgent = true

	names := func(t *testing.T, options *ToolRegistryOptions) map[string]bool {
		t.Helper()
		router, err := BuildToolRouter(options)
		if err != nil {
			t.Fatalf("BuildToolRouter() error = %v", err)
		}
		out := map[string]bool{}
		for _, name := range []string{"spawn_agent", "send_message", "followup_task", "wait_agent", "stop_agent", "list_agents"} {
			spec, ok := router.Registry().Spec(tool.NamespacedName(agent.MultiAgentV2Namespace, name))
			out[spec.Name.Key()] = ok && !spec.ThirdParty
		}
		return out
	}
	key := func(name string) string {
		toolName := tool.NamespacedName(agent.MultiAgentV2Namespace, name)
		return toolName.Key()
	}

	t.Run("delegation disabled keeps reporting tools", func(t *testing.T) {
		options := *base
		options.AgentDisableDelegation = true
		specs := names(t, &options)
		if !specs[key("send_message")] || !specs[key("stop_agent")] {
			t.Fatalf("V3 worker tools = %#v, want send_message and stop_agent", specs)
		}
		if specs[key("spawn_agent")] {
			t.Fatalf("V3 worker without delegation exposed spawn_agent: %#v", specs)
		}
	})

	t.Run("direct messages disabled keeps send_message", func(t *testing.T) {
		options := *base
		options.DisableDirectMessage = true
		specs := names(t, &options)
		if !specs[key("send_message")] {
			t.Fatalf("V3 worker with direct messages disabled = %#v, want send_message", specs)
		}
	})

	t.Run("native tools disabled skips the requirement", func(t *testing.T) {
		options := *base
		options.EnableAgents = false
		options.AgentNativeToolsDisabled = true
		if _, err := BuildToolRouter(&options); err != nil {
			t.Fatalf("BuildToolRouter() with native tools disabled error = %v", err)
		}
	})

	t.Run("missing reporting tool is rejected", func(t *testing.T) {
		options := *base
		registry, err := BuildToolRegistry(&options)
		if err != nil {
			t.Fatalf("BuildToolRegistry() error = %v", err)
		}
		// Model tool policy can drop a registered tool; the router must then
		// refuse to run a worker that cannot report its result.
		filtered := tool.NewRegistry()
		if spec, ok := registry.Spec(tool.NamespacedName(agent.MultiAgentV2Namespace, "stop_agent")); ok {
			if err := filtered.Register(tool.NewExecutorFunc(spec, func(context.Context, *tool.Invocation) (*tool.Output, error) { return &tool.Output{}, nil })); err != nil {
				t.Fatalf("register stop_agent: %v", err)
			}
		}
		err = requireV3WorkerReportingTools(filtered, &options)
		if err == nil || !strings.Contains(err.Error(), "V3 worker needs") {
			t.Fatalf("requireV3WorkerReportingTools() error = %v, want the V3 worker requirement", err)
		}
	})
}
