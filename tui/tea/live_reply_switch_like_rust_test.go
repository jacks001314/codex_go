package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

// Rust #65646: switching away from a running thread keeps both the visible
// partial reply and later background events, so returning before persistence
// catches up reconstructs one continuous answer.
func TestLiveReplyContinuesAcrossThreadSwitchLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-running")
	state.Status = "running"
	state.Messages = []codextui.Message{
		{Role: codextui.RoleUser, Text: "question"},
		{Role: codextui.RoleAssistant, Text: "first half"},
	}
	model := NewModel(state, Options{})

	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-other",
		Response: AgentThreadSwitchResponse{
			Entry:  codextui.AgentThreadEntry{ThreadID: "thread-other"},
			Status: "idle",
		},
	})
	model.Update(ThreadScopedEventMsg{
		ThreadID: "thread-running",
		Event: protocol.ThreadEvent{
			Type: "item.completed",
			Item: &protocol.ThreadItem{ID: "agent-2", Type: "agent_message", Text: "second half"},
		},
	})

	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-running",
		Response: AgentThreadSwitchResponse{
			Entry:  codextui.AgentThreadEntry{ThreadID: "thread-running"},
			Status: "running",
		},
	})
	var transcript strings.Builder
	for _, message := range state.Messages {
		transcript.WriteString(message.Text)
		transcript.WriteByte('\n')
	}
	for _, want := range []string{"question", "first half", "second half"} {
		if !strings.Contains(transcript.String(), want) {
			t.Fatalf("restored live transcript missing %q:\n%s", want, transcript.String())
		}
	}
	if len(model.backgroundThreadEvents["thread-running"]) != 0 || len(model.backgroundThreadMessages["thread-running"]) != 0 {
		t.Fatalf("replayed state was not cleared: events=%d messages=%d",
			len(model.backgroundThreadEvents["thread-running"]), len(model.backgroundThreadMessages["thread-running"]))
	}
}

// A persisted snapshot is authoritative and must not be prefixed with a
// parked partial reply when the destination has already caught up.
func TestLiveReplyParkedSnapshotYieldsToPersistedHistoryLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-running")
	state.Status = "running"
	state.Messages = []codextui.Message{{Role: codextui.RoleAssistant, Text: "stale partial"}}
	model := NewModel(state, Options{})
	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-other",
		Response: AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: "thread-other"}, Status: "idle"},
	})
	model.applyAgentSwitchResult(AgentSwitchResultMsg{
		ThreadID: "thread-running",
		Response: AgentThreadSwitchResponse{
			Entry:    codextui.AgentThreadEntry{ThreadID: "thread-running"},
			Status:   "idle",
			Messages: []codextui.Message{{Role: codextui.RoleAssistant, Text: "final answer"}},
		},
	})
	if len(state.Messages) != 1 || state.Messages[0].Text != "final answer" {
		t.Fatalf("persisted history = %#v", state.Messages)
	}
}
