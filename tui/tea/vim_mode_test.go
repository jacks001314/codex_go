package tea

import (
	keymsg "codex_go/tui/keymsg"
	"strings"
	"testing"

	codextui "codex_go/tui"
)

// These tests verify the Vim normal mode implemented in the tea Model
// (tui/tea/vim_mode.go), mirroring Rust's bottom_pane/chat_composer.rs Vim
// support: /vim starts the composer in normal mode, normal-mode keys dispatch
// the registered vim_normal actions (motions, insert-entering, edits, line
// yank/paste, dd/yy), insert mode types normally until Esc, and the #38907
// queued-message history-up path only fires in normal mode.

func vimTestModel(value string) *Model {
	m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36})
	m.vimMode = true
	m.vimInsert = false
	if value != "" {
		m.composer.SetValue(value)
		m.composer.SetCursorColumn(0)
	}
	return m
}

func vimCursorColumn(m *Model) int {
	info := m.composer.LineInfo()
	return info.StartColumn + info.ColumnOffset
}

func vimKeyPress(m *Model, r rune) *Model {
	updated, _ := m.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{r}})
	return updated.(*Model)
}

func vimEscape(m *Model) *Model {
	updated, _ := m.Update(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	return updated.(*Model)
}

func vimEnter(m *Model) *Model {
	updated, _ := m.Update(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	return updated.(*Model)
}

// TestVimSearchMotionsLikeRust pins the composer search motions (#41586): `/`
// enters forward search, typed runes accumulate into the query, Enter lands on
// the first match relative to the cursor, and n/N navigate (wrapping).
func TestVimSearchMotionsLikeRust(t *testing.T) {
	m := vimTestModel("hello world hello")
	m = vimKeyPress(m, '/')
	if !m.vimSearchMode {
		t.Fatalf("slash did not enter search mode")
	}
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	if m.vimSearchQuery != "hello" {
		t.Fatalf("query = %q, want hello", m.vimSearchQuery)
	}
	m = vimEnter(m)
	if m.vimSearchMode {
		t.Fatal("enter did not exit search mode")
	}
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("cursor after search = %d, want 0", got)
	}
	// n moves to the second "hello" at byte offset 12.
	m = vimKeyPress(m, 'n')
	if got := m.vimValueByteOffset(); got != 12 {
		t.Fatalf("cursor after n = %d, want 12", got)
	}
	// N moves back to the first match.
	m = vimKeyPress(m, 'N')
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("cursor after N = %d, want 0", got)
	}
	// A backward search (?) lands on the last match before the cursor.
	m = vimKeyPress(m, '?')
	if !m.vimSearchMode {
		t.Fatal("question mark did not enter search mode")
	}
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	m = vimEnter(m)
	if got := m.vimValueByteOffset(); got != 12 {
		t.Fatalf("cursor after backward search = %d, want 12", got)
	}
	// Esc in search mode cancels it.
	m = vimKeyPress(m, '/')
	if !m.vimSearchMode {
		t.Fatal("slash did not enter search mode (second)")
	}
	m = vimEscape(m)
	if m.vimSearchMode || m.vimSearchQuery != "" {
		t.Fatalf("esc did not cancel search: mode=%v query=%q", m.vimSearchMode, m.vimSearchQuery)
	}
}

// TestVimSearchQueryFooterLikeRust pins the live search-query footer (#41586): a
// forward search renders "/" + the typed query, and a backward search renders "?".
func TestVimSearchQueryFooterLikeRust(t *testing.T) {
	// Rust #50788 keeps Vim search for nonempty drafts; the empty-draft `/`
	// now opens slash commands, so the footer case needs a draft to search.
	m := vimTestModel("hello world")
	m = vimKeyPress(m, '/')
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	view := m.viewString()
	if !strings.Contains(view, "/hello") {
		t.Fatalf("view does not show the forward search footer: %q", view)
	}
	m = vimEscape(m)
	m = vimKeyPress(m, '?')
	for _, r := range "world" {
		m = vimKeyPress(m, r)
	}
	view = m.viewString()
	if !strings.Contains(view, "?world") {
		t.Fatalf("view does not show the backward search footer: %q", view)
	}
}

