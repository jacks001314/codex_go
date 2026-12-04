package state

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPlannedActionEntryCapKeepsFittingArgumentsLikeRust covers Rust #65577: an
// MCP review whose full arguments fit the elastic planned-action entry keeps
// them, so the reviewer sees the exact action.
func TestPlannedActionEntryCapKeepsFittingArgumentsLikeRust(t *testing.T) {
	action := Action{
		Type:      "mcp_tool_call",
		Server:    "calendar",
		ToolName:  "create_event",
		Arguments: map[string]any{"title": "standup", "attendees": []any{"ada", "grace"}},
	}
	text, truncated, err := plannedActionReviewJSON(action, 4_000)
	if err != nil {
		t.Fatalf("plannedActionReviewJSON() error = %v", err)
	}
	if truncated {
		t.Fatal("a fitting action reported a truncated review")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("action JSON is not a document: %v", err)
	}
	arguments, ok := decoded["arguments"].(map[string]any)
	if !ok || arguments["title"] != "standup" {
		t.Fatalf("reviewed arguments = %#v", decoded["arguments"])
	}
	if _, previewed := decoded["arguments_preview"]; previewed {
		t.Fatal("a fitting action was previewed")
	}
	if got := guardianPlannedActionEntryTokens(text); got > 4_000 {
		t.Fatalf("entry tokens = %d, want <= 4000", got)
	}
}

// TestPlannedActionEntryCapPreviewsOversizedArgumentsLikeRust covers the
// truncating half: the metadata survives, the arguments become a marked
// beginning/end preview, and the reviewed entry fits the cap.
func TestPlannedActionEntryCapPreviewsOversizedArgumentsLikeRust(t *testing.T) {
	payload := strings.Repeat(`{"note":"keep <markers> & escapes"}`, 400)
	action := Action{
		Type:      "mcp_tool_call",
		Server:    "calendar",
		ToolName:  "create_event",
		Arguments: map[string]any{"payload": payload},
	}
	const cap = 400
	text, truncated, err := plannedActionReviewJSON(action, cap)
	if err != nil {
		t.Fatalf("plannedActionReviewJSON() error = %v", err)
	}
	if !truncated {
		t.Fatal("an oversized action reported a complete review")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("preview JSON is not a document: %v", err)
	}
	if _, present := decoded["arguments"]; present {
		t.Fatal("the preview still carries the full arguments")
	}
	preview, ok := decoded["arguments_preview"].(string)
	if !ok {
		t.Fatalf("preview = %#v", decoded["arguments_preview"])
	}
	if strings.Count(preview, guardianPlannedActionTruncationMarker) != 1 {
		t.Fatalf("preview marker count = %d", strings.Count(preview, guardianPlannedActionTruncationMarker))
	}
	head, tail, _ := strings.Cut(preview, guardianPlannedActionTruncationMarker)
	if head == "" || tail == "" {
		t.Fatalf("preview kept head %d and tail %d bytes", len(head), len(tail))
	}
	if !strings.HasPrefix(text, "{") || strings.Count(strings.TrimSpace(text), "\n") != 0 {
		t.Fatalf("preview is not one compact document: %q", text)
	}
	if decoded["server"] != "calendar" || decoded["tool_name"] != "create_event" {
		t.Fatalf("preview lost action metadata: %#v", decoded)
	}
	if got := guardianPlannedActionEntryTokens(text); got > cap {
		t.Fatalf("entry tokens = %d, want <= %d", got, cap)
	}
}

// TestPlannedActionEntryCapRefusesOversizedMetadataLikeRust covers the refusal:
// when the metadata and marker cannot fit, the review fails before a request.
func TestPlannedActionEntryCapRefusesOversizedMetadataLikeRust(t *testing.T) {
	action := Action{
		Type:      "mcp_tool_call",
		Server:    "calendar",
		ToolName:  "create_event",
		Arguments: map[string]any{"payload": strings.Repeat("p", 4_000)},
	}
	_, _, err := plannedActionReviewJSON(action, 8)
	if err == nil {
		t.Fatal("plannedActionReviewJSON() = nil error, want the entry-limit refusal")
	}
	// Rust surfaces SectionError::EvidenceLimitExceeded, whose text the review
	// failure message quotes verbatim.
	if got, want := err.Error(), "evidence exceeds limits for section planned_action"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

// TestPlannedActionEntryCapCompactsFittingArgumentsLikeRust covers Rust #65577's
// second chance: a payload whose pretty rendering misses the cap still reaches
// the reviewer whole when its compact rendering fits.
func TestPlannedActionEntryCapCompactsFittingArgumentsLikeRust(t *testing.T) {
	items := make([]any, 0, 64)
	for index := 0; index < 64; index++ {
		items = append(items, "entry")
	}
	action := Action{
		Type:      "mcp_tool_call",
		Server:    "calendar",
		ToolName:  "create_event",
		Arguments: map[string]any{"items": items},
	}
	value := guardianActionJSONValue(action)
	pretty, err := formatGuardianActionValue(value, true)
	if err != nil {
		t.Fatalf("pretty action error = %v", err)
	}
	compact, err := formatGuardianActionValue(value, false)
	if err != nil {
		t.Fatalf("compact action error = %v", err)
	}
	compactTokens := guardianPlannedActionEntryTokens(compact)
	if prettyTokens := guardianPlannedActionEntryTokens(pretty); prettyTokens <= compactTokens {
		t.Fatalf("pretty entry = %d tokens, compact entry = %d; fixture cannot distinguish them", prettyTokens, compactTokens)
	}
	text, truncated, err := plannedActionReviewJSON(action, compactTokens)
	if err != nil {
		t.Fatalf("plannedActionReviewJSON() error = %v", err)
	}
	if truncated {
		t.Fatal("a compacted complete action reported a truncated review")
	}
	if strings.Contains(text, "\n") {
		t.Fatalf("reviewed action is not compact: %q", text)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatalf("action JSON is not a document: %v", err)
	}
	arguments, ok := decoded["arguments"].(map[string]any)
	if !ok || len(arguments["items"].([]any)) != len(items) {
		t.Fatalf("compacted arguments = %#v", decoded["arguments"])
	}
}

// TestPlannedActionEntryCapLeavesOtherActionsWholeLikeRust keeps the cap on MCP
// actions only: a command action still renders its complete document.
func TestPlannedActionEntryCapLeavesOtherActionsWholeLikeRust(t *testing.T) {
	command := "printf '%s' " + strings.Repeat("x", 4_000)
	text, truncated, err := plannedActionReviewJSON(Action{Type: "exec_command", Command: command, CWD: "/repo"}, 32)
	if err != nil {
		t.Fatalf("plannedActionReviewJSON() error = %v", err)
	}
	if truncated {
		t.Fatal("a non-MCP action reported a truncated review")
	}
	if !strings.Contains(text, strings.Repeat("x", 4_000)) {
		t.Fatal("a non-MCP action lost its command")
	}
}
