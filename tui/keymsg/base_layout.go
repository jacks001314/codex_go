package keymsg

import (
	tea "charm.land/bubbletea/v2"
)

// Rust parity: codex-rs/tui/src/key_hint.rs `base_layout_shortcut` (#65162).

// BaseLayoutShortcut reports the Ctrl+C / Ctrl+D press a terminal means when the
// active keyboard layout turned those physical keys into a non-ASCII character.
// Terminals that speak the Kitty keyboard protocol report the base (US PC-101)
// code next to the produced rune; without it a Russian layout sends Ctrl+С as
// "с" and every Ctrl+C shortcut stops matching.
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
