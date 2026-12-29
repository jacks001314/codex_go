package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

func (m *Model) applyAgentCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	currentThreadID := ""
	if m.State != nil {
		currentThreadID = strings.TrimSpace(m.State.ThreadID)
	}
	reader := m.onReadAgents
	selectedThreadID := m.agentPickerSelectedThreadID()
	if reader == nil {
		entries := normalizeAgentEntries(m.agentItems, currentThreadID)
		visible := m.visibleAgentEntries(entries)
		if len(visible) > 0 {
			m.showAgentPicker(visible, currentThreadID, selectedThreadID)
		} else {
			m.showAgentInfo("No agents available yet.")
		}
		return nil
	}
	entries := normalizeAgentEntries(m.agentItems, currentThreadID)
	visible := m.visibleAgentEntries(entries)
	if len(visible) > 0 {
		m.showAgentPicker(visible, currentThreadID, selectedThreadID)
	} else {
		m.openModal(ModalRequestMsg{
			ID:    "agent-picker-loading",
			Kind:  ModalKindAgent,
			Title: "Subagents",
			Body:  "Loading agent threads...",
			Options: []ModalOption{{
				ID:       "loading",
				Label:    "Loading",
				Disabled: true,
			}},
		})
	}
	return m.refreshAgentPickerThreadsCmd()
}

func (m *Model) refreshAgentPickerThreadsCmd() bubbletea.Cmd {
	if m == nil || m.onReadAgents == nil || m.pendingAgentRefreshRequestID != 0 {
		return nil
	}
	currentThreadID := ""
	if m.State != nil {
		currentThreadID = strings.TrimSpace(m.State.ThreadID)
	}
	if currentThreadID == "" {
		return nil
	}
	reader := m.onReadAgents
	m.nextAgentRefreshRequestID++
	requestID := m.nextAgentRefreshRequestID
	m.pendingAgentRefreshRequestID = requestID
	m.pendingAgentRefreshThreadID = currentThreadID
	return func() bubbletea.Msg {
		entries, err := reader(currentThreadID)
		return AgentListResultMsg{CurrentThreadID: currentThreadID, RequestID: requestID, Entries: entries, Err: err}
	}
}

func (m *Model) applyAgentListResult(message AgentListResultMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if message.RequestID != 0 {
		if message.RequestID != m.pendingAgentRefreshRequestID || strings.TrimSpace(message.CurrentThreadID) != m.pendingAgentRefreshThreadID {
			return nil
		}
		m.pendingAgentRefreshRequestID = 0
		m.pendingAgentRefreshThreadID = ""
	}
	currentThreadID := currentAgentThreadID(m, message.CurrentThreadID)
	if currentThreadID != strings.TrimSpace(message.CurrentThreadID) &&
		!agentEntriesContainThread(message.Entries, currentThreadID) &&
		!m.agentThreadArchived(currentThreadID) {
		return nil
	}
	if message.Err != nil {
		if len(m.agentItems) == 0 {
			m.modal = nil
			m.addErrorHistoryMessage("Failed to load agent threads: " + strings.TrimSpace(message.Err.Error()))
			m.refreshTranscript()
		}
		if m.agentPickerRefreshFollowUp {
			m.agentPickerRefreshFollowUp = false
			return m.refreshAgentPickerThreadsCmd()
		}
		return nil
	}
	entries := normalizeAgentEntries(message.Entries, message.CurrentThreadID)
	m.rememberCollabAgentNicknames(entries)
	m.updateAgentArchivedVisibility(entries)
	for threadID, archived := range m.agentPickerVisibilityChanged {
		if archived {
			m.archivedAgentThreads[threadID] = true
		} else {
			delete(m.archivedAgentThreads, threadID)
		}
		for index := range entries {
			if strings.TrimSpace(entries[index].ThreadID) == threadID {
				entries[index].Archived = archived
			}
		}
	}
	followUp := m.agentPickerRefreshFollowUp
	if followUp {
		m.agentPickerRefreshFollowUp = false
	} else {
		m.agentPickerVisibilityChanged = nil
	}
	visible := m.visibleAgentEntries(entries)
	if len(visible) == 0 {
		m.agentItems = append([]codextui.AgentThreadEntry(nil), entries...)
		m.refreshCollabTranscriptRows()
		if m.modal != nil && (m.modal.id == "agent-picker" || m.modal.id == "agent-picker-loading") {
			m.modal = nil
			m.showAgentInfo("No agents available yet.")
		}
		if followUp {
			return m.refreshAgentPickerThreadsCmd()
		}
		return m.resumeDeferredAgentLink()
	}
	m.agentItems = append([]codextui.AgentThreadEntry(nil), entries...)
	m.refreshCollabTranscriptRows()
	selectedID := ""
	showPicker := false
	if m.modal != nil {
		showPicker = m.modal.id == "agent-picker" || m.modal.id == "agent-picker-loading"
		if m.modal.id == "agent-picker" && m.modal.selected >= 0 && m.modal.selected < len(m.modal.options) {
			selectedID = strings.TrimSpace(m.modal.options[m.modal.selected].ID)
		}
	}
	if showPicker {
		m.showAgentPicker(visible, currentThreadID, selectedID)
	}
	if followUp {
		return m.refreshAgentPickerThreadsCmd()
	}
	return m.resumeDeferredAgentLink()
}

