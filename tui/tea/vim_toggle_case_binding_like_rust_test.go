package tea

import (
	"runtime"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	keymsg "codex_go/tui/keymsg"
)

func TestVimToggleCaseHonorsDefaultAndRemappedBindingsLikeRust(t *testing.T) {
	cases := []struct {
		name string
		key  keymsg.KeyMsg
	}{
		{"plain tilde", keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'~'}}},
		{"shift tilde", keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'~'}, Mod: bubbletea.ModShift}},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name string
			key  keymsg.KeyMsg
		}{"windows altgr tilde", keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'~'}, Mod: bubbletea.ModCtrl | bubbletea.ModAlt, Alt: true}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := vimTestModel("abc")
			updated, _ := m.Update(tc.key)
			m = updated.(*Model)
			if got := m.composer.Value(); got != "Abc" {
				t.Fatalf("value = %q, want Abc", got)
			}
		})
	}

	t.Run("remapped move left keeps only unclaimed toggle defaults", func(t *testing.T) {
		config := codextui.NewKeymapConfig()
		if err := config.Set("vim_normal", "move_left", []string{"~", "ctrl-alt-~"}); err != nil {
			t.Fatal(err)
		}
		if err := config.Set("vim_normal", "move_right", []string{"shift-~", "g"}); err != nil {
			t.Fatal(err)
		}
		if err := config.Validate(); err != nil {
			t.Fatal(err)
		}
		if bindings, _, _ := codextui.ResolvedKeymapBindings(config, "vim_normal", "toggle_case"); len(bindings) != 0 {
			t.Fatalf("toggle_case bindings = %#v, want all defaults yielded", bindings)
		}
		m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36, KeymapConfig: config})
		m.vimMode = true
		m.vimInsert = false
		m.composer.SetValue("abc")
		m.composer.SetCursorColumn(1)
		m = vimKeyPress(m, '~')
		if got := m.composer.Value(); got != "abc" {
			t.Fatalf("value = %q, want abc", got)
		}
		if got := m.vimValueByteOffset(); got != 0 {
			t.Fatalf("cursor = %d, want 0", got)
		}
	})

	t.Run("plain tilde remap does not steal shift-tilde toggle", func(t *testing.T) {
		config := codextui.NewKeymapConfig()
		if err := config.Set("vim_normal", "move_left", []string{"~"}); err != nil {
			t.Fatal(err)
		}
		if err := config.Validate(); err != nil {
			t.Fatal(err)
		}
		bindings, _, _ := codextui.ResolvedKeymapBindings(config, "vim_normal", "toggle_case")
		wantLeft := []string{"shift-~"}
		if runtime.GOOS == "windows" {
			wantLeft = []string{"shift-~", "ctrl-alt-~"}
		}
		if len(bindings) != len(wantLeft) {
			t.Fatalf("toggle_case bindings = %#v, want %#v", bindings, wantLeft)
		}
		for i := range wantLeft {
			if bindings[i] != wantLeft[i] {
				t.Fatalf("toggle_case bindings = %#v, want %#v", bindings, wantLeft)
			}
		}
		m := NewModel(codextui.NewState(nil), Options{Width: 200, Height: 36, KeymapConfig: config})
		m.vimMode = true
		m.vimInsert = false
		m.composer.SetValue("abc")
		m.composer.SetCursorColumn(1)
		m = vimKeyPress(m, '~')
		if got := m.vimValueByteOffset(); got != 0 || m.composer.Value() != "abc" {
			t.Fatalf("plain ~: cursor=%d value=%q, want 0/abc", got, m.composer.Value())
		}
		updated, _ := m.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'~'}, Mod: bubbletea.ModShift})
		m = updated.(*Model)
		if got := m.composer.Value(); got != "Abc" {
			t.Fatalf("shift-~ value = %q, want Abc", got)
		}
	})
}
