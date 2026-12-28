package tea

// Rust parity: codex-rs/tui/src/app/view_history.rs (#65808).
//
// ThreadView owns the focused conversation's retained transcript edits. The
// Model keeps terminal output, frame scheduling, and the overlay/backtrack
// surfaces; a history edit returns the app-level refreshes it needs through
// historyOutput instead of reaching into those surfaces itself.

import (
	"strings"

	codextui "codex_go/tui"
	historycell "codex_go/tui/history_cell"
)

// historyOutput carries the Model-owned side effects a ThreadView history edit
// asks for after the retained messages changed (Rust #65808 HistoryOutput).
// Go renders the inline transcript every frame, so an edit only has to request
// an immediate rebuild when it previously refreshed outside that loop, and an
// overlay refresh when a transcript pager is open. Bubble Tea owns terminal
// output, so there is no HistoryPrint analogue here: nothing is written to
// native scrollback during a history edit.
type historyOutput struct {
	// overlayRefresh re-renders the open transcript overlay from the retained
	// messages so the pager stays in step with the edit.
	overlayRefresh bool
	// transcriptRefresh rebuilds the inline transcript immediately.
	transcriptRefresh bool
	// backtrackRefresh re-applies the active backtrack preview.
	backtrackRefresh bool
}

// updateHistory applies one retained-transcript edit and then performs the
// app-owned refreshes it requested. This is Go's counterpart to Rust's
// App::update_history: the closure runs against the focused ThreadView.
func (m *Model) updateHistory(update func(view *ThreadView, output *historyOutput)) {
	if m == nil || m.State == nil || update == nil {
		return
	}
	output := &historyOutput{}
	update(&m.Transcript, output)
	m.applyHistoryOutput(output)
}

// applyHistoryOutput performs the Model-owned refreshes a history edit asked
// for. Rust refreshes the backtrack preview before scheduling a redraw.
func (m *Model) applyHistoryOutput(output *historyOutput) {
	if m == nil || output == nil {
		return
	}
	if output.backtrackRefresh && m.backtrack.OverlayPreviewActive {
		m.refreshBacktrackHighlight()
	}
	if output.overlayRefresh {
		m.syncTranscriptOverlay()
	}
	if output.transcriptRefresh {
		m.refreshTranscript()
	}
}

// historyWidth is the wrap width history cells render at (Rust
// ThreadView::chat_widget.history_wrap_width).
func (m *Model) historyWidth() int {
	if m == nil {
		return 20
	}
	return max(m.conversationWidth(max(m.width, 20)), 20)
}

// startupWarningsPrefixLen is the number of leading transcript entries that
// are session chrome rather than conversation history (Rust
// history_prefix_len); the coalesced warnings entry sits below the splash.
func (m *Model) startupWarningsPrefixLen() int {
	if m != nil && m.sessionHeaderShown && m.State != nil && len(m.State.Messages) > 0 {
		return 1
	}
	return 0
}

// insertHistoryCell mirrors Rust ThreadView::insert_history_cell: startup
// diagnostics merge into the single retained warnings cell, and every other
// cell becomes one retained history entry.
func (t *ThreadView) insertHistoryCell(state *codextui.State, cell historycell.HistoryCell, width int, prefixLen int, output *historyOutput) {
	if t == nil || state == nil || cell == nil {
		return
	}
	// Rust keeps startup diagnostics in one retained cell that only the footer,
	// the warnings viewer, and Ctrl+T surface, so merge them instead of adding
	// a live history row (Rust #46751).
	if startup, ok := cell.(historycell.StartupWarningsCell); ok {
		t.mergeStartupWarnings(state, startup, width, prefixLen, output)
		return
	}
	isSessionHeader := false
	switch cell.(type) {
	case historycell.SessionInfoCell, *historycell.SessionInfoCell:
		isSessionHeader = true
	}
	t.appendHistoryMessage(state, historyMessageFromCell(cell, max(width, 20)), output)
	if isSessionHeader {
		// A committed session header re-renders the coalesced startup
		// diagnostics below the splash (Rust #65808 insert_history_cell).
		t.mergeStartupWarnings(state, historycell.StartupWarningsCell{}, width, prefixLen, output)
	}
}

