package tea

import (
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/tui/keymsg"
)

// Rust #64752 (tui/tests/suite/focus_palette.rs): switching away from a settled
// composer must not write to the terminal. Go renders by diffing the view, so an
// unchanged view plus no scheduled frame is the same silence.
func TestIdleFocusLossWritesNoTerminalOutputLikeRust(t *testing.T) {
	model, _ := sparkleTestModel(t, "gpt-5", true, DefaultEffectsSettings())
	before := model.viewString()
	if model.frameDemandActive() {
		t.Fatal("idle composer already demands animation frames")
	}

	updated, _ := model.Update(bubbletea.BlurMsg{})
	model = updated.(*Model)
	if after := model.viewString(); after != before {
		t.Fatalf("idle focus loss repainted the frame:\n%s", after)
	}
	if model.frameDemandActive() {
		t.Fatal("idle focus loss demands animation frames")
	}
}

// The starfield stops painting while the terminal is unfocused, so losing focus
// with visible stars clears them and regaining focus brings them back (Rust
// sparkle.rs render gate).
func TestVisibleSparkleClearsOnFocusLossLikeRust(t *testing.T) {
	model, _ := sparkleTestModel(t, "gpt-6-astra", true, DefaultEffectsSettings())
	if dots := countSparkleDots(model.viewString()); dots == 0 {
		t.Fatal("Astra composer rendered no starfield before focus loss")
	}
	withStars := model.viewString()

	updated, _ := model.Update(bubbletea.BlurMsg{})
	model = updated.(*Model)
	cleared := model.viewString()
	if dots := countSparkleDots(cleared); dots != 0 {
		t.Fatalf("unfocused composer still rendered %d stars", dots)
	}
	if cleared == withStars {
		t.Fatal("focus loss did not clear the painted starfield")
	}
	if model.frameDemandActive() {
		t.Fatal("unfocused composer kept demanding animation frames")
	}

	updated, _ = model.Update(bubbletea.FocusMsg{})
	model = updated.(*Model)
	if dots := countSparkleDots(model.viewString()); dots == 0 {
		t.Fatal("focus gain did not resume the starfield")
	}
}

// An active empty-state replay is settled on focus loss so the stored frame
// becomes the static decoration (Rust EmptyStateAnimation::cancel_replay).
func TestBlossomReplaySettlesOnFocusLossLikeRust(t *testing.T) {
	// The empty-state animation lives on the owned fullscreen surface.
	model, now := blossomTestModel(t, true, DefaultEffectsSettings(), 100, 40)
	model.welcomeBlossom.replayStartedAt = now.Add(-100 * time.Millisecond)
	replaying := model.viewString()

	updated, _ := model.Update(bubbletea.BlurMsg{})
	model = updated.(*Model)
	if !model.welcomeBlossom.replayStartedAt.IsZero() {
		t.Fatal("focus loss left the blossom replay running")
	}
	if settled := model.viewString(); settled == replaying {
		t.Fatal("focus loss did not settle the replayed blossom")
	}
}

// Focus gain already draws, so a keystroke right after it must land without
// waiting for another animation frame.
func TestInputAcceptedImmediatelyAfterFocusReturnsLikeRust(t *testing.T) {
	model, _ := sparkleTestModel(t, "gpt-5", true, DefaultEffectsSettings())
	model.Update(bubbletea.BlurMsg{})
	updated, _ := model.Update(bubbletea.FocusMsg{})
	model = updated.(*Model)

	if _, cmd := model.Update(keymsg.KeyMsg(keymsg.Key{Type: keymsg.KeyRunes, Runes: []rune{'x'}})); cmd == nil && model.composerText() != "x" {
		t.Fatal("focus gain did not accept input immediately")
	}
	if got := model.composerText(); got != "x" {
		t.Fatalf("composer after focus = %q, want the typed rune", got)
	}
}
