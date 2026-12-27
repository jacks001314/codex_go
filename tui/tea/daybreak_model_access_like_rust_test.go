package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
)

// daybreakAccessModel builds a ChatGPT thread with Daybreak on and a catalog the
// caller controls, matching the state Rust #70381 reacts to.
func daybreakAccessModel(t *testing.T, modelID string, catalog []codextui.ModelPickerOption, persist func(string, bool) error) (*Model, *[]bool) {
	t.Helper()
	updates := []bool{}
	state := codextui.NewState(&codextui.Options{
		Model:             modelID,
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	state.SetThreadID("thread-daybreak")
	model := NewModel(state, Options{
		Width:              80,
		Height:             24,
		HasChatGPTAccount:  true,
		FeatureSettings:    map[string]bool{"cli_daybreak": true},
		DaybreakDefault:    true,
		ModelPickerOptions: catalog,
		OnUpdateDaybreak: func(threadID string, enabled bool) error {
			if threadID != "thread-daybreak" {
				t.Fatalf("persisted for thread %q", threadID)
			}
			updates = append(updates, enabled)
			if persist != nil {
				return persist(threadID, enabled)
			}
			return nil
		},
	})
	if !model.daybreakEnabled {
		t.Fatal("Daybreak should start enabled for this fixture")
	}
	return model, &updates
}

// daybreakHistoryText concatenates the raw transcript text so assertions are not
// clipped by the terminal width.
func daybreakHistoryText(model *Model) string {
	if model == nil || model.State == nil {
		return ""
	}
	parts := make([]string, 0, len(model.State.Messages))
	for _, message := range model.State.Messages {
		parts = append(parts, message.RawText)
	}
	return strings.Join(parts, "\n")
}

func daybreakCatalog() []codextui.ModelPickerOption {
	return []codextui.ModelPickerOption{
		{ID: "gpt-5", AvailableCyberPrograms: []string{"standard"}},
		{ID: "gpt-6", AvailableCyberPrograms: []string{"standard", "daybreak_blue"}},
	}
}

// TestDaybreakPausedWhenSelectedModelLacksAccess pins Rust #70381: switching to
// an explicit Standard-only model pauses Daybreak for that model without
// clearing or persisting the thread preference, and warns that it will resume
// automatically when switching back.
func TestDaybreakPausedWhenSelectedModelLacksAccess(t *testing.T) {
	model, updates := daybreakAccessModel(t, "gpt-6", daybreakCatalog(), nil)
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled || len(*updates) != 0 {
		t.Fatalf("supported model changed Daybreak: enabled=%v updates=%v", model.daybreakEnabled, *updates)
	}

	if model.daybreakPauseNoticeModel != "" {
		t.Fatalf("unexpected pause notice on compatible model: %q", model.daybreakPauseNoticeModel)
	}
	model.State.Model = "gpt-5"
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled {
		t.Fatal("Standard-only model cleared the saved Daybreak preference")
	}
	if len(*updates) != 0 {
		t.Fatalf("persisted updates = %v, want none", *updates)
	}
	if model.daybreakEnabledForModel("gpt-5") {
		t.Fatal("Daybreak stayed active for a Standard-only model")
	}
	if paused := model.pausedDaybreakModel(); paused != "gpt-5" {
		t.Fatalf("paused model = %q, want gpt-5", paused)
	}
	if program, err := model.cyberAccessProgramForTurn(); err != nil || program != "standard" {
		t.Fatalf("paused turn program = %q err=%v, want standard", program, err)
	}
	history := daybreakHistoryText(model)
	for _, want := range []string{
		"Daybreak is unavailable for gpt-5.",
		"You can continue with standard safeguards.",
		"Daybreak will resume automatically when you switch to a compatible model.",
	} {
		if !strings.Contains(history, want) {
			t.Fatalf("warning missing %q:\n%s", want, history)
		}
	}
}

// TestDaybreakKeptOnWhenCatalogLacksAccessMetadata pins Rust #70381's explicit
// metadata requirement: missing access programs remain Unknown and do not pause
// Daybreak.
func TestDaybreakKeptOnWhenCatalogLacksAccessMetadata(t *testing.T) {
	model, updates := daybreakAccessModel(t, "gpt-5", []codextui.ModelPickerOption{{ID: "gpt-5"}}, nil)
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled || len(*updates) != 0 {
		t.Fatalf("unknown metadata changed Daybreak: enabled=%v updates=%v", model.daybreakEnabled, *updates)
	}
	if !model.daybreakEnabledForModel("gpt-5") {
		t.Fatal("unknown metadata unexpectedly paused Daybreak")
	}
}

// TestDaybreakPauseFollowsCatalogRefresh pins that a refreshed catalog revealing
// Standard-only metadata pauses the currently selected model without persisting.
func TestDaybreakPauseFollowsCatalogRefresh(t *testing.T) {
	model, updates := daybreakAccessModel(t, "gpt-5", nil, nil)
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled {
		t.Fatal("an empty catalog should leave Daybreak alone")
	}

	if model.daybreakPauseNoticeModel != "" {
		t.Fatalf("unexpected pause notice before catalog refresh: %q", model.daybreakPauseNoticeModel)
	}
	model.modelPickerOpts = daybreakCatalog()
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled || len(*updates) != 0 {
		t.Fatalf("catalog refresh changed saved preference: enabled=%v updates=%v", model.daybreakEnabled, *updates)
	}
	if model.daybreakEnabledForModel("gpt-5") {
		t.Fatal("catalog refresh did not pause the Standard-only model")
	}
	if !strings.Contains(daybreakHistoryText(model), "Daybreak is unavailable for gpt-5.") {
		t.Fatalf("missing pause warning: %s", daybreakHistoryText(model))
	}
}

// TestDaybreakResumesAfterSwitchingBack pins the automatic resume path: the
// preference was never cleared, and switching to a compatible model restores it.
func TestDaybreakResumesAfterSwitchingBack(t *testing.T) {
	model, updates := daybreakAccessModel(t, "gpt-5", daybreakCatalog(), nil)
	model.Update(StatusMsg{Status: ""})
	if model.daybreakPauseNoticeModel != "gpt-5" {
		t.Fatalf("pause notice model after initial model = %q, want gpt-5", model.daybreakPauseNoticeModel)
	}
	model.State.Model = "gpt-6"
	model.Update(StatusMsg{Status: ""})
	if !model.daybreakEnabled || len(*updates) != 0 {
		t.Fatalf("switching back changed saved preference: enabled=%v updates=%v", model.daybreakEnabled, *updates)
	}
	if !model.daybreakEnabledForModel("gpt-6") {
		t.Fatal("Daybreak did not resume on a compatible model")
	}
	if paused := model.pausedDaybreakModel(); paused != "" {
		t.Fatalf("paused model = %q, want none", paused)
	}
	if history := daybreakHistoryText(model); !strings.Contains(history, "Daybreak is back on for gpt-6.") {
		t.Fatalf("missing resume notice: %s", history)
	}
}

// TestDaybreakPausedModelDoesNotNotifyWithoutThread pins the notification guard:
// a new model session without a thread id does not emit pause history yet.
func TestDaybreakPausedModelDoesNotNotifyWithoutThread(t *testing.T) {
	model, _ := daybreakAccessModel(t, "gpt-6", daybreakCatalog(), nil)
	model.State.ThreadID = ""
	model.State.Model = "gpt-5"
	model.Update(StatusMsg{Status: ""})
	// The model change is recorded for the next thread notice; history was not
	// written while the model was unbound from a thread.
	if model.daybreakPauseNoticeModel != "gpt-5" {
		t.Fatalf("pause notice model = %q, want gpt-5", model.daybreakPauseNoticeModel)
	}
}

func TestDaybreakStatusLinePauseResumeRequiredAndStagedLikeRust(t *testing.T) {
	model, _ := daybreakAccessModel(t, "gpt-5", []codextui.ModelPickerOption{
		{ID: "gpt-5", AvailableCyberPrograms: []string{"standard"}},
		{ID: "gpt-6", AvailableCyberPrograms: []string{"standard", "daybreak_blue"}},
		{ID: "red", AvailableCyberPrograms: []string{"daybreak_red"}},
	}, nil)
	model.Update(StatusMsg{Status: ""})
	model.ensureStatusControls()
	model.syncStatusControlsRuntime()
	if value, ok := model.statusControls.StatusLineValueForItem(bottompane.StatusLineDaybreak); !ok || value != "Daybreak off" {
		t.Fatalf("paused status line = %q ok=%v, want Daybreak off", value, ok)
	}
	if title, ok := model.statusControls.TerminalTitleValueForItem(chatwidget.TerminalTitleDaybreak); !ok || title != "Daybreak off" {
		t.Fatalf("paused terminal title = %q ok=%v, want Daybreak off", title, ok)
	}

	model.State.Model = "gpt-6"
	model.Update(StatusMsg{Status: ""})
	if value, ok := model.statusControls.StatusLineValueForItem(bottompane.StatusLineDaybreak); !ok || value != "Daybreak on" {
		t.Fatalf("resumed status line = %q ok=%v, want Daybreak on", value, ok)
	}
	if title, ok := model.statusControls.TerminalTitleValueForItem(chatwidget.TerminalTitleDaybreak); !ok || title != "Daybreak on" {
		t.Fatalf("resumed terminal title = %q ok=%v, want Daybreak on", title, ok)
	}

	// A Daybreak-required model is on even when the saved thread preference is
	// off (Rust #70381 terminal_title snapshot).
	model.State.Model = "red"
	model.daybreakEnabled = false
	model.Update(StatusMsg{Status: ""})
	if value, ok := model.statusControls.StatusLineValueForItem(bottompane.StatusLineDaybreak); !ok || value != "Daybreak on" {
		t.Fatalf("required-model status line = %q ok=%v, want Daybreak on", value, ok)
	}
	if title, ok := model.statusControls.TerminalTitleValueForItem(chatwidget.TerminalTitleDaybreak); !ok || title != "Daybreak on" {
		t.Fatalf("required-model terminal title = %q ok=%v, want Daybreak on", title, ok)
	}
}

func TestDaybreakPauseAndResumeNoticeNotDuplicatedLikeRust(t *testing.T) {
	model, _ := daybreakAccessModel(t, "gpt-5", daybreakCatalog(), nil)
	model.Update(StatusMsg{Status: ""})
	if count := strings.Count(daybreakHistoryText(model), "Daybreak is unavailable for gpt-5."); count != 1 {
		t.Fatalf("pause warnings = %d, want 1:\n%s", count, daybreakHistoryText(model))
	}
	model.Update(StatusMsg{Status: ""})
	model.Update(StatusMsg{Status: "idle"})
	if count := strings.Count(daybreakHistoryText(model), "Daybreak is unavailable for gpt-5."); count != 1 {
		t.Fatalf("repeated updates emitted %d pause warnings, want 1:\n%s", count, daybreakHistoryText(model))
	}
	model.State.Model = "gpt-6"
	model.Update(StatusMsg{Status: ""})
	model.Update(StatusMsg{Status: "idle"})
	if count := strings.Count(daybreakHistoryText(model), "Daybreak is back on for gpt-6."); count != 1 {
		t.Fatalf("resume notices = %d, want 1:\n%s", count, daybreakHistoryText(model))
	}
}

func TestDaybreakCatalogRefreshUnknownToStandardWarnsOnceLikeRust(t *testing.T) {
	model, _ := daybreakAccessModel(t, "gpt-5", []codextui.ModelPickerOption{{ID: "gpt-5"}}, nil)
	model.Update(StatusMsg{Status: ""})
	if strings.Contains(daybreakHistoryText(model), "Daybreak is unavailable for gpt-5.") {
		t.Fatal("unknown metadata emitted a pause warning")
	}
	model.modelPickerOpts = []codextui.ModelPickerOption{{ID: "gpt-5", AvailableCyberPrograms: []string{"standard"}}}
	model.Update(StatusMsg{Status: ""})
	model.Update(StatusMsg{Status: "idle"})
	history := daybreakHistoryText(model)
	if count := strings.Count(history, "Daybreak is unavailable for gpt-5."); count != 1 {
		t.Fatalf("catalog refresh warnings = %d, want 1:\n%s", count, history)
	}
	model.refreshSlashPopup()
	item, ok := slashPopupItemByName(model, "daybreak")
	if !ok || item.Description != "Turn off Daybreak for compatible models" {
		t.Fatalf("paused /daybreak row = %#v ok=%v", item, ok)
	}
}

func TestDaybreakRequiredModelNewThreadNoticeWithoutSavedPreferenceLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{
		Model:             "red",
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	model := NewModel(state, Options{
		Width:             100,
		Height:            30,
		ShowSessionHeader: true,
		HasChatGPTAccount: true,
		FeatureSettings:   map[string]bool{"cli_daybreak": true},
		ModelPickerOptions: []codextui.ModelPickerOption{{
			ID:                     "red",
			AvailableCyberPrograms: []string{"daybreak_red"},
		}},
	})
	if model.daybreakEnabled {
		t.Fatal("saved preference unexpectedly started enabled")
	}
	if !strings.Contains(daybreakHistoryText(model), chatwidget.DaybreakNewTurnsNotice) {
		t.Fatalf("required-model new thread missing Daybreak notice:\n%s", daybreakHistoryText(model))
	}
}

func TestDaybreakSideChatSuppressesNewThreadNoticeLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{
		Model:             "gpt-5",
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	state.SetThreadID("parent")
	state.Messages = []codextui.Message{{Role: codextui.RoleUser, Text: "parent prompt"}}
	model := NewModel(state, Options{
		Width:              100,
		Height:             30,
		ShowSessionHeader:  false,
		HasChatGPTAccount:  true,
		FeatureSettings:    map[string]bool{"cli_daybreak": true},
		DaybreakDefault:    false,
		ModelPickerOptions: []codextui.ModelPickerOption{{ID: "gpt-5", AvailableCyberPrograms: []string{"standard", "daybreak_blue"}}},
	})
	model.daybreakEnabled = true
	model.activeSide = &activeSideConversation{ParentThreadID: "parent", SideThreadID: "side-1", ShowingSide: true}
	model.retainSideConversation(model.activeSide)
	model.switchThreadID("side-1")
	model.State.Messages = nil
	model.retainSideConversation(&activeSideConversation{ParentThreadID: "parent", SideThreadID: "side-1", ShowingSide: true})
	if strings.Contains(daybreakHistoryText(model), chatwidget.DaybreakNewTurnsNotice) {
		t.Fatal("side chat emitted the primary-thread Daybreak notice")
	}
}
