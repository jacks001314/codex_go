package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/model"
	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// cloudStagedStatusModel builds a server-owned Cloud conversation with the
// catalog labels the hosted catalog reports (Rust #65816).
func cloudStagedStatusModel(t *testing.T, options []codextui.ModelPickerOption, extra Options) *Model {
	t.Helper()
	state := codextui.NewState(&codextui.Options{Model: "gpt-5.5", ReasoningEffort: "low"})
	state.SetThreadID("thread-cloud")
	extra.Width = 100
	extra.Height = 30
	extra.ServerOwnedSettings = true
	extra.StatusLineItems = []string{"model-with-reasoning"}
	extra.ModelPickerOptions = options
	return NewModel(state, extra)
}

func cloudStagedCatalog() []codextui.ModelPickerOption {
	return []codextui.ModelPickerOption{
		{
			ID:                     "gpt-5.6-terra",
			Label:                  "Cloud Terra",
			ShowInPicker:           true,
			DefaultReasoningEffort: "high",
			SupportedReasoningEfforts: []codextui.ReasoningEffortOption{
				{Effort: "low", Label: "Low"},
				{Effort: "medium", Label: "Medium"},
				{Effort: "high", Label: "High", IsDefault: true},
			},
		},
	}
}

func selectCloudTerraHigh(t *testing.T, model *Model) {
	t.Helper()
	model.openModelPicker()
	model.Update(key(keymsg.KeyEnter))
	model.Update(key(keymsg.KeyDown))
	model.Update(key(keymsg.KeyDown))
	model.Update(key(keymsg.KeyEnter))
}

