package keymsg

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// Rust #65162 key_hint::base_layout_shortcut: with a Russian layout Ctrl+C and
// Ctrl+D arrive as Cyrillic runes plus the US PC-101 base code.
func TestBaseLayoutShortcutResolvesCyrillicCtrlKeysLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		active rune
		base   rune
		want   KeyType
	}{
		{name: "ctrl+c", active: 'с', base: 'c', want: KeyCtrlC},
		{name: "ctrl+d", active: 'в', base: 'd', want: KeyCtrlD},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := Key{Type: KeyRunes, Runes: []rune{tc.active}, BaseCode: tc.base, Mod: tea.ModCtrl}
			fallback, ok := BaseLayoutShortcut(key)
			if !ok {
				t.Fatalf("BaseLayoutShortcut(%q with base %q) = no fallback", tc.active, tc.base)
			}
			if fallback.Type != tc.want {
				t.Fatalf("fallback type = %v, want %v", fallback.Type, tc.want)
			}
			if got := fallback.String(); got != tc.name {
				t.Fatalf("fallback = %q, want %q", got, tc.name)
			}
			if len(fallback.Runes) != 0 {
				t.Fatalf("fallback kept runes %q, want the canonical control key", fallback.Runes)
			}
		})
	}
}

// Rust #65162 only rewrites a non-ASCII character that carries the base code for
// the Ctrl+c/d shortcut, so ASCII presses and unmodified Cyrillic typing keep
// their meaning.
func TestBaseLayoutShortcutIgnoresOtherPressesLikeRust(t *testing.T) {
	cases := []struct {
		name string
		key  Key
	}{
		{name: "ascii ctrl+c", key: Key{Type: KeyRunes, Runes: []rune{'c'}, BaseCode: 'c', Mod: tea.ModCtrl}},
		{name: "cyrillic without ctrl", key: Key{Type: KeyRunes, Runes: []rune{'с'}, BaseCode: 'c'}},
		{name: "cyrillic without base", key: Key{Type: KeyRunes, Runes: []rune{'с'}, Mod: tea.ModCtrl}},
		{name: "unrelated base key", key: Key{Type: KeyRunes, Runes: []rune{'ф'}, BaseCode: 'a', Mod: tea.ModCtrl}},
		{name: "control key type", key: Key{Type: KeyCtrlC}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if fallback, ok := BaseLayoutShortcut(tc.key); ok {
				t.Fatalf("BaseLayoutShortcut(%v) = %v, want no fallback", tc.key, fallback)
			}
			got := ApplyBaseLayoutShortcut(tc.key)
			if got.Type != tc.key.Type || got.Code != tc.key.Code || string(got.Runes) != string(tc.key.Runes) {
				t.Fatalf("ApplyBaseLayoutShortcut(%v) = %v, want the original event", tc.key, got)
			}
		})
	}
}

func TestIsCopyKeyMatchesRustLikeRust(t *testing.T) {
	ctrlC := Key{Type: KeyCtrlC}
	if !IsCopyKey(ctrlC) {
		t.Fatal("ctrl+c should be a copy key")
	}
	if !IsCopyKey(Key{Type: KeyCtrlC, Mod: tea.ModCtrl | tea.ModShift}) {
		t.Fatal("Ctrl+Shift+C should normalize to a copy key")
	}
	if IsCopyKey(Key{Type: KeyCtrlC, Mod: tea.ModCtrl | tea.ModAlt}) {
		t.Fatal("Ctrl+Alt+C must not be a copy key")
	}
	baseCmdC := Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, BaseCode: 'c', Mod: tea.ModSuper}
	if !IsCopyKey(baseCmdC) {
		t.Fatal("base-layout Command+C should be a copy key")
	}
	if IsCopyKey(Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, BaseCode: 'c', Mod: tea.ModSuper | tea.ModShift}) {
		t.Fatal("shifted active base-layout Command+C must not satisfy exact has_base_command_c")
	}
	if IsCopyKey(Key{Type: KeyRunes, Runes: []rune{'C'}, BaseCode: 'c', Mod: tea.ModSuper | tea.ModShift}) {
		t.Fatal("Super+Shift+C must not be a copy key")
	}
	if IsCopyKey(Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, BaseCode: 'c', Mod: tea.ModCtrl | tea.ModSuper}) {
		t.Fatal("Ctrl+Super+C must not be a copy key")
	}
	if !IsBaseCommandCLike(Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, BaseCode: 'c', Mod: tea.ModSuper | tea.ModShift, IsRepeat: true}) {
		t.Fatal("shifted repeat should remain recognizable as a held base Command+C")
	}
	if IsBaseCommandCLike(Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, BaseCode: 'c', Mod: tea.ModCtrl | tea.ModSuper, IsRepeat: true}) {
		t.Fatal("Ctrl+Super repeat must not be treated as a held base Command+C")
	}
	if IsCopyKey(Key{Type: KeyRunes, Runes: []rune{'ㅊ'}, Mod: tea.ModSuper}) {
		t.Fatal("active-layout Command+C without base code should not be a copy key")
	}
	ctrlShiftC := Key{Type: KeyRunes, Runes: []rune{'C'}, Mod: tea.ModCtrl | tea.ModShift}
	if !IsCopyKey(ctrlShiftC) {
		t.Fatal("Ctrl+Shift+C should be a copy key")
	}
	altC := Key{Type: KeyRunes, Runes: []rune{'c'}, Mod: tea.ModAlt}
	if IsCopyKey(altC) {
		t.Fatal("Alt+C must not be a copy key")
	}
	insert := Key{Type: KeyInsert, Mod: tea.ModCtrl}
	if !IsCopyKey(insert) {
		t.Fatal("Ctrl+Insert should be a copy key")
	}
	if IsCopyKey(Key{Type: KeyInsert, Mod: tea.ModCtrl | tea.ModAlt}) {
		t.Fatal("Ctrl+Alt+Insert must not be a copy key")
	}
	if IsCopyKey(Key{Type: KeyCtrlC, IsRelease: true}) {
		t.Fatal("release event must not be a copy key")
	}
	if !IsCopyKey(Key{Type: KeyRunes, Runes: []rune{'c'}, Mod: tea.ModCtrl}) {
		t.Fatal("Ctrl+C rune should normalize to a copy key")
	}
}
