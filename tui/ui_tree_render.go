package tui

// Rust parity: codex-rs/tui/src/ui_tree/render.rs. Layout places prepared text
// and nested rows inside a bounded viewport, marks overflow with an unlinked
// ellipsis, and reports the measured size in terminal cells.

import (
	"sort"
	"strings"

	"github.com/rivo/uniseg"
)

type uiFragment struct {
	chunks    []uiChunk
	textWidth int
	gapWidth  int
	gapPaint  uiPaint
	isGap     bool
	// isPadding marks the alignment padding in front of a centered or
	// end-aligned line. It paints the row background but never a link.
	isPadding bool
	// maxWidth limits a fragment prefix; zero means no explicit limit.
	maxWidth int
	ellipsis bool
}

func (f uiFragment) width() int {
	if f.ellipsis {
		return 1
	}
	width := f.textWidth
	if f.isGap || f.isPadding {
		width = f.gapWidth
	}
	if f.maxWidth > 0 && width > f.maxWidth {
		return f.maxWidth
	}
	return width
}

func (f uiFragment) visit(limit int, draw func(offset int, text string, cells int, paint uiPaint)) int {
	if f.ellipsis {
		if limit > 0 {
			draw(0, "…", 1, f.gapPaint)
			return 1
		}
		return 0
	}
	if f.maxWidth > 0 && limit > f.maxWidth {
		limit = f.maxWidth
	}
	if f.isGap || f.isPadding {
		end := f.gapWidth
		if end > limit {
			end = limit
		}
		for start := 0; start < end; {
			count := end - start
			if count > 32 {
				count = 32
			}
			draw(start, strings.Repeat(" ", count), count, f.gapPaint)
			start += count
		}
		return end
	}
	return visitUIChunks(f.chunks, limit, draw)
}

func visitUIChunks(chunks []uiChunk, limit int, draw func(offset int, text string, cells int, paint uiPaint)) int {
	used := 0
	for index, chunk := range chunks {
		for _, run := range chunk.runs {
			text := run.text
			bytes := 0
			cells := 0
			graphemes := uniseg.NewGraphemes(text)
			for graphemes.Next() {
				width := DisplayWidth(graphemes.Str())
				if used+cells+width > limit {
					break
				}
				cells += width
				bytes += len(graphemes.Str())
			}
			if bytes > 0 && (used < limit || bytes == len(text)) {
				draw(used, text[:bytes], cells, run.paint)
			}
			used += cells
			if bytes < len(text) {
				return used
			}
		}
		if index+1 < len(chunks) && chunk.trailingSpace != nil {
			if used == limit {
				return used
			}
			draw(used, " ", 1, *chunk.trailingSpace)
			used++
		}
	}
	return used
}

func (t *preparedUIText) layout(width int, limit int, visit func(y int, fragment uiFragment)) int {
	y := 0
	for _, line := range t.lines {
		start := 0
		used := 0
		space := 0
		for index, chunk := range line {
			if index > start && used+space+chunk.widthCells > width {
				visit(y, uiFragment{chunks: line[start:index], textWidth: used})
				y++
				if y == limit {
					return y
				}
				start = index
				used = 0
				space = 0
			}
			used += space + chunk.widthCells
			if chunk.trailingSpace != nil {
				space = 1
			} else {
				space = 0
			}
		}
		visit(y, uiFragment{chunks: line[start:], textWidth: used})
		y++
		if y == limit {
			break
		}
	}
	return y
}

