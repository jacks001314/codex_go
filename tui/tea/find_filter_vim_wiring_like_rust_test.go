package tea

import (
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust #65368: the list filter follows the composer's /vim preference. Opening
// the pager while Vim mode is on opts the find filter in, and toggling Vim mode
// updates an overlay that is already open.
func TestTranscriptFindFilterFollowsVimModeLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	model.State.AddMessage(codextui.RoleUser, "alpha beta")
	model.openTranscriptOverlay()
	if model.overlay == nil {
		t.Fatal("overlay did not open")
	}
	if model.overlay.FindVimEnabled() {
		t.Fatal("the filter should stay plain while Vim mode is off")
	}

	model.toggleVimMode()
	if !model.overlay.FindVimEnabled() {
		t.Fatal("toggling Vim mode should opt the open filter in")
	}

	model.overlay.BeginFind()
	model.overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'b'}})
	model.overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if model.overlay.FindVimInsert() {
		t.Fatal("Esc did not reach C-normal mode")
	}
	model.overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'0'}})
	model.overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'x'}})
	if got := model.overlay.FindQuery(); got != "" {
		t.Fatalf("query = %q, want the single character deleted", got)
	}

	model.toggleVimMode()
	if model.overlay.FindVimEnabled() {
		t.Fatal("toggling Vim mode off should return the filter to plain editing")
	}
}

// A model that opens the pager while Vim mode is already on opts in immediately.
func TestTranscriptFindFilterOptsInAtOpenLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	model.vimMode = true
	model.openTranscriptOverlay()
	if model.overlay == nil {
		t.Fatal("overlay did not open")
	}
	if !model.overlay.FindVimEnabled() {
		t.Fatal("the filter should be opted in when Vim mode is already on")
	}
}
