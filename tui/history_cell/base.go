package historycell

import (
	"strings"

	"codex_go/tui"
)

// Rust parity: codex-rs/tui/src/history_cell/base.rs.

type HistoryCell interface {
	DisplayLines(width int) []string
	RawLines() []string
}

// ImagePathCell is implemented by history cells that carry a local image
// artifact the owned fullscreen transcript may preview.
// GeneratedImageCell marks a local preview produced by image generation rather
// than one the user inspected. The fullscreen transcript sizes those across the
// body and left-aligns them (Rust transcript_view::layout PreviewKind::Generated).
type GeneratedImageCell interface {
	GeneratedImage() bool
}

type ImagePathCell interface {
	ImagePath() string
}

// TranscriptLinesCell exposes a full transcript rendering distinct from the
// bounded inline history preview.
type TranscriptLinesCell interface {
	TranscriptLines(width int) []string
}

// ActivityIDCell is implemented by history cells with stable activity
// disclosure identities (Rust HistoryCell::activity_ids).
type ActivityIDCell interface {
	ActivityIDs() []string
}

// ActivityDisclosureCell reports the inline details a compact activity preview
// hides. Rust parity: HistoryCell::activity_disclosure.
type ActivityDisclosureCell interface {
	ActivityDisclosure(width int) tui.ActivityDisclosure
}

// ToolCallLabelCell exposes output-free descriptions of its tool invocations
// in chronological order (Rust HistoryCell::tool_call_labels). A cell with no
// labels returns nil.
type ToolCallLabelCell interface {
	ToolCallLabels() []string
}

// ToolCallSummaryCell identifies completed, successful ExecCells whose calls
// contribute to Rust ToolGroup::explored and ToolGroup::ran.
type ToolCallSummaryCell interface {
	ToolCallSummaryClass() tui.ToolCallSummaryClass
}

// ToolCallDeclinedCell reports how many invocations in a tool cell were
// declined before running (Rust ExecCell::declined_count).
type ToolCallDeclinedCell interface {
	DeclinedCount() int
}

// ToolCallDeclinedCountFor resolves a cell's declined-call count.
func ToolCallDeclinedCountFor(cell HistoryCell) int {
	if declinedCell, ok := cell.(ToolCallDeclinedCell); ok {
		return declinedCell.DeclinedCount()
	}
	return 0
}

// ToolCallLabelsFor resolves a cell's invocation labels without falling back
// to rendered output. Cells without a tool label contribute none.
func ToolCallLabelsFor(cell HistoryCell) []string {
	if labelCell, ok := cell.(ToolCallLabelCell); ok {
		return append([]string(nil), labelCell.ToolCallLabels()...)
	}
	return nil
}

// ToolCallSummaryClassFor resolves whether this cell can contribute to Rust's
// explored/ran counts. Only completed, successful ExecCells qualify.
func ToolCallSummaryClassFor(cell HistoryCell) tui.ToolCallSummaryClass {
	if summaryCell, ok := cell.(ToolCallSummaryCell); ok {
		return summaryCell.ToolCallSummaryClass()
	}
	return tui.ToolCallSummaryNone
}

// ActivityDisclosureFor resolves a cell's disclosure metadata; cells without
// the optional interface have no inline detail control.
func ActivityDisclosureFor(cell HistoryCell, width int) tui.ActivityDisclosure {
	if disclosureCell, ok := cell.(ActivityDisclosureCell); ok {
		return disclosureCell.ActivityDisclosure(width)
	}
	return tui.ActivityDisclosure{}
}

type HyperlinkLine struct {
	Text  string
	Links []tui.TerminalHyperlink
}

type PlainHistoryCell struct {
	Lines []string
	// ToolCallLabels optionally carries explicit invocation labels for restored
	// or synthetic tool rows that otherwise render as plain text.
	ToolCallLabelsValue []string
	LabelKnown          bool
}

// WithToolCallLabel attaches one output-free label while keeping the rendered
// lines separate (Rust LabeledToolCell::with_tool_label).
func (c PlainHistoryCell) WithToolCallLabel(label string) PlainHistoryCell {
	c.ToolCallLabelsValue = []string{label}
	c.LabelKnown = true
	return c
}

