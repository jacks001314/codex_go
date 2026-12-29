package tea

import (
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	historycell "codex_go/tui/history_cell"
)

func (m *Model) applyResumeCommand(args string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	query := strings.TrimSpace(args)
	if query == "" {
		if m.isAgentTurnRunning() {
			m.addErrorHistoryMessage("'/resume' is disabled while a task is in progress.")
			return nil
		}
		return m.openSessionPicker(codextui.SessionPickerResume)
	}
	if _, ok, ambiguous := m.findSessionByIDOrName(query); ok || ambiguous {
		return m.applyResumeQueryResult(query)
	}
	// Rust resolves `/resume <id-or-name>` through the backend
	// (`AppEvent::ResumeSessionByIdOrName` -> lookup_session_target_with_app_server)
	// instead of a startup snapshot, so the first listing may still be in
	// flight when the command runs.
	if m.onListSessionPickerItems == nil {
		return m.applyResumeQueryResult(query)
	}
	list := m.onListSessionPickerItems
	return func() bubbletea.Msg {
		// Rust named_session_lookup::lookup walks the active collection and
		// then the archived one, paging until each cursor is exhausted, so a
		// label resolves even when it is older than the first page.
		var items []codextui.SessionSummary
		notice := ""
		for _, archivedValue := range []bool{false, true} {
			archived := archivedValue
			cursor := ""
			for page := 0; page < sessionResumeLookupMaxPages; page++ {
				scope := codextui.SessionPickerScope{
					All:      true,
					Archived: &archived,
					Limit:    sessionResumeLookupPageSize,
				}
				pageItems, next, pageNotice, err := list(scope, cursor)
				if err != nil {
					return SessionResumeLookupMsg{Query: query, Items: items, Err: err}
				}
				if strings.TrimSpace(pageNotice) != "" {
					notice = strings.TrimSpace(pageNotice)
				}
				items = append(items, pageItems...)
				next = strings.TrimSpace(next)
				if next == "" || next == cursor {
					break
				}
				cursor = next
			}
		}
		return SessionResumeLookupMsg{Query: query, Items: items, Notice: notice}
	}
}

const (
	// sessionResumeLookupPageSize mirrors Rust's thread/list limit while
	// resolving `/resume <name>` (named_session_lookup.rs).
	sessionResumeLookupPageSize = 100
	// sessionResumeLookupMaxPages bounds a lookup against a backend that never
	// exhausts its cursor.
	sessionResumeLookupMaxPages = 100
)

// applyResumeQueryResult resumes a unique id-or-name match, prefills the picker
// when the name is ambiguous, and reports a miss otherwise.
func (m *Model) applyResumeQueryResult(query string) bubbletea.Cmd {
	item, ok, ambiguous := m.findSessionByIDOrName(query)
	if ambiguous {
		m.notice = "Multiple saved chats match '" + query + "'."
		cmd := m.openSessionPicker(codextui.SessionPickerResume)
		if m.modal != nil && m.modal.sessionPicker != nil {
			m.modal.sessionPicker.Query = query
			m.modal.sessionPicker.SelectFirst()
		}
		return cmd
	}
	if !ok {
		message := "No saved chat found matching '" + query + "'."
		m.notice = message
		m.addHistoryCell(historycell.NewErrorEvent(message))
		m.refreshTranscript()
		return nil
	}
	selection := codextui.SessionSelection{
		Kind: codextui.SessionSelectionResume,
		Target: codextui.SessionTarget{
			BackendID: m.backendID,
			Path:      item.Path,
			ThreadID:  item.ThreadID,
			CWD:       item.CWD,
		},
	}
	decision, notice, _ := m.applySessionSelection(selection)
	if strings.TrimSpace(notice) != "" {
		m.notice = notice
	}
	m.refreshTranscript()
	if decision == nil {
		if strings.TrimSpace(notice) != "" {
			m.addHistoryCell(historycell.NewErrorEvent(strings.TrimSpace(notice)))
			m.refreshTranscript()
		}
		return nil
	}
	if m.onModalResponse != nil {
		return m.onModalResponse(ModalResponse{
			ID:          "session-picker-resume",
			Kind:        ModalKindPicker,
			OptionID:    firstNonEmpty(item.ThreadID, item.Path),
			OptionLabel: item.DisplayTitle(),
			Picker:      decision,
		})
	}
	return nil
}

func (m *Model) findSessionByIDOrName(query string) (codextui.SessionSummary, bool, bool) {
	if m == nil {
		return codextui.SessionSummary{}, false, false
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return codextui.SessionSummary{}, false, false
	}
	lower := strings.ToLower(query)
	var exact []codextui.SessionSummary
	var prefix []codextui.SessionSummary
	for _, item := range m.sessionItems {
		fields := sessionLookupFields(item)
		for _, field := range fields {
			fieldLower := strings.ToLower(strings.TrimSpace(field))
			if fieldLower == "" {
				continue
			}
			if fieldLower == lower {
				exact = append(exact, item)
				break
			}
			if strings.HasPrefix(fieldLower, lower) {
				prefix = append(prefix, item)
				break
			}
		}
	}
	if len(exact) == 1 {
		return exact[0], true, false
	}
	if len(exact) > 1 {
		return codextui.SessionSummary{}, false, true
	}
	if len(prefix) == 1 {
		return prefix[0], true, false
	}
	if len(prefix) > 1 {
		return codextui.SessionSummary{}, false, true
	}
	return codextui.SessionSummary{}, false, false
}