func layoutUINode(node *preparedUINode, width int, limit int, alignContentOnly bool, visit func(y int, fragment uiFragment)) int {
	if node == nil || node.empty || width <= 0 || limit <= 0 {
		return 0
	}
	if node.text != nil {
		return node.text.layout(width, limit, visit)
	}
	if node.clamped != nil {
		return layoutUIClamp(node.clamped, width, limit, alignContentOnly, visit)
	}
	if node.col != nil {
		return layoutUICol(node.col, width, limit, alignContentOnly, visit)
	}
	if node.spacer || node.empty {
		return 0
	}
	row := node.row
	if row == nil {
		return 0
	}
	// A centered or end-aligned group leaves wholly blank lines unpainted, even
	// inside a nested row (Rust AvailableWidth::align_content_only).
	alignContentOnly = alignContentOnly || row.justify == UIRowJustifyCenter || row.justify == UIRowJustifyEnd
	gap := width + 1
	if row.gap < uint64(gap) {
		gap = int(row.gap)
	}
	// Each band hands the columns it did not fill to its own justification, so
	// alignment follows the items that actually landed on that line.
	placeBand := func(children []*preparedUINode, used int, y int) int {
		spare := 0
		if used < width {
			spare = width - used
		}
		return layoutUIBand(children, width, limit-y, gap, spare, row, alignContentOnly, func(rowOffset int, fragment uiFragment) {
			visit(y+rowOffset, fragment)
		})
	}
	y := 0
	start := 0
	used := 0
	for index, child := range row.children {
		preferred := int(child.widths.preferred)
		if preferred > width+1 {
			preferred = width + 1
		}
		if row.wrap == UIRowWrapWrap && index > start && used+gap+preferred > width {
			y += placeBand(row.children[start:index], used, y)
			if y == limit {
				return y
			}
			start = index
			used = 0
		}
		if index > start {
			used += gap
		}
		used += preferred
	}
	y += placeBand(row.children[start:], used, y)
	return y
}

func layoutUIClamp(clamp *preparedUIClamp, width int, limit int, alignContentOnly bool, visit func(y int, fragment uiFragment)) int {
	if clamp == nil || clamp.content == nil || width <= 0 || limit <= 0 {
		return 0
	}
	height := int(clamp.maxLines)
	if height > limit {
		height = limit
	}
	if height <= 0 {
		return 0
	}
	rows := make([][]uiFragment, height)
	total := layoutUINode(clamp.content, width, height+1, alignContentOnly, func(y int, fragment uiFragment) {
		if y < height {
			rows[y] = append(rows[y], fragment)
		}
	})
	clipped := total > height
	for y, fragments := range rows {
		if !clipped || y+1 < height {
			for _, fragment := range fragments {
				visit(y, fragment)
			}
			continue
		}
		remaining := width - 1
		for _, fragment := range fragments {
			if remaining <= 0 {
				break
			}
			prefix := fragment
			if prefix.width() > remaining {
				prefix.maxWidth = remaining
			}
			visit(y, prefix)
			remaining -= prefix.width()
		}
		visit(y, uiFragment{ellipsis: true, gapPaint: clamp.marker})
	}
	if total < height {
		return total
	}
	return height
}

func layoutUICol(col *preparedUICol, width int, limit int, alignContentOnly bool, visit func(y int, fragment uiFragment)) int {
	return layoutUIColHeight(col, width, limit, 0, alignContentOnly, visit)
}

func layoutUIColHeight(col *preparedUICol, width int, limit int, targetHeight int, alignContentOnly bool, visit func(y int, fragment uiFragment)) int {
	if col == nil || limit <= 0 {
		return 0
	}
	heights := make([]int, len(col.children))
	contentHeight := 0
	for index, child := range col.children {
		if child.spacer {
			continue
		}
		heights[index] = layoutUINode(child, width, limit, alignContentOnly, func(int, uiFragment) {})
		contentHeight += heights[index]
	}
	gap := int(min(col.gap, uint64(limit)))
	contentHeight += gap * max(len(col.children)-1, 0)
	remaining := max(min(targetHeight, limit)-contentHeight, 0)
	spacersRemaining := col.spacers
	y := 0
	for index, child := range col.children {
		if index > 0 {
			y += min(gap, limit-y)
		}
		if y >= limit {
			return y
		}
		if child.spacer {
			allocated := 0
			if spacersRemaining > 0 {
				allocated = remaining / spacersRemaining
				if remaining%spacersRemaining != 0 {
					allocated++
				}
				remaining -= allocated
				spacersRemaining--
			}
			y += min(allocated, limit-y)
			continue
		}
		y += layoutUINode(child, width, limit-y, alignContentOnly, func(offset int, fragment uiFragment) {
			visit(y+offset, fragment)
		})
	}
	return y
}

