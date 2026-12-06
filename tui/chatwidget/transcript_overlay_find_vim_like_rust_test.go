package chatwidget

import (
	"testing"

	keymsg "codex_go/tui/keymsg"
)

func findVimRune(ch rune) keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{ch}}
}

func newFindVimOverlay(t *testing.T, content string) *TranscriptOverlay {
	t.Helper()
	overlay := NewTranscriptOverlay(80, 24, content)
	overlay.SetFindVimEnabled(true)
	overlay.BeginFind()
	return overlay
}

// Rust #65368: the opt-in filter editor accepts Vim motions and operators, so
// the query can be edited in place instead of only appended to.
func TestFindFilterVimNormalModeEditsLikeRust(t *testing.T) {
	overlay := newFindVimOverlay(t, "alpha\nbeta\ngamma")
	for _, ch := range []rune("beta") {
		overlay.HandleFindKey(findVimRune(ch))
	}
	if got := overlay.FindQuery(); got != "beta" {
		t.Fatalf("query = %q, want beta", got)
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if overlay.FindVimInsert() {
		t.Fatal("Esc did not leave insert mode")
	}
	// Normal mode: 0 then x deletes the first character.
	overlay.HandleFindKey(findVimRune('0'))
	overlay.HandleFindKey(findVimRune('x'))
	if got := overlay.FindQuery(); got != "eta" {
		t.Fatalf("query = %q, want eta", got)
	}
	// $ moves to the end, then r replaces the last character.
	overlay.HandleFindKey(findVimRune('$'))
	overlay.HandleFindKey(findVimRune('r'))
	overlay.HandleFindKey(findVimRune('A'))
	if got := overlay.FindQuery(); got != "etA" {
		t.Fatalf("query = %q, want etA", got)
	}
	// i inserts before the cursor; A appends at the end.
	overlay.HandleFindKey(findVimRune('0'))
	overlay.HandleFindKey(findVimRune('i'))
	overlay.HandleFindKey(findVimRune('z'))
	if got := overlay.FindQuery(); got != "zetA" {
		t.Fatalf("query = %q, want zetA", got)
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	overlay.HandleFindKey(findVimRune('A'))
	overlay.HandleFindKey(findVimRune('!'))
	if got := overlay.FindQuery(); got != "zetA!" {
		t.Fatalf("query = %q, want zetA!", got)
	}
}

// Insert-mode editing follows the cursor, so backspace deletes before it rather
// than trimming the tail.
func TestFindFilterVimInsertUsesCursorLikeRust(t *testing.T) {
	overlay := newFindVimOverlay(t, "alpha\nbeta")
	for _, ch := range []rune("ab") {
		overlay.HandleFindKey(findVimRune(ch))
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyLeft})
	overlay.HandleFindKey(findVimRune('X'))
	if got := overlay.FindQuery(); got != "aXb" {
		t.Fatalf("query = %q, want aXb", got)
	}
	if got := overlay.FindCursor(); got != 2 {
		t.Fatalf("cursor = %d, want 2", got)
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyHome})
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyBackspace})
	if got := overlay.FindQuery(); got != "aXb" {
		t.Fatalf("backspace at line start changed the query to %q", got)
	}
}

// The filter still resolves matches after a Vim edit, which is the point of
// editing the filter instead of retyping it.
func TestFindFilterVimEditRefiltersLikeRust(t *testing.T) {
	overlay := newFindVimOverlay(t, "alpha\nbeta\ngamma")
	for _, ch := range []rune("bet") {
		overlay.HandleFindKey(findVimRune(ch))
	}
	if overlay.FindMatchCount() != 1 {
		t.Fatalf("match count = %d, want 1 for beta", overlay.FindMatchCount())
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	overlay.HandleFindKey(findVimRune('A'))
	overlay.HandleFindKey(findVimRune('a'))
	if got := overlay.FindQuery(); got != "beta" {
		t.Fatalf("query = %q, want beta", got)
	}
	if overlay.FindMatchCount() != 1 {
		t.Fatalf("match count = %d, want 1 after the edit", overlay.FindMatchCount())
	}
}

// Vim editing is opt-in: without it the query keeps the append-and-backspace
// behaviour and Esc still cancels the search.
func TestFindFilterWithoutVimKeepsAppendBehaviourLikeRust(t *testing.T) {
	overlay := NewTranscriptOverlay(80, 24, "alpha\nbeta")
	overlay.BeginFind()
	if overlay.FindVimEnabled() || !overlay.FindVimInsert() {
		t.Fatalf("vim enabled = %v, insert = %v, want off/true", overlay.FindVimEnabled(), overlay.FindVimInsert())
	}
	for _, ch := range []rune("ab") {
		overlay.HandleFindKey(findVimRune(ch))
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyLeft})
	overlay.HandleFindKey(findVimRune('X'))
	if got := overlay.FindQuery(); got != "abX" {
		t.Fatalf("query = %q, want abX (plain editing appends)", got)
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if overlay.FindActive() {
		t.Fatal("Esc should cancel the search when Vim editing is off")
	}
}

// The preference is not search state: cancelling keeps it, and a new search
// starts in insert mode.
func TestFindFilterVimPreferenceSurvivesCancelLikeRust(t *testing.T) {
	overlay := newFindVimOverlay(t, "alpha\nbeta")
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if overlay.FindVimInsert() {
		t.Fatal("Esc did not enter normal mode")
	}
	overlay.HandleFindKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if overlay.FindActive() {
		t.Fatal("Esc in normal mode should cancel the search")
	}
	if !overlay.FindVimEnabled() {
		t.Fatal("the vim preference should survive cancelling the search")
	}
	overlay.BeginFind()
	if !overlay.FindVimInsert() {
		t.Fatal("a new search should start in insert mode")
	}
}