func sessionLookupFields(item codextui.SessionSummary) []string {
	fields := []string{
		item.ThreadID,
		item.Title,
		item.Path,
	}
	if base := filepath.Base(strings.TrimSpace(item.Path)); base != "." && base != "" {
		fields = append(fields, base)
	}
	return fields
}

func (m *Model) openSessionPicker(action codextui.SessionPickerAction) bubbletea.Cmd {
	picker := codextui.NewSessionPickerStateForBackend(
		m.backendID,
		action,
		m.sessionItems,
		m.sessionCWD,
	)
	if picker == nil {
		// Rust #42419: a picker that cannot open reports its failure inside the
		// command center instead of silently staying on the task list.
		if m.agentsOverview != nil {
			m.addSessionPickerError("Failed to open session picker: no saved sessions are available.")
			return nil
		}
		m.notice = "No sessions available."
		return nil
	}
	picker.CloudBackends = m.cloudBackends
	picker.ThemeID = m.tuiTheme
	picker.Density = m.sessionPickerDensity
	picker.UseThemeColors = m.statusLineUseColors
	pickerID := "session-picker-" + string(action)
	visible := picker.VisibleItems()
	if len(visible) == 0 {
		if m.onListSessionPickerItems == nil {
			m.notice = "No sessions available to " + action.Label() + "."
			return nil
		}
		// Rust #58280: the live backend listing may still find sessions even
		// though the startup snapshot was empty.
		picker.Loading = true
	}
	modalOptions := make([]ModalOption, 0, len(visible))
	for i, item := range visible {
		modalOptions = append(modalOptions, ModalOption{
			ID:          firstNonEmpty(item.ThreadID, item.Path),
			Label:       sessionPickerLabel(item),
			Description: sessionPickerDescription(item),
			Shortcut:    modelPickerShortcut(i),
		})
	}
	m.openModal(ModalRequestMsg{
		ID:      pickerID,
		Kind:    ModalKindPicker,
		Title:   action.Title(),
		Body:    "Choose a session to " + action.Label() + ".",
		Options: modalOptions,
	})
	if m.modal != nil {
		m.modal.sessionPicker = picker
		m.modal.sessionPickerNotice = strings.TrimSpace(m.sessionPickerLoadNotice)
		m.modal.selected = picker.Selected
	}
	var cmds []bubbletea.Cmd
	if refresh := m.sessionPickerRefreshCmd(pickerID, picker); refresh != nil {
		cmds = append(cmds, refresh)
	}
	// Rust computes local_repo_filter_available on a blocking worker after the
	// picker paints (resume_picker.rs spawn_blocking), so linked-checkout
	// discovery never stalls the first frame.
	if repo := m.sessionPickerRepoFilterCmd(pickerID); repo != nil {
		cmds = append(cmds, repo)
	}
	if m.noAltScreen {
		return bubbletea.Batch(cmds...)
	}
	m.sessionPickerAltScreen = true
	return bubbletea.Batch(cmds...)
}

// addSessionPickerError mirrors Rust App::add_session_picker_error (#42419):
// while the command center is open the failure shows a dismissal view titled
// "Unable to resume session", and the message is also recorded as an error so
// the reason survives leaving the command center.
func (m *Model) addSessionPickerError(message string) {
	if m == nil {
		return
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "unknown error"
	}
	if m.agentsOverview != nil {
		m.openModal(ModalRequestMsg{
			ID:    "session-picker-error",
			Kind:  ModalKindPicker,
			Title: "Unable to resume session",
			Body:  message,
			Options: []ModalOption{{
				ID:    "return",
				Label: "Return to command center",
			}},
		})
	}
	m.addErrorHistoryMessage(message)
	m.refreshTranscript()
}

// applyResumePickerSelection mirrors Rust App::apply_resume_picker_selection
// (#42419). Switching tasks keeps the current composer draft in the per-thread
// input state, restores the resumed task's draft, and returns to the
// conversation when the resumed task already has a turn in flight. A cancelled
// picker never reaches this path, so the command center keeps its state.
func (m *Model) applyResumePickerSelection(selection codextui.SessionSelection) (*PickerDecision, string, bool) {
	if m == nil {
		return nil, "", true
	}
	if selection.Kind != codextui.SessionSelectionResume {
		// Rust refreshes in-memory configuration for the non-resume selections
		// and ignores Fork; the shared selection path already does that.
		return m.applySessionSelection(selection)
	}
	target := strings.TrimSpace(selection.Target.ThreadID)
	if m.currentThreadArchivePending(target) {
		// Rust resume_preparation.rs: a task that is still being archived
		// cannot be resumed or attached again.
		m.notice = "This task is still being archived."
		return nil, m.notice, false
	}
	current := ""
	if m.State != nil {
		current = strings.TrimSpace(m.State.ThreadID)
	}
	switching := target != "" && target != current
	if switching {
		// Rust stores the current widget's input state before the switch so a
		// later return to this task restores what was being composed.
		m.captureAgentsOverviewDraft(current)
	}
	decision, notice, complete := m.applySessionSelection(selection)
	if !complete || decision == nil {
		// Resume failures stay inside the command-center flow: the caller shows
		// the notice and the task list is untouched.
		return decision, notice, complete
	}
	attached := ""
	if m.State != nil {
		attached = strings.TrimSpace(m.State.ThreadID)
	}
	if switching && attached != "" && attached == target {
		m.restoreAgentsOverviewResumeDraft(target)
	}
	m.maybeCloseAgentsOverviewAfterResume(attached)
	return decision, notice, complete
}

