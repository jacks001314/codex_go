package tea

import (
	"testing"
)

func vimRunText(t *testing.T, m *Model, text string) *Model {
	t.Helper()
	m.vimSetCursorAtByteOffset(0)
	for _, r := range text {
		switch r {
		case '\x1b':
			m = vimEscape(m)
		case '\n':
			m = vimEnter(m)
		default:
			m = vimKeyPress(m, r)
		}
	}
	return m
}

// TestVimToggleCaseCountsDotRepeatAndUndoLikeRust mirrors #70261's
// counted_motions_and_multiplied_operators and edit-history cases.
func TestVimToggleCaseCountsDotRepeatAndUndoLikeRust(t *testing.T) {
	cases := []struct {
		input   string
		command string
		want    string
		cursor  int
	}{
		{"a1! Bz", "5~", "A1! bz", 5},
		{"12aBc", "2~.", "12Abc", 4},
		{"abcdefghijkl", "2~3..", "ABCDEFGHijkl", 8},
		{"a", "i~\x1b", "~a", 0},
		{"aBहि\nnext", "9~", "Abहि\nnext", 2},
		{"abc\n\nabc", "~j2.G0.", "Abc\n\nAbc", 6},
		{"\nnext", "~", "\nnext", 0},
		{"हि👩‍💻éßZ", "4~", "हि👩‍💻ÉẞZ", len("हि👩‍💻Éẞ")},
		{"ᾀᾈᾳᾼﬃz", "5~", "ᾈᾀᾼᾳﬃz", len("ᾈᾀᾼᾳﬃ")},
		{"ᾐᾠῃῳz", "2~.", "ᾘᾨῌῼz", len("ᾘᾨῌῼ")},
		{"a1!Bz", "4~", "A1!bz", 4},
	}
	for _, tc := range cases {
		m := vimTestModel(tc.input)
		m = vimRunText(t, m, tc.command)
		if got := m.composer.Value(); got != tc.want {
			t.Errorf("input=%q command=%q value=%q, want %q", tc.input, tc.command, got, tc.want)
			continue
		}
		if got := m.vimValueByteOffset(); got != tc.cursor {
			t.Errorf("input=%q command=%q cursor=%d, want %d", tc.input, tc.command, got, tc.cursor)
		}
		if m.vimInsert {
			t.Errorf("input=%q command=%q ended in insert mode, want normal", tc.input, tc.command)
		}
	}

	// Each non-empty `~` takes one undo step even when only digits changed case.
	undoCases := []struct {
		input string
		cmd   string
		want  string
	}{
		{"a1!Bz", "4~u", "a1!Bz"},
		{"a12Z", "~~u", "A12Z"},
		{"a1", "~.u", "A1"},
		{"123", "3~u", "123"},
	}
	for _, tc := range undoCases {
		m := vimTestModel(tc.input)
		m = vimRunText(t, m, tc.cmd)
		if got := m.composer.Value(); got != tc.want {
			t.Errorf("undo input=%q command=%q value=%q, want %q", tc.input, tc.cmd, got, tc.want)
		}
	}
}

// TestVimToggleCasePreservesAtomicElementsLikeRust verifies `~` transforms
// printable text across elements without altering element placeholders or ranges.
func TestVimToggleCasePreservesAtomicElementsLikeRust(t *testing.T) {
	m := vimTestModel("é e\u0301\n")
	m.composerElements = []ComposerTextElement{{Start: 0, End: len("[photo.png]"), Placeholder: "[photo.png]"}}
	m.composer.SetValue("[photo.png]é e\u0301\n")
	m.vimSetCursorAtByteOffset(0)
	m = vimRunText(t, m, "04~")
	want := "[photo.png]É E\u0301\n"
	if got := m.composer.Value(); got != want {
		t.Fatalf("value = %q, want %q", got, want)
	}
	if len(m.composerElements) != 1 || m.composerElements[0].Start != 0 || m.composerElements[0].End != len("[photo.png]") || m.composerElements[0].Placeholder != "[photo.png]" {
		t.Fatalf("elements = %#v, want untouched [photo.png]", m.composerElements)
	}
}

// TestVimToggleCaseEmptyOrNoTargetIsNoOp checks line-start and EOF behavior.
func TestVimToggleCaseEmptyOrNoTargetIsNoOp(t *testing.T) {
	for _, input := range []string{"", "\nnext"} {
		m := vimTestModel(input)
		m.vimSetCursorAtByteOffset(0)
		m = vimKeyPress(m, '~')
		if got := m.composer.Value(); got != input {
			t.Errorf("~ on %q changed value to %q", input, got)
		}
	}
}

// TestVimCaseTargetStopsAtCarriageReturnLikeRust exercises CRLF directly because
// the bubbles textarea sanitizes CR on SetValue before Normal mode sees it.
func TestVimCaseTargetStopsAtCarriageReturnLikeRust(t *testing.T) {
	m := vimTestModel("")
	if ch, end, ok := m.vimCaseTarget("a\r\nb", 0); !ok || ch != 'a' || end != 1 {
		t.Fatalf("target at 0 = (%q,%d,%v), want ('a',1,true)", ch, end, ok)
	}
	if _, _, ok := m.vimCaseTarget("a\r\nb", 1); ok {
		t.Fatal("target at CRLF must be rejected")
	}
	if _, _, ok := m.vimCaseTarget("\nnext", 0); ok {
		t.Fatal("target at LF must be rejected")
	}
}

// TestVimCountsScaleMotionsAndDeletesLikeRust covers the count scanner ahead of
// `~` (Rust #66562) with the upstream count cases.
func TestVimCountsScaleMotionsAndDeletesLikeRust(t *testing.T) {
	cases := []struct {
		input   string
		command string
		want    string
	}{
		{"abc", "02x", "c"},
		{"abcde", "2x.", "e"},
		{"one two three four", "3w2b", "one two three four"},
		{"one two three four", "3dw", "four"},
		{"one two three four", "d3w", "four"},
		{"a\nb\nc\nd", "2dd", "c\nd"},
	}
	for _, tc := range cases {
		m := vimTestModel(tc.input)
		m = vimRunText(t, m, tc.command)
		if got := m.composer.Value(); got != tc.want {
			t.Errorf("input=%q command=%q value=%q, want %q", tc.input, tc.command, got, tc.want)
		}
	}
}
