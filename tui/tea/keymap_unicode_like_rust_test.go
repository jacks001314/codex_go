package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	keymsg "codex_go/tui/keymsg"
)

// Rust parity: #65176. A non-ASCII keypress produces the same spec the config
// layer stores for a Unicode binding, so the binding actually fires.
func TestUnicodeKeyPressProducesBindingSpecLikeRust(t *testing.T) {
	cases := []struct {
		name    string
		message keymsg.KeyMsg
		want    string
	}{
		{name: "ö", message: keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'ö'}}, want: "ö"},
		{name: "Ö", message: keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'Ö'}}, want: "shift-ö"},
		{name: "ctrl+ö", message: keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'ö'}, Mod: bubbletea.ModCtrl}, want: "ctrl-ö"},
		{name: "alt+ü", message: keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'ü'}, Alt: true}, want: "alt-ü"},
	}
	for _, testCase := range cases {
		if got := KeySpecFromKeyMsg(testCase.message); got != testCase.want {
			t.Fatalf("%s: KeySpecFromKeyMsg = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

// The config side and the event side meet on the same spelling, which is what
// makes a Unicode binding dispatch.
func TestUnicodeBindingMatchesKeyPressLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("chat", "interrupt_turn", []string{"ctrl-ö"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	spec := KeySpecFromKeyMsg(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'ö'}, Mod: bubbletea.ModCtrl})
	if spec != "ctrl-ö" {
		t.Fatalf("spec = %q, want ctrl-ö", spec)
	}
	if !codextui.KeymapActionHasBinding(config, "chat", "interrupt_turn", spec) {
		t.Fatal("the Unicode binding should match the keypress spec")
	}
	if codextui.KeymapActionHasBinding(config, "chat", "interrupt_turn", KeySpecFromKeyMsg(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'ü'}, Mod: bubbletea.ModCtrl})) {
		t.Fatal("a different Unicode key must not match")
	}
}