// resumeDeferredAgentLink opens the agent a transcript link named while
// discovery was still running. A link whose agent never appears is dropped with
// a notice so the click is not silently lost.
func (m *Model) resumeDeferredAgentLink() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	threadID := strings.TrimSpace(m.pendingAgentLinkSwitchThreadID)
	if threadID == "" {
		return nil
	}
	linkBackendID := m.pendingAgentLinkSwitchBackendID
	m.pendingAgentLinkSwitchThreadID = ""
	m.pendingAgentLinkSwitchBackendID = codextui.BackendID{}
	// Rust #62159 confirms the link belongs to the conversation currently shown:
	// a resume that replaced the backend drops a click painted under the old one.
	if !linkBackendID.IsZero() && linkBackendID != m.backendID {
		m.notice = "This agent belongs to another conversation."
		return nil
	}
	if _, ok := m.agentEntry(threadID); !ok {
		m.notice = "This agent is no longer available."
		return nil
	}
	return m.openAgentTranscript(threadID)
}

func (m *Model) showAgentPicker(entries []codextui.AgentThreadEntry, currentThreadID string, selectedThreadID string) {
	if m == nil || len(entries) == 0 {
		return
	}
	entries = m.withPendingAgentRows(entries)
	// Rust #58720: threads waiting on an approval lead the list, and the first
	// waiting thread is selected when the picker opens without a remembered row.
	pending := m.pendingApprovalThreadSet()
	ordered := agentPickerOrder(entries, pending)
	options := make([]ModalOption, 0, len(ordered))
	selected := -1
	explicit := strings.TrimSpace(selectedThreadID)
	if explicit != "" {
		for i, entry := range ordered {
			if strings.TrimSpace(entry.ThreadID) == explicit {
				selected = i
				break
			}
		}
	}
	for i, entry := range ordered {
		threadID := strings.TrimSpace(entry.ThreadID)
		// A remembered row wins; otherwise the first waiting (or current) row is
		// selected, matching Rust's `is_pending || is_current` fallback.
		if selected < 0 && (pending[threadID] || threadID == currentThreadID) {
			selected = i
		}
		options = append(options, ModalOption{
			ID:          threadID,
			Label:       agentPickerLabel(entry, pending[threadID]),
			Description: agentPickerDescription(entry),
			Shortcut:    modelPickerShortcut(i),
			Disabled:    strings.TrimSpace(entry.ThreadID) == "",
		})
	}
	if selected < 0 {
		selected = 0
	}
	m.openModal(ModalRequestMsg{
		ID:      "agent-picker",
		Kind:    ModalKindAgent,
		Title:   "Subagents",
		Body:    agentPickerSubtitle(),
		Options: options,
	})
	if m.modal != nil {
		m.modal.selected = selected
	}
}

func agentEntriesContainThread(entries []codextui.AgentThreadEntry, threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry.ThreadID) == threadID {
			return true
		}
	}
	return false
}

func (m *Model) agentPickerSelectedThreadID() string {
	if m == nil || m.modal == nil || m.modal.id != "agent-picker" || m.modal.selected < 0 || m.modal.selected >= len(m.modal.options) {
		return ""
	}
	return strings.TrimSpace(m.modal.options[m.modal.selected].ID)
}

func (m *Model) resetAgentPickerRefresh(clearEntries bool) {
	if m == nil {
		return
	}
	m.nextAgentRefreshRequestID++
	m.pendingAgentRefreshRequestID = 0
	m.pendingAgentRefreshThreadID = ""
	m.agentPickerVisibilityChanged = nil
	m.agentPickerRefreshFollowUp = false
	if clearEntries {
		m.agentItems = nil
		m.activeAgentLabel = ""
		m.agentThreadArchiveCause = nil
		m.clearBackgroundThreadEvents()
	}
}

func (m *Model) clearBackgroundThreadEvents() {
	if m == nil {
		return
	}
	m.backgroundThreadEvents = map[string][]protocol.ThreadEvent{}
}

func (m *Model) applyAgentModalOption(optionID string) bubbletea.Cmd {
	return m.applyAgentModalOptionAllowed(optionID, false)
}

