package tui

import (
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestChatScrollActionsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		action      string
		label       string
		description string
	}{
		{"scroll_up", "Scroll Up", "Scroll up by one row."},
		{"scroll_down", "Scroll Down", "Scroll down by one row."},
	} {
		descriptor, ok := FindKeymapAction("chat", tc.action)
		if !ok {
			t.Fatalf("chat.%s missing from the catalog", tc.action)
		}
		if descriptor.Label != tc.label || descriptor.Description != tc.description {
			t.Fatalf("chat.%s = %q / %q, want %q / %q", tc.action, descriptor.Label, descriptor.Description, tc.label, tc.description)
		}
		bindings, source, custom := ResolvedKeymapBindings(nil, "chat", tc.action)
		if custom || source != "default" || len(bindings) != 0 {
			t.Fatalf("chat.%s defaults = %#v source=%q custom=%v, want unbound", tc.action, bindings, source, custom)
		}
	}
}

func TestChatScrollActionsLoadFromConfigLikeRust(t *testing.T) {
	var values map[string]any
	input := `
[tui.keymap.chat]
scroll_up = "ctrl-y"
scroll_down = "ctrl-e"

[tui.keymap.editor]
yank = "f12"
move_line_end = "end"
`
	if err := toml.Unmarshal([]byte(input), &values); err != nil {
		t.Fatalf("toml.Unmarshal error = %v", err)
	}
	config, err := KeymapConfigFromConfigValues(values)
	if err != nil {
		t.Fatalf("KeymapConfigFromConfigValues error = %v", err)
	}
	for action, want := range map[string]string{"scroll_up": "ctrl-y", "scroll_down": "ctrl-e"} {
		bindings, source, custom := ResolvedKeymapBindings(config, "chat", action)
		if !custom || source != "custom" || strings.Join(bindings, ",") != want {
			t.Fatalf("chat.%s = %#v source=%q custom=%v, want %s", action, bindings, source, custom, want)
		}
	}
}

func TestChatScrollReservesCtrlSpaceForTranscriptSelectionLikeRust(t *testing.T) {
	key := KeybindingDisplayLabel("ctrl-space")
	for _, action := range []string{"scroll_up", "scroll_down"} {
		for _, binding := range []string{"ctrl-space", "ctrl-space x", "ctrl-x ctrl-space"} {
			config := NewKeymapConfig()
			if err := config.Set("chat", action, []string{binding}); err != nil {
				t.Fatalf("set chat.%s = %q: %v", action, binding, err)
			}
			err := config.Validate()
			if err == nil {
				t.Fatalf("Validate accepted chat.%s = %q", action, binding)
			}
			if !strings.Contains(err.Error(), "tui.keymap.chat."+action) || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "reserved for transcript selection") {
				t.Fatalf("chat.%s = %q error = %v", action, binding, err)
			}
		}
	}
}

func TestChatScrollBindingsRespectEditorShortcutsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		action       string
		binding      string
		editorAction string
	}{
		{"scroll_up", "ctrl-y", "yank"},
		{"scroll_down", "ctrl-e", "move_line_end"},
	} {
		config := NewKeymapConfig()
		if err := config.Set("chat", tc.action, []string{tc.binding}); err != nil {
			t.Fatalf("set chat.%s: %v", tc.action, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), "chat."+tc.action) || !strings.Contains(err.Error(), "editor."+tc.editorAction) {
			t.Fatalf("chat.%s = %q error = %v, want an editor.%s conflict", tc.action, tc.binding, err, tc.editorAction)
		}

		replacement := "f12"
		if tc.editorAction == "move_line_end" {
			replacement = "end"
		}
		if err := config.Set("editor", tc.editorAction, []string{replacement}); err != nil {
			t.Fatalf("set editor.%s: %v", tc.editorAction, err)
		}
		if err := config.Validate(); err != nil {
			t.Fatalf("chat.%s with editor.%s remapped = %v", tc.action, tc.editorAction, err)
		}
	}
}

func TestChatScrollBindingsRespectVimSearchShortcutsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		scroll string
		search string
	}{
		{"scroll_up", "forward"},
		{"scroll_down", "backward"},
	} {
		config := NewKeymapConfig()
		if err := config.Set("chat", tc.scroll, []string{"f12"}); err != nil {
			t.Fatalf("set chat.%s: %v", tc.scroll, err)
		}
		if err := config.Set("vim_search", tc.search, []string{"f12"}); err != nil {
			t.Fatalf("set vim_search.%s: %v", tc.search, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), "tui.keymap.vim_search") || !strings.Contains(err.Error(), tc.search) || !strings.Contains(err.Error(), "chat."+tc.scroll) {
			t.Fatalf("chat.%s vs vim_search.%s error = %v", tc.scroll, tc.search, err)
		}
	}
}

