package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/review"
	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

const reviewBusyMessage = "'/review' is disabled while a task is in progress."

func (m *Model) hasComposerAttachments() bool {
	if m == nil {
		return false
	}
	for _, attachment := range m.attachments {
		if attachment.Kind == bottompane.AttachmentImage || attachment.Kind == bottompane.AttachmentRemoteImage {
			return true
		}
	}
	return false
}

func (m *Model) reviewBlockedDuringForegroundWork() bool {
	if m == nil {
		return false
	}
	if m.isUserTurnPendingOrRunning() {
		// Review instructions have no image field. Keep the draft intact.
		return m.hasComposerAttachments()
	}
	// Rust #70205: once no turn is pending or running, a new review preset
	// yields to queued follow-ups so it cannot jump ahead of them. Pending
	// steers belong to an active turn and are not follow-up messages.
	return len(m.queued) > 0 || len(m.rejectedSteers) > 0
}

// slashDispatchValidationBlocked mirrors Rust's dispatch-validation gate for
// commands whose busy state is more specific than available_during_task.
// Session switches (/new, /resume, /clear, /fork) may leave a started turn,
// but wait until a submission that has not received turn.started has settled.
func (m *Model) slashDispatchValidationBlocked(command codextui.Command) bool {
	if m == nil {
		return false
	}
	if command.SwitchesSession() {
		busy := m.isAgentTurnRunning() || m.reviewState.IsReviewMode
		return m.userTurnPendingStart || m.reviewState.IsReviewMode ||
			(busy && !m.isAgentTurnRunning())
	}
	switch command {
	case codextui.CommandReview:
		return m.reviewBlockedDuringForegroundWork()
	default:
		return false
	}
}

// showSlashCommandBusyError reports a command rejected by the active-task gate.
// slashCommandBlockedBeforeDraftConsumption combines the state-specific
// dispatch validation with the active-turn restriction on the bare /resume
// picker. The full-screen picker stops polling for approvals, while an inline
// /resume <id-or-name> can still leave a started turn.
func (m *Model) slashCommandBlockedBeforeDraftConsumption(invocation *codextui.CommandInvocation) bool {
	if m == nil || invocation == nil {
		return false
	}
	if invocation.Command.RequiresDispatchValidation() && m.slashDispatchValidationBlocked(invocation.Command) {
		return true
	}
	return invocation.Command == codextui.CommandResume &&
		strings.TrimSpace(invocation.Args) == "" && m.isAgentTurnRunning()
}

func (m *Model) showSlashCommandBusyError(name string) {
	if m == nil || m.State == nil {
		return
	}
	message := "'" + strings.TrimSpace(name) + "' is disabled while a task is in progress."
	m.State.AddHistoryLines([]string{message}, []string{message})
	m.notice = message
	m.refreshTranscript()
}

func (m *Model) showReviewBusyError() {
	if m == nil || m.State == nil {
		return
	}
	m.State.AddHistoryLines([]string{reviewBusyMessage}, []string{reviewBusyMessage})
	m.notice = reviewBusyMessage
	m.refreshTranscript()
}

func (m *Model) startReview(target chatwidget.ReviewTarget) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if m.reviewBlockedDuringForegroundWork() {
		m.showReviewBusyError()
		return nil
	}
	if m.onStartReviewCommand == nil && m.onStartReview == nil {
		m.applyHistoryCell(historycell.NewPlainHistoryCell([]string{"/review", "", "Review start requires app-server review/start.", reviewTargetSummary(target)}))
		m.notice = "Review"
		return nil
	}
	threadID := strings.TrimSpace(m.State.ThreadID)
	if threadID == "" {
		m.applyHistoryCell(historycell.NewErrorEvent("'/review' is unavailable before the session starts."))
		m.notice = "Review unavailable"
		return nil
	}
	delivery := "inline"
	params := review.StartParams{
		ThreadID: threadID,
		Target:   reviewAPITarget(target),
		Delivery: &delivery,
	}
	m.setStatus("running")
	m.notice = ""
	if m.onStartReviewCommand != nil {
		return m.onStartReviewCommand(params)
	}
	starter := m.onStartReview
	return func() bubbletea.Msg {
		response, err := starter(params)
		return ReviewStartResultMsg{Target: target, Response: response, Err: err}
	}
}

func (m *Model) applyReviewBranchPickerCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	reader := m.onReadReviewBranches
	if reader == nil {
		reader = localReviewBranches
	}
	cwd := m.reviewCWD()
	m.openSelectionViewModal(ModalKindReview, reviewLoadingView("Loading branches..."))
	return func() bubbletea.Msg {
		currentBranch, branches, err := reader(cwd)
		return ReviewBranchesResultMsg{CurrentBranch: currentBranch, Branches: branches, Err: err}
	}
}

func (m *Model) applyReviewCommitPickerCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	reader := m.onReadReviewCommits
	if reader == nil {
		reader = localReviewCommits
	}
	cwd := m.reviewCWD()
	m.openSelectionViewModal(ModalKindReview, reviewLoadingView("Loading commits..."))
	return func() bubbletea.Msg {
		entries, err := reader(cwd, 100)
		return ReviewCommitsResultMsg{Entries: entries, Err: err}
	}
}

func (m *Model) applyReviewStartResult(message ReviewStartResultMsg) {
	if m == nil {
		return
	}
	if message.Err != nil {
		m.setStatus("idle")
		m.applyHistoryCell(historycell.NewErrorEvent("Review: " + strings.TrimSpace(message.Err.Error())))
		m.notice = "Review failed"
		return
	}
	m.reviewTurnID = strings.TrimSpace(message.Response.Turn.ID)
	if !m.reviewState.IsReviewMode {
		apiTarget := reviewAPITarget(message.Target)
		m.enterReviewMode(review.UserFacingHintForTarget(apiTarget.ToTarget()))
	}
	m.notice = ""
}

