package rollout

import (
	"strings"

	"codex_go/promptdelivery"
)

// IsDeliveredPrompt reports whether a standalone function-call output carries a
// delegated, scheduled, or automation prompt (Rust #67995
// TurnItemsView::is_delivered_prompt). Such a turn opens with the tool output
// that delivered its prompt, so summaries and the first-user-item column must
// treat it as the prompt rather than as a tool receipt.
//
// Only the envelope is recognized here; clients parse the original prompt.
func IsDeliveredPrompt(namespace, name, output string) bool {
	hasField := func(open, close string) bool {
		index := strings.Index(output, open)
		return index >= 0 && strings.Contains(output[index+len(open):], close)
	}
	switch namespace + "\x00" + name {
	case "codex_app\x00create_thread", "codex_app\x00send_message_to_thread",
		"codex_tui\x00create_thread", "codex_tui\x00send_message_to_thread",
		"codex_app\x00handoff_thread", "cloud_threads\x00send_message":
		text := strings.TrimSpace(output)
		return strings.HasPrefix(text, "<codex_delegation>") &&
			hasField("<source_thread_id>", "</source_thread_id>") &&
			hasField("<input>", "</input>") &&
			strings.HasSuffix(text, "</codex_delegation>")
	case "agent\x00automation_run":
		// Core records the scheduled input itself here, never a tool receipt.
		return strings.TrimSpace(output) != ""
	case "codex_app\x00automation_update":
		trimmed := strings.TrimSpace(output)
		if strings.HasPrefix(output, "Automation: ") && strings.Contains(output, "\nAutomation ID: ") {
			return true
		}
		return strings.HasPrefix(trimmed, "<heartbeat>") &&
			hasField("<current_time_iso>", "</current_time_iso>") &&
			hasField("<instructions>", "</instructions>") &&
			strings.HasSuffix(trimmed, "</heartbeat>")
	}
	return false
}

// DeliveredPromptPreview returns the displayable task body for scheduled and
// delegated outputs. Scheduling metadata is never exposed as preview text.
func DeliveredPromptPreview(kind, namespace, name, output string) (string, bool) {
	return promptdelivery.Preview(kind, namespace, name, output)
}

// IsDeliveredPromptWithKind applies the output kind before falling back to the
// legacy namespace/name classification used by older senders.
func IsDeliveredPromptWithKind(kind, namespace, name, output string) bool {
	if kind != "" {
		switch kind {
		case "delegation", "automation":
			// Rust requires a nonblank text body for marked prompts; a structured
			// content list never opens a turn summary.
			return strings.TrimSpace(output) != ""
		case "toolResult":
			return false
		}
		return false
	}
	return IsDeliveredPrompt(namespace, name, output)
}
