package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

func backgroundCommandItem(id string, command string, output string, exitCode *int, status string, actions []protocol.CommandAction) protocol.ThreadItem {
	item := protocol.CommandExecutionItem(id, command, output, exitCode, status)
	item.CallID = id
	item.Metadata = map[string]any{"source": "unifiedExecStartup", "processId": "process-" + id}
	item.CommandActions = &actions
	return item
}

func historyMessageIndexForActivity(messages []codextui.Message, activityID string) int {
	for index := range messages {
		for _, id := range messages[index].ActivityIDs {
			if id == activityID {
				return index
			}
		}
	}
	return -1
}

func TestUnifiedExecUnknownStartupIsVisibleAndLateExitUpdatesOriginalRowLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.ThreadID = "thread-1"
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24})
	unknown := []protocol.CommandAction{{Type: "unknown", Command: "sleep 20"}}

	started := backgroundCommandItem("slow", "sleep 20", "", nil, "in_progress", unknown)
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(started)})
	row := historyMessageIndexForActivity(state.Messages, "slow")
	if row < 0 || !strings.Contains(plainView(state.Messages[row].Text), "Running sleep 20") {
		t.Fatalf("background launch is not visible: row=%d messages=%#v", row, state.Messages)
	}

	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.ThreadItem{
		ID: "answer", Type: "agent_message", Text: "Finished foreground work.",
	})})
	durationMS := int64(0)
	model.Update(TurnCompletedMsg{ThreadID: "thread-1", DurationMS: &durationMS})
	messageCount := len(state.Messages)

	exitCode := 1
	completed := backgroundCommandItem("slow", "sleep 20", "marker\n", &exitCode, "failed", unknown)
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(completed)})

	if got := historyMessageIndexForActivity(state.Messages, "slow"); got != row {
		t.Fatalf("late result row = %d, want original row %d; messages=%#v", got, row, state.Messages)
	}
	if len(state.Messages) != messageCount {
		t.Fatalf("late result appended a duplicate row: before=%d after=%d messages=%#v", messageCount, len(state.Messages), state.Messages)
	}
	text := plainView(state.Messages[row].Text)
	if !strings.Contains(text, "Exited (status 1) sleep 20") || !strings.Contains(text, "marker") || strings.Contains(text, "Running sleep 20") {
		t.Fatalf("original row was not completed in place: %q", text)
	}
}

func TestUnifiedExecExploringStartupSurvivesInterruptAndLateExitLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.ThreadID = "thread-1"
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24})
	read := []protocol.CommandAction{{Type: "read", Path: "README.md"}}

	started := backgroundCommandItem("slow-read", "cat README.md", "", nil, "in_progress", read)
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(started)})
	row := historyMessageIndexForActivity(state.Messages, "slow-read")
	if row < 0 || !strings.Contains(plainView(state.Messages[row].Text), "Exploring") {
		t.Fatalf("exploring background launch is not visible: row=%d messages=%#v", row, state.Messages)
	}

	model.Update(TurnInterruptedMsg{ThreadID: "thread-1"})
	if got := state.Messages[row].Text; strings.Contains(got, "Exited (status 1)") {
		t.Fatalf("turn interruption failed the still-running background command: %q", got)
	}
	messageCount := len(state.Messages)

	exitCode := 0
	completed := backgroundCommandItem("slow-read", "cat README.md", "contents\n", &exitCode, "completed", read)
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(completed)})
	if got := historyMessageIndexForActivity(state.Messages, "slow-read"); got != row {
		t.Fatalf("late exploring result row = %d, want original row %d", got, row)
	}
	if len(state.Messages) != messageCount {
		t.Fatalf("late exploring result appended a duplicate row: before=%d after=%d messages=%#v", messageCount, len(state.Messages), state.Messages)
	}
	if got := state.Messages[row].Text; !strings.Contains(got, "Explored") || strings.Contains(got, "Exploring") {
		t.Fatalf("exploring row did not settle in place: %q", got)
	}
	if got := state.Messages[row].RawText; !strings.Contains(got, "contents") {
		t.Fatalf("late output missing from original row raw text: %q", got)
	}
}

func TestParkedSideConversationBackgroundCommandLateExitUpdatesOriginalRowLikeRust(t *testing.T) {
	unknown := []protocol.CommandAction{{Type: "unknown", Command: "sleep 20"}}
	started := backgroundCommandItem("side-slow", "sleep 20", "", nil, "in_progress", unknown)
	messages := applyThreadEventToSideSnapshot(nil, protocol.ItemStarted(started))
	row := historyMessageIndexForActivity(messages, "side-slow")
	if row < 0 {
		t.Fatalf("parked launch is not visible: %#v", messages)
	}
	messages = append(messages, codextui.Message{Role: codextui.RoleAssistant, Text: "Foreground side reply"})
	messageCount := len(messages)

	exitCode := 0
	completed := backgroundCommandItem("side-slow", "sleep 20", "done\n", &exitCode, "completed", unknown)
	messages = applyThreadEventToSideSnapshot(messages, protocol.ItemCompleted(completed))
	if got := historyMessageIndexForActivity(messages, "side-slow"); got != row {
		t.Fatalf("parked late result row = %d, want original row %d", got, row)
	}
	if len(messages) != messageCount {
		t.Fatalf("parked late result appended a duplicate row: before=%d after=%d messages=%#v", messageCount, len(messages), messages)
	}
	if got := plainView(messages[row].Text); !strings.Contains(got, "Ran sleep 20") || !strings.Contains(got, "done") {
		t.Fatalf("parked original row was not completed: %q", got)
	}
}

func TestUnifiedExecStartupUsesStartedInNativeScrollbackLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24, NoAltScreen: true})
	unknown := []protocol.CommandAction{{Type: "unknown", Command: "sleep 20"}}
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(backgroundCommandItem(
		"scrollback", "sleep 20", "", nil, "in_progress", unknown,
	))})
	row := historyMessageIndexForActivity(state.Messages, "scrollback")
	if row < 0 {
		t.Fatalf("native scrollback launch is not visible: %#v", state.Messages)
	}
	plain := plainView(state.Messages[row].Text)
	if !strings.Contains(plain, "Started sleep 20") || strings.Contains(plain, "Running sleep 20") {
		t.Fatalf("native scrollback launch title = %#v", state.Messages)
	}
}

func TestUnifiedExecLateExitAfterTranscriptClearDoesNotOverwriteAnotherRowLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24})
	unknown := []protocol.CommandAction{{Type: "unknown", Command: "sleep 20"}}
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(backgroundCommandItem(
		"cleared", "sleep 20", "", nil, "in_progress", unknown,
	))})
	state.Messages = []codextui.Message{{Role: codextui.RoleAssistant, Text: "new transcript"}}
	state.BumpMessagesRevision()

	exitCode := 0
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(backgroundCommandItem(
		"cleared", "sleep 20", "done\n", &exitCode, "completed", unknown,
	))})
	if state.Messages[0].Role != codextui.RoleAssistant || state.Messages[0].Text != "new transcript" {
		t.Fatalf("late result overwrote the replacement transcript: %#v", state.Messages)
	}
	if len(state.Messages) != 2 || !strings.Contains(plainView(state.Messages[1].Text), "Ran sleep 20") {
		t.Fatalf("late result was not appended after transcript clear: %#v", state.Messages)
	}
}
