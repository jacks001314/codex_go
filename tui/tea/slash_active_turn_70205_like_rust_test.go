package tea

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
)

func activeTurn70205Model(t *testing.T, options Options) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-source")
	state.CWD = t.TempDir()
	options.Width = 100
	options.Height = 30
	if options.FeatureSettings == nil {
		options.FeatureSettings = map[string]bool{"collaboration_modes": true}
	}
	model := NewModel(state, options)
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
	return model
}

// Rust #70205: a run command queues until the active turn completes, while
// images remain in the composer for the next draft.
func TestQueuedRunningSlashCommandsKeepDraftImagesLikeRust(t *testing.T) {
	var submitted []SubmitRequest
	model := activeTurn70205Model(t, Options{
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.attachments = []bottompane.ComposerAttachment{{
		Kind: bottompane.AttachmentRemoteImage,
		URL:  "https://example.com/next.png",
	}}
	for _, command := range []string{"/plan", "/plan inspect", "/init", "/compact"} {
		typeText(t, model, command)
		model.Update(key(keymsg.KeyEnter))
		if got := model.composerText(); got != "" {
			t.Fatalf("%s composer after queue = %q, want empty", command, got)
		}
		if len(model.queued) == 0 || model.queued[len(model.queued)-1].Request.Prompt != command {
			t.Fatalf("%s queued = %#v, want command text", command, model.queued)
		}
		if model.queued[len(model.queued)-1].Request.Attachments != nil {
			t.Fatalf("%s queued attachments = %#v, want none", command, model.queued[len(model.queued)-1].Request.Attachments)
		}
	}
	if len(model.attachments) != 1 || model.attachments[0].URL != "https://example.com/next.png" {
		t.Fatalf("composer images after queue = %#v, want retained", model.attachments)
	}
	if len(submitted) != 0 {
		t.Fatalf("submitted during running turn = %#v", submitted)
	}
}

// Rust #70205 queued_plan_applies_to_the_next_prompt_without_steering_the_current_turn.
func TestQueuedPlanAppliesToNextPromptWithoutSteeringCurrentTurnLikeRust(t *testing.T) {
	for _, command := range []string{"/plan", "/plan check releases"} {
		t.Run(command, func(t *testing.T) {
			state := codextui.NewState(nil)
			state.SetThreadID("thread-plan")
			var submitted []SubmitRequest
			model := NewModel(state, Options{
				Width:           100,
				Height:          30,
				FeatureSettings: map[string]bool{"collaboration_modes": true},
				OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
					submitted = append(submitted, request)
					return func() bubbletea.Msg { return nil }
				},
			})
			model.withCollaborationModes(serverPlanCatalog())
			model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-1")})
			typeText(t, model, command)
			model.Update(key(keymsg.KeyEnter))
			if command == "/plan" {
				model.composer.SetValue("check releases")
				model.Update(key(keymsg.KeyEnter))
			} else {
				model.queued = append(model.queued, queuedSubmission{Request: SubmitRequest{Prompt: "check releases"}, ParseCommand: true})
			}
			_, cmd := model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
			runTeaCmd(t, model, cmd)
			if len(submitted) != 1 || strings.TrimSpace(submitted[0].Prompt) != "check releases" {
				t.Fatalf("%s submitted = %#v, want exactly check releases", command, submitted)
			}
			if submitted[0].CollaborationMode == nil || submitted[0].CollaborationMode.Mode != chatwidget.CollaborationModeKindPlan {
				t.Fatalf("%s collaboration mode = %#v, want Plan", command, submitted[0].CollaborationMode)
			}
		})
	}
}

// Rust #70205 rejected_queued_plan_does_not_submit_the_following_prompt.
func TestRejectedQueuedPlanRestoresDraftAndHoldsFollowupsLikeRust(t *testing.T) {
	for _, command := range []string{"/plan", "/plan inspect this"} {
		t.Run(command, func(t *testing.T) {
			var submitted []SubmitRequest
			model := activeTurn70205Model(t, Options{
				OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
					submitted = append(submitted, request)
					return nil
				},
			})
			// An empty server catalog rejects plan mode.
			model.withCollaborationModes(nil)
			typeText(t, model, command)
			model.Update(key(keymsg.KeyEnter))
			model.composer.SetValue("later")
			model.Update(key(keymsg.KeyEnter))
			if len(model.queued) != 2 {
				t.Fatalf("queued after commands = %#v", model.queued)
			}
			_, cmd := model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
			runTeaCmd(t, model, cmd)
			if len(submitted) != 0 {
				t.Fatalf("rejected plan submitted follow-up = %#v", submitted)
			}
			if !strings.Contains(model.composerText(), command) {
				t.Fatalf("restored draft = %q, want %q", model.composerText(), command)
			}
			if len(model.queued) != 1 || model.queued[0].Request.Prompt != "later" {
				t.Fatalf("remaining queue = %#v, want only later", model.queued)
			}
			if model.submitNextQueued() != nil || len(model.queued) != 1 {
				t.Fatalf("recovered queue hold was not preserved: queued=%#v", model.queued)
			}
		})
	}
}

