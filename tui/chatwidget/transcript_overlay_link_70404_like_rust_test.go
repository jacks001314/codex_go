package chatwidget

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

func clickableLinkOverlay(t *testing.T, content string, onOpen func(string)) *TranscriptOverlay {
	t.Helper()
	overlay := NewTranscriptOverlay(60, 12, content)
	overlay.OnOpenLink = func(destination string) bubbletea.Cmd {
		if onOpen != nil {
			onOpen(destination)
		}
		return nil
	}
	return overlay
}

func TestTranscriptOverlayPlainLinkClickOpensOnReleaseLikeRust(t *testing.T) {
	opened := ""
	content := "See " + codextui.OSC8Hyperlink("https://example.com/docs", "docs") + " end"
	overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
	press := mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1}
	overlay.Update(press)
	if opened != "" {
		t.Fatalf("press opened %q", opened)
	}
	release := mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1}
	overlay.Update(release)
	if opened != "https://example.com/docs" {
		t.Fatalf("release opened %q", opened)
	}
}

func TestTranscriptOverlaySameCellMotionPreservesLinkActivationLikeRust(t *testing.T) {
	opened := ""
	content := "See " + codextui.OSC8Hyperlink("https://example.com/docs", "docs") + " end"
	overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
	press := mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1}
	overlay.Update(press)
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1})
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1})
	if opened != "https://example.com/docs" {
		t.Fatalf("same-cell motion opened %q", opened)
	}
	if overlay.SelectionMarked() {
		t.Fatalf("same-cell motion marked selection %q", overlay.SelectedText())
	}
}

func TestTranscriptOverlayLinkDragAndWheelCancelActivationLikeRust(t *testing.T) {
	for _, kind := range []string{"drag", "wheel", "release-elsewhere"} {
		t.Run(kind, func(t *testing.T) {
			opened := ""
			content := "See " + codextui.OSC8Hyperlink("https://example.com/docs", "docs") + " end"
			overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
			press := mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1}
			overlay.Update(press)
			switch kind {
			case "drag":
				overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft, X: 9, Y: 1})
				overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 9, Y: 1})
			case "wheel":
				overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonWheelUp})
				overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1})
			case "release-elsewhere":
				overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 9, Y: 1})
			}
			if opened != "" {
				t.Fatalf("%s opened %q", kind, opened)
			}
		})
	}
}

func TestTranscriptOverlayBareURLLinkClickOpensOnReleaseLikeRust(t *testing.T) {
	opened := ""
	overlay := clickableLinkOverlay(t, "See https://example.com/docs now", func(url string) { opened = url })
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1})
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1})
	if opened != "https://example.com/docs" {
		t.Fatalf("bare URL opened %q", opened)
	}
}

func TestTranscriptOverlayTableLinkSameCellMotionDoesNotSelectCellLikeRust(t *testing.T) {
	opened := ""
	content := "| Name | Link |\n|---|---|\n| Manual | " + codextui.OSC8Hyperlink("https://example.org", "guide") + " |"
	overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
	row := 0
	for index, line := range overlay.plainLines {
		if strings.Contains(line, "guide") {
			row = index
			break
		}
	}
	col := strings.Index(overlay.plainLines[row], "guide")
	y := row + 1 + overlay.headerRows()
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: col, Y: y})
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft, X: col, Y: y})
	if overlay.SelectionMarked() {
		t.Fatalf("same-cell table motion marked %q", overlay.SelectedText())
	}
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: col, Y: y})
	if opened != "https://example.org" {
		t.Fatalf("table link opened %q", opened)
	}
}

func TestTranscriptOverlayCtrlClickOpensImmediatelyLikeRust(t *testing.T) {
	opened := ""
	content := "See " + codextui.OSC8Hyperlink("https://example.com/docs", "docs") + " end"
	overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
	overlay.Update(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 6, Y: 1, Ctrl: true,
	})
	if opened != "https://example.com/docs" {
		t.Fatalf("Ctrl-click opened %q", opened)
	}
	if overlay.SelectionActive() {
		t.Fatal("Ctrl-click left overlay selection active")
	}
}

func TestTranscriptOverlayPlainClickOpensThreadDestinationLikeRust(t *testing.T) {
	opened := ""
	content := "Open \x1b]8;;codex://threads/123\x07thread\x1b]8;;\x07 now"
	overlay := clickableLinkOverlay(t, content, func(url string) { opened = url })
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 5, Y: 1})
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 5, Y: 1})
	if opened != "codex://threads/123" {
		t.Fatalf("thread link opened %q", opened)
	}
}

func TestTranscriptOverlayThreadDestinationDispatchesToModelLikeRust(t *testing.T) {
	// The pager reports the raw destination; the TUI model maps thread links to
	// openThreadLink just like its owned transcript path.
	content := "Open \x1b]8;;codex://threads/123\x07thread\x1b]8;;\x07 now"
	var got string
	overlay := NewTranscriptOverlay(60, 12, content)
	overlay.OnOpenLink = func(destination string) bubbletea.Cmd {
		got = destination
		return nil
	}
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 5, Y: 1})
	overlay.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 5, Y: 1})
	if got != "codex://threads/123" {
		t.Fatalf("dispatched destination = %q", got)
	}
}
