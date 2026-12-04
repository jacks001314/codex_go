package appserver

import "testing"

// TestHasPostToolUseMatchStopsAtTheFirstMatchLikeRust covers Rust #65714: the
// preview query shares the dispatch selection rules, so a disabled, untrusted,
// wrong-event, or non-matching handler never counts as a match.
func TestHasPostToolUseMatchStopsAtTheFirstMatchLikeRust(t *testing.T) {
	matching := hookRunnerMetadata("matching", HookEventPostToolUse, "^read_file$", 0)
	disabled := hookRunnerMetadata("disabled", HookEventPostToolUse, "^read_file$", 1)
	disabled.Enabled = false
	untrusted := hookRunnerMetadata("untrusted", HookEventPostToolUse, "^read_file$", 2)
	untrusted.TrustStatus = HookTrustUntrusted
	otherEvent := hookRunnerMetadata("pretool", HookEventPreToolUse, "^read_file$", 3)
	unrelated := hookRunnerMetadata("unrelated", HookEventPostToolUse, "^write_file$", 4)

	if HasPostToolUseMatch([]HookMetadata{disabled, untrusted, otherEvent, unrelated}, "read_file", nil) {
		t.Fatal("unselectable PostToolUse handlers reported a match")
	}
	if !HasPostToolUseMatch([]HookMetadata{disabled, untrusted, otherEvent, unrelated, matching}, "read_file", nil) {
		t.Fatal("matching PostToolUse handler was not reported")
	}
	if !HasPostToolUseMatch([]HookMetadata{matching}, "read_file", []string{"Read"}) {
		t.Fatal("matcher alias input was rejected")
	}
}
