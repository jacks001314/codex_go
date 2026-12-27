// Package promptdelivery extracts the human-readable task embedded in
// delegated and scheduled function-call outputs.
package promptdelivery

import "strings"

func canonicalKind(kind string) (string, bool) {
	if kind == "" {
		return "", true
	}
	switch kind {
	case "toolResult", "delegation", "automation":
		return kind, true
	default:
		return "", false
	}
}

// AutomationInstructions returns only the task body from a scheduled run's
// wrapped output. Unknown formats remain hidden because the full output also
// contains run metadata and memory paths.
func AutomationInstructions(kind, namespace, name, output string) (string, bool) {
	canonical, valid := canonicalKind(kind)
	if !valid {
		return "", false
	}
	isAutomation := false
	switch canonical {
	case "automation":
		isAutomation = true
	case "delegation", "toolResult":
		return "", false
	case "":
		isAutomation = (namespace == "agent" && name == "automation_run") ||
			(namespace == "codex_app" && name == "automation_update")
	}
	if !isAutomation {
		return "", false
	}
	instructions, ok := cronInstructions(output)
	if !ok {
		instructions, ok = heartbeatInstructions(output)
	}
	if !ok || strings.TrimSpace(instructions) == "" {
		return "", false
	}
	return instructions, true
}

func cronInstructions(text string) (string, bool) {
	parts := strings.SplitN(text, "\n", 6)
	if len(parts) != 6 ||
		!strings.HasPrefix(parts[0], "Automation: ") ||
		!strings.HasPrefix(parts[1], "Automation ID: ") ||
		!strings.HasPrefix(parts[2], "Automation memory: ") ||
		!strings.HasPrefix(parts[3], "Last run: ") ||
		strings.TrimSpace(parts[4]) != "" {
		return "", false
	}
	instructions := parts[5]
	if strings.Contains(instructions, "\nAutomation memory: ") &&
		strings.Contains(instructions, "\nLast run: ") {
		return "", false
	}
	return instructions, true
}

func heartbeatInstructions(text string) (string, bool) {
	fields, ok := strings.CutPrefix(strings.TrimSpace(text), "<heartbeat>")
	if !ok {
		return "", false
	}
	fields, ok = strings.CutSuffix(fields, "</heartbeat>")
	if !ok {
		return "", false
	}
	fields = strings.TrimSpace(fields)
	if rest, ok := strings.CutPrefix(fields, "<automation_id>"); ok {
		_, tail, found := strings.Cut(rest, "</automation_id>")
		if !found {
			return "", false
		}
		fields = strings.TrimLeft(tail, " \t\r\n")
	}
	if !strings.HasPrefix(fields, "<current_time_iso>") {
		return "", false
	}
	_, afterTime, ok := strings.Cut(fields, "</current_time_iso>")
	if !ok {
		return "", false
	}
	afterTime = strings.TrimLeft(afterTime, " \t\r\n")
	instructions, ok := strings.CutPrefix(afterTime, "<instructions>")
	if !ok {
		return "", false
	}
	instructions, ok = strings.CutSuffix(instructions, "</instructions>")
	if !ok {
		return "", false
	}
	opening, rest, ok := strings.Cut(instructions, "\n")
	if ok && strings.TrimSpace(opening) == "" {
		if last := strings.LastIndexByte(rest, '\n'); last >= 0 && strings.TrimSpace(rest[last+1:]) == "" {
			return strings.TrimSuffix(rest[:last], "\r"), true
		}
	}
	return instructions, true
}

// DelegationInput decodes the task body from a codex delegation envelope.
// The sender fields are deliberately not trusted as attribution by themselves.
func DelegationInput(text string) (string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<codex_delegation>")
	if !ok {
		return "", false
	}
	body, ok = strings.CutSuffix(body, "</codex_delegation>")
	if !ok {
		return "", false
	}
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "<source_thread_id>") {
		return "", false
	}
	_, fields, ok := strings.Cut(body, "</source_thread_id>")
	if !ok {
		return "", false
	}
	_, input, ok := strings.Cut(fields, "<input>")
	if !ok {
		return "", false
	}
	input, ok = strings.CutSuffix(input, "</input>")
	if !ok {
		return "", false
	}
	return decodeEntities(input), true
}

func decodeEntities(value string) string {
	value = strings.ReplaceAll(value, "&lt;", "<")
	value = strings.ReplaceAll(value, "&gt;", ">")
	return strings.ReplaceAll(value, "&amp;", "&")
}

// Preview returns the task text used by thread previews for scheduled or
// delegated turns. The full output is retained elsewhere.
func Preview(kind, namespace, name, output string) (string, bool) {
	if instructions, ok := AutomationInstructions(kind, namespace, name, output); ok {
		return instructions, true
	}
	canonical, valid := canonicalKind(kind)
	if !valid {
		return "", false
	}
	legacyDelegation := (namespace == "codex_app" || namespace == "codex_tui") &&
		(name == "create_thread" || name == "send_message_to_thread")
	switch canonical {
	case "delegation":
	case "":
		if !legacyDelegation {
			return "", false
		}
	default:
		return "", false
	}
	preview := output
	if input, ok := DelegationInput(output); ok {
		preview = input
	}
	if strings.TrimSpace(preview) == "" {
		return "", false
	}
	return preview, true
}

// IsDeliveredPrompt classifies a standalone function-call output as a delivered
// prompt. Classification is by envelope kind and does not require that the body
// be displayable.
func IsDeliveredPrompt(kind, namespace, name, output string) bool {
	canonical, valid := canonicalKind(kind)
	if !valid {
		return false
	}
	switch canonical {
	case "automation":
		return true
	case "delegation":
		return true
	case "toolResult":
		return false
	}
	return (namespace == "agent" && name == "automation_run") ||
		(namespace == "codex_app" && name == "automation_update") ||
		((namespace == "codex_app" || namespace == "codex_tui") &&
			(name == "create_thread" || name == "send_message_to_thread"))
}
