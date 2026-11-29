package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/utils"
)

func TestPlanTurnCompletionOpensImplementationPromptLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.PlanMode = true
	model := NewModel(state, Options{
		Width:           80,
		Height:          24,
		FeatureSettings: map[string]bool{"collaboration_modes": true},
	})

	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.PlanItem(
		"plan-1",
		"# PLAN_ALIGN_61\n- PLAN_STEP_62\n",
	))})
	model.Update(TurnCompletedMsg{ThreadID: "thread-plan"})

	if model.modal == nil || model.modal.id != chatwidget.PlanImplementationViewID {
		t.Fatalf("plan implementation modal = %#v", model.modal)
	}
	if model.modal.title != chatwidget.PlanImplementationTitle {
		t.Fatalf("modal title = %q, want %q", model.modal.title, chatwidget.PlanImplementationTitle)
	}
	if !model.modal.inlinePicker {
		t.Fatal("plan implementation prompt must replace the composer as an inline picker")
	}
	if len(model.modal.options) != 3 {
		t.Fatalf("modal options = %#v, want three", model.modal.options)
	}
	view := strings.Join([]string{
		model.modal.options[0].Label,
		model.modal.options[0].Description,
		model.modal.options[1].Label,
		model.modal.options[1].Description,
		model.modal.options[2].Label,
		model.modal.options[2].Description,
		model.modal.footerHint,
	}, "\n")
	for _, want := range []string{
		"Yes, implement this plan",
		"Switch to Default and start coding",
		"Yes, clear context and implement",
		"Fresh thread with this plan",
		"No, stay in Plan mode",
		"Continue planning with the model",
		"enter select · esc back",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("plan implementation modal missing %q:\n%s", want, view)
		}
	}
}

func TestPlanImplementationPickerKeepsRustTranscriptTailGap(t *testing.T) {
	state := codextui.NewState(nil)
	state.PlanMode = true
	lines := []string{"PREFIX", "STALE_FOOTER"}
	for index := range 14 {
		lines = append(lines, "LATEST_"+string(rune('A'+index)))
	}
	text := strings.Join(lines, "\n")
	state.Messages = []codextui.Message{{Role: codextui.RoleHistory, Text: text, RawText: text}}
	state.BumpMessagesRevision()
	model := NewModel(state, Options{
		Width:               80,
		Height:              24,
		AlternateScreenMode: "always",
		FeatureSettings:     map[string]bool{"collaboration_modes": true},
	})
	model.latestProposedPlan = "# Plan"
	model.sawProposedPlanThisTurn = true
	model.maybeOpenPlanImplementationPrompt()

	view := utils.StripANSI(model.View().Content)
	if strings.Contains(view, "STALE_FOOTER") {
		t.Fatalf("plan picker retained the previous footer at the transcript edge:\n%s", view)
	}
	for _, want := range []string{"LATEST_N", chatwidget.PlanImplementationTitle} {
		if !strings.Contains(view, want) {
			t.Fatalf("plan picker view missing %q:\n%s", want, view)
		}
	}
}

func TestPlanTurnCompletionPromptRespectsRustGates(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		configure func(*Model)
	}{
		{
			name: "not in plan mode",
			configure: func(model *Model) {
				model.State.PlanMode = false
			},
		},
		{
			name: "queued follow-up",
			configure: func(model *Model) {
				model.queued = []queuedSubmission{{Request: SubmitRequest{Prompt: "next"}}}
			},
		},
		{
			name: "existing modal",
			configure: func(model *Model) {
				model.openSelectionViewModal(ModalKindGeneric, chatwidget.SelectionView{
					ViewID: "existing",
					Title:  "Existing",
					Items:  []chatwidget.SelectionItem{{ID: "ok", Name: "OK"}},
				})
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			state := codextui.NewState(nil)
			state.PlanMode = true
			model := NewModel(state, Options{
				Width:           80,
				Height:          24,
				FeatureSettings: map[string]bool{"collaboration_modes": true},
			})
			model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.PlanItem("plan-1", "# Plan\n"))})
			testCase.configure(model)
			model.Update(TurnCompletedMsg{ThreadID: "thread-plan"})
			if model.modal != nil && model.modal.id == chatwidget.PlanImplementationViewID {
				t.Fatalf("plan implementation modal opened through %s gate", testCase.name)
			}
		})
	}
}

func TestPlanImplementationActionsLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		optionID        string
		wantPrompt      string
		wantFreshThread bool
		wantPlanMode    bool
	}{
		{
			name:         "implement",
			optionID:     "implement",
			wantPrompt:   chatwidget.PlanImplementationCodingText,
			wantPlanMode: false,
		},
		{
			name:            "clear context",
			optionID:        "clear-context",
			wantPrompt:      chatwidget.PlanImplementationClearPrefix,
			wantFreshThread: true,
			wantPlanMode:    false,
		},
		{
			name:         "stay",
			optionID:     "stay",
			wantPlanMode: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			state := codextui.NewState(nil)
			state.ThreadID = "thread-plan"
			state.PlanMode = true
			model := NewModel(state, Options{
				Width:           80,
				Height:          24,
				FeatureSettings: map[string]bool{"collaboration_modes": true},
			})
			model.latestProposedPlan = "# Plan\n- Implement it"

			model.applyPlanImplementationModalOption(testCase.optionID)

			if state.PlanMode != testCase.wantPlanMode {
				t.Fatalf("PlanMode = %v, want %v", state.PlanMode, testCase.wantPlanMode)
			}
			if testCase.wantFreshThread && state.ThreadID != "" {
				t.Fatalf("ThreadID = %q, want a fresh thread", state.ThreadID)
			}
			requests := model.SubmittedRequests()
			if testCase.wantPrompt == "" {
				if len(requests) != 0 {
					t.Fatalf("requests = %#v, want none", requests)
				}
				return
			}
			if len(requests) != 1 || !strings.Contains(requests[0].Prompt, testCase.wantPrompt) {
				t.Fatalf("requests = %#v, want prompt containing %q", requests, testCase.wantPrompt)
			}
			if requests[0].CollaborationMode == nil || requests[0].CollaborationMode.Mode != chatwidget.CollaborationModeKindDefault {
				t.Fatalf("collaboration mode = %#v, want Default", requests[0].CollaborationMode)
			}
		})
	}
}

func TestPlanClearContextAdoptsPreparedFreshThreadLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.ThreadID = "thread-plan"
	state.PlanMode = true
	model := NewModel(state, Options{
		Width:           80,
		Height:          24,
		FeatureSettings: map[string]bool{"collaboration_modes": true},
		OnPrepareFreshPlan: func(plan string) bubbletea.Cmd {
			if plan != "# Plan\n- Implement it" {
				t.Fatalf("prepared plan = %q", plan)
			}
			return func() bubbletea.Msg {
				return FreshPlanPreparedMsg{
					ThreadID: "thread-fresh",
					Request: SubmitRequest{
						Prompt:                `Read the approved plan at C:\tmp\approved-plan.md and implement it.`,
						HistoryInitialization: "cleared",
					},
				}
			}
		},
	})
	model.latestProposedPlan = "# Plan\n- Implement it"

	cmd := model.applyPlanImplementationModalOption("clear-context")
	if cmd == nil {
		t.Fatal("clear-context preparation command is nil")
	}
	if state.ThreadID != "thread-plan" || !state.PlanMode {
		t.Fatalf("state changed before preparation: thread=%q plan=%v", state.ThreadID, state.PlanMode)
	}
	model.Update(cmd())

	if state.ThreadID != "thread-fresh" || state.PlanMode {
		t.Fatalf("prepared state: thread=%q plan=%v", state.ThreadID, state.PlanMode)
	}
	requests := model.SubmittedRequests()
	if len(requests) != 1 || !strings.HasPrefix(requests[0].Prompt, "Read the approved plan at ") {
		t.Fatalf("requests = %#v", requests)
	}
	if requests[0].HistoryInitialization != "cleared" {
		t.Fatalf("history initialization = %q", requests[0].HistoryInitialization)
	}
}