// applyAgentModalOptionAllowed switches to a thread. allowArchived lets a
// saved-conversation link revisit an archived thread: the archived view is
// frozen for reading and only U reopens it (Rust #61486/#62332).
func (m *Model) applyAgentModalOptionAllowed(optionID string, allowArchived bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	threadID := strings.TrimSpace(optionID)
	if threadID == "" || threadID == "ok" || threadID == "loading" {
		m.notice = "Subagents"
		return nil
	}
	if !allowArchived && m.agentThreadArchived(threadID) {
		m.notice = "This agent is archived. Unarchive it before switching."
		return nil
	}
	entry, ok := m.agentEntry(threadID)
	if !ok {
		if m.pendingAgentRefreshRequestID != 0 {
			// Discovery is still running, so the linked agent has no entry yet.
			// Open it once the list arrives instead of switching with a blank one
			// (Rust #62159).
			m.pendingAgentLinkSwitchThreadID = threadID
			m.pendingAgentLinkSwitchBackendID = m.backendID
			m.notice = "Loading agent threads\u2026"
			return nil
		}
		entry = codextui.AgentThreadEntry{ThreadID: threadID}
	}
	if m.State != nil && strings.TrimSpace(m.State.ThreadID) == threadID {
		m.setActiveAgentLabel(entry)
		m.notice = "Already showing " + entry.DisplayLabel()
		return nil
	}
	switcher := m.onSwitchAgent
	if switcher == nil {
		if m.State != nil {
			m.invalidateAppsScope()
			m.deactivateSideConversation()
			m.switchThreadID(threadID)
			m.State.Messages = nil
			m.State.BumpMessagesRevision()
			m.insertSessionHeader()
			m.setStatus("idle")
		}
		m.setActiveAgentLabel(entry)
		m.notice = entry.DisplayLabel()
		m.refreshTranscript()
		return m.refreshStatusControlsCmd()
	}
	m.notice = "Switching to " + entry.DisplayLabel() + "..."
	return func() bubbletea.Msg {
		response, err := switcher(threadID)
		return AgentSwitchResultMsg{ThreadID: threadID, Response: response, Err: err}
	}
}

func (m *Model) applyAgentSwitchResult(message AgentSwitchResultMsg) {
	if m == nil {
		return
	}
	if open := m.pendingSidebarSubagent; open != nil && strings.TrimSpace(message.ThreadID) == open.ThreadID {
		m.pendingSidebarSubagent = nil
		m.applySidebarSubagentTranscript(open, message)
		return
	}
	if message.Err != nil {
		m.discardPendingAgentsOverviewDraft()
		text := strings.TrimSpace(message.Err.Error())
		if text == "" {
			text = "unknown error"
		}
		m.notice = "Agent switch failed: " + text
		if m.State != nil {
			m.State.AddMessage(codextui.RoleSystem, "Agent switch failed: "+text)
		}
		m.refreshTranscript()
		return
	}
	entry := message.Response.Entry
	if strings.TrimSpace(entry.ThreadID) == "" {
		entry.ThreadID = strings.TrimSpace(message.ThreadID)
	}
	if strings.TrimSpace(entry.ThreadID) == "" {
		m.notice = "Agent switch failed: missing thread id"
		return
	}
	m.releaseUnusedStartupThread(entry.ThreadID)
	previousThreadID := m.currentThreadID()
	if m.State != nil && previousThreadID != "" && previousThreadID != entry.ThreadID &&
		strings.EqualFold(strings.TrimSpace(m.State.Status), "running") && len(m.State.Messages) > 0 {
		if m.backgroundThreadMessages == nil {
			m.backgroundThreadMessages = map[string][]codextui.Message{}
		}
		m.backgroundThreadMessages[previousThreadID] = append([]codextui.Message(nil), m.State.Messages...)
	}
	m.invalidateAppsScope()
	if m.State != nil {
		// Rust #48118: replacing the chat widget drops a pending fullscreen
		// right-click paste bound to the previous composer.
		m.resetRightClickPaste()
		// Rust #43994: the switched-to thread must not inherit transcript state
		// (tool-call display, retry, review) from the thread that was active.
		m.resetThreadScopedState()
		m.noteThreadHandoff(m.currentThreadID(), entry.ThreadID)
		m.switchThreadID(entry.ThreadID)
		messages := append([]codextui.Message(nil), message.Response.Messages...)
		persistedEmpty := len(messages) == 0
		if persistedEmpty && !message.Response.ReadOnly && strings.EqualFold(strings.TrimSpace(message.Response.Status), "running") {
			messages = append(messages, m.backgroundThreadMessages[entry.ThreadID]...)
		}
		buffered := m.backgroundThreadEvents[entry.ThreadID]
		m.reconcileConfirmedSessionInput(entry.ThreadID, messages)
		m.reconcileBufferedSessionInput(entry.ThreadID, buffered)
		// Only replay the buffer when the persisted thread is empty (the typical
		// running-agent case). Completed content is authoritative once persisted,
		// and replaying item events on top of it would duplicate messages.
		// Rust #44969: a read-only snapshot skips buffered request replay so the
		// frozen history is not rewritten by events observed while another app
		// owns the task.
		if persistedEmpty && !message.Response.ReadOnly {
			replayEvents := filterResolvedMisalignmentReplayEvents(buffered)
			// A typed reasoning start remains typed even if a later handoff has
			// already marked the turn delegated in the destination widget.
			m.rememberBufferedTypedReasoningStarts(replayEvents)
			// Rust replays through ThreadEventStore::snapshot, which drops the
			// private content of delegated voice turns.
			messages = applyBufferedThreadReplay(messages, replayEvents)
			// Rust #42903: buffered live notifications can introduce async
			// questions; historical turn replay cannot.
			m.appendBufferedAsyncQuestions(buffered)
		}
		delete(m.backgroundThreadEvents, entry.ThreadID)
		delete(m.backgroundThreadMessages, entry.ThreadID)
		messages = m.restoreRetainedVoiceCaptions(entry.ThreadID, messages)
		m.State.Messages = messages
		m.State.BumpMessagesRevision()
		m.insertSessionHeader()
		m.transcriptHistoryPartial = message.Response.HasOlderHistory
		m.olderHistoryCursor = strings.TrimSpace(message.Response.OlderHistoryCursor)
		m.olderHistoryLoading = false
		m.transcriptPreloadedCloud = message.Response.PreloadedCloud
		m.cloudViewportPages = 0
		m.cloudManualHistoryPaging = false
		// Rust agents_overview.rs #45980: a summary-only read-only snapshot
		// tells the user that intermediate items are unavailable.
		if notice := strings.TrimSpace(message.Response.HistoryNotice); notice != "" {
			m.addInfoHistoryMessage(notice)
		}
		status := strings.TrimSpace(message.Response.Status)
		if status == "" {
			status = "idle"
		}
		m.setStatus(status)
		// Rust #43360: restore the switched-to thread's server-reported model
		// and provider.
		if model := strings.TrimSpace(message.Response.Model); model != "" {
			m.State.Model = model
		}
		if provider := strings.TrimSpace(message.Response.Provider); provider != "" {
			m.State.Provider = provider
		}
		// Rust #43921: restore the switched-to turn's active reasoning heading.
		m.resetReasoningSummaryHeader()
		m.setWorkingStatusHeader(message.Response.WorkingStatusHeader)
		m.reasoningResumeTurnID = strings.TrimSpace(message.Response.WorkingReasoningTurnID)
		m.reasoningItemID = strings.TrimSpace(message.Response.WorkingReasoningItemID)
		m.applyRestoredReasoningHeading()
		// Rust #43921 ReasoningReplay: when the read snapshot identifies no active
		// reasoning item, restore it from the buffered deltas so the heading
		// survives earlier evictions.
		if m.reasoningItemID == "" && !message.Response.ReadOnly {
			m.replayBufferedReasoning(buffered)
		}
	}
	m.deactivateSideConversation()
	m.upsertAgentEntry(entry)
	m.setActiveAgentLabel(entry)
	m.notice = entry.DisplayLabel()
	// Rust #43253/#43330: the resumed thread owns its settings, and Rust #44969
	// opens a task managed by another app server as a read-only history snapshot
	// instead of refusing to attach.
	if message.Response.ThreadSettings != nil {
		m.applyThreadSettingsValues(*message.Response.ThreadSettings)
	}
	m.setReadOnlyThread(message.Response.ReadOnly)
	if message.Response.ProviderError != nil {
		// Rust #58202: a provider admission failure keeps the switched-to
		// transcript readable and shows the recovery notice.
		m.showProviderError(message.Response.ProviderError, message.Response.RolloutPath)
	} else {
		m.clearProviderError()
	}
	m.setThreadUnavailable(message.Response.Entry.IsClosed)
	if entry.Archived {
		// Rust show_read_only_thread(Archived): a selected archived
		// conversation is readable but frozen until it is unarchived.
		m.setArchivedThread(true)
	}
	m.restorePendingAgentsOverviewDraft()
	m.resumedQueueThreadID = m.currentThreadID()
	m.refreshTranscript()
}

