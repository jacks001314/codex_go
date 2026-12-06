package tea

import (
	"errors"
	"strings"
	"testing"

	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
)

// Rust #65659: opening an archived history result restores it before the
// ordinary switch path runs. A failed restore keeps the result browsable.
func TestAgentsOverviewArchivedSearchResultRestoresBeforeOpenLikeRust(t *testing.T) {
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
				Entry:  codextui.AgentThreadEntry{ThreadID: threadID},
				Status: "idle",
			}, nil
		},
	})
	model.agentsOverview = agentsoverview.New([]agentsoverview.Row{{
		ThreadID: "thread-archived", Archived: true, Name: "Archived task",
	}}, "thread-archived", false)

	cmd := model.openAgentsOverviewThread("thread-archived")
	if cmd == nil {
		t.Fatal("opening archived result returned no switch command")
	}
	runTeaCmd(t, model, cmd)
	if got := strings.Join(calls, ","); got != "restore:thread-archived,open:thread-archived" {
		t.Fatalf("operation order = %q", got)
	}
	if model.agentsOverview != nil && model.agentsOverview.Rows[0].Archived {
		t.Fatal("restored row remained archived")
	}
}

func TestAgentsOverviewArchivedSearchRestoreFailureStaysOpenLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-current")
	switched := false
	model := NewModel(state, Options{
		Width: 120, Height: 40,
		OnUnarchiveThread: func(string) error { return errors.New("restore denied") },
		OnSwitchAgent: func(string) (AgentThreadSwitchResponse, error) {
			switched = true
			return AgentThreadSwitchResponse{}, nil
		},
	})
	model.agentsOverview = agentsoverview.New([]agentsoverview.Row{{
		ThreadID: "thread-archived", Archived: true, Name: "Archived task",
	}}, "thread-archived", false)

	if cmd := model.openAgentsOverviewThread("thread-archived"); cmd != nil {
		t.Fatal("failed restore returned a switch command")
	}
	if switched {
		t.Fatal("failed restore switched threads")
	}
	if model.agentsOverview == nil || !model.agentsOverview.Rows[0].Archived {
		t.Fatal("failed restore removed the archived result")
	}
	if !strings.Contains(model.notice, "restore denied") {
		t.Fatalf("failure notice = %q", model.notice)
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
