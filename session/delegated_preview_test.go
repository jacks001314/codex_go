package session

import (
	"fmt"
	"testing"
	"time"
)

// Rust #50462 (codex-rs/state/src/delegated_preview_tests.rs:
// delegated_previews_unwrap_only_recognized_inputs).
func TestDelegatedPreviewsUnwrapOnlyRecognizedInputsLikeRust(t *testing.T) {
	const wrapped = "<codex_delegation>\n  <source_thread_id>source</source_thread_id>\n  <input>Check &lt;main&gt; &amp; &amp;lt;literal&amp;gt;</input>\n</codex_delegation>"
	cases := []struct {
		name      string
		namespace string
		tool      string
		text      string
		expected  string
		ok        bool
	}{
		{"app create_thread wrapped", "codex_app", "create_thread", wrapped, "Check <main> & &lt;literal&gt;", true},
		{"tui send_message_to_thread wrapped", "codex_tui", "send_message_to_thread", wrapped, "Check <main> & &lt;literal&gt;", true},
		{"plain text is returned unchanged", "codex_app", "create_thread", "plain &lt;text&gt;", "plain &lt;text&gt;", true},
		{"blank text is ignored", "codex_tui", "create_thread", "  ", "", false},
		{"other namespace is ignored", "other", "create_thread", wrapped, "", false},
		{"missing namespace is ignored", "", "create_thread", wrapped, "", false},
		{"other tool is ignored", "codex_app", "shell", wrapped, "", false},
		{"unrecognized wrapper falls back to raw text", "codex_app", "create_thread", "<codex_delegation>incomplete", "<codex_delegation>incomplete", true},
	}
	for _, tc := range cases {
		preview, ok := DelegatedOutputPreview(tc.namespace, tc.tool, tc.text)
		if preview != tc.expected || ok != tc.ok {
			t.Fatalf("%s: DelegatedOutputPreview(%q, %q, %q) = (%q, %v), want (%q, %v)",
				tc.name, tc.namespace, tc.tool, tc.text, preview, ok, tc.expected, tc.ok)
		}
	}
}

// Rust #50462 (codex-rs/thread-store/src/thread_metadata_sync_preview_tests.rs:
// delegated_output_emits_only_first_preview_in_live_patch). The first delegated
// output fills the preview and later ones never move it.
func TestDelegatedOutputEmitsOnlyFirstPreviewInLivePatchLikeRust(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	if err := store.Save(&Record{ID: "thread-1", CreatedAt: now, UpdatedAt: now, RecencyAt: now}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	for index, text := range []string{"first task", "later task"} {
		item := Item{
			ID:        fmt.Sprintf("output-%d", index),
			Type:      "function_call_output",
			Name:      "create_thread",
			Namespace: "codex_tui",
			Text: "<codex_delegation>\n  <source_thread_id>source</source_thread_id>\n  <input>" + text +
				"</input>\n</codex_delegation>",
			CreatedAt: now.Add(time.Duration(index) * time.Second),
		}
		record, err := store.AppendItems("thread-1", []Item{item})
		if err != nil {
			t.Fatalf("AppendItems() error = %v", err)
		}
		if index == 0 {
			if record.Preview != text {
				t.Fatalf("first delegated preview = %q, want %q", record.Preview, text)
			}
			continue
		}
		if record.Preview != "first task" {
			t.Fatalf("second delegated preview = %q, want %q", record.Preview, "first task")
		}
	}
}

// Rust #68719 delegated_output_preview: an explicit delegation previews only
// a text body. Automation and tool-result kinds stay hidden, and structured
// bodies are rejected even when session.Item.Text carries a lossy projection.
func TestExplicitDelegationPreviewRejectsStructuredAndMetadataLikeRust(t *testing.T) {
	plain := Item{
		Type: "function_call_output", Name: "assign", Namespace: "tasks",
		Text: "Check the build.",
		Data: map[string]any{"kind": "delegation", "output": "Check the build."},
	}
	if preview, ok := DelegatedItemPreview(&plain); !ok || preview != "Check the build." {
		t.Fatalf("explicit text preview = %q, %v", preview, ok)
	}
	compact := Item{
		Type: "function_call_output", Name: "assign", Namespace: "tasks",
		Data: map[string]any{
			"kind":   "delegation",
			"output": "<codex_delegation><source_thread_id>s</source_thread_id><source_orbit_id>o</source_orbit_id><input>Check &lt;main&gt;</input></codex_delegation>",
		},
	}
	if preview, ok := DelegatedItemPreview(&compact); !ok || preview != "Check <main>" {
		t.Fatalf("explicit compact preview = %q, %v", preview, ok)
	}
	structured := plain
	structured.Data = map[string]any{
		"kind":   "delegation",
		"output": []any{map[string]any{"type": "input_text", "text": "Check the build."}},
	}
	if preview, ok := DelegatedItemPreview(&structured); ok {
		t.Fatalf("structured explicit delegation preview = %q", preview)
	}
	blank := plain
	blank.Text = "  "
	blank.Data = map[string]any{"kind": "delegation", "output": "  "}
	if preview, ok := DelegatedItemPreview(&blank); ok {
		t.Fatalf("blank explicit delegation preview = %q", preview)
	}
	for _, kind := range []string{"automation", "toolResult", "unknown", " delegation "} {
		hidden := plain
		hidden.Data = map[string]any{"kind": kind, "output": "Check the build."}
		if preview, ok := DelegatedItemPreview(&hidden); ok {
			t.Fatalf("kind %q preview = %q", kind, preview)
		}
	}
	automation := Item{
		Type: "function_call_output", Name: "automation_run", Namespace: "agent",
		Text: "Automation: title\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: today\n\nRun checks.",
		Data: map[string]any{"kind": "automation", "output": "Automation: title\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: today\n\nRun checks."},
	}
	if preview, ok := DelegatedItemPreview(&automation); !ok || preview != "Run checks." {
		t.Fatalf("automation preview = %q, %v", preview, ok)
	}
	malformed := automation
	malformed.Text = "Automation memory: /private/run.md"
	malformed.Data = map[string]any{"kind": "automation", "output": "Automation memory: /private/run.md"}
	if preview, ok := DelegatedItemPreview(&malformed); ok {
		t.Fatalf("malformed automation preview leaked metadata: %q", preview)
	}
	unmarked := Item{
		Type: "function_call_output", Name: "auto", Namespace: "tasks", Text: "ordinary output",
	}
	if preview, ok := DelegatedItemPreview(&unmarked); ok {
		t.Fatalf("unmarked arbitrary tool preview = %q", preview)
	}
}