// TestVimEmptyNormalSlashOpensCommandsLikeRust mirrors Rust #50788
// (tui/src/bottom_pane/chat_composer.rs): with Vim enabled, a standalone `/`
// on an empty normal-mode draft switches to Insert, inserts `/`, and opens
// command completion, while nonempty drafts, `?`, and a pending operator keep
// the Vim search behavior.
func TestVimEmptyNormalSlashOpensCommandsLikeRust(t *testing.T) {
	m := vimTestModel("")
	m = vimKeyPress(m, '/')
	if !m.vimInsert {
		t.Fatalf("empty-draft slash did not switch to insert mode")
	}
	if m.vimSearchMode {
		t.Fatalf("empty-draft slash started a Vim search")
	}
	if m.vimPendingOp != "" {
		t.Fatalf("pending operator = %q, want none", m.vimPendingOp)
	}
	if got := m.ComposerValue(); got != "/" {
		t.Fatalf("draft after slash = %q, want /", got)
	}
	if got := m.composer.Value(); got != "/" {
		t.Fatalf("slash should stay in the editable body, body = %q", got)
	}
	if !m.slashPopup.Active || len(m.slashPopup.Items) == 0 {
		t.Fatalf("slash command popup not open: active=%v items=%d", m.slashPopup.Active, len(m.slashPopup.Items))
	}
	// Insert mode keeps typing, narrowing the command completion (Rust's
	// snapshot shows `/model` selected with the picker open).
	m = vimKeyPress(m, 'm')
	if got := m.ComposerValue(); got != "/m" {
		t.Fatalf("draft after /m = %q, want /m", got)
	}
	if !m.vimInsert {
		t.Fatalf("insert mode was left while filtering the command popup")
	}
	if !m.slashPopup.Active {
		t.Fatalf("slash command popup closed while filtering")
	}

	// A nonempty draft still starts a forward search.
	nonempty := vimTestModel("hello world")
	nonempty = vimKeyPress(nonempty, '/')
	if !nonempty.vimSearchMode || nonempty.vimInsert {
		t.Fatalf("nonempty-draft slash: search=%v insert=%v, want search", nonempty.vimSearchMode, nonempty.vimInsert)
	}

	// `?` still starts a backward search on an empty draft.
	backward := vimTestModel("")
	backward = vimKeyPress(backward, '?')
	if !backward.vimSearchMode || backward.vimInsert {
		t.Fatalf("empty-draft ? : search=%v insert=%v, want search", backward.vimSearchMode, backward.vimInsert)
	}
	if got := backward.composer.Value(); got != "" {
		t.Fatalf("empty-draft ? changed the draft: %q", got)
	}

	// A pending operator keeps the operator search (`d/`).
	operator := vimTestModel("hello world hello")
	operator.composer.SetCursorColumn(6)
	operator = vimKeyPress(operator, 'd')
	operator = vimKeyPress(operator, '/')
	if !operator.vimSearchMode || operator.vimSearchOp != "d" {
		t.Fatalf("d/ on an operator: search=%v op=%q, want d search", operator.vimSearchMode, operator.vimSearchOp)
	}
}

// TestVimOperatorSearchLikeVim pins the Rust #41586 operator transaction: a
// pending d/y/c combined with a search motion applies the operator over the
// cursor->match range (forward /, backward ?, and the last-query n).
func TestVimOperatorSearchLikeVim(t *testing.T) {
	// d/ deletes from the cursor to the start of the next match.
	m := vimTestModel("hello world hello")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, '/')
	if !m.vimSearchMode || m.vimSearchOp != "d" {
		t.Fatalf("d/ did not begin operator search: mode=%v op=%q", m.vimSearchMode, m.vimSearchOp)
	}
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	m = vimEnter(m)
	if got := m.composer.Value(); got != "hello hello" {
		t.Fatalf("d/hello value = %q, want hello hello", got)
	}
	if m.vimSearchOp != "" {
		t.Fatalf("vimSearchOp not cleared after d/hello: %q", m.vimSearchOp)
	}

	// y/ yanks from the cursor to the start of the next match.
	m = vimTestModel("hello world hello")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, '/')
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	m = vimEnter(m)
	if got := m.vimYank; got != "world " {
		t.Fatalf("y/hello yank = %q, want world ", got)
	}

	// c/ changes from the cursor to the match start and enters insert mode.
	m = vimTestModel("hello world hello")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, '/')
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	m = vimEnter(m)
	if got := m.composer.Value(); got != "hello hello" || !m.vimInsert {
		t.Fatalf("c/hello value = %q insert=%v, want hello hello + insert", got, m.vimInsert)
	}

	// Backward d? deletes back to the previous match start.
	m = vimTestModel("hello world hello")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, '?')
	for _, r := range "hello" {
		m = vimKeyPress(m, r)
	}
	m = vimEnter(m)
	if got := m.composer.Value(); got != "world hello" {
		t.Fatalf("d?hello value = %q, want world hello", got)
	}
}

// TestVimModeToggleStartsInInsertModeAndNormalMotions pins the mode state
// machine: enabling Vim starts Insert (Rust #41921), where keys type (even k,
// a normal-mode motion); Esc returns to Normal where x deletes, and i re-enters
// Insert.
func TestVimModeToggleStartsInInsertModeAndNormalMotions(t *testing.T) {
	m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36})
	m.toggleVimMode()
	if !m.vimMode || !m.vimInsert {
		t.Fatalf("vimMode=%v vimInsert=%v, want enabled + insert mode", m.vimMode, m.vimInsert)
	}
	m = vimKeyPress(m, 'k')
	if got := m.composer.Value(); got != "k" {
		t.Fatalf("composer after insert-mode k = %q, want k (insert types)", got)
	}
	m = vimEscape(m)
	if m.vimInsert {
		t.Fatal("esc did not return to normal mode")
	}
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "" {
		t.Fatalf("composer after x = %q, want empty (delete_char)", got)
	}
	m = vimKeyPress(m, 'i')
	if !m.vimInsert {
		t.Fatal("i did not re-enter insert mode")
	}
}

// TestVimSubmittedDraftStartsInInsertModeLikeRust covers #41921: submissions
// and slash dispatch return the composer to Insert mode.
func TestVimSubmittedDraftStartsInInsertModeLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(m *Model)
	}{
		{"submission", func(m *Model) { m.composer.SetValue("hello"); m.submitComposer() }},
		{"queued submission", func(m *Model) { m.composer.SetValue("hello"); m.queueComposer(false) }},
		{"slash dispatch", func(m *Model) { m.composer.SetValue("/status"); m.submitComposer() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := vimTestModel("")
			tc.run(m)
			if !m.vimInsert {
				t.Fatalf("vimInsert = false after %s, want insert mode", tc.name)
			}
		})
	}
}

