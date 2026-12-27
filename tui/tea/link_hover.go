package tea

import (
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"

	codextui "codex_go/tui"
	"codex_go/utils"
)

// Rust #62390/#70422: ordinary transcript links respond to hover by removing
// underline without changing their foreground or background. Find matches that
// are already reversed keep their reverse video. Disclosure controls and the
// warning notice still use a foreground emphasis.
type paintedLinkSpan struct {
	bodyStart    int
	bodyEnd      int
	restore      string
	occurrenceID string
}

// paintedLinkSpanAt reports the OSC 8 link painted at column col of row.
func paintedLinkSpanAt(row string, col int) (paintedLinkSpan, bool) {
	if col < 0 || row == "" {
		return paintedLinkSpan{}, false
	}
	links := codextui.TerminalLinksInLine(row)
	for _, link := range links {
		if col >= link.Start && col < link.End {
			bodyStart, bodyEnd, ok := rawLinkBodyBounds(row, link.Start, link.End)
			if !ok {
				return paintedLinkSpan{}, false
			}
			return paintedLinkSpan{
				bodyStart:    bodyStart,
				bodyEnd:      bodyEnd,
				restore:      activeSGRAt(row, bodyStart),
				occurrenceID: link.OccurrenceID,
			}, true
		}
	}
	return paintedLinkSpan{}, false
}

// restylePaintedLink paints fg over one span and restores surrounding SGR.
// This remains used for disclosure and warning controls, whose hover keeps the
// foreground emphasis defined by #62390.
func restylePaintedLink(row string, span paintedLinkSpan, fg string) string {
	if fg == "" || span.bodyStart < 0 || span.bodyEnd > len(row) || span.bodyStart > span.bodyEnd {
		return row
	}
	var builder strings.Builder
	builder.Grow(len(row) + len(fg) + len(span.restore))
	builder.WriteString(row[:span.bodyStart])
	builder.WriteString(fg)
	builder.WriteString(row[span.bodyStart:span.bodyEnd])
	builder.WriteString(span.restore)
	builder.WriteString(row[span.bodyEnd:])
	return builder.String()
}

// removeUnderlineFromSpan removes UNDERLINED from the cells in one span while
// preserving colors and every other modifier. A Find hit has REVERSED and is
// left untouched, matching Rust paint_link_hover.
func removeUnderlineFromSpan(row string, span paintedLinkSpan) string {
	if span.bodyStart < 0 || span.bodyEnd > len(row) || span.bodyStart >= span.bodyEnd {
		return row
	}
	body := row[span.bodyStart:span.bodyEnd]
	if !strings.Contains(body, "\x1b[") {
		return row[:span.bodyStart] + "\x1b[24m" + body + span.restore + row[span.bodyEnd:]
	}
	out := row[:span.bodyStart]
	active := activeSGRStateAt(row, span.bodyStart)
	for i := 0; i < len(body); {
		if body[i] == 0x1b {
			next, sequence := ansiSequence(body[i:])
			out += sequence
			updateSGRState(&active, sequence)
			i += next
			continue
		}
		if active.reversed {
			_, size := utf8.DecodeRuneInString(body[i:])
			out += body[i : i+size]
			i += size
			continue
		}
		if active.underlined {
			out += "\x1b[24m"
			active.underlined = false
		}
		r, size := utf8.DecodeRuneInString(body[i:])
		out += body[i : i+size]
		i += size
		_ = r
	}
	if active.underlined {
		out += "\x1b[24m"
	}
	return out + row[span.bodyEnd:]
}

type sgrState struct {
	bold, dim, underlined, reversed bool
}

func activeSGRStateAt(row string, end int) sgrState {
	var state sgrState
	for i := 0; i < len(row) && i < end; {
		if row[i] == 0x1b && strings.HasPrefix(row[i:], "\x1b[") {
			next, sequence := ansiSequence(row[i:])
			updateSGRState(&state, sequence)
			i += next
			continue
		}
		_, size := utf8.DecodeRuneInString(row[i:])
		if size == 0 {
			break
		}
		i += size
	}
	return state
}

func updateSGRState(state *sgrState, sequence string) {
	if !strings.HasPrefix(sequence, "\x1b[") || !strings.HasSuffix(sequence, "m") {
		return
	}
	parameters := sequence[2 : len(sequence)-1]
	if parameters == "" {
		*state = sgrState{}
		return
	}
	parts := strings.Split(parameters, ";")
	for i := 0; i < len(parts); i++ {
		switch parts[i] {
		case "0":
			*state = sgrState{}
		case "1":
			state.bold = true
		case "2":
			state.dim = true
		case "4", "4:1", "4:2", "4:3", "4:4", "4:5", "4:6":
			state.underlined = true
		case "7":
			state.reversed = true
		case "22":
			state.bold, state.dim = false, false
		case "24":
			state.underlined = false
		case "27":
			state.reversed = false
		case "38", "48", "58":
			if i+1 < len(parts) {
				if parts[i+1] == "2" {
					i += 4
				} else if parts[i+1] == "5" {
					i += 2
				}
			}
		}
	}
}

