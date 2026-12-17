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