// restoreAgentsOverviewResumeDraft installs the destination task's saved draft
// after a command-center resume (Rust #42419).
func (m *Model) restoreAgentsOverviewResumeDraft(target string) {
	if m == nil {
		return
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	if draft, ok := m.agentsOverviewDrafts[target]; ok {
		if mode, exists := m.agentsOverviewDraftShellModes[target]; exists {
			m.setComposerPromptWithMode(draft, mode)
		} else {
			m.setComposerPrompt(draft)
		}
		delete(m.agentsOverviewDraftShellModes, target)
		delete(m.agentsOverviewDrafts, target)
		return
	}
	// Rust builds a fresh chat widget when the task has no saved input state,
	// so the composer starts empty instead of carrying the previous draft.
	m.resetComposer()
}

// maybeCloseAgentsOverviewAfterResume keeps the command center open for an idle
// task and returns to the conversation when the resumed task is running.
func (m *Model) maybeCloseAgentsOverviewAfterResume(attached string) {
	if m == nil || m.agentsOverview == nil {
		return
	}
	attached = strings.TrimSpace(attached)
	if attached == "" || !m.isTaskRunning() {
		return
	}
	// Rust sets ViewCompletion::Accepted and redraws when the resumed task has
	// a turn in flight; an idle task keeps the command center open.
	m.agentsOverview.Completion = agentsoverview.CompletionAccepted
	m.closeAgentsOverview()
}

func (m *Model) openSessionActionConfirmation(selection codextui.SessionSelection) {
	action := string(selection.Kind)
	target := strings.TrimSpace(selection.Target.DisplayLabel())
	if target == "" {
		target = "selected session"
	}
	title := "Confirm session " + action
	body := "This will " + action + " " + target + "."
	if selection.Kind == codextui.SessionSelectionDelete {
		body += "\nThis cannot be undone."
	}
	copied := selection
	m.replaceModal(&modalState{
		id:            "session-action-" + action,
		kind:          ModalKindPicker,
		title:         title,
		body:          body,
		sessionAction: &copied,
		options: []ModalOption{
			{ID: "confirm", Label: titleCaseASCII(action), Description: target, Shortcut: "y"},
			{ID: "cancel", Label: "Cancel", Shortcut: "n"},
		},
	})
	m.notice = ""
}

func (m *Model) openCurrentSessionActionConfirmation(kind codextui.SessionSelectionKind) {
	if m == nil || m.State == nil {
		return
	}
	selection := codextui.SessionSelection{
		Kind: kind,
		Target: codextui.SessionTarget{
			BackendID: m.backendID,
			ThreadID:  strings.TrimSpace(m.State.ThreadID),
		},
	}
	title := "Archive this session?"
	// Rust #44337 removed the exit promise: a shared or remote session returns
	// to the command center, while only an embedded session without dashboard
	// actions still exits after the archive request.
	body := "Are you sure? This will archive the current session"
	confirmLabel := "Yes, archive"
	confirmDescription := "Archive this session now"
	// Rust #50764 (codex-rs/tui/src/chatwidget/slash_dispatch.rs):
	// /archive stays available while a turn is running, and the confirmation warns
	// that archiving stops the current turn. Cancelling leaves the turn running.
	if kind == codextui.SessionSelectionArchive && m.isTaskRunning() {
		body = "This will stop the current turn and archive the session."
	}
	if kind == codextui.SessionSelectionDelete {
		title = "Delete this session?"
		running := m.isUserTurnPendingOrRunning()
		if running {
			body = "Stops the current turn and deletes this session, subagents and saved side chats. Cannot be undone."
		} else {
			body = "Also deletes subagents and saved side chats. Cannot be undone."
		}
		confirmLabel = "Yes, delete and exit"
		confirmDescription = "Permanently delete this session now"
		if m.sharedServerCommandCenterAvailable() {
			confirmLabel = "Yes, delete and return to command center"
		}
	}
	m.replaceModal(&modalState{
		id:                     "current-session-action-" + string(kind),
		kind:                   ModalKindPicker,
		title:                  title,
		body:                   body,
		sessionAction:          &selection,
		exitAfterSessionAction: true,
		options: []ModalOption{
			{ID: "cancel", Label: "No, keep this session", Description: "Return to the current session"},
			{ID: "confirm", Label: confirmLabel, Description: confirmDescription, RequireConfirmation: m.isUserTurnPendingOrRunning()},
		},
	})
	m.notice = ""
}

// openCurrentSessionLogoutConfirmation mirrors Rust #70205's running-turn
// logout confirmation. Logging out exits Codex and may stop the current turn.
func (m *Model) openCurrentSessionLogoutConfirmation() {
	if m == nil || m.State == nil {
		return
	}
	selection := codextui.SessionSelection{
		Kind: codextui.SessionSelectionExit,
		Target: codextui.SessionTarget{
			BackendID: m.backendID,
			ThreadID:  strings.TrimSpace(m.State.ThreadID),
		},
	}
	m.replaceModal(&modalState{
		id:                     "current-session-action-logout",
		kind:                   ModalKindPicker,
		title:                  "Log out of Codex?",
		body:                   "This will exit Codex and may stop the current turn.",
		sessionAction:          &selection,
		sessionActionCommand:   codextui.CommandLogout,
		exitAfterSessionAction: true,
		options: []ModalOption{
			{ID: "cancel", Label: "No, stay signed in", Description: "Return to the current session"},
			{ID: "confirm", Label: "Yes, log out", Description: "Sign out and exit Codex", RequireConfirmation: true},
		},
	})
	m.notice = ""
}

func (m *Model) sharedServerCommandCenterAvailable() bool {
	return m != nil && m.commandCenterAvailable()
}

// movePendingSteersToFork carries uncommitted steers from a locked thread onto
// its fork (Rust #47185 restores pending_steers with the rest of the thread
// input state). switchThreadID parks them under the source thread; a copy there
// would steer the source conversation if the user navigated back, so the parked
// entry is dropped.
func (m *Model) movePendingSteersToFork(sourceThreadID string, forkThreadID string, steers []pendingSteerSubmission) {
	if m == nil || len(steers) == 0 {
		return
	}
	sourceThreadID = strings.TrimSpace(sourceThreadID)
	forkThreadID = strings.TrimSpace(firstNonEmpty(forkThreadID, m.currentThreadID()))
	if sourceThreadID == "" || forkThreadID == "" || sourceThreadID == forkThreadID {
		return
	}
	delete(m.threadPendingSteers, sourceThreadID)
	if strings.TrimSpace(m.currentThreadID()) != forkThreadID {
		return
	}
	m.pendingSteers = append(m.pendingSteers, steers...)
	m.pendingSteersThreadID = forkThreadID
}

// forkInProgressNotice is the progress line every fork surface shows while the
// thread/fork request is in flight (Rust #47185 paints it before sending).
const forkInProgressNotice = "Forking conversation\u2026"

// forkOrigin records which surface started a fork. The shared completion path
// restores that surface (locked view, session picker, command center, checkout
// picker) once the RPC returns, instead of every caller blocking on it.
type forkOrigin int

const (
	// forkOriginLocked is the read-only/external-writer conversation view.
	forkOriginLocked forkOrigin = iota
	// forkOriginWorktree is `/fork`, the /worktree checkout picker and the
	// side-conversation-free "current checkout" choice.
	forkOriginWorktree
	// forkOriginPicker is a fork row chosen inside the session picker.
	forkOriginPicker
	// forkOriginAgentsOverview is the f action in the command center.
	forkOriginAgentsOverview
	// forkOriginUnarchive retries a fork after the archived-session prompt.
	forkOriginUnarchive
)

// forkCurrentSessionMsg carries the result of a fork that ran off the update
// loop (Rust #47185 spawns the fork and repaints "Forking conversation…" while
// it is pending). Every interactive fork path uses this message so no surface
// runs thread/fork inside a key handler.
type forkCurrentSessionMsg struct {
	selection        codextui.SessionSelection
	sourceThreadID   string
	retained         *composerInputState
	retainedSteers   []pendingSteerSubmission
	origin           forkOrigin
	responseID       string
	responseOptionID string
	summary          *codextui.SessionSummary
	err              error
}

// beginForkCommand runs the captured thread/fork request on its own goroutine
// and returns the Cmd that delivers the result back to the update loop. The
// caller must already have painted its progress state and set forkInProgress;
// the pending fork owns the keyboard (Update drops KeyMsg while it is set), so
// a repeated shortcut cannot issue a second thread/fork.
func (m *Model) beginForkCommand(msg forkCurrentSessionMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	action := m.onSessionAction
	return func() bubbletea.Msg {
		// The Cmd runs on its own goroutine and only reads captured values; it
		// never touches m, so quitting or switching threads mid-flight cannot
		// race with (or mutate) a torn-down model.
		if action == nil {
			return msg
		}
		msg.summary, msg.err = action(msg.selection)
		return msg
	}
}

// applyForkCurrentSession forks the active conversation. Both the locked view
// (f/F) and the interactive `/fork`/worktree paths funnel through here so the
// RPC always runs off the update loop: the progress line is painted first and
// the result arrives as forkCurrentSessionMsg.
func (m *Model) applyForkCurrentSession(name string) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	// Rust #47185: a pending fork blocks another fork request.
	if m.forkInProgress {
		return nil
	}
	// Rust #43340: a pending named-profile selection blocks forking so the new
	// thread cannot be created with the previous permissions.
	if strings.TrimSpace(m.pendingServerProfile) != "" {
		m.addErrorHistoryMessage("Wait for permissions to update before forking.")
		m.refreshTranscript()
		return nil
	}
	// Rust #47185: forking from the locked conversation keeps its local draft
	// and never takes the source lease.
	fromLocked := m.externalWriterView()
	retained := (*composerInputState)(nil)
	// Rust #47185 restores the locked thread's whole ThreadInputState, which
	// carries steer submissions that had not committed yet
	// (chatwidget/user_messages.rs:157 pending_steers). Go parks those under the
	// source thread when the fork switches threads, so they are captured here and
	// moved onto the fork afterwards.
	retainedSteers := []pendingSteerSubmission(nil)
	if fromLocked {
		retained = m.readOnlyDraft
		if retained == nil {
			retained = m.captureComposerInputState()
		}
		m.readOnlyDraft = nil
		retainedSteers = append(retainedSteers, m.pendingSteers...)
	}
	selection := codextui.SessionSelection{
		Kind: codextui.SessionSelectionFork,
		Target: codextui.SessionTarget{
			BackendID: m.backendID,
			ThreadID:  strings.TrimSpace(m.State.ThreadID),
		},
		Name: strings.TrimSpace(name),
	}
	msg := forkCurrentSessionMsg{
		selection:        selection,
		sourceThreadID:   selection.Target.ThreadID,
		retained:         retained,
		retainedSteers:   retainedSteers,
		origin:           forkOriginWorktree,
		responseID:       "fork-current-session",
		responseOptionID: selection.Target.ThreadID,
	}
	if fromLocked {
		msg.origin = forkOriginLocked
	}
	// Render the progress state before the request leaves: the locked view
	// replaces its notice card, every other surface shows the footer notice, so
	// the key press is acknowledged within one frame instead of after the RPC.
	m.forkInProgress = true
	if !fromLocked {
		m.notice = forkInProgressNotice
	}
	m.refreshTranscript()
	return m.beginForkCommand(msg)
}