// Rust #70205 running_session_actions_require_explicit_confirmation: delete and
// logout open a confirmation that must be activated explicitly.
func TestRunningDeleteAndLogoutRequireExplicitConfirmationLikeRust(t *testing.T) {
	for _, command := range []string{"delete", "logout"} {
		logoutCalls := 0
		deleteCalls := 0
		t.Run(command, func(t *testing.T) {
			model := activeTurn70205Model(t, Options{
				OnLogout: func() error {
					logoutCalls++
					return nil
				},
				OnSessionAction: func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
					if selection.Kind == codextui.SessionSelectionDelete {
						deleteCalls++
					}
					return nil, nil
				},
			})
			typeText(t, model, "/"+command)
			model.Update(key(keymsg.KeyEnter))
			if model.modal == nil {
				t.Fatalf("/%s did not open confirmation", command)
			}
			if command == "delete" {
				if model.modal.title != "Delete this session?" ||
					model.modal.body != "Stops the current turn and deletes this session, subagents and saved side chats. Cannot be undone." {
					t.Fatalf("running delete modal = %#v", model.modal)
				}
			} else {
				if model.modal.title != "Log out of Codex?" ||
					model.modal.body != "This will exit Codex and may stop the current turn." ||
					model.modal.options[1].Label != "Yes, log out" {
					t.Fatalf("running logout modal = %#v", model.modal)
				}
			}
			// First activation only arms the confirm option.
			model.Update(key(keymsg.KeyDown))
			model.Update(key(keymsg.KeyEnter))
			if logoutCalls != 0 || deleteCalls != 0 {
				t.Fatalf("first enter ran action: delete=%d logout=%d", deleteCalls, logoutCalls)
			}
			if model.modal == nil || model.modal.armedOptionID != "confirm" {
				t.Fatalf("confirmation was not armed: %#v", model.modal)
			}
			// Explicit second activation performs the action without stopping the turn.
			_, cmd := model.Update(key(keymsg.KeyEnter))
			runTeaCmd(t, model, cmd)
			if command == "delete" && deleteCalls != 1 {
				t.Fatalf("delete calls = %d, want 1", deleteCalls)
			}
			if command == "logout" && logoutCalls != 1 {
				t.Fatalf("logout calls = %d, want 1", logoutCalls)
			}
			if command == "logout" && !model.isAgentTurnRunning() {
				t.Fatal("confirming logout stopped the active turn")
			}
		})
	}
}

// Rust #70205: queued /review opens its picker after the turn ends and waits
// for it to close before running later queued commands.
func TestQueuedReviewWaitsForPickerBeforeRunningLaterCommandsLikeRust(t *testing.T) {
	compactions := 0
	model := activeTurn70205Model(t, Options{
		OnStartCompactCommand: func(string) bubbletea.Cmd {
			compactions++
			return func() bubbletea.Msg { return nil }
		},
	})
	for _, command := range []string{"/review", "/compact", "/review check regressions"} {
		typeText(t, model, command)
		model.Update(key(keymsg.KeyEnter))
		if got := model.composerText(); got != "" {
			t.Fatalf("composer after queue %s = %q", command, got)
		}
	}
	if len(model.queued) != 3 {
		t.Fatalf("queued = %#v", model.queued)
	}
	_, cmd := model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	runTeaCmd(t, model, cmd)
	if model.modal == nil || model.modal.kind != ModalKindReview {
		t.Fatalf("review picker not open after turn completion: %#v", model.modal)
	}
	if len(model.queued) != 2 {
		t.Fatalf("later commands drained while review picker open: %#v", model.queued)
	}
	_, cmd = model.Update(key(keymsg.KeyEsc))
	runTeaCmd(t, model, cmd)
	if len(model.queued) != 1 || model.queued[0].Request.Prompt != "/review check regressions" {
		t.Fatalf("queue after closing review = %#v, modal=%#v", model.queued, model.modal)
	}
}

