package sandbox

import (
	"testing"

	"codex_go/utils"
)

// TestPreparedReadDenialsBatchWindowsGlobsLikeRust covers Rust #66492: Windows
// deny globs match case-insensitively against a candidate that is prepared once
// per check, so a rule for `id_rsa` denies `ID_RSA` while leaving `id_rsa.pub`
// readable, and several globs are all consulted.
func TestPreparedReadDenialsBatchWindowsGlobsLikeRust(t *testing.T) {
	cwd := `C:\work\repo`
	entries := []FileSystemSandboxEntry{
		{Access: FileSystemAccessDeny, Path: FileSystemPath{Type: "glob_pattern", Pattern: cwd + `\**\id_rsa`}},
		{Access: FileSystemAccessDeny, Path: FileSystemPath{Type: "glob_pattern", Pattern: cwd + `\**\*.pem`}},
	}
	context := DenyReadContext{CWD: cwd}
	prepared, err := NewPreparedReadDenials(entries, context)
	if err != nil {
		t.Fatalf("NewPreparedReadDenials() error = %v", err)
	}
	if prepared == nil {
		t.Fatal("NewPreparedReadDenials() = nil, want a prepared matcher")
	}
	if len(prepared.denyGlobs) != 2 || len(prepared.deniedRoots) != 0 {
		t.Fatalf("prepared globs = %#v roots = %#v, want two globs and no roots", prepared.denyGlobs, prepared.deniedRoots)
	}
	for _, tier := range prepared.denyGlobs {
		if tier != lowerTest(tier) {
			t.Fatalf("pattern %q is not pre-lowered for the Windows convention", tier)
		}
	}

	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: cwd + `\.ssh\id_rsa`, want: true},
		{path: cwd + `\.ssh\ID_RSA`, want: true},
		{path: cwd + `\.ssh\id_rsa.pub`, want: false},
		{path: cwd + `\certs\server.PEM`, want: true},
		{path: cwd + `\notes.txt`, want: false},
	} {
		if got := prepared.IsReadDenied(tc.path); got != tc.want {
			t.Fatalf("IsReadDenied(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func lowerTest(value string) string {
	lowered := make([]byte, len(value))
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character >= 'A' && character <= 'Z' {
			character += 'a' - 'A'
		}
		lowered[index] = character
	}
	return string(lowered)
}

// TestPreparedReadDenialsKeepPosixFilenameLikeRust covers the POSIX half of Rust
// #66492: a trailing-dot glob denies a POSIX filename that ends with a literal
// backslash and a dot, while the sibling with a real extension stays allowed.
func TestPreparedReadDenialsKeepPosixFilenameLikeRust(t *testing.T) {
	entries := []FileSystemSandboxEntry{
		{Access: FileSystemAccessDeny, Path: FileSystemPath{Type: "glob_pattern", Pattern: `/workspace/**/*.`}},
	}
	prepared, err := NewPreparedReadDenials(entries, DenyReadContext{CWD: "/workspace"})
	if err != nil {
		t.Fatalf("NewPreparedReadDenials() error = %v", err)
	}
	if prepared == nil {
		t.Fatal("NewPreparedReadDenials() = nil, want a prepared matcher")
	}
	if prepared.convention != utils.ConventionPosix {
		t.Fatalf("convention = %v, want posix", prepared.convention)
	}
	if got := prepared.IsReadDenied(`/workspace/a\..`); !got {
		t.Fatal("POSIX trailing-dot filename was not denied")
	}
	if got := prepared.IsReadDenied(`/workspace/a\.txt`); got {
		t.Fatal("POSIX filename with an extension was denied")
	}
}