func (m *Model) enterReviewMode(hint string) {
	if m == nil || m.State == nil || m.reviewState.IsReviewMode {
		return
	}
	window := (*int64)(nil)
	if m.State.ModelContextWindow != nil {
		value := *m.State.ModelContextWindow
		window = &value
	}
	m.reviewTokenSnapshot = &reviewTokenSnapshot{
		Total:         m.State.TotalTokenUsage,
		Last:          m.State.LastTokenUsage,
		ContextWindow: window,
	}
	m.reviewState.EnterReviewMode(nil)
	m.setStatus("running")
	hint = strings.TrimSpace(hint)
	if hint == "" {
		hint = "current changes"
	}
	m.applyHistoryCell(historycell.NewReviewStatusLine(">> Code review started: " + hint + " <<"))
	m.notice = ""
}

func (m *Model) exitReviewMode() {
	if m == nil || m.State == nil || !m.reviewState.IsReviewMode {
		return
	}
	m.reviewState.ExitReviewMode()
	if snapshot := m.reviewTokenSnapshot; snapshot != nil {
		m.State.TotalTokenUsage = snapshot.Total
		m.State.LastTokenUsage = snapshot.Last
		if snapshot.ContextWindow == nil {
			m.State.ModelContextWindow = nil
		} else {
			value := *snapshot.ContextWindow
			m.State.ModelContextWindow = &value
		}
	}
	m.reviewTokenSnapshot = nil
	m.reviewTurnID = ""
	m.applyHistoryCell(historycell.NewReviewStatusLine("<< Code review finished >>"))
	m.notice = ""
}

func (m *Model) resetReviewModeState() {
	if m == nil {
		return
	}
	m.reviewState.ResetForThreadChange()
	m.reviewTokenSnapshot = nil
	m.reviewTurnID = ""
}

func (m *Model) applyReviewBranchesResult(message ReviewBranchesResultMsg) {
	if m == nil {
		return
	}
	if message.Err != nil {
		m.openSelectionViewModal(ModalKindReview, reviewErrorView("Review branches: "+strings.TrimSpace(message.Err.Error())))
		return
	}
	m.openSelectionViewModal(ModalKindReview, chatwidget.NewReviewBranchPickerView(message.CurrentBranch, message.Branches))
}

func (m *Model) applyReviewCommitsResult(message ReviewCommitsResultMsg) {
	if m == nil {
		return
	}
	if message.Err != nil {
		m.openSelectionViewModal(ModalKindReview, reviewErrorView("Review commits: "+strings.TrimSpace(message.Err.Error())))
		return
	}
	m.openSelectionViewModal(ModalKindReview, chatwidget.NewReviewCommitPickerView(message.Entries))
}

func reviewAPITarget(target chatwidget.ReviewTarget) review.APITarget {
	switch target.Kind {
	case chatwidget.ReviewTargetBaseBranch:
		return review.APITarget{Type: "baseBranch", Branch: target.Branch}
	case chatwidget.ReviewTargetCommit:
		return review.APITarget{Type: "commit", SHA: target.SHA, Title: stringPtrReviewExact(target.Title)}
	case chatwidget.ReviewTargetCustom:
		return review.APITarget{Type: "custom", Instructions: strings.TrimSpace(target.Instructions)}
	default:
		return review.APITarget{Type: "uncommittedChanges"}
	}
}

func (m *Model) reviewCWD() string {
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m.sessionCWD)
}

func localReviewBranches(cwd string) (string, []string, error) {
	return review.LocalBranches(cwd)
}

func localReviewCommits(cwd string, limit int) ([]chatwidget.ReviewCommitEntry, error) {
	entries, err := review.RecentCommits(cwd, limit)
	if err != nil {
		return nil, err
	}
	out := make([]chatwidget.ReviewCommitEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, chatwidget.ReviewCommitEntry{Subject: entry.Subject, SHA: entry.SHA})
	}
	return out, nil
}

func reviewLoadingView(subtitle string) chatwidget.SelectionView {
	return chatwidget.SelectionView{
		ViewID:      chatwidget.ReviewPopupViewID,
		Title:       "Review",
		Subtitle:    subtitle,
		AllowCancel: true,
		Items: []chatwidget.SelectionItem{{
			Name:     "Loading...",
			Disabled: true,
		}},
	}
}

func reviewErrorView(message string) chatwidget.SelectionView {
	return chatwidget.SelectionView{
		ViewID:      chatwidget.ReviewPopupViewID,
		Title:       "Review",
		Subtitle:    strings.TrimSpace(message),
		AllowCancel: true,
		Items: []chatwidget.SelectionItem{{
			Name:            "Close",
			DismissOnSelect: true,
		}},
	}
}

func reviewTargetSummary(target chatwidget.ReviewTarget) string {
	switch target.Kind {
	case chatwidget.ReviewTargetBaseBranch:
		return "target: base branch " + strings.TrimSpace(target.Branch)
	case chatwidget.ReviewTargetCommit:
		if title := strings.TrimSpace(target.Title); title != "" {
			return "target: commit " + strings.TrimSpace(target.SHA) + " (" + title + ")"
		}
		return "target: commit " + strings.TrimSpace(target.SHA)
	case chatwidget.ReviewTargetCustom:
		return "target: custom instructions"
	default:
		return "target: uncommitted changes"
	}
}

func stringPtrReviewExact(value string) *string {
	return &value
}