// TestVimSearchBackspaceCancelsEmptyQueryLikeRust covers #41921: Backspace on
// an empty Vim search query cancels the search (and any pending operator)
// without changing the draft.
func TestVimSearchBackspaceCancelsEmptyQueryLikeRust(t *testing.T) {
	m := vimTestModel("hello world")
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, '/')
	if !m.vimSearchMode {
		t.Fatal("slash did not start a Vim search")
	}
	updated, _ := m.Update(keymsg.KeyMsg{Type: keymsg.KeyBackspace})
	m = updated.(*Model)
	if m.vimSearchMode {
		t.Fatal("backspace did not cancel the empty search")
	}
	if m.vimPendingOp != "" {
		t.Fatalf("pending operator = %q, want cleared", m.vimPendingOp)
	}
	if got := m.composer.Value(); got != "hello world" {
		t.Fatalf("draft changed by the cancelled search: %q", got)
	}
}

// TestVimOperatorLineMotionsDeleteYankAdjacentLinesLikeVim pins dj / dk / yj:
// the j/k motions act on the current line plus its neighbor.
func TestVimOperatorLineMotionsDeleteYankAdjacentLinesLikeVim(t *testing.T) {
	m := vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp()
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0) // cursor on line zero (row 0)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'j')
	if got := m.composer.Value(); got != "line two" {
		t.Fatalf("dj value = %q, want line two (line zero + line one deleted)", got)
	}

	m = vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0) // cursor on line one (row 1)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'k')
	if got := m.composer.Value(); got != "line two" {
		t.Fatalf("dk value = %q, want line two (line zero + line one deleted)", got)
	}

	m = vimTestModel("line zero\nline one\nline two")
	m.composer.SetCursorColumn(0) // cursor on line two (row 2, the last)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'j')
	if got := m.vimYank; got != "line two" {
		t.Fatalf("yj yank at last line = %q, want line two", got)
	}

	m = vimTestModel("line zero\nline one\nline two")
	m.composer.SetCursorColumn(0) // cursor on line two (row 2)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'k')
	if got := m.vimYank; got != "line one\nline two" {
		t.Fatalf("yk yank = %q, want line one\\nline two", got)
	}
}

// TestVimBigWordTextObjectLikeVim pins the W (big word) inner text object,
// which targets the whitespace-delimited word like the plain w object.
func TestVimBigWordTextObjectLikeVim(t *testing.T) {
	m := vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'i')
	m = vimKeyPress(m, 'W')
	if got := m.composer.Value(); got != "hello  world" {
		t.Fatalf("diW value = %q, want hello  world (inner big word)", got)
	}
}

// TestVimOperatorMotionsDeleteYankChangeLikeVim pins d/y/c applied to
// horizontal motions: dw / dh / d0 / d$ / c$ / yw.
func TestVimOperatorMotionsDeleteYankChangeLikeVim(t *testing.T) {
	// dw deletes from the cursor to the start of the next word.
	m := vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "hello world" {
		t.Fatalf("dw value = %q, want hello world", got)
	}

	// dh deletes the character left of the cursor.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'h')
	if got := m.composer.Value(); got != "hellobrave world" {
		t.Fatalf("dh value = %q, want hellobrave world", got)
	}

	// d0 deletes to the start of the line; d$ to the end.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, '0')
	if got := m.composer.Value(); got != "brave world" {
		t.Fatalf("d0 value = %q, want brave world", got)
	}
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, '$')
	if got := m.composer.Value(); got != "hello " {
		t.Fatalf("d$ value = %q, want hello ", got)
	}

	// c$ deletes to the line end and enters insert mode.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, '$')
	if got := m.composer.Value(); got != "hello " || !m.vimInsert {
		t.Fatalf("c$ value = %q insert=%v, want hello  + insert", got, m.vimInsert)
	}

	// yw yanks from the cursor to the next word start.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'w')
	if got := m.vimYank; got != "brave " {
		t.Fatalf("yw yank = %q, want brave ", got)
	}
}

// TestVimOperatorTextObjectsDeleteInnerAroundParensLikeVim pins diw / daw /
// di( and the yank-paste path (yiw + p).
func TestVimOperatorTextObjectsDeleteInnerAroundParensLikeVim(t *testing.T) {
	m := vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'i')
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "hello  world" {
		t.Fatalf("diw value = %q, want hello  world (inner word)", got)
	}

	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'a')
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "helloworld" {
		t.Fatalf("daw value = %q, want helloworld (around word)", got)
	}

	m = vimTestModel("call(foo, bar)")
	m.composer.SetCursorColumn(7)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'i')
	m = vimKeyPress(m, '(')
	if got := m.composer.Value(); got != "call()" {
		t.Fatalf("di( value = %q, want call()", got)
	}

	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'i')
	m = vimKeyPress(m, 'w')
	if got := m.vimYank; got != "brave" {
		t.Fatalf("yiw yank = %q, want brave", got)
	}
	m = vimKeyPress(m, 'p')
	if got := m.composer.Value(); got != "hello bbraverave world" {
		t.Fatalf("yiw+p value = %q, want hello bbraverave world (paste after cursor)", got)
	}
}

// TestVimLineOperatorRepeatsAndEscCancel pins cc / yy and operator cancel.
func TestVimLineOperatorRepeatsAndEscCancel(t *testing.T) {
	m := vimTestModel("line one\nline two")
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, 'c')
	if got := m.composer.Value(); got != "\nline two" || !m.vimInsert {
		t.Fatalf("cc value = %q insert=%v, want newline + line two + insert", got, m.vimInsert)
	}

	m = vimTestModel("alpha beta")
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'y')
	if got := m.vimYank; got != "alpha beta" {
		t.Fatalf("yy yank = %q, want alpha beta", got)
	}

	// Esc cancels a pending operator; the following w is then a plain motion.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'd')
	m = vimEscape(m)
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "hello brave world" {
		t.Fatalf("cancelled operator mutated value: %q", got)
	}
}

