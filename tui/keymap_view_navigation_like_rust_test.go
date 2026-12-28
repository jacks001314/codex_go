package tui

import (
	"runtime"
	"strings"
	"testing"
)

// Rust #70413: Back/Forward share the main input surface with global, chat,
// voice, composer and Vim/editor contexts, plus list and agents. Pager and
// approval overlays are independent. These tests pin defaults, reserved
// strokes, yield behavior, and explicit cross-context conflicts.
func TestViewNavigationCatalogDefaultsLikeRust(t *testing.T) {
	back, ok := FindKeymapAction("global", "back")
	if !ok || back.Label != "Back" || back.Description != "Return to the previous main view." {
		t.Fatalf("back descriptor = %#v, %v", back, ok)
	}
	if strings.Join(back.DefaultBindings, ",") != "alt-shift-left,alt-h" {
		t.Fatalf("back defaults = %v", back.DefaultBindings)
	}
	forward, ok := FindKeymapAction("global", "forward")
	if !ok || forward.Label != "Forward" || forward.Description != "Revisit the next main view after going back." {
		t.Fatalf("forward descriptor = %#v, %v", forward, ok)
	}
	if strings.Join(forward.DefaultBindings, ",") != "alt-shift-right,alt-l" {
		t.Fatalf("forward defaults = %v", forward.DefaultBindings)
	}
	bindings, source, custom := ResolvedKeymapBindings(nil, "global", "back")
	if custom || source != "default" || strings.Join(bindings, ",") != "alt-shift-left,alt-h" {
		t.Fatalf("resolved defaults = %v %q %v", bindings, source, custom)
	}
}

func TestViewNavigationReservedBindingsLikeRust(t *testing.T) {
	for _, action := range []string{"back", "forward"} {
		for _, shortcut := range []string{"ctrl-space", "ctrl-space x", "ctrl-x ctrl-space"} {
			config := NewKeymapConfig()
			if err := config.Set("global", action, []string{shortcut}); err != nil {
				t.Fatalf("set %s=%q: %v", action, shortcut, err)
			}
			err := config.Validate()
			if err == nil || !strings.Contains(err.Error(), "tui.keymap.global."+action) || !strings.Contains(err.Error(), "reserved for transcript selection") {
				t.Fatalf("%s=%q error = %v", action, shortcut, err)
			}
		}
		for _, jump := range []string{"ctrl-home", "ctrl-end", "alt-shift-,", "alt-shift-.", "alt-<", "alt->", "alt-shift-<", "alt-shift->"} {
			config := NewKeymapConfig()
			if err := config.Set("global", action, []string{jump}); err != nil {
				t.Fatalf("set %s=%q: %v", action, jump, err)
			}
			err := config.Validate()
			if err == nil || !strings.Contains(err.Error(), "reserved for transcript jumps") {
				t.Fatalf("%s=%q jump error = %v", action, jump, err)
			}
		}
		for _, printable := range []string{"h", "shift-h", "space"} {
			config := NewKeymapConfig()
			if err := config.Set("global", action, []string{printable}); err != nil {
				t.Fatalf("set %s=%q: %v", action, printable, err)
			}
			err := config.Validate()
			if err == nil || !strings.Contains(err.Error(), "printable keys are reserved for text input") {
				t.Fatalf("%s=%q printable error = %v", action, printable, err)
			}
		}
		for _, fixed := range []string{"ctrl-c", "ctrl-d", "ctrl-v", "shift-tab", "esc", "alt-left", "alt-right"} {
			if runtime.GOOS != "windows" && fixed == "ctrl-z" {
				continue
			}
			cfg := NewKeymapConfig()
			cfg.setRaw("global", action, []string{fixed})
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "reserved by `fixed.") {
				t.Fatalf("%s=%q fixed error = %v", action, fixed, err)
			}
		}
		for _, printableFixed := range []string{"/", "!", "@", "$"} {
			cfg := NewKeymapConfig()
			cfg.setRaw("global", action, []string{printableFixed})
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "printable keys are reserved for text input") {
				t.Fatalf("%s=%q printable fixed error = %v", action, printableFixed, err)
			}
		}
		if runtime.GOOS != "windows" {
			cfg := NewKeymapConfig()
			cfg.setRaw("global", action, []string{"ctrl-z"})
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "ctrl-z is reserved for suspend") {
				t.Fatalf("%s ctrl-z error = %v", action, err)
			}
		} else {
			// On Windows Ctrl+Alt+character is AltGr text input and is checked
			// before the fixed paste-image reservation.
			cfg := NewKeymapConfig()
			cfg.setRaw("global", action, []string{"ctrl-alt-v"})
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "printable keys are reserved for text input") {
				t.Fatalf("%s windows ctrl-alt-v error = %v", action, err)
			}
		}
	}
}