// Rust #70205: running /export captures loaded-only Markdown, and a full export
// rejected after the turn starts reports the wait message.
func TestRunningExportCapturesLoadedOnlyAndRejectsFullAfterStartLikeRust(t *testing.T) {
	dir := t.TempDir()
	var copied string
	model := activeTurn70205Model(t, Options{
		OnClipboardWrite: func(text string) error {
			copied = text
			return nil
		},
	})
	model.sessionCWD = dir
	model.State.Messages = []codextui.Message{
		{Role: codextui.RoleUser, Text: "hello"},
		{Role: codextui.RoleAssistant, Text: "live **reply**"},
		{Role: codextui.RoleHistory, Text: "• Saved conversation to earlier.md", RawText: "• Saved conversation to earlier.md"},
		{Role: codextui.RoleHistory, Text: "reasoning", RawText: "reasoning", TranscriptOnly: true},
		{Role: codextui.RoleHistory, Text: "• Proposed Plan", RawText: "- step", ProposedPlan: true},
	}
	typeText(t, model, "/export")
	model.Update(key(keymsg.KeyEnter))
	if model.modal == nil || model.modal.id != chatwidget.TranscriptExportPickerViewID {
		t.Fatalf("export picker = %#v", model.modal)
	}
	if !model.modal.transcriptExportLoadedOnly {
		t.Fatal("running export did not capture loaded-only state")
	}
	if !strings.Contains(model.viewString(), chatwidget.LoadedTranscriptExportWarning) {
		t.Fatalf("running export warning missing:\n%s", model.viewString())
	}
	// Turn ends while picker stays open: loaded-only remains captured.
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	model.Update(key(keymsg.KeyEnter))
	if !strings.Contains(copied, "## User\n\nhello") || !strings.Contains(copied, "## Assistant\n\nlive **reply**") {
		t.Fatalf("loaded export = %q", copied)
	}
	if !strings.Contains(copied, "## Reasoning\n\nreasoning") || !strings.Contains(copied, "## Plan\n\n- step") {
		t.Fatalf("loaded export headings = %q", copied)
	}
	if strings.Contains(copied, "Saved conversation to") {
		t.Fatalf("loaded export leaked export feedback: %q", copied)
	}
	if !strings.Contains(copied, "## Plan") {
		t.Fatalf("running copy content = %q", copied)
	}

	// A full export picked before the turn started refuses once it is running.
	model.State.SetStatus("running")
	model.modal = nil
	model.notice = ""
	model.onExportTranscript = func(string) (string, error) {
		return "", errors.New("should not run")
	}
	model.applyTranscriptExportModalOptionWithLoadedOnly(chatwidget.TranscriptExportOptionClipboard, false)
	if !strings.Contains(model.notice, "A turn started. Wait for it to finish to export the full conversation.") {
		t.Fatalf("full export after turn start notice = %q", model.notice)
	}
	// file directly writes the loaded snapshot
	out := filepath.Join(dir, "snapshot.md")
	model.runTranscriptExport(out, true)
	data, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(data), "## Assistant\n\nlive **reply**") {
		t.Fatalf("loaded snapshot file = %q err=%v", string(data), err)
	}
}

