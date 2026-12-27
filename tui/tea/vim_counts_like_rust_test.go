package tea

import (
	"strings"
	"testing"
	"time"

	codextui "codex_go/tui"
)

// TestVimCountedMotionsAndMultipliedOperatorsLikeRust mirrors #66562's
// counted_motions_and_multiplied_operators table.
func TestVimCountedMotionsAndMultipliedOperatorsLikeRust(t *testing.T) {
	const fourWords = "one two three four"
	cases := []struct {
		input   string
		command string
		want    string
		cursor  int
		mode    string
		killed  string
	}{
		{"abc", "02x", "c", 0, "Normal", "ab"},
		{"abcde", "2x.", "e", 0, "Normal", "cd"},
		{"a1! Bz", "5~", "A1! bz", 5, "Normal", ""},
		{"12aBc", "2~.", "12Abc", 4, "Normal", ""},
		{"abcdefghijkl", "2~3..", "ABCDEFGHijkl", 8, "Normal", ""},
		{"a", "i~\x1b", "~a", 0, "Normal", ""},
		{"aBहि\nnext", "9~", "Abहि\nnext", 2, "Normal", ""},
		{"abc\n\nabc", "~j2.G0.", "Abc\n\nAbc", 6, "Normal", ""},
		{"\nnext", "~", "\nnext", 0, "Normal", ""},
		{"हि👩‍💻éßZ", "4~", "हि👩‍💻ÉẞZ", len("हि👩‍💻Éẞ"), "Normal", ""},
		{"ᾀᾈᾳᾼﬃz", "5~", "ᾈᾀᾼᾳﬃz", len("ᾈᾀᾼᾳﬃ"), "Normal", ""},
		{"ᾐᾠῃῳz", "2~.", "ᾘᾨῌῼz", len("ᾘᾨῌῼ"), "Normal", ""},
		{"a👩‍💻\nb", "9x", "\nb", 0, "Normal", "a👩‍💻"},
		{"", "2s", "", 0, "Insert", ""},
		{"abc", "2s", "c", 0, "Insert", "ab"},
		{"ab\ncd\nef", "2D", "\nef", 0, "Normal", "ab\ncd"},
		{"ab\ncd\nef", "l2C", "a\nef", 1, "Insert", "b\ncd"},
		{"abc", "c2h", "abc", 0, "Normal", ""},
		{"abc", "c2j", "abc", 0, "Normal", ""},
		{fourWords, "3w2b", fourWords, 4, "Normal", ""},
		{fourWords, "3e", fourWords, 12, "Normal", ""},
		{"a b\nc", "2dw", "\nc", 0, "Normal", "a b"},
		{"a b  \n c", "2yw", "a b  \n c", 0, "Normal", "a b  "},
		{"a\nb c", "d2w", "c", 0, "Normal", "a\nb "},
		{fourWords, "3dw", "four", 0, "Normal", "one two three "},
		{fourWords, "d3w", "four", 0, "Normal", "one two three "},
		{"one two three four five six seven", "2d3w", "seven", 0, "Normal", "one two three four five six "},
		{fourWords, "2cw", " three four", 0, "Insert", "one two"},
		{"one two three", "2ye", "one two three", 0, "Normal", "one two "},
		{"a\nb\nc\nd", "2d2d", "", 0, "Normal", "a\nb\nc\nd"},
		{"a\nb\nc", "2cc", "\nc", 0, "Insert", "a\nb\n"},
		{"a\n", "1ccX", "X\n", 1, "Insert", "a"},
		{"a\n", "2ccX", "X", 1, "Insert", "a\n"},
		{"a\nb\n", "c2jX", "X", 1, "Insert", "a\nb\n"},
		{"a\nb\n", "2jc2kX", "X", 1, "Insert", "a\nb\n"},
		{"a\nb\n", "jc2kX", "X\n", 1, "Insert", "a\nb\n"},
		{"a\nb\nc\n", "c2jX", "X\n", 1, "Insert", "a\nb\nc\n"},
		{"a\nb\nc", "2yy", "a\nb\nc", 0, "Normal", "a\nb\n"},
		{"a\nb\nc\nd", "d2j", "d", 0, "Normal", "a\nb\nc\n"},
		{"", "2cc", "", 0, "Insert", ""},
		{"", "2cw", "", 0, "Insert", ""},
		{"", "2c$", "", 0, "Insert", ""},
		{"a\n", "2$2cw", "a\n", 2, "Insert", ""},
		{"a\n", "2$2c$", "a\n", 2, "Insert", ""},
		{"abc\n\ntail", "ld2$", "a\ntail", 1, "Normal", "bc\n"},
		{"abc\ndef\ntail", "ld2$", "a\ntail", 1, "Normal", "bc\ndef"},
		{"a\n\nb", "2ddp", "b\na\n", 2, "Normal", "a\n\n"},
		{"a\n\n", "2ddp", "a\n", 0, "Normal", "a\n\n"},
		{"a\n\nb", "2ccX\x1bp", "X\na\n\nb", 2, "Normal", "a\n\n"},
		{"a\n", "2$", "a\n", 2, "Normal", ""},
		{"abcdef", "3ld2h", "adef", 1, "Normal", "bc"},
		{"a👩‍💻b", "d2l", "b", 0, "Normal", "a👩‍💻"},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			m := vimTestModel(tc.input)
			m = vimRunText(t, m, tc.command)
			if got := m.composer.Value(); got != tc.want {
				t.Errorf("value = %q, want %q", got, tc.want)
			}
			if got := m.vimValueByteOffset(); got != tc.cursor {
				t.Errorf("cursor = %d, want %d", got, tc.cursor)
			}
			mode := "Normal"
			if m.vimReplaceMode {
				mode = "Replace"
			} else if m.vimInsert {
				mode = "Insert"
			}
			if mode != tc.mode {
				t.Errorf("mode = %s, want %s", mode, tc.mode)
			}
			if got := m.vimYank; got != tc.killed {
				t.Errorf("kill buffer = %q, want %q", got, tc.killed)
			}
			if m.vimPendingOp != "" || m.vimPendingObject != "" || m.vimPendingG || m.vimPendingReplace || m.vimPendingFind {
				t.Errorf("pending state left: op=%q object=%q g=%v replace=%v find=%v", m.vimPendingOp, m.vimPendingObject, m.vimPendingG, m.vimPendingReplace, m.vimPendingFind)
			}
		})
	}

	m := vimTestModel("1\n2\n3\n4\n5\n6\n7\n8\n9\n10")
	m = vimRunText(t, m, "9dd")
	if got := m.composer.Value(); got != "10" {
		t.Fatalf("9dd value = %q, want 10", got)
	}
	if got := m.vimYank; got != "1\n2\n3\n4\n5\n6\n7\n8\n9\n" {
		t.Fatalf("9dd kill buffer = %q", got)
	}
}

