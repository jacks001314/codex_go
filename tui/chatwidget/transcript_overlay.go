package chatwidget

import (
	"codex_go/tui/keymsg"
	mousemsg "codex_go/tui/mousemsg"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/viewport"
	bubbletea "charm.land/bubbletea/v2"
	"github.com/mattn/go-runewidth"

	codextui "codex_go/tui"
	"codex_go/utils"
)

const (
	PagerScrollUp     = "scroll_up"
	PagerScrollDown   = "scroll_down"
	PagerPageUp       = "page_up"
	PagerPageDown     = "page_down"
	PagerHalfPageUp   = "half_page_up"
	PagerHalfPageDown = "half_page_down"
	PagerJumpTop      = "jump_top"
	PagerJumpBottom   = "jump_bottom"
	PagerFind         = "find"

	defaultOverlayWidth  = 80
	defaultOverlayHeight = 24
	minOverlayBodyHeight = 1

	reverseVideoOn  = "\x1b[7m"
	reverseVideoOff = "\x1b[27m"
)

// TranscriptOverlay mirrors Rust chatwidget's Ctrl+T transcript pager: a
// fullscreen transcript view whose scroll position follows the tail only when
// already at the bottom.
type TranscriptOverlay struct {
	viewport viewport.Model
	width    int
	height   int
	content  string
	title    string
	// navigationHint/actionsHint are the pager's two help rows (Rust
	// pager_overlay::transcript::render_hints). The owner resolves key bindings.
	navigationHint string
	actionsHint    string
	// browsingFooter is the prompt-browsing footer (Rust
	// pager_overlay::transcript::browsing_footer). It replaces the pager help
	// rows only while no interaction owns the overlay, so a pending selection or
	// an active find bar keeps its own hints (Rust #65156).
	browsingFooter    [2]string
	hasBrowsingFooter bool
	// highlightStart/highlightEnd bound the 0-based, end-exclusive content line
	// range drawn in reverse video (Rust PagerView::set_highlight_cell).
	highlightStart int
	highlightEnd   int
	hasHighlight   bool
	// mouseScroll mirrors Rust #50209: the transcript pager applies
	// `tui.mouse_scroll_speed` to each wheel event and keeps the fractional
	// remainder for the next event.
	mouseScroll codextui.MouseScrollAccumulator
	// find is the Ctrl+T pager's find bar (Rust transcript_view::search).
	find transcriptFind
	// findVimEnabled opts the find filter into Vim editing (Rust #65368). It is
	// a preference rather than session state, so cancelling a search keeps it.
	findVimEnabled bool
	// pinnedHeader is a presentation-only top row holding the prompt of the
	// first visible answer (Rust transcript_view::prompt_header). It is chrome:
	// it never joins the content, so copy, find and export stay exact.
	pinnedHeader string
	// staticPager marks Rust's StaticOverlay (Overlay::new_static_with_lines):
	// the /diff-style pager with a "/ TITLE" header, "~" filler, a rule that
	// carries the percentage and a two-row hint block, anchored at the top.
	staticPager bool
	// plainLines caches the ANSI-stripped content rows used by keyboard and
	// mouse selection (#57221-#57224).
	plainLines []string
	// tables caches the rendered Markdown table grids recovered from
	// plainLines (Rust transcript_view text layout table cells, #61380/#61422).
	tables []tableLayout
	// blocks caches the Markdown block tree recovered from plainLines
	// (Rust select_mode Scope::Block, #63047).
	blocks []markdownBlock
	// messageRanges bounds each rendered message so recovered heading sections
	// never cross into the next message.
	messageRanges [][2]int
	// selectMode is Rust transcript_view::SelectMode over this pager's rows.
	selectMode selectModeState
	// dragActive keeps a mouse drag extending the current selection.
	dragActive bool
	// pressedLink is the link under an unmodified plain press. It survives
	// same-cell motion and opens only when the pointer stays until release
	// (Rust #46884/#70404).
	pressedLink    string
	pressedLinkRow int
	hasPointer     bool
	pointerX       int
	pointerY       int
	// OnOpenLink receives a link destination activated by a stationary plain
	// click on the pager. The owning TUI model dispatches thread, document and
	// web targets so chatwidget stays independent of the app package.
	OnOpenLink func(destination string) bubbletea.Cmd
	// OnOpenLinkAt additionally receives the content row of the activated
	// link. The TUI uses it to bind a Cloud document link to the environment
	// of the message that rendered that row (Rust #70212).
	OnOpenLinkAt func(destination string, contentRow int) bubbletea.Cmd
	// dragOriginRow is the pointer row where the drag started. A horizontal drag
	// on an edge row must not start autoscroll (Rust #47137).
	dragOriginRow int
	// dragMovedVertically becomes sticky once the pointer visits another row, so a
	// vertical drag can return to its starting edge and still autoscroll.
	dragMovedVertically bool
	// lastClick/lastClickAt track the multi-click gesture so double-click marks a
	// word and triple-click marks a row (Rust text_selection::click_count).
	lastClickAt    time.Time
	lastClickCol   int
	lastClickRow   int
	lastClickCount int
}

func NewTranscriptOverlay(width int, height int, content string) *TranscriptOverlay {
	return NewTranscriptOverlayWithTitle(width, height, content, "T R A N S C R I P T")
}