// removeUnderlineFromOccurrence removes underlines from all visible fragments
// of the occurrence containing span. Rows with the same occurrence id are
// folded together so wrapped links highlight as one unit.
func removeUnderlineFromOccurrence(rows []string, rowIndex int, span paintedLinkSpan) []string {
	if span.occurrenceID == "" {
		rows[rowIndex] = removeUnderlineFromSpan(rows[rowIndex], span)
		return rows
	}
	for i, row := range rows {
		for _, link := range codextui.TerminalLinksInLine(row) {
			if link.OccurrenceID != span.occurrenceID {
				continue
			}
			bodyStart, bodyEnd, ok := rawLinkBodyBounds(row, link.Start, link.End)
			if !ok {
				continue
			}
			rows[i] = removeUnderlineFromSpan(row, paintedLinkSpan{
				bodyStart: bodyStart, bodyEnd: bodyEnd,
				restore: activeSGRAt(row, bodyStart), occurrenceID: link.OccurrenceID,
			})
			row = rows[i]
		}
	}
	return rows
}

const osc8Prefix = "\x1b]8;;"

// parseOSC8 is retained for callers/tests that exercise the small parser.
func parseOSC8(row string, i int) (bodyStart int, hasURL bool, ok bool) {
	if i < 0 || i >= len(row) {
		return 0, false, false
	}
	end, params, uri, valid := codextui.ParseOSC8HyperlinkAt(row, i)
	if !valid {
		return 0, false, false
	}
	_ = params
	return end, uri != "", true
}

// csiEnd returns the index just past a CSI sequence that starts at i, or -1.
func csiEnd(row string, i int) int {
	for k := i + 2; k < len(row); k++ {
		if row[k] >= 0x40 && row[k] <= 0x7e {
			return k + 1
		}
	}
	return -1
}

// linkHoverApplies reports whether the pointer may highlight a painted link:
// the TUI owns the screen and no overlay, modal, dashboard, picker, or text
// selection owns the pointer (Rust #62390/#70422).
func (m *Model) linkHoverApplies() bool {
	if m == nil || !m.mouseCaptureActive {
		return false
	}
	return m.ownedScreen && m.overlay == nil && m.modal == nil && m.agentsOverview == nil &&
		!m.transcriptSelection.active && !m.renderedSelection.active
}

// linkHoverSGR is the foreground painted over disclosure controls and warning
// notices. Ordinary transcript links use underline removal instead.
func (m *Model) linkHoverSGR() string {
	if m != nil {
		if sgr := codextui.ThemeAccentSGR(m.activeTUITheme(), codextui.DetectStdoutColorLevel()); sgr != "" {
			return sgr
		}
	}
	return "\x1b[1;36m"
}

// applyLinkHover updates the painted link under the pointer. Ordinary links
// lose UNDERLINED, while disclosure/warning controls get foreground emphasis.
func (m *Model) applyLinkHover(frame string) string {
	if m != nil {
		m.hoverTargetActive = false
	}
	if m == nil || !m.hoverPointerSet || frame == "" || !m.linkHoverApplies() {
		return frame
	}
	rows := strings.Split(frame, "\n")
	if m.hoverPointerY < 0 || m.hoverPointerY >= len(rows) {
		return frame
	}
	row := rows[m.hoverPointerY]
	span, ok := paintedLinkSpanAt(row, m.hoverPointerX)
	if ok {
		m.hoverTargetActive = true
		return strings.Join(removeUnderlineFromOccurrence(rows, m.hoverPointerY, span), "\n")
	}
	if m.transcriptDisclosureControlsEnabled() {
		span, ok = paintedDisclosureControlSpan(row, m.hoverPointerX)
	}
	if !ok {
		span, ok = paintedWarningNoticeSpan(row, m.hoverPointerX)
	}
	if !ok {
		return frame
	}
	m.hoverTargetActive = true
	rows[m.hoverPointerY] = restylePaintedLink(row, span, m.linkHoverSGR())
	return strings.Join(rows, "\n")
}

// rawLinkBodyBounds maps a terminal link's display range to the exact raw byte
// range of its body, excluding the OSC 8 opener and closer.
func rawLinkBodyBounds(row string, startCol, endCol int) (int, int, bool) {
	column := 0
	bodyStart, bodyEnd := -1, -1
	for i := 0; i < len(row); {
		if row[i] == 0x1b {
			next, sequence := ansiSequence(row[i:])
			if strings.HasPrefix(sequence, "\x1b]8;") {
				if kind := codextui.ParseOSC8HyperlinkSequence(sequence); kind == codextui.OSC8Open {
					if column == startCol {
						bodyStart = i + next
					}
				} else if kind == codextui.OSC8Close && column == endCol && bodyStart >= 0 {
					bodyEnd = i
					return bodyStart, bodyEnd, true
				}
			}
			i += next
			continue
		}
		if column == endCol && bodyStart >= 0 {
			return bodyStart, i, true
		}
		_, size := utf8.DecodeRuneInString(row[i:])
		r, _ := utf8.DecodeRuneInString(row[i:])
		width := runewidth.RuneWidth(r)
		if width < 0 {
			width = 0
		}
		column += width
		i += size
	}
	if bodyStart >= 0 && column == endCol {
		return bodyStart, len(row), true
	}
	return 0, 0, false
}

