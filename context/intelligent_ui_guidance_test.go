package context

import "testing"

// TestResolveIntelligentUIInstructionsLikeRust mirrors Rust
// prompts/src/model_instructions_tests.rs
// `intelligent_ui_requires_a_complete_nonblank_guide_within_the_byte_limit`
// (Rust #69508). Multibyte text distinguishes a UTF-8 byte budget from a
// character count.
func TestResolveIntelligentUIInstructionsLikeRust(t *testing.T) {
	atLimit := ""
	for i := 0; i < 16*1024; i++ {
		atLimit += "é"
	}
	if len(atLimit) != MaxIntelligentUIGuidanceBytes {
		t.Fatalf("at-limit byte length = %d, want %d", len(atLimit), MaxIntelligentUIGuidanceBytes)
	}
	overLimit := atLimit + "x"
	blank := "  \n"
	empty := ""

	if got := ResolveIntelligentUIInstructions(&atLimit); got == nil || *got != atLimit {
		t.Fatalf("at-limit guide = %v, want the guide", got)
	}
	for name, guide := range map[string]*string{
		"over limit": &overLimit,
		"blank":      &blank,
		"empty":      &empty,
		"missing":    nil,
	} {
		if got := ResolveIntelligentUIInstructions(guide); got != nil {
			t.Fatalf("%s guide = %q, want absent", name, *got)
		}
	}
}
