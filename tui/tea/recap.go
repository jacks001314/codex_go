package tea

import (
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/appserver"
	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
	historycell "codex_go/tui/history_cell"
)

// RecapTrigger distinguishes a scheduled recap from an explicit `/recap`
// (Rust RecapTrigger).
type RecapTrigger int

const (
	// RecapTriggerAutomatic is a scheduled recap for an unfocused conversation.
	RecapTriggerAutomatic RecapTrigger = iota
	// RecapTriggerManual is an explicit `/recap`.
	RecapTriggerManual
)

// RecapThreadOptions carries the visible thread's identity into the temporary
// structured recap thread (Rust TemporaryStructuredThreadOptions).
type RecapThreadOptions struct {
	Model             string
	ModelProvider     string
	CWD               string
	PermissionProfile string
	// ThreadSource distinguishes the temporary feature thread (for example
	// "thread_title" in Rust #40495) from a user thread.
	ThreadSource string
	// Effort optionally overrides the temporary turn's reasoning effort.
	Effort string
}

// RecapGenerateFunc runs the temporary structured recap turn and returns the
// model's raw JSON response (Rust temporary_structured_request.rs). A nil hook
// leaves /recap unavailable for this runtime.
type RecapGenerateFunc func(threadID string, options RecapThreadOptions, prompt string, schema map[string]any) (string, error)

// RecapGeneratedMsg reports the outcome of a recap generation request.
type RecapGeneratedMsg struct {
	ThreadID       string
	Response       string
	Err            error
	Trigger        RecapTrigger
	TurnRevision   int
	CompletedTurns int
}

// recapCheckMsg fires when the automatic recap deadline elapses.
type recapCheckMsg struct{}

// applyRecapCommand implements the manual `/recap` flow (Rust
// request_recap with RecapTrigger::Manual).
func (m *Model) applyRecapCommand() bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if m.recapInFlight {
		m.addCommandFeedbackError(tuiapp.ManualRecapInProgressMessage)
		return nil
	}
	running := m.isUserTurnPendingOrRunning()
	messages := m.State.Messages
	if running {
		messages = tuiapp.CompletedRecapMessages(messages)
	}
	history := tuiapp.RecapHistory(messages)
	if strings.TrimSpace(history) == "" {
		message := tuiapp.ManualRecapEmptyHistoryMessage
		if running {
			message = tuiapp.ManualRecapRunningEmptyHistoryMessage
		}
		m.addCommandFeedbackError(message)
		return nil
	}
	if m.onGenerateRecap == nil {
		m.addCommandFeedbackError(tuiapp.ManualRecapFailureMessage)
		return nil
	}
	if !running {
		m.showRecapLoading()
	}
	return m.startRecapRequest(RecapTriggerManual, history)
}

// deferRecapFeedback holds a manual recap result until the active turn ends.
// The Rust app queues InsertHistoryCell asynchronously; Go defers the same
// feedback here so streamed assistant deltas keep appending to the live tail.
func (m *Model) deferRecapFeedback(msg RecapGeneratedMsg) {
	if m == nil {
		return
	}
	var message string
	isErr := msg.Err != nil
	if isErr {
		message = tuiapp.ManualRecapFailureMessage
	} else {
		summary, nextAction, ok := tuiapp.ParseRecap(msg.Response)
		if !ok {
			isErr = true
			message = tuiapp.ManualRecapFailureMessage
		} else {
			cell := styledRecapCell{historycell.NewThreadRecapHistoryCell(summary).WithNextAction(nextAction)}
			var hc historycell.HistoryCell = cell
			m.recapDeferredFeedback = &hc
			return
		}
	}
	if isErr && message != "" {
		var hc historycell.HistoryCell = historycell.NewErrorEvent(message)
		m.recapDeferredFeedback = &hc
	}
}

