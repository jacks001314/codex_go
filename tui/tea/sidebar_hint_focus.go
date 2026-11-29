package tea

import (
	"strings"

	codextui "codex_go/tui"
)

// sidebarHintFocus is the input ownership that Rust footer_hint::HintFocus
// applies to a visible sidebar surface.
type sidebarHintFocus int

const (
	sidebarHintsInactive sidebarHintFocus = iota
	sidebarHintsFocusable
	sidebarHintsActive
)

func (m *Model) sidebarHintFocus(active bool) sidebarHintFocus {
	if active {
		return sidebarHintsActive
	}
	if m.sidebarFocusHint() != "" {
		return sidebarHintsFocusable
	}
	return sidebarHintsInactive
}

// sidebarFocusHint resolves an explicit focus_sidebar_content binding or the
// unclaimed implicit leader-s workspace shortcut.
func (m *Model) sidebarFocusHint() string {
	if m == nil {
		return ""
	}
	bindings, _, custom := codextui.ResolvedKeymapBindings(m.keymapConfig, "global", "focus_sidebar_content")
	if custom {
		for _, binding := range bindings {
			if completion, ok := codextui.LeaderSpecCompletion(binding); ok {
				prefixes, err := codextui.LeaderKeybindings(m.keymapConfig)
				if err == nil && len(prefixes) > 0 {
					return codextui.KeybindingDisplayLabel(prefixes[0] + " " + completion)
				}
				continue
			}
			if strings.TrimSpace(binding) != "" {
				return codextui.KeybindingDisplayLabel(binding)
			}
		}
		return ""
	}
	prefixes, err := codextui.LeaderKeybindings(m.keymapConfig)
	if err != nil || len(prefixes) == 0 {
		return ""
	}
	prefix := prefixes[0]
	actions, _, ok := m.leaderBindingsFor(prefix, nil)
	if !ok || actions["s"] != "global.focus_sidebar_content" {
		return ""
	}
	return codextui.KeybindingDisplayLabel(prefix + " s")
}

func (m *Model) sidebarFocusHintText(active bool) string {
	if m.sidebarHintFocus(active) != sidebarHintsFocusable {
		return ""
	}
	return m.sidebarFocusHint() + " focus sidebar"
}
