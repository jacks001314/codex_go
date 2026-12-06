package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

// russianShortcut is the Kitty keyboard-protocol event a Russian layout sends
// for a Ctrl shortcut: the produced Cyrillic rune plus the US PC-101 base code
// (Rust #65162 KeyEvent.base_layout).
func russianShortcut(base rune, active rune) bubbletea.Msg {
	return bubbletea.KeyPressMsg(bubbletea.Key{Code: active, BaseCode: base, Mod: bubbletea.ModCtrl})
}

func newKeyboardLayoutTestModel() *Model {
	return NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30})
}

// Rust #65162: a Russian layout's Ctrl+С must still interrupt the running turn.
func TestRussianLayoutCtrlCInterruptsTurnLikeRust(t *testing.T) {
	model := newKeyboardLayoutTestModel()
	interrupted := 0
	model.onInterrupt = func() bubbletea.Cmd {
		interrupted++
		return nil
	}
	model.State.Status = "running"

	model.Update(russianShortcut('c', 'с'))

	if interrupted != 1 {
		t.Fatalf("interrupts = %d, want 1", interrupted)
	}
}

// Rust #65162: a Russian layout's Ctrl+Д must still exit.
func TestRussianLayoutCtrlDExitsLikeRust(t *testing.T) {
	model := newKeyboardLayoutTestModel()

	_, cmd := model.Update(russianShortcut('d', 'в'))
	if cmd == nil {
		t.Fatal("Ctrl+Д returned no command")
	}
	if _, ok := cmd().(bubbletea.QuitMsg); !ok {
		t.Fatalf("Ctrl+Д returned %T, want QuitMsg", cmd())
	}
}

// Rust #65162: list and approval surfaces reserve Ctrl+C for cancellation even
// when the active layout produces another character.
func TestRussianLayoutCtrlCCancelsApprovalLikeRust(t *testing.T) {
	model := newKeyboardLayoutTestModel()
	model.Update(ApprovalRequestMsg{ID: "russian-layout", Title: "Run command?", Command: "rm -rf build"})
	if model.modal == nil || model.modal.id != "russian-layout" {
		t.Fatalf("modal = %#v, want the approval prompt", model.modal)
	}

	model.Update(russianShortcut('c', 'с'))

	if model.modal != nil {
		t.Fatalf("modal = %#v, want Ctrl+С to cancel the approval", model.modal)
	}
}

// Rust #65162: raw key capture keeps the pressed character, so a remap dialog
// records the Cyrillic key instead of a synthetic Ctrl+C.
func TestRussianLayoutCtrlCStaysRawDuringKeymapCaptureLikeRust(t *testing.T) {
	model := newKeyboardLayoutTestModel()
	model.openKeymapCapture("chat", "interrupt_turn", keymapCaptureReplaceAll, "")
	if model.modal == nil || model.modal.keymapCapture == nil {
		t.Fatal("keymap capture did not open")
	}

	next, _ := model.Update(russianShortcut('c', 'с'))
	updated, ok := next.(*Model)
	if !ok {
		t.Fatalf("Update returned %T", next)
	}

	// The captured binding keeps the Cyrillic key. Recording `ctrl-c` would mean
	// the layout fallback rewrote the press, which is what #65162 forbids; since
	// #65176 makes a Unicode character a valid key, the pinned spec itself is the
	// observable proof that the original event survived.
	bindings, ok := updated.keymapConfig.Binding("chat", "interrupt_turn")
	if !ok || len(bindings) != 1 {
		t.Fatalf("bindings = %v (ok=%v), want one captured unicode binding", bindings, ok)
	}
	if bindings[0] != "ctrl-с" {
		t.Fatalf("captured binding = %q, want ctrl-с (the pressed Cyrillic key)", bindings[0])
	}
	if strings.Contains(updated.notice, "ctrl-c") {
		t.Fatalf("notice = %q, want no synthetic ctrl-c", updated.notice)
	}
}

// Rust #65162: an ASCII Ctrl+C keeps its meaning, so the fallback never rewrites
// presses the terminal already resolved.
func TestAsciiCtrlCStillInterruptsTurnLikeRust(t *testing.T) {
	model := newKeyboardLayoutTestModel()
	interrupted := 0
	model.onInterrupt = func() bubbletea.Cmd {
		interrupted++
		return nil
	}
	model.State.Status = "running"

	model.Update(bubbletea.KeyPressMsg(bubbletea.Key{Code: 'c', Mod: bubbletea.ModCtrl}))

	if interrupted != 1 {
		t.Fatalf("interrupts = %d, want 1", interrupted)
	}
}
