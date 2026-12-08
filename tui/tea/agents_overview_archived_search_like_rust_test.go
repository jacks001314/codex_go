package tea

import (
	"errors"
	"strings"
	"testing"

	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
)

// Rust #66360: selecting an archived history result opens it through normal
// thread navigation, so its history is readable before the user restores it.
func TestAgentsOverviewArchivedResultOpensWithoutRestoringLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-current")
	var calls []string
	model := NewModel(state, Options{
		Width: 120, Height: 40,
		OnUnarchiveThread: func(threadID string) error {
			calls = append(calls, "restore:"+threadID)
			return nil
		},
		OnSwitchAgent: func(threadID string) (AgentThreadSwitchResponse, error) {
			calls = append(calls, "open:"+threadID)
			return AgentThreadSwitchResponse{
				Entry:    codextui.AgentThreadEntry{ThreadID: threadID, Archived: true},
				ReadOnly: true,
				Status:   "notLoaded",
			}, nil
		},
	})
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	model.agentsOverview = agentsoverview.New([]agentsoverview.Row{{
		ThreadID: "thread-archived", Archived: true, Name: "Archived task",
	}}, "thread-archived", false)

	cmd := model.openAgentsOverviewThread("thread-archived")
	if cmd == nil {
		t.Fatal("opening archived result returned no switch command")
	}
	runTeaCmd(t, model, cmd)
	if got := strings.Join(calls, ","); got != "open:thread-archived" {
		t.Fatalf("operation order = %q, want only the open", got)
	}
	if !model.archivedView() {
		t.Fatal("an archived result must open the archived read-only view")
	}
}

// Rust #66360: a failed open leaves the query and its matches in place, and a
// successful open ends the search and clears a stale archive flag.
func TestAgentsOverviewSearchSurvivesFailedOpenLikeRust(t *testing.T) {
	newModel := func(switcher func(string) (AgentThreadSwitchResponse, error)) *Model {
		state := codextui.NewState(nil)
		state.SetThreadID("thread-current")
		model := NewModel(state, Options{Width: 120, Height: 40, OnSwitchAgent: switcher})
		model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: true}
		model.ownedScreen = true
		model.refreshTranscript()
		model.applyAgentsCommand()
		model.agentsOverview.Rows = []agentsoverview.Row{{
			ThreadID: "thread-archived", Archived: true, Name: "Archived task",
		}}
		model.agentsOverview.State.Searching = true
		model.agentsOverview.State.Search = "task"
		return model
	}

	failing := newModel(func(string) (AgentThreadSwitchResponse, error) {
		return AgentThreadSwitchResponse{}, errors.New("open failed")
	})
	cmd := failing.activateAgentsOverviewSelection()
	if cmd == nil {
		t.Fatal("failed open returned no switch command")
	}
	runTeaCmd(t, failing, cmd)
	if failing.agentsOverview == nil {
		t.Fatal("a failed open dropped the command center")
	}
	if !failing.agentsOverview.State.Searching || failing.agentsOverview.State.Search != "task" {
		t.Fatalf("failed open query = %q (searching %t), want it kept",
			failing.agentsOverview.State.Search, failing.agentsOverview.State.Searching)
	}
	if len(failing.agentsOverview.Rows) != 1 || !failing.agentsOverview.Rows[0].Archived {
		t.Fatalf("failed open rows = %#v, want the archived match kept", failing.agentsOverview.Rows)
	}

	succeeding := newModel(func(threadID string) (AgentThreadSwitchResponse, error) {
		return AgentThreadSwitchResponse{
			Entry:  codextui.AgentThreadEntry{ThreadID: threadID},
			Status: "idle",
		}, nil
	})
	cmd = succeeding.activateAgentsOverviewSelection()
	if cmd == nil {
		t.Fatal("open returned no switch command")
	}
	runTeaCmd(t, succeeding, cmd)
	if succeeding.agentsOverview == nil {
		t.Fatal("the docked command center closed after the open")
	}
	if succeeding.agentsOverview.State.Searching || succeeding.agentsOverview.State.Search != "" {
		t.Fatalf("opened query = %q (searching %t), want the search finished",
			succeeding.agentsOverview.State.Search, succeeding.agentsOverview.State.Searching)
	}
	if succeeding.agentsOverview.Rows[0].Archived {
		t.Fatal("a resumed task stayed listed as archived")
	}
}

// Rust starts an empty history query when search opens, allowing archived
// tasks to be found before the user types.
func TestAgentsOverviewEmptySearchQueriesHistoryLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{
		Width: 120, Height: 40,
		OnAgentsOverviewSearch: func(query string, _ agentsoverview.SearchSort) ([]agentsoverview.Row, error) {
			if query != "" {
				t.Fatalf("empty search query = %q", query)
			}
			return []agentsoverview.Row{{ThreadID: "thread-archived", Archived: true}}, nil
		},
	})
	model.agentsOverview = agentsoverview.New(nil, "", false)
	model.agentsOverview.State.Searching = true

	cmd := model.searchAgentsOverviewCmd()
	if cmd == nil {
		t.Fatal("empty search did not schedule history lookup")
	}
	message, ok := cmd().(agentsOverviewSearchMsg)
	if !ok {
		t.Fatalf("empty search command returned %T", cmd())
	}
	model.applyAgentsOverviewSearch(message)
	if len(model.agentsOverview.Rows) != 1 || !model.agentsOverview.Rows[0].Archived {
		t.Fatalf("empty search rows = %#v", model.agentsOverview.Rows)
	}
}
