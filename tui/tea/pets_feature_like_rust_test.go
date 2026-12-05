package tea

import (
	"errors"
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

func TestPetsFeatureHidesPopupAndRejectsTypedAndQueuedAliasesLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{
		Width:           90,
		Height:          24,
		FeatureSettings: map[string]bool{"pets": false},
		TUIPet:          "dewey",
	})

	typeText(t, model, "/pet")
	for _, item := range model.slashPopup.Items {
		if item.Name == "pets" {
			t.Fatalf("disabled /pets leaked into /pet completion: %#v", model.slashPopup.Items)
		}
	}
	model.resetComposer()

	for _, input := range []string{"/pets", "/pet chefito"} {
		typeText(t, model, input)
		model.Update(key(keymsg.KeyEnter))
		if got := model.ComposerValue(); got != input {
			t.Fatalf("composer after %q = %q, want preserved", input, got)
		}
		if want := codextui.UnrecognizedSlashCommandMessage(strings.Fields(input)[0]); !strings.Contains(modelMessageText(model), want) {
			t.Fatalf("transcript missing %q: %q", want, modelMessageText(model))
		}
		model.resetComposer()
	}

	before := len(model.State.Messages)
	if cmd := model.submitRequest(SubmitRequest{Prompt: "/pet off"}, true); cmd != nil {
		t.Fatalf("disabled queued alias returned command %#v", cmd)
	}
	if model.tuiPet != "dewey" {
		t.Fatalf("disabled queued alias changed saved pet to %q", model.tuiPet)
	}
	if len(model.State.Messages) != before+1 {
		t.Fatalf("queued rejection added %d messages, want 1", len(model.State.Messages)-before)
	}
	if want := codextui.UnrecognizedSlashCommandMessage("/pet"); !strings.Contains(modelMessageText(model), want) {
		t.Fatalf("queued rejection missing %q: %q", want, modelMessageText(model))
	}
}

func TestPetsFeatureDisablesRuntimeInvalidatesLoadsAndRestoresSavedPetLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	model := NewModel(codextui.NewState(nil), Options{
		Width:           90,
		Height:          24,
		FeatureSettings: map[string]bool{"pets": true},
		TUIPet:          "dewey",
		CodexHome:       codexHome,
		PetEnv:          map[string]string{"KITTY_WINDOW_ID": "1"},
		PetFetch: func(string, int64) ([]byte, error) {
			return petTestSpritesheet(t), nil
		},
	})
	runTeaCmd(t, model, model.takePendingPetLoadCmd())
	if !model.petRuntime.installed() {
		t.Fatal("saved pet did not load while feature was enabled")
	}
	model.applyPetsCommand("")
	if model.modal == nil || model.modal.kind != ModalKindPets {
		t.Fatal("pets picker did not open")
	}

	staleCmd := model.loadPetCmd("dewey")
	if staleCmd == nil {
		t.Fatal("expected in-flight pet load")
	}
	stale, ok := staleCmd().(petLoadMsg)
	if !ok {
		t.Fatalf("pet load returned unexpected message")
	}
	model.applyLocalSettingsValues(SettingsWriteResult{FeatureSettings: map[string]bool{"pets": false}})
	if model.petRuntime.installed() {
		t.Fatal("disabling pets left ambient image installed")
	}
	if model.modal != nil {
		t.Fatal("disabling pets left picker open")
	}
	if model.tuiPet != "dewey" {
		t.Fatalf("disabling pets changed saved selection to %q", model.tuiPet)
	}
	if cmd := model.applyPetLoad(stale); cmd != nil || model.petRuntime.installed() {
		t.Fatal("stale load restored a disabled pet")
	}
	if cmd := model.applyPetsCommand("off"); cmd != nil || model.tuiPet != "dewey" {
		t.Fatal("disabled programmatic pet action changed selection")
	}

	model.applyLocalSettingsValues(SettingsWriteResult{FeatureSettings: map[string]bool{"pets": true}})
	if model.petLoadPending != "dewey" {
		t.Fatalf("re-enable pending pet = %q, want dewey", model.petLoadPending)
	}
	runTeaCmd(t, model, model.takePendingPetLoadCmd())
	if !model.petRuntime.installed() {
		t.Fatal("re-enabling pets did not reload the saved selection")
	}
}

func TestPetsFeatureSkipsStartupLoadAndRejectsReplacedWidgetResultLikeRust(t *testing.T) {
	options := Options{
		Width:           90,
		Height:          24,
		FeatureSettings: map[string]bool{"pets": false},
		TUIPet:          "dewey",
		CodexHome:       t.TempDir(),
		PetEnv:          map[string]string{"KITTY_WINDOW_ID": "1"},
		PetFetch: func(string, int64) ([]byte, error) {
			return nil, errors.New("should not load")
		},
	}
	disabled := NewModel(codextui.NewState(nil), options)
	if disabled.petLoadPending != "" || disabled.takePendingPetLoadCmd() != nil {
		t.Fatal("disabled startup scheduled saved pet load")
	}
	if disabled.tuiPet != "dewey" {
		t.Fatalf("disabled startup lost saved selection: %q", disabled.tuiPet)
	}

	enabledOptions := options
	enabledOptions.FeatureSettings = map[string]bool{"pets": true}
	enabledOptions.PetFetch = func(string, int64) ([]byte, error) {
		return petTestSpritesheet(t), nil
	}
	retired := NewModel(codextui.NewState(nil), enabledOptions)
	retiredCmd := retired.takePendingPetLoadCmd()
	if retiredCmd == nil {
		t.Fatal("retired widget did not schedule saved pet load")
	}
	retiredMsg, ok := retiredCmd().(petLoadMsg)
	if !ok {
		t.Fatal("retired widget did not produce a pet load message")
	}
	replacement := NewModel(codextui.NewState(nil), enabledOptions)
	replacementCmd := replacement.takePendingPetLoadCmd()
	if replacementCmd == nil {
		t.Fatal("replacement widget did not schedule saved pet load")
	}
	if retiredMsg.generation == replacement.petLoadGeneration {
		t.Fatal("pet request generation was reused across widget replacement")
	}
	if cmd := replacement.applyPetLoad(retiredMsg); cmd != nil || replacement.petRuntime.installed() {
		t.Fatal("replacement widget accepted retired widget load")
	}
}
