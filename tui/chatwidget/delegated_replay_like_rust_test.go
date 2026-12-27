package chatwidget

import (
	"regexp"
	"strings"
	"testing"

	"codex_go/appserver"
)

const delegatedReplayOutput = "<codex_delegation>\n  <source_thread_id>source-task</source_thread_id>\n  <input>Inspect `&lt;main&gt;` &amp; report</input>\n</codex_delegation>"

// TestReplayDelegatedToolOutputLikeRust mirrors Rust #41046
// parse_delegated_tool_output: only create_thread / send_message_to_thread
// outputs from the codex_tui or codex_app namespaces are treated as delegated
// prompts, and the wrapper entities decode in Rust's order.
func TestReplayDelegatedToolOutputLikeRust(t *testing.T) {
	item := appserver.ThreadItem{Type: "function_call_output", Name: "create_thread", Namespace: "codex_tui", Data: map[string]any{"output": delegatedReplayOutput}}
	source, prompt, ok := ReplayDelegatedToolOutput(item)
	if !ok || source != "source-task" || prompt != "Inspect `<main>` & report" {
		t.Fatalf("delegated = (%q,%q,%v)", source, prompt, ok)
	}

	item.Namespace = "codex_app"
	if _, _, ok := ReplayDelegatedToolOutput(item); !ok {
		t.Fatalf("codex_app namespace was rejected")
	}
	item.Namespace = "untrusted"
	if _, _, ok := ReplayDelegatedToolOutput(item); ok {
		t.Fatalf("untrusted namespace was accepted")
	}
	item.Namespace = "codex_tui"
	item.Name = "other"
	if _, _, ok := ReplayDelegatedToolOutput(item); ok {
		t.Fatalf("non-delegation tool was accepted")
	}
	item.Name = "send_message_to_thread"
	item.Data = map[string]any{"output": "plain output"}
	if _, _, ok := ReplayDelegatedToolOutput(item); ok {
		t.Fatalf("plain output was accepted")
	}
	item.Data = nil
	item.Text = "plain text"
	if _, _, ok := ReplayDelegatedToolOutput(item); ok {
		t.Fatalf("plain item text was accepted")
	}
	item.Type = "agentMessage"
	item.Text = delegatedReplayOutput
	if _, _, ok := ReplayDelegatedToolOutput(item); ok {
		t.Fatalf("non function-call-output item was accepted")
	}

	escaped := appserver.ThreadItem{Type: "function_call_output", Name: "create_thread", Namespace: "codex_tui", Text: "<codex_delegation>\n  <source_thread_id>s</source_thread_id>\n  <input>&amp;lt;literal&amp;gt;</input>\n</codex_delegation>"}
	_, prompt, ok = ReplayDelegatedToolOutput(escaped)
	if !ok || prompt != "&lt;literal&gt;" {
		t.Fatalf("escaped prompt = %q, want &lt;literal&gt;", prompt)
	}
}

// TestReplayDelegatedToolOutputCellRendersLikeRust freezes the history cell
// shape Rust's replay and transcript renderers share (#41046).
func TestReplayDelegatedToolOutputCellRendersLikeRust(t *testing.T) {
	item := appserver.ThreadItem{Type: "function_call_output", Name: "send_message_to_thread", Namespace: "codex_app", Data: map[string]any{"output": delegatedReplayOutput}}
	cell, ok := ReplayDelegatedToolOutputCell(item)
	if !ok {
		t.Fatalf("delegated output did not render")
	}
	lines := cell.DisplayLines(80)
	want := []string{"• Sent by Codex from task source-task", "  Inspect <main> & report"}
	plain := make([]string, len(lines))
	for index, line := range lines {
		plain[index] = stripDelegatedANSI(line)
	}
	if strings.Join(plain, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines = %#v, want %#v", lines, want)
	}
	if cell.RawLines()[0] != "Sent by Codex from task source-task" {
		t.Fatalf("raw lines = %#v", cell.RawLines())
	}

	if _, ok := ReplayDelegatedToolOutputCell(appserver.ThreadItem{Type: "function_call_output", Name: "other", Namespace: "codex_tui", Text: delegatedReplayOutput}); ok {
		t.Fatalf("non-delegation output rendered")
	}
}

// TestReplayFunctionCallOutputRouteLikeRust keeps replayed function outputs off
// the composer/user-message routes.
func TestReplayFunctionCallOutputRouteLikeRust(t *testing.T) {
	decision := ClassifyReplayThreadItem(ReplayThreadItemFunctionCallOutput, "", ReplayResumeInitialMessages, "turn-1", false)
	if decision.Route != ReplayItemRouteFunctionCallOutput {
		t.Fatalf("route = %q, want %q", decision.Route, ReplayItemRouteFunctionCallOutput)
	}
}