// appendHistoryMessage retains one prepared history entry and asks the app to
// refresh both transcript surfaces (Rust ThreadView::append_history_cell).
func (t *ThreadView) appendHistoryMessage(state *codextui.State, message codextui.Message, output *historyOutput) {
	if t == nil || state == nil {
		return
	}
	before := len(state.Messages)
	state.AddHistoryMessage(message)
	if len(state.Messages) == before {
		return
	}
	markHistoryChanged(output)
}

// mergeStartupWarnings mirrors Rust ThreadView::merge_startup_warnings: the
// incoming diagnostics coalesce into the single retained startup-warnings
// entry, repeated messages are not double-counted, and the overlay/backtrack
// preview follow the replacement cell.
func (t *ThreadView) mergeStartupWarnings(state *codextui.State, incoming historycell.StartupWarningsCell, width int, prefixLen int, output *historyOutput) {
	if t == nil || state == nil {
		return
	}
	merged := t.startupWarnings.Merge(incoming)
	if len(merged.Messages) == 0 {
		return
	}
	t.startupWarnings = merged
	t.renderStartupWarnings(state, width, prefixLen, output)
	if output != nil {
		// Rust sets refresh_backtrack when the overlay preview is active; the
		// Model checks the live flag before re-applying the highlight.
		output.backtrackRefresh = true
	}
}

// renderStartupWarnings keeps the retained diagnostics in the transcript
// without a live row (Rust #46751: StartupWarningsCell::display_lines is
// empty). The footer counts them, f2 opens the viewer, and Ctrl+T renders
// transcript_lines, so the entry carries only transcript and raw text.
func (t *ThreadView) renderStartupWarnings(state *codextui.State, width int, prefixLen int, output *historyOutput) {
	if t == nil || state == nil || len(t.startupWarnings.Messages) == 0 {
		return
	}
	width = max(width, 20)
	transcript := strings.TrimRight(strings.Join(t.startupWarnings.TranscriptLines(width), "\n"), "\r\n")
	if strings.TrimSpace(transcript) == "" {
		return
	}
	message := codextui.Message{
		Role:           codextui.RoleHistory,
		TranscriptText: transcript,
		RawText:        strings.TrimRight(strings.Join(t.startupWarnings.RawLines(), "\n"), "\r\n"),
	}
	if t.startupWarningsIndex >= 0 && t.startupWarningsIndex < len(state.Messages) {
		state.Messages[t.startupWarningsIndex] = message
		state.BumpMessagesRevision()
		markHistoryChanged(output)
		return
	}
	index := prefixLen
	if len(state.Messages) == 0 || index < 0 {
		index = 0
	}
	t.startupWarningsIndex = t.insertHistoryEntryAt(state, index, message)
	markHistoryChanged(output)
}

// insertHistoryEntryAt splices a prepared history entry at index. An entry with
// no display text stays out of the live transcript while Ctrl+T still renders
// its TranscriptText (Rust's transcript-only history cells). The view keeps its
// synthetic row cursors valid.
func (t *ThreadView) insertHistoryEntryAt(state *codextui.State, index int, message codextui.Message) int {
	if t == nil || state == nil {
		return -1
	}
	if index < 0 {
		index = 0
	}
	if index > len(state.Messages) {
		index = len(state.Messages)
	}
	if message.Role == "" {
		message.Role = codextui.RoleHistory
	}
	message.Text = strings.TrimRight(message.Text, "\r\n")
	message.RawText = strings.TrimRight(message.RawText, "\r\n")
	message.TranscriptText = strings.TrimRight(message.TranscriptText, "\r\n")
	state.Messages = append(state.Messages, codextui.Message{})
	copy(state.Messages[index+1:], state.Messages[index:])
	state.Messages[index] = message
	if t.startupWarningsIndex >= index {
		t.startupWarningsIndex++
	}
	if t.retryMessageIndex >= index {
		t.retryMessageIndex++
	}
	state.BumpMessagesRevision()
	return index
}

// replaceHistoryEntryAt replaces one retained entry in place, keeping the
// activity-group identity and its transcript slot (Rust
// ThreadView::replace_activity_group).
func (t *ThreadView) replaceHistoryEntryAt(state *codextui.State, index int, message codextui.Message) bool {
	if t == nil || state == nil || index < 0 || index >= len(state.Messages) {
		return false
	}
	if message.Role == "" {
		message.Role = codextui.RoleHistory
	}
	message.Text = strings.TrimRight(message.Text, "\r\n")
	message.RawText = strings.TrimRight(message.RawText, "\r\n")
	message.TranscriptText = strings.TrimRight(message.TranscriptText, "\r\n")
	state.Messages[index] = message
	state.BumpMessagesRevision()
	return true
}