func NewTranscriptOverlayWithTitle(width int, height int, content string, title string) *TranscriptOverlay {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "T R A N S C R I P T"
	}
	overlay := &TranscriptOverlay{
		title:          title,
		navigationHint: "↑/↓ to scroll · pgup/pgdn to page · home/end to jump",
		actionsHint:    "q close · f3 find · esc browse prompts",
		mouseScroll:    codextui.NewMouseScrollAccumulator(nil),
	}
	overlay.Resize(width, height)
	overlay.SetContent(content)
	overlay.viewport.GotoBottom()
	return overlay
}

// NewStaticPagerOverlay builds Rust's StaticOverlay for `/diff` and the other
// full-screen static pagers: the content starts at the top and the hint block
// only advertises the close key.
func NewStaticPagerOverlay(width int, height int, content string, title string) *TranscriptOverlay {
	overlay := &TranscriptOverlay{
		title:          strings.TrimSpace(title),
		navigationHint: "↑/↓ to scroll · pgup/pgdn to page · home/end to jump",
		actionsHint:    "q close",
		staticPager:    true,
		mouseScroll:    codextui.NewMouseScrollAccumulator(nil),
	}
	overlay.Resize(width, height)
	overlay.SetContent(content)
	overlay.viewport.SetYOffset(0)
	return overlay
}

func (o *TranscriptOverlay) Resize(width int, height int) {
	if o == nil {
		return
	}
	width = firstPositive(width, defaultOverlayWidth)
	height = firstPositive(height, defaultOverlayHeight)
	// Avoid re-laying-out the viewport (and re-wrapping the content) on every
	// frame when the terminal size is unchanged. Content changes are delivered
	// separately through SetContent, which preserves the scroll position.
	if o.viewport.Width() > 0 && o.width == width && o.height == height {
		return
	}
	bodyHeight := o.bodyHeightFor(height)

	follow := o.content == "" || o.viewport.AtBottom()
	offset := o.viewport.YOffset()
	if o.viewport.Width() <= 0 {
		o.viewport = viewport.New(viewport.WithWidth(width), viewport.WithHeight(bodyHeight))
		// Rust #50209: the wheel is handled by the overlay itself so the
		// configurable speed (and its fractional accumulation) applies; the
		// viewport's fixed three-row wheel handling stays off.
		o.viewport.MouseWheelEnabled = false
	} else {
		o.viewport.SetWidth(width)
		o.viewport.SetHeight(bodyHeight)
	}
	o.width = width
	o.height = height
	o.viewport.SetContent(o.viewContent())
	if follow {
		o.viewport.GotoBottom()
	} else {
		o.viewport.SetYOffset(offset)
	}
	// Rust #63056: a resize can leave the selection caret offscreen, so the
	// viewport reveals it again after the new height is applied.
	if o.selectMode.active {
		o.revealSelectionCursor()
	}
}

// bodyHeightFor reports the content rows for a total overlay height. A pinned
// prompt header adds one chrome row above the content (Rust
// transcript_view::prompt_header reserves the top row of the view area).
func (o *TranscriptOverlay) bodyHeightFor(height int) int {
	bodyHeight := height - 3
	if o.staticPager {
		// header + separator + two hint rows + one blank row.
		bodyHeight = height - 5
	} else if o.pinnedHeader != "" {
		bodyHeight--
	}
	if bodyHeight < minOverlayBodyHeight {
		bodyHeight = minOverlayBodyHeight
	}
	return bodyHeight
}

// SetPinnedHeader installs the presentation-only top row that keeps the
// preceding prompt visible above an answer (Rust
// transcript_view::prompt_header). An empty line removes the row and returns
// its height to the content.
func (o *TranscriptOverlay) SetPinnedHeader(line string) {
	if o == nil || o.staticPager {
		return
	}
	line = strings.TrimRight(line, "\r\n")
	if line == o.pinnedHeader {
		return
	}
	follow := o.viewport.AtBottom()
	offset := o.viewport.YOffset()
	o.pinnedHeader = line
	o.viewport.SetHeight(o.bodyHeightFor(firstPositive(o.height, defaultOverlayHeight)))
	if follow {
		o.viewport.GotoBottom()
	} else {
		o.viewport.SetYOffset(offset)
	}
	// The header steals a content row; keep the selection caret visible
	// (Rust #63056).
	if o.selectMode.active {
		o.revealSelectionCursor()
	}
}

// PinnedHeader reports the installed header row, if any.
func (o *TranscriptOverlay) PinnedHeader() string {
	if o == nil {
		return ""
	}
	return o.pinnedHeader
}

// headerRows counts the chrome rows between the title and the content.
func (o *TranscriptOverlay) headerRows() int {
	if o == nil || o.staticPager || o.pinnedHeader == "" {
		return 0
	}
	return 1
}

// SetHints installs the resolved two-row pager help text. Restoring the pager
// hints also drops any browsing footer (Rust restore_bookmark).
func (o *TranscriptOverlay) SetHints(navigation string, actions string) {
	if o == nil {
		return
	}
	o.navigationHint = strings.TrimSpace(navigation)
	o.actionsHint = strings.TrimSpace(actions)
	o.hasBrowsingFooter = false
	o.browsingFooter = [2]string{}
}

// SetBrowsingHints installs the prompt-browsing footer that replaces the pager
// help rows while the browser owns the overlay.
func (o *TranscriptOverlay) SetBrowsingHints(navigation string, actions string) {
	if o == nil {
		return
	}
	o.browsingFooter = [2]string{strings.TrimSpace(navigation), strings.TrimSpace(actions)}
	o.hasBrowsingFooter = true
}

