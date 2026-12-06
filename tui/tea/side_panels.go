package tea

import (
	"math"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"codex_go/features"
	codextui "codex_go/tui"
	"codex_go/tui/transcript_image"
)

// Rust parity: codex-rs/tui/src/app/owned_transcript.rs and app.rs (#58992).
//
// With the default-enabled `tui_workspace` feature, a side conversation is
// shown beside its parent instead of replacing it. Only the focused
// conversation owns the composer, so drawing both transcripts cannot change
// where input goes.

const (
	sideWorkspaceFeatureKey = "tui_workspace"
	// sideWorkspaceMinWidth mirrors Rust's 100-column threshold: narrower
	// terminals fall back to the single focused transcript.
	sideWorkspaceMinWidth = 100
	// Rust side_pane.rs GAP: the panes are separated by a single column and the
	// divider glyph is painted in that column (paint_divider), so the side pane
	// starts immediately after it instead of behind padding columns.
	sideWorkspaceDivider      = "│"
	sideWorkspaceDividerWidth = 1
	// Rust #59595 keeps the sidebar between 36 columns and the remaining space
	// after reserving 64 columns for the parent transcript plus the gap.
	sideWorkspaceMinSideWidth   = 36
	sideWorkspaceMinParentWidth = 64
	sideWorkspaceDefaultPercent = 33
)

// sideExactWidth pins the sidebar allocation at one terminal width so the
// percentage conversion cannot drift between frames (Rust #59595).
type sideExactWidth struct {
	total int
	width int
	valid bool
}

// sidePaneResize is the keyboard resize preview. previewWidth is the sidebar
// column count; the saved percent only changes when the preview is accepted.
type sidePaneResize struct {
	previewWidth int
}

func widthPercent(width int, total int) int {
	if total <= 0 {
		return sideWorkspaceDefaultPercent
	}
	percent := (width*100 + total/2) / total
	return clampModalInt(percent, 1, 99)
}

// sidebarColumns mirrors Rust sidebar_width: clamp the sidebar to at least 36
// columns and leave the parent at least 64 columns plus the one-column gap when
// the terminal allows it.
func sidebarColumns(width int, total int) int {
	maxSide := max(total-sideWorkspaceDividerWidth-sideWorkspaceMinParentWidth, sideWorkspaceMinSideWidth)
	return clampModalInt(width, sideWorkspaceMinSideWidth, maxSide)
}

func (m *Model) sideWidthPercentValue() int {
	if m == nil || m.sideWidthPercent <= 0 {
		return sideWorkspaceDefaultPercent
	}
	return clampModalInt(m.sideWidthPercent, 1, 99)
}

// sideWorkspaceWidthsForPercent splits the terminal using the saved sidebar
// width, honouring an exact column allocation at the same terminal width.
func sideWorkspaceWidthsForPercent(width int, percent int, exact sideExactWidth) (leftWidth int, rightWidth int, ok bool) {
	if width < sideWorkspaceMinWidth {
		return 0, 0, false
	}
	available := width - sideWorkspaceDividerWidth
	if available < 2 {
		return 0, 0, false
	}
	percent = clampModalInt(percent, 1, 99)
	// Rust preferred_width takes the saved percentage of the whole terminal and
	// then clamps it (side_pane.rs preferred_width/sidebar_width).
	sideWidth := sidebarColumns((width*percent+50)/100, width)
	if exact.valid && exact.total == width && widthPercent(exact.width, width) == percent {
		sideWidth = sidebarColumns(exact.width, width)
	}
	leftWidth = available - sideWidth
	if leftWidth < 1 || sideWidth < 1 {
		return 0, 0, false
	}
	return leftWidth, sideWidth, true
}

func (m *Model) sideWorkspaceEnabled() bool {
	if m == nil {
		return false
	}
	return features.Enabled(m.featureSettings, sideWorkspaceFeatureKey)
}

// sideWorkspaceWidths splits the terminal between the parent (left) and side
// (right) transcripts using the default sidebar share (Rust #59527 uses one
// third of the terminal until the user saves a width).
func sideWorkspaceWidths(width int) (leftWidth int, rightWidth int, ok bool) {
	return sideWorkspaceWidthsForPercent(width, sideWorkspaceDefaultPercent, sideExactWidth{})
}

// sidePaneLayout reports whether both transcripts are drawn and which of them
// currently owns the composer.
// sidePaneLayoutInWorkspace reports the side split as painted inside the
// workspace's conversation area, plus the column where that area starts. Rust
// side_pane::split_layout measures workspace_chat_area for the same reason.
func (m *Model) sidePaneLayoutInWorkspace() (originX int, leftWidth int, rightWidth int, sideFocused bool, ok bool) {
	originX, areaWidth := m.workspaceChatArea()
	leftWidth, rightWidth, sideFocused, ok = m.sidePaneLayout(areaWidth)
	return originX, leftWidth, rightWidth, sideFocused, ok
}