// replayBufferedReasoning restores a switched-to thread's active reasoning item
// from its buffered events when the read snapshot did not identify one (Rust
// #43921 ReasoningReplay). The buffer's own start/complete events carry the
// store's active-reasoning marker, so a started item becomes the active one and
// its completion or a turn boundary clears it; a buffer without an explicit
// reasoning start falls back to the resumed turn's first streamed delta (Rust
// recover_resumed_reasoning).
func (m *Model) replayBufferedReasoning(events []protocol.ThreadEvent) {
	if m == nil || m.reasoningItemID != "" {
		return
	}
	marker, markerSeen := bufferedReasoningMarker(events)
	if markerSeen {
		if marker == "" {
			// The buffer showed the item completing (or its turn ending), so no
			// item owns later deltas and the retained heading stays as-is.
			return
		}
		m.accumulateBufferedReasoningDeltas(events, marker)
		m.reasoningItemID = marker
		m.reasoningResumeTurnID = ""
		m.restoreReasoningStatusHeader()
		return
	}
	// No explicit start was retained: adopt the resumed turn's first streamed
	// reasoning delta so the live heading survives events the bounded buffer
	// already replayed.
	m.accumulateBufferedReasoningDeltas(events, bufferedReasoningDeltaItem(events))
}

// bufferedReasoningMarker mirrors Rust ThreadEventStore's active-reasoning
// marker lifecycle over buffered events: an item/started reasoning item sets
// the marker, and its item/completed (or a turn boundary) clears it. The boolean
// reports whether the buffer tracked an explicit reasoning start at all.
func bufferedReasoningMarker(events []protocol.ThreadEvent) (string, bool) {
	marker := ""
	seen := false
	currentTurn := ""
	delegated := map[string]bool{}
	for _, event := range events {
		turnID := strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID, currentTurn))
		switch event.Type {
		case "turn.started":
			currentTurn = strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID))
		case "item.started", "item.completed":
			if realtimeItemIsDelegationUserMessage(event.Item) {
				delegated[turnID] = true
			}
			if event.Type == "item.started" {
				if itemID := bufferedReasoningItemID(event.Item); itemID != "" && !delegated[turnID] {
					marker = itemID
					seen = true
				}
			} else if itemID := bufferedReasoningItemID(event.Item); itemID != "" && itemID == marker {
				marker = ""
			}
		case "turn.completed", "turn.failed":
			marker = ""
		}
	}
	return marker, seen
}