// applyForkCurrentSessionResult finishes a fork that ran off the update loop.
// The locked view moves its draft (plus pending steers) onto the fork and stays
// locked on failure; the other surfaces drop their progress state and report
// the outcome through the same notice/modal-response path as before.
func (m *Model) applyForkCurrentSessionResult(msg forkCurrentSessionMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.forkInProgress = false
	locked := msg.origin == forkOriginLocked
	if msg.origin == forkOriginAgentsOverview {
		m.agentsOverviewBusy = false
	}
	if locked || msg.origin == forkOriginAgentsOverview {
		// Rust #63193: fork shortcuts from these surfaces discard buffered
		// typeahead before the resulting view accepts input.
		m.armThreadTransitionGuard()
	}
	restoreFailure := func() {
		if locked {
			// Rust #47185: a failed fork keeps the locked view and its draft.
			m.readOnlyDraft = msg.retained
		}
		m.refreshTranscript()
	}
	if msg.err != nil {
		text := strings.TrimSpace(msg.err.Error())
		// Rust session_start.rs: forking an archived conversation prompts too.
		if _, ok := archivedSessionGuidanceForThread(msg.err, msg.sourceThreadID); ok &&
			m.openUnarchivePrompt(msg.sourceThreadID, "fork", msg.selection) {
			if locked {
				m.readOnlyDraft = msg.retained
			}
			m.refreshTranscript()
			return nil
		}
		if msg.origin == forkOriginAgentsOverview {
			m.agentsOverviewNotice = text
			restoreFailure()
			return nil
		}
		m.notice = text
		m.addErrorHistoryMessage(text)
		restoreFailure()
		return nil
	}
	decision, notice, _ := m.applyForkSummary(msg.selection, msg.summary)
	if strings.TrimSpace(notice) != "" {
		m.notice = strings.TrimSpace(notice)
	}
	if decision == nil {
		if msg.origin == forkOriginAgentsOverview {
			m.agentsOverviewNotice = strings.TrimSpace(m.notice)
		} else {
			m.addErrorHistoryMessage(m.notice)
		}
		restoreFailure()
		return nil
	}
	switch msg.origin {
	case forkOriginLocked:
		// Rust #47185: the fork is editable, so the locked notice goes away and
		// the local draft continues in the new conversation.
		m.setReadOnlyThread(false)
		m.restoreComposerInputState(msg.retained, true)
		m.movePendingSteersToFork(msg.sourceThreadID, decision.Value, msg.retainedSteers)
		// A locked-view fork explicitly moves unsent input to the editable
		// conversation; ordinary resume keeps it with its original owner.
		if m.currentThreadID() == decision.Value {
			m.restoreQueuedThreadInput(msg.sourceThreadID)
		}
		m.notice = "Fork created. You can continue here."
	case forkOriginAgentsOverview:
		// The command center hands the new session back to the shell.
		m.closeAgentsOverview()
	}
	m.refreshTranscript()
	if m.onModalResponse == nil || strings.TrimSpace(msg.responseID) == "" {
		return nil
	}
	optionID := msg.responseOptionID
	if msg.origin == forkOriginUnarchive {
		optionID = decision.Value
	}
	return m.onModalResponse(ModalResponse{
		ID:       msg.responseID,
		Kind:     ModalKindPicker,
		OptionID: optionID,
		Picker:   decision,
	})
}