func (m *Model) sidePaneLayout(width int) (leftWidth int, rightWidth int, sideFocused bool, ok bool) {
	if m == nil {
		return 0, 0, false, false
	}
	chooser := m.sidebarChooserVisible()
	document := m.sidebarDocumentVisible()
	if !m.sideWorkspaceEnabled() || m.sidebarHidden || (m.activeSide == nil && !chooser && !document) {
		return 0, 0, false, false
	}
	if m.transcriptUnavailableForPanes() {
		return 0, 0, false, false
	}
	// Zoom shows the focused conversation full width, which is the ordinary
	// single-transcript path (Rust #59595 layout returns None when zoomed). A
	// preview is the one pane that keeps the split and takes all of it
	// (Rust #61889 sidebar::content_layout zoomed_document).
	if m.sideZoomed {
		if document {
			return 0, width, m.sidebarChooserFocused, true
		}
		return 0, 0, false, false
	}
	if m.sideResize != nil {
		leftWidth, rightWidth, ok = sideWorkspaceWidthsForPercent(width, widthPercent(m.sideResize.previewWidth, width), sideExactWidth{})
	} else {
		leftWidth, rightWidth, ok = sideWorkspaceWidthsForPercent(width, m.sideWidthPercentValue(), m.sideExactWidth)
	}
	if !ok {
		return 0, 0, false, false
	}
	if chooser {
		return leftWidth, rightWidth, true, true
	}
	if document {
		return leftWidth, rightWidth, m.sidebarChooserFocused, true
	}
	return leftWidth, rightWidth, m.activeSide.ShowingSide, true
}

// transcriptUnavailableForPanes keeps full-screen surfaces (history search,
// activity focus, modals handled by the caller) on the single-pane path so a
// pane never replaces a focused view with a stale copy.
func (m *Model) transcriptUnavailableForPanes() bool {
	if m == nil {
		return true
	}
	return m.mainFind.active() || m.activityFocus.active
}

