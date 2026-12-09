package eventmap

// Mirrors Rust #66635 `is_legacy_warning` (core/src/context/contextual_user_message.rs),
// which replaced the three legacy warning fragment types with one text matcher
// while preserving their rules: older rollouts stored these harness warnings as
// user messages, so history reads must still hide them.

import (
	"strings"
	"testing"
)

func TestLegacyHarnessWarningsStayContextualLikeRust(t *testing.T) {
	const (
		processLimit = "Warning: The maximum number of unified exec processes you can keep open is 5"
		modelFlagged = "Warning: Your account was flagged for potentially high-risk cyber activity"
		applyPatch   = "Warning: apply_patch was requested via exec_command. Use the apply_patch tool instead of exec_command."
	)
	for _, text := range []string{
		processLimit,
		modelFlagged,
		applyPatch,
		// Rust trims once before applying all three rules.
		"  \n" + processLimit + "  ",
		"\t" + modelFlagged + "\n",
		"  " + applyPatch + "  ",
	} {
		if !IsContextualUserMessageContent([]ContentItem{{Kind: ContentInputText, Text: text}}) {
			t.Fatalf("IsContextualUserMessageContent(%q) = false, want the legacy warning hidden", text)
		}
	}
}

func TestLegacyHarnessWarningRulesKeepTheirEdgesLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name string
		text string
	}{
		// The apply_patch rule requires both the opening request and the closing
		// advice, unlike the two prefix-only rules.
		{"missing advice", "Warning: apply_patch was requested via exec_command."},
		{"wrong advice", "Warning: apply_patch was requested via exec_command. Prefer something else."},
		// All three rules match at the start of the trimmed text, never inside it.
		{"process limit inside text", "Note: " + strings.TrimPrefix("Warning: The maximum number of unified exec processes you can keep open is 5", "Warning: ")},
		{"model flag inside text", "Heads up. Warning: Your account was flagged for potentially high-risk cyber activity"},
		{"apply patch inside text", "Then: Warning: apply_patch was requested via exec_command. Use the apply_patch tool instead of exec_command."},
		{"empty", "   "},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if IsContextualUserMessageContent([]ContentItem{{Kind: ContentInputText, Text: testCase.text}}) {
				t.Fatalf("IsContextualUserMessageContent(%q) = true, want ordinary user text", testCase.text)
			}
		})
	}
}
