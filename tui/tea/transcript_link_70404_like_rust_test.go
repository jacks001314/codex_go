package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

func transcriptWebLinkModel(t *testing.T, markdown string) (*Model, *string) {
	t.Helper()
	opened := ""
	state := codextui.NewState(&codextui.Options{Model: "gpt-5"})
	state.ThreadID = "thread-transcript-link"
	state.AddMessage(codextui.RoleAssistant, markdown)
	model := NewModel(state, Options{
		Width:  100,
		Height: 24,
		OnOpenURL: func(url string) error {
			opened = url
			return nil
		},
	})
	_ = model.viewString()
	return model, &opened
}

func firstTranscriptLinkCell(t *testing.T, model *Model) (int, int) {
	t.Helper()
	region := model.transcriptSelectionRegion
	if region.w <= 0 {
		t.Fatalf("transcript region not registered: %#v", region)
	}
	for row := 0; row < region.h; row++ {
		if links := region.webs[row]; len(links) > 0 {
			return region.x + links[0].Start, region.y + row
		}
		if links := region.documents[row]; len(links) > 0 {
			return region.x + links[0].Start, region.y + row
		}
		if links := region.links[row]; len(links) > 0 {
			return region.x + links[0].Start, region.y + row
		}
	}
	t.Fatalf("no link painted in transcript %#v", region.text)
	return 0, 0
}

func TestPlainTranscriptLinkClicksOpenOnReleaseLikeRust(t *testing.T) {
	for _, markdown := range []string{
		"See https://example.com/docs for details.",
		"See [docs](https://example.com/docs) for details.",
	} {
		model, opened := transcriptWebLinkModel(t, markdown)
		x, y := firstTranscriptLinkCell(t, model)
		_, cmd := model.Update(mousemsg.MouseMsg{
			X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
		})
		if cmd != nil || *opened != "" {
			t.Fatalf("plain press opened before release: cmd=%v opened=%q", cmd != nil, *opened)
		}
		_, cmd = model.Update(mousemsg.MouseMsg{
			X: x, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
		})
		runTeaCmd(t, model, cmd)
		if *opened != "https://example.com/docs" {
			t.Fatalf("plain click on %q opened %q", markdown, *opened)
		}
		if model.transcriptSelection.active {
			t.Fatalf("plain link click left selection active: %#v", model.transcriptSelection)
		}
	}
}

func TestSameCellMotionOnTableLinkDoesNotSelectGlyphLikeRust(t *testing.T) {
	model, opened := transcriptWebLinkModel(t,
		"| Name | Link |\n|---|---|\n| Manual | [guide](https://example.org) |")
	x, y := firstTranscriptLinkCell(t, model)
	_, _ = model.Update(mousemsg.MouseMsg{
		X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
	})
	if model.transcriptSelectionText() != "" {
		t.Fatalf("press selected glyph %q", model.transcriptSelectionText())
	}
	_, _ = model.Update(mousemsg.MouseMsg{
		X: x, Y: y, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft,
	})
	if view := model.viewString(); strings.Contains(view, "\x1b[7m") {
		t.Fatalf("same-cell motion highlighted a glyph:\n%s", view)
	}
	if model.transcriptSelectionText() != "" {
		t.Fatalf("same-cell motion selected %q", model.transcriptSelectionText())
	}
	_, cmd := model.Update(mousemsg.MouseMsg{
		X: x, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
	})
	runTeaCmd(t, model, cmd)
	if *opened != "https://example.org" {
		t.Fatalf("same-cell table link opened %q", *opened)
	}
}

func TestDraggingTranscriptLinkNeverOpensLikeRust(t *testing.T) {
	for _, returnToOrigin := range []bool{false, true} {
		model, opened := transcriptWebLinkModel(t, "See [documentation](https://example.com/docs) now.")
		x, y := firstTranscriptLinkCell(t, model)
		_, _ = model.Update(mousemsg.MouseMsg{
			X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
		})
		_, _ = model.Update(mousemsg.MouseMsg{
			X: x + 3, Y: y, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft,
		})
		if model.transcriptSelectionText() == "" {
			t.Fatal("link drag did not select text")
		}
		releaseX := x + 3
		if returnToOrigin {
			_, _ = model.Update(mousemsg.MouseMsg{
				X: x, Y: y, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft,
			})
			releaseX = x
		}
		_, cmd := model.Update(mousemsg.MouseMsg{
			X: releaseX, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
		})
		runTeaCmd(t, model, cmd)
		if *opened != "" {
			t.Fatalf("drag opened %q", *opened)
		}
		if !returnToOrigin && model.transcriptSelectionText() == "" {
			t.Fatal("drag lost its selected text")
		}
	}
}