// renderSideWorkspace draws the parent and side conversations side by side.
// Each column owns its bottom pane, so the focused conversation keeps its
// composer, status line and footer inside its own width while the inactive
// column paints its retained transcript, status and draft preview (Rust
// #58992/#59527/#61141). It returns false when the split layout does not
// apply, leaving callers on the ordinary single-conversation path.
func (m *Model) renderSideWorkspace(width int, height int) (string, bool) {
	if m == nil || m.sidePaneRendering || m.State == nil {
		return "", false
	}
	// Rust #59739 slides the sidebar from its last painted width. A detached
	// requester (tests, embedders) snaps instead of animating.
	open := m.sideWorkspaceOpen()
	fraction := m.advancePaneMotion(open, m.animationsEnabled && m.frames.attached())
	if !open {
		if fraction <= 0 || len(m.sidebarClosingLines) == 0 {
			m.sidebarClosingLines = nil
			m.sideResize = nil
			return "", false
		}
		return m.renderClosingSideWorkspace(width, height, fraction)
	}
	leftWidth, rightWidth, sideFocused, ok := m.sidePaneLayout(width)
	if !ok {
		// Rust #59595 discards a resize preview when the split layout is no
		// longer available.
		m.sideResize = nil
		return "", false
	}
	height = max(height, 1)
	m.sidePaneThreadLinks = nil
	resizing := m.sideResize != nil
	if resizing && height > 1 {
		height--
	}
	paintLeft, paintRight := m.sidePanePaintWidths(width, rightWidth, fraction)
	if m.sidebarDocumentVisible() {
		// A preview owns the sidebar exactly like the chooser does: the parent
		// conversation keeps the left column and the preview paints on the
		// right (Rust sidebar::SidebarContent::Document).
		right := strings.Split(m.renderSidebarDocument(rightWidth, height), "\n")
		for index := range right {
			right[index] = padSidePaneLine(codextui.TruncateToWidth(right[index], rightWidth), rightWidth)
		}
		m.sidebarTabStripTop = 0
		m.snapshotSidebarColumn(right, rightWidth)
		if leftWidth <= 0 {
			// Rust #61889: a zoomed document replaces the conversation, so the
			// document paints the whole workspace with no divider beside it.
			return padSideWorkspaceRows(strings.Join(fitSidebarColumn(right, paintRight, height), "\n"), width), true
		}
		left := m.renderFocusedPane(leftWidth, height)
		if paintRight != rightWidth {
			left = m.renderFocusedPane(paintLeft, height)
		}
		rendered := m.zipSidePanes(left, fitSidebarColumn(right, paintRight, height), paintLeft, height)
		if resizing {
			rendered += "\n" + m.sideResizeHint(paintRight)
		}
		return padSideWorkspaceRows(rendered, width), true
	}
	if m.sidebarChooserVisible() {
		// The chooser belongs to the parent conversation, so the live
		// conversation keeps the left column while the list paints on the
		// right (Rust #59739).
		left := m.renderFocusedPane(leftWidth, height)
		right := strings.Split(m.renderSidebarChooser(rightWidth, height), "\n")
		for index := range right {
			right[index] = padSidePaneLine(codextui.TruncateToWidth(right[index], rightWidth), rightWidth)
		}
		// Rust #59928 paints the strip on the pane's first row; record which
		// screen row that is so the pointer hit test follows the painted
		// origin.
		if m.sidebarTabStripVisible() {
			m.sidebarTabStripTop = 0
		}
		m.snapshotSidebarColumn(right, rightWidth)
		if paintRight != rightWidth {
			left = m.renderFocusedPane(paintLeft, height)
		}
		rendered := m.zipSidePanes(left, fitSidebarColumn(right, paintRight, height), paintLeft, height)
		if resizing {
			rendered += "\n" + m.sideResizeHint(paintRight)
		}
		return padSideWorkspaceRows(rendered, width), true
	}
	side := m.activeSide
	if side == nil {
		return "", false
	}
	sideFocused = side.ShowingSide
	// Rust #59784/#59928 paints the sibling tabs on the side pane's first row.
	// The strip costs the right column one row, whichever side is focused.
	strip := m.sidebarTabStripVisible()
	rightHeight := height
	if strip && rightHeight > 1 {
		rightHeight--
	}
	var leftLines, rightLines []string
	if sideFocused {
		var parentFirst int
		leftLines, parentFirst, side.ParentViewMax = m.renderPassiveSidePane(side, false, leftWidth, height)
		rightLines = m.renderFocusedPane(rightWidth, rightHeight)
		// The live conversation is painted in the right column, below the
		// pane's tab strip when it owns one.
		m.offsetFocusedPanePointer(leftWidth+ansi.StringWidth(sideWorkspaceDivider), 0)
		if strip {
			m.offsetFocusedPanePointer(0, 1)
		}
		// The inactive pane stays parked at the rows it painted; the focused
		// pane follows its transcript viewport (Rust #59527).
		side.ParentScroll = parentFirst
		side.SideScroll = m.transcript.YOffset
	} else {
		var sideFirst int
		leftLines = m.renderFocusedPane(leftWidth, height)
		rightLines, sideFirst, side.SideViewMax = m.renderPassiveSidePane(side, true, rightWidth, rightHeight)
		side.SideScroll = sideFirst
		side.ParentScroll = m.transcript.YOffset
	}
	stripOffset := 0
	if strip {
		stripRow := padSidePaneLine(m.renderSidebarTabStrip(rightWidth), rightWidth)
		rightLines = append([]string{stripRow}, rightLines...)
		m.sidebarTabStripTop = 0
		stripOffset = 1
	}
	m.snapshotSidebarColumn(rightLines, rightWidth)
	if paintRight != rightWidth {
		// Re-render both columns at the sliding width; the snapshot keeps the
		// settled column for a reversed or closing slide.
		if sideFocused {
			leftLines, _, side.ParentViewMax = m.renderPassiveSidePane(side, false, paintLeft, height)
			rightLines = m.renderFocusedPane(paintRight, rightHeight)
			m.offsetFocusedPanePointer(paintLeft+ansi.StringWidth(sideWorkspaceDivider), 0)
			if strip {
				m.offsetFocusedPanePointer(0, 1)
			}
		} else {
			leftLines = m.renderFocusedPane(paintLeft, height)
			rightLines, _, side.SideViewMax = m.renderPassiveSidePane(side, true, paintRight, rightHeight)
		}
		if strip {
			stripRow := padSidePaneLine(m.renderSidebarTabStrip(paintRight), paintRight)
			rightLines = append([]string{stripRow}, rightLines...)
		}
	}
	if !sideFocused {
		// The passive column is the only one that can hold a watch-only reader.
		m.recordSidePaneThreadLinks(side, rightLines[stripOffset:], paintLeft+ansi.StringWidth(sideWorkspaceDivider), stripOffset)
	}
	rendered := m.zipSidePanes(leftLines, fitSidebarColumn(rightLines, paintRight, height), paintLeft, height)
	if resizing {
		rendered += "\n" + m.sideResizeHint(paintRight)
	}
	return padSideWorkspaceRows(rendered, width), true
}