// applyForkSummary applies a completed thread/fork response: naming, picker
// bookkeeping, the thread switch and the task-tool capability inheritance
// shared by the synchronous (unlocked) and asynchronous (locked) fork paths.
func (m *Model) applyForkSummary(selection codextui.SessionSelection, summary *codextui.SessionSummary) (*PickerDecision, string, bool) {
	threadID := strings.TrimSpace(selection.Target.ThreadID)
	decision := &PickerDecision{Kind: string(selection.Kind), Value: threadID}
	if summary != nil && strings.TrimSpace(summary.ThreadID) != "" {
		m.invalidateAppsScope()
		if name := strings.TrimSpace(selection.Name); name != "" {
			if m.onRenameThread == nil {
				m.addErrorHistoryMessage("Failed to name the forked session: rename runtime is unavailable")
			} else if err := m.onRenameThread(summary.ThreadID, name); err != nil {
				m.addErrorHistoryMessage("Failed to name the forked session: " + strings.TrimSpace(err.Error()))
			} else {
				summary.Title = name
			}
		}
		m.upsertSessionItem(*summary)
		m.noteThreadHandoff(m.currentThreadID(), summary.ThreadID)
		m.deactivateSideConversation()
		m.switchThreadID(summary.ThreadID)
		m.insertThreadLineage(summary)
		m.inheritTaskToolCapability(threadID, summary.ThreadID)
		decision.Value = summary.ThreadID
		return decision, "Forked session " + summary.ThreadID, true
	}
	return decision, "Fork selected: " + selection.Target.DisplayLabel(), true
}