// removeHistoryEntryAt drops one retained entry and marks the slice changed
// from that position (Rust ThreadView replacing activity/retry rows).
func (t *ThreadView) removeHistoryEntryAt(state *codextui.State, index int) bool {
	if t == nil || state == nil || index < 0 || index >= len(state.Messages) {
		return false
	}
	state.Messages = append(state.Messages[:index], state.Messages[index+1:]...)
	t.startupWarningsIndex = historyIndexAfterRemoval(t.startupWarningsIndex, index)
	t.retryMessageIndex = historyIndexAfterRemoval(t.retryMessageIndex, index)
	state.BumpMessagesRevision()
	return true
}

func historyIndexAfterRemoval(cursor int, removed int) int {
	switch {
	case cursor == removed:
		return -1
	case cursor > removed:
		return cursor - 1
	default:
		return cursor
	}
}

// upsertHistoryMessage records or replaces one history entry.
func (t *ThreadView) upsertHistoryMessage(state *codextui.State, index int, displayLines []string, rawLines []string) int {
	return t.upsertHistoryMessageWithTranscript(state, index, displayLines, rawLines, nil)
}

// upsertHistoryMessageWithTranscript records a history entry whose expanded
// transcript differs from its raw output (an activity group with interleaved
// reasoning, Rust #46565). An empty transcript falls back to the raw text.
func (t *ThreadView) upsertHistoryMessageWithTranscript(state *codextui.State, index int, displayLines []string, rawLines []string, transcriptLines []string, activityIDs ...[]string) int {
	return t.upsertHistoryMessageWithActivity(state, index, displayLines, rawLines, transcriptLines, codextui.ActivityDisclosure{}, activityIDs...)
}

// upsertHistoryMessageWithActivity records an activity entry together with the
// inline disclosure metadata its cell reports (Rust
// HistoryCell::activity_disclosure). Replacing a retained entry keeps the
// transcript overlay in step with the new revision (Rust
// ThreadView::replace_activity_group).
func (t *ThreadView) upsertHistoryMessageWithActivity(state *codextui.State, index int, displayLines []string, rawLines []string, transcriptLines []string, disclosure codextui.ActivityDisclosure, activityIDs ...[]string) int {
	return t.upsertHistoryMessageWithMetadata(state, index, displayLines, rawLines, transcriptLines, disclosure, historyCellToolCallMetadata{}, activityIDs...)
}

// historyCellToolCallMetadata is the output-free tool summary data copied
// from a producing cell into its retained transcript message.
type historyCellToolCallMetadata struct {
	labels       []string
	known        bool
	summaryClass codextui.ToolCallSummaryClass
	declined     int
	proposedPlan bool
}

func toolCallMetadataFromCell(cell historycell.HistoryCell) historyCellToolCallMetadata {
	metadata := historyCellToolCallMetadata{
		summaryClass: historycell.ToolCallSummaryClassFor(cell),
		declined:     historycell.ToolCallDeclinedCountFor(cell),
	}
	if _, ok := cell.(historycell.ToolCallLabelCell); ok {
		metadata.known = true
		metadata.labels = historycell.ToolCallLabelsFor(cell)
		if metadata.labels == nil {
			metadata.labels = []string{}
		}
	}
	switch cell.(type) {
	case historycell.ProposedPlanCell, *historycell.ProposedPlanCell:
		metadata.proposedPlan = true
	}
	return metadata
}

// upsertHistoryCell records a history cell through the same renderer metadata
// as historyMessageFromCell, including output-free tool labels.
func (t *ThreadView) upsertHistoryCell(state *codextui.State, index int, cell historycell.HistoryCell, width int) int {
	transcript := []string(nil)
	if transcriptCell, ok := cell.(historycell.TranscriptLinesCell); ok {
		transcript = transcriptCell.TranscriptLines(width)
	}
	var activityIDs []string
	if activityCell, ok := cell.(historycell.ActivityIDCell); ok {
		activityIDs = activityCell.ActivityIDs()
	}
	return t.upsertHistoryCellWithActivity(
		state,
		index,
		cell,
		cell.DisplayLines(width),
		cell.RawLines(),
		transcript,
		historycell.ActivityDisclosureFor(cell, width),
		activityIDs,
	)
}