// HasActiveInteraction reports whether the view owns the keyboard right now
// (Rust transcript_view::has_active_interaction): a selection, a search, or an
// activity focus. Chrome that belongs to passive browsing, such as the browsing
// footer, yields to it.
func (o *TranscriptOverlay) HasActiveInteraction() bool {
	if o == nil {
		return false
	}
	return o.selectMode.active || o.find.active()
}

func (o *TranscriptOverlay) SetContent(content string) {
	if o == nil {
		return
	}
	content = strings.TrimRight(content, "\r\n")
	if strings.TrimSpace(content) == "" && !o.staticPager {
		content = "No messages yet."
	}
	follow := o.content == "" || o.viewport.AtBottom()
	offset := o.viewport.YOffset()
	o.content = content
	o.refreshPlainLines()
	o.viewport.SetContent(o.viewContent())
	if o.staticPager {
		o.viewport.SetYOffset(offset)
		return
	}
	if follow {
		o.viewport.GotoBottom()
		if o.find.active() {
			o.refreshFindMatches()
		}
		return
	}
	o.viewport.SetYOffset(offset)
	if o.find.active() {
		o.refreshFindMatches()
	}
}

// SetHighlightRange highlights content lines [start, end) (0-based, end
// exclusive) in reverse video, mirroring the selected user message in Rust's
// backtrack preview. An empty or inverted range clears the highlight.
func (o *TranscriptOverlay) SetHighlightRange(start int, end int) {
	if o == nil {
		return
	}
	if start < 0 || end <= start {
		o.ClearHighlightRange()
		return
	}
	if o.hasHighlight && o.highlightStart == start && o.highlightEnd == end {
		return
	}
	o.highlightStart = start
	o.highlightEnd = end
	o.hasHighlight = true
	o.viewport.SetContent(o.viewContent())
	o.scrollToHighlight()
}

// ClearHighlightRange removes any highlight and restores the plain content.
func (o *TranscriptOverlay) ClearHighlightRange() {
	if o == nil || !o.hasHighlight {
		return
	}
	o.hasHighlight = false
	o.highlightStart = 0
	o.highlightEnd = 0
	o.viewport.SetContent(o.viewContent())
}

// HighlightRange reports the active highlight range, if any.
func (o *TranscriptOverlay) HighlightRange() (int, int, bool) {
	if o == nil || !o.hasHighlight {
		return 0, 0, false
	}
	return o.highlightStart, o.highlightEnd, true
}