// rememberBufferedTypedReasoningStarts restores the typed-item provenance that
// the bounded replay retains, before the destination widget replays handoff
// state (Rust #59698 reasoning_replay.rs).
func (m *Model) rememberBufferedTypedReasoningStarts(events []protocol.ThreadEvent) {
	if m == nil {
		return
	}
	currentTurn := ""
	delegated := map[string]bool{}
	for _, event := range events {
		turnID := strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID, currentTurn))
		switch event.Type {
		case "turn.started":
			currentTurn = strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID))
		case "item.started", "item.completed":
			if realtimeItemIsDelegationUserMessage(event.Item) {
				delegated[turnID] = true
				continue
			}
			if event.Type == "item.started" && bufferedReasoningItemID(event.Item) != "" && !delegated[turnID] {
				m.noteTypedRealtimeItem(turnID, event.Item.ID)
			}
		}
	}
}

// bufferedReasoningItemID returns a reasoning item's id.
func bufferedReasoningItemID(item *protocol.ThreadItem) string {
	if item == nil || item.Type != "reasoning" {
		return ""
	}
	return strings.TrimSpace(item.ID)
}

// bufferedReasoningDeltaItem returns the first reasoning item with buffered
// deltas.
func bufferedReasoningDeltaItem(events []protocol.ThreadEvent) string {
	for _, event := range events {
		if event.Type != "item.reasoning.delta" || event.Delta == nil {
			continue
		}
		if itemID := strings.TrimSpace(event.Delta.ItemID); itemID != "" {
			return itemID
		}
	}
	return ""
}

// accumulateBufferedReasoningDeltas appends the item's buffered summary deltas
// and, when they carry a usable line, makes it the live reasoning item.
func (m *Model) accumulateBufferedReasoningDeltas(events []protocol.ThreadEvent, itemID string) {
	if m == nil || itemID == "" {
		return
	}
	for _, event := range events {
		if event.Type != "item.reasoning.delta" || event.Delta == nil {
			continue
		}
		if strings.TrimSpace(event.Delta.ItemID) != itemID {
			continue
		}
		if m.reasoningSummaryBuffers == nil {
			m.reasoningSummaryBuffers = map[string]string{}
		}
		m.reasoningSummaryBuffers[itemID] += event.Delta.Text
	}
	if _, ok := chatwidget.LatestSummaryLine(m.reasoningSummaryBuffers[itemID]); !ok {
		return
	}
	m.reasoningItemID = itemID
	m.restoreReasoningStatusHeader()
}

func (m *Model) navigateAgent(direction int) bubbletea.Cmd {
	if m == nil || m.State == nil || direction == 0 {
		return nil
	}
	currentThreadID := strings.TrimSpace(m.State.ThreadID)
	entries := normalizeAgentEntries(m.agentItems, currentThreadID)
	if len(entries) > 1 {
		m.agentItems = append([]codextui.AgentThreadEntry(nil), entries...)
		return m.switchAdjacentAgent(entries, currentThreadID, direction)
	}
	if m.onReadAgents == nil || currentThreadID == "" {
		return nil
	}
	reader := m.onReadAgents
	return func() bubbletea.Msg {
		loaded, err := reader(currentThreadID)
		return AgentNavigateResultMsg{CurrentThreadID: currentThreadID, Entries: loaded, Direction: direction, Err: err}
	}
}

func (m *Model) applyAgentNavigateResult(message AgentNavigateResultMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	if message.Err != nil {
		m.notice = "Failed to load agent threads: " + strings.TrimSpace(message.Err.Error())
		m.refreshTranscript()
		return nil
	}
	entries := normalizeAgentEntries(message.Entries, message.CurrentThreadID)
	m.agentItems = append([]codextui.AgentThreadEntry(nil), entries...)
	if len(entries) <= 1 {
		return nil
	}
	return m.switchAdjacentAgent(entries, currentAgentThreadID(m, message.CurrentThreadID), message.Direction)
}

