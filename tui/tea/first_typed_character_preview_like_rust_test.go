package tea

import (
	"strings"
	"testing"
)

// Rust #65667 paints a tentative first character while its paste detector
// classifies the key. Go never holds that first key: it commits and renders it
// immediately, which provides the same visible behavior without preview state.
func TestFirstTypedCharacterIsVisibleImmediatelyLikeRust(t *testing.T) {
	model := NewModel(nil, Options{})

	model.Update(runes("j"))

	if got := model.ComposerValue(); got != "j" {
		t.Fatalf("composer after first key = %q, want the character committed immediately", got)
	}
	if rendered := model.viewString(); !strings.Contains(rendered, "j") {
		t.Fatalf("composer did not render the first typed character immediately:\n%s", rendered)
	}
}
