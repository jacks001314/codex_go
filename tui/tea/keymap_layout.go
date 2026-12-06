package tea

import (
	"strings"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust parity: codex-rs/tui/src/keymap.rs `RuntimeKeymap::resolve_layout`
// (#65162).
//
// A terminal that reports the Kitty base layout identifies the physical Ctrl+C
// and Ctrl+D keys even when the active layout produces another character, so a
// Russian layout no longer loses interrupting a turn, cancelling a prompt, or
// exiting. The fallback replaces the pressed rune only when nothing focuses that
// character: raw key capture keeps what was actually pressed, and a list or
// approval surface always reserves Ctrl+C for cancellation.

// resolveKeyLayout rewrites one key event to the shortcut its physical key
// means.
func (m *Model) resolveKeyLayout(message keymsg.KeyMsg) keymsg.KeyMsg {
	fallback, ok := keymsg.BaseLayoutShortcut(keymsg.Key(message))
	if !ok {
		return message
	}
	if m.keymapCaptureActive() {
		return message
	}
	contexts := m.layoutKeymapContexts()
	if fallback.Type == keymsg.KeyCtrlC && (contexts["approval"] || contexts["list"]) {
		return keymsg.KeyMsg(fallback)
	}
	spec := keySpecFromKeyMsg(message)
	if spec == "" {
		return keymsg.KeyMsg(fallback)
	}
	if m.keymapClaimsKey(contexts, spec) || m.pendingChordClaimsKey(contexts, spec) {
		return message
	}
	return keymsg.KeyMsg(fallback)
}

// keymapCaptureActive reports Rust's KeymapContextSet::captures_raw_keys: the
// remap dialog records the character the user actually pressed.
func (m *Model) keymapCaptureActive() bool {
	return m != nil && m.modal != nil && m.modal.keymapCapture != nil
}

// layoutKeymapContexts approximates Rust's focused KeymapContextSet from the Go
// model's surface state, which is all resolveKeyLayout needs to order the
// fallback against user bindings.
func (m *Model) layoutKeymapContexts() map[string]bool {
	contexts := map[string]bool{"global": true}
	if m == nil {
		return contexts
	}
	listSurface := m.modal != nil || m.warningsView != nil
	if listSurface {
		contexts["list"] = true
	}
	if m.modal != nil && m.modal.kind == ModalKindApproval {
		contexts["approval"] = true
	}
	if m.agentsOverview != nil {
		contexts["agents"] = true
	}
	if !listSurface {
		contexts["chat"] = true
		contexts["composer"] = true
	}
	return contexts
}

// keymapClaimsKey reports whether a single binding in one of the focused
// contexts already uses spec.
func (m *Model) keymapClaimsKey(contexts map[string]bool, spec string) bool {
	if m == nil || m.keymapConfig == nil || spec == "" || len(contexts) == 0 {
		return false
	}
	filter := codextui.KeymapActionFilter{FastModeEnabled: m.featureSettings["fast_mode"]}
	for _, action := range codextui.KeymapConfigActions(filter) {
		if !contexts[action.Context] {
			continue
		}
		if codextui.KeymapActionHasBinding(m.keymapConfig, action.Context, action.Action, spec) {
			return true
		}
	}
	return false
}

// pendingChordClaimsKey reports whether the press would advance a chord that
// already started, which must keep the original event.
func (m *Model) pendingChordClaimsKey(contexts map[string]bool, spec string) bool {
	if m == nil {
		return false
	}
	prefix := strings.TrimSpace(m.activeKeyChord)
	if prefix == "" || spec == "" {
		return false
	}
	return m.keymapClaimsKey(contexts, prefix+" "+spec)
}