// TestVimMotionsMoveCursorLikeVim pins h/l/w/b/e/0/$ on a single line.
func TestVimMotionsMoveCursorLikeVim(t *testing.T) {
	m := vimTestModel("alpha beta gamma")
	m.composer.SetCursorColumn(0)
	if got := vimCursorColumn(m); got != 0 {
		t.Fatalf("initial cursor = %d, want 0", got)
	}
	// h on a single line does not move; l moves right one.
	m = vimKeyPress(m, 'h')
	if got := vimCursorColumn(m); got != 0 {
		t.Fatalf("h cursor = %d, want 0", got)
	}
	m = vimKeyPress(m, 'l')
	if got := vimCursorColumn(m); got != 1 {
		t.Fatalf("l cursor = %d, want 1", got)
	}
	// w: start of beta (byte 6), then gamma (byte 11).
	m = vimKeyPress(m, 'w')
	if got := vimCursorColumn(m); got != 6 {
		t.Fatalf("w cursor = %d, want 6 (start of beta)", got)
	}
	m = vimKeyPress(m, 'w')
	if got := vimCursorColumn(m); got != 11 {
		t.Fatalf("w cursor = %d, want 11 (start of gamma)", got)
	}
	// b: start of beta (byte 6).
	m = vimKeyPress(m, 'b')
	if got := vimCursorColumn(m); got != 6 {
		t.Fatalf("b cursor = %d, want 6", got)
	}
	// e: end of beta (byte 9).
	m = vimKeyPress(m, 'e')
	if got := vimCursorColumn(m); got != 9 {
		t.Fatalf("e cursor = %d, want 9 (end of beta)", got)
	}
	// 0 / $.
	m = vimKeyPress(m, '0')
	if got := vimCursorColumn(m); got != 0 {
		t.Fatalf("0 cursor = %d, want 0", got)
	}
	m = vimKeyPress(m, '$')
	if got := vimCursorColumn(m); got != 15 {
		t.Fatalf("$ cursor = %d, want 15 (line end)", got)
	}
}

// TestVimFindTillMotionsLikeVim pins #40785 f/F/t/T character find and till
// motions (line-local): f lands on the target, t stops just before it, F/T
// work backward, and d f applies the delete operator over the found range.
func TestVimFindTillMotionsLikeVim(t *testing.T) {
	m := vimTestModel("hello world")
	m = vimKeyPress(m, 'f')
	m = vimKeyPress(m, 'o')
	if got := vimCursorColumn(m); got != 4 {
		t.Fatalf("f then o cursor = %d, want 4 (on the 'o')", got)
	}

	m = vimTestModel("hello world")
	m = vimKeyPress(m, 't')
	m = vimKeyPress(m, 'o')
	if got := vimCursorColumn(m); got != 3 {
		t.Fatalf("t then o cursor = %d, want 3 (just before the 'o')", got)
	}

	m = vimTestModel("hello world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'F')
	m = vimKeyPress(m, 'o')
	if got := vimCursorColumn(m); got != 4 {
		t.Fatalf("F then o cursor = %d, want 4 (on the previous 'o')", got)
	}

	m = vimTestModel("hello world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'T')
	m = vimKeyPress(m, 'o')
	if got := vimCursorColumn(m); got != 5 {
		t.Fatalf("T then o cursor = %d, want 5 (just after the previous 'o')", got)
	}

	m = vimTestModel("hello world")
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'f')
	m = vimKeyPress(m, 'o')
	if got := m.composer.Value(); got != " world" {
		t.Fatalf("d f o value = %q, want ' world' (deleted hello)", got)
	}

	m = vimTestModel("hello world")
	m = vimKeyPress(m, 'f')
	if !m.shouldHandleVimInsertEscape() {
		t.Fatal("a pending find must own Esc before backtrack handling")
	}
	m = vimEscape(m)
	if m.vimPendingFind {
		t.Fatal("Esc did not cancel the pending find")
	}
}

// TestVimFindTillUsesExtendedGraphemesLikeRust pins #40785's grapheme
// boundary rule: f/F/t/T target the first rune of an extended grapheme and
// never split a joined emoji or Indic cluster. The normal-mode r replacement
// consumes the whole target grapheme as well.
func TestVimFindTillUsesExtendedGraphemesLikeRust(t *testing.T) {
	m := vimTestModel("a👩‍💻z")
	m = vimKeyPress(m, 'f')
	m = vimKeyPress(m, '💻')
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("f💻 cursor = %d, want 0 (💻 is not a grapheme start)", got)
	}
	m = vimKeyPress(m, 'f')
	m = vimKeyPress(m, '👩')
	m = vimKeyPress(m, 'r')
	m = vimKeyPress(m, 'X')
	if got := m.composer.Value(); got != "aXz" {
		t.Fatalf("f👩rX value = %q, want aXz", got)
	}

	m = vimTestModel("a👩‍💻r")
	m = vimKeyPress(m, 't')
	m = vimKeyPress(m, 'r')
	if got := m.vimValueByteOffset(); got != 1 {
		t.Fatalf("tr cursor = %d, want 1 (before the emoji grapheme)", got)
	}

	m = vimTestModel("aहिr")
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'f')
	m = vimKeyPress(m, 'ह')
	if got := m.composer.Value(); got != "r" {
		t.Fatalf("dfह value = %q, want r", got)
	}
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("dfह cursor = %d, want 0", got)
	}
}

