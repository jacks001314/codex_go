package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
)

func modelSlashDescriptionCatalog() []codextui.ModelPickerOption {
	return []codextui.ModelPickerOption{
		{ID: "gpt-5.6", Label: "GPT-5.6"},
		{ID: "gpt-5.6-terra", Label: "Cloud Terra"},
	}
}

// TestModelSlashDescriptionShowsSelectedModelLikeRust pins Rust #67878: the
// /model row carries the selected model's display name so the current choice is
// visible without opening the picker.
func TestModelSlashDescriptionShowsSelectedModelLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{Model: "gpt-5.6", Provider: "openai"})
	state.SetThreadID("thread-model-description")
	model := NewModel(state, Options{Width: 100, Height: 24, ModelPickerOptions: modelSlashDescriptionCatalog()})
	typeText(t, model, "/")

	item, ok := slashPopupItemByName(model, "model")
	if !ok {
		t.Fatal("slash catalog is missing /model")
	}
	const want = "GPT-5.6 · choose model and reasoning effort"
	if item.Description != want {
		t.Fatalf("/model description = %q, want %q", item.Description, want)
	}
	if view := model.viewString(); !strings.Contains(view, want) {
		t.Fatalf("slash popup view is missing %q:\n%s", want, view)
	}
}

// TestModelSlashDescriptionRefreshesWhileOpenLikeRust covers a live model
// change and a staged Cloud choice, both of which must update the open menu.
func TestModelSlashDescriptionRefreshesWhileOpenLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{Model: "gpt-5.6", Provider: "openai"})
	state.SetThreadID("thread-model-refresh")
	model := NewModel(state, Options{Width: 100, Height: 24, ModelPickerOptions: modelSlashDescriptionCatalog()})
	typeText(t, model, "/m")
	if !model.slashPopup.Active {
		t.Fatal("slash popup did not open")
	}

	model.State.Model = "gpt-5.6-terra"
	model.refreshServiceTierCommands()
	item, ok := slashPopupItemByName(model, "model")
	if !ok {
		t.Fatal("slash catalog lost /model")
	}
	if want := "Cloud Terra · choose model and reasoning effort"; item.Description != want {
		t.Fatalf("/model description after model change = %q, want %q", item.Description, want)
	}

	model.State.Model = "gpt-5.6"
	model.serverOwnedSettings = true
	model.refreshServiceTierCommands()
	if ok := model.stageCloudModelSelection("gpt-5.6-terra", "high"); !ok {
		t.Fatal("stageCloudModelSelection rejected a catalog model")
	}
	item, ok = slashPopupItemByName(model, "model")
	if !ok {
		t.Fatal("slash catalog lost /model after staging")
	}
	if want := "Cloud Terra · choose model and reasoning effort"; item.Description != want {
		t.Fatalf("/model description with staged Cloud choice = %q, want %q", item.Description, want)
	}
}

// TestModelSlashDescriptionKeepsDefaultWithoutSelectionLikeRust pins the
// fallback: with no selected model the ordinary description stays.
func TestModelSlashDescriptionKeepsDefaultWithoutSelectionLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{})
	state.SetThreadID("thread-model-empty")
	model := NewModel(state, Options{Width: 100, Height: 24, ModelPickerOptions: modelSlashDescriptionCatalog()})
	typeText(t, model, "/")
	item, ok := slashPopupItemByName(model, "model")
	if !ok {
		t.Fatal("slash catalog is missing /model")
	}
	if want := "choose what model and reasoning effort to use"; item.Description != want {
		t.Fatalf("/model description without selection = %q, want %q", item.Description, want)
	}
}
