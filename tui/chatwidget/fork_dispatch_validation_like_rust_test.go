package chatwidget

import (
	"testing"

	codextui "codex_go/tui"
)

// Rust #58767 + #70205: /fork, /new, /resume, /clear and queued commands
// validate thread state before consuming the draft. MCP startup alone does not
// block session switches; a started user turn allows them to leave the thread.
func TestForkDispatchValidationMatchesRust(t *testing.T) {
	mcpStartup := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:     codextui.CommandFork,
		CommandName: "fork",
		TaskRunning: true,
	})
	if !mcpStartup.Allowed {
		t.Fatalf("fork during MCP startup = %#v", mcpStartup)
	}

	running := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:          codextui.CommandFork,
		CommandName:      "fork",
		TaskRunning:      true,
		AgentTurnRunning: true,
	})
	if !running.Allowed {
		t.Fatalf("fork during a started user turn = %#v, want allowed", running)
	}
	pending := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:           codextui.CommandFork,
		CommandName:       "fork",
		TaskRunning:       true,
		PendingSubmission: true,
	})
	if pending.Allowed || pending.ErrorMessage != "'/fork' is disabled while a task is in progress." {
		t.Fatalf("fork with pending submission = %#v", pending)
	}

	side := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:                codextui.CommandFork,
		CommandName:            "fork",
		ActiveSideConversation: true,
	})
	if side.Allowed || side.DrainPendingSubmission {
		t.Fatalf("fork in a side conversation = %#v", side)
	}
}
