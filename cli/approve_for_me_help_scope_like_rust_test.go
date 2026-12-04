package cli

import (
	"strings"
	"testing"
)

// Mirrors Rust #65563 `approve_for_me_help_explains_interactive_scope_and_hides_alias`:
// the preset applies to the initial conversation of an interactive launch, so
// only that surface documents the scope, the exec family keeps the plain launch
// option text, and neither advertises the hidden `--not-so-yolo` alias.
func TestApproveForMeHelpExplainsInteractiveScopeLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		page        string
		interactive bool
	}{
		{name: "root long", page: SubcommandHelpText(&SubcommandHelpRequest{Path: ""}), interactive: true},
		{name: "root short", page: SubcommandHelpText(&SubcommandHelpRequest{Path: "", Short: true}), interactive: true},
		{name: "exec long", page: ExecHelpText(ExecHelpExec, false)},
		{name: "exec short", page: ExecHelpText(ExecHelpExec, true)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.page == "" {
				t.Fatal("help page is empty")
			}
			if got := strings.Contains(testCase.page, "initial conversation"); got != testCase.interactive {
				t.Fatalf("page mentions the initial conversation = %v, want %v", got, testCase.interactive)
			}
			if got := strings.Contains(testCase.page, "codex agents"); got != testCase.interactive {
				t.Fatalf("page mentions codex agents = %v, want %v", got, testCase.interactive)
			}
			if strings.Contains(testCase.page, "--not-so-yolo") {
				t.Fatal("help page leaks the hidden --not-so-yolo alias")
			}
			if !strings.Contains(testCase.page, "      --approve-for-me\n          Route approval requests through automatic review using the workspace-write sandbox") {
				t.Fatal("help page does not document --approve-for-me")
			}
		})
	}
}

// Session mutation pages reuse Rust's SharedCliOptions rather than the TUI
// arguments, so they keep the launch-option wording without the scope note.
func TestSessionMutationHelpKeepsLaunchApproveForMeWordingLikeRust(t *testing.T) {
	for _, path := range []string{"resume", "fork", "archive", "delete", "unarchive"} {
		for _, short := range []bool{false, true} {
			page := SubcommandHelpText(&SubcommandHelpRequest{Path: path, Short: short})
			if !strings.Contains(page, "      --approve-for-me\n          Route approval requests through automatic review using the workspace-write sandbox\n") {
				t.Fatalf("%q page (short=%v) does not keep the launch-option wording", path, short)
			}
			if strings.Contains(page, "initial conversation") {
				t.Fatalf("%q page (short=%v) documents the interactive scope", path, short)
			}
		}
	}
}