// renderClosingSideWorkspace paints the retained right column shrinking toward
// zero after the pane closed, so the sidebar slides out instead of vanishing
// (Rust #59739 PaneMotion).
func (m *Model) renderClosingSideWorkspace(width int, height int, fraction float64) (string, bool) {
	height = max(height, 1)
	settled := m.sidebarClosingWidth
	if settled <= 0 || len(m.sidebarClosingLines) == 0 {
		m.sidebarClosingLines = nil
		return "", false
	}
	paintRight := int(math.Round(float64(settled) * fraction))
	if paintRight <= 0 {
		m.sidebarClosingLines = nil
		return "", false
	}
	m.sidePaneThreadLinks = nil
	paintLeft := max(width-ansi.StringWidth(sideWorkspaceDivider)-paintRight, 1)
	left := m.renderFocusedPane(paintLeft, height)
	rendered := m.zipSidePanes(left, fitSidebarColumn(m.sidebarClosingLines, paintRight, height), paintLeft, height)
	return padSideWorkspaceRows(rendered, width), true
}

// padSideWorkspaceRows pads every split row to the terminal width. The panes
// are returned as the whole frame, so nothing else pads their right edge.
func padSideWorkspaceRows(block string, width int) string {
	rows := strings.Split(block, "\n")
	for index := range rows {
		rows[index] = padSidePaneLine(rows[index], width)
	}
	return strings.Join(rows, "\n")
}

// sideWorkspaceHeight is the frame height the split columns may claim. Inline
// mode keeps one row free so the frame cannot scroll the terminal, matching
// transcriptHeightForLayout.
func (m *Model) sideWorkspaceHeight() int {
	height := firstPositive(m.height, defaultHeight)
	if !m.ownedScreen && height > 1 {
		height--
	}
	return height
}

