package applypatch

import (
	"strings"
	"testing"
)

// TestInterceptedCDPathMustBeLiteralLikeRust covers Rust #66440: an apply_patch
// heredoc whose inline `cd` needs shell expansion, globbing, or an extra argument
// is rejected as an unsupported invocation instead of being handed to the shell,
// while literal and quoted literal paths (spaces, `\` separators, a trailing `$`)
// stay supported.
func TestInterceptedCDPathMustBeLiteralLikeRust(t *testing.T) {
	heredoc := func(prefix string) string {
		return prefix + "apply_patch <<'PATCH'\n*** Begin Patch\n*** Add File: note.txt\n+hi\n*** End Patch\nPATCH"
	}
	accepted := []struct {
		prefix string
		want   string
	}{
		{prefix: "cd src && ", want: "src"},
		{prefix: `cd "foo bar" && `, want: "foo bar"},
		{prefix: `cd "src$" && `, want: "src$"},
		{prefix: `cd 'raw $home' && `, want: "raw $home"},
		{prefix: `cd nested/alt && `, want: "nested/alt"},
		{prefix: "cd src\t&& ", want: "src"},
		{prefix: "", want: ""},
	}
	for _, tc := range accepted {
		script := heredoc(tc.prefix)
		command, intercepted, err := ParseInterceptedCommand([]string{"bash", "-lc", script}, "/workspace")
		if err != nil {
			t.Fatalf("ParseInterceptedCommand(%q) error = %v", tc.prefix, err)
		}
		if !intercepted || command == nil {
			t.Fatalf("ParseInterceptedCommand(%q) did not intercept the patch", tc.prefix)
		}
		if command.Workdir != tc.want {
			t.Fatalf("ParseInterceptedCommand(%q) workdir = %q, want %q", tc.prefix, command.Workdir, tc.want)
		}
	}

	rejected := []string{
		`cd packages/$PACKAGE && `,
		`cd ~/repo && `,
		`cd src$ && `,
		`cd src* && `,
		`cd -- src && `,
		`cd src && cd other && `,
		`cd src; `,
	}
	for _, prefix := range rejected {
		command, intercepted, err := ParseInterceptedCommand([]string{"bash", "-lc", heredoc(prefix)}, "/workspace")
		if err == nil || !strings.Contains(err.Error(), "Unsupported apply_patch invocation") {
			t.Fatalf("ParseInterceptedCommand(%q) error = %v, want the unsupported-invocation rejection", prefix, err)
		}
		if intercepted || command != nil {
			t.Fatalf("ParseInterceptedCommand(%q) intercepted = %v, want a rejection before any patch runs", prefix, intercepted)
		}
	}
}