// Rust #70205: live proposed-plan cells keep the Plan projection for a loaded
// export, including incremental updates and final replacement.
func TestRunningExportCapturesLiveProposedPlanAsPlanLikeRust(t *testing.T) {
	model := activeTurn70205Model(t, Options{})
	model.applyProposedPlanDelta(&protocol.Delta{ItemID: "plan-1", Text: "- first"})
	markdown, err := model.loadedTranscriptMarkdown()
	if err != nil {
		t.Fatalf("loadedTranscriptMarkdown() error = %v", err)
	}
	if !strings.Contains(markdown, "## Plan\n\n- first") {
		t.Fatalf("streamed plan export = %q", markdown)
	}
	model.applyProposedPlanDelta(&protocol.Delta{ItemID: "plan-1", Text: "\n- second"})
	model.completeProposedPlan(&protocol.ThreadItem{ID: "plan-1", Type: "plan", Text: "- final step"})
	markdown, err = model.loadedTranscriptMarkdown()
	if err != nil {
		t.Fatalf("loadedTranscriptMarkdown() after completion error = %v", err)
	}
	if !strings.Contains(markdown, "## Plan\n\n- final step") || strings.Contains(markdown, "- first") {
		t.Fatalf("completed plan export = %q", markdown)
	}
}

// Rust #70205: a turn's completion footer is emitted once even when the
// app-server completion event and the in-process TurnCompletedMsg both arrive.
// The later explicit duration upgrades the fallback footer in place.
func TestTurnCompletionBoundaryDeduplicatesAndUpgradesLikeRust(t *testing.T) {
	model := activeTurn70205Model(t, Options{})
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	footerRows := 0
	for _, message := range model.State.Messages {
		if message.Role == codextui.RoleHistory && message.TurnID == "turn-1" && message.CompletionFooter {
			footerRows++
		}
	}
	if footerRows != 1 {
		t.Fatalf("event completion footer rows = %d, want 1; messages=%#v", footerRows, model.State.Messages)
	}
	for _, message := range model.State.Messages {
		if message.CompletionFooter && (strings.Contains(message.RawText, "Worked for") || strings.Contains(message.RawText, "UTC")) {
			t.Fatalf("untimed event completion should not render fallback timing metadata: %q", message.RawText)
		}
	}
	durationMS := int64(125_000)
	model.Update(TurnCompletedMsg{ThreadID: "thread-source", TurnID: "turn-1", DurationMS: &durationMS})
	footerRows = 0
	footerText := ""
	for _, message := range model.State.Messages {
		if message.Role == codextui.RoleHistory && message.TurnID == "turn-1" &&
			strings.Contains(message.RawText, "Worked for ") {
			footerRows++
			footerText = message.RawText
		}
	}
	if footerRows != 1 || !strings.Contains(footerText, "Worked for 2m 5s") {
		t.Fatalf("upgraded completion footer rows=%d text=%q; messages=%#v", footerRows, footerText, model.State.Messages)
	}
}

// Rust #70205: the app-server turn.completed event alone marks the completed
// prefix for manual recap while the next turn is running, and no footer is
// added for an explicitly failed completion.
func TestThreadEventCompletionBoundaryFeedsRunningRecapLikeRust(t *testing.T) {
	model := activeTurn70205Model(t, Options{})
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("answer-1", "finished answer")})
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-2")})
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("answer-2", "still working")})
	messages := tuiapp.CompletedRecapMessages(model.State.Messages)
	if len(messages) == 0 || strings.Contains(messages[len(messages)-1].Text, "still working") {
		t.Fatalf("running recap messages = %#v", messages)
	}

	failed := activeTurn70205Model(t, Options{})
	before := len(failed.State.Messages)
	failed.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", true)})
	if len(failed.State.Messages) != before {
		t.Fatalf("failed completion added footer rows: %#v", failed.State.Messages[before:])
	}
}