// TestVimFindOperatorYankCursorAndAdjacentTargetsLikeRust mirrors the
// operator range/cursor assertions from Rust's
// character_find_is_line_local_and_works_as_operator_motion and
// find_and_till_handle_missing_cancelled_and_adjacent_targets.
func TestVimFindOperatorYankCursorAndAdjacentTargetsLikeRust(t *testing.T) {
	m := vimTestModel("abcrdef")
	m.composer.SetCursorColumn(3)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'F')
	m = vimKeyPress(m, 'b')
	if got := m.vimValueByteOffset(); got != 1 {
		t.Fatalf("yFb cursor = %d, want 1 (range start)", got)
	}
	if got := m.vimYank; got != "bc" {
		t.Fatalf("yFb yank = %q, want bc", got)
	}

	for _, command := range [][]rune{
		{'c', 't', 'b'},
		{'c', 'T', 'b'},
	} {
		m = vimTestModel("abc")
		if command[1] == 'T' {
			m.composer.SetCursorColumn(2)
		}
		for _, key := range command {
			m = vimKeyPress(m, key)
		}
		want := "bc"
		if command[1] == 'T' {
			want = "abc"
		}
		if got := m.composer.Value(); got != want || !m.vimInsert {
			t.Fatalf("%q value=%q insert=%v, want %q + insert", string(command), got, m.vimInsert, want)
		}
	}

	for _, motion := range []rune{'f', 'F', 't', 'T'} {
		for _, operator := range []rune{'c', 'd', 'y'} {
			m = vimTestModel("abc\nz")
			m.vimSetCursorAtByteOffset(1)
			m = vimKeyPress(m, operator)
			m = vimKeyPress(m, motion)
			m = vimKeyPress(m, 'z')
			if got := m.composer.Value(); got != "abc\nz" {
				t.Fatalf("%c%cz value = %q, want unchanged", operator, motion, got)
			}
			if got := m.vimValueByteOffset(); got != 1 || m.vimInsert {
				t.Fatalf("%c%cz cursor=%d insert=%v, want 1/normal", operator, motion, got, m.vimInsert)
			}
		}
	}
}

// TestVimFindChangeDotRepeatLikeRust pins #40785's semantic `.` replay for
// character find/till deletes and changes, including the inserted change text.
func TestVimFindChangeDotRepeatLikeRust(t *testing.T) {
	m := vimTestModel("one:two:three")
	for _, key := range []rune{'d', 'f', ':', '.'} {
		m = vimKeyPress(m, key)
	}
	if got := m.composer.Value(); got != "three" {
		t.Fatalf("df: dot-repeat value = %q, want three", got)
	}

	cases := []struct {
		cursor  int
		command string
		repeat  string
		want    string
	}{
		{0, "cfrX", "w.", "X X"},
		{0, "ctrX", "w.", "Xr Xr"},
		{3, "cFbX", "wlll.", "aXr aXr"},
		{3, "cTbX", "wlll.", "abXr abXr"},
	}
	for _, testCase := range cases {
		m = vimTestModel("abcr abcr")
		m.composer.SetCursorColumn(testCase.cursor)
		for _, key := range []rune(testCase.command) {
			m = vimKeyPress(m, key)
		}
		m = vimEscape(m)
		for _, key := range []rune(testCase.repeat) {
			m = vimKeyPress(m, key)
		}
		if got := m.composer.Value(); got != testCase.want || m.vimInsert {
			t.Fatalf("%s then %s value=%q insert=%v, want %q/normal", testCase.command, testCase.repeat, got, m.vimInsert, testCase.want)
		}
	}
}

// TestVimFindOperatorUsesConfiguredBindingsLikeRust verifies that both the
// normal and operator-motion slots honor remapped keybindings.
func TestVimFindOperatorUsesConfiguredBindingsLikeRust(t *testing.T) {
	keymap := codextui.NewKeymapConfig()
	if err := keymap.Set("vim_normal", "find_char_forward", []string{"z"}); err != nil {
		t.Fatalf("set vim_normal find_char_forward: %v", err)
	}
	if err := keymap.Set("vim_normal", "till_char_forward", []string{"q"}); err != nil {
		t.Fatalf("set vim_normal till_char_forward: %v", err)
	}
	if err := keymap.Set("vim_operator", "motion_find_forward", []string{"z"}); err != nil {
		t.Fatalf("set vim_operator motion_find_forward: %v", err)
	}
	if err := keymap.Set("vim_operator", "motion_till_forward", []string{"q"}); err != nil {
		t.Fatalf("set vim_operator motion_till_forward: %v", err)
	}
	for _, testCase := range []struct {
		motion string
		cursor int
		want   string
	}{
		{"zb", 6, "eta gamma"},
		{"qb", 5, "beta gamma"},
	} {
		m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36, KeymapConfig: keymap})
		m.vimMode = true
		m.composer.SetValue("alpha beta gamma")
		m.composer.SetCursorColumn(0)
		for _, key := range []rune(testCase.motion) {
			m = vimKeyPress(m, key)
		}
		if got := m.vimValueByteOffset(); got != testCase.cursor {
			t.Fatalf("%s cursor = %d, want %d", testCase.motion, got, testCase.cursor)
		}
		m.composer.SetCursorColumn(0)
		m = vimKeyPress(m, 'd')
		for _, key := range []rune(testCase.motion) {
			m = vimKeyPress(m, key)
		}
		if got := m.composer.Value(); got != testCase.want {
			t.Fatalf("d%s value = %q, want %q", testCase.motion, got, testCase.want)
		}
	}
}

