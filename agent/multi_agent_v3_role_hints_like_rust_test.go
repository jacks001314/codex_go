package agent

import (
	"strings"
	"testing"
)

// Rust #64750 `ResolvedMultiAgentMessages::for_roles`: a V3 agent tree resolves
// role text that names the V3 tool set, while a V2 tree keeps the V2 bases.
func TestMultiAgentRoleHintsFollowTreeVersionLikeRust(t *testing.T) {
	root, shared := MultiAgentRoleHints(VersionV3, false)
	if root != MultiAgentV3RootUsageHint || shared != MultiAgentV3SharedUsageHint {
		t.Fatalf("V3 root hints = %q / %q, want the V3 base and shared text", root, shared)
	}
	if !strings.Contains(root, "`send_message`") || strings.Contains(root, "`followup_task`") {
		t.Fatalf("V3 root base = %q, want send_message and no followup_task", root)
	}
	subagent, shared := MultiAgentRoleHints(VersionV3, true)
	if subagent != MultiAgentV3SubagentUsageHint || shared != MultiAgentV3SharedUsageHint {
		t.Fatalf("V3 subagent hints = %q / %q, want the V3 base and shared text", subagent, shared)
	}
	if !strings.Contains(subagent, "`stop_agent`") || !strings.Contains(subagent, "resumes your conversation") {
		t.Fatalf("V3 subagent base = %q, want stop_agent and the idle-resume contract", subagent)
	}

	root, shared = MultiAgentRoleHints(VersionV2, false)
	if root != MultiAgentV2RootUsageHint || shared != MultiAgentV2SharedUsageHint {
		t.Fatal("V2 root hints changed")
	}
	subagent, shared = MultiAgentRoleHints(VersionV2, true)
	if subagent != MultiAgentV2SubagentUsageHint || shared != MultiAgentV2SharedUsageHint {
		t.Fatal("V2 subagent hints changed")
	}
}

// Rust composes `{base}\n{shared}\n{wait}{concurrency}`; V2's bundled base ends
// with its own newline, so only V2 separates the identity from the shared text
// with a blank line.
func TestMultiAgentUsageHintSeparatesSharedTextLikeRust(t *testing.T) {
	v3 := MultiAgentV2UsageHint(MultiAgentV2UsageHintOptions{Version: VersionV3})
	if !strings.HasPrefix(v3, MultiAgentV3RootUsageHint+"\n"+MultiAgentV3SharedUsageHint) {
		t.Fatalf("V3 usage hint = %q, want the V3 base followed by one newline and the shared text", v3)
	}
	if strings.Contains(v3, MultiAgentV2SharedUsageHint) {
		t.Fatal("V3 usage hint kept the V2 shared text")
	}
	v2 := MultiAgentV2UsageHint(MultiAgentV2UsageHintOptions{})
	if !strings.HasPrefix(v2, MultiAgentV2RootUsageHint+"\n\n"+MultiAgentDirectOnlyUsageHint+MultiAgentV2SharedUsageHint) {
		t.Fatalf("V2 usage hint = %q, want the V2 base, a blank line, the direct-only warning and the V2 shared text", v2)
	}
	codeMode := MultiAgentV2UsageHint(MultiAgentV2UsageHintOptions{ToolsInCodeMode: true})
	if !strings.HasPrefix(codeMode, MultiAgentV2RootUsageHint+"\n\n"+MultiAgentV2SharedUsageHint) {
		t.Fatalf("V2 code-mode usage hint = %q, want the V2 base, a blank line and the V2 shared text", codeMode)
	}
	if strings.Contains(codeMode, MultiAgentDirectOnlyUsageHint) {
		t.Fatalf("V2 code-mode usage hint kept the direct-only warning: %q", codeMode)
	}
}
