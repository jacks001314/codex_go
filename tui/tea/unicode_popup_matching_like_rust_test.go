package tea

import (
	"reflect"
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

func TestTeaSkillPopupFoldedExactRanksBeforePrefixLikeRust(t *testing.T) {
	items := []skillPopupItem{
		{Name: "tool-οστ", DisplayName: "tool-οστ", Path: "skill://tool-prefix"},
		{Name: "tool-ος", DisplayName: "tool-ος", Path: "skill://tool-exact"},
	}
	got := filterSkillPopupItems(items, "tool-οσ", nil, nil)
	names := make([]string, 0, len(got))
	for _, item := range got {
		names = append(names, item.Name)
	}
	if want := []string{"tool-ος", "tool-οστ"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("folded skill order = %#v, want %#v", names, want)
	}
}

func TestFuzzyOnlySlashDraftKeepsArrowCursorMovementLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30})
	draft := "/ſtatus\nexample"
	model.composer.SetValue(draft)
	model.composer.CursorEnd()
	model.refreshSlashPopup()
	if model.slashPopup.Active {
		t.Fatalf("fuzzy-only draft opened slash popup: %#v", model.slashPopup)
	}

	updated, _ := model.Update(keymsg.KeyMsg{Type: keymsg.KeyUp})
	model = updated.(*Model)
	updated, _ = model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'X'}})
	model = updated.(*Model)
	if got, want := model.composer.Value(), "/ſtatusX\nexample"; got != want {
		t.Fatalf("draft after Up and insert = %q, want %q", got, want)
	}

	model = NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30})
	model.composer.SetValue(draft)
	model.composer.CursorEnd()
	updated, _ = model.Update(keymsg.KeyMsg{Type: keymsg.KeyDown})
	model = updated.(*Model)
	updated, _ = model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'X'}})
	model = updated.(*Model)
	if got, want := model.composer.Value(), draft+"X"; got != want {
		t.Fatalf("draft after Down and insert = %q, want %q", got, want)
	}
}

func TestSlashPopupActivationAndFilteringShareCatalogLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30})
	for _, query := range []string{"sta", "model", "zzz", "mdl", "ſtatus"} {
		model.composer.SetValue("/" + query)
		model.composer.CursorEnd()
		model.refreshSlashPopup()
		items := filterSlashPopupItems(model.slashPopupCatalog(), query)
		if got, want := model.slashPopup.Active, len(items) > 0; got != want {
			t.Fatalf("query %q active=%v, filtered items=%d", query, got, len(items))
		}
	}
}
