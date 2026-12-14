package rollout

import (
	"encoding/json"
	"testing"
)

// Rust #67995 (app-server-protocol turn_items_view::is_delivered_prompt): a
// delegated, scheduled, or automation prompt arrives as the turn's opening
// function-call output, so the envelope alone decides whether it is the prompt
// rather than a tool receipt.
func TestIsDeliveredPromptRecognizesEnvelopesLikeRust(t *testing.T) {
	delegation := "<codex_delegation>\n  <source_thread_id>source</source_thread_id>\n  <input>Inspect it.</input>\n</codex_delegation>"
	heartbeat := "<heartbeat>\n<current_time_iso>2026-01-01T00:00:00Z</current_time_iso>\n<instructions>check builds</instructions>\n</heartbeat>"
	cases := []struct {
		name      string
		namespace string
		tool      string
		output    string
		want      bool
	}{
		{"codex_app create_thread", "codex_app", "create_thread", delegation, true},
		{"codex_app send_message_to_thread", "codex_app", "send_message_to_thread", delegation, true},
		{"codex_tui create_thread", "codex_tui", "create_thread", delegation, true},
		{"codex_tui send_message_to_thread", "codex_tui", "send_message_to_thread", delegation, true},
		{"codex_app handoff_thread", "codex_app", "handoff_thread", delegation, true},
		{"cloud_threads send_message", "cloud_threads", "send_message", delegation, true},
		{"padded delegation", "codex_app", "create_thread", "\n  " + delegation + "\n", true},
		{"missing input", "codex_app", "create_thread", "<codex_delegation>\n  <source_thread_id>source</source_thread_id>\n</codex_delegation>", false},
		{"missing source", "codex_app", "create_thread", "<codex_delegation>\n  <input>Inspect it.</input>\n</codex_delegation>", false},
		{"trailing text", "codex_app", "create_thread", delegation + " done", false},
		{"handoff outside codex_app", "codex_tui", "handoff_thread", delegation, false},
		{"plain tool receipt", "codex_app", "create_thread", "thread created", false},
		{"automation_run text", "agent", "automation_run", "run the nightly report", true},
		{"automation_run blank", "agent", "automation_run", "   ", false},
		{"automation_update summary", "codex_app", "automation_update", "Automation: nightly\nAutomation ID: 42", true},
		{"automation_update heartbeat", "codex_app", "automation_update", heartbeat, true},
		{"automation_update heartbeat missing instructions", "codex_app", "automation_update", "<heartbeat>\n<current_time_iso>2026-01-01T00:00:00Z</current_time_iso>\n</heartbeat>", false},
		{"automation_update plain", "codex_app", "automation_update", "saved", false},
		{"unrelated tool", "codex_app", "list_threads", delegation, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := IsDeliveredPrompt(testCase.namespace, testCase.tool, testCase.output); got != testCase.want {
				t.Fatalf("IsDeliveredPrompt(%q, %q) = %v, want %v", testCase.namespace, testCase.tool, got, testCase.want)
			}
		})
	}
}

// Rust #41002 keeps a standalone function-call output as its own public thread
// item, which is what lets a delegated prompt survive into stored summaries.
func TestPublicThreadItemMapsFunctionCallOutputLikeRust(t *testing.T) {
	raw := json.RawMessage(`{"id":"delegated-prompt","type":"FunctionCallOutput","namespace":"codex_app","name":"create_thread","output":"prompt text"}`)
	encoded, id, publicType, err := PublicThreadItemJSONFromCore(raw)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	if id != "delegated-prompt" || publicType != "functionCallOutput" {
		t.Fatalf("id/type = %q/%q, want delegated-prompt/functionCallOutput", id, publicType)
	}
	var public struct {
		Type      string  `json:"type"`
		ID        string  `json:"id"`
		Namespace *string `json:"namespace"`
		Name      string  `json:"name"`
		Output    any     `json:"output"`
	}
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatalf("decode public item: %v", err)
	}
	if public.Type != "functionCallOutput" || public.Name != "create_thread" {
		t.Fatalf("public item = %#v", public)
	}
	if public.Namespace == nil || *public.Namespace != "codex_app" || public.Output != "prompt text" {
		t.Fatalf("public namespace/output = %#v", public)
	}
}