var delegatedANSIPattern = regexp.MustCompile("\x1b\\[[0-9;]*m")

// stripDelegatedANSI compares rendered text without the inline-code colour span.
func stripDelegatedANSI(text string) string {
	return delegatedANSIPattern.ReplaceAllString(text, "")
}

// Rust #68719: an explicit delegation kind renders its task even when the
// sender is not a legacy tool, unwraps the compact envelope, and never turns a
// structured output into prompt text. Automation and tool results stay hidden
// when their body is not a recognized scheduled-task envelope.
func TestReplayExplicitPromptKindsLikeRust(t *testing.T) {
	explicit := appserver.ThreadItem{
		Type: "functionCallOutput", Namespace: "tasks", Name: "assign",
		Data: map[string]any{"kind": "delegation", "output": "Check the build."},
	}
	cell, ok := ReplayDelegatedToolOutputCell(explicit)
	if !ok {
		t.Fatal("explicit delegation did not render")
	}
	lines := cell.DisplayLines(80)
	plain := make([]string, len(lines))
	for i, line := range lines {
		plain[i] = stripDelegatedANSI(line)
	}
	if strings.Join(plain, "\n") != "• Prompt\n  Check the build." {
		t.Fatalf("explicit delegation lines = %#v", plain)
	}

	compact := explicit
	compact.ID = "compact"
	compact.Data = map[string]any{
		"kind":   "delegation",
		"output": "<codex_delegation><source_thread_id>source</source_thread_id><source_orbit_id>orbit</source_orbit_id><input>Check `&lt;main&gt;`.</input></codex_delegation>",
	}
	cell, ok = ReplayDelegatedToolOutputCell(compact)
	if !ok {
		t.Fatal("compact explicit delegation did not render")
	}
	if got := strings.Join(cell.RawLines(), "\n"); got != "Prompt\nCheck `<main>`." {
		t.Fatalf("compact explicit raw lines = %q", got)
	}

	for _, kind := range []string{"toolResult", "automation", "delegation ", "unknown"} {
		item := explicit
		item.Data = map[string]any{"kind": kind, "output": "Message delivered."}
		if cell, ok := ReplayDelegatedToolOutputCell(item); ok {
			t.Fatalf("kind %q rendered as %q", kind, cell.RawLines())
		}
	}

	structured := explicit
	structured.Text = "Captured."
	structured.Data = map[string]any{
		"kind": "delegation",
		"output": []any{
			map[string]any{"type": "input_text", "text": "<codex_delegation><source_thread_id>s</source_thread_id><input>hidden</input></codex_delegation>"},
		},
	}
	if cell, ok := ReplayDelegatedToolOutputCell(structured); ok {
		t.Fatalf("structured explicit delegation rendered as %q", cell.RawLines())
	}
	if _, _, ok := ReplayDelegatedToolOutput(structured); ok {
		t.Fatal("structured explicit delegation parsed as a known-tool delegation")
	}

	known := appserver.ThreadItem{
		Type: "function_call_output", Name: "create_thread", Namespace: "codex_app",
		Data: map[string]any{"kind": "delegation", "output": "Message delivered."},
	}
	if cell, ok := ReplayDelegatedToolOutputCell(known); !ok || cell.RawLines()[0] != "Prompt" {
		t.Fatalf("known explicit delegation = %#v, ok=%v", cell, ok)
	}
	known.Data = map[string]any{
		"kind":   "delegation",
		"output": []any{map[string]any{"type": "input_text", "text": delegatedReplayOutput}},
	}
	if cell, ok := ReplayDelegatedToolOutputCell(known); ok {
		t.Fatalf("known structured explicit delegation rendered as %q", cell.RawLines())
	}

	automation := appserver.ThreadItem{
		Type: "functionCallOutput", Namespace: "agent", Name: "automation_run",
		Data: map[string]any{"kind": "automation", "output": "Automation: title\nAutomation ID: 1\nAutomation memory: /private/run.md\nLast run: now\n\nRun checks."},
	}
	cell, ok = ReplayDelegatedToolOutputCell(automation)
	if !ok {
		t.Fatal("scheduled prompt did not render")
	}
	if strings.Join(cell.RawLines(), "\n") != "Sent by scheduled task\nRun checks." {
		t.Fatalf("scheduled raw lines = %#v", cell.RawLines())
	}
	automation.Data = map[string]any{"kind": "automation", "output": "Automation memory: /private/run.md"}
	if cell, ok := ReplayDelegatedToolOutputCell(automation); ok {
		t.Fatalf("unrecognized automation body rendered as %q", cell.RawLines())
	}
}
