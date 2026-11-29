package tui

// Rust parity: codex-rs/tui/src/ui_tree/render/prepare.rs and
// render/text.rs. Preparation inherits styles down the tree, collapses
// whitespace across styled leaves and measures every row child before layout.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// PreparedUITree is a display tree whose inline content is already split into
// styled chunks and measured. It keeps the Rust prepare/layout split so a tree
// can be measured once and rendered at several widths.
type PreparedUITree struct {
	root *preparedUINode
}

// Prepare builds the measured display tree.
func (n *UINode) Prepare() PreparedUITree {
	if n == nil {
		return PreparedUITree{}
	}
	return PreparedUITree{root: prepareUINode(n, uiPaint{})}
}

// uiPaint is the style inherited down one prepared subtree.
type uiPaint struct {
	foreground    UIColor
	hasForeground bool
	background    UIColor
	hasBackground bool
	bold          bool
	italic        bool
	underline     bool
	href          string
	preserveSpace bool
	breakWords    bool
	badgeColor    UIBadgeColor
}

func (p uiPaint) style() UIStyle {
	style := UIStyle{BadgeColor: p.badgeColor, Bold: p.bold, Italic: p.italic, Underline: p.underline}
	if p.hasForeground {
		style.Foreground = p.foreground
	}
	if p.hasBackground {
		style.Background = p.background
	}
	return style
}

type preparedUIWidths struct {
	minimum   uint64
	preferred uint64
}

type preparedUINode struct {
	text      *preparedUIText
	row       *preparedUIRow
	col       *preparedUICol
	clamped   *preparedUIClamp
	spacer    bool
	stretches bool
	// empty marks a flex item whose element prepared to nothing, so the row
	// still spends a gap on it (Rust prepare::NodeKind::Empty).
	empty  bool
	widths preparedUIWidths
}

type preparedUICol struct {
	children []*preparedUINode
	gap      uint64
	spacers  int
}

type preparedUIClamp struct {
	content  *preparedUINode
	maxLines uint64
	marker   uiPaint
}

type preparedUIRow struct {
	children []*preparedUINode
	gap      uint64
	wrap     UIRowWrap
	justify  UIRowJustify
	// paint styles the configured gaps. leading styles only the alignment
	// padding, which keeps the row background and never inherits a link
	// (Rust prepare::RowPaint).
	paint   uiPaint
	leading uiPaint
}

type preparedUIText struct {
	hasAuthoredBreak bool
	lines            [][]uiChunk
}

type uiRun struct {
	text  string
	paint uiPaint
	badge bool
}

type uiChunk struct {
	runs          []uiRun
	widthCells    int
	trailingSpace *uiPaint
	badge         bool
}

type uiInlineText struct {
	text  preparedUIText
	line  []uiRun
	space *uiPaint
}

func (p UITextProps) applyTo(paint *uiPaint) {
	if p.Color != nil {
		paint.foreground = *p.Color
		paint.hasForeground = true
	}
	if p.Weight != nil {
		paint.bold = *p.Weight == UITextWeightBold
	}
	if p.Italic != nil {
		paint.italic = *p.Italic
	}
	if p.Underline != nil {
		paint.underline = *p.Underline
	}
	paint.preserveSpace = paint.preserveSpace || (p.PreserveWhitespace && p.MaxLines == nil)
}

func prepareUINode(node *UINode, paint uiPaint) *preparedUINode {
	if node == nil {
		return nil
	}
	items := make([]*preparedUINode, 0, 2)
	inline := &uiInlineText{}
	collectUIInline(&items, inline, node, paint)
	if text := prepareUIText(inline); text != nil {
		items = append(items, text)
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return items[0]
	}
	return prepareUIRow(items, 0, UIRowWrapNowrap, "", paint)
}

