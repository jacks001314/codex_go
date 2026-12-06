package tui

import (
	"strings"
	"testing"
)

// Rust parity: #65176. A binding may name any single printable character,
// including non-ASCII ones; the spec normalizes to the lowercased character so
// configuration and key events agree on one spelling.
func TestKeybindingSpecAcceptsPrintableUnicodeLikeRust(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"ö", "ö"},
		{"Ö", "ö"},
		{"ctrl-ö", "ctrl-ö"},
		{"ctrl-Ö", "ctrl-ö"},
		{"shift-ö", "shift-ö"},
		{"alt-ü", "alt-ü"},
		{"super-ñ", "super-ñ"},
		{"é", "é"},
		{"space", "space"},
		{"minus", "minus"},
		{"a", "a"},
	}
	for _, testCase := range cases {
		got, err := NormalizeKeybindingSpec(testCase.raw)
		if err != nil {
			t.Fatalf("NormalizeKeybindingSpec(%q): %v", testCase.raw, err)
		}
		if got != testCase.want {
			t.Fatalf("NormalizeKeybindingSpec(%q) = %q, want %q", testCase.raw, got, testCase.want)
		}
	}
}

// Control characters and the `-` separator must not become literal keys, and a
// multi-character cluster is not a key name either.
func TestKeybindingSpecRejectsNonPrintableUnicodeLikeRust(t *testing.T) {
	for _, raw := range []string{"\x01", "\x7f", "-", "öö", "ctrl-\x02"} {
		if spec, err := NormalizeKeybindingSpec(raw); err == nil {
			t.Fatalf("NormalizeKeybindingSpec(%q) = %q, want an error", raw, spec)
		}
	}
}

// The config layer stores the normalized Unicode spec, so later lookups and
// duplicate detection compare one spelling.
func TestKeymapConfigStoresUnicodeBindingLikeRust(t *testing.T) {
	config := NewKeymapConfig()
	if err := config.Set("chat", "interrupt_turn", []string{"ctrl-Ö"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	bindings, ok := config.Binding("chat", "interrupt_turn")
	if !ok || len(bindings) != 1 || bindings[0] != "ctrl-ö" {
		t.Fatalf("Binding = %v (ok=%v), want [ctrl-ö]", bindings, ok)
	}
	if !KeymapActionHasBinding(config, "chat", "interrupt_turn", "ctrl-ö") {
		t.Fatal("KeymapActionHasBinding should match the normalized spec")
	}
	if err := config.Set("chat", "interrupt_turn", []string{"ctrl-ö", "ctrl-Ö"}); err == nil {
		t.Fatal("Set should reject two spellings of the same Unicode binding")
	} else if !strings.Contains(err.Error(), "duplicate keybinding") {
		t.Fatalf("Set error = %v, want duplicate keybinding", err)
	}
}

// Display keeps the character, so hints render the key the user bound.
func TestUnicodeBindingDisplayLabelLikeRust(t *testing.T) {
	if got := KeybindingDisplayLabel("ctrl-ö"); !strings.HasSuffix(got, "ö") || !strings.Contains(got, ControlKeyLabel()) {
		t.Fatalf("KeybindingDisplayLabel(ctrl-ö) = %q, want the ctrl label followed by the character", got)
	}
}