// TestVimEditsDeleteAndChangeLikeVim pins x / D / s / C.
func TestVimEditsDeleteAndChangeLikeVim(t *testing.T) {
	m := vimTestModel("hello world")
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "ello world" {
		t.Fatalf("x value = %q, want ello world", got)
	}

	m = vimTestModel("hello world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'D')
	if got := m.composer.Value(); got != "hello " {
		t.Fatalf("D value = %q, want hello ", got)
	}

	m = vimTestModel("hello world")
	m = vimKeyPress(m, 's')
	if got := m.composer.Value(); got != "ello world" || !m.vimInsert {
		t.Fatalf("s value = %q insert=%v, want ello world + insert", got, m.vimInsert)
	}

	m = vimTestModel("hello world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'C')
	if got := m.composer.Value(); got != "hello " || !m.vimInsert {
		t.Fatalf("C value = %q insert=%v, want hello  + insert", got, m.vimInsert)
	}
}

// TestVimReplaceCharAndChangeMotionsLikeVim pins #39661: `r` replaces the
// grapheme under the cursor while staying in normal mode, Esc cancels a
// pending replacement, and cw / cj / ck change motions work alongside cc.
func TestVimReplaceCharAndChangeMotionsLikeVim(t *testing.T) {
	m := vimTestModel("hello world")
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'r')
	m = vimKeyPress(m, 'H')
	if got := m.composer.Value(); got != "Hello world" {
		t.Fatalf("rH value = %q, want Hello world", got)
	}
	if m.vimInsert || m.vimPendingReplace {
		t.Fatalf("replace_char should stay in normal mode: insert=%v pending=%v", m.vimInsert, m.vimPendingReplace)
	}

	// Esc cancels a pending replacement without mutating the composer.
	m = vimTestModel("hello world")
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'r')
	m = vimEscape(m)
	if got := m.composer.Value(); got != "hello world" || m.vimPendingReplace {
		t.Fatalf("cancelled replacement value = %q pending=%v", got, m.vimPendingReplace)
	}

	// cw changes from the cursor to the next word start and enters insert.
	m = vimTestModel("hello brave world")
	m.composer.SetCursorColumn(6)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "hello  world" || !m.vimInsert {
		t.Fatalf("cw value = %q insert=%v, want hello  world + insert", got, m.vimInsert)
	}

	// cj changes the current line plus the next line.
	m = vimTestModel("line one\nline two\nline three")
	m.composer.CursorUp()
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, 'j')
	if got := m.composer.Value(); got != "\nline three" || !m.vimInsert {
		t.Fatalf("cj value = %q insert=%v, want newline + line three + insert", got, m.vimInsert)
	}
}

// TestVimReplaceModeOverwritesUntilEscape pins Rust #42194: R enters replace
// mode where typed characters overwrite the draft under the cursor and
// advance, Esc returns to normal mode, and typing at the end of the draft
// appends like insert mode.
func TestVimReplaceModeOverwritesUntilEscape(t *testing.T) {
	m := vimTestModel("hello world")
	m = vimKeyPress(m, 'R')
	if !m.vimReplaceMode {
		t.Fatalf("R did not enter replace mode")
	}
	for _, r := range []rune{'J', 'a', 'w'} {
		m = vimKeyPress(m, r)
	}
	if got := m.composer.Value(); got != "Jawlo world" {
		t.Fatalf("replace-mode typing value = %q, want Jawlo world", got)
	}
	m = vimEscape(m)
	if m.vimReplaceMode {
		t.Fatalf("Esc did not exit replace mode")
	}
	if got := m.composer.Value(); got != "Jawlo world" {
		t.Fatalf("value changed after exiting replace mode: %q", got)
	}

	// Typing at the end appends and normal-mode edits resume after Esc.
	m = vimTestModel("ab")
	m.composer.SetCursorColumn(len("ab"))
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, 'c')
	if got := m.composer.Value(); got != "abc" {
		t.Fatalf("replace at end value = %q, want abc", got)
	}
	m = vimEscape(m)
	m = vimKeyPress(m, 'h')
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "ab" {
		t.Fatalf("normal x after replace mode value = %q, want ab", got)
	}
}

func TestVimReplaceModeBackspaceRestoresCharactersLikeRust(t *testing.T) {
	m := vimTestModel("abcde")
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, 'X')
	m = vimKeyPress(m, 'Y')
	if got := m.composer.Value(); got != "XYcde" {
		t.Fatalf("replace value = %q, want XYcde", got)
	}
	m = vimKeyMsg(m, keymsg.KeyBackspace)
	if got := m.composer.Value(); got != "Xbcde" {
		t.Fatalf("first replace backspace = %q, want Xbcde", got)
	}
	m = vimKeyMsg(m, keymsg.KeyBackspace)
	if got := m.composer.Value(); got != "abcde" {
		t.Fatalf("second replace backspace = %q, want abcde", got)
	}

	m = vimTestModel("ab")
	m.composer.SetCursorColumn(len("ab"))
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, 'c')
	if got := m.composer.Value(); got != "abc" {
		t.Fatalf("append replace value = %q, want abc", got)
	}
	m = vimKeyMsg(m, keymsg.KeyBackspace)
	if got := m.composer.Value(); got != "ab" {
		t.Fatalf("append replace backspace = %q, want ab", got)
	}
}