func collectUIInline(items *[]*preparedUINode, inline *uiInlineText, node *UINode, paint uiPaint) {
	if node == nil {
		return
	}
	if node.Kind == UINodeString {
		inline.pushLeaf(node.Text, paint)
		return
	}
	finishInline := func() {
		if text := prepareUIText(inline); text != nil {
			*items = append(*items, text)
		}
		*inline = uiInlineText{}
	}
	if node.Kind == UINodeText && node.Props.MaxLines != nil {
		finishInline()
		props := node.Props
		maxLines := *props.MaxLines
		props.MaxLines = nil
		props.PreserveWhitespace = false
		props.applyTo(&paint)
		paint.breakWords = true
		content := &UINode{Kind: UINodeText, Props: props, Children: node.Children}
		if prepared := prepareUINode(content, paint); prepared != nil {
			marker := paint
			marker.href = ""
			*items = append(*items, &preparedUINode{
				clamped: &preparedUIClamp{content: prepared, maxLines: maxLines, marker: marker},
				widths:  preparedUIWidths{minimum: prepared.breakableMinimum(), preferred: prepared.widths.preferred},
			})
		}
		return
	}
	if node.Kind == UINodeRow {
		finishInline()
		if node.Background != nil {
			paint.background = *node.Background
			paint.hasBackground = true
		}
		var children []*preparedUINode
		if node.Justify != nil {
			children = flexUIItems(node.Children, paint)
		} else {
			children = make([]*preparedUINode, 0, len(node.Children))
			for _, child := range node.Children {
				if prepared := prepareUINode(child, paint); prepared != nil {
					children = append(children, prepared)
				}
			}
		}
		justify := UIRowJustify("")
		if node.Justify != nil {
			justify = *node.Justify
		}
		if row := prepareUIRow(children, node.Gap, node.Wrap, justify, paint); row != nil {
			*items = append(*items, row)
		}
		return
	}
	if node.Kind == UINodeCol || (node.Kind == UINodeBox && node.Direction != "row") {
		finishInline()
		if col := prepareUICol(flexUIItems(node.Children, paint), node.Gap); col != nil {
			*items = append(*items, col)
		}
		return
	}
	if node.Kind == UINodeBox && node.Direction == "row" {
		finishInline()
		if node.Background != nil {
			paint.background = *node.Background
			paint.hasBackground = true
		}
		justify := UIRowJustifyStart
		if node.Justify != nil {
			justify = *node.Justify
		}
		if row := prepareUIRow(flexUIItems(node.Children, paint), node.Gap, node.Wrap, justify, paint); row != nil {
			*items = append(*items, row)
		}
		return
	}
	if node.Kind == UINodeSpacer {
		finishInline()
		*items = append(*items, &preparedUINode{empty: true})
		return
	}
	if node.Kind == UINodeBadge {
		label := ""
		if len(node.Children) == 1 && node.Children[0] != nil {
			label = node.Children[0].Text
		}
		inline.pushBadge(label, node.BadgeColor, paint)
		return
	}
	switch node.Kind {
	case UINodeText:
		node.Props.applyTo(&paint)
	case UINodeLink:
		paint.href = node.Href.String()
		paint.underline = true
	case UINodeBold:
		paint.bold = true
	case UINodeItalic:
		paint.italic = true
	case UINodeUnderline:
		paint.underline = true
	case UINodeCode:
		paint.preserveSpace = true
		paint.bold = false
	}
	for _, child := range node.Children {
		collectUIInline(items, inline, child, paint)
	}
}

func (n *preparedUINode) breakableMinimum() uint64 {
	if n == nil {
		return 0
	}
	if n.text != nil {
		var minimum uint64
		for _, line := range n.text.lines {
			for _, chunk := range line {
				if cells := uint64(chunk.minimumCells()); cells > minimum {
					minimum = cells
				}
			}
		}
		return minimum
	}
	if n.col != nil {
		var minimum uint64
		for _, child := range n.col.children {
			if value := child.breakableMinimum(); value > minimum {
				minimum = value
			}
		}
		return minimum
	}
	return n.widths.minimum
}

func prepareUIText(inline *uiInlineText) *preparedUINode {
	text := inline.finish()
	if len(text.lines) == 0 {
		return nil
	}
	var widths preparedUIWidths
	for _, line := range text.lines {
		width := 0
		for _, chunk := range line {
			cells := uint64(chunk.widthCells)
			if cells > widths.minimum {
				widths.minimum = cells
			}
			width += chunk.widthCells
			if chunk.trailingSpace != nil {
				width++
			}
		}
		if uint64(width) > widths.preferred {
			widths.preferred = uint64(width)
		}
	}
	return &preparedUINode{text: &text, widths: widths}
}

func prepareUIRow(children []*preparedUINode, gap uint64, wrap UIRowWrap, justify UIRowJustify, paint uiPaint) *preparedUINode {
	kept := make([]*preparedUINode, 0, len(children))
	for _, child := range children {
		if child == nil {
			continue
		}
		kept = append(kept, child)
	}
	if len(kept) == 0 {
		return nil
	}
	gaps := gap * uint64(len(kept)-1)
	widths := preparedUIWidths{preferred: gaps}
	if wrap == UIRowWrapNowrap {
		widths.minimum = gaps
		for _, child := range kept {
			widths.minimum += child.widths.minimum
		}
	} else {
		for _, child := range kept {
			if child.widths.minimum > widths.minimum {
				widths.minimum = child.widths.minimum
			}
		}
	}
	for _, child := range kept {
		widths.preferred += child.widths.preferred
	}
	leading := uiPaint{background: paint.background, hasBackground: paint.hasBackground}
	return &preparedUINode{
		row:       &preparedUIRow{children: kept, gap: gap, wrap: wrap, justify: justify, paint: paint, leading: leading},
		stretches: slices.ContainsFunc(kept, func(child *preparedUINode) bool { return child.stretches || child.spacer }),
		widths:    widths,
	}
}