func layoutUIBand(children []*preparedUINode, width int, limit int, gap int, spare int, row *preparedUIRow, alignContentOnly bool, visit func(y int, fragment uiFragment)) int {
	if limit <= 0 {
		return 0
	}
	bounded := func(cells uint64) int {
		if cells > uint64(width+1) {
			return width + 1
		}
		return int(cells)
	}
	leading := 0
	between := 0
	switch row.justify {
	case UIRowJustifyCenter:
		leading = spare / 2
	case UIRowJustifyEnd:
		leading = spare
	case UIRowJustifyBetween:
		between = spare
	}
	gaps := max(len(children)-1, 0)
	// Round each item's cumulative share of the distributed columns to the
	// nearest cell, which keeps both edges fixed as the width changes.
	share := func(index int) int {
		if gaps == 0 {
			return 0
		}
		return (index*between + gaps/2) / gaps
	}
	spacerCount := 0
	for _, child := range children {
		if child.spacer {
			spacerCount++
		}
	}
	spacerRemaining := spare
	if spacerCount > 0 {
		// Direct spacers absorb both the ordinary inter-item gaps and all spare
		// columns. This matches CSS flex-grow: no extra gap is painted beside an
		// element whose entire purpose is to own the flexible band.
		spacerRemaining += gap * gaps
		gap = 0
	}
	spacerWidths := make([]int, len(children))
	spacersRemaining := spacerCount
	for index, child := range children {
		if !child.spacer || spacersRemaining == 0 {
			continue
		}
		allocated := spacerRemaining / spacersRemaining
		if spacerRemaining%spacersRemaining != 0 {
			allocated++
		}
		spacerWidths[index] = allocated
		spacerRemaining -= allocated
		spacersRemaining--
	}
	reserved := gap * gaps
	for index, child := range children {
		if child.spacer {
			reserved += spacerWidths[index]
		} else {
			reserved += bounded(child.widths.minimum)
		}
	}
	reserved += share(gaps)
	bandHeight := 0
	for _, child := range children {
		height := layoutUINode(child, width, limit, alignContentOnly, func(int, uiFragment) {})
		if height > bandHeight {
			bandHeight = height
		}
	}
	offset := leading
	ends := make([]int, 0, 4)
	for index, child := range children {
		minimum := bounded(child.widths.minimum)
		if child.spacer {
			minimum = spacerWidths[index]
		}
		reserved -= minimum
		available := bounded(child.widths.preferred)
		room := width - (offset + reserved)
		if room < 0 {
			room = 0
		}
		if available > room {
			available = room
		}
		if available < minimum {
			available = minimum
		}
		if child.spacer {
			available = spacerWidths[index]
		}
		// Only the child's layout width is clamped; an empty child still
		// advances the band by the columns it was assigned (Rust
		// `available.clamp(1, width)`), so its siblings keep their edges.
		childWidth := available
		if childWidth < 1 {
			childWidth = 1
		}
		if childWidth > width {
			childWidth = width
		}
		if child.spacer {
			if available > 0 {
				start := offset
				if len(ends) == 0 {
					ends = append(ends, 0)
				}
				if start > ends[0] {
					visit(0, uiFragment{gapWidth: start - ends[0], gapPaint: row.paint, isGap: true})
				}
				visit(0, uiFragment{gapWidth: available, gapPaint: row.leading, isPadding: true})
				ends[0] = start + available
			}
		} else {
			layoutChild := func(visitChild func(y int, part uiFragment)) int {
				if child.col != nil && child.stretches {
					return layoutUIColHeight(child.col, childWidth, limit, bandHeight, alignContentOnly, visitChild)
				}
				return layoutUINode(child, childWidth, limit, alignContentOnly, visitChild)
			}
			layoutChild(func(y int, part uiFragment) {
				for len(ends) <= y {
					ends = append(ends, 0)
				}
				// The padding is only painted once the line carries visible content,
				// so an authored blank line stays blank.
				if part.width() > 0 && ends[y] == 0 && leading > 0 {
					visit(y, uiFragment{gapWidth: leading, gapPaint: row.leading, isPadding: true})
					ends[y] = leading
				}
				start := offset
				if start > width+1 {
					start = width + 1
				}
				if start > ends[y] && (!alignContentOnly || ends[y] > 0 || part.width() > 0) {
					visit(y, uiFragment{gapWidth: start - ends[y], gapPaint: row.paint, isGap: true})
					ends[y] = start
				}
				// Forward blank lines so ancestors count them toward the height limit.
				if offset <= width || part.width() == 0 {
					visit(y, part)
					ends[y] += part.width()
				}
			})
		}
		nextGap := 0
		if index < gaps {
			nextGap = gap + share(index+1) - share(index)
		}
		offset += available + nextGap
		reserved -= nextGap
		if reserved < 0 {
			reserved = 0
		}
	}
	return len(ends)
}