func (m *Model) applySessionSelection(selection codextui.SessionSelection) (*PickerDecision, string, bool) {
	threadID := strings.TrimSpace(selection.Target.ThreadID)
	decision := &PickerDecision{Kind: string(selection.Kind), Value: threadID}
	currentThreadID := ""
	if m != nil && m.State != nil {
		currentThreadID = strings.TrimSpace(m.State.ThreadID)
	}
	if threadID != "" && threadID != currentThreadID && m.rejectPendingPermissionRootSwitch("") {
		return nil, "", true
	}
	switch selection.Kind {
	case codextui.SessionSelectionResume:
		if threadID == "" {
			return decision, "Resume failed: missing thread id", true
		}
		if m.currentThreadArchivePending(threadID) {
			return nil, "This task is still being archived.", true
		}
		// Rust #58457: a selection owned by another backend is resumed through
		// that owner; only a same-backend selection takes the local path.
		owner := m.selectionBackend(selection.Target)
		if !owner.IsZero() && owner != m.backendID {
			return m.applyBackendSwitchSelection(selection, owner, decision)
		}
		if !owner.IsZero() {
			// Recorded ownership is authoritative over a stale listing stamp, so
			// the resume handler accepts the thread it already serves.
			selection.Target.BackendID = owner
		}
		if m.onResumeSession != nil {
			resolved, needsPrompt, resolveNotice := m.resolveResumeSelectionCWD(selection)
			if strings.TrimSpace(resolveNotice) != "" {
				return nil, resolveNotice, true
			}
			if needsPrompt {
				if m.isAgentTurnRunning() && threadID != currentThreadID {
					// A later retry runs against the source turn's fresh CWD prompt.
					m.modal = nil
					m.queueDeferredResume(threadID)
					return nil, "", false
				}
				m.openResumeCWDPromptForSelection(resolved)
				return nil, "", false
			}
			selection = resolved
			response, err := m.onResumeSession(selection)
			if err != nil {
				// Rust session_start.rs: an archived conversation is offered for
				// unarchiving and retried instead of failing the resume.
				if _, ok := archivedSessionGuidanceForThread(err, threadID); ok && m.openUnarchivePrompt(threadID, "resume", selection) {
					return nil, "", false
				}
				message := strings.TrimSpace(err.Error())
				if message == "" {
					message = "unknown error"
				}
				return nil, "Resume failed: " + message, true
			}
			if response.Summary != nil {
				m.upsertSessionItem(*response.Summary)
				if strings.TrimSpace(response.Summary.ThreadID) != "" {
					decision.Value = strings.TrimSpace(response.Summary.ThreadID)
				}
			}
			resolvedCWD := selection.ResumeCWD
			// A session-directory choice should prefer the handler's freshly
			// read summary over a possibly stale picker row. An explicit
			// Current choice stays authoritative.
			if response.Summary != nil &&
				strings.TrimSpace(selection.Target.CWD) != "" &&
				sameResumeCWD(selection.ResumeCWD, selection.Target.CWD) {
				if summaryCWD := strings.TrimSpace(response.Summary.CWD); summaryCWD != "" {
					resolvedCWD = summaryCWD
				}
			}
			m.applyResumeResponseWithResolvedCWD(threadID, response, resolvedCWD)
		} else if m.State != nil {
			m.deactivateSideConversation()
			m.switchThreadID(threadID)
			m.State.Messages = nil
			m.State.BumpMessagesRevision()
			m.insertSessionHeader()
			m.setStatus("idle")
			m.refreshTranscript()
			m.transcript.GotoBottom()
		}
		return decision, strings.TrimSpace(m.State.RenderSetting("Thread", firstNonEmpty(decision.Value, threadID))), true
	case codextui.SessionSelectionFork:
		summary, err := m.runSessionAction(selection)
		if err != nil {
			// Rust session_start.rs: forking an archived conversation prompts too.
			if _, ok := archivedSessionGuidanceForThread(err, threadID); ok && m.openUnarchivePrompt(threadID, "fork", selection) {
				return nil, "", false
			}
			return nil, err.Error(), true
		}
		return m.applyForkSummary(selection, summary)
	case codextui.SessionSelectionArchive:
		if _, err := m.runSessionAction(selection); err != nil {
			return nil, err.Error(), true
		}
		m.setSessionArchived(threadID, true)
		return decision, "Archived session " + threadID, true
	case codextui.SessionSelectionUnarchive:
		summary, err := m.runSessionAction(selection)
		if err != nil {
			return nil, err.Error(), true
		}
		if summary != nil {
			summary.Archived = false
			m.upsertSessionItem(*summary)
		} else {
			m.setSessionArchived(threadID, false)
		}
		return decision, "Unarchived session " + threadID, true
	case codextui.SessionSelectionDelete:
		if _, err := m.runSessionAction(selection); err != nil {
			return nil, err.Error(), true
		}
		m.removeSessionItem(threadID)
		if m.State.ThreadID == threadID {
			m.invalidateAppsScope()
			m.State.ResetThread()
			m.bindThreadView("")
		}
		return decision, "Deleted session " + threadID, true
	default:
		return decision, "", true
	}
}

