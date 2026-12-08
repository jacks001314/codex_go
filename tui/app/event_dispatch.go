package app

import (
	"os"
	"strings"
	"time"
)

const ShutdownFirstExitTimeout = 2 * time.Second

type DispatchResult struct {
	Handled bool
	Error   string
}

type ExitMode string

const (
	ExitModeShutdownFirst ExitMode = "shutdown_first"
	ExitModeImmediate     ExitMode = "immediate"
)

type ExitReason string

const (
	ExitReasonUserRequested   ExitReason = "user_requested"
	ExitReasonFatal           ExitReason = "fatal"
	ExitReasonTurnInterrupted ExitReason = "turn_interrupted"
	ExitReasonArchived        ExitReason = "archived"
	ExitReasonThreadRemoved   ExitReason = "thread_removed"
)

type AppRunControlKind string

const (
	AppRunControlContinue AppRunControlKind = "continue"
	AppRunControlExit     AppRunControlKind = "exit"
)

type AppRunControl struct {
	Kind   AppRunControlKind
	Reason ExitReason
}

// DescribeExitReason returns the terminal summary line for an exit reason,
// distinguishing a disconnected app server from an interrupted turn or a
// removed thread (Rust #40629).
func DescribeExitReason(reason ExitReason) string {
	switch reason {
	case ExitReasonArchived:
		// The archived thread id is rendered as a dedicated confirmation line.
		return ""
	case ExitReasonTurnInterrupted:
		return "The active turn was interrupted"
	case ExitReasonThreadRemoved:
		return "The thread was removed"
	case ExitReasonFatal:
		return "Disconnected from the app server"
	default:
		return "Session ended"
	}
}

// DisconnectInfo carries reconnect and stop guidance for a task owned by a
// persistent app server (Rust #40629).
type DisconnectInfo struct {
	Command  []string
	StopHint string
}

// ResumableThread identifies a persisted thread offered in the TUI exit summary.
type ResumableThread struct {
	ThreadID   string
	ThreadName *string
}

// AppExitInfo summarizes the terminal exit output, distinguishing a
// disconnect from an interrupted turn or a removed thread.
type AppExitInfo struct {
	ThreadID         string
	ArchivedThreadID string
	ExitReason       ExitReason
	ResumeHint       *ResumableThread
	TokenUsageLine   string
	Disconnect       *DisconnectInfo
}

// FormatExitMessages renders the exit summary lines.
func (i *AppExitInfo) FormatExitMessages() []string {
	return i.FormatExitMessagesWithColor(false)
}

// FormatExitMessagesWithColor renders the exit summary lines, highlighting
// resume commands and named-thread picker guidance when requested.
func (i *AppExitInfo) FormatExitMessagesWithColor(colorEnabled bool) []string {
	if i == nil {
		return nil
	}
	var lines []string
	if summary := DescribeExitReason(i.ExitReason); summary != "" {
		lines = append(lines, summary)
	}
	if archived := strings.TrimSpace(i.ArchivedThreadID); archived != "" {
		// Rust #40670: distinguish a successful current-session archive from a
		// deleted thread and confirm the exact archived session.
		lines = append(lines, "Session archived: "+archived)
	} else if thread := i.ResumeHint; thread != nil && strings.TrimSpace(thread.ThreadID) != "" {
		lines = append(lines, "To continue this session, run:")
		lines = append(lines, "  "+colorExitCommand("codex resume "+thread.ThreadID, colorEnabled))
		if thread.ThreadName != nil {
			if name := strings.TrimSpace(*thread.ThreadName); name != "" {
				lines = append(lines, "Or run "+colorExitCommand("codex resume --all", colorEnabled)+
					" and select "+colorExitCommand(name, colorEnabled)+".")
			}
		}
	} else if threadID := strings.TrimSpace(i.ThreadID); threadID != "" {
		// Without resume guidance the session id is the only way back.
		lines = append(lines, "Session ID: "+threadID)
	}
	if i.Disconnect != nil {
		if len(i.Disconnect.Command) > 0 {
			// Rust #48350: the resume command is printed on its own indented line
			// under a "To reconnect, run:" label instead of a single prefixed line.
			lines = append(lines, "To reconnect, run:")
			lines = append(lines, "  "+strings.Join(i.Disconnect.Command, " "))
		}
		if i.Disconnect.StopHint != "" {
			lines = append(lines, "Stop the running turn: "+i.Disconnect.StopHint)
		}
	}
	return lines
}

// ExitSessionSnapshot is the session state the exit summary reads.
type ExitSessionSnapshot struct {
	ThreadID    string
	ThreadName  *string
	RolloutPath string
}