// flushDeferredRecapFeedback commits a held manual recap after the turn ends.
func (m *Model) flushDeferredRecapFeedback() {
	if m == nil || m.recapDeferredFeedback == nil {
		return
	}
	cell := *m.recapDeferredFeedback
	m.recapDeferredFeedback = nil
	if cell != nil {
		m.applyHistoryCell(cell)
	}
}

// startRecapRequest launches the temporary structured recap turn.
func (m *Model) startRecapRequest(trigger RecapTrigger, history string) bubbletea.Cmd {
	m.recapInFlight = true
	threadID := m.currentThreadID()
	options := RecapThreadOptions{
		Model:             strings.TrimSpace(m.State.Model),
		ModelProvider:     strings.TrimSpace(m.State.Provider),
		CWD:               strings.TrimSpace(m.State.CWD),
		PermissionProfile: strings.TrimSpace(m.pendingServerProfile),
	}
	prompt := tuiapp.RecapPrompt(history)
	schema := tuiapp.RecapOutputSchema()
	generate := m.onGenerateRecap
	turnRevision := m.recap.TurnRevision
	completedTurns := m.recap.CompletedTurns
	return func() bubbletea.Msg {
		response, err := generate(threadID, options, prompt, schema)
		return RecapGeneratedMsg{
			ThreadID:       threadID,
			Response:       response,
			Err:            err,
			Trigger:        trigger,
			TurnRevision:   turnRevision,
			CompletedTurns: completedTurns,
		}
	}
}

// applyRecapGeneratedMsg renders the generated recap or reports the manual
// failure message (Rust handle_generated_recap).
func (m *Model) applyRecapGeneratedMsg(msg RecapGeneratedMsg) bubbletea.Cmd {
	if m == nil || !m.recapInFlight {
		return nil
	}
	m.recapInFlight = false
	if msg.Trigger == RecapTriggerManual {
		m.clearRecapLoading()
	}
	// Rust #42101: a pending automatic result is discarded, not rendered or
	// retried, once the TUI opt-out is active.
	if msg.Trigger == RecapTriggerAutomatic && m.disableAutoRecap {
		return nil
	}
	if strings.TrimSpace(msg.ThreadID) != m.currentThreadID() {
		return nil
	}
	if msg.Trigger == RecapTriggerAutomatic &&
		(msg.TurnRevision != m.recap.TurnRevision || msg.CompletedTurns != m.recap.CompletedTurns) {
		return nil
	}
	// Rust #70205 manual recap snapshots stay valid after the turn finishes.
	// If the active turn is still streaming, hold the feedback until the turn
	// ends so the final answer is not split by an inserted cell.
	if m.isUserTurnPendingOrRunning() && msg.Trigger == RecapTriggerManual {
		m.deferRecapFeedback(msg)
		return nil
	}
	if msg.Err != nil {
		return m.failRecap(msg.Trigger, msg.TurnRevision)
	}
	summary, nextAction, ok := tuiapp.ParseRecap(msg.Response)
	if !ok {
		return m.failRecap(msg.Trigger, msg.TurnRevision)
	}
	m.recap.MarkRecapped(msg.CompletedTurns)
	m.applyHistoryCell(styledRecapCell{historycell.NewThreadRecapHistoryCell(summary).WithNextAction(nextAction)})
	return nil
}

// styledRecapCell paints the transcript text with Rust #46332's dimmed recap
// style while leaving the cell's plain projection untouched.
type styledRecapCell struct {
	historycell.ThreadRecapHistoryCell
}

func (c styledRecapCell) DisplayLines(width int) []string {
	return c.StyledDisplayLines(width)
}

// failRecap reports a manual failure or schedules one automatic retry per turn
// revision (Rust retry_or_report_recap_failure).
func (m *Model) failRecap(trigger RecapTrigger, turnRevision int) bubbletea.Cmd {
	if trigger == RecapTriggerManual {
		m.addCommandFeedbackError(tuiapp.ManualRecapFailureMessage)
		return nil
	}
	if m.disableAutoRecap || !m.recap.BeginRetry(turnRevision) {
		return nil
	}
	return bubbletea.Tick(tuiapp.RecapRetryDelay, func(time.Time) bubbletea.Msg { return recapCheckMsg{} })
}

