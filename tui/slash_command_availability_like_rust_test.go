package tui

import "testing"

// Rust SlashCommand::during_task (Rust #70205): Queue /compact, /review,
// /plan, /init; Disable the operational commands incompatible with an active
// turn; everything else runs during a task.
var rustCommandsQueuedDuringTask = []Command{CommandCompact, CommandReview, CommandPlan, CommandInit}

var rustCommandsDisabledDuringTask = []Command{
	CommandWorktree, CommandElevateSandbox, CommandImport, CommandCd,
	CommandMemoryDrop, CommandMemoryUpdate,
}

// Rust SlashCommand::available_in_side_conversation: Copy, Agents, Export, Raw,
// Diff, Mention, Status, Daemon, Rc, Warnings, Pwd, Usage, Ide. `/rc` joined the
// list with #62121.
var rustCommandsAllowedInSideConversation = []Command{
	CommandCopy, CommandAgents, CommandExport, CommandRaw, CommandDiff,
	CommandMention, CommandStatus, CommandDaemon, CommandRemoteControl,
	CommandWarnings, CommandPwd, CommandUsage, CommandIde,
}

func TestCommandAvailabilityMatchesRustSlashCommandLists(t *testing.T) {
	queued := map[Command]bool{}
	for _, command := range rustCommandsQueuedDuringTask {
		queued[command] = true
		if command.DuringTask() != DuringTaskQueue || !command.QueuesDuringTask() {
			t.Fatalf("/%s DuringTask() = %v, want Queue", command, command.DuringTask())
		}
	}
	disabled := map[Command]bool{}
	for _, command := range rustCommandsDisabledDuringTask {
		disabled[command] = true
		if command.DuringTask() != DuringTaskDisable || command.QueuesDuringTask() {
			t.Fatalf("/%s DuringTask() = %v, want Disable", command, command.DuringTask())
		}
	}
	allowed := map[Command]bool{}
	for _, command := range rustCommandsAllowedInSideConversation {
		allowed[command] = true
	}

	seen := map[Command]bool{}
	for _, frame := range SlashCommandFrames() {
		if seen[frame.Command] {
			continue
		}
		seen[frame.Command] = true
		if got, want := frame.Command.AvailableDuringTask(), !disabled[frame.Command]; got != want {
			t.Fatalf("/%s AvailableDuringTask() = %v, want %v (slash_command.rs during_task)", frame.Name, got, want)
		}
		if got, want := frame.Command.QueuesDuringTask(), queued[frame.Command]; got != want {
			t.Fatalf("/%s QueuesDuringTask() = %v, want %v", frame.Name, got, want)
		}
		if got, want := frame.Command.RequiresDispatchValidation(), frame.Command.SwitchesSession() || queued[frame.Command]; got != want {
			t.Fatalf("/%s RequiresDispatchValidation() = %v, want %v", frame.Name, got, want)
		}
		if got, want := frame.Command.AvailableInSideConversation(), allowed[frame.Command]; got != want {
			t.Fatalf("/%s AvailableInSideConversation() = %v, want %v (slash_command.rs available_in_side_conversation)", frame.Name, got, want)
		}
	}

	for _, command := range []Command{CommandNew, CommandResume, CommandClear, CommandFork} {
		if !command.SwitchesSession() {
			t.Fatalf("/%s SwitchesSession() = false, want true", command)
		}
	}
	if CommandArchive.SwitchesSession() {
		t.Fatal("CommandArchive must not switch sessions")
	}

	if !CommandAgents.AvailableInSideConversation() {
		t.Fatal("CommandAgents must stay available in a side conversation (slash_command.rs:207)")
	}
	if CommandAgent.AvailableInSideConversation() {
		t.Fatal("CommandAgent (upstream MultiAgents/subagents) must not be side-conversation available")
	}
}