// TestVimReplaceModeKeepsSlashInTextLikeRust pins #56021's Vim Replace edge:
// typing `/` replaces the first character in the textarea and Backspace
// restores it.
func TestVimReplaceModeKeepsSlashInTextLikeRust(t *testing.T) {
	m := vimTestModel("abc")
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, '/')
	if m.composerPrefix != composerPrefixNone || m.composer.Value() != "/bc" {
		t.Fatalf("after slash prefix: prefix=%v body=%q", m.composerPrefix, m.composer.Value())
	}

	m = vimKeyMsg(m, keymsg.KeyBackspace)
	if m.composerPrefix != composerPrefixNone || m.composer.Value() != "abc" {
		t.Fatalf("after prefix Backspace: prefix=%v body=%q", m.composerPrefix, m.composer.Value())
	}

	m = vimTestModel("")
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, '/')
	if m.composerPrefix != composerPrefixNone || m.composer.Value() != "/" {
		t.Fatalf("empty slash prefix: prefix=%v body=%q", m.composerPrefix, m.composer.Value())
	}
	m = vimKeyMsg(m, keymsg.KeyBackspace)
	if m.composerPrefix != composerPrefixNone || m.composer.Value() != "" {
		t.Fatalf("empty prefix Backspace: prefix=%v body=%q", m.composerPrefix, m.composer.Value())
	}
}

func TestVimReplaceModeDotRepeatLikeRust(t *testing.T) {
	m := vimTestModel("abc")
	m = vimKeyPress(m, 'R')
	m = vimKeyPress(m, 'X')
	m = vimEscape(m)
	if !m.vimHasLastReplace || len(m.vimLastReplaceText) != 1 || m.vimLastReplaceText[0] != 'X' {
		t.Fatalf("replace dot-repeat state = has=%v text=%q", m.vimHasLastReplace, string(m.vimLastReplaceText))
	}
	m = vimKeyPress(m, '.')
	if got := m.composer.Value(); got != "XXc" {
		t.Fatalf("replace dot-repeat value = %q, want XXc", got)
	}
}

func vimKeyMsg(m *Model, key keymsg.KeyType) *Model {
	updated, _ := m.Update(keymsg.KeyMsg{Type: key})
	return updated.(*Model)
}

// TestVimUndoRedoNormalEditsLikeVim pins Rust #41941/#42140: `u` restores the
// pre-edit draft and ctrl-r reapplies it for normal-mode single commands.
func TestVimUndoRedoNormalEditsLikeVim(t *testing.T) {
	m := vimTestModel("hello world")
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "ello world" {
		t.Fatalf("x value = %q, want ello world", got)
	}
	m = vimKeyPress(m, 'u')
	if got := m.composer.Value(); got != "hello world" {
		t.Fatalf("undo after x value = %q, want hello world", got)
	}
	m = vimKeyMsg(m, keymsg.KeyCtrlR)
	if got := m.composer.Value(); got != "ello world" {
		t.Fatalf("redo after undo value = %q, want ello world", got)
	}
	// Redo stack is exhausted; a second redo keeps the current draft.
	m = vimKeyMsg(m, keymsg.KeyCtrlR)
	if got := m.composer.Value(); got != "ello world" {
		t.Fatalf("empty redo changed value = %q", got)
	}
}

// TestVimUndoInsertSessionRestoresWholeSessionLikeVim ensures an insert
// session (i ... Esc) is one undo step.
func TestVimUndoInsertSessionRestoresWholeSessionLikeVim(t *testing.T) {
	m := vimTestModel("world")
	m = vimKeyPress(m, 'i')
	for _, r := range []rune{'h', 'e', 'l', 'l', 'o', ' '} {
		m = vimKeyPress(m, r)
	}
	m = vimEscape(m)
	if got := m.composer.Value(); got != "hello world" {
		t.Fatalf("insert session value = %q, want hello world", got)
	}
	m = vimKeyPress(m, 'u')
	if got := m.composer.Value(); got != "world" {
		t.Fatalf("undo insert session value = %q, want world", got)
	}
	m = vimKeyMsg(m, keymsg.KeyCtrlR)
	if got := m.composer.Value(); got != "hello world" {
		t.Fatalf("redo insert session value = %q, want hello world", got)
	}
}

// TestVimLineYankPasteAndOperators pins Y/p and dd/yy.
func TestVimLineYankPasteAndOperators(t *testing.T) {
	m := vimTestModel("alpha beta")
	m = vimKeyPress(m, 'Y')
	m = vimKeyPress(m, 'p')
	if got := m.composer.Value(); got != "alpha beta\nalpha beta" {
		t.Fatalf("Y+p value = %q, want a linewise paste", got)
	}

	m = vimTestModel("line one\nline two\nline three")
	m.composer.CursorUp()
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'd')
	if got := m.composer.Value(); got != "line two\nline three" {
		t.Fatalf("dd value = %q", got)
	}

	m = vimTestModel("line one\nline two")
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'y')
	if got := m.vimYank; got != "line one\n" {
		t.Fatalf("yy yank = %q, want line one with newline", got)
	}
}