// Rust #65816 cloud_model_selection_is_displayed_before_native_admission:
// the status line, terminal title, and statusline JSON show the staged model
// while /status keeps the accepted model, and the next user turn carries the
// staged selection.
func TestStagedCloudModelSelectionDisplayedBeforeAdmissionLikeRust(t *testing.T) {
	var submitted []SubmitRequest
	var decisions []ModalResponse
	model := cloudStagedStatusModel(t, cloudStagedCatalog(), Options{
		TerminalTitleItems: []string{"model-with-reasoning"},
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return func() bubbletea.Msg { return nil }
		},
		OnModalResponse: func(response ModalResponse) bubbletea.Cmd {
			decisions = append(decisions, response)
			return nil
		},
	})
	original := model.renderStatusHeader()
	if !strings.Contains(original, "gpt-5.5 low") {
		t.Fatalf("original status line = %q, want the serving model", original)
	}

	selectCloudTerraHigh(t, model)
	if len(decisions) != 1 || decisions[0].Picker == nil || !decisions[0].Picker.CloudStaged {
		t.Fatalf("picker decisions = %#v, want one staged Cloud decision", decisions)
	}
	if model.State.Model != "gpt-5.5" || model.State.EffectiveReasoningEffort() != "low" {
		t.Fatalf("accepted model/effort = %q/%q, want the serving settings until admission", model.State.Model, model.State.EffectiveReasoningEffort())
	}
	if staged, ok := model.currentCloudStagedModel(); !ok || staged.Model != "gpt-5.6-terra" || staged.Effort != "high" {
		t.Fatalf("staged selection = %#v/%v", staged, ok)
	}
	statusLine := model.renderStatusHeader()
	if !strings.Contains(statusLine, "Cloud Terra high") {
		t.Fatalf("staged status line = %q, want the catalog label and effort", statusLine)
	}
	if strings.Contains(statusLine, "gpt-5.6-terra") {
		t.Fatalf("staged status line = %q, want the display label instead of the id", statusLine)
	}
	if title := model.statusControls.LastTerminalTitle; !strings.Contains(title, "Cloud Terra high") {
		t.Fatalf("terminal title = %q, want the staged selection", title)
	}
	state := model.statuslineState()
	thread := state["thread"].(map[string]any)
	modelState := thread["model"].(map[string]any)
	if modelState["id"] != "gpt-5.6-terra" || modelState["display_name"] != "Cloud Terra" || modelState["reasoning_level"] != "high" {
		t.Fatalf("statusline model = %#v", modelState)
	}

	// /status stays tied to the accepted serving model until the turn is
	// admitted (Rust #65816 status_controls.rs accepted_model).
	typeText(t, model, "/status")
	model.Update(key(keymsg.KeyEnter))
	if len(model.State.Messages) == 0 {
		t.Fatal("/status produced no history cell")
	}
	card := model.State.Messages[len(model.State.Messages)-1].Text
	if !strings.Contains(card, "gpt-5.5 (reasoning low") {
		t.Fatalf("status card = %q, want the accepted serving model", card)
	}
	if strings.Contains(card, "Cloud Terra") {
		t.Fatalf("status card = %q, want no staged model before admission", card)
	}

	// A model-less /model argument resolves against the staged model.
	model.applyModelCommandArgs("--reasoning medium")
	if want := "Model changed to gpt-5.6-terra medium for this session only"; model.notice != want {
		t.Fatalf("reasoning-only confirmation = %q, want %q", model.notice, want)
	}
	if staged, _ := model.currentCloudStagedModel(); staged.Effort != "medium" {
		t.Fatalf("restaged effort = %q, want medium", staged.Effort)
	}
	if line := model.renderStatusHeader(); !strings.Contains(line, "Cloud Terra medium") {
		t.Fatalf("restaged status line = %q", line)
	}

	// The next ordinary user turn carries the staged selection.
	model.submitRequest(SubmitRequest{Prompt: "continue", Source: SubmitSourcePrompt}, false)
	if len(submitted) != 1 {
		t.Fatalf("submissions = %#v", submitted)
	}
	if submitted[0].Model != "gpt-5.6-terra" || submitted[0].ReasoningEffort != "medium" {
		t.Fatalf("submitted model/effort = %q/%q, want the staged selection", submitted[0].Model, submitted[0].ReasoningEffort)
	}

	// Admission applies the selection and clears the pending map; the status
	// line keeps rendering the same label.
	model.Update(ThreadEventMsg{Event: protocol.ThreadEvent{
		Type:     "turn.started",
		ThreadID: "thread-cloud",
		TurnID:   "turn-cloud",
	}})
	if model.State.Model != "gpt-5.6-terra" || model.State.EffectiveReasoningEffort() != "medium" {
		t.Fatalf("admitted model/effort = %q/%q", model.State.Model, model.State.EffectiveReasoningEffort())
	}
	if _, ok := model.currentCloudStagedModel(); ok {
		t.Fatal("admission left the staged selection behind")
	}
	if line := model.renderStatusHeader(); !strings.Contains(line, "Cloud Terra medium") {
		t.Fatalf("admitted status line = %q", line)
	}
}

// A staged selection belongs to its thread: leaving the Cloud conversation and
// returning keeps the pending choice without leaking it into another thread.
func TestStagedCloudModelSelectionIsThreadScopedLikeRust(t *testing.T) {
	model := cloudStagedStatusModel(t, cloudStagedCatalog(), Options{})
	selectCloudTerraHigh(t, model)

	model.switchThreadID("thread-other")
	model.State.Model = "gpt-other"
	model.State.ReasoningEffort = "medium"
	if line := model.renderStatusHeader(); !strings.Contains(line, "gpt-other medium") {
		t.Fatalf("other thread status line = %q, want its accepted model", line)
	}
	if strings.Contains(model.renderStatusHeader(), "Cloud Terra") {
		t.Fatal("staged selection leaked into another thread")
	}

	model.switchThreadID("thread-cloud")
	model.State.Model = "gpt-5.5"
	model.State.ReasoningEffort = "low"
	if line := model.renderStatusHeader(); !strings.Contains(line, "Cloud Terra high") {
		t.Fatalf("returned thread status line = %q, want the retained staged selection", line)
	}
}

