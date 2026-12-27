package tea

import (
	"reflect"
	"strings"
	"testing"

	"codex_go/protocol"
	execcell "codex_go/tui/exec_cell"
)

// Mirrors Rust #70397: a declined command replays as a rich ExecCell with no
// process exit code even when the server persisted a sentinel exit (-1), and a
// noncanonical legacy command stays verbatim in the fallback.
func TestResumeDeclinedCommandReplayLikeRust(t *testing.T) {
	item := protocol.CommandExecutionItem("call-declined", "printf declined", "exec command rejected by user", intPtrForTea(-1), "declined")
	item.CallID = "call-declined"
	meta := map[string]any{
		"source":      "agent",
		"duration_ms": 0,
	}
	item.Metadata = meta

	messages, ok := NewResumeTranscriptBuilder("/repo", 80).Project(&item)
	if !ok || len(messages) != 1 {
		t.Fatalf("declined projection = %#v ok=%v", messages, ok)
	}
	message := messages[0]
	if !strings.Contains(message.Text, "Declined printf declined") || !strings.Contains(message.Text, "exec command rejected by user") {
		t.Fatalf("declined replay display = %q", message.Text)
	}
	for _, want := range []string{"$ printf declined", "exec command rejected by user", "Declined"} {
		if !strings.Contains(message.TranscriptText, want) {
			t.Fatalf("declined replay transcript missing %q:\n%s", want, message.TranscriptText)
		}
	}
	for _, text := range []string{message.Text, message.TranscriptText} {
		if strings.Contains(text, "Exited (status -1)") || strings.Contains(text, "(no output)") || strings.Contains(text, "✗") {
			t.Fatalf("declined replay leaked sentinel exit state:\n%s", text)
		}
		if strings.Contains(text, "5ms") || strings.Contains(text, "1ms") {
			t.Fatalf("declined replay invented duration:\n%s", text)
		}
	}
	if !message.ToolCallLabelsKnown || !reflect.DeepEqual(message.ToolCallLabels, []string{"Declined printf declined"}) || message.ToolCallDeclinedCount != 1 {
		t.Fatalf("declined replay metadata = %#v", message)
	}
}

func TestResumeDeclinedNoncanonicalCommandUsesFallbackLikeRust(t *testing.T) {
	item := protocol.CommandExecutionItem("call-declined", `cargo "check"`, "", nil, "declined")
	item.CallID = "call-declined"

	args := resumeCommandArgs(item)
	if len(args) != 0 {
		t.Fatalf("noncanonical command replayed as argv: %#v", args)
	}
	messages, ok := NewResumeTranscriptBuilder("/repo", 80).Project(&item)
	if !ok || len(messages) != 1 {
		t.Fatalf("fallback projection = %#v ok=%v", messages, ok)
	}
	message := messages[0]
	if !strings.Contains(message.Text, `cargo "check"`) || !strings.Contains(message.Text, "Declined") {
		t.Fatalf("declined fallback missing command/status:\n%s", message.Text)
	}
	if !message.ToolCallLabelsKnown || !reflect.DeepEqual(message.ToolCallLabels, []string{`Declined · cargo "check"`}) {
		t.Fatalf("declined fallback labels = %#v", message.ToolCallLabels)
	}
	if strings.Contains(message.Text, "Exited (status") {
		t.Fatalf("declined fallback leaked exit status:\n%s", message.Text)
	}
}

func TestResumeExecCellStatusMappingLikeRust(t *testing.T) {
	exit := intPtrForTea(7)
	statuses := []struct {
		name     string
		status   string
		exitCode *int
		wantExit *int
		wantOut  string
	}{
		{"declined has no exit", "declined", exit, nil, "exec command rejected by user"},
		{"completed defaults to zero", "completed", nil, intPtrForTea(0), "ok"},
		{"failed defaults to one", "failed", nil, intPtrForTea(1), "bad"},
		{"failed keeps nonzero", "failed", exit, intPtrForTea(7), "bad"},
	}
	for _, tc := range statuses {
		t.Run(tc.name, func(t *testing.T) {
			item := protocol.CommandExecutionItem("call", "echo ok", tc.wantOut, tc.exitCode, tc.status)
			output := execcell.CommandOutputFromExecution(tc.status, tc.exitCode, execcell.ExecSourceAgent, tc.wantOut)
			if tc.wantExit == nil {
				if output.ExitCode != nil {
					t.Fatalf("exit = %v, want nil", *output.ExitCode)
				}
			} else if output.ExitCode == nil || *output.ExitCode != *tc.wantExit {
				t.Fatalf("exit = %#v, want %d", output.ExitCode, *tc.wantExit)
			}
			if item.Status != tc.status {
				t.Fatalf("item status = %q", item.Status)
			}
		})
	}
}