// upsertHistoryCellWithActivity retains a cell together with its tool labels
// and completed execution summary class in addition to the supplied display,
// transcript, disclosure, and activity identity data.
func (t *ThreadView) upsertHistoryCellWithActivity(state *codextui.State, index int, cell historycell.HistoryCell, displayLines []string, rawLines []string, transcriptLines []string, disclosure codextui.ActivityDisclosure, activityIDs ...[]string) int {
	return t.upsertHistoryMessageWithMetadata(state, index, displayLines, rawLines, transcriptLines, disclosure, toolCallMetadataFromCell(cell), activityIDs...)
}

func (t *ThreadView) upsertHistoryMessageWithMetadata(state *codextui.State, index int, displayLines []string, rawLines []string, transcriptLines []string, disclosure codextui.ActivityDisclosure, toolMetadata historyCellToolCallMetadata, activityIDs ...[]string) int {
	if t == nil || state == nil {
		return -1
	}
	display := strings.TrimRight(strings.Join(displayLines, "\n"), "\r\n")
	if strings.TrimSpace(display) == "" {
		return index
	}
	raw := strings.TrimRight(strings.Join(rawLines, "\n"), "\r\n")
	transcript := strings.TrimRight(strings.Join(transcriptLines, "\n"), "\r\n")
	if strings.TrimSpace(transcript) == "" || transcript == raw {
		transcript = ""
	}
	ids := normalizeActivityIDs(nil)
	if len(activityIDs) > 0 {
		ids = normalizeActivityIDs(activityIDs[0])
	}
	if len(ids) == 0 && index >= 0 && index < len(state.Messages) {
		ids = append([]string(nil), state.Messages[index].ActivityIDs...)
	}
	message := codextui.Message{
		Role:                    codextui.RoleHistory,
		Text:                    display,
		RawText:                 raw,
		TranscriptText:          transcript,
		ActivityIDs:             ids,
		ActivityHiddenLines:     disclosure.HiddenLines,
		ActivityGenericDetails:  disclosure.Generic,
		ActivityDisclosureKnown: true,
		ToolCallLabels:          append([]string(nil), toolMetadata.labels...),
		ToolCallLabelsKnown:     toolMetadata.known,
		ToolCallSummaryClass:    toolMetadata.summaryClass,
		ToolCallDeclinedCount:   toolMetadata.declined,
		ProposedPlan:            toolMetadata.proposedPlan,
	}
	if toolMetadata.known && message.ToolCallLabels == nil {
		message.ToolCallLabels = []string{}
	}
	if index >= 0 && index < len(state.Messages) {
		message.ImagePath = state.Messages[index].ImagePath
	}
	if index >= 0 && index < len(state.Messages) && state.Messages[index].Role == codextui.RoleHistory {
		state.Messages[index] = message
		state.BumpMessagesRevision()
		return index
	}
	state.Messages = append(state.Messages, message)
	state.BumpMessagesRevision()
	return len(state.Messages) - 1
}

func markHistoryChanged(output *historyOutput) {
	if output == nil {
		return
	}
	output.overlayRefresh = true
	output.transcriptRefresh = true
}

// ---- Model entry points -----------------------------------------------------

// insertHistoryCell retains a history cell through the focused view.
func (m *Model) insertHistoryCell(cell historycell.HistoryCell) {
	if m == nil || m.State == nil || cell == nil {
		return
	}
	width := m.historyWidth()
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		view.insertHistoryCell(m.State, cell, width, m.startupWarningsPrefixLen(), output)
	})
}

// addHistoryCell retains a history cell and re-renders any pending startup
// warnings entry so it stays directly below the session splash.
func (m *Model) addHistoryCell(cell historycell.HistoryCell) {
	if m == nil || m.State == nil || cell == nil {
		return
	}
	// Startup diagnostics are retained in ThreadView's coalesced warnings
	// entry, not in the ordinary warning-cell list (Rust #46751).
	if _, startup := cell.(historycell.StartupWarningsCell); !startup {
		if warning, ok := cell.(historycell.WarningCell); ok {
			m.warningCells = append(m.warningCells, warning)
		}
	}
	width := m.historyWidth()
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		prefixLen := m.startupWarningsPrefixLen()
		view.insertHistoryCell(m.State, cell, width, prefixLen, output)
		view.renderStartupWarnings(m.State, width, prefixLen, output)
	})
}

