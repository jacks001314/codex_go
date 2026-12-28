package tui

// DuringTask mirrors SlashCommand::during_task in Rust #70205.
type DuringTask int

const (
	DuringTaskRun DuringTask = iota
	DuringTaskQueue
	DuringTaskDisable
)

func (c Command) DuringTask() DuringTask {
	switch c {
	case CommandCompact, CommandReview, CommandPlan, CommandInit:
		return DuringTaskQueue
	case CommandWorktree,
		CommandElevateSandbox,
		CommandImport,
		CommandCd,
		CommandMemoryDrop,
		CommandMemoryUpdate:
		return DuringTaskDisable
	default:
		return DuringTaskRun
	}
}

func (c Command) QueuesDuringTask() bool {
	return c.DuringTask() == DuringTaskQueue
}

func (c Command) SwitchesSession() bool {
	switch c {
	case CommandNew, CommandResume, CommandClear, CommandFork:
		return true
	default:
		return false
	}
}