// TestVimInsertModeKeepsQueuedMessageIntactLikeRust pins the #38907 gate: the
// queued-message history-up restore only fires in Vim NORMAL mode. In insert
// mode k types; back in normal mode on an empty composer k restores the
// queued follow-up.
func TestVimInsertModeKeepsQueuedMessageIntactLikeRust(t *testing.T) {
	m := vimTestModel("queued message")
	m.queueComposer(false)
	m.composer.SetValue("")
	// Rust #41921: a queued submission leaves the composer in Insert mode, so k
	// types instead of restoring the queued follow-up.
	if !m.vimInsert {
		t.Fatal("queued submission should return to Vim Insert mode")
	}
	m = vimKeyPress(m, 'k')
	if got := m.composer.Value(); got != "k" {
		t.Fatalf("insert-mode k = %q, want k typed", got)
	}
	if len(m.queued) != 1 {
		t.Fatalf("queue changed in insert mode: %#v", m.queued)
	}
	m = vimEscape(m)
	m.composer.SetValue("")
	m = vimKeyPress(m, 'k')
	if got := m.composer.Value(); got != "queued message" {
		t.Fatalf("normal-mode k = %q, want queued message restored", got)
	}
	if len(m.queued) != 0 {
		t.Fatalf("queue after normal-mode restore = %d, want 0", len(m.queued))
	}
}
func TestVimDotRepeatReplaysDeleteWordLikeRust(t *testing.T) {
	m := vimTestModel("alpha beta gamma")
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'w')
	if got := m.composer.Value(); got != "beta gamma" {
		t.Fatalf("after dw = %q, want beta gamma", got)
	}
	m = vimKeyPress(m, '.')
	if got := m.composer.Value(); got != "gamma" {
		t.Fatalf("after dot = %q, want gamma", got)
	}
}

func TestVimDotRepeatReplaysDeleteCharLikeRust(t *testing.T) {
	m := vimTestModel("abc")
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "bc" {
		t.Fatalf("after x = %q, want bc", got)
	}
	m = vimKeyPress(m, '.')
	if got := m.composer.Value(); got != "c" {
		t.Fatalf("after dot = %q, want c", got)
	}
}

// TestVimBufferJumpMotionsLikeRust pins #40958 gg / G buffer line jumps: gg
// moves to the first line's first non-blank, G to the last line's.
func TestVimBufferJumpMotionsLikeRust(t *testing.T) {
	// gg jumps to the top buffer line. vimTestModel leaves the cursor on the
	// last row, so this exercises the jump from the bottom.
	m := vimTestModel("  alpha\n beta\n  gamma")
	m = vimKeyPress(m, 'g')
	m = vimKeyPress(m, 'g')
	if got := vimCursorColumn(m); got != 2 {
		t.Fatalf("gg cursor column = %d, want 2 (first non-blank of first line)", got)
	}
	if got := m.composer.Line(); got != 0 {
		t.Fatalf("gg line = %d, want 0", got)
	}

	// G jumps to the last buffer line's first non-blank from the top.
	m = vimTestModel("  alpha\n beta\n  gamma")
	m.composer.CursorUp()
	m.composer.CursorUp()
	m.composer.SetCursorColumn(0)
	m = vimKeyPress(m, 'G')
	if got := m.composer.Line(); got != 2 {
		t.Fatalf("G line = %d, want 2", got)
	}
	if got := vimCursorColumn(m); got != 2 {
		t.Fatalf("G cursor column = %d, want 2 (first non-blank of last line)", got)
	}
}

// TestVimBufferJumpOperatorMotionsLikeRust pins the operator forms: dgg
// deletes the buffer start through the end of the current line; dG / yG / cG
// apply over the current line through the end of the buffer; and an
// incomplete gg chord is cancelled by another key.
func TestVimBufferJumpOperatorMotionsLikeRust(t *testing.T) {
	// dgg on line one deletes from the buffer start through line one.
	m := vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp() // row 1 (line one)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'g')
	m = vimKeyPress(m, 'g')
	if got := m.composer.Value(); got != "line two" {
		t.Fatalf("dgg value = %q, want line two", got)
	}

	// dG on line one deletes line one through the end of the buffer.
	m = vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp() // row 1 (line one)
	m = vimKeyPress(m, 'd')
	m = vimKeyPress(m, 'G')
	if got := m.composer.Value(); got != "line zero\n" {
		t.Fatalf("dG value = %q, want line zero\\n", got)
	}

	// yG yanks the current line through the end of the buffer.
	m = vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp() // row 1 (line one)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'G')
	if got := m.vimYank; got != "line one\nline two" {
		t.Fatalf("yG yank = %q, want line one\\nline two", got)
	}

	// ygg yanks the buffer start through the end of the current line.
	m = vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp() // row 1 (line one)
	m = vimKeyPress(m, 'y')
	m = vimKeyPress(m, 'g')
	m = vimKeyPress(m, 'g')
	if got := m.vimYank; got != "line zero\nline one\n" {
		t.Fatalf("ygg yank = %q, want line zero\\nline one\\n", got)
	}

	// cG changes through the end of the buffer and enters insert mode.
	m = vimTestModel("line zero\nline one\nline two")
	m.composer.CursorUp() // row 1 (line one)
	m = vimKeyPress(m, 'c')
	m = vimKeyPress(m, 'G')
	if got := m.composer.Value(); got != "line zero\n" || !m.vimInsert {
		t.Fatalf("cG value = %q insert=%v, want line zero\\n + insert", got, m.vimInsert)
	}

	// An incomplete gg chord is cancelled by x, which then deletes a char.
	m = vimTestModel("abc")
	m = vimKeyPress(m, 'g')
	m = vimKeyPress(m, 'x')
	if got := m.composer.Value(); got != "bc" {
		t.Fatalf("g then x value = %q, want bc (chord cancelled, x deletes)", got)
	}
	if m.vimPendingG {
		t.Fatal("pending g chord not cleared after a non-g key")
	}
}
