package tea

import (
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
)

func startupReleaseTestModel(t *testing.T, release func(string) error) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-startup")
	model := NewModel(state, Options{
		Width:                  120,
		Height:                 40,
		StartupThreadID:        "thread-startup",
		OnReleaseStartupThread: release,
	})
	model.agentsOverview = agentsoverview.New([]agentsoverview.Row{
		{ThreadID: "thread-startup", Name: "Blank task"},
		{ThreadID: "thread-existing", Name: "Existing task"},
	}, "thread-startup", false)
	model.agentsOverviewKnownRows = map[string]agentsoverview.Row{}
	model.agentsOverviewKnownRows["thread-startup"] = model.agentsOverview.Rows[0]
	return model
}

// Rust #65665: a successful switch releases an untouched launch task so it no
// longer remains loaded or visible in Agent Center.
func TestUnusedStartupThreadReleasedAfterSwitchLikeRust(t *testing.T) {
	var released []string
	model := startupReleaseTestModel(t, func(threadID string) error {
		released = append(released, threadID)
		return nil
	})
	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-existing",
		Response: AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: "thread-existing"}, Status: "idle"},
	})
	if len(released) != 1 || released[0] != "thread-startup" {
		t.Fatalf("released threads = %#v", released)
	}
	if !model.unusedStartupThreadReleased || !model.agentsOverviewRemoved["thread-startup"] {
		t.Fatalf("startup release state = released:%v removed:%v", model.unusedStartupThreadReleased, model.agentsOverviewRemoved)
	}
	if _, hidden := model.agentsOverview.State.HiddenThreads["thread-startup"]; !hidden {
		t.Fatal("released startup row remained visible")
	}
}

// Unsent input makes the launch task user-owned work and permanently cancels
// automatic release.
func TestUnusedStartupThreadWithDraftIsPreservedLikeRust(t *testing.T) {
	released := false
	model := startupReleaseTestModel(t, func(string) error {
		released = true
		return nil
	})
	model.setComposerPrompt("keep this draft")
	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-existing",
		Response: AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: "thread-existing"}, Status: "idle"},
	})
	if released || model.agentsOverviewRemoved["thread-startup"] {
		t.Fatalf("draft startup was released: callback=%v removed=%v", released, model.agentsOverviewRemoved)
	}
	if model.unusedStartupThreadID != "" {
		t.Fatalf("preserved startup remained eligible: %q", model.unusedStartupThreadID)
	}
}

// Activity from another client can race the idle unsubscribe. It revives the
// hidden launch task and cancels further cleanup.
func TestReleasedStartupThreadActivityRestoresRowLikeRust(t *testing.T) {
	model := startupReleaseTestModel(t, func(string) error { return nil })
	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-existing",
		Response: AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: "thread-existing"}, Status: "idle"},
	})
	model.applyThreadScopedEvent(ThreadScopedEventMsg{
		ThreadID: "thread-startup",
		Event:    protocol.ThreadEvent{Type: "turn.started", TurnID: "turn-external"},
	})
	if model.agentsOverviewRemoved["thread-startup"] || model.unusedStartupThreadID != "" {
		t.Fatalf("external activity did not restore startup: removed=%v id=%q", model.agentsOverviewRemoved, model.unusedStartupThreadID)
	}
	if _, hidden := model.agentsOverview.State.HiddenThreads["thread-startup"]; hidden {
		t.Fatal("restored startup row stayed hidden")
	}
}
