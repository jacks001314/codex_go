package tea

import (
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

func cyberProgramTestModel(t *testing.T, daybreak bool, programs []string) *Model {
	t.Helper()
	state := codextui.NewState(&codextui.Options{
		Model:             "gpt-5",
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	model := NewModel(state, Options{
		Width:             80,
		Height:            24,
		HasChatGPTAccount: true,
		FeatureSettings:   map[string]bool{"cli_daybreak": true},
		ModelPickerOptions: []codextui.ModelPickerOption{{
			ID:                     "gpt-5",
			AvailableCyberPrograms: programs,
		}},
	})
	model.daybreakEnabled = daybreak
	return model
}

// Rust #49859: eligible ChatGPT turns select standard with Daybreak off and
// daybreak_blue with it on, validating model support.
func TestCyberAccessProgramForTurnLikeRust(t *testing.T) {
	programs := []string{"standard", "daybreak_blue"}
	off := cyberProgramTestModel(t, false, programs)
	if got, err := off.cyberAccessProgramForTurn(); err != nil || got != "standard" {
		t.Fatalf("daybreak off program = %q err=%v", got, err)
	}
	on := cyberProgramTestModel(t, true, programs)
	if got, err := on.cyberAccessProgramForTurn(); err != nil || got != "daybreak_blue" {
		t.Fatalf("daybreak on program = %q err=%v", got, err)
	}
	paused := cyberProgramTestModel(t, true, []string{"standard"})
	if got, err := paused.cyberAccessProgramForTurn(); err != nil || got != "standard" {
		t.Fatalf("paused Standard-only program = %q err=%v, want standard", got, err)
	}
	red := cyberProgramTestModel(t, true, []string{"standard", "daybreak_red"})
	if got, err := red.cyberAccessProgramForTurn(); err != nil || got != "daybreak_red" {
		t.Fatalf("daybreak_red program = %q err=%v", got, err)
	}
}

// Rust #53717: missing or empty discovery metadata preserves the server's
// automatic treatment instead of failing the turn, for both a listed model
// without programs and an explicit model ID absent from the catalog.
func TestCyberAccessProgramMissingMetadataPreservesServerTreatmentLikeRust(t *testing.T) {
	empty := cyberProgramTestModel(t, true, []string{})
	if got, err := empty.cyberAccessProgramForTurn(); err != nil || got != "" {
		t.Fatalf("empty metadata program = %q err=%v", got, err)
	}
	unlisted := cyberProgramTestModel(t, true, nil)
	unlisted.State.Model = "unlisted-model"
	if got, err := unlisted.cyberAccessProgramForTurn(); err != nil || got != "" {
		t.Fatalf("unlisted model program = %q err=%v", got, err)
	}
}

// Rust ModelAccessPrograms::daybreak also accepts daybreak_red, so the toggle
// validates against either supported program.
func TestDaybreakCommandAcceptsRedProgramLikeRust(t *testing.T) {
	model := cyberProgramTestModel(t, false, []string{"standard", "daybreak_red"})
	model.State.SetThreadID("thread-red")
	model.applyDaybreakCommand()
	if !model.daybreakEnabled {
		t.Fatal("daybreak_red catalog did not enable Daybreak")
	}
}

func TestCyberAccessProgramAPIKeyGateLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{
		Model:          "gpt-5",
		Provider:       "openai",
		AccountDisplay: "API key configured (run codex login to use ChatGPT)",
	})
	model := NewModel(state, Options{
		Width:  80,
		Height: 24,
		FeatureSettings: map[string]bool{
			"cli_daybreak":                  true,
			"api_key_cyber_access_programs": false,
		},
		ModelPickerOptions: []codextui.ModelPickerOption{{
			ID:                     "gpt-5",
			AvailableCyberPrograms: []string{"standard", "daybreak_blue"},
		}},
	})
	if got, err := model.cyberAccessProgramForTurn(); err != nil || got != "" {
		t.Fatalf("disabled API-key program = %q err=%v", got, err)
	}
	model.featureSettings["api_key_cyber_access_programs"] = true
	if got, err := model.cyberAccessProgramForTurn(); err != nil || got != "standard" {
		t.Fatalf("enabled API-key program = %q err=%v", got, err)
	}
}

func TestTurnSubmissionCarriesCyberAccessProgramLikeRust(t *testing.T) {
	var submitted []SubmitRequest
	state := codextui.NewState(&codextui.Options{
		Model:             "gpt-5",
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	model := NewModel(state, Options{
		Width:             80,
		Height:            24,
		HasChatGPTAccount: true,
		FeatureSettings:   map[string]bool{"cli_daybreak": true},
		ModelPickerOptions: []codextui.ModelPickerOption{{
			ID:                     "gpt-5",
			AvailableCyberPrograms: []string{"standard", "daybreak_blue"},
		}},
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.daybreakEnabled = true
	model.submitRequest(SubmitRequest{Prompt: "hello"}, false)
	if len(submitted) != 1 || submitted[0].CyberAccessProgram != "daybreak_blue" {
		t.Fatalf("submitted requests = %#v", submitted)
	}

	paused := cyberProgramTestModel(t, true, []string{"standard"})
	paused.onSubmitRequest = func(request SubmitRequest) bubbletea.Cmd {
		submitted = append(submitted, request)
		return nil
	}
	if cmd := paused.submitRequest(SubmitRequest{Prompt: "hello"}, false); cmd != nil {
		t.Fatal("paused Daybreak submission unexpectedly returned a command")
	}
	if len(submitted) != 2 || submitted[1].CyberAccessProgram != "standard" || !submitted[1].DaybreakPaused {
		t.Fatalf("paused submitted requests = %#v", submitted)
	}
}

func TestCyberAccessProgramIneligibleAccountLikeRust(t *testing.T) {
	disabled := cyberProgramTestModel(t, false, []string{"standard", "daybreak_blue"})
	disabled.featureSettings["api_key_cyber_access_programs"] = false
	disabled.State.AccountDisplay = "API key configured (run codex login to use ChatGPT)"
	disabled.State.HasChatGPTAccount = false
	disabled.hasChatGPTAccount = false
	if got, err := disabled.cyberAccessProgramForTurn(); err != nil || got != "" {
		t.Fatalf("ineligible Daybreak-off program = %q err=%v, want none", got, err)
	}

	enabled := cyberProgramTestModel(t, true, []string{"standard", "daybreak_blue"})
	enabled.featureSettings["api_key_cyber_access_programs"] = false
	enabled.State.AccountDisplay = "API key configured (run codex login to use ChatGPT)"
	enabled.State.HasChatGPTAccount = false
	enabled.hasChatGPTAccount = false
	_, err := enabled.cyberAccessProgramForTurn()
	if err == nil || err.Error() != "Daybreak requires the OpenAI provider with either ChatGPT sign-in or an API key with Daybreak support enabled. Turn it off to continue." {
		t.Fatalf("ineligible Daybreak-on err = %v", err)
	}
}

func TestCyberAccessProgramSideChatLikeRust(t *testing.T) {
	optional := cyberProgramTestModel(t, true, []string{"standard", "daybreak_blue"})
	optional.State.SetThreadID("parent")
	optional.retainSideConversation(&activeSideConversation{ParentThreadID: "parent", SideThreadID: "side-1"})
	optional.switchThreadID("side-1")
	if got, err := optional.cyberAccessProgramForTurn(); err != nil || got != "standard" {
		t.Fatalf("side optional program = %q err=%v, want standard", got, err)
	}

	required := cyberProgramTestModel(t, true, []string{"daybreak_red"})
	required.State.SetThreadID("parent")
	required.retainSideConversation(&activeSideConversation{ParentThreadID: "parent", SideThreadID: "side-red"})
	required.switchThreadID("side-red")
	required.featureSettings["api_key_cyber_access_programs"] = false
	required.State.AccountDisplay = "API key configured (run codex login to use ChatGPT)"
	required.State.HasChatGPTAccount = false
	required.hasChatGPTAccount = false
	_, err := required.cyberAccessProgramForTurn()
	if err == nil || err.Error() != "gpt-5 requires Daybreak. Side chats need a model with Standard access." {
		t.Fatalf("side required program err = %v", err)
	}
}

func TestCyberAccessProgramUnconfirmedMetadataLikeRust(t *testing.T) {
	model := cyberProgramTestModel(t, true, []string{"unrecognized"})
	_, err := model.cyberAccessProgramForTurn()
	want := "Daybreak support for model gpt-5 could not be confirmed by the connected server. Use /daybreak to turn it off, or choose a compatible model and server."
	if err == nil || err.Error() != want {
		t.Fatalf("unknown program metadata err = %v, want %q", err, want)
	}
}

func TestStandardRetryProgramLikeRust(t *testing.T) {
	observed := cyberProgramTestModel(t, false, nil)
	if _, err := observed.standardRetryProgram("gpt-5"); err == nil || err.Error() != "Couldn’t verify Standard access for gpt-5." {
		t.Fatalf("missing metadata retry err = %v", err)
	}
	required := cyberProgramTestModel(t, false, []string{"daybreak_blue"})
	if _, err := required.standardRetryProgram("gpt-5"); err == nil || err.Error() != "gpt-5 requires Daybreak. Choose a model with Standard access." {
		t.Fatalf("required model retry err = %v", err)
	}
	standard := cyberProgramTestModel(t, false, []string{"standard", "daybreak_blue"})
	if got, err := standard.standardRetryProgram("gpt-5"); err != nil || got != "standard" {
		t.Fatalf("standard retry program = %q err=%v, want standard", got, err)
	}
}

func TestDaybreakSideChatDetectionExcludesWatchOnlyLikeRust(t *testing.T) {
	model := cyberProgramTestModel(t, true, []string{"standard", "daybreak_blue"})
	model.State.SetThreadID("parent")
	model.retainSideConversation(&activeSideConversation{ParentThreadID: "parent", SideThreadID: "side-1"})
	if !model.isDaybreakSideChatThread("side-1") {
		t.Fatal("retained side conversation was not detected")
	}
	model.retainSideConversation(&activeSideConversation{ParentThreadID: "parent", SideThreadID: "agent-1", WatchOnly: true})
	if model.isDaybreakSideChatThread("agent-1") {
		t.Fatal("watch-only subagent reader was treated as a side chat")
	}
	model.activeSide = &activeSideConversation{ParentThreadID: "parent", SideThreadID: "agent-2", WatchOnly: true, ShowingSide: true}
	if model.inSideConversation() {
		t.Fatal("watch-only reader must not activate the side-chat Daybreak guard")
	}
}

func TestTurnSubmissionPausedAndStagedCloudStandardOnlyLikeRust(t *testing.T) {
	state := codextui.NewState(&codextui.Options{
		Model:             "gpt-5",
		Provider:          "openai",
		AccountDisplay:    "user@example.com (Plus)",
		HasChatGPTAccount: true,
	})
	state.SetThreadID("thread-cloud")
	var submitted []SubmitRequest
	model := NewModel(state, Options{
		Width:               100,
		Height:              30,
		HasChatGPTAccount:   true,
		FeatureSettings:     map[string]bool{"cli_daybreak": true},
		ServerOwnedSettings: true,
		ModelPickerOptions: []codextui.ModelPickerOption{
			{ID: "gpt-5", AvailableCyberPrograms: []string{"standard", "daybreak_blue"}},
			{ID: "standard-only", AvailableCyberPrograms: []string{"standard"}},
		},
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.daybreakEnabled = true
	if !model.stageCloudModelSelection("standard-only", "high") {
		t.Fatal("failed to stage Standard-only Cloud model")
	}
	if got := model.pausedDaybreakModel(); got != "standard-only" {
		t.Fatalf("staged paused model = %q, want standard-only", got)
	}
	if runtime := model.statusControlsRuntime(); runtime.DaybreakEnabled {
		t.Fatal("staged Standard-only model kept status runtime Daybreak on")
	}
	if cmd := model.submitRequest(SubmitRequest{Prompt: "continue"}, false); cmd != nil {
		t.Fatal("staged paused submission unexpectedly returned a command")
	}
	if len(submitted) != 1 || submitted[0].Model != "standard-only" || submitted[0].CyberAccessProgram != "standard" || !submitted[0].DaybreakPaused {
		t.Fatalf("staged paused submission = %#v", submitted)
	}
}
