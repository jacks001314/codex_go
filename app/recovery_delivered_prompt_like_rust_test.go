package app

import (
	"strings"
	"testing"

	"codex_go/appserver"
	"codex_go/session"
)

const recoveredDelegationEnvelope = "<codex_delegation>\n  <source_thread_id>source-thread</source_thread_id>\n  <input>Inspect the build &amp; report.</input>\n</codex_delegation>"

// Rust #68719: a resumed transcript renders a delegated tool output as a
// delivered prompt cell rather than a raw tool row.
func TestRecoveryRendersDelegatedAndAutomationPromptsLikeRust(t *testing.T) {
	local := interactiveSessionMessagesFromRecord(&session.Record{Items: []session.Item{{
		ID:        "delegated-1",
		Type:      "function_call_output",
		Name:      "create_thread",
		Namespace: "codex_app",
		Data: map[string]any{
			"kind":   "delegation",
			"output": "<codex_delegation><source_thread_id>source-thread</source_thread_id><input>Inspect the build.</input></codex_delegation>",
		},
	}}}, reasoningProjectionChatWidget, false)
	if len(local) != 1 || !strings.Contains(local[0].Text, "Inspect the build.") {
		t.Fatalf("local delegated transcript = %#v", local)
	}

	remoteItem := appserver.ThreadItem{
		ID:        "delegated-2",
		Type:      "functionCallOutput",
		Name:      "create_thread",
		Namespace: "codex_app",
		Output:    []byte(`"<codex_delegation><source_thread_id>source-thread</source_thread_id><input>Inspect the remote build.</input></codex_delegation>"`),
		Data:      map[string]any{"kind": "delegation"},
	}
	remote, ok := remoteTUIMessageFromThreadItemInTurn(remoteItem, reasoningProjectionChatWidget, false, "")
	if !ok || !strings.Contains(remote.Text, "Inspect the remote build.") {
		t.Fatalf("remote delegated transcript = %#v, %v", remote, ok)
	}

	automation := appserver.ThreadItem{
		ID:        "scheduled-1",
		Type:      "functionCallOutput",
		Name:      "automation_run",
		Namespace: "agent",
		Data: map[string]any{
			"kind":   "automation",
			"output": "Automation: nightly\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: today\n\nRun checks.",
		},
	}
	scheduled, ok := remoteTUIMessageFromThreadItemInTurn(automation, reasoningProjectionChatWidget, false, "")
	if !ok || !strings.Contains(scheduled.Text, "Run checks.") {
		t.Fatalf("automation transcript = %#v, %v", scheduled, ok)
	}
	if strings.Contains(scheduled.Text, "/private/run.md") || strings.Contains(scheduled.Text, "Automation memory") {
		t.Fatalf("automation transcript leaked metadata: %q", scheduled.Text)
	}

	plainTool := appserver.ThreadItem{
		ID:        "tool-1",
		Type:      "functionCallOutput",
		Name:      "exec_command",
		Namespace: "codex_app",
		Text:      "raw tool output",
		Data:      map[string]any{"kind": "toolResult", "output": "raw tool output"},
	}
	if message, ok := remoteTUIMessageFromThreadItemInTurn(plainTool, reasoningProjectionChatWidget, false, ""); ok {
		t.Fatalf("plain tool output rendered as prompt: %#v", message)
	}
	if messages := interactiveSessionMessagesFromRecord(&session.Record{Items: []session.Item{{
		ID:        "tool-2",
		Type:      "function_call_output",
		Name:      "exec_command",
		Namespace: "codex_app",
		Text:      "raw tool output",
		Data:      map[string]any{"kind": "toolResult", "output": "raw tool output"},
	}}}, reasoningProjectionChatWidget, false); len(messages) != 0 {
		t.Fatalf("local plain tool output rendered: %#v", messages)
	}
}