func (m *Model) applyResumeResponse(threadID string, response SessionResumeResponse) {
	if m == nil {
		return
	}
	sessionCWD := ""
	if response.Summary != nil {
		sessionCWD = strings.TrimSpace(response.Summary.CWD)
	}
	currentCWD := strings.TrimSpace(m.sessionCWD)
	switch normalizeResumeCWD(m.resumeCWD) {
	case "current":
		if currentCWD == "" {
			currentCWD = sessionCWD
		}
		m.applyResumeResponseWithCWD(threadID, response, currentCWD)
	case "session":
		m.applyResumeResponseWithCWD(threadID, response, sessionCWD)
	default:
		if sessionCWD != "" && currentCWD != "" && !sameResumeCWD(currentCWD, sessionCWD) {
			if m.isAgentTurnRunning() {
				m.queueDeferredResume(threadID)
				return
			}
			m.openResumeCWDPrompt(threadID, response, currentCWD, sessionCWD)
			return
		}
		m.applyResumeResponseWithCWD(threadID, response, sessionCWD)
	}
}

// applyResumeResponseWithResolvedCWD applies a resume whose working directory
// was already resolved before the request. The legacy post-response prompt is
// reserved for responses that arrive without a selection-time cwd.
func (m *Model) applyResumeResponseWithResolvedCWD(threadID string, response SessionResumeResponse, cwd string) {
	if m == nil {
		return
	}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		m.applyResumeResponseWithCWD(threadID, response, cwd)
		return
	}
	m.applyResumeResponse(threadID, response)
}

func (m *Model) applyResumeResponseWithCWD(threadID string, response SessionResumeResponse, cwd string) {
	if m == nil || m.State == nil {
		return
	}
	m.releasePrimarySelectionOwnership()
	previousThreadID := m.currentThreadID()
	m.invalidateAppsScope()
	if response.Summary != nil && strings.TrimSpace(response.Summary.ThreadID) != "" {
		threadID = strings.TrimSpace(response.Summary.ThreadID)
	}
	m.noteThreadHandoff(previousThreadID, threadID)
	m.resetAgentPickerRefresh(true)
	// Rust #43994: the resumed thread's replay must not inherit transcript
	// state from the thread that was open before.
	m.resetThreadScopedState()
	m.switchThreadID(threadID)
	// Rust #59817: the resumed history confirms which submissions landed
	// while this view was away. Drop exactly those by client message id so
	// uncertain input is neither resent nor silently lost.
	m.reconcileConfirmedSessionInput(threadID, response.Messages)
	m.reconcileReopenedQueue(response.Turns)
	m.seedRecapProgress(response.CompletedTurns)
	if response.Summary != nil {
		m.State.SetThreadName(response.Summary.Title)
		if cwd = strings.TrimSpace(cwd); cwd != "" {
			m.State.CWD = cwd
			m.sessionCWD = cwd
		}
		// Rust #43360: restore the thread's server-reported model and provider
		// so the resumed conversation keeps running on its own model.
		if model := strings.TrimSpace(response.Summary.Model); model != "" {
			m.State.Model = model
		}
		if provider := strings.TrimSpace(response.Summary.Provider); provider != "" {
			m.State.Provider = provider
		}
	}
	// Rust session_flow.rs / settings.rs (#49861): the resumed thread's
	// persisted Daybreak preference is the live value, gated by the
	// cli_daybreak feature. A summary without a preference clears it so the
	// next thread cannot inherit the previous one's Daybreak state.
	m.daybreakEnabled = false
	if response.Summary != nil && response.Summary.DaybreakEnabled {
		m.daybreakEnabled = m.daybreakFeatureEnabled()
	}
	// Rust #43253/#43330: the resume response carries the thread's server-owned
	// settings, and a read-only fallback replaces the composer with a notice.
	if response.ThreadSettings != nil {
		m.applyThreadSettingsValues(*response.ThreadSettings)
	}
	m.transcriptHistoryPartial = response.HasOlderHistory
	m.olderHistoryCursor = strings.TrimSpace(response.OlderHistoryCursor)
	m.olderHistoryLoading = false
	m.transcriptPreloadedCloud = response.PreloadedCloud
	m.cloudViewportPages = 0
	m.cloudManualHistoryPaging = false
	m.setReadOnlyThread(response.ReadOnly)
	if response.ProviderError != nil {
		// Rust #58202: the chat stays readable but read-only, and the composer
		// is replaced by the provider recovery notice.
		rolloutPath := ""
		if response.Summary != nil {
			rolloutPath = response.Summary.Path
		}
		m.showProviderError(response.ProviderError, rolloutPath)
	} else {
		m.clearProviderError()
	}
	m.setThreadUnavailable(false)
	m.State.Messages = append([]codextui.Message(nil), response.Messages...)
	// Rust #62403: record the replies projected from history so their late
	// completions keep the replay order for copy selection.
	m.Transcript.NoteReplayedAssistantMessages(m.State.Messages)
	m.registerCollabTranscriptRows(m.State.Messages)
	m.State.BumpMessagesRevision()
	m.insertThreadLineage(response.Summary)
	m.insertSessionHeader()
	// Rust startup.rs / session_lifecycle.rs #45980: a summary-only read-only
	// snapshot tells the user that intermediate items are unavailable.
	if notice := strings.TrimSpace(response.HistoryNotice); notice != "" {
		m.addInfoHistoryMessage(notice)
	}
	if previousThreadID != threadID {
		m.prependDaybreakNewTurnNotice()
	}
	if response.TokenUsage != nil {
		m.applyTokenUsage(response.TokenUsage)
	}
	status := strings.TrimSpace(response.Status)
	if status == "" {
		status = "idle"
	}
	m.setStatus(status)
	// Rust #54047: a replayed in-progress turn keeps the elapsed time it had
	// already spent instead of resetting the Working timer to zero.
	m.resetTaskTimerFromReplayedStart(response.WorkingTurnStartedAtMS)
	// Rust #43921: restore the resumed turn's active reasoning heading.
	m.resetReasoningSummaryHeader()
	m.setWorkingStatusHeader(response.WorkingStatusHeader)
	m.reasoningResumeTurnID = strings.TrimSpace(response.WorkingReasoningTurnID)
	m.reasoningItemID = strings.TrimSpace(response.WorkingReasoningItemID)
	m.applyRestoredReasoningHeading()
	m.activeAgentLabel = ""
	if m.statusControls != nil {
		m.statusControls.SetActiveAgentLabel("", false)
	}
	// Rust #54387 (chatwidget/input_restore.rs:601,621): the thread's restored
	// input state carries the session-only status-surface overrides, so an
	// in-process restore re-applies what the user selected with /title and
	// /statusline instead of falling back to the saved layout.
	m.restoreStatusSurfaceOverrides(threadID)
	// The initial empty thread is a fresh task even when it arrives through
	// the session-configured/resume path; resumed threads keep their replay.
	if previousThreadID == "" && len(response.Messages) == 0 {
		m.markFreshAstraSparkle()
	}
	m.refreshTranscript()
	m.transcript.GotoBottom()
	// Rust #59319: replayed command history must not become live terminals; the
	// displayed thread's own terminals come from the app server after replay.
	m.requestBackgroundTerminalRestore()
	// Skill catalogs follow the connection, so a backend switch restores the
	// destination's cache instead of reusing the previous backend's list.
	m.restoreSkillsCatalogForCurrentConnection()
	m.resumedQueueThreadID = m.currentThreadID()
}

