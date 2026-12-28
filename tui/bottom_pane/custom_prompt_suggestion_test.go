package bottompane

import (
	"testing"
	"time"
)

// TestCustomPromptTextSuggestionPrefillsLikeRust covers Rust #40495: a matching
// suggestion pre-fills the editable rename prompt and swaps the loading label
// for the applied label.
func TestCustomPromptTextSuggestionPrefillsLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "", "").
		WithTextSuggestion(7, "Generating a title suggestion\u2026", "Suggested from this conversation")
	if view.ContextLabel != "Generating a title suggestion\u2026" {
		t.Fatalf("loading label = %q", view.ContextLabel)
	}
	if !view.ApplyTextSuggestion(7, "Fix login timeout", true) {
		t.Fatal("matching suggestion was not applied")
	}
	if view.Text != "Fix login timeout" || view.Cursor() != len([]rune("Fix login timeout")) {
		t.Fatalf("text/cursor = %q/%d", view.Text, view.Cursor())
	}
	if view.ContextLabel != "Suggested from this conversation" {
		t.Fatalf("applied label = %q", view.ContextLabel)
	}
}

// TestCustomPromptTextSuggestionPreservesManualEditsLikeRust covers the
// user_edited guard: text typed before the response arrives wins.
func TestCustomPromptTextSuggestionPreservesManualEditsLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "", "").
		WithTextSuggestion(11, "Loading", "Ready")
	view.HandleRuneAt('m', time.Unix(100, 0))
	view.HandleRuneAt('y', time.Unix(101, 0))
	if !view.ApplyTextSuggestion(11, "Generated title", true) {
		t.Fatal("matching suggestion was not consumed")
	}
	if view.Text != "my" {
		t.Fatalf("text = %q, want the manual edit preserved", view.Text)
	}
	if view.ContextLabel != "" {
		t.Fatalf("loading label survived a manual edit: %q", view.ContextLabel)
	}
}

// TestCustomPromptTextSuggestionIgnoresStaleRequestsLikeRust covers request
// correlation.
func TestCustomPromptTextSuggestionIgnoresStaleRequestsLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "", "").
		WithTextSuggestion(3, "Loading", "Ready")
	if view.ApplyTextSuggestion(4, "stale title", true) {
		t.Fatal("stale request was accepted")
	}
	if view.Text != "" || view.ContextLabel != "Loading" {
		t.Fatalf("stale request changed the prompt: text=%q label=%q", view.Text, view.ContextLabel)
	}
}

// TestCustomPromptTextSuggestionPreservesPastedTextLikeRust covers explicit
// pastes marking the prompt as user-edited.
func TestCustomPromptTextSuggestionPreservesPastedTextLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "", "").
		WithTextSuggestion(5, "Loading", "Ready")
	if !view.HandlePaste("pasted name") {
		t.Fatal("paste was rejected")
	}
	view.ApplyTextSuggestion(5, "generated title", true)
	if view.Text != "pasted name" {
		t.Fatalf("text = %q, want the pasted text", view.Text)
	}
}

// TestCustomPromptTextSuggestionPreservesEditPositionInExistingNameLikeRust
// covers Rust #71323: moving the cursor into an existing name leaves the text
// unedited, so a late suggestion must not replace it or move the cursor.
func TestCustomPromptTextSuggestionPreservesEditPositionInExistingNameLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "Draft 1", "").
		WithTextSuggestion(13, "Loading", "Ready")
	view.HandleKeyAt("left", time.Unix(100, 0))
	if !view.ApplyTextSuggestion(13, "Plan", true) {
		t.Fatal("matching suggestion was not consumed")
	}
	if view.Text != "Draft 1" || view.Cursor() != len([]rune("Draft ")) {
		t.Fatalf("late suggestion changed existing name: text=%q cursor=%d", view.Text, view.Cursor())
	}
	if view.ContextLabel != "" {
		t.Fatalf("loading label survived preserving the edit position: %q", view.ContextLabel)
	}
	base := time.Unix(100, 0)
	view.HandleKeyAt("delete", base)
	view.HandleRuneAt('2', base.Add(20*time.Millisecond))
	view.HandleKeyAt("enter", base.Add(270*time.Millisecond))
	if got, ok := view.LastSubmitted(); !ok || got != "Draft 2" {
		t.Fatalf("submitted = %q ok=%v, want Draft 2", got, ok)
	}
}

// TestCustomPromptTextSuggestionPreservesVimNormalCursorLikeRust covers the
// Vim normal-mode cursor guard for late rename suggestions (Rust #71323).
func TestCustomPromptTextSuggestionPreservesVimNormalCursorLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "Draft 1", "").
		WithTextSuggestion(17, "Loading", "Ready")
	view.SetVimEnabled(true)
	view.HandleKeyAt("esc", time.Unix(100, 0))
	if view.Cursor() != len([]rune("Draft ")) {
		t.Fatalf("Vim normal cursor = %d, want %d", view.Cursor(), len([]rune("Draft ")))
	}
	if !view.ApplyTextSuggestion(17, "Plan", true) {
		t.Fatal("matching suggestion was not consumed")
	}
	if view.Text != "Draft 1" || view.Cursor() != len([]rune("Draft ")) {
		t.Fatalf("late suggestion changed Vim cursor state: text=%q cursor=%d", view.Text, view.Cursor())
	}
	view.HandleKeyAt("x", time.Unix(100, 0))
	if view.Text != "Draft " {
		t.Fatalf("x after late suggestion = %q, want Draft ", view.Text)
	}
}

// TestCustomPromptTextSuggestionAppliesAfterReturningToEndLikeRust verifies
// that moving left and back to the end before the response arrives still
// allows the prefill (Rust #71323).
func TestCustomPromptTextSuggestionAppliesAfterReturningToEndLikeRust(t *testing.T) {
	view := NewCustomPromptView("Name thread", "Type a name", "Existing", "").
		WithTextSuggestion(19, "Loading", "Ready")
	view.HandleKeyAt("left", time.Unix(100, 0))
	view.HandleKeyAt("right", time.Unix(100, 0))
	if !view.ApplyTextSuggestion(19, "Generated", true) {
		t.Fatal("matching suggestion was not consumed")
	}
	if view.Text != "Generated" || view.Cursor() != len([]rune("Generated")) {
		t.Fatalf("returned-to-end suggestion = %q/%d", view.Text, view.Cursor())
	}
	if view.ContextLabel != "Ready" {
		t.Fatalf("applied label = %q, want Ready", view.ContextLabel)
	}
}