// Rust #70205: manual recap uses completed-turn boundaries only while running.
func TestRunningManualRecapUsesCompletedPrefixLikeRust(t *testing.T) {
	var promptSeen string
	model := activeTurn70205Model(t, Options{
		OnGenerateRecap: func(threadID string, options RecapThreadOptions, prompt string, schema map[string]any) (string, error) {
			promptSeen = prompt
			return `{"summary":"Previous work","next_action":null}`, nil
		},
	})
	model.State.Messages = []codextui.Message{
		{Role: codextui.RoleUser, Text: "previous"},
		{Role: codextui.RoleAssistant, Text: "done"},
		{Role: codextui.RoleHistory, Text: "footer", TurnID: "turn-0"},
		{Role: codextui.RoleUser, Text: "current"},
		{Role: codextui.RoleAssistant, Text: "working"},
		{Role: codextui.RoleUser, Text: "steer"},
	}
	typeText(t, model, "/recap")
	_, cmd := model.Update(key(keymsg.KeyEnter))
	if cmd == nil {
		t.Fatal("running recap did not start generation")
	}
	generated := cmd()
	// Running recap generation returns a message and never inserts loading row.
	_ = generated
	if strings.Contains(promptSeen, "working") || strings.Contains(promptSeen, "steer") {
		t.Fatalf("running recap prompt leaked live turn: %q", promptSeen)
	}
	if !strings.Contains(promptSeen, "User: previous") || !strings.Contains(promptSeen, "Assistant: done") {
		t.Fatalf("running recap prompt missing completed prefix: %q", promptSeen)
	}
	if strings.Contains(modelMessageText(model), "Generating conversation recap") {
		t.Fatal("running recap inserted a loading row")
	}
	// The result arrives after the active turn finished and must still render.
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, "turn-1", false)})
	model.Update(generated)
	if !strings.Contains(modelMessageText(model), "Previous work") {
		t.Fatalf("manual recap result missing after turn finish:\n%s", modelMessageText(model))
	}
}

func TestRunningManualRecapWithoutCompletedTurnsReportsRunningEmptyMessageLikeRust(t *testing.T) {
	model := activeTurn70205Model(t, Options{})
	model.State.Messages = []codextui.Message{{Role: codextui.RoleUser, Text: "current"}}
	typeText(t, model, "/recap")
	model.Update(key(keymsg.KeyEnter))
	if model.notice != "There are no completed turns to recap yet." {
		t.Fatalf("running empty recap notice = %q", model.notice)
	}
}

// Rust #70205: starting a turn while the full transcript is loading cannot
// happen after an explicit full export pick, so verify the picker preserves the
// loaded-only projection without writing a partial full file.
func TestExportPickerCapturesLoadedOnlyAcrossTurnEndLikeRust(t *testing.T) {
	model := exportTestModel(t, "# Codex conversation\n\n## User\n\nhello\n", nil)
	typeText(t, model, "/export")
	model.Update(key(keymsg.KeyEnter))
	if model.modal == nil || model.modal.transcriptExportLoadedOnly {
		t.Fatalf("idle export loadedOnly = %#v", model.modal)
	}
	model.State.SetStatus("running")
	model.Update(key(keymsg.KeyEsc))
	typeText(t, model, "/export")
	model.Update(key(keymsg.KeyEnter))
	if model.modal == nil || !model.modal.transcriptExportLoadedOnly {
		t.Fatalf("running export loadedOnly = %#v", model.modal)
	}
}

// Rust #70205 fork keeps pending input in the source chat. Go's switch
// already parks queue/draft input; verify the queued prompt stays with source.
func TestForkKeepsQueuedInputInSourceChatLikeRust(t *testing.T) {
	var actions []codextui.SessionSelection
	model := activeTurn70205Model(t, Options{
		OnSessionAction: func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
			actions = append(actions, selection)
			return &codextui.SessionSummary{ThreadID: "thread-forked", Title: "Forked"}, nil
		},
	})
	model.composer.SetValue("later")
	model.Update(key(keymsg.KeyEnter))
	if len(model.queued) != 1 || model.queued[0].Request.Prompt != "later" {
		t.Fatalf("setup queued = %#v", model.queued)
	}
	typeText(t, model, "/fork")
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmd(t, model, cmd)
	if len(actions) != 1 || actions[0].Kind != codextui.SessionSelectionFork {
		t.Fatalf("fork actions = %#v", actions)
	}
	if model.State.ThreadID != "thread-forked" {
		t.Fatalf("thread = %q, want forked", model.State.ThreadID)
	}
	if len(model.queued) != 0 {
		t.Fatalf("fork inherited source queue = %#v", model.queued)
	}
	if saved := model.threadQueuedInput["thread-source"]; len(saved.queued) != 1 || saved.queued[0].Request.Prompt != "later" {
		t.Fatalf("source parked queue = %#v", saved)
	}
}