// viewContent is the content the viewport renders: the base content, with the
// highlighted lines wrapped in reverse video when a highlight is active.
func (o *TranscriptOverlay) viewContent() string {
	if o == nil || o.content == "" {
		return o.content
	}
	_, hasFindMatch := o.find.matchLine()
	selecting := o.selectMode.active && o.selectMode.marked
	if !o.hasHighlight && !hasFindMatch && !selecting && !o.selectMode.active {
		return o.content
	}
	lines := strings.Split(o.content, "\n")
	if o.hasHighlight && o.highlightStart < len(lines) {
		end := o.highlightEnd
		if end > len(lines) {
			end = len(lines)
		}
		for index := o.highlightStart; index < end; index++ {
			lines[index] = reverseVideoLine(lines[index])
		}
	}
	// Rust transcript_view::search reverses the matched rows; this pager has one
	// line per match, so the matched line is the row it reverses (§T13).
	if line, ok := o.find.matchLine(); ok && line < len(lines) {
		lines[line] = reverseVideoLine(lines[line])
	}
	if o.selectMode.active {
		level := codextui.DetectStdoutColorLevel()
		selectionStyle := codextui.SelectionSGR(level)
		for row := range lines {
			if from, to, ok := o.selectionSpanForRow(row); ok {
				lines[row] = applySelectionStyle(lines[row], from, to, selectionStyle)
			}
		}
		// Rust renders the caret after selection/search and uses
		// selection_style().not_underlined(). When the caret sits on a link,
		// highlight the whole occurrence with reverse video first.
		cursor := o.selectCursor()
		if cursor.Row >= 0 && cursor.Row < len(lines) {
			linkHighlighted := o.highlightSelectCursorLink(lines, cursor)
			if cursor.Col < o.lineWidth(cursor.Row) || linkHighlighted {
				cursorStyle := cursorSelectionSGR(level)
				start, end := cursor.Col, cursor.Col+1
				if !linkHighlighted {
					lines[cursor.Row] = applyCellStyle(lines[cursor.Row], start, end, cursorStyle, "\x1b[0m")
				} else {
					lines[cursor.Row] = applyCursorCellStyle(lines[cursor.Row], cursor.Col, cursorStyle)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

// cursorSelectionSGR resolves Rust selection_style().not_underlined(): the
// same selection fill, with underline explicitly removed.
func cursorSelectionSGR(level codextui.StdoutColorLevel) string {
	base := codextui.SelectionSGR(level)
	if base == "" {
		return "\x1b[1;7m\x1b[24m"
	}
	return base + "\x1b[24m"
}

// highlightSelectCursorLink applies Rust TranscriptView::highlight_link to
// every visible fragment of the link occurrence under the select-mode caret.
func (o *TranscriptOverlay) highlightSelectCursorLink(lines []string, cursor selectPoint) bool {
	if o == nil || o.selectMode.marked || o.find.editing || o.staticPager {
		return false
	}
	if cursor.Row < 0 || cursor.Row >= len(lines) {
		return false
	}
	var hit *codextui.TerminalHyperlink
	for _, link := range codextui.TerminalLinksInLine(lines[cursor.Row]) {
		if cursor.Col >= link.Start && cursor.Col < link.End {
			copy := link
			hit = &copy
			break
		}
	}
	if hit == nil {
		return false
	}
	for rowIndex, line := range lines {
		for _, link := range codextui.TerminalLinksInLine(line) {
			if hit.OccurrenceID != "" {
				if link.OccurrenceID != hit.OccurrenceID {
					continue
				}
			} else if link.Start != hit.Start || link.End != hit.End ||
				link.Destination != hit.Destination || rowIndex != cursor.Row {
				continue
			}
			lines[rowIndex] = highlightLinkCells(line, link.Start, link.End)
			line = lines[rowIndex]
		}
	}
	return true
}

// highlightLinkCells activates reverse video on [from,to) while preserving
// bold and removing underline, matching Rust highlight_link. A cell already in
// reverse toggles bold and keeps reverse so Find hits remain visible.
func highlightLinkCells(line string, from, to int) string {
	if from >= to {
		return line
	}
	style := "\x1b[7m\x1b[24m"
	return applyLinkHighlightSpan(line, from, to, style)
}

func applyLinkHighlightSpan(line string, from, to int, style string) string {
	var builder strings.Builder
	column := 0
	styled := false
	closed := false
	for index := 0; index < len(line); {
		if line[index] == 0x1b {
			next, sequence := ansiSequence(line[index:])
			builder.WriteString(sequence)
			if styled && (sequence == "\x1b[0m" || sequence == "\x1b[m") {
				builder.WriteString(style)
			}
			index += next
			continue
		}
		r, size := utf8.DecodeRuneInString(line[index:])
		width := runewidth.RuneWidth(r)
		if width == 0 {
			width = 1
		}
		if !styled && column >= from {
			builder.WriteString(style)
			styled = true
		}
		if styled && column >= to && !closed {
			builder.WriteString("\x1b[27m\x1b[24m")
			closed = true
		}
		builder.WriteString(line[index : index+size])
		column += width
		index += size
	}
	if styled && !closed {
		builder.WriteString("\x1b[27m\x1b[24m")
	}
	return builder.String()
}

// applyCursorCellStyle paints the select-mode caret cell with the resolved
// selection style. It is separate from bold underline cursor rendering.
func applyCursorCellStyle(line string, col int, style string) string {
	return applyCellStyle(line, col, col+1, style, "\x1b[0m")
}

// refreshPlainLines caches the ANSI-stripped rows selection operates on.
func (o *TranscriptOverlay) refreshPlainLines() {
	if o == nil {
		return
	}
	rows := strings.Split(o.content, "\n")
	plain := make([]string, len(rows))
	for index, row := range rows {
		plain[index] = utils.StripANSI(row)
	}
	o.plainLines = plain
	o.tables = buildTableLayouts(plain)
	o.blocks = buildMarkdownBlocks(plain, o.tables, o.messageRanges)
	if o.selectMode.blockMark {
		// A refreshed transcript can renumber rows; keep a block mark only while
		// both endpoints still describe rows in this content.
		if _, _, ok := o.markdownBlockRows(o.selectMode.anchorBlock); !ok {
			o.selectMode.blockMark = false
			o.selectMode.anchorBlock = noBlock
			o.selectMode.activeBlock = noBlock
			o.selectMode.blockBack = nil
			o.selectMode.marked = false
			o.selectMode.unit = SelectUnitCharacter
		} else if _, _, ok := o.markdownBlockRows(o.selectMode.activeBlock); !ok {
			o.selectMode.blockMark = false
			o.selectMode.anchorBlock = noBlock
			o.selectMode.activeBlock = noBlock
			o.selectMode.blockBack = nil
			o.selectMode.marked = false
			o.selectMode.unit = SelectUnitCharacter
		}
	}
	if o.selectMode.tableMark {
		// A refreshed transcript can renumber rows; drop a cell mark whose
		// table no longer exists instead of highlighting unrelated text.
		if _, ok := o.tableCellRow(o.selectMode.anchorCell); !ok {
			o.selectMode.tableMark = false
			o.selectMode.tableText = false
			o.selectMode.marked = false
			o.selectMode.unit = SelectUnitCharacter
		}
	}
}

// SetMessageRanges installs the rendered message boundaries used to scope
// Markdown block sections.
func (o *TranscriptOverlay) SetMessageRanges(ranges [][2]int) {
	if o == nil {
		return
	}
	o.messageRanges = append(o.messageRanges[:0], ranges...)
	o.blocks = buildMarkdownBlocks(o.plainLines, o.tables, o.messageRanges)
}

// applySelectionStyle applies Rust selection_style (bold + foreground/background
// fill) to [from,to) and restores the previous SGR state afterwards.
func applySelectionStyle(line string, from int, to int, style string) string {
	if from >= to || style == "" {
		return line
	}
	var builder strings.Builder
	column := 0
	started := false
	closed := false
	saved := ""
	for index := 0; index < len(line); {
		if line[index] == 0x1b {
			next, sequence := ansiSequence(line[index:])
			builder.WriteString(sequence)
			if started && !closed && (sequence == "\x1b[0m" || sequence == "\x1b[m") {
				builder.WriteString(style)
			}
			index += next
			continue
		}
		r, size := utf8.DecodeRuneInString(line[index:])
		width := runewidth.RuneWidth(r)
		if width == 0 {
			width = 1
		}
		if !started && column >= from {
			builder.WriteString(style)
			started = true
		}
		if started && column >= to && !closed {
			builder.WriteString("\x1b[0m")
			if saved != "" {
				builder.WriteString(saved)
			}
			closed = true
		}
		builder.WriteString(line[index : index+size])
		column += width
		index += size
	}
	if started && !closed {
		builder.WriteString("\x1b[0m")
	}
	_ = saved
	return builder.String()
}

// applyCellStyle wraps the display cells [from, to) of one rendered row in the
// given SGR attributes. Escape sequences are copied through untouched, and a
// full reset while the range is still open re-asserts the attribute.
func applyCellStyle(line string, from int, to int, on string, off string) string {
	if from >= to {
		return line
	}
	var builder strings.Builder
	builder.Grow(len(line) + len(on) + len(off))
	column := 0
	styled := false
	closed := false
	for index := 0; index < len(line); {
		if line[index] == 0x1b {
			next, sequence := ansiSequence(line[index:])
			builder.WriteString(sequence)
			if styled && (sequence == "\x1b[0m" || sequence == "\x1b[m") {
				builder.WriteString(on)
			}
			index += next
			continue
		}
		r, size := utf8.DecodeRuneInString(line[index:])
		width := runewidth.RuneWidth(r)
		if width == 0 {
			width = 1
		}
		if !styled && column >= from {
			builder.WriteString(on)
			styled = true
		}
		if styled && column >= to && !closed {
			builder.WriteString(off)
			closed = true
		}
		builder.WriteString(line[index : index+size])
		column += width
		index += size
	}
	if styled && !closed {
		builder.WriteString(off)
	}
	return builder.String()
}

// ansiSequence returns the length and text of the escape sequence at the start
// of value, which must begin with ESC.
func ansiSequence(value string) (int, string) {
	if len(value) < 2 {
		return len(value), value
	}
	switch value[1] {
	case '[':
		index := 2
		for index < len(value) && !(value[index] >= 0x40 && value[index] <= 0x7e) {
			index++
		}
		if index < len(value) {
			index++
		}
		if index > len(value) {
			index = len(value)
		}
		return index, value[:index]
	case ']':
		index := 2
		for index < len(value) {
			if value[index] == 0x07 {
				index++
				break
			}
			if value[index] == 0x1b && index+1 < len(value) && value[index+1] == '\\' {
				index += 2
				break
			}
			index++
		}
		return index, value[:index]
	default:
		return 2, value[:2]
	}
}

// scrollToHighlight keeps the selected message on screen without snapping the
// viewport to the top when it is already visible.
func (o *TranscriptOverlay) scrollToHighlight() {
	if o == nil || !o.hasHighlight {
		return
	}
	if o.highlightStart < o.viewport.YOffset() {
		o.viewport.SetYOffset(o.highlightStart)
		return
	}
	bodyHeight := o.viewport.Height()
	if bodyHeight <= 0 {
		return
	}
	if o.highlightEnd > o.viewport.YOffset()+bodyHeight {
		offset := o.highlightEnd - bodyHeight
		if offset < 0 {
			offset = 0
		}
		o.viewport.SetYOffset(offset)
	}
}

// reverseVideoLine wraps one rendered line in reverse video, re-asserting the
// attribute after every full SGR reset so an embedded color cannot cancel the
// highlight mid-line (Rust applies the reversed style to the whole cell).
func reverseVideoLine(line string) string {
	line = strings.ReplaceAll(line, "\x1b[0m", "\x1b[0m"+reverseVideoOn)
	line = strings.ReplaceAll(line, "\x1b[m", "\x1b[m"+reverseVideoOn)
	return reverseVideoOn + line + reverseVideoOff
}

func (o *TranscriptOverlay) Content() string {
	if o == nil {
		return ""
	}
	return o.content
}

func (o *TranscriptOverlay) YOffset() int {
	if o == nil {
		return 0
	}
	return o.viewport.YOffset()
}

// SetYOffset restores a saved reading position, used when cancelling prompt
// browsing (Rust transcript_view bookmark restore, #46739).
func (o *TranscriptOverlay) SetYOffset(offset int) {
	if o == nil {
		return
	}
	if offset < 0 {
		offset = 0
	}
	o.viewport.SetYOffset(offset)
	if o.find.active() {
		o.refreshFindMatches()
	}
}

func (o *TranscriptOverlay) AtTop() bool {
	return o == nil || o.viewport.AtTop()
}

func (o *TranscriptOverlay) AtBottom() bool {
	return o == nil || o.viewport.AtBottom()
}

func (o *TranscriptOverlay) ApplyPagerAction(action string) bool {
	if o == nil {
		return false
	}
	switch action {
	case PagerScrollUp:
		o.viewport.ScrollUp(1)
	case PagerScrollDown:
		o.viewport.ScrollDown(1)
	case PagerPageUp:
		o.viewport.PageUp()
	case PagerPageDown:
		o.viewport.PageDown()
	case PagerHalfPageUp:
		o.viewport.ScrollUp(o.halfPageRows())
	case PagerHalfPageDown:
		o.viewport.ScrollDown(o.halfPageRows())
	case PagerJumpTop:
		o.viewport.GotoTop()
	case PagerJumpBottom:
		o.viewport.GotoBottom()
	default:
		return false
	}
	return true
}

// halfPageRows mirrors Rust #43889: the pager rounds a half page up against the
// rendered content height. Go's viewport height is the last rendered body
// height, while the viewport library's own HalfPage helpers round down.
func (o *TranscriptOverlay) halfPageRows() int {
	if o == nil || o.viewport.Height() <= 0 {
		return 0
	}
	return (o.viewport.Height() + 1) / 2
}

// SetMouseScrollSpeed applies the resolved `tui.mouse_scroll_speed` (Rust #50209
// threads it into `TranscriptOverlay::new` from the local settings).
func (o *TranscriptOverlay) SetMouseScrollSpeed(speed float64) {
	if o == nil {
		return
	}
	o.mouseScroll.SetSpeed(speed)
}

// MouseScrollSpeed reports the live multiplier.
func (o *TranscriptOverlay) MouseScrollSpeed() float64 {
	if o == nil {
		return codextui.MouseScrollSpeedDefault
	}
	return o.mouseScroll.Speed()
}

// wheelRows maps one wheel event to the whole rows the pager should move,
// mirroring Rust `TranscriptView::handle_mouse` (#50209): up scrolls toward
// earlier output (negative rows), down toward later output.
func (o *TranscriptOverlay) wheelRows(msg mousemsg.MouseMsg) (int, bool) {
	if o == nil || msg.Action != mousemsg.MouseActionPress {
		return 0, false
	}
	switch msg.Button {
	case mousemsg.MouseButtonWheelUp:
		o.cancelPressedLink()
		return o.mouseScroll.Rows(-1), true
	case mousemsg.MouseButtonWheelDown:
		o.cancelPressedLink()
		return o.mouseScroll.Rows(1), true
	default:
		return 0, false
	}
}

func (o *TranscriptOverlay) cancelPressedLink() {
	if o == nil {
		return
	}
	o.pressedLink = ""
	o.pressedLinkRow = -1
	o.hasPointer = false
}

func (o *TranscriptOverlay) linkDestinationAt(x, y int) string {
	destination, _ := o.linkAt(x, y)
	return destination
}

func (o *TranscriptOverlay) linkAt(x, y int) (string, int) {
	if o == nil || y < 0 || y <= o.headerRows() || o.staticPager {
		return "", -1
	}
	row := o.viewport.YOffset() + y - 1 - o.headerRows()
	if row < 0 || row >= len(o.plainLines) {
		return "", -1
	}
	rawRows := strings.Split(o.content, "\n")
	if row >= len(rawRows) {
		return "", -1
	}
	for _, link := range codextui.TerminalLinksInLine(rawRows[row]) {
		if x >= link.Start && x < link.End {
			return link.Destination, row
		}
	}
	return "", -1
}

func (o *TranscriptOverlay) openLink(destination string, contentRow int) bubbletea.Cmd {
	if o.OnOpenLinkAt != nil {
		return o.OnOpenLinkAt(destination, contentRow)
	}
	if o.OnOpenLink != nil {
		return o.OnOpenLink(destination)
	}
	return nil
}

// EndPointerDrag drops a live pointer drag (Rust TranscriptView::end_drag). A
// wheel report can arrive before the draw that cancels a lost drag, so the
// scroll ends the gesture instead of letting a queued drag resume it (#67596).
func (o *TranscriptOverlay) EndPointerDrag() {
	if o == nil {
		return
	}
	o.dragActive = false
	o.dragOriginRow = 0
	o.dragMovedVertically = false
	o.pressedLink = ""
	o.pressedLinkRow = -1
	o.hasPointer = false
}
func (o *TranscriptOverlay) Update(message bubbletea.Msg) bubbletea.Cmd {
	if o == nil {
		return nil
	}
	if msg, ok := message.(mousemsg.MouseMsg); ok {
		if rows, wheel := o.wheelRows(msg); wheel {
			// Rust #50209 applies the accumulated rows to the transcript view;
			// the pager's follow behavior is derived from the new offset.
			if rows < 0 {
				o.viewport.ScrollUp(-rows)
			} else if rows > 0 {
				o.viewport.ScrollDown(rows)
			}
			return nil
		}
		if handled, _, cmd := o.handleSelectMouseLink(msg); handled {
			return cmd
		}
	}
	var cmd bubbletea.Cmd
	o.viewport, cmd = o.viewport.Update(keymsg.OriginalMessage(mousemsg.OriginalMessage(message)))
	return cmd
}

// handleSelectMouse maps left-button drags onto the row/column selection model
// (Rust transcript_view::input mouse selection). The overlay header occupies
// screen row 0, so body rows are offset by one.
func (o *TranscriptOverlay) handleSelectMouse(msg mousemsg.MouseMsg) bool {
	handled, _, _ := o.handleSelectMouseLink(msg)
	return handled
}

func (o *TranscriptOverlay) handleSelectMouseLink(msg mousemsg.MouseMsg) (bool, string, bubbletea.Cmd) {
	if o == nil {
		return false, "", nil
	}
	switch msg.Action {
	case mousemsg.MouseActionPress:
		if msg.Button != mousemsg.MouseButtonLeft {
			return false, "", nil
		}
		if msg.Ctrl {
			if destination, row := o.linkAt(msg.X, msg.Y); destination != "" {
				return true, destination, o.openLink(destination, row)
			}
		}
		// The pinned prompt header is chrome; a press on it never starts a
		// selection over the content row it covers (Rust keeps hit rows aligned
		// with the reserved header row).
		if msg.Y >= 0 && msg.Y <= o.headerRows() {
			return false, "", nil
		}
		point := o.mouseSelectPoint(msg)
		// Rust #47414: Shift-click extends the existing range from its original
		// anchor and unit instead of starting a new gesture.
		if msg.Shift && o.hasSelectionRange() {
			o.pressedLink = ""
			o.lastClickAt = time.Time{}
			o.extendMouseSelection(point)
			o.dragActive = true
			o.dragOriginRow = msg.Y
			o.dragMovedVertically = false
			o.viewport.SetContent(o.viewContent())
			return true, "", nil
		}
		clicks := o.mouseClickCount(msg)
		if clicks >= 2 && point.Col >= o.lineWidth(point.Row) {
			// Rust ignores repeated clicks past the end of a row so empty space
			// never selects a word or line.
			return false, "", nil
		}
		if !o.selectMode.active {
			o.selectMode = selectModeState{
				active:          true,
				preferredColumn: -1,
				savedOffset:     o.viewport.YOffset(),
				savedFollow:     o.viewport.AtBottom(),
			}
		}
		// A pointer gesture always starts a text range; Rust replaces a block
		// scope with the click's unit range.
		o.pressedLink = ""
		o.pressedLinkRow = -1
		o.hasPointer = true
		o.pointerX, o.pointerY = msg.X, msg.Y
		if clicks == 1 && !msg.Ctrl && !msg.Shift && !msg.Alt {
			o.pressedLink, o.pressedLinkRow = o.linkAt(msg.X, msg.Y)
		}
		o.selectMode.blockMark = false
		o.selectMode.anchorBlock = noBlock
		o.selectMode.activeBlock = noBlock
		o.selectMode.blockBack = nil
		if clicks == 1 || clicks == 3 {
			// Rust #61380: a press inside a table cell anchors a cell drag so
			// dragging marks the cell rectangle instead of raw text. Triple
			// click marks the whole cell.
			if cell, ok := o.tableCellAt(point); ok {
				start, end, _ := o.tableCellTextSpan(cell)
				o.selectMode.unit = SelectUnitTableCells
				o.selectMode.tableMark = true
				o.selectMode.tableText = false
				o.selectMode.anchorCell = cell
				o.selectMode.activeCell = cell
				o.selectMode.anchor = start
				o.selectMode.activeEnd = start
				o.selectMode.originStart = start
				o.selectMode.originEnd = end
				o.selectMode.preferredColumn = -1
				o.selectMode.marked = clicks == 3
				o.dragActive = true
				o.dragOriginRow = msg.Y
				o.dragMovedVertically = false
				o.viewport.SetContent(o.viewContent())
				return true, "", nil
			}
		}
		unit := selectUnitForClicks(clicks)
		start, end := o.unitRangeAt(unit, point)
		o.selectMode.marked = start != end
		o.selectMode.unit = unit
		o.selectMode.anchor = start
		o.selectMode.activeEnd = end
		o.selectMode.originStart = start
		o.selectMode.originEnd = end
		o.selectMode.preferredColumn = -1
		o.dragActive = true
		o.dragOriginRow = msg.Y
		o.dragMovedVertically = false
		o.viewport.SetContent(o.viewContent())
		return true, "", nil
	case mousemsg.MouseActionMotion:
		if !o.dragActive {
			return false, "", nil
		}
		if o.pressedLink != "" {
			if o.hasPointer && msg.X == o.pointerX && msg.Y == o.pointerY {
				// Same-cell motion on a link is not a drag or glyph selection (#70404).
				return true, "", nil
			}
			o.pressedLink = ""
			o.pressedLinkRow = -1
			o.hasPointer = false
			o.lastClickAt = time.Time{}
		}
		if msg.Y != o.dragOriginRow {
			o.dragMovedVertically = true
		}
		// Rust #47137: only a drag that left its starting row may autoscroll, so
		// dragging horizontally along an edge row keeps the text under the pointer.
		o.autoscrollDuringDrag(msg.Y)
		point := o.mouseSelectPoint(msg)
		o.extendMouseSelection(point)
		o.viewport.SetContent(o.viewContent())
		return true, "", nil
	case mousemsg.MouseActionRelease:
		if !o.dragActive {
			return false, "", nil
		}
		link := ""
		linkRow := -1
		if o.pressedLink != "" && o.hasPointer &&
			msg.X == o.pointerX && msg.Y == o.pointerY &&
			!msg.Ctrl && !msg.Shift && !msg.Alt {
			if destination, row := o.linkAt(msg.X, msg.Y); destination == o.pressedLink && row == o.pressedLinkRow {
				link, linkRow = o.pressedLink, o.pressedLinkRow
			}
		}
		if o.pressedLink != "" && o.hasPointer &&
			(msg.X != o.pointerX || msg.Y != o.pointerY) {
			o.lastClickAt = time.Time{}
		}
		o.pressedLink = ""
		o.pressedLinkRow = -1
		o.hasPointer = false
		o.dragActive = false
		if link != "" {
			o.EndSelection()
			return true, link, o.openLink(link, linkRow)
		}
		if !o.hasSelectionRange() {
			o.EndSelection()
		}
		return true, "", nil
	}
	return false, "", nil
}

// autoscrollDuringDrag scrolls one row when the pointer sits on the top or
// bottom body row of an active, vertically moved drag (Rust tick_selection).
// It reports whether the viewport moved.
func (o *TranscriptOverlay) autoscrollDuringDrag(pointerRow int) bool {
	if o == nil || !o.dragActive || !o.dragMovedVertically {
		return false
	}
	before := o.viewport.YOffset()
	switch {
	case pointerRow <= 1+o.headerRows():
		o.viewport.ScrollUp(1)
	case pointerRow >= o.height-1:
		o.viewport.ScrollDown(1)
	default:
		return false
	}
	if o.viewport.YOffset() == before {
		return false
	}
	o.viewport.SetContent(o.viewContent())
	return true
}

// mouseClickCount counts consecutive presses at the same cell within the
// gesture window, cycling 1, 2, 3 like Rust `text_selection::click_count`.
func (o *TranscriptOverlay) mouseClickCount(msg mousemsg.MouseMsg) int {
	now := time.Now()
	clicks := 1
	if !o.lastClickAt.IsZero() && now.Sub(o.lastClickAt) < 400*time.Millisecond &&
		o.lastClickCol == msg.X && o.lastClickRow == msg.Y {
		clicks = o.lastClickCount%3 + 1
	}
	o.lastClickAt = now
	o.lastClickCol = msg.X
	o.lastClickRow = msg.Y
	o.lastClickCount = clicks
	return clicks
}

// extendMouseSelection moves the active end to point while keeping the gesture's
// original unit range as the fixed side of the selection, so repeated Shift
// clicks and continued dragging can extend it in either direction (#47414).
func (o *TranscriptOverlay) extendMouseSelection(point selectPoint) {
	if !o.selectMode.active {
		return
	}
	if o.selectMode.tableMark {
		if cell, ok := o.tableCellAt(point); ok && cell.Table == o.selectMode.anchorCell.Table {
			o.selectMode.activeCell = cell
			o.selectMode.activeEnd = o.tableCellPoint(cell)
			o.selectMode.marked = true
			return
		}
		// The pointer left the table: Rust keeps the release endpoint and falls
		// back to a text selection from the anchor cell's text.
		start, _, ok := o.tableCellTextSpan(o.selectMode.anchorCell)
		if !ok {
			start = o.selectMode.anchor
		}
		o.selectMode.tableMark = false
		o.selectMode.unit = SelectUnitCharacter
		o.selectMode.anchor = start
		o.selectMode.originStart = start
		o.selectMode.activeEnd = point
		o.selectMode.marked = true
		return
	}
	start, end := o.unitRangeAt(o.selectMode.unit, point)
	origin := o.selectMode.originStart
	if start.before(origin) {
		o.selectMode.anchor = o.selectMode.originEnd
		o.selectMode.activeEnd = start
	} else {
		o.selectMode.anchor = o.selectMode.originStart
		o.selectMode.activeEnd = end
	}
	o.selectMode.marked = o.selectMode.anchor != o.selectMode.activeEnd
}

func (o *TranscriptOverlay) mouseSelectPoint(msg mousemsg.MouseMsg) selectPoint {
	row := o.viewport.YOffset() + msg.Y - 1 - o.headerRows()
	if row < 0 {
		row = 0
	}
	if row >= len(o.plainLines) {
		row = len(o.plainLines) - 1
	}
	column := msg.X
	if column < 0 {
		column = 0
	}
	if row >= 0 {
		if width := o.lineWidth(row); column > width {
			column = width
		}
	}
	return selectPoint{Row: row, Col: column}
}

func (o *TranscriptOverlay) View() string {
	if o == nil {
		return ""
	}
	width := firstPositive(o.width, defaultOverlayWidth)
	if o.staticPager {
		return o.staticPagerView(width)
	}
	header := overlayHeader(width, o.scrollPercent(), o.title)
	navigation := o.navigationHint
	actions := o.actionsHint
	if o.hasBrowsingFooter && !o.HasActiveInteraction() {
		navigation, actions = o.browsingFooter[0], o.browsingFooter[1]
	}
	if hint := o.BlockMarkHint(); hint != "" {
		navigation = hint
	}
	help := fitLine(navigation, width)
	actions = fitLine(actions, width)
	if o.find.active() {
		actions = fitLine(o.FindBarLine(), width)
	}
	rows := make([]string, 0, 5)
	rows = append(rows, header)
	if o.pinnedHeader != "" {
		// The header is pre-fitted to the overlay width by its owner; wrapping it
		// here would count SGR bytes as cells.
		rows = append(rows, o.pinnedHeader)
	}
	rows = append(rows, o.viewport.View(), help, actions)
	return strings.Join(rows, "\n")
}

// staticPagerView renders Rust PagerView's chrome: header, scrolled content
// with "~" filler, the percentage rule, then the navigation and close hints and
// one blank row (StaticOverlay::HINTS_HEIGHT).
func (o *TranscriptOverlay) staticPagerView(width int) string {
	height := firstPositive(o.height, defaultOverlayHeight)
	bodyHeight := max(1, height-5)
	rows := make([]string, 0, height)
	rows = append(rows, staticPagerHeader(width, o.title))
	rows = append(rows, o.staticPagerBody(width, bodyHeight)...)
	rows = append(rows, staticPagerSeparator(width, o.scrollPercent()))
	rows = append(rows, fitLine(o.navigationHint, width), fitLine(o.actionsHint, width))
	rows = append(rows, "")
	return strings.Join(rows, "\n")
}

func (o *TranscriptOverlay) scrollPercent() int {
	if o == nil {
		return 100
	}
	percent := o.viewport.ScrollPercent()
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		return 100
	}
	value := int(math.Round(percent * 100))
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

func overlayHeader(width int, percent int, title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "T R A N S C R I P T"
	}
	right := fmt.Sprintf("%3d%%", percent)
	if width <= 0 {
		return title + " " + right
	}
	if width <= len(title)+len(right)+1 {
		return fitLine(title+" "+right, width)
	}
	return title + strings.Repeat(" ", width-len(title)-len(right)) + right
}

func fitLine(line string, width int) string {
	line = strings.ReplaceAll(line, "\r", " ")
	line = strings.ReplaceAll(line, "\n", " ")
	if width <= 0 {
		return line
	}
	runes := []rune(line)
	if len(runes) <= width {
		return line
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

func firstPositive(value int, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}
