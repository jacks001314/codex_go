package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

func newComposerCursorStyleModel(t *testing.T) *Model {
	t.Helper()
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	model.terminalFocused = true
	model.composer.SetValue("hey")
	return model
}

func TestComposerCursorStyleTracksVimModeAndFocusLikeRust(t *testing.T) {
	model := newComposerCursorStyleModel(t)
	if got := model.composerCursorStyleSequence(); got != "\x1b[0 q" {
		t.Fatalf("initial cursor sequence = %q, want default user shape", got)
	}
	model.vimMode = true
	if shape, blink := model.composerCursorShape(); shape != bubbletea.CursorBlock || blink {
		t.Fatalf("normal cursor = (%v, blink=%v), want steady block", shape, blink)
	}
	model.vimInsert = true
	if got := model.composerCursorStyleSequence(); got != "\x1b[6 q" {
		t.Fatalf("insert cursor sequence = %q, want steady bar", got)
	}
	model.vimInsert = false
	model.vimSearchMode = true
	if got := model.composerCursorStyleSequence(); got != "\x1b[0 q" {
		t.Fatalf("search cursor sequence = %q, want default", got)
	}
	model.vimSearchMode = false
	model.vimReplaceMode = true
	if got := model.composerCursorStyleSequence(); got != "\x1b[0 q" {
		t.Fatalf("replace cursor sequence = %q, want default", got)
	}
	model.vimReplaceMode = false
	model.terminalFocused = false
	if got := model.composerCursorStyleSequence(); got != "\x1b[0 q" {
		t.Fatalf("unfocused cursor sequence = %q, want default", got)
	}
}

func TestComposerCursorStyleKeepsBarForInteractiveFooterLikeRust(t *testing.T) {
	model := newComposerCursorStyleModel(t)
	model.vimMode = true
	model.activityFocus.active = true
	if shape, blink := model.composerCursorShape(); shape != bubbletea.CursorBar || blink {
		t.Fatalf("interactive footer cursor = (%v, blink=%v), want steady bar", shape, blink)
	}
	if got := model.composerCursorStyleSequence(); got != "\x1b[6 q" {
		t.Fatalf("interactive footer sequence = %q, want steady bar", got)
	}
}

func TestComposerCursorStyleFollowsKeyTransitionsLikeRust(t *testing.T) {
	model := newComposerCursorStyleModel(t)
	model.vimMode = true
	model.vimInsert = false
	if got := model.composerCursorStyleSequence(); got != "\x1b[2 q" {
		t.Fatalf("normal cursor sequence = %q, want steady block", got)
	}

	check := func(key string) {
		t.Helper()
		shape, blink := model.composerCursorShape()
		sequence := model.composerCursorStyleSequence()
		wantShape, wantBlink, wantSequence := composerCursorDefaultShape, false, "\x1b[0 q"
		switch key {
		case "i":
			wantShape, wantBlink, wantSequence = bubbletea.CursorBar, false, "\x1b[6 q"
		case "esc":
			wantShape, wantBlink, wantSequence = bubbletea.CursorBlock, false, "\x1b[2 q"
		case "/":
			wantShape, wantBlink, wantSequence = composerCursorDefaultShape, false, "\x1b[0 q"
		case "R":
			wantShape, wantBlink, wantSequence = composerCursorDefaultShape, false, "\x1b[0 q"
		}
		if shape != wantShape || blink != wantBlink || sequence != wantSequence {
			t.Fatalf("%s cursor = (%v, blink=%v, %q), want (%v, blink=%v, %q)",
				key, shape, blink, sequence, wantShape, wantBlink, wantSequence)
		}
	}

	model = vimKeyPress(model, 'i')
	check("i")
	model = vimEscape(model)
	check("esc")
	model = vimKeyPress(model, '/')
	check("/")
	model = vimEscape(model)
	check("esc")
	model = vimKeyPress(model, 'R')
	check("R")
	model = vimEscape(model)
	check("esc")
}

func TestComposerCursorShapeReachesBubbleTeaViewLikeRust(t *testing.T) {
	model := newComposerCursorStyleModel(t)
	model.vimMode = true

	normal := model.View()
	if normal.Cursor == nil || normal.Cursor.Shape != bubbletea.CursorBlock || normal.Cursor.Blink {
		t.Fatalf("normal View.Cursor = %#v, want steady block", normal.Cursor)
	}

	model.vimInsert = true
	insert := model.View()
	if insert.Cursor == nil || insert.Cursor.Shape != bubbletea.CursorBar || insert.Cursor.Blink {
		t.Fatalf("insert View.Cursor = %#v, want steady bar", insert.Cursor)
	}

	model.vimInsert = false
	model.composerContentRowsCache.valid = false
	if got := model.View().Cursor; got == nil || got.Shape != bubbletea.CursorBlock || got.Blink {
		t.Fatalf("return-to-normal View.Cursor = %#v, want steady block", got)
	}
}