func (m *Model) switchAdjacentAgent(entries []codextui.AgentThreadEntry, currentThreadID string, direction int) bubbletea.Cmd {
	entries = m.visibleAgentEntries(entries)
	if m == nil || len(entries) <= 1 || direction == 0 {
		return nil
	}
	current := 0
	for i := range entries {
		if strings.TrimSpace(entries[i].ThreadID) == strings.TrimSpace(currentThreadID) {
			current = i
			break
		}
	}
	next := (current + direction) % len(entries)
	if next < 0 {
		next += len(entries)
	}
	return m.applyAgentModalOption(entries[next].ThreadID)
}

func normalizeAgentEntries(entries []codextui.AgentThreadEntry, currentThreadID string) []codextui.AgentThreadEntry {
	currentThreadID = strings.TrimSpace(currentThreadID)
	out := make([]codextui.AgentThreadEntry, 0, len(entries)+1)
	seen := map[string]bool{}
	for _, entry := range entries {
		entry.ThreadID = strings.TrimSpace(entry.ThreadID)
		entry.AgentNickname = strings.TrimSpace(entry.AgentNickname)
		entry.AgentRole = strings.TrimSpace(entry.AgentRole)
		entry.AgentPath = strings.TrimSpace(entry.AgentPath)
		if entry.ThreadID == "" || seen[entry.ThreadID] {
			continue
		}
		if currentThreadID != "" && entry.ThreadID == currentThreadID {
			entry.IsPrimary = entry.IsPrimary || !hasPrimaryAgentEntry(entries)
		}
		seen[entry.ThreadID] = true
		out = append(out, entry)
	}
	if currentThreadID != "" && !seen[currentThreadID] {
		out = append([]codextui.AgentThreadEntry{{
			ThreadID:  currentThreadID,
			IsPrimary: true,
		}}, out...)
	}
	return out
}

func hasPrimaryAgentEntry(entries []codextui.AgentThreadEntry) bool {
	for _, entry := range entries {
		if entry.IsPrimary {
			return true
		}
	}
	return false
}

func currentAgentThreadID(m *Model, fallback string) string {
	if m != nil && m.State != nil {
		if threadID := strings.TrimSpace(m.State.ThreadID); threadID != "" {
			return threadID
		}
	}
	return strings.TrimSpace(fallback)
}

// agentPickerLabel mirrors Rust's picker row name: the shared thread label plus
// an approval marker for a thread that is waiting on one (Rust #58720).
func agentPickerLabel(entry codextui.AgentThreadEntry, needsApproval bool) string {
	label := agentEntryThreadLabel(entry)
	if needsApproval {
		label += " (needs approval)"
	}
	return "\u25cf " + label
}

// agentPickerOrder groups waiting threads first while keeping the caller's
// first-seen order inside each group.
func agentPickerOrder(entries []codextui.AgentThreadEntry, pending map[string]bool) []codextui.AgentThreadEntry {
	if len(pending) == 0 {
		return entries
	}
	ordered := make([]codextui.AgentThreadEntry, 0, len(entries))
	for _, entry := range entries {
		if pending[strings.TrimSpace(entry.ThreadID)] {
			ordered = append(ordered, entry)
		}
	}
	for _, entry := range entries {
		if !pending[strings.TrimSpace(entry.ThreadID)] {
			ordered = append(ordered, entry)
		}
	}
	return ordered
}

func agentPickerDescription(entry codextui.AgentThreadEntry) string {
	return strings.TrimSpace(entry.ThreadID)
}

// rebuildAgentPicker refreshes the open picker in place after the pending set
// changed, keeping the cursor on the thread it was on.
func (m *Model) rebuildAgentPicker() {
	if m == nil || m.modal == nil || m.modal.id != "agent-picker" {
		return
	}
	selectedID := m.agentPickerSelectedThreadID()
	visible := m.visibleThreads()
	if len(visible) == 0 {
		return
	}
	m.showAgentPicker(visible, currentAgentThreadID(m, ""), selectedID)
}

// withPendingAgentRows adds a row for a thread whose approval arrived before
// its metadata (Rust upserts the picker entry from the request).
func (m *Model) withPendingAgentRows(entries []codextui.AgentThreadEntry) []codextui.AgentThreadEntry {
	pending := m.pendingApprovalThreadIDs()
	if len(pending) == 0 {
		return entries
	}
	out := append([]codextui.AgentThreadEntry(nil), entries...)
	for _, threadID := range pending {
		if m.agentThreadArchived(threadID) || agentEntriesContainThread(out, threadID) {
			continue
		}
		out = append(out, codextui.AgentThreadEntry{ThreadID: threadID})
	}
	return out
}

func agentPickerSubtitle() string {
	return "Select an agent to watch. alt+left previous, alt+right next."
}

func (m *Model) showAgentInfo(message string) {
	if m == nil {
		return
	}
	m.addHistoryCell(historycell.NewInfoEvent(strings.TrimSpace(message), ""))
	m.notice = ""
	m.refreshTranscript()
}

func (m *Model) agentEntry(threadID string) (codextui.AgentThreadEntry, bool) {
	threadID = strings.TrimSpace(threadID)
	if m == nil || threadID == "" {
		return codextui.AgentThreadEntry{}, false
	}
	for _, entry := range m.agentItems {
		if strings.TrimSpace(entry.ThreadID) == threadID {
			return entry, true
		}
	}
	return codextui.AgentThreadEntry{}, false
}