func TestVimCountExpiryResetSaturationAndLiteralDigitsLikeRust(t *testing.T) {
	// Bare counts expire ten seconds after the last digit, and the deadline
	// resets on each digit. Once operator-pending, the count stays frozen.
	m := vimTestModel("one two three")
	t0 := time.Now()
	m.now = func() time.Time { return t0 }
	m = vimRunText(t, m, "2")
	m.now = func() time.Time { return t0.Add(9 * time.Second) }
	m = vimRunText(t, m, "0")
	m.now = func() time.Time { return t0.Add(18 * time.Second) }
	if !m.vimCountActiveAt(m.currentTime()) {
		t.Fatal("count expired before operator deadline")
	}
	m = vimRunText(t, m, "d")
	m.now = func() time.Time { return t0.Add(30 * time.Second) }
	if !m.vimCountActiveAt(m.currentTime()) || m.vimCountValue() != 20 {
		t.Fatalf("operator count = active:%v value:%d, want frozen 20", m.vimCountActiveAt(m.currentTime()), m.vimCountValue())
	}
	m = vimRunText(t, m, "w")
	if got := m.composer.Value(); got != "" {
		t.Fatalf("2 0 dw = %q, want empty (20 words saturating buffer)", got)
	}

	// 10l then 0 returns to line start; unknown key cancels a bare count and is
	// consumed instead of becoming literal input.
	m = vimTestModel("abcdefghijklmnop")
	m = vimRunText(t, m, "10l")
	if got := m.vimValueByteOffset(); got != 10 {
		t.Fatalf("10l cursor = %d, want 10", got)
	}
	m = vimRunText(t, m, "0")
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("0 cursor = %d, want 0", got)
	}
	m = vimRunText(t, m, "9\x1bl2zl")
	if got := m.vimValueByteOffset(); got != 3 {
		t.Fatalf("9 Esc l 2 z l cursor = %d, want 3", got)
	}
	m = vimRunText(t, m, "lr3i42\x1b")
	if got := m.composer.Value(); got != "a423bcdefghijklmnop" {
		t.Fatalf("insert literal digits = %q", got)
	}

	// Saturation protects traversal and multibyte boundaries.
	long := "a"
	m = vimTestModel(long)
	m = vimRunText(t, m, "999999999999l")
	if got := m.vimValueByteOffset(); got != 1 {
		t.Fatalf("saturated EOF cursor = %d, want 1", got)
	}
	text := strings.Repeat("a", 10_000) + "👩‍💻"
	m = vimTestModel(text)
	m = vimRunText(t, m, "99999l")
	if got := m.vimValueByteOffset(); got != 999 {
		t.Fatalf("99999l cursor = %d, want 999", got)
	}
	m = vimRunText(t, m, "99999h")
	if got := m.vimValueByteOffset(); got != 0 {
		t.Fatalf("99999h cursor = %d, want 0", got)
	}
	m = vimRunText(t, m, "d99999l")
	if got := m.vimYank; len(got) != 999 {
		t.Fatalf("d99999l kill length = %d, want 999", len(got))
	}
}

func TestVimCountedEditRepeatsSemanticallyAfterRemapLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("vim_operator", "motion_word_forward", []string{"z"}); err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36, KeymapConfig: config})
	m.vimMode = true
	m.vimInsert = false
	m.composer.SetValue("one two three four five six")
	m.composer.SetCursorColumn(0)
	m = vimRunText(t, m, "d2z")
	if got := m.composer.Value(); got != "three four five six" {
		t.Fatalf("d2z = %q, want three four five six", got)
	}
	m = vimRunText(t, m, ".")
	if got := m.composer.Value(); got != "five six" {
		t.Fatalf("d2z. = %q, want five six", got)
	}
}