// rawIndexAtDisplayColumn returns the raw byte index where display column col
// begins, skipping ANSI/OSC escape sequences.
func rawIndexAtDisplayColumn(row string, col int) (int, bool) {
	if col < 0 {
		return 0, false
	}
	column := 0
	for i := 0; i < len(row); {
		if row[i] == 0x1b {
			next, _ := ansiSequence(row[i:])
			if next <= 0 {
				return 0, false
			}
			i += next
			continue
		}
		if column >= col {
			return i, true
		}
		r, size := utf8.DecodeRuneInString(row[i:])
		width := runewidth.RuneWidth(r)
		if width < 0 {
			width = 0
		}
		column += width
		i += size
	}
	if column >= col {
		return len(row), true
	}
	return 0, false
}

func activeSGRAt(row string, index int) string {
	last := ""
	for i := 0; i < len(row) && i < index; {
		if row[i] == 0x1b && strings.HasPrefix(row[i:], "\x1b[") {
			next, sequence := ansiSequence(row[i:])
			if next <= 0 {
				return last
			}
			if strings.HasSuffix(sequence, "m") {
				last = sequence
			}
			i += next
			continue
		}
		_, size := utf8.DecodeRuneInString(row[i:])
		if size == 0 {
			break
		}
		i += size
	}
	return last
}

func ansiSequence(value string) (int, string) {
	if len(value) < 2 {
		return len(value), value
	}
	switch value[1] {
	case '[':
		for index := 2; index < len(value); index++ {
			if value[index] >= 0x40 && value[index] <= 0x7e {
				return index + 1, value[:index+1]
			}
		}
		return len(value), value
	case ']':
		for index := 2; index < len(value); index++ {
			if value[index] == 0x07 {
				return index + 1, value[:index+1]
			}
			if value[index] == 0x1b && index+1 < len(value) && value[index+1] == '\\' {
				return index + 2, value[:index+2]
			}
		}
		return len(value), value
	default:
		return 2, value[:2]
	}
}

func trimTrailingSGRReset(row string) int {
	end := len(row)
	for end > 0 {
		if row[end-1] != 'm' {
			return end
		}
		start := strings.LastIndexByte(row[:end], 0x1b)
		if start < 0 {
			return end
		}
		seq := row[start:end]
		if seq != "\x1b[0m" && seq != "\x1b[m" {
			return end
		}
		end = start
	}
	return end
}

func paintedDisclosureControlSpan(row string, col int) (paintedLinkSpan, bool) {
	if col < 0 || !isTranscriptDisclosureControlLine(row) {
		return paintedLinkSpan{}, false
	}
	visible := utils.StripANSI(row)
	trimmed := strings.TrimSpace(visible)
	if trimmed == "" {
		return paintedLinkSpan{}, false
	}
	indent := codextui.DisplayWidth(visible[:strings.Index(visible, trimmed)])
	start := indent
	end := indent + codextui.DisplayWidth(trimmed)
	if col < start || col >= end {
		return paintedLinkSpan{}, false
	}
	bodyStart, ok := rawIndexAtDisplayColumn(row, start)
	if !ok {
		return paintedLinkSpan{}, false
	}
	bodyEnd := trimTrailingSGRReset(row)
	if bodyEnd <= bodyStart {
		return paintedLinkSpan{}, false
	}
	return paintedLinkSpan{bodyStart: bodyStart, bodyEnd: bodyEnd, restore: activeSGRAt(row, bodyStart)}, true
}

func paintedWarningNoticeSpan(row string, col int) (paintedLinkSpan, bool) {
	if col < 0 {
		return paintedLinkSpan{}, false
	}
	visible := utils.StripANSI(row)
	glyph := strings.Index(visible, "\u26a0")
	if glyph < 0 {
		return paintedLinkSpan{}, false
	}
	start := codextui.DisplayWidth(visible[:glyph])
	end := codextui.DisplayWidth(visible)
	if col < start || col >= end {
		return paintedLinkSpan{}, false
	}
	bodyStart, ok := rawIndexAtDisplayColumn(row, start)
	if !ok {
		return paintedLinkSpan{}, false
	}
	bodyEnd := trimTrailingSGRReset(row)
	if bodyEnd <= bodyStart {
		return paintedLinkSpan{}, false
	}
	return paintedLinkSpan{bodyStart: bodyStart, bodyEnd: bodyEnd, restore: activeSGRAt(row, bodyStart)}, true
}