func prepareUICol(children []*preparedUINode, gap uint64) *preparedUINode {
	kept := make([]*preparedUINode, 0, len(children))
	var widths preparedUIWidths
	spacers := 0
	for _, child := range children {
		if child == nil || (child.isEmpty() && !child.spacer) {
			continue
		}
		kept = append(kept, child)
		if child.widths.minimum > widths.minimum {
			widths.minimum = child.widths.minimum
		}
		if child.widths.preferred > widths.preferred {
			widths.preferred = child.widths.preferred
		}
		if child.spacer {
			spacers++
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return &preparedUINode{col: &preparedUICol{children: kept, gap: gap, spacers: spacers}, stretches: spacers > 0, widths: widths}
}

// flexUIItems groups consecutive bare strings into one item so an explicit
// justify can position the authored text and row elements independently (Rust
// prepare::flex_items).
func flexUIItems(children []*UINode, paint uiPaint) []*preparedUINode {
	items := make([]*preparedUINode, 0, len(children))
	inline := &uiInlineText{}
	flush := func() {
		if text := prepareUIText(inline); text != nil {
			items = append(items, text)
		}
		*inline = uiInlineText{}
	}
	for _, child := range children {
		if child == nil {
			continue
		}
		if child.Kind == UINodeString {
			inline.pushLeaf(child.Text, paint)
			continue
		}
		flush()
		if child.Kind == UINodeSpacer {
			items = append(items, &preparedUINode{spacer: true})
			continue
		}
		if prepared := prepareUINode(child, paint); prepared != nil {
			items = append(items, prepared)
			continue
		}
		// An element that prepared to nothing still separates flex gaps.
		items = append(items, &preparedUINode{empty: true})
	}
	flush()
	return items
}

// isEmpty reports a prepared text node that paints no cells and authored no
// break, so its parent row drops it instead of spending a gap on it.
func (n *preparedUINode) isEmpty() bool {
	return n.widths.preferred == 0 && n.text != nil && !n.text.hasAuthoredBreak
}

func (in *uiInlineText) pushLeaf(raw string, paint uiPaint) {
	text := sanitizeUITreeText(boundedUITreeText(raw))
	if paint.preserveSpace {
		in.pushPreservedLeaf(text, paint)
		return
	}
	start := 0
	for index := 0; index < len(text); {
		r, size := utf8.DecodeRuneInString(text[index:])
		if r != ' ' && r != '\t' && r != '\n' {
			index += size
			continue
		}
		if start < index {
			in.pushSpace()
			in.line = append(in.line, uiRun{text: text[start:index], paint: paint})
		}
		if r == '\n' {
			in.text.lines = append(in.text.lines, buildUIChunks(in.line))
			in.line = nil
			in.space = nil
		} else if len(in.line) > 0 && in.space == nil {
			space := paint
			in.space = &space
		}
		index += size
		start = index
	}
	if start < len(text) {
		in.pushSpace()
		in.line = append(in.line, uiRun{text: text[start:], paint: paint})
	}
}

func (in *uiInlineText) pushPreservedLeaf(text string, paint uiPaint) {
	for _, r := range text {
		switch r {
		case '\n':
			in.text.lines = append(in.text.lines, buildUIChunks(in.line))
			in.line = nil
		case '\t':
			in.line = append(in.line, uiRun{text: "        ", paint: paint})
		default:
			in.line = append(in.line, uiRun{text: string(r), paint: paint})
		}
	}
}

func (in *uiInlineText) pushBadge(raw string, color UIBadgeColor, paint uiPaint) {
	label := strings.Join(strings.Fields(sanitizeUITreeText(boundedUITreeText(raw))), " ")
	paint.badgeColor = color
	paint.bold = false
	in.pushSpace()
	in.line = append(in.line, uiRun{text: " " + label + " ", paint: paint, badge: true})
}

func (in *uiInlineText) pushSpace() {
	if in.space == nil {
		return
	}
	in.line = append(in.line, uiRun{text: " ", paint: *in.space})
	in.space = nil
}

func (in *uiInlineText) finish() preparedUIText {
	in.text.hasAuthoredBreak = len(in.text.lines) > 0
	if len(in.line) > 0 {
		in.text.lines = append(in.text.lines, buildUIChunks(in.line))
	}
	in.line = nil
	in.space = nil
	return in.text
}

type uiGrapheme struct {
	text  string
	paint uiPaint
}

func buildUIChunks(runs []uiRun) []uiChunk {
	var chunks []uiChunk
	var ordinary []uiRun
	flush := func() {
		chunks = append(chunks, buildUIOrdinaryChunks(ordinary)...)
		ordinary = nil
	}
	for _, run := range runs {
		if !run.badge {
			ordinary = append(ordinary, run)
			continue
		}
		flush()
		chunks = append(chunks, uiChunk{runs: []uiRun{run}, widthCells: DisplayWidth(run.text), badge: true})
	}
	flush()
	return chunks
}

func buildUIOrdinaryChunks(runs []uiRun) []uiChunk {
	graphemes := buildUIGraphemes(runs)
	if len(graphemes) == 0 {
		return nil
	}
	chunks := make([]uiChunk, 0, 4)
	chunk := uiChunk{}
	var previous rune
	wordHyphen := false
	for index, grapheme := range graphemes {
		if index > 0 {
			first, _ := utf8.DecodeRuneInString(grapheme.text)
			canBreak := false
			switch previous {
			case '-':
				canBreak = wordHyphen && isUIAlphanumeric(first)
			case '\u00ad':
				canBreak = false
			default:
				canBreak = uiBreakOpportunity(previous, first)
			}
			if canBreak {
				chunks = appendChunkBreak(chunks, &chunk)
			}
		}
		chunk.appendGrapheme(grapheme.text, grapheme.paint)
		if grapheme.paint.breakWords {
			chunks = appendChunkBreak(chunks, &chunk)
		}
		for _, ch := range grapheme.text {
			wordHyphen = ch == '-' && isUIAlphanumeric(previous)
			previous = ch
		}
	}
	if len(chunk.runs) > 0 {
		chunks = append(chunks, chunk)
	}
	return chunks
}

func (chunk uiChunk) minimumCells() int {
	return chunk.widthCells
}

func appendChunkBreak(chunks []uiChunk, chunk *uiChunk) []uiChunk {
	if len(chunk.runs) == 0 {
		return chunks
	}
	if last := len(chunk.runs) - 1; chunk.runs[last].text == " " {
		paint := chunk.runs[last].paint
		chunk.trailingSpace = &paint
		chunk.runs = chunk.runs[:last]
		chunk.widthCells--
	}
	if len(chunk.runs) > 0 {
		chunks = append(chunks, *chunk)
	}
	*chunk = uiChunk{}
	return chunks
}

func (chunk *uiChunk) appendGrapheme(text string, paint uiPaint) {
	if last := len(chunk.runs) - 1; last >= 0 && text != " " && chunk.runs[last].text != " " && chunk.runs[last].paint == paint {
		chunk.runs[last].text += text
	} else {
		chunk.runs = append(chunk.runs, uiRun{text: text, paint: paint})
	}
	chunk.widthCells += DisplayWidth(text)
}

// buildUIGraphemes segments the concatenated leaves together so a cluster that
// spans style boundaries keeps the first style and only keeps its hyperlink
// when every contributing leaf agrees on it.
func buildUIGraphemes(runs []uiRun) []uiGrapheme {
	if len(runs) == 0 {
		return nil
	}
	var combined strings.Builder
	type segment struct {
		start int
		end   int
		paint uiPaint
	}
	segments := make([]segment, 0, len(runs))
	for _, run := range runs {
		start := combined.Len()
		combined.WriteString(run.text)
		segments = append(segments, segment{start: start, end: combined.Len(), paint: run.paint})
	}
	text := combined.String()
	if text == "" {
		return nil
	}
	graphemes := make([]uiGrapheme, 0, len(text))
	cursor := 0
	next := uniseg.NewGraphemes(text)
	for next.Next() {
		start, end := next.Positions()
		for cursor+1 < len(segments) && segments[cursor].end <= start {
			cursor++
		}
		paint := segments[cursor].paint
		for index := cursor; index < len(segments) && segments[index].start < end; index++ {
			if segments[index].paint.href != paint.href {
				paint.href = ""
				break
			}
		}
		graphemes = append(graphemes, uiGrapheme{text: text[start:end], paint: paint})
	}
	return graphemes
}

func uiBreakOpportunity(previous rune, current rune) bool {
	if previous == ' ' || previous == '\t' {
		return true
	}
	if previous == '\u00a0' || current == '\u00a0' {
		return false
	}
	if uiIsCJK(previous) || uiIsCJK(current) {
		return true
	}
	return false
}

func uiIsCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r) ||
		(r >= 0x2e80 && r <= 0x2fff)
}

func isUIAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
