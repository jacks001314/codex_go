package chatwidget

// Rust #65156: the browsing footer and key routing share one "is something
// interacting" check, so a pending selection or the find bar never sits under
// browsing hints.

import (
	"strings"
	"testing"
)

func browsingFooterOverlay(t *testing.T) *TranscriptOverlay {
	t.Helper()
	overlay := NewTranscriptOverlay(60, 12, "first answer\nsecond answer\nthird answer")
	overlay.SetBrowsingHints("Browsing", "\u21b5 rewind \u00b7 esc back")
	return overlay
}

func TestBrowsingFooterYieldsToFindLikeRust(t *testing.T) {
	overlay := browsingFooterOverlay(t)
	if view := overlay.View(); !strings.Contains(view, "Browsing") {
		t.Fatalf("browsing footer missing while nothing interacts:\n%s", view)
	}

	overlay.BeginFind()
	if !overlay.HasActiveInteraction() {
		t.Fatal("the find bar did not count as an active interaction")
	}
	view := overlay.View()
	if strings.Contains(view, "Browsing") {
		t.Fatalf("browsing footer stayed under the find bar:\n%s", view)
	}
	if !strings.Contains(view, "to scroll") {
		t.Fatalf("the pager hints did not return under the find bar:\n%s", view)
	}

	overlay.CancelFind()
	if view := overlay.View(); !strings.Contains(view, "Browsing") {
		t.Fatalf("browsing footer did not return after the find bar closed:\n%s", view)
	}
}

func TestBrowsingFooterYieldsToSelectionLikeRust(t *testing.T) {
	overlay := browsingFooterOverlay(t)
	if !overlay.BeginSelection() {
		t.Fatal("selection did not start")
	}
	if !overlay.HasActiveInteraction() {
		t.Fatal("a selection did not count as an active interaction")
	}
	if view := overlay.View(); strings.Contains(view, "Browsing") {
		t.Fatalf("browsing footer stayed under an active selection:\n%s", view)
	}
}

func TestRestoringPagerHintsClearsBrowsingFooterLikeRust(t *testing.T) {
	overlay := browsingFooterOverlay(t)
	overlay.SetHints("\u2191/\u2193 to scroll", "q close")
	if overlay.hasBrowsingFooter {
		t.Fatal("restoring the pager hints kept the browsing footer")
	}
	if view := overlay.View(); strings.Contains(view, "Browsing") {
		t.Fatalf("restored pager kept browsing hints:\n%s", view)
	}
}
