package keymsg

import (
	tea "charm.land/bubbletea/v2"
)

// Rust parity: codex-rs/tui/src/key_hint.rs `base_layout_shortcut` (#65162)
// and text_selection::has_base_command_c (#71421).

// BaseLayoutShortcut reports the Ctrl+C / Ctrl+D press a terminal means when the
// active keyboard layout turned those physical keys into a non-ASCII character.
// Terminals that speak the Kitty keyboard protocol report the base (US PC-101)
// code next to the produced rune; without it a Russian layout sends Ctrl+С as
// "с" and every Ctrl+C shortcut stops matching. Command+C (Super+C) is kept as
// its original press: #71421 resolves whether the active layout binding wins
// before the selection path treats it as copy.
func BaseLayoutShortcut(key Key) (Key, bool) {
	if key.Type != KeyRunes || len(key.Runes) != 1 || key.Runes[0] < 0x80 {
		return Key{}, false
	}
	if !key.Mod.Contains(tea.ModCtrl) {
		return Key{}, false
	}
	var fallbackType KeyType
	switch key.BaseCode {
	case 'c':
		fallbackType = KeyCtrlC
	case 'd':
		fallbackType = KeyCtrlD
	default:
		return Key{}, false
	}
	fallback := key
	fallback.Type = fallbackType
	fallback.Code = key.BaseCode
	fallback.Runes = nil
	fallback.Text = ""
	fallback.ShiftedCode = 0
	fallback.BaseCode = 0
	return fallback, true
}

// HasBaseCommandC reports a non-ASCII Super press whose Kitty base layout is
// Command+C. Rust #71421 keeps this identity for routing and view guards while
// selection surfaces may suppress or allow the copy interpretation separately.
// Rust checks base_layout == Some((\'c\', SUPER)); with Bubble Tea's single
// active-modifier bitset, Shift is rejected here because a shifted active
// layout carries Shift in the same bitset. Repeated and released events never
// qualify as a fresh Command+C press.
func HasBaseCommandC(key Key) bool {
	if key.Type != KeyRunes || len(key.Runes) != 1 || key.Runes[0] < 0x80 ||
		key.IsRepeat || key.IsRelease || key.BaseCode != 'c' {
		return false
	}
	// Bubble Tea v2 has one modifier bitset for the active key. Rust checks an
	// independent base-layout modifier set, so require the Super bit and reject
	// modifiers that can never appear on its Command+C press.
	if !key.Super && !key.Mod.Contains(tea.ModSuper) {
		return false
	}
	return key.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModShift|tea.ModMeta|tea.ModHyper) == 0
}

// ClearBaseLayoutCopy removes the base-layout copy identity while preserving
// the originally pressed key, used when the active-layout binding wins.
func ClearBaseLayoutCopy(key Key) Key {
	if !HasBaseCommandC(key) {
		return key
	}
	cleared := key
	cleared.BaseCode = 0
	return cleared
}

// ApplyBaseLayoutShortcut resolves the layout for a surface with fixed
// shortcuts, mirroring Rust `Tui::prompt_event_stream`: standalone prompts do not
// consult a keymap, so they always take the fallback when the terminal reported
// one.
func ApplyBaseLayoutShortcut(key Key) Key {
	if fallback, ok := BaseLayoutShortcut(key); ok {
		return fallback
	}
	return key
}

// IsBaseCommandCLike reports a non-ASCII rune carrying BaseCode c plus Super,
// including Repeat/Release events and an active Shift bit. It is used only
// after routing recognized the press as a held layout chord, so the guard can
// swallow repeats that crossed Shift. Unrelated modifiers never qualify.
func IsBaseCommandCLike(key Key) bool {
	if key.Type != KeyRunes || len(key.Runes) != 1 || key.Runes[0] < 0x80 || key.BaseCode != 'c' {
		return false
	}
	// A held Command+C is identified by the physical base key. If a terminal
	// omits the super bit after a focus or Shift transition, the base key still
	// identifies the held press; unrelated Ctrl/Alt/Meta/Hyper combinations do
	// not.
	if !key.Super && !key.Mod.Contains(tea.ModSuper) && key.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModMeta|tea.ModHyper) != 0 {
		return false
	}
	return key.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModMeta|tea.ModHyper) == 0
}
