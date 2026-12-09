//go:build windows

package mxc

import "testing"

// TestArgv0DenyPrefixLikeRust covers Rust #66486: the launch diagnostic reports
// `match` for an exact deny path or a descendant, `none` for an unrelated path
// (including siblings that share a name prefix), and `unknown` when the program
// argument is not an absolute host path.
func TestArgv0DenyPrefixLikeRust(t *testing.T) {
	deny := []string{`C:\Windows`, `D:\restricted\bin`, `E:\`}
	cases := []struct {
		program string
		want    string
	}{
		{program: `C:\Windows`, want: "match"},
		{program: `c:\windows\system32\cmd.exe`, want: "match"},
		{program: `C:\WindowsApps\tool.exe`, want: "none"},
		{program: `D:\restricted\bin`, want: "match"},
		{program: `D:\restricted\bin\tool.exe`, want: "match"},
		{program: `D:\restricted\binary\tool.exe`, want: "none"},
		{program: `E:\anything\tool.exe`, want: "match"},
		{program: `C:\temp\tool.exe`, want: "none"},
		{program: "git.exe", want: "unknown"},
		{program: `relative\tool.exe`, want: "unknown"},
		{program: "", want: "unknown"},
	}
	for _, tc := range cases {
		if got := Argv0DenyPrefix(tc.program, deny); got != tc.want {
			t.Fatalf("Argv0DenyPrefix(%q) = %q, want %q", tc.program, got, tc.want)
		}
	}
}