// A replayed or automatic turn.started does not confirm the staged model: only
// the receipt for a user submission that entered pending-start may accept it.
func TestStagedCloudModelWaitsForSubmittedTurnAdmissionLikeRust(t *testing.T) {
	model := cloudStagedStatusModel(t, cloudStagedCatalog(), Options{})
	selectCloudTerraHigh(t, model)
	model.Update(ThreadEventMsg{Event: protocol.ThreadEvent{
		Type:     "turn.started",
		ThreadID: "thread-cloud",
		TurnID:   "turn-replayed",
	}})
	if staged, ok := model.currentCloudStagedModel(); !ok || staged.Model != "gpt-5.6-terra" {
		t.Fatalf("unconfirmed turn consumed staged selection: %#v/%v", staged, ok)
	}
	if model.State.Model != "gpt-5.5" {
		t.Fatalf("unconfirmed turn changed accepted model to %q", model.State.Model)
	}
}

// Rust #65816 omits service-tier metadata while the staged model differs from
// the accepted model, then advertises it after admission.
func TestStagedCloudModelServiceTierMetadataLikeRust(t *testing.T) {
	catalog := []codextui.ModelPickerOption{
		{
			ID:                     "standard-model",
			Label:                  "Standard model",
			ServiceTierDefinitions: nil,
		},
		{
			ID:                     "fast-model",
			Label:                  "Fast model",
			ShowInPicker:           true,
			DefaultReasoningEffort: "high",
			ServiceTiers:           []string{"priority", "ultrafast"},
			DefaultServiceTier:     "ultrafast",
			ServiceTierDefinitions: []model.ModelServiceTier{
				{ID: "priority", Name: "Fast"},
				{ID: "ultrafast", Name: "Ultrafast"},
			},
		},
	}
	model := cloudStagedStatusModel(t, catalog, Options{})
	model.State.Model = "standard-model"
	model.State.ReasoningEffort = "default"
	model.threadSettingsConfirmed = true
	model.refreshServiceTierCommands()

	model.applyModelCommandArgs("fast-model --reasoning high --speed ultrafast")
	if model.State.Model != "standard-model" {
		t.Fatalf("accepted model = %q, want standard-model until admission", model.State.Model)
	}
	state := model.statuslineState()
	modelState := state["thread"].(map[string]any)["model"].(map[string]any)
	if modelState["id"] != "fast-model" || modelState["display_name"] != "Fast model" || modelState["reasoning_level"] != "high" {
		t.Fatalf("staged statusline model = %#v", modelState)
	}
	if _, ok := modelState["service_tier"]; ok {
		t.Fatalf("staged statusline model leaked service_tier: %#v", modelState)
	}
	if _, ok := modelState["service_tier_display_name"]; ok {
		t.Fatalf("staged statusline model leaked service_tier_display_name: %#v", modelState)
	}

	model.noteCloudStagedModelSubmitted("thread-cloud")
	model.acceptStagedCloudModelSelection("thread-cloud")
	state = model.statuslineState()
	modelState = state["thread"].(map[string]any)["model"].(map[string]any)
	if modelState["id"] != "fast-model" || modelState["service_tier"] != "ultrafast" || modelState["service_tier_display_name"] != "Ultrafast" {
		t.Fatalf("admitted statusline model = %#v, want the accepted tier", modelState)
	}

	// Staging the tierless model while the accepted model still advertises
	// Ultrafast must not append the accepted tier to the staged label.
	model.stageCloudModelSelection("standard-model", "high")
	line := model.renderStatusHeader()
	if !strings.Contains(line, "Standard model high") || strings.Contains(line, "Standard model high ultrafast") {
		t.Fatalf("staged status line = %q, want the tierless staged model", line)
	}
	state = model.statuslineState()
	modelState = state["thread"].(map[string]any)["model"].(map[string]any)
	if _, ok := modelState["service_tier"]; ok {
		t.Fatalf("tierless staged model kept service_tier: %#v", modelState)
	}
}