func TestViewNavigationExplicitConflictsLikeRust(t *testing.T) {
	for _, overlap := range []struct{ context, action string }{
		{"global", "copy"}, {"chat", "toggle_voice"}, {"composer", "undo"},
		{"editor", "move_line_start"}, {"vim_normal", "move_left"}, {"vim_operator", "motion_left"},
		{"vim_search", "forward"}, {"vim_text_object", "single_quote"},
		{"list", "move_down"}, {"agents", "search"},
	} {
		cfg := NewKeymapConfig()
		_ = cfg.Set("global", "back", []string{"alt-shift-left"})
		_ = cfg.Set(overlap.context, overlap.action, []string{"alt-shift-left"})
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "alt-shift-left") || !strings.Contains(err.Error(), "global.back") || !strings.Contains(err.Error(), overlap.context+"."+overlap.action) {
			t.Fatalf("overlap %s.%s error = %v", overlap.context, overlap.action, err)
		}
	}
	for _, independent := range []struct{ context, action string }{{"pager", "scroll_up"}, {"approval", "approve"}} {
		cfg := NewKeymapConfig()
		_ = cfg.Set("global", "back", []string{"alt-shift-left"})
		_ = cfg.Set(independent.context, independent.action, []string{"alt-shift-left"})
		if err := cfg.Validate(); err != nil {
			t.Fatalf("independent %s.%s should not conflict: %v", independent.context, independent.action, err)
		}
	}
}

func TestViewNavigationDefaultsYieldLikeRust(t *testing.T) {
	for _, overlap := range []struct{ context, action string }{
		{"global", "copy"}, {"editor", "move_line_start"}, {"agents", "search"}, {"list", "move_down"},
	} {
		cfg := NewKeymapConfig()
		_ = cfg.Set(overlap.context, overlap.action, []string{"alt-shift-left", "alt-l x"})
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s.%s should make navigation defaults yield: %v", overlap.context, overlap.action, err)
		}
		back, _, _ := ResolvedKeymapBindings(cfg, "global", "back")
		forward, _, _ := ResolvedKeymapBindings(cfg, "global", "forward")
		if strings.Join(back, ",") != "alt-h" || strings.Join(forward, ",") != "alt-shift-right" {
			t.Fatalf("%s.%s yielded back=%v forward=%v", overlap.context, overlap.action, back, forward)
		}
	}
	cfg := NewKeymapConfig()
	_ = cfg.Set("global", "leader", []string{"alt-l"})
	_ = cfg.Set("global", "hide_all_sidebars", []string{"alt-l x"})
	if err := cfg.Validate(); err != nil {
		t.Fatalf("configured leader should make forward yield: %v", err)
	}
	forward, _, _ := ResolvedKeymapBindings(cfg, "global", "forward")
	if strings.Join(forward, ",") != "alt-shift-right" {
		t.Fatalf("configured leader did not yield forward: %v", forward)
	}
	cfg = NewKeymapConfig()
	cfg.setRaw("global", "back", []string{})
	back, source, custom := ResolvedKeymapBindings(cfg, "global", "back")
	if len(back) != 0 || source != "custom" || !custom {
		t.Fatalf("explicit empty back = %v %q %v", back, source, custom)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("explicit empty back should validate: %v", err)
	}
}
