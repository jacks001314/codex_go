package promptdelivery

import "testing"

func TestScheduledPromptPreview(t *testing.T) {
	for _, tc := range []struct {
		name, kind, namespace, tool, output, want string
	}{
		{"cron", "automation", "", "", "Automation: title\nAutomation ID: test\nAutomation memory: /private/run.md\nLast run: yesterday\n\nReview the reports.", "Review the reports."},
		{"legacy heartbeat", "", "agent", "automation_run", "<heartbeat>\n<automation_id>test</automation_id>\n<current_time_iso>now</current_time_iso>\n<instructions>\n    code\nsecond line\n</instructions>\n</heartbeat>", "    code\nsecond line"},
		{"malformed", "automation", "", "", "Automation memory: /private/run.md", ""},
		{"tool output", "tool_result", "agent", "automation_run", "<heartbeat><current_time_iso>now</current_time_iso><instructions>hidden</instructions></heartbeat>", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Preview(tc.kind, tc.namespace, tc.tool, tc.output)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("Preview = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

func TestDeliveredPromptKindIsClosedEnumLikeRust(t *testing.T) {
	if instructions, ok := Preview("automation", "", "", "Automation: title\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: today\n\nRun checks."); !ok || instructions != "Run checks." {
		t.Fatalf("automation instructions = %q, %v", instructions, ok)
	}
	for _, kind := range []string{"automation ", " delegation", "tool_result", "tool-result", "toolresult", "DELEGATION", "unknown"} {
		if preview, ok := Preview(kind, "codex_app", "create_thread", "<codex_delegation><source_thread_id>s</source_thread_id><input>task</input></codex_delegation>"); ok {
			t.Fatalf("Preview(%q) = %q", kind, preview)
		}
		if _, ok := AutomationInstructions(kind, "agent", "automation_run", "Automation: title\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: today\n\nRun checks."); ok {
			t.Fatalf("AutomationInstructions(%q) accepted non-canonical kind", kind)
		}
		if IsDeliveredPrompt(kind, "codex_app", "create_thread", "<codex_delegation><source_thread_id>s</source_thread_id><input>task</input></codex_delegation>") {
			t.Fatalf("IsDeliveredPrompt(%q) accepted non-canonical kind", kind)
		}
	}
	if _, ok := Preview("toolResult", "codex_app", "create_thread", "<codex_delegation><source_thread_id>s</source_thread_id><input>task</input></codex_delegation>"); ok {
		t.Fatal("toolResult produced a preview")
	}
	if IsDeliveredPrompt("toolResult", "codex_app", "create_thread", "<codex_delegation><source_thread_id>s</source_thread_id><input>task</input></codex_delegation>") {
		t.Fatal("toolResult classified as a delivered prompt")
	}
}
