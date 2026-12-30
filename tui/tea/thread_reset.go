package tea

import (
	"time"

	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

// resetThreadScopedState drops transcript state owned by the previous thread so
// history or tool events queued by it cannot repopulate the new thread's replay
// (Rust #43994 reset_for_thread_switch). The composer draft, pending async
// questions and user settings are preserved; follow-ups are parked by thread.
func (m *Model) resetThreadScopedState() {
	if m == nil {
		return
	}
	// Rust #65785: the replaced widget returns the selected view to its
	// pending state; switchThreadID binds the next server thread afterwards.
	m.bindThreadView("")
	m.resetAutomaticThreadTitle()
	// A transcript file handoff from the previous thread must not fall back
	// into the next thread's sidebar reader (Rust desktop_click is dropped).
	m.documentClickRequest++
	// Rust #68986: a missed settings update can change the executor or cwd.
	// Do not publish terminal file URLs for the new thread until fresh
	// workspace metadata confirms the displayed workspace.
	m.terminalFileLinksNeedWorkspaceAfterGap = true
	// Rust #59319: terminal tracking and any in-flight restore belong to the
	// thread being left.
	m.clearBackgroundTerminals()
	// Rust #52184: navigation hides the current side conversation but keeps its
	// listener, snapshots, and pending state so /side can reopen it later.
	m.deactivateSideConversation()
	m.currentTurnID = ""
	m.currentTurnThreadID = ""
	m.completionBoundaries = nil
	// Rust rebuilds the widget per thread, so a submission that was still
	// waiting for turn/started does not carry over to the next thread. The
	// staged Cloud choices themselves stay keyed by thread.
	m.userTurnPendingStart = false
	m.persistentTurn = false
	m.sleepItemID = ""
	m.assistantFileEnvironments = nil
	m.cloudStagedSubmissionThreadID = ""
	// Rust swaps in a freshly built widget per thread; delegated-turn markers
	// are thread-scoped, so the next thread must not inherit them.
	m.delegatedTurns = map[string]struct{}{}
	m.delegatedTurnOrder = nil
	m.typedRealtimeItems = map[string]struct{}{}
	m.clearThreadUsage()
	// Rust #61979 resets thread_settings_confirmed when a different thread is
	// attached; the provider snapshot stops advertising approval and service
	// tier until the new thread's settings arrive.
	m.threadSettingsConfirmed = false
	m.retireStatuslineProviderRead()
	// Rust #61985 clears statusline_disconnected when reconnect builds the next
	// widget; a thread this TUI attaches to is that fresh widget here.
	m.statuslineDisconnected = false
	// Rust #63258 restores the full slash menu once a connection is back; a
	// thread this TUI attaches to is that fresh connection.
	m.appServerDisconnected = false
	m.statusLineExtension = nil
	m.reasoningEffortObserved = false
	m.reasoningEffortTier = reasoningEffortNone
	m.reasoningEffortTransition = nil
	// Rust ChatWidget::set_current_cwd/session_flow clear the cached project
	// root whenever the transcript switches threads.
	m.invalidateStatusProjectRootCache()
	// The fresh-task starfield belongs to the previous thread/task.
	m.sparkle = composerSparkleState{}
	// Rust #63444 rebuilds the transcript per thread: rows still waiting for a
	// subagent nickname belong to the transcript being left.
	m.collabTranscriptRows = nil
	// A fresh thread re-arms the Rust empty-state animation.
	m.welcomeBlossom = newWelcomeBlossomState()
	m.misalignmentPolicyStopped = false
	m.misalignmentReview = nil
	m.clearModalStack()
	if m.modal != nil && m.modal.kind == ModalKindMisalignment {
		m.modal = nil
	}
	// The model carries its own tool-call display maps (shadowing the embedded
	// TranscriptComponent's copies), so clear both.
	m.toolCalls = map[string]*toolCallDisplayState{}
	m.pendingBackgroundCommands = nil
	m.activeExecCell = nil
	m.activeExecCellMessageIndex = -1
	m.pendingApprovalDecisions = nil
	m.mcpToolCalls = map[string]*mcpToolCallDisplayState{}
	m.Transcript.toolCalls = map[string]*toolCallDisplayState{}
	m.Transcript.mcpToolCalls = map[string]*mcpToolCallDisplayState{}
	m.startedThreadIDs = map[string]bool{}
	m.completedThreadIDs = map[string]bool{}
	m.Transcript.startedThreadIDs = map[string]bool{}
	m.Transcript.completedThreadIDs = map[string]bool{}
	// The fork line belongs to the transcript being discarded (#61183).
	m.lineageThreadID = ""
	m.lineageForkedFrom = ""
	m.lastTurnError = ""
	// The previous thread's Daybreak preference is thread-scoped (Rust #49861).
	m.daybreakEnabled = false
	m.daybreakPauseNoticeModel = ""
	m.turnSubmitRequests = nil
	m.needsFinalMessageSeparator = false
	m.activeAssistantDeltaItemID = ""
	m.deferredSubAgentActivity = nil
	m.hookLifecycle = chatwidget.HookLifecycleState{}
	m.hookRunDeadlines = map[string]time.Time{}
	m.Transcript.lastTurnError = ""
	m.Transcript.needsFinalMessageSeparator = false
	m.Transcript.activeAssistantDeltaItemID = ""
	m.renderedFileChanges = map[string]bool{}
	m.activeProposedPlans = map[string]*proposedPlanDisplayState{}
	m.latestProposedPlan = ""
	m.sawProposedPlanThisTurn = false
	m.Transcript.retryMessageIndex = -1
	m.retryActivityActive = false
	m.retryActivityMessage = ""
	// The coalesced startup warnings entry is part of the previous thread's
	// transcript.
	m.Transcript.startupWarnings = historycell.StartupWarningsCell{}
	m.Transcript.startupWarningsIndex = -1
	m.warningCells = nil
	m.warningDisplay.ResetForTranscript()
	m.warningsView = nil
	m.warningsFlash = ""
	m.clearCompactionActivity()
	m.toolRequestRuntime = chatwidget.ToolRequestRuntimeState{}
	m.resetReviewModeState()
	// Rust #50140 clears the cached server permission catalog with the session.
	m.invalidatePermissionDiscoveryCache()
	// Rust #42451 keeps pending steer submissions (and their client ids) in the
	// per-thread ThreadInputState; switching away parks them, and switching back
	// restores them unless a completion receipt already acknowledged them.
	m.stashPendingSteers()
	m.stashQueuedThreadInput()
	m.recoveredQueueHold = false
	// Rust history_ui clears the active skill-load diagnostics with the
	// thread-scoped history; the view owns that state now (Rust #65785).
	m.ThreadViews.resetSelectedPresentation()
	// The transcript overlay is a snapshot of the previous thread; leaving it
	// open would keep stale content on screen (Rust clears the overlay too).
	if m.overlay != nil || m.overlayAltScreen {
		m.overlay = nil
		m.overlayTranscript = false
		m.overlayAltScreen = false
		m.configureAlternateScrollForSurface()
	}
}