func (c PlainHistoryCell) ToolCallLabels() []string {
	if !c.LabelKnown {
		return nil
	}
	return append([]string(nil), c.ToolCallLabelsValue...)
}

func NewPlainHistoryCell(lines []string) PlainHistoryCell {
	return PlainHistoryCell{Lines: append([]string(nil), lines...)}
}

func (c PlainHistoryCell) DisplayLines(width int) []string {
	_ = width
	return append([]string(nil), c.Lines...)
}

func (c PlainHistoryCell) RawLines() []string {
	return plainLines(c.Lines)
}

type WebHyperlinkHistoryCell struct {
	Lines []string
}

func NewWebHyperlinkHistoryCell(lines []string) WebHyperlinkHistoryCell {
	return WebHyperlinkHistoryCell{Lines: append([]string(nil), lines...)}
}

func (c WebHyperlinkHistoryCell) DisplayLines(width int) []string {
	_ = width
	return append([]string(nil), c.Lines...)
}

func (c WebHyperlinkHistoryCell) DisplayHyperlinkLines(width int) []HyperlinkLine {
	_ = width
	out := make([]HyperlinkLine, 0, len(c.Lines))
	for _, line := range c.Lines {
		out = append(out, HyperlinkLine{Text: line, Links: tui.WebLinksInText(line)})
	}
	return out
}

func (c WebHyperlinkHistoryCell) RawLines() []string {
	return plainLines(c.Lines)
}

type PrefixedWrappedHistoryCell struct {
	Text             string
	InitialPrefix    string
	SubsequentPrefix string
}

func NewPrefixedWrappedHistoryCell(text string, initialPrefix string, subsequentPrefix string) PrefixedWrappedHistoryCell {
	return PrefixedWrappedHistoryCell{
		Text:             text,
		InitialPrefix:    initialPrefix,
		SubsequentPrefix: subsequentPrefix,
	}
}

func (c PrefixedWrappedHistoryCell) DisplayLines(width int) []string {
	if width <= 0 {
		return nil
	}
	return tui.WrapLines(strings.Split(c.Text, "\n"), tui.WrapOptions{
		Width:            width,
		InitialIndent:    c.InitialPrefix,
		SubsequentIndent: c.SubsequentPrefix,
		BreakWords:       true,
	})
}

func (c PrefixedWrappedHistoryCell) RawLines() []string {
	return rawLinesFromSource(c.Text)
}

type CompositeHistoryCell struct {
	Parts []HistoryCell
}

func NewCompositeHistoryCell(parts []HistoryCell) CompositeHistoryCell {
	return CompositeHistoryCell{Parts: append([]HistoryCell(nil), parts...)}
}

func (c CompositeHistoryCell) DisplayLines(width int) []string {
	return joinCellLines(c.Parts, width, false)
}

func (c CompositeHistoryCell) RawLines() []string {
	out := []string{}
	first := true
	for _, part := range c.Parts {
		lines := part.RawLines()
		if len(lines) == 0 {
			continue
		}
		if !first {
			out = append(out, "")
		}
		out = append(out, lines...)
		first = false
	}
	return out
}

func joinCellLines(parts []HistoryCell, width int, raw bool) []string {
	out := []string{}
	first := true
	for _, part := range parts {
		var lines []string
		if raw {
			lines = part.RawLines()
		} else {
			lines = part.DisplayLines(width)
		}
		if len(lines) == 0 {
			continue
		}
		if !first {
			out = append(out, "")
		}
		out = append(out, lines...)
		first = false
	}
	return out
}

func rawLinesFromSource(source string) []string {
	switch {
	case strings.HasSuffix(source, "\r\n"):
		source = strings.TrimSuffix(source, "\r\n")
	case strings.HasSuffix(source, "\n"):
		source = strings.TrimSuffix(source, "\n")
	case strings.HasSuffix(source, "\r"):
		source = strings.TrimSuffix(source, "\r")
	}
	if source == "" {
		return nil
	}
	return strings.Split(source, "\n")
}

func plainLines(lines []string) []string {
	return append([]string(nil), lines...)
}