// renderFocusedPane paints the live conversation inside one column. The frame
// is rebuilt at the pane size so its composer, status line, footer and any
// inline picker stay inside the pane like Rust's per-pane bottom pane.
func (m *Model) renderFocusedPane(width int, height int) (lines []string) {
	width = max(width, 1)
	height = max(height, 1)
	previousWidth := firstPositive(m.width, defaultWidth)
	previousHeight := firstPositive(m.height, defaultHeight)
	// Only the conversation content is capped; the split geometry and the
	// pane's own rect keep the terminal's column budget (Rust #65216
	// paint_companion / conversation_area).
	contentWidth := max(m.conversationWidth(width), 1)
	m.sidePaneRendering = true
	defer func() {
		m.sidePaneRendering = false
		m.applyLayoutSize(previousWidth, previousHeight)
	}()
	m.applyLayoutSize(contentWidth, height)
	body := m.viewString()
	// The focused transcript viewport is the pane's, not the full frame's, so
	// pointer bounds keep matching the painted rows after the size is restored.
	focusedTranscriptHeight := m.transcript.Height
	m.applyLayoutSize(previousWidth, previousHeight)
	m.transcript.Height = focusedTranscriptHeight
	lines = strings.Split(body, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for index := range lines {
		// JoinVertical pads every row to the widest section; a long status or
		// notice row must not widen the pane past its column (Rust clips each
		// pane to its rect).
		lines[index] = padSidePaneLine(codextui.TruncateToWidth(lines[index], width), width)
	}
	blank := strings.Repeat(" ", width)
	for len(lines) < height {
		lines = append(lines, blank)
	}
	return lines
}

// renderPassiveSidePane paints one column of a split where that conversation
// no longer owns the composer: the windowed transcript, the dimmed status, the
// parked draft preview, and the blank hint row (Rust #61141).
func (m *Model) renderPassiveSidePane(side *activeSideConversation, sidePassive bool, width int, height int) ([]string, int, int) {
	threadID := side.ParentThreadID
	messages := side.ParentMessages
	draft := side.ParentDraft
	first := sidePaneTail
	if side.ParentInteractionSaved {
		first = side.ParentScroll
	}
	if sidePassive {
		threadID = side.SideThreadID
		messages = side.SideMessages
		draft = side.SideDraft
		first = sidePaneTail
		if side.SideInteractionSaved {
			first = side.SideScroll
		}
	}
	cache := &transcriptMessageCache{}
	// The passive pane keeps its rect but caps the content it paints, so the
	// neighboring conversation's width stays untouched (Rust #65216
	// paint_companion).
	contentWidth := max(m.conversationWidth(width), 1)
	content := m.renderSidePaneContent(cache, threadID, messages, contentWidth)
	var rows []string
	var clamped, maxFirst int
	if sidePassive && watchOnlySidePane(side) {
		rows, clamped, maxFirst = m.composeWatchOnlySidePane(content, contentWidth, height, first)
	} else {
		rows, clamped, maxFirst = m.composeSidePane(threadID, content, m.paneStatusForThread(threadID), draft, contentWidth, height, first)
	}
	for index := range rows {
		// A pane must never paint past the divider, even when a transcript row
		// (a table or an unbreakable token) is wider than its column.
		rows[index] = padSidePaneLine(codextui.TruncateToWidth(rows[index], width), width)
	}
	return rows, clamped, maxFirst
}

// offsetFocusedPanePointer moves the focused conversation's recorded pointer
// rows, selection regions and caret into split-frame coordinates.
func (m *Model) offsetFocusedPanePointer(x int, y int) {
	if m == nil || (x == 0 && y == 0) {
		return
	}
	m.offsetConversationPointerRows(x, y)
	if m.transcriptSelectionRegion.h > 0 {
		m.transcriptSelectionRegion.x += x
		m.transcriptSelectionRegion.y += y
	}
	if m.transcriptSelection.active {
		m.transcriptSelection.anchorX += x
		m.transcriptSelection.anchorY += y
		m.transcriptSelection.endX += x
		m.transcriptSelection.endY += y
	}
	for row, hit := range m.transcriptDisclosureHits {
		hit.start += x
		hit.end += x
		m.transcriptDisclosureHits[row] = hit
	}
}

// sideResizeHint mirrors the resize-mode keyboard hints Rust shows while the
// divider preview is active.
func (m *Model) sideResizeHint(sideWidth int) string {
	percent := widthPercent(sideWidth, max(m.width, 1))
	hint := "Resize panes \u00b7 " + strconv.Itoa(sideWidth) + " cols (" + strconv.Itoa(percent) + "%) \u00b7 "
	hint += "\u2190/\u2192 or h/l move \u00b7 shift+\u2190/\u2192 10 cols \u00b7 enter/esc save"
	return codextui.TruncateWithEllipsis(hint, max(m.width, 1))
}

// renderSidePaneContent renders one pane's transcript without its retained
// status or draft; the pane composition paints those as fixed bottom rows
// (Rust #61141 keeps them out of the scrolling transcript).
func (m *Model) renderSidePaneContent(cache *transcriptMessageCache, threadID string, messages []codextui.Message, width int) string {
	if m == nil || m.State == nil || width <= 0 {
		return ""
	}
	paneState := *m.State
	paneState.Messages = messages
	// Static image placements belong to the focused transcript; pane text keeps
	// the message content without publishing a second set of placements.
	noImages := func(codextui.Message, bool) *transcript_image.TranscriptImage { return nil }
	content, _, _, _ := renderTranscriptLayout(
		cache,
		&paneState,
		m.rawOutput,
		width,
		m.activeTUITheme(),
		false,
		nil,
		m.sessionCWD,
		m.showRawReasoning,
		noImages,
		m.transcriptDisclosureLayoutEnabled(),
		false,
		"sidepane|"+threadID,
	)
	return content
}

func (m *Model) paneStatusForThread(threadID string) string {
	if m == nil {
		return ""
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ""
	}
	return strings.TrimSpace(m.paneStatusText[threadID])
}

// renderDimmedPaneStatus wraps an inactive pane's status to the pane width and
// dims it, mirroring Rust #61141's unfocused treatment (no hyperlinks).
func (m *Model) renderDimmedPaneStatus(threadID string, status string, width int, maxRows int) string {
	status = strings.TrimSpace(status)
	if status == "" || width <= 0 || maxRows <= 0 {
		return ""
	}
	// Structured status content reflows with its colours intact (Rust #61141).
	if m != nil {
		if spans := m.paneStatusSpans[strings.TrimSpace(threadID)]; len(spans) > 0 {
			rows := wrapPaneStatusSpans(spans, width)
			if len(rows) > maxRows {
				rows = rows[:maxRows]
			}
			if len(rows) > 0 {
				return strings.Join(rows, "\n")
			}
		}
		if styled := strings.TrimSpace(m.paneStatusStyled[strings.TrimSpace(threadID)]); styled != "" &&
			codextui.DisplayWidth(styled) <= width {
			return "\x1b[2m" + styled + "\x1b[0m"
		}
	}
	rows := codextui.WrapLine(status, codextui.WrapOptions{Width: width, BreakWords: true})
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	for i, row := range rows {
		rows[i] = "\x1b[2m" + codextui.TruncateWithEllipsis(row, width) + "\x1b[0m"
	}
	return strings.Join(rows, "\n")
}

// sidePaneComposerHeightLimit mirrors Rust #61141's composer_height_limit: the
// inactive composer may claim up to two thirds of the pane, or eight rows on
// short panes when they fit.
func sidePaneComposerHeightLimit(height int) int {
	if height <= 0 {
		return 0
	}
	limit := height * 2 / 3
	if limit < 8 {
		limit = 8
	}
	if limit > height {
		limit = height
	}
	return limit
}

// sidePaneFooterCap mirrors the footer cap Rust derives from the composer
// limit: clamp((limit+2)/4, 2, 4).
func sidePaneFooterCap(height int) int {
	cap := (sidePaneComposerHeightLimit(height) + 2) / 4
	if cap < 2 {
		cap = 2
	}
	if cap > 4 {
		cap = 4
	}
	return cap
}

// paneStatusRowBudget mirrors Rust #61141's FooterLayout allocation for an
// unfocused side pane. The composer keeps its rows and one hint row stays
// reserved, so the status may use whatever the footer cap leaves; a pane with
// no room reports zero rows instead of squeezing the transcript out.
func paneStatusRowBudget(height int) int {
	if height <= 0 {
		return 0
	}
	composer := min(max(height-1, 0), 3)
	available := max(height-composer, 0)
	cap := min(sidePaneFooterCap(height), available)
	status := cap - 1
	if status < 0 {
		status = 0
	}
	return status
}

// sidePaneFrame is the fixed row allocation of one side pane: the scrolling
// transcript keeps the rest, and the bottom rows hold the retained status, the
// inactive composer preview, and a blank hint row (Rust #61141).
type sidePaneFrame struct {
	transcript int
	status     int
	composer   int
	hint       int
}

func sidePaneFrameFor(height int) sidePaneFrame {
	if height <= 0 {
		return sidePaneFrame{transcript: 1}
	}
	status := paneStatusRowBudget(height)
	composer := min(max(height-1, 0), 3)
	hint := 0
	if height-status-composer >= 1 {
		hint = 1
	}
	// Rust leaves one separator row between the transcript and the footer.
	transcript := height - status - composer - hint - 1
	for transcript < 1 && composer > 0 {
		composer--
		transcript = height - status - composer - hint - 1
	}
	if transcript < 1 && hint > 0 {
		hint = 0
		transcript = height - status - composer - hint - 1
	}
	if transcript < 1 {
		transcript = 1
	}
	return sidePaneFrame{transcript: transcript, status: status, composer: composer, hint: hint}
}

// watchOnlySidePaneFrame is Rust #62157's watch-only reader: the pane has no
// composer and no status line, so the transcript owns the column below the
// reader's heading row.
func watchOnlySidePaneFrame(height int) sidePaneFrame {
	if height <= 1 {
		return sidePaneFrame{transcript: 1}
	}
	return sidePaneFrame{transcript: height - 2, hint: 1}
}

// composeWatchOnlySidePane paints a read-only subagent transcript without the
// composer, draft preview, or status rows a side chat reserves.
func (m *Model) composeWatchOnlySidePane(content string, width int, height int, first int) ([]string, int, int) {
	lines, clamped, maxFirst := sidePaneWindow(content, m.sidebarReaderTranscriptRows(height), first)
	rows := make([]string, 0, height)
	// Rust paint_agent_reader: the reader's first row advertises Escape's
	// destination, so the transcript below it keeps no misleading back hint.
	rows = append(rows, "\x1b[2m"+m.watchOnlyReaderHeading()+"\x1b[0m")
	matchRow := -1
	if row, ok := m.sidebarReaderFind.selected(); ok {
		matchRow = row
	}
	for index, line := range lines {
		row := clamped + index
		// A pointer drag selects cells in the reader's own transcript.
		if from, to, ok := m.sidebarReaderSelection.spanFor(row, codextui.DisplayWidth(line)); ok {
			line = highlightDisplayCells(line, from, to)
		}
		if row == matchRow {
			line = reverseVideoTranscriptLine(line)
		}
		rows = append(rows, line)
	}
	footer := m.sidebarWatchOnlyReaderFooter(width)
	if m.sidebarReaderFind.active() && height > 1 {
		// Rust paints the Find bar in the row the hints normally use, at the
		// bottom of the reader column.
		for len(rows) < height-1 {
			rows = append(rows, "")
		}
		footer = m.sidebarReaderFind.barLine(width)
	}
	for len(rows) < max(height-1, 0) {
		rows = append(rows, "")
	}
	if height > 1 {
		rows = append(rows, "\x1b[2m"+footer+"\x1b[0m")
	}
	if len(rows) > height {
		rows = rows[:height]
	}
	return rows, clamped, maxFirst
}

func (m *Model) sidebarWatchOnlyReaderFooter(width int) string {
	if m == nil {
		return ""
	}
	if !m.sidebarReaderFocused {
		return fitSidebarChooserHints([]string{m.sidebarFocusHintText(false)}, width)
	}
	up := m.sidebarDocumentSingleKeyHint("pager", "scroll_up")
	down := m.sidebarDocumentSingleKeyHint("pager", "scroll_down")
	hints := make([]string, 0, 3)
	if up != "" && down != "" {
		hints = append(hints, up+"/"+down+" read")
	}
	if find := m.sidebarDocumentSingleKeyHint("pager", "find"); find != "" {
		hints = append(hints, find+" find")
	} else if find := m.sidebarDocumentSingleKeyHint("global", "find_transcript"); find != "" {
		hints = append(hints, find+" find")
	}
	if selectHint := m.sidebarDocumentKeyHint("global", "select_transcript"); selectHint != "" {
		hints = append(hints, selectHint+" select")
	}
	return fitSidebarChooserHints(hints, width)
}

func (m *Model) sidebarDocumentSingleKeyHint(context string, action string) string {
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, context, action)
	for _, binding := range bindings {
		binding = strings.TrimSpace(binding)
		if binding == "" || strings.Contains(binding, " ") {
			continue
		}
		return codextui.KeybindingDisplayLabel(binding)
	}
	return ""
}