// applyRecapCheck starts an automatic recap when the deadline has elapsed (Rust
// AppEvent::CheckRecap).
func (m *Model) applyRecapCheck(now time.Time) bubbletea.Cmd {
	if m == nil || m.disableAutoRecap || m.recapInFlight || m.onGenerateRecap == nil {
		return nil
	}
	if !m.recap.ShouldGenerate(now) {
		return nil
	}
	history := tuiapp.RecapHistory(m.State.Messages)
	if strings.TrimSpace(history) == "" {
		return nil
	}
	return m.startRecapRequest(RecapTriggerAutomatic, history)
}

// noteRecapTurnFinished records a terminal turn and reschedules the automatic
// recap check (Rust note_turn_finished + schedule_recap_check).
func (m *Model) noteRecapTurnFinished(status appserver.TurnStatus) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.recap.NoteTurnFinished(status, m.currentTime())
	return m.scheduleRecapCheck()
}

// noteRecapFocusLost anchors the unfocused recap window (Rust
// TerminalFocusLost + schedule_recap_check).
func (m *Model) noteRecapFocusLost() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.recap.NoteFocusLost(m.currentTime())
	return m.scheduleRecapCheck()
}

// noteRecapFocusGained clears the unfocused window so pending checks are inert
// (Rust TerminalFocusGained).
func (m *Model) noteRecapFocusGained() {
	if m == nil {
		return
	}
	m.recap.NoteFocusGained()
}

// seedRecapProgress resets and seeds the recap accounting for an attached
// thread (Rust seed_from_turns on resume/replacement).
func (m *Model) seedRecapProgress(completedTurns int) {
	if m == nil {
		return
	}
	now := m.currentTime()
	m.recap.ResetForNewThread(now)
	m.recap.SeedFromProgress(tuiapp.RecapProgress{CompletedTurns: completedTurns}, now)
}

// scheduleRecapCheck schedules the automatic recap deadline, if any (Rust
// schedule_recap_check). A stale tick is inert because it re-checks the
// deadline when it fires.
func (m *Model) scheduleRecapCheck() bubbletea.Cmd {
	if m == nil || m.disableAutoRecap {
		return nil
	}
	deadline, ok := m.recap.NextCheckDeadline()
	if !ok {
		return nil
	}
	delay := time.Until(deadline)
	if delay < 0 {
		delay = 0
	}
	return bubbletea.Tick(delay, func(time.Time) bubbletea.Msg { return recapCheckMsg{} })
}

// showRecapLoading appends the transient loading row and remembers its index so
// a later clear can remove it (Rust show_recap_loading).
func (m *Model) showRecapLoading() {
	if m == nil || m.State == nil {
		return
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	cell := historycell.NewThreadRecapLoadingCell()
	m.recapLoadingIndex = len(m.State.Messages)
	m.State.AddHistoryLines(cell.DisplayLines(width), cell.RawLines())
	m.refreshTranscript()
}

// clearRecapLoading removes the loading row if it is still present (Rust
// clear_recap_loading).
func (m *Model) clearRecapLoading() {
	if m == nil || m.State == nil || m.recapLoadingIndex < 0 {
		return
	}
	index := m.recapLoadingIndex
	m.recapLoadingIndex = -1
	if index >= len(m.State.Messages) || m.State.Messages[index].Role != codextui.RoleHistory {
		return
	}
	if !strings.Contains(m.State.Messages[index].Text, "Generating conversation recap") {
		return
	}
	m.State.Messages = append(m.State.Messages[:index], m.State.Messages[index+1:]...)
	m.State.BumpMessagesRevision()
	m.refreshTranscript()
}
