package model

import (
	"encoding/json"
	"testing"
)

// TestModelMessagesIntelligentUIInstructionsLikeRust mirrors Rust protocol
// openai_models `models_response_ignores_a_malformed_intelligent_ui_guide`
// (Rust #69508): a malformed guide is ignored without discarding the model's
// other messages, and an absent or null guide stays nil.
func TestModelMessagesIntelligentUIInstructionsLikeRust(t *testing.T) {
	var valid ModelMessages
	if err := json.Unmarshal([]byte(`{"instructions_template":"Keep the model instructions.","intelligent_ui_instructions":"Use interactive controls when helpful."}`), &valid); err != nil {
		t.Fatalf("valid Unmarshal() error = %v", err)
	}
	if valid.IntelligentUIInstructions == nil || *valid.IntelligentUIInstructions != "Use interactive controls when helpful." {
		t.Fatalf("intelligent_ui_instructions = %#v", valid.IntelligentUIInstructions)
	}
	if valid.InstructionsTemplate != "Keep the model instructions." {
		t.Fatalf("instructions_template = %q", valid.InstructionsTemplate)
	}

	var malformed ModelMessages
	if err := json.Unmarshal([]byte(`{"instructions_template":"Keep the model instructions.","intelligent_ui_instructions":{"unexpected":"object"}}`), &malformed); err != nil {
		t.Fatalf("malformed Unmarshal() error = %v", err)
	}
	if malformed.IntelligentUIInstructions != nil {
		t.Fatalf("malformed intelligent_ui_instructions = %#v, want nil", malformed.IntelligentUIInstructions)
	}
	if malformed.InstructionsTemplate != "Keep the model instructions." {
		t.Fatalf("malformed guide discarded sibling instructions: %q", malformed.InstructionsTemplate)
	}

	for _, raw := range []string{`{}`, `{"intelligent_ui_instructions":null}`} {
		var messages ModelMessages
		if err := json.Unmarshal([]byte(raw), &messages); err != nil {
			t.Fatalf("Unmarshal(%s) error = %v", raw, err)
		}
		if messages.IntelligentUIInstructions != nil {
			t.Fatalf("Unmarshal(%s) intelligent_ui_instructions = %#v, want nil", raw, messages.IntelligentUIInstructions)
		}
	}
}