// collabAgentNickname resolves the nickname a spawned subagent's transcript
// row shows (Rust #63444). Archived entries stay in agentItems so an older row
// can still be labelled while the thread itself stays out of the picker.
func (m *Model) collabAgentNickname(threadID string) string {
	threadID = strings.TrimSpace(threadID)
	if entry, ok := m.agentEntry(threadID); ok {
		if nickname := strings.TrimSpace(entry.AgentNickname); nickname != "" {
			return nickname
		}
	}
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m.collabAgentNicknames[threadID])
}

// rememberCollabAgentNicknames caches every nickname the agent list reported so
// a row keeps its label once its thread leaves the list, mirroring Rust's
// cached archived subagent metadata (Rust #63444).
func (m *Model) rememberCollabAgentNicknames(entries []codextui.AgentThreadEntry) {
	if m == nil {
		return
	}
	for _, entry := range entries {
		threadID := strings.TrimSpace(entry.ThreadID)
		nickname := strings.TrimSpace(entry.AgentNickname)
		if threadID == "" || nickname == "" {
			continue
		}
		if m.collabAgentNicknames == nil {
			m.collabAgentNicknames = map[string]string{}
		}
		m.collabAgentNicknames[threadID] = nickname
	}
}

func (m *Model) visibleAgentEntries(entries []codextui.AgentThreadEntry) []codextui.AgentThreadEntry {
	if m == nil {
		return entries
	}
	out := make([]codextui.AgentThreadEntry, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.ThreadID) == "" {
			continue
		}
		if entry.Archived || m.archivedAgentThreads[strings.TrimSpace(entry.ThreadID)] {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (m *Model) updateAgentArchivedVisibility(entries []codextui.AgentThreadEntry) {
	if m == nil {
		return
	}
	if m.agentThreadArchiveCause == nil {
		m.agentThreadArchiveCause = map[string]string{}
	}
	archived := map[string]bool{}
	for _, entry := range entries {
		threadID := strings.TrimSpace(entry.ThreadID)
		if threadID != "" && entry.Archived {
			archived[threadID] = true
			if m.agentThreadArchiveCause[threadID] == "" {
				m.agentThreadArchiveCause[threadID] = "self"
			}
		} else if threadID != "" {
			delete(m.agentThreadArchiveCause, threadID)
		}
	}
	m.archivedAgentThreads = archived
}

func (m *Model) agentThreadArchived(threadID string) bool {
	if m == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	return m.archivedAgentThreads[threadID]
}

// setAgentPickerThreadVisibility updates picker visibility after a local archive or
// unarchive, preserving the selected thread id while rows change.
func (m *Model) setAgentPickerThreadVisibility(threadID string, archived bool) bubbletea.Cmd {
	return m.setAgentThreadVisibilityMode(threadID, archived, false, true)
}

// setAgentPickerThreadVisibilitySingle updates only the named thread. Cloud
// Command Center archives leave child and grandchild agents unchanged (#70011).
func (m *Model) setAgentPickerThreadVisibilitySingle(threadID string, archived bool) bubbletea.Cmd {
	return m.setAgentThreadVisibilityMode(threadID, archived, false, false)
}

// setAgentThreadVisibilityFromNotification applies an archive/unarchive
// notification. Rust's update_archived_thread path (#61486) keeps a displayed
// thread's pending steers for recovery, unlike a local archive (#42451).
func (m *Model) setAgentThreadVisibilityFromNotification(threadID string, archived bool) bubbletea.Cmd {
	return m.setAgentThreadVisibilityMode(threadID, archived, true, true)
}

func (m *Model) setAgentThreadVisibility(threadID string, archived bool, preserveSteers bool) bubbletea.Cmd {
	return m.setAgentThreadVisibilityMode(threadID, archived, preserveSteers, true)
}

func (m *Model) setAgentThreadVisibilityMode(threadID string, archived bool, preserveSteers bool, cascade bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	displayedHere := m.currentThreadID() == threadID
	_, cached := m.agentEntry(threadID)
	if m.archivedAgentThreads == nil {
		m.archivedAgentThreads = map[string]bool{}
	}
	if m.agentThreadArchiveCause == nil {
		m.agentThreadArchiveCause = map[string]string{}
	}
	if m.agentsOverviewRemoved == nil {
		m.agentsOverviewRemoved = map[string]bool{}
	}
	closure := []string{threadID}
	if cascade {
		closure = m.agentThreadVisibilityClosure(threadID)
	}
	for _, visibleID := range closure {
		if archived {
			m.noteAgentsOverviewRemovedThread(visibleID)
			m.archivedAgentThreads[visibleID] = true
			m.agentsOverviewRemoved[visibleID] = true
			// Rust #42451 keeps pending steer state only for live threads; an
			// archived thread must not restore it later. #61486 keeps the
			// displayed thread's steers so a resume after unarchive can retry.
			if !(preserveSteers && displayedHere && visibleID == threadID) {
				m.dropPendingSteersForThread(visibleID)
			}
			if visibleID == threadID {
				m.agentThreadArchiveCause[visibleID] = "self"
			} else if m.agentThreadArchiveCause[visibleID] == "" {
				m.agentThreadArchiveCause[visibleID] = "parent:" + threadID
			}
		} else {
			m.restoreAgentsOverviewRemovedThread(visibleID)
			delete(m.agentsOverviewRemoved, visibleID)
			cause := m.agentThreadArchiveCause[visibleID]
			if visibleID == threadID || cause == "parent:"+threadID || !m.archivedAgentThreads[visibleID] {
				delete(m.agentThreadArchiveCause, visibleID)
				delete(m.archivedAgentThreads, visibleID)
			} else {
				continue
			}
		}
		for i := range m.agentItems {
			if strings.TrimSpace(m.agentItems[i].ThreadID) == visibleID {
				m.agentItems[i].Archived = archived
				if archived {
					m.agentItems[i].IsRunning = false
				}
			}
		}
		if archived {
			delete(m.backgroundThreadEvents, visibleID)
		}
	}
	if m.pendingAgentRefreshRequestID != 0 {
		if m.agentPickerVisibilityChanged == nil {
			m.agentPickerVisibilityChanged = map[string]bool{}
		}
		for _, visibleID := range closure {
			m.agentPickerVisibilityChanged[visibleID] = archived
		}
		m.agentPickerRefreshFollowUp = true
	}
	m.refreshAgentPickerAfterVisibilityChange()
	// Rust #61486: archiving the displayed conversation freezes its cached
	// transcript; unarchiving it reattaches while the view is still displayed.
	if displayedHere {
		if archived {
			m.setArchivedThread(true)
		} else if m.archivedView() {
			m.resumeArchivedThread(threadID)
		}
	}
	if !archived && !cached {
		return m.refreshAgentPickerThreadsCmd()
	}
	return nil
}

// agentThreadVisibilityClosure returns the thread and every cached descendant.
// Archive/unarchive is a tree operation; the server refresh remains
// authoritative for rows it has not loaded yet.
func (m *Model) agentThreadVisibilityClosure(threadID string) []string {
	threadID = strings.TrimSpace(threadID)
	if m == nil || threadID == "" {
		return nil
	}
	out := []string{threadID}
	seen := map[string]bool{threadID: true}
	for changed := true; changed; {
		changed = false
		for _, entry := range m.agentItems {
			child := strings.TrimSpace(entry.ThreadID)
			parent := strings.TrimSpace(entry.ParentThreadID)
			if child == "" || parent == "" || seen[child] || !seen[parent] {
				continue
			}
			seen[child] = true
			out = append(out, child)
			changed = true
		}
	}
	return out
}

func (m *Model) visibleThreads() []codextui.AgentThreadEntry {
	if m == nil {
		return nil
	}
	return m.visibleAgentEntries(m.agentItems)
}

func (m *Model) refreshAgentPickerAfterVisibilityChange() {
	if m == nil || m.modal == nil || m.modal.id != "agent-picker" {
		return
	}
	selectedID := m.agentPickerSelectedThreadID()
	previousIndex := m.modal.selected
	visible := m.visibleThreads()
	if len(visible) == 0 {
		m.modal = nil
		m.showAgentInfo("No agents available yet.")
		return
	}
	if selectedID != "" && !agentEntriesContainThread(visible, selectedID) {
		if previousIndex < 0 {
			previousIndex = 0
		}
		if previousIndex >= len(visible) {
			previousIndex = len(visible) - 1
		}
		selectedID = strings.TrimSpace(visible[previousIndex].ThreadID)
	}
	m.showAgentPicker(visible, currentAgentThreadID(m, ""), selectedID)
}

func (m *Model) removeAgentEntry(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	items := m.agentItems[:0]
	for _, entry := range m.agentItems {
		if strings.TrimSpace(entry.ThreadID) != threadID {
			items = append(items, entry)
		}
	}
	m.agentItems = items
	delete(m.archivedAgentThreads, threadID)
	delete(m.agentThreadArchiveCause, threadID)
	m.refreshAgentPickerAfterVisibilityChange()
}

func (m *Model) upsertAgentEntry(entry codextui.AgentThreadEntry) {
	if m == nil || strings.TrimSpace(entry.ThreadID) == "" {
		return
	}
	entry.ThreadID = strings.TrimSpace(entry.ThreadID)
	for i := range m.agentItems {
		if strings.TrimSpace(m.agentItems[i].ThreadID) == entry.ThreadID {
			m.agentItems[i] = entry
			return
		}
	}
	m.agentItems = append(m.agentItems, entry)
}

func (m *Model) setActiveAgentLabel(entry codextui.AgentThreadEntry) {
	if m == nil {
		return
	}
	label := strings.TrimSpace(agentEntryThreadLabel(entry))
	if len(m.agentItems) <= 1 {
		label = ""
	}
	m.activeAgentLabel = label
	if m.statusControls != nil {
		m.statusControls.SetActiveAgentLabel(label, label != "")
	}
}
