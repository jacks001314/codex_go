package tea

import "testing"

// Rust #68742: P pastes before the cursor; a linewise register pastes above the
// current line.
func TestVimPasteBeforeLikeRust(t *testing.T) {
	model := vimTestModel("one two")
	model.composer.SetCursorColumn(4)
	model.vimYank = "X"
	model.vimYankLinewise = false
	model = vimKeyPress(model, 'P')
	if got := model.composer.Value(); got != "one Xtwo" {
		t.Fatalf("characterwise P = %q, want one Xtwo", got)
	}

	model = vimTestModel("one\ntwo")
	model.composer.CursorUp()
	model.composer.SetCursorColumn(0)
	model.vimYank = "alpha\n"
	model.vimYankLinewise = true
	model = vimKeyPress(model, 'P')
	if got := model.composer.Value(); got != "alpha\none\ntwo" {
		t.Fatalf("linewise P = %q, want alpha\\none\\ntwo", got)
	}
	if line := model.composer.Line(); line != 0 {
		t.Fatalf("cursor line after linewise P = %d, want the pasted line", line)
	}
}

// X deletes the character before the cursor and leaves a line break alone.
func TestVimDeleteCharBackwardLikeRust(t *testing.T) {
	model := vimTestModel("abc")
	model.composer.SetCursorColumn(1)
	model = vimKeyPress(model, 'X')
	if got := model.composer.Value(); got != "bc" {
		t.Fatalf("X value = %q, want bc", got)
	}
	if column := vimCursorColumn(model); column != 0 {
		t.Fatalf("X cursor = %d, want 0", column)
	}
	model = vimKeyPress(model, 'X')
	if got := model.composer.Value(); got != "bc" {
		t.Fatalf("X at line start changed %q", got)
	}
}

// S clears the current line and enters insert mode at its start.
func TestVimSubstituteLineLikeRust(t *testing.T) {
	model := vimTestModel("alpha\nbeta")
	model.composer.SetCursorColumn(2)
	model = vimKeyPress(model, 'S')
	if got := model.composer.Value(); got != "alpha\n" {
		t.Fatalf("S value = %q, want alpha newline", got)
	}
	if !model.vimInsert {
		t.Fatal("S did not enter insert mode")
	}
	if line, column := model.composer.Line(), vimCursorColumn(model); line != 1 || column != 0 {
		t.Fatalf("S cursor = %d:%d, want 1:0", line, column)
	}
}