// composeSidePane builds exactly `height` rows: the windowed transcript, the
// dimmed retained status, the inactive draft preview, and a blank hint row.
func (m *Model) composeSidePane(threadID string, content string, status string, draft string, width int, height int, first int) ([]string, int, int) {
	frame := sidePaneFrameFor(height)
	lines, clamped, maxFirst := sidePaneWindow(content, frame.transcript, first)
	rows := make([]string, 0, height)
	rows = append(rows, lines...)
	for len(rows) < frame.transcript {
		rows = append(rows, "")
	}
	// Rust paints the inactive column bottom-up like the live one: one blank
	// row, the composer (draft preview), the dimmed retained status, then the
	// blank hint row.
	// Rust side_pane::paint_companion reserves this row as plain space: the
	// parked pane never paints a follow control, that affordance belongs to
	// the focused transcript's composer gap.
	rows = append(rows, "")
	// A multi-row composer insets its text by one row, so the preview starts
	// on the composer's second row exactly like the live composer
	// (side_pane.rs: inset = composer_height > 1).
	if frame.composer > 1 {
		rows = append(rows, "")
	}
	rows = append(rows, m.renderDimmedPaneDraft(draft, width, max(frame.composer-1, 1))...)
	for len(rows) < frame.transcript+1+frame.composer {
		rows = append(rows, "")
	}
	if frame.status > 0 {
		if statusRows := m.renderDimmedPaneStatus(threadID, status, width, frame.status); statusRows != "" {
			rows = append(rows, strings.Split(statusRows, "\n")...)
		}
	}
	for len(rows) < height {
		rows = append(rows, "")
	}
	if len(rows) > height {
		rows = rows[:height]
	}
	return rows, clamped, maxFirst
}

