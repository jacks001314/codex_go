package tui

import (
	"testing"

	"codex_go/tui/keymsg"
)

// Rust #65162: the trust confirmation reserves Ctrl+C for "continue without
// trusting", so pressing it on the trust option never leaves the hooks in a
// half-trusted state. Both the canonical key name and the key event the TUI
// dispatches must reach the same outcome.
func TestStartupHooksReviewCtrlCContinuesWithoutTrustingLikeRust(t *testing.T) {
	for _, key := range []string{"ctrl+c", "ctrl-c", keymsg.KeyMsg{Type: keymsg.KeyCtrlC}.String()} {
		screen := NewStartupHooksReviewScreen(startupHooksReviewTestEntry())
		screen.HandleKey(key)
		if !screen.IsDone() || screen.Outcome().Kind != StartupHooksReviewContinue {
			t.Fatalf("HandleKey(%q) outcome = %#v done=%v, want continue", key, screen.Outcome(), screen.IsDone())
		}
	}
}

// Rust #65162: the fallback only rescues the Ctrl+C shortcut, so Ctrl+D on the
// trust confirmation is not turned into a cancel.
func TestStartupHooksReviewCtrlDDoesNotCancelLikeRust(t *testing.T) {
	screen := NewStartupHooksReviewScreen(startupHooksReviewTestEntry())
	screen.HandleKey("ctrl-d")
	if screen.IsDone() {
		t.Fatalf("ctrl+d finished the screen with %#v", screen.Outcome())
	}
}