func TestChatScrollShortcutsAreIndependentOfPagerShortcutsLikeRust(t *testing.T) {
	config := NewKeymapConfig()
	if err := config.Set("chat", "scroll_up", []string{"f12"}); err != nil {
		t.Fatalf("set chat.scroll_up: %v", err)
	}
	if err := config.Set("pager", "scroll_down", []string{"f12"}); err != nil {
		t.Fatalf("set pager.scroll_down: %v", err)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("chat and pager may reuse the same key: %v", err)
	}
	chat, _, _ := ResolvedKeymapBindings(config, "chat", "scroll_up")
	pager, _, _ := ResolvedKeymapBindings(config, "pager", "scroll_down")
	if strings.Join(chat, ",") != strings.Join(pager, ",") || len(chat) != 1 {
		t.Fatalf("chat.scroll_up = %#v, pager.scroll_down = %#v", chat, pager)
	}
}

func TestChatScrollRejectsPlainTextShortcutsLikeRust(t *testing.T) {
	config := NewKeymapConfig()
	if err := config.Set("chat", "scroll_up", []string{"space"}); err != nil {
		t.Fatalf("set chat.scroll_up: %v", err)
	}
	err := config.Validate()
	if err == nil || !strings.Contains(err.Error(), "chat.scroll_up") || !strings.Contains(err.Error(), "printable keys are reserved for text input") {
		t.Fatalf("plain-text chat scroll error = %v", err)
	}
}

func TestChatScrollReservesCtrlSpaceWithinChordsAndLeaderSpecsLikeRust(t *testing.T) {
	for _, binding := range []string{"ctrl-space x", "ctrl-x ctrl-space", "leader ctrl-space"} {
		config := NewKeymapConfig()
		if err := config.Set("chat", "scroll_down", []string{binding}); err != nil {
			t.Fatalf("set chat.scroll_down = %q: %v", binding, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), "reserved for transcript selection") {
			t.Fatalf("chat.scroll_down = %q error = %v", binding, err)
		}
	}
}

func TestChatScrollRejectsPrintableChordStrokesLikeRust(t *testing.T) {
	for _, binding := range []string{"space", "f10 space", "leader space"} {
		config := NewKeymapConfig()
		if err := config.Set("chat", "scroll_up", []string{binding}); err != nil {
			t.Fatalf("set chat.scroll_up = %q: %v", binding, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), "printable keys are reserved for text input") {
			t.Fatalf("chat.scroll_up = %q error = %v", binding, err)
		}
	}
}

func TestChatScrollRejectsFixedMainReservedBindingsLikeRust(t *testing.T) {
	for _, binding := range []string{"ctrl-c", "ctrl-d", "ctrl-v", "shift-tab", "alt-left"} {
		config := NewKeymapConfig()
		if err := config.Set("chat", "scroll_up", []string{binding}); err != nil {
			t.Fatalf("set chat.scroll_up = %q: %v", binding, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), "reserved by `fixed.") {
			t.Fatalf("chat.scroll_up = %q error = %v", binding, err)
		}
	}
}

func TestChatScrollConflictsWithMainSurfaceActionsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		binding      string
		otherContext string
		otherAction  string
	}{
		{"enter", "composer", "submit"},
		{"tab", "composer", "queue"},
	} {
		config := NewKeymapConfig()
		if err := config.Set("chat", "scroll_down", []string{tc.binding}); err != nil {
			t.Fatalf("set chat.scroll_down = %q: %v", tc.binding, err)
		}
		err := config.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.otherContext+"."+tc.otherAction) {
			t.Fatalf("chat.scroll_down = %q error = %v, want %s.%s", tc.binding, err, tc.otherContext, tc.otherAction)
		}
	}
}

// The default ctrl-x leader yields to a configured binding, so chat scrolling
// may take it over when the user has not pinned an explicit leader prefix.
func TestChatScrollMayTakeOverAnInactiveLeaderPrefixLikeRust(t *testing.T) {
	config := NewKeymapConfig()
	if err := config.Set("chat", "scroll_up", []string{"ctrl-x"}); err != nil {
		t.Fatalf("set chat.scroll_up: %v", err)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("Validate rejected an inactive default leader takeover: %v", err)
	}
	prefixes, err := LeaderKeybindings(config)
	if err != nil || len(prefixes) != 0 {
		t.Fatalf("leader prefixes = %#v err = %v, want the default prefix to yield", prefixes, err)
	}
}