func TestScrollingOrReleasingElsewhereCancelsTranscriptLinkLikeRust(t *testing.T) {
	for _, kind := range []string{"wheel", "release-elsewhere"} {
		model, opened := transcriptWebLinkModel(t, "See [docs](https://example.com/docs) now.")
		x, y := firstTranscriptLinkCell(t, model)
		_, _ = model.Update(mousemsg.MouseMsg{
			X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
		})
		if kind == "wheel" {
			_, _ = model.Update(mousemsg.MouseMsg{
				Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonWheelUp,
			})
		} else {
			_, cmd := model.Update(mousemsg.MouseMsg{
				X: x + 3, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
			})
			runTeaCmd(t, model, cmd)
			if *opened != "" {
				t.Fatalf("%s opened %q", kind, *opened)
			}
		}
		if model.transcriptSelection.active {
			_, _ = model.Update(mousemsg.MouseMsg{
				X: x, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
			})
		}
		runTeaCmd(t, model, bubbletea.Batch())
		if *opened != "" {
			t.Fatalf("%s left a pending link that opened %q", kind, *opened)
		}
	}
}

func TestCopyOnSelectPreservesTranscriptLinkActivationAndIgnoresEmptyDragsLikeRust(t *testing.T) {
	markdown := "See [example.com](https://example.com/docs) now."
	type dragCase struct {
		name       string
		drags      []int
		releaseRel int
		wantOpen   bool
		wantCopy   bool
	}
	cases := []dragCase{
		{name: "click", drags: nil, releaseRel: 0, wantOpen: true},
		{name: "same cell motion", drags: []int{0}, releaseRel: 0, wantOpen: true},
		{name: "release only elsewhere", drags: nil, releaseRel: 5},
		{name: "same cell then away", drags: []int{0}, releaseRel: 5, wantCopy: true},
		{name: "drag away", drags: []int{5}, releaseRel: 5, wantCopy: true},
		{name: "drag away release back", drags: []int{5}, releaseRel: 0},
		{name: "drag away and back", drags: []int{5, 0}, releaseRel: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var copied string
			state := codextui.NewState(&codextui.Options{Model: "gpt-5"})
			state.ThreadID = "thread-transcript-link"
			state.AddMessage(codextui.RoleAssistant, markdown)
			openedValue := ""
			model := NewModel(state, Options{
				Width:        100,
				Height:       24,
				CopyOnSelect: "always",
				OnClipboardWrite: func(text string) error {
					copied = text
					return nil
				},
				OnOpenURL: func(url string) error {
					openedValue = url
					return nil
				},
			})
			_ = model.viewString()
			opened := &openedValue
			x, y := firstTranscriptLinkCell(t, model)
			_, _ = model.Update(mousemsg.MouseMsg{
				X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
			})
			for _, rel := range tc.drags {
				_, _ = model.Update(mousemsg.MouseMsg{
					X: x + rel, Y: y, Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft,
				})
			}
			_, cmd := model.Update(mousemsg.MouseMsg{
				X: x + tc.releaseRel, Y: y, Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft,
			})
			runTeaCmd(t, model, cmd)
			if got := *opened != ""; got != tc.wantOpen {
				t.Fatalf("opened=%v url=%q, want open=%v links=%#v webs=%#v x=%d y=%d", got, *opened, tc.wantOpen, model.transcriptSelectionRegion.links, model.transcriptSelectionRegion.webs, x, y)
			}
			if got := strings.TrimSpace(copied) != ""; got != tc.wantCopy {
				t.Fatalf("copied=%q, want copy=%v", copied, tc.wantCopy)
			}
			if !tc.wantOpen && !tc.wantCopy && model.transcriptSelection.active {
				t.Fatalf("cancelled gesture left selection active: %#v", model.transcriptSelection)
			}
		})
	}
}

func TestPlainTranscriptThreadAndDocumentLinksOpenOnReleaseLikeRust(t *testing.T) {
	// Thread link: unmodified stationary click should switch conversations.
	threadModel, switched := threadLinkModel(t, Options{}, "codex://threads/"+teaThreadLinkID)
	x, y := firstTranscriptLinkCell(t, threadModel)
	cmd := pressReleaseTranscriptPoint(t, threadModel, x, y)
	runTeaCmd(t, threadModel, cmd)
	if len(*switched) != 1 || (*switched)[0] != teaThreadLinkID {
		t.Fatalf("plain thread click switched = %#v", *switched)
	}

	// Document link: unmodified stationary click should open the reader.
	docModel, requests := documentLinkModel(t, "/workspace/docs/guide.md", true)
	x, y = firstTranscriptLinkCell(t, docModel)
	cmd = pressReleaseTranscriptPoint(t, docModel, x, y)
	runTeaCmd(t, docModel, cmd)
	if len(*requests) != 1 || (*requests)[0].Path != "/workspace/docs/guide.md" {
		t.Fatalf("plain document click requests = %#v", *requests)
	}

	// Ctrl-press on a web link still opens immediately (#46884 regression).
	webModel, opened := transcriptWebLinkModel(t, "See https://example.com/docs now")
	x, y = firstTranscriptLinkCell(t, webModel)
	_, cmd = webModel.Update(mousemsg.MouseMsg{
		X: x, Y: y, Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, Ctrl: true,
	})
	runTeaCmd(t, webModel, cmd)
	if *opened != "https://example.com/docs" {
		t.Fatalf("Ctrl-press web link opened %q", *opened)
	}
	if webModel.transcriptSelection.active {
		t.Fatal("Ctrl-press web link left selection active")
	}
}
