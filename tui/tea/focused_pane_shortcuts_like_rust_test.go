package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	"codex_go/tui/markdown"
	mousemsg "codex_go/tui/mousemsg"
)

// Rust dbb9b2e31e: a visible chooser that does not own input hides keyboard
// actions and advertises only the configured shortcut that focuses the pane.
// Mouse buttons remain available, so Back keeps a hit target without an Esc
// label.
func TestSidebarChooserUnfocusedHintsMatchInputOwnerLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	openChooserWithFiles(t, model, []markdown.SidebarFileLink{{Path: "/workspace/docs/readme.md"}}, "/workspace")
	model.transcript.Height = 12
	model.sidebarChoice = model.sidebarChooserFileStart()
	model.sidebarShowingFilePath = true
	model.sidebarChooserFocused = false

	footer := ansi.Strip(model.sidebarChooserFooter(60))
	if !strings.Contains(footer, "back") || !strings.Contains(footer, "focus sidebar") {
		t.Fatalf("unfocused path footer = %q, want Back and the focus shortcut", footer)
	}
	for _, unavailable := range []string{"esc back", "scroll", "open", "move", "hide pane"} {
		if strings.Contains(footer, unavailable) {
			t.Errorf("unfocused path footer advertises %q: %q", unavailable, footer)
		}
	}
	targets := model.sidebarChooserFooterTargets(60)
	if len(targets) != 1 || targets[0].action != "back" {
		t.Fatalf("unfocused footer targets = %+v, want only Back", targets)
	}
}

// Rust dbb9b2e31e: the full-path body itself is a focus surface. Only an
// unmodified left press moves focus; modified and middle presses preserve the
// main composer's ownership and never change the selected file or path view.
func TestSidebarChooserFilePathBodyClickFocusesLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	openChooserWithFiles(t, model, []markdown.SidebarFileLink{{Path: "/workspace/docs/readme.md"}}, "/workspace")
	model.transcript.Height = 12
	model.sidebarChoice = model.sidebarChooserFileStart()
	model.sidebarShowingFilePath = true
	model.sidebarChooserFocused = false
	_ = model.viewString()

	originX, left, _, _, ok := model.sidePaneLayoutInWorkspace()
	if !ok {
		t.Fatal("split layout unavailable")
	}
	x := originX + left + sideWorkspaceDividerWidth + 2
	y := max(model.sidebarTabStripTop, 0) + 4
	choice := model.sidebarChoice
	for _, press := range []mousemsg.MouseMsg{
		{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonMiddle, X: x, Y: y},
		{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, Shift: true, X: x, Y: y},
		{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, Ctrl: true, X: x, Y: y},
	} {
		model.handleSidePaneMouse(press)
		if model.sidebarChooserFocused {
			t.Fatalf("modified/non-left press focused the path pane: %+v", press)
		}
	}
	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: x, Y: y,
	})
	runTeaCmd(t, model, cmd)
	if !handled || !model.sidebarChooserFocused {
		t.Fatalf("plain left path press handled=%t focused=%t", handled, model.sidebarChooserFocused)
	}
	if model.sidebarChoice != choice || !model.sidebarShowingFilePath {
		t.Fatalf("path press changed choice/path: choice=%d path=%t", model.sidebarChoice, model.sidebarShowingFilePath)
	}
}

// Rust dbb9b2e31e: document-reader shortcuts follow pane focus, including the
// full-path branch. A parked preview must not imply that Esc, paging, Find,
// copy, or path toggles will act on it.
func TestSidebarDocumentUnfocusedHintsMatchInputOwnerLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	tab := openDocumentTabAt(t, model, SidebarDocumentView{
		Path: "/workspace/docs/readme.md",
		Text: "# Guide\n\nBody\n",
	})
	model.transcript.Height = 12
	model.sidebarChooserFocused = false

	rendered := ansi.Strip(model.renderSidebarDocument(60, 12))
	if !strings.Contains(rendered, "focus sidebar") {
		t.Fatalf("unfocused document has no focus hint:\n%s", rendered)
	}
	footer := strings.Split(rendered, "\n")[11]
	for _, unavailable := range []string{"esc close", " read", " find", " select", "copy path", "show path"} {
		if strings.Contains(footer, unavailable) {
			t.Errorf("unfocused document advertises %q:\n%s", unavailable, rendered)
		}
	}

	top := 0
	tab.PathScroll = &top
	path := ansi.Strip(model.renderSidebarDocument(60, 12))
	if !strings.Contains(path, "focus sidebar") {
		t.Fatalf("unfocused document path has no focus hint:\n%s", path)
	}
	for _, unavailable := range []string{"hide path", "copy path"} {
		if strings.Contains(path, unavailable) {
			t.Errorf("unfocused document path advertises %q:\n%s", unavailable, path)
		}
	}
}

// Rust dbb9b2e31e: the watch-only reader handles pager keys directly, so its
// footer chooses the first single-key pager binding rather than advertising a
// configured chord that this surface cannot dispatch. When parked, those
// reader actions disappear in favour of the pane-focus shortcut.
func TestSidebarWatchOnlyReaderHintsMatchFocusAndPagerLikeRust(t *testing.T) {
	model := newSidebarReaderFocusModel(t)
	config := codextui.NewKeymapConfig()
	if err := config.Set("pager", "scroll_up", []string{"f12 u", "up"}); err != nil {
		t.Fatalf("configure scroll up: %v", err)
	}
	if err := config.Set("pager", "scroll_down", []string{"f12 d", "down"}); err != nil {
		t.Fatalf("configure scroll down: %v", err)
	}
	if err := config.Set("pager", "find", []string{"f12 f", "f3"}); err != nil {
		t.Fatalf("configure find: %v", err)
	}
	model.keymapConfig = config
	runTeaCmd(t, model, model.switchToSidebarAgent("agent-1"))
	if !watchOnlySidePane(model.activeSide) {
		t.Fatalf("active side = %#v, want watch-only reader", model.activeSide)
	}

	content := strings.Repeat("agent line\n", 40)
	parked, _, _ := model.composeWatchOnlySidePane(content, 60, 8, sidePaneTail)
	parkedText := ansi.Strip(strings.Join(parked, "\n"))
	if !strings.Contains(parkedText, "focus sidebar") {
		t.Fatalf("parked reader has no focus hint:\n%s", parkedText)
	}
	if strings.Contains(parkedText, " read") || strings.Contains(parkedText, " find") {
		t.Fatalf("parked reader advertises pager actions:\n%s", parkedText)
	}

	if !model.focusSidebarReader() {
		t.Fatal("reader did not take focus")
	}
	focused, _, _ := model.composeWatchOnlySidePane(content, 60, 8, sidePaneTail)
	focusedText := ansi.Strip(strings.Join(focused, "\n"))
	for _, want := range []string{"↑/↓ read", "f3 find"} {
		if !strings.Contains(focusedText, want) {
			t.Errorf("focused reader missing %q:\n%s", want, focusedText)
		}
	}
	for _, unavailable := range []string{"f12 u", "f12 d", "f12 f", "focus sidebar"} {
		if strings.Contains(focusedText, unavailable) {
			t.Errorf("focused reader advertises %q:\n%s", unavailable, focusedText)
		}
	}
}