// renderDimmedPaneDraft previews the inactive conversation's draft inside the
// rows reserved for its composer.
func (m *Model) renderDimmedPaneDraft(draft string, width int, maxRows int) []string {
	draft = strings.TrimRight(draft, "\r\n")
	if strings.TrimSpace(draft) == "" || width <= 2 || maxRows <= 0 {
		return nil
	}
	inner := max(width-2, 1)
	wrapped := make([]string, 0, maxRows)
	for _, line := range strings.Split(draft, "\n") {
		wrapped = append(wrapped, codextui.WrapLine(line, codextui.WrapOptions{Width: inner, BreakWords: true})...)
		if len(wrapped) >= maxRows {
			break
		}
	}
	if len(wrapped) > maxRows {
		wrapped = wrapped[:maxRows]
	}
	rows := make([]string, 0, len(wrapped))
	for index, row := range wrapped {
		prefix := "  "
		if index == 0 {
			prefix = "\u203a "
		}
		rows = append(rows, "\x1b[2m"+prefix+codextui.TruncateWithEllipsis(row, inner)+"\x1b[0m")
	}
	return rows
}

// zipSidePanes joins two already-composed panes row by row, padding the left
// column to the divider.
func (m *Model) zipSidePanes(left []string, right []string, leftWidth int, height int) string {
	if height <= 0 {
		return ""
	}
	divider := m.sideDividerCell()
	rows := make([]string, 0, height)
	for index := 0; index < height; index++ {
		line := ""
		if index < len(left) {
			line = left[index]
		}
		content := ""
		if index < len(right) {
			content = right[index]
		}
		rows = append(rows, padSidePaneLine(line, leftWidth)+divider+content)
	}
	return strings.Join(rows, "\n")
}