// applyHistoryCell retains a history cell without re-rendering the startup
// warnings entry (the pre-#65808 apply path).
func (m *Model) applyHistoryCell(cell historycell.HistoryCell) {
	if m == nil || m.State == nil || cell == nil {
		return
	}
	if !historycell.IsStartupCell(cell) {
		m.dismissWelcomeBlossom()
	}
	m.insertHistoryCell(cell)
}

// mergeStartupWarnings coalesces incoming diagnostics through the view.
func (m *Model) mergeStartupWarnings(incoming historycell.StartupWarningsCell) {
	if m == nil || m.State == nil {
		return
	}
	width := m.historyWidth()
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		view.mergeStartupWarnings(m.State, incoming, width, m.startupWarningsPrefixLen(), output)
	})
}

// renderStartupWarnings re-renders the retained diagnostics entry.
func (m *Model) renderStartupWarnings() {
	if m == nil || m.State == nil {
		return
	}
	width := m.historyWidth()
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		view.renderStartupWarnings(m.State, width, m.startupWarningsPrefixLen(), output)
	})
}

// insertHistoryMessageAt splices a rendered history entry at index so the
// startup notices can sit directly below the session splash, keeping the
// tracked retry activity index valid.
func (m *Model) insertHistoryMessageAt(index int, displayLines []string, rawLines []string) int {
	display := strings.TrimRight(strings.Join(displayLines, "\n"), "\r\n")
	if strings.TrimSpace(display) == "" {
		return -1
	}
	raw := strings.TrimRight(strings.Join(rawLines, "\n"), "\r\n")
	return m.insertHistoryEntryAt(index, codextui.Message{Role: codextui.RoleHistory, Text: display, RawText: raw})
}

// insertHistoryEntryAt splices a prepared history entry at index through the
// focused view.
func (m *Model) insertHistoryEntryAt(index int, message codextui.Message) int {
	inserted := -1
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		inserted = view.insertHistoryEntryAt(m.State, index, message)
		output.overlayRefresh = true
	})
	return inserted
}

// removeHistoryEntryAt drops one retained entry through the focused view.
func (m *Model) removeHistoryEntryAt(index int) bool {
	removed := false
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		removed = view.removeHistoryEntryAt(m.State, index)
		if removed {
			output.overlayRefresh = true
		}
	})
	return removed
}

func (m *Model) upsertHistoryMessage(index int, displayLines []string, rawLines []string) int {
	return m.upsertHistoryMessageWithTranscript(index, displayLines, rawLines, nil)
}

func (m *Model) upsertHistoryMessageWithTranscript(index int, displayLines []string, rawLines []string, transcriptLines []string, activityIDs ...[]string) int {
	return m.upsertHistoryMessageWithActivity(index, displayLines, rawLines, transcriptLines, codextui.ActivityDisclosure{}, activityIDs...)
}

func (m *Model) upsertHistoryMessageWithActivity(index int, displayLines []string, rawLines []string, transcriptLines []string, disclosure codextui.ActivityDisclosure, activityIDs ...[]string) int {
	updated := -1
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		updated = view.upsertHistoryMessageWithActivity(m.State, index, displayLines, rawLines, transcriptLines, disclosure, activityIDs...)
		output.overlayRefresh = true
	})
	return updated
}

func (m *Model) upsertHistoryCellWithActivity(index int, cell historycell.HistoryCell, displayLines []string, rawLines []string, transcriptLines []string, disclosure codextui.ActivityDisclosure, activityIDs ...[]string) int {
	updated := -1
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		updated = view.upsertHistoryCellWithActivity(m.State, index, cell, displayLines, rawLines, transcriptLines, disclosure, activityIDs...)
		output.overlayRefresh = true
	})
	return updated
}

// upsertHistoryCell derives the ordinary renderer metadata from a history
// cell and retains its output-free tool labels with the resulting message.
func (m *Model) upsertHistoryCell(index int, cell historycell.HistoryCell, width int) int {
	transcript := []string(nil)
	if transcriptCell, ok := cell.(historycell.TranscriptLinesCell); ok {
		transcript = transcriptCell.TranscriptLines(width)
	}
	var activityIDs []string
	if activityCell, ok := cell.(historycell.ActivityIDCell); ok {
		activityIDs = activityCell.ActivityIDs()
	}
	return m.upsertHistoryCellWithActivity(
		index,
		cell,
		cell.DisplayLines(width),
		cell.RawLines(),
		transcript,
		historycell.ActivityDisclosureFor(cell, width),
		activityIDs,
	)
}
