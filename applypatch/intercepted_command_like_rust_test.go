package applypatch

import (
	"strings"
	"testing"
)

func wrappedPatchForInterceptionTest(body string) string {
	return "*** Begin Patch\n" + body + "\n*** End Patch"
}

func bashArgsForInterceptionTest(script string) []string {
	return []string{"bash", "-lc", script}
}

// Rust #57573 `classifies_intercepted_commands_without_a_filesystem`.
func TestClassifiesInterceptedCommandsWithoutFilesystemLikeRust(t *testing.T) {
	cwd := "/workspace"
	patch := wrappedPatchForInterceptionTest("*** Delete File: target")
	explicit := "apply_patch <<'PATCH'\n" + patch + "\nPATCH"
	malformed := "apply_patch <<'PATCH'\ninvalid patch\nPATCH"
	for _, testCase := range []struct {
		name   string
		argv   []string
		square bool
	}{
		{name: "explicit heredoc", argv: bashArgsForInterceptionTest(explicit), square: true},
		{name: "implicit raw patch", argv: bashArgsForInterceptionTest(patch), square: true},
		{name: "malformed heredoc body", argv: bashArgsForInterceptionTest(malformed), square: true},
		{name: "unrelated echo", argv: bashArgsForInterceptionTest("echo apply_patch"), square: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := InterceptsCommand(testCase.argv, cwd); got != testCase.square {
				t.Fatalf("InterceptsCommand(%q) = %t, want %t", testCase.argv, got, testCase.square)
			}
		})
	}
}

func TestInterceptsDirectApplyPatchArgumentsLikeRust(t *testing.T) {
	patch := wrappedPatchForInterceptionTest("*** Add File: foo\n+hi")
	intercepted := [][]string{
		{"apply_patch", patch},
		{"applypatch", patch},
		{"apply_patch", "not a patch"},
		{patch},
		{"sh", "-c", "apply_patch <<EOF\n" + patch + "\nEOF"},
		{"pwsh", "-NoProfile", "-Command", "apply_patch <<'EOF'\n" + patch + "\nEOF"},
		{"cmd.exe", "/c", "apply_patch <<'EOF'\n" + patch + "\nEOF"},
	}
	for _, argv := range intercepted {
		if !InterceptsCommand(argv, "/workspace") {
			t.Fatalf("InterceptsCommand(%q) = false, want true", argv)
		}
	}
	notIntercepted := [][]string{
		{"apply_patch"},
		{"cat", "patch.txt"},
		{"bash", "-lc", "cat <<'EOF'\nhello\nEOF"},
		{"bash", "-lc", "cd /tmp && apply_patch <<'EOF'\n" + patch + "\nEOF && echo done"},
		{"bash", "-lc", "echo apply_patch <<'EOF'\n" + patch + "\nEOF"},
		{"python", "-c", "apply_patch <<'EOF'\n" + patch + "\nEOF"},
	}
	for _, argv := range notIntercepted {
		if InterceptsCommand(argv, "/workspace") {
			t.Fatalf("InterceptsCommand(%q) = true, want false", argv)
		}
	}
}

func TestInterceptsCommandRecognizesCDPrefixLikeRust(t *testing.T) {
	patch := wrappedPatchForInterceptionTest("*** Delete File: target")
	script := "cd /workspace/repo && apply_patch <<-'PATCH'\n" + patch + "\n\tPATCH"
	if !InterceptsCommand(bashArgsForInterceptionTest(script), "/workspace") {
		t.Fatal("cd-prefixed apply_patch heredoc was not intercepted")
	}
}

// Rust #65077 parses the intercepted command into its patch body, the `cd`
// workdir (unresolved), and the patch-level environment id.
func TestParseInterceptedCommandReportsBodyWorkdirAndEnvironmentLikeRust(t *testing.T) {
	patch := "*** Begin Patch\n*** Environment ID: env-1\n*** Delete File: target\n*** End Patch"
	script := "cd repo && apply_patch <<'PATCH'\n" + patch + "\nPATCH"
	intercepted, ok, err := ParseInterceptedCommand(bashArgsForInterceptionTest(script), "/workspace")
	if err != nil || !ok || intercepted == nil {
		t.Fatalf("ParseInterceptedCommand(heredoc) = %#v, %t, %v", intercepted, ok, err)
	}
	if intercepted.Patch != patch || intercepted.Workdir != "repo" || intercepted.EnvironmentID != "env-1" {
		t.Fatalf("intercepted = %#v, want patch %q in workdir repo for env-1", intercepted, patch)
	}

	intercepted, ok, err = ParseInterceptedCommand([]string{"apply_patch", patch}, "/workspace")
	if err != nil || !ok || intercepted == nil {
		t.Fatalf("ParseInterceptedCommand(direct) = %#v, %t, %v", intercepted, ok, err)
	}
	if intercepted.Patch != patch || intercepted.Workdir != "" || intercepted.EnvironmentID != "env-1" {
		t.Fatalf("direct intercepted = %#v, want the patch in the command cwd", intercepted)
	}

	if intercepted, ok, err := ParseInterceptedCommand([]string{"echo", "apply_patch"}, "/workspace"); ok || err != nil || intercepted != nil {
		t.Fatalf("ParseInterceptedCommand(unrelated) = %#v, %t, %v, want no interception", intercepted, ok, err)
	}
}

// A malformed patch is still an intercepted invocation: exec owns the tool's
// error surface, and an implicit raw patch is the same rejection Rust reports.
func TestParseInterceptedCommandRejectsMalformedAndImplicitPatchesLikeRust(t *testing.T) {
	malformed := "*** Begin Patch\ninvalid patch\n*** End Patch"
	intercepted, ok, err := ParseInterceptedCommand(bashArgsForInterceptionTest("apply_patch <<'PATCH'\n"+malformed+"\nPATCH"), "/workspace")
	if intercepted != nil || ok || err == nil {
		t.Fatalf("ParseInterceptedCommand(malformed) = %#v, %t, %v, want a parse failure", intercepted, ok, err)
	}

	valid := wrappedPatchForInterceptionTest("*** Delete File: target")
	intercepted, ok, err = ParseInterceptedCommand(bashArgsForInterceptionTest(valid), "/workspace")
	if intercepted != nil || ok || err == nil || !strings.Contains(err.Error(), "patch detected without explicit call to apply_patch") {
		t.Fatalf("ParseInterceptedCommand(implicit) = %#v, %t, %v, want the implicit invocation rejection", intercepted, ok, err)
	}
}