func normalizeSessionPickerDensityTea(value string) codextui.SessionListDensity {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "comfortable":
		return codextui.SessionDensityComfortable
	default:
		return codextui.SessionDensityDense
	}
}

func (m *Model) runSessionAction(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
	if m == nil || m.onSessionAction == nil {
		return nil, nil
	}
	return m.onSessionAction(selection)
}

func (m *Model) upsertSessionItem(item codextui.SessionSummary) {
	if m == nil || strings.TrimSpace(item.ThreadID) == "" {
		return
	}
	for i := range m.sessionItems {
		if m.sessionItems[i].ThreadID == item.ThreadID {
			m.sessionItems[i] = item
			return
		}
	}
	m.sessionItems = append([]codextui.SessionSummary{item}, m.sessionItems...)
}

func (m *Model) setSessionArchived(threadID string, archived bool) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	m.setAgentPickerThreadVisibility(threadID, archived)
	for i := range m.sessionItems {
		if m.sessionItems[i].ThreadID == threadID {
			m.sessionItems[i].Archived = archived
			return
		}
	}
}

func (m *Model) removeSessionItem(threadID string) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	items := m.sessionItems[:0]
	for _, item := range m.sessionItems {
		if item.ThreadID != threadID {
			items = append(items, item)
		}
	}
	m.sessionItems = items
}

func sessionPickerLabel(item codextui.SessionSummary) string {
	label := strings.TrimSpace(item.DisplayTitle())
	if label == "" {
		label = firstNonEmpty(item.ThreadID, item.Path, "Untitled session")
	}
	if strings.TrimSpace(item.ThreadID) != "" {
		label += " (" + strings.TrimSpace(item.ThreadID) + ")"
	}
	return label
}

func sessionPickerDescription(item codextui.SessionSummary) string {
	parts := []string{}
	if strings.TrimSpace(item.CWD) != "" {
		parts = append(parts, "cwd: "+strings.TrimSpace(item.CWD))
	}
	if strings.TrimSpace(item.Branch) != "" {
		parts = append(parts, "branch: "+strings.TrimSpace(item.Branch))
	}
	if strings.TrimSpace(item.Provider) != "" {
		parts = append(parts, "provider: "+strings.TrimSpace(item.Provider))
	}
	if item.Archived {
		parts = append(parts, "archived")
	}
	if strings.TrimSpace(item.ThreadID) == "" && strings.TrimSpace(item.Path) == "" {
		parts = append(parts, "updated: "+item.UpdatedAt.Format("2006-01-02"))
	}
	return strings.Join(parts, "  ")
}

func titleCaseASCII(value string) string {
	if value == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(value)
	if r == utf8.RuneError && size == 0 {
		return ""
	}
	return string(unicode.ToUpper(r)) + value[size:]
}
