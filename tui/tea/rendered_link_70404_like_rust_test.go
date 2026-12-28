package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

func TestRenderedFooterWebLinkOpensOnPlainReleaseAndSameCellMotionLikeRust(t *testing.T) {
	opened := ""
	model := NewModel(codextui.NewState(nil), Options{
		Width:  100,
		Height: 24,
		OnOpenURL: func(url string) error {
			opened = url
			return nil
		},
	})
	link := codextui.OSC8Hyperlink("https://example.com/docs", "docs")
	model.renderedSelection.regions[renderedRegionFooter] = renderedRegion{
		kind:         renderedRegionFooter,
		x:            0,
		y:            10,
		w:            100,
		h:            1,
		text:         []string{"Tip: docs end"},
		links:        nil,
		documents:    nil,
		webs:         webLinkRanges("Tip: " + link + " end"),
		hash:         renderedRegionHash([]string{"Tip: docs end"}),
		sectionIndex: 0,
	}
	press := mousemsg.MouseMsg{X: 6, Y: 10, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft}
	_, _ = model.Update(press)
	_, _ = model.Update(mousemsg.MouseMsg{X: 6, Y: 10, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft})
	if model.renderedSelection.hasRealRange() {
		t.Fatalf("same-cell rendered motion selected %q", model.renderedSelectionText())
	}
	_, cmd := model.Update(mousemsg.MouseMsg{X: 6, Y: 10, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft})
	runTeaCmd(t, model, cmd)
	if opened != "https://example.com/docs" {
		t.Fatalf("opened = %q", opened)
	}
}

func TestRenderedFooterPlainClickCancelsOnDragAndWheelLikeRust(t *testing.T) {
	for _, interruption := range []string{"drag", "wheel", "release-elsewhere"} {
		t.Run(interruption, func(t *testing.T) {
			opened := ""
			model := NewModel(codextui.NewState(nil), Options{
				Width:  100,
				Height: 24,
				OnOpenURL: func(url string) error {
					opened = url
					return nil
				},
			})
			line := "Tip: " + codextui.OSC8Hyperlink("https://example.com/docs", "docs") + " end"
			model.renderedSelection.regions[renderedRegionFooter] = renderedRegion{
				kind:         renderedRegionFooter,
				x:            0,
				y:            10,
				w:            100,
				h:            1,
				text:         []string{"Tip: docs end"},
				webs:         webLinkRanges(line),
				hash:         renderedRegionHash([]string{"Tip: docs end"}),
				sectionIndex: 0,
			}
			_, _ = model.Update(mousemsg.MouseMsg{X: 6, Y: 10, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft})
			switch interruption {
			case "drag":
				_, _ = model.Update(mousemsg.MouseMsg{X: 9, Y: 10, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft})
				_, cmd := model.Update(mousemsg.MouseMsg{X: 9, Y: 10, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft})
				runTeaCmd(t, model, cmd)
			case "wheel":
				_, _ = model.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonWheelUp})
				_, cmd := model.Update(mousemsg.MouseMsg{X: 6, Y: 10, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft})
				runTeaCmd(t, model, cmd)
			case "release-elsewhere":
				_, cmd := model.Update(mousemsg.MouseMsg{X: 9, Y: 10, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft})
				runTeaCmd(t, model, cmd)
			}
			if opened != "" {
				t.Fatalf("%s opened %q", interruption, opened)
			}
			if model.renderedSelection.active && strings.Contains(model.renderedSelectionText(), "docs") && interruption != "drag" {
				t.Fatalf("%s left selection active", interruption)
			}
		})
	}
}

func TestRenderedWarningsHasNoLinkRangesLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 24})
	model.renderedSelection.regions[renderedRegionWarnings] = renderedRegion{
		kind: renderedRegionWarnings, x: 0, y: 5, w: 100, h: 1,
		text: []string{codextui.OSC8Hyperlink("https://example.com", "warning")},
	}
	if target, ok := model.renderedLinkTargetAt(0, 5); ok || target.valid() {
		t.Fatalf("warnings region claimed link target %#v", target)
	}
}