// ExitResumeInput carries the thread state Rust's `App::exit_info` gathers from
// the chat widget, the primary thread store, and agent navigation.
type ExitResumeInput struct {
	// Embedded reports `AppServerTarget::Embedded`.
	Embedded bool
	// DisplayedThreadID is the chat widget's thread id.
	DisplayedThreadID string
	// DisplayedThreadName and DisplayedRolloutPath are the chat widget's view.
	DisplayedThreadName  *string
	DisplayedRolloutPath string
	// PrimaryThreadID is the app's primary thread.
	PrimaryThreadID string
	// StoreSession is the primary thread channel's store session, present only
	// when the store could be read while shutting down.
	StoreSession *ExitSessionSnapshot
	// PrimarySessionConfigured is the session the app started with, used when the
	// store is busy during shutdown.
	PrimarySessionConfigured *ExitSessionSnapshot
	// ParentOwned reports `agent_navigation.is_parent_owned`.
	ParentOwned func(threadID string) bool
}

// ExitResumeTarget mirrors Rust `App::exit_info` (Rust #66316): after an embedded
// shutdown a parent-owned sub-agent can only be reopened through its root, so
// the summary names the root session and its latest name instead of the
// sub-agent. It returns the thread the summary names and the resume hint, which
// is nil when that thread has no persisted rollout to reopen.
func ExitResumeTarget(input ExitResumeInput) (string, *ResumableThread) {
	displayed := firstNonEmptyDispatch(input.DisplayedThreadID, input.PrimaryThreadID)
	threadID := displayed
	threadName := input.DisplayedThreadName
	rolloutPath := input.DisplayedRolloutPath
	if input.Embedded && displayed != "" && input.ParentOwned != nil && input.ParentOwned(displayed) {
		// The thread store sees renames after startup; the configured session is
		// the fallback when the store is unavailable.
		primary := input.StoreSession
		if primary == nil {
			primary = input.PrimarySessionConfigured
		}
		if primary != nil && input.ParentOwned(primary.ThreadID) {
			primary = nil
		}
		threadID = firstNonEmptyDispatch(input.PrimaryThreadID, displayed)
		threadName = nil
		rolloutPath = ""
		if primary != nil {
			threadName = primary.ThreadName
			rolloutPath = primary.RolloutPath
		}
	}
	return threadID, resumableExitThread(threadID, threadName, rolloutPath)
}

// resumableExitThread mirrors Rust `resumable_thread` / `rollout_path_is_resumable`:
// without a persisted, non-empty rollout file there is nothing to resume.
func resumableExitThread(threadID string, threadName *string, rolloutPath string) *ResumableThread {
	threadID = strings.TrimSpace(threadID)
	rolloutPath = strings.TrimSpace(rolloutPath)
	if threadID == "" || rolloutPath == "" {
		return nil
	}
	info, err := os.Stat(rolloutPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil
	}
	return &ResumableThread{ThreadID: threadID, ThreadName: threadName}
}
func colorExitCommand(value string, enabled bool) string {
	if !enabled {
		return value
	}
	return "\x1b[36m" + value + "\x1b[39m"
}

type ExitModeDecision struct {
	PendingShutdownExitThreadID string
	ShouldShutdownCurrentThread bool
	ShutdownTimeout             time.Duration
	Control                     AppRunControl
}

func HandleExitModeDecision(mode ExitMode, activeThreadID string, chatWidgetThreadID string) ExitModeDecision {
	decision := ExitModeDecision{
		Control: AppRunControl{Kind: AppRunControlExit, Reason: ExitReasonUserRequested},
	}
	if mode != ExitModeShutdownFirst {
		return decision
	}
	threadID := firstNonEmptyDispatch(activeThreadID, chatWidgetThreadID)
	if threadID != "" {
		decision.PendingShutdownExitThreadID = threadID
		decision.ShouldShutdownCurrentThread = true
		decision.ShutdownTimeout = ShutdownFirstExitTimeout
	}
	return decision
}

type CurrentThreadMutationAction string

const (
	CurrentThreadMutationArchive CurrentThreadMutationAction = "archive"
	CurrentThreadMutationDelete  CurrentThreadMutationAction = "delete"
)

type CurrentThreadMutationDecision struct {
	ThreadID string
	Allowed  bool
	Message  string
}

func CurrentThreadMutationPreflight(action CurrentThreadMutationAction, activeThreadID string, chatWidgetThreadID string, sideThreads map[string]bool) CurrentThreadMutationDecision {
	threadID := firstNonEmptyDispatch(activeThreadID, chatWidgetThreadID)
	if threadID == "" {
		return CurrentThreadMutationDecision{Message: "A thread must start before it can be " + currentThreadMutationPastTense(action) + "."}
	}
	if sideThreads != nil && sideThreads[threadID] {
		return CurrentThreadMutationDecision{ThreadID: threadID, Message: "'/" + string(action) + "' is unavailable in side conversations. Press Ctrl+C to return to the main thread first."}
	}
	return CurrentThreadMutationDecision{ThreadID: threadID, Allowed: true}
}

func currentThreadMutationPastTense(action CurrentThreadMutationAction) string {
	switch action {
	case CurrentThreadMutationDelete:
		return "deleted"
	default:
		return "archived"
	}
}

func firstNonEmptyDispatch(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
