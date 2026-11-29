package streaming

import (
	"strings"

	"codex_go/tui"
)

// Rust parity: codex-rs/tui/src/streaming/table_holdback.rs.

type TableHoldbackKind int

const (
	TableHoldbackNone TableHoldbackKind = iota
	TableHoldbackPendingHeader
	TableHoldbackConfirmed
	TableHoldbackFence
)

type TableHoldbackState struct {
	Kind        TableHoldbackKind
	SourceStart int
}

type previousLineState struct {
	sourceStart int
	fenceKind   tui.FenceKind
	isHeader    bool
}

type TableHoldbackScanner struct {
	sourceOffset        int
	fenceTracker        *tui.FenceTracker
	previousLine        *previousLineState
	pendingHeaderStart  *int
	confirmedTableStart *int
	activeFenceStart    *int
}

func NewTableHoldbackScanner() *TableHoldbackScanner {
	return &TableHoldbackScanner{fenceTracker: tui.NewFenceTracker()}
}

func (s *TableHoldbackScanner) Reset() {
	*s = *NewTableHoldbackScanner()
}

func (s *TableHoldbackScanner) State() TableHoldbackState {
	if s.confirmedTableStart != nil {
		return TableHoldbackState{Kind: TableHoldbackConfirmed, SourceStart: *s.confirmedTableStart}
	}
	if s.activeFenceStart != nil {
		return TableHoldbackState{Kind: TableHoldbackFence, SourceStart: *s.activeFenceStart}
	}
	if s.pendingHeaderStart != nil {
		return TableHoldbackState{Kind: TableHoldbackPendingHeader, SourceStart: *s.pendingHeaderStart}
	}
	return TableHoldbackState{Kind: TableHoldbackNone}
}

// AllowsProsePreview mirrors Rust's TableHoldbackScanner::allows_prose_preview:
// partial prose can be previewed only outside a confirmed/pending table and
// outside a fenced code block.
func (s *TableHoldbackScanner) AllowsProsePreview() bool {
	return s.State().Kind == TableHoldbackNone
}

// Scan advances the scanner with the append-only committed source and the
// renderer's completed top-level-block boundary (Rust
// `TableHoldbackScanner::scan`, #50207). Holdback is released once the
// confirmed table's containing top-level block is stable; the remaining tail is
// rescanned so a later table in the same delta is still detected.
func (s *TableHoldbackScanner) Scan(source string, completedSourceLen int) {
	holdbackStart := -1
	switch state := s.State(); state.Kind {
	case TableHoldbackConfirmed, TableHoldbackPendingHeader:
		holdbackStart = state.SourceStart
	}
	if completedSourceLen < 0 {
		completedSourceLen = 0
	}
	if completedSourceLen > len(source) {
		completedSourceLen = len(source)
	}
	// A new block can start exactly at the next delta, implicitly ending a
	// quoted fence, so equality must reset the incremental state too.
	if s.sourceOffset <= completedSourceLen || (holdbackStart >= 0 && holdbackStart < completedSourceLen) {
		s.Reset()
		s.sourceOffset = completedSourceLen
	}
	if s.sourceOffset > len(source) {
		s.Reset()
		s.sourceOffset = len(source)
	}
	s.pushSourceChunk(source[s.sourceOffset:])
}

func (s *TableHoldbackScanner) pushSourceChunk(sourceChunk string) {
	if sourceChunk == "" {
		return
	}
	for _, sourceLine := range splitInclusiveNewline(sourceChunk) {
		s.pushLine(sourceLine)
	}
}

func (s *TableHoldbackScanner) pushLine(sourceLine string) {
	line := strings.TrimSuffix(sourceLine, "\n")
	sourceStart := s.sourceOffset
	fenceKind := s.fenceTracker.Kind()
	candidateText, hasCandidate := "", false
	if fenceKind != tui.FenceOther {
		candidateText, hasCandidate = tableCandidateText(line)
	}
	isHeader := hasCandidate && tui.IsTableHeaderLine(candidateText)
	isDelimiter := hasCandidate && tui.IsTableDelimiterLine(candidateText)

	if s.confirmedTableStart == nil && s.previousLine != nil &&
		s.previousLine.fenceKind != tui.FenceOther &&
		fenceKind != tui.FenceOther &&
		s.previousLine.isHeader &&
		isDelimiter {
		start := s.previousLine.sourceStart
		s.confirmedTableStart = &start
		s.pendingHeaderStart = nil
	}

	if s.confirmedTableStart == nil && strings.TrimSpace(line) != "" {
		if fenceKind != tui.FenceOther && isHeader {
			start := sourceStart
			s.pendingHeaderStart = &start
		} else {
			s.pendingHeaderStart = nil
		}
	}

	s.previousLine = &previousLineState{sourceStart: sourceStart, fenceKind: fenceKind, isHeader: isHeader}
	s.fenceTracker.Advance(line)
	// Track whether we are inside an unclosed fenced code block so the stream
	// renderer can hold back its lines until the block closes (Rust
	// TopLevelBlockTracker parity). Any line that returns to FenceOutside ends
	// the holdback.
	afterFence := s.fenceTracker.Kind()
	if s.activeFenceStart == nil && fenceKind == tui.FenceOutside && afterFence != tui.FenceOutside {
		start := sourceStart
		s.activeFenceStart = &start
	}
	if afterFence == tui.FenceOutside {
		s.activeFenceStart = nil
	}
	s.sourceOffset += len(sourceLine)
}

func TableHoldbackStateFor(source string) TableHoldbackState {
	scanner := NewTableHoldbackScanner()
	scanner.Scan(source, 0)
	return scanner.State()
}

func tableCandidateText(line string) (string, bool) {
	stripped := strings.TrimSpace(tui.StripBlockquotePrefix(line))
	if _, ok := tui.ParseTableSegments(stripped); ok {
		return stripped, true
	}
	return "", false
}

func splitInclusiveNewline(text string) []string {
	if text == "" {
		return nil
	}
	out := []string{}
	start := 0
	for i, r := range text {
		if r == '\n' {
			out = append(out, text[start:i+1])
			start = i + 1
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}
