package tui

import "testing"

// TestDecodeGitPathMatchesRust covers gix-quote's ansi_c::undo vectors as
// decode_git_path uses them: an unquoted path is returned untouched, a quoted
// one is unescaped, and anything the decoder cannot consume completely or turn
// into UTF-8 is rejected (Rust #65094).
func TestDecodeGitPathMatchesRust(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		want  string
		valid bool
	}{
		{name: "unquoted", line: "src/main.go", want: "src/main.go", valid: true},
		{name: "spaces stay verbatim", line: " plain file.txt", want: " plain file.txt", valid: true},
		{name: "octal utf8", line: `"caf\303\251.txt"`, want: "café.txt", valid: true},
		{name: "named escapes", line: `"tab\there"`, want: "tab\there", valid: true},
		{name: "quote and backslash", line: `"a\"b\\c"`, want: `a"b\c`, valid: true},
		{name: "latin1 is not utf8", line: `"bad-\351"`, valid: false},
		{name: "unclosed quote", line: `"unclosed`, valid: false},
		{name: "trailing bytes", line: `"closed"tail`, valid: false},
		{name: "invalid escape", line: `"bad\q"`, valid: false},
		{name: "short octal", line: `"bad\3`, valid: false},
		{name: "lone quote", line: `"`, valid: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, ok := DecodeGitPath(testCase.line)
			if ok != testCase.valid {
				t.Fatalf("DecodeGitPath(%q) ok = %v, want %v", testCase.line, ok, testCase.valid)
			}
			if ok && got != testCase.want {
				t.Fatalf("DecodeGitPath(%q) = %q, want %q", testCase.line, got, testCase.want)
			}
		})
	}
}