// sideDividerCell paints the divider the way Rust side_pane::paint_divider does:
// dim unless the pointer hovers it or a width preview (drag or keyboard resize)
// is active, which switches it to the theme accent.
func (m *Model) sideDividerCell() string {
	if m != nil && (m.sideDividerHover || m.sideResize != nil || m.sideDrag != nil) {
		return transcriptDisclosureAccentSGR() + sideWorkspaceDivider + "\x1b[0m"
	}
	return "\x1b[2m" + sideWorkspaceDivider + "\x1b[22m"
}

// prependSidePaneRow paints the sibling tab strip above the side transcript,
// matching Rust #59784's placement. The pane keeps a fixed height, so the
// added row drops the last one.
func prependSidePaneRow(lines []string, row string) []string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, row)
	return append(out, lines...)
}

// joinSidePanes draws each pane window, pads the left column to the divider,
// and renders exactly `height` rows. first is the index of the first painted
// row, or sidePaneTail to keep the pane pinned to its latest output. The
// returned maxes bound later wheel scrolling for that pane.
func joinSidePanes(left string, right string, leftWidth int, height int, leftFirst int, rightFirst int) (string, int, int, int, int) {
	if height <= 0 {
		height = 1
	}
	leftLines, leftClamped, leftMax := sidePaneWindow(left, height, leftFirst)
	rightLines, rightClamped, rightMax := sidePaneWindow(right, height, rightFirst)
	rows := make([]string, 0, height)
	for index := 0; index < height; index++ {
		line := ""
		if index < len(leftLines) {
			line = padSidePaneLine(leftLines[index], leftWidth)
		} else {
			line = strings.Repeat(" ", leftWidth)
		}
		content := ""
		if index < len(rightLines) {
			content = rightLines[index]
		}
		rows = append(rows, line+sideWorkspaceDivider+content)
	}
	return strings.Join(rows, "\n"), leftClamped, rightClamped, leftMax, rightMax
}

// padSidePaneLine pads a styled transcript row to the pane width. Transcript
// rows carry SGR sequences, so the padding must measure the rendered width
// rather than the raw text.
func padSidePaneLine(line string, width int) string {
	if width <= 0 {
		return ""
	}
	padding := width - ansi.StringWidth(line)
	if padding <= 0 {
		return line
	}
	return line + strings.Repeat(" ", padding)
}

// sidePaneTail keeps an untouched pane pinned to its latest output, matching
// the tail view the split layout used before per-pane scrolling (Rust #59527).
const sidePaneTail = -1

// sidePaneWindow returns the visible rows of one pane plus the clamped
// first-row index and the largest index this content allows. Wheel-up lowers
// the first row; sidePaneTail follows the newest rows.
func sidePaneWindow(content string, limit int, first int) ([]string, int, int) {
	if limit <= 0 || content == "" {
		return nil, 0, 0
	}
	lines := strings.Split(content, "\n")
	maxFirst := max(len(lines)-limit, 0)
	if first == sidePaneTail {
		first = maxFirst
	}
	first = min(max(first, 0), maxFirst)
	end := min(first+limit, len(lines))
	return lines[first:end], first, maxFirst
}

// recordSidePaneThreadLinks keeps the saved-conversation links painted in the
// passive side pane. The pane is composited from pre-padded rows, so the links
// are shifted into absolute frame coordinates for the pointer hit test.
func (m *Model) recordSidePaneThreadLinks(side *activeSideConversation, rows []string, x int, y int) {
	if m == nil || side == nil || !side.WatchOnly || len(rows) == 0 {
		return
	}
	links := threadLinkRanges(strings.Join(rows, "\n"))
	if len(links) == 0 {
		return
	}
	out := make(map[int][]regionThreadLink, len(links))
	for row, rowLinks := range links {
		for _, link := range rowLinks {
			out[y+row] = append(out[y+row], regionThreadLink{
				Start:    x + link.Start,
				End:      x + link.End,
				ThreadID: link.ThreadID,
			})
		}
	}
	if len(out) > 0 {
		m.sidePaneThreadLinks = out
	}
}