type uiDrawCall struct {
	column int
	text   string
	cells  int
	paint  uiPaint
}

type uiRowState struct {
	width     int
	hasEdge   bool
	edgeStart int
	edge      uiFragment
	lastPaint *uiPaint
}

func layoutUITree(root *preparedUINode, width int, height int, draw func(row int, column int, text string, cells int, paint uiPaint)) (int, int) {
	if root == nil || width <= 0 || height <= 0 {
		return 0, 0
	}
	rows := make([]*uiRowState, 0, 4)
	appendFragment := func(y int, fragment uiFragment) {
		for len(rows) <= y {
			rows = append(rows, nil)
		}
		if rows[y] == nil {
			rows[y] = &uiRowState{}
		}
		row := rows[y]
		start := row.width
		crossed := start < width && start+fragment.width() >= width
		// Keep accounting for cells past the edge so the overflow marker and a
		// line that exactly fills the width stay distinguishable.
		row.width += fragment.width()
		if start >= width {
			return
		}
		if crossed {
			if !row.hasEdge {
				row.hasEdge = true
				row.edgeStart = start
				row.edge = fragment
			}
			return
		}
		if draw == nil {
			return
		}
		fragment.visit(1<<30, func(offset int, text string, cells int, paint uiPaint) {
			draw(y, start+offset, text, cells, paint)
			copied := paint
			row.lastPaint = &copied
		})
	}
	// Alignment padding on the last visible line can give up one cell to the
	// vertical overflow marker, so hold that line's suffix back until the total
	// height is known (Rust layout_visible).
	var tail []uiFragment
	paddingIndex := -1
	lastWidth := 0
	total := layoutUINode(root, width, height+1, false, func(y int, fragment uiFragment) {
		if y >= height {
			return
		}
		if y+1 == height {
			lastWidth += fragment.width()
			if fragment.isPadding && paddingIndex < 0 {
				paddingIndex = len(tail)
			}
			if paddingIndex >= 0 {
				tail = append(tail, fragment)
				return
			}
		}
		appendFragment(y, fragment)
	})
	if total > height && lastWidth == width && paddingIndex >= 0 && tail[paddingIndex].isPadding && tail[paddingIndex].gapWidth > 0 {
		tail[paddingIndex].gapWidth--
	}
	for _, fragment := range tail {
		appendFragment(height-1, fragment)
	}
	measuredWidth := 0
	measuredHeight := total
	if measuredHeight > height {
		measuredHeight = height
	}
	for y := 0; y < measuredHeight && y < len(rows); y++ {
		row := rows[y]
		if row == nil {
			continue
		}
		clipped := row.width > width || (y+1 == height && total > height)
		end := row.width
		var lastPaint *uiPaint
		if row.lastPaint != nil {
			copied := *row.lastPaint
			lastPaint = &copied
		}
		switch {
		case clipped && width == 1:
			end = 0
			lastPaint = nil
		case row.hasEdge && (clipped || draw != nil):
			limit := width - boolToInt(clipped) - row.edgeStart
			if limit < 0 {
				limit = 0
			}
			end = row.edgeStart + row.edge.visit(limit, func(offset int, text string, cells int, paint uiPaint) {
				if draw != nil {
					draw(y, row.edgeStart+offset, text, cells, paint)
				}
				copied := paint
				lastPaint = &copied
			})
		}
		if clipped {
			paint := uiPaint{}
			if lastPaint != nil {
				paint = *lastPaint
			}
			paint.href = ""
			if draw != nil {
				draw(y, end, "…", 1, paint)
			}
			end++
		}
		if end > measuredWidth {
			measuredWidth = end
		}
	}
	return measuredWidth, measuredHeight
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// Measure reports the display size of the tree inside the supplied bounds.
func (t PreparedUITree) Measure(width int, height int) (int, int) {
	return layoutUITree(t.root, width, height, nil)
}

// RenderLines lays the tree out inside the viewport and returns one display row
// per measured line, each carrying styled spans and hyperlink ranges.
func (t PreparedUITree) RenderLines(width int, height int) []UILine {
	if t.root == nil || width <= 0 || height <= 0 {
		return nil
	}
	calls := make([][]uiDrawCall, height)
	_, measuredHeight := layoutUITree(t.root, width, height, func(row int, column int, text string, cells int, paint uiPaint) {
		if row < 0 || row >= height || text == "" {
			return
		}
		calls[row] = append(calls[row], uiDrawCall{column: column, text: text, cells: cells, paint: paint})
	})
	lines := make([]UILine, measuredHeight)
	for row := 0; row < measuredHeight; row++ {
		lines[row] = uiLineFromDrawCalls(calls[row])
	}
	return lines
}

func uiLineFromDrawCalls(calls []uiDrawCall) UILine {
	if len(calls) == 0 {
		return UILine{}
	}
	sort.SliceStable(calls, func(i, j int) bool { return calls[i].column < calls[j].column })
	var line UILine
	var text strings.Builder
	column := 0
	appendSpan := func(value string, style UIStyle) {
		if value == "" {
			return
		}
		if count := len(line.Spans); count > 0 && line.Spans[count-1].Style == style {
			line.Spans[count-1].Text += value
			return
		}
		line.Spans = append(line.Spans, UISpan{Text: value, Style: style})
	}
	for _, call := range calls {
		if call.column < column {
			continue
		}
		if call.column > column {
			padding := strings.Repeat(" ", call.column-column)
			text.WriteString(padding)
			appendSpan(padding, UIStyle{})
		}
		text.WriteString(call.text)
		appendSpan(call.text, call.paint.style())
		if call.paint.href != "" && call.cells > 0 {
			link := TerminalHyperlink{
				Start:       call.column,
				End:         call.column + call.cells,
				Destination: call.paint.href,
			}
			if count := len(line.Hyperlinks); count > 0 && line.Hyperlinks[count-1].End == link.Start && line.Hyperlinks[count-1].Destination == link.Destination {
				line.Hyperlinks[count-1].End = link.End
			} else {
				line.Hyperlinks = append(line.Hyperlinks, link)
			}
		}
		column = call.column + call.cells
	}
	line.Text = text.String()
	return line
}

type uiCell struct {
	text  string
	style UIStyle
	href  string
}

func (l UILine) buildCells() []uiCell {
	spans := l.Spans
	if len(spans) == 0 {
		if l.Text == "" {
			return nil
		}
		spans = []UISpan{{Text: l.Text}}
	}
	cells := make([]uiCell, 0, len(l.Text))
	column := 0
	for _, span := range spans {
		graphemes := uniseg.NewGraphemes(span.Text)
		for graphemes.Next() {
			value := graphemes.Str()
			width := DisplayWidth(value)
			href := uiHyperlinkAt(l.Hyperlinks, column)
			if width == 0 && len(cells) > 0 {
				cells[len(cells)-1].text += value
				continue
			}
			cells = append(cells, uiCell{text: value, style: span.Style, href: href})
			column += width
		}
	}
	return cells
}

func uiHyperlinkAt(links []TerminalHyperlink, column int) string {
	for _, link := range links {
		if column >= link.Start && column < link.End {
			return link.Destination
		}
	}
	return ""
}

// RenderStyled emits the row with its styled spans and OSC-8 hyperlinks.
// Callers that only need plain text keep using Render.
func (l UILine) RenderStyled(themeID string, level StdoutColorLevel) string {
	if len(l.Spans) == 0 && len(l.Hyperlinks) == 0 {
		return l.Text
	}
	cells := l.buildCells()
	if len(cells) == 0 {
		return ""
	}
	var out strings.Builder
	var activeStyle UIStyle
	styleOpen := false
	activeHref := ""
	for _, cell := range cells {
		if cell.style != activeStyle {
			if styleOpen {
				out.WriteString("\x1b[0m")
				styleOpen = false
			}
			if sgr := uiStyleSGR(cell.style, themeID, level); sgr != "" {
				out.WriteString(sgr)
				styleOpen = true
			}
			activeStyle = cell.style
		}
		if cell.href != activeHref {
			if activeHref != "" {
				out.WriteString(osc8CloseSequence)
				activeHref = ""
			}
			if open := osc8OpenSequence(cell.href); open != "" {
				out.WriteString(open)
				activeHref = cell.href
			}
		}
		out.WriteString(cell.text)
	}
	if activeHref != "" {
		out.WriteString(osc8CloseSequence)
	}
	if styleOpen {
		out.WriteString("\x1b[0m")
	}
	return out.String()
}
