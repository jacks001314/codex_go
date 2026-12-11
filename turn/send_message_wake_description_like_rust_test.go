package turn

import (
	"strings"
	"testing"

	"codex_go/agent"
	"codex_go/tool"
)

// Rust #67139 wires the wake_on_agent_messages feature into the collaboration
// tool specs, so the turn's registry describes the configured wake behavior.
func TestTurnSendMessageDescriptionFollowsWakeFeatureLikeRust(t *testing.T) {
	const wakeV2 = "Send a message to an existing agent. The message is delivered promptly and can wake an idle root if configured. Use followup_task to start a turn on an idle worker."
	description := func(t *testing.T, wake bool) string {
		t.Helper()
		options := DefaultToolRegistryOptions(t.TempDir())
		options.CodexVersion = "test"
		options.EnableAgents = true
		options.AgentVersion = agent.VersionV2
		options.AgentNamespace = agent.MultiAgentV2Namespace
		options.AgentWakeOnAgentMessages = wake
		router, err := BuildToolRouter(options)
		if err != nil {
			t.Fatalf("BuildToolRouter() error = %v", err)
		}
		spec, ok := router.Registry().Spec(tool.NamespacedName(agent.MultiAgentV2Namespace, "send_message"))
		if !ok {
			t.Fatalf("send_message was not registered")
		}
		return spec.Description
	}

	if got := description(t, true); got != wakeV2 {
		t.Fatalf("send_message description with the wake feature = %q, want %q", got, wakeV2)
	}
	withoutWake := description(t, false)
	if strings.Contains(withoutWake, "can wake an idle root") {
		t.Fatalf("send_message description without the wake feature = %q, want no wake guidance", withoutWake)
	}
}
