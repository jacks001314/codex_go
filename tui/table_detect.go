package tui

import "strings"

// Rust parity: codex-rs/tui/src/table_detect.rs.

func ParseTableSegments(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil, false
	}
	hasOuterPipe := strings.HasPrefix(trimmed, "|") || strings.HasSuffix(trimmed, "|")
	content := strings.TrimPrefix(trimmed, "|")
	content = strings.TrimSuffix(content, "|")
	rawSegments := splitUnescapedPipe(content)
	if !hasOuterPipe && len(rawSegments) <= 1 {
		return nil, false
	}
	segments := make([]string, 0, len(rawSegments))
	for _, segment := range rawSegments {
		segments = append(segments, strings.TrimSpace(segment))
	}
	return segments, len(segments) > 0
}

func IsTableHeaderLine(line string) bool {
	segments, ok := ParseTableSegments(line)
	if !ok {
		return false
	}
	for _, segment := range segments {
		if segment != "" {
			return true
		}
	}
	return false
}

func IsTableDelimiterLine(line string) bool {
	segments, ok := ParseTableSegments(line)
	if !ok {
		return false
	}
	for _, segment := range segments {
		if !isTableDelimiterSegment(segment) {
			return false
		}
	}
	return true
}

func splitUnescapedPipe(content string) []string {
	segments := []string{}
	start := 0
	for i := 0; i < len(content); {
		switch content[i] {
		case '\\':
			i += 2
		case '|':
			segments = append(segments, content[start:i])
			start = i + 1
			i++
		default:
			i++
		}
	}
	return append(segments, content[start:])
}

func isTableDelimiterSegment(segment string) bool {
	trimmed := strings.TrimSpace(segment)
	if trimmed == "" {
		return false
	}
	trimmed = strings.TrimPrefix(trimmed, ":")
	trimmed = strings.TrimSuffix(trimmed, ":")
	return len(trimmed) >= 3 && strings.Trim(trimmed, "-") == ""
}

type FenceKind int

const (
	FenceOutside FenceKind = iota
	FenceMarkdown
	FenceOther
)

// Fence describes an opening fenced-code-block marker. It is shared by the
// streaming scanner and Markdown fence unwrapper so both apply the same
// indentation and blockquote rules.
type Fence struct {
	marker      rune
	length      int
	blockquoted bool
	kind        FenceKind
}

// OpenFence parses an opening fence. CommonMark permits up to three leading
// spaces; a leading tab reaches the indented-code column and is not a fence.
func OpenFence(rawLine string) (Fence, bool) {
	line, ok := stripFenceIndent(rawLine)
	if !ok {
		return Fence{}, false
	}
	blockquoted := strings.HasPrefix(strings.TrimLeft(line, " \t"), ">")
	text := StripBlockquotePrefix(line)
	marker, length, ok := ParseFenceMarker(text)
	if !ok {
		return Fence{}, false
	}
	kind := FenceOther
	if IsMarkdownFenceInfo(text, length) {
		kind = FenceMarkdown
	}
	return Fence{
		marker:      marker,
		length:      length,
		blockquoted: blockquoted,
		kind:        kind,
	}, true
}

// Closes reports whether rawLine closes the same fence context. A quoted
// opener requires a quoted closer; an unquoted opener ignores quoted markers.
func (f Fence) Closes(rawLine string) bool {
	line, ok := stripFenceIndent(rawLine)
	if !ok {
		return false
	}
	lineIsBlockquoted := strings.HasPrefix(strings.TrimLeft(line, " \t"), ">")
	if lineIsBlockquoted != f.blockquoted {
		return false
	}
	text := line
	if f.blockquoted {
		text = StripBlockquotePrefix(line)
	}
	marker, length, ok := ParseFenceMarker(text)
	return ok && marker == f.marker && length >= f.length && strings.TrimSpace(text[length:]) == ""
}

// Kind returns the content kind declared by the fence info string.
func (f Fence) Kind() FenceKind {
	return f.kind
}

// Blockquoted reports whether the opening marker was inside a blockquote.
func (f Fence) Blockquoted() bool {
	return f.blockquoted
}

func stripFenceIndent(rawLine string) (string, bool) {
	line := strings.TrimSuffix(rawLine, "\n")
	leadingSpaces := 0
	for leadingSpaces < len(line) && line[leadingSpaces] == ' ' {
		leadingSpaces++
	}
	if leadingSpaces >= 4 || (leadingSpaces < len(line) && line[leadingSpaces] == '\t') {
		return "", false
	}
	return line[leadingSpaces:], true
}

type FenceTracker struct {
	state *Fence
}

func NewFenceTracker() *FenceTracker {
	return &FenceTracker{}
}

func (t *FenceTracker) Advance(rawLine string) {
	if t.state != nil {
		if t.state.Closes(rawLine) {
			t.state = nil
		}
		return
	}
	fence, ok := OpenFence(rawLine)
	if ok {
		t.state = &fence
	}
}

func (t *FenceTracker) Kind() FenceKind {
	if t == nil || t.state == nil {
		return FenceOutside
	}
	return t.state.Kind()
}

func ParseFenceMarker(line string) (rune, int, bool) {
	if line == "" {
		return 0, 0, false
	}
	first := rune(line[0])
	if first != '`' && first != '~' {
		return 0, 0, false
	}
	length := 0
	for length < len(line) && rune(line[length]) == first {
		length++
	}
	if length < 3 {
		return 0, 0, false
	}
	return first, length, true
}

func IsMarkdownFenceInfo(trimmedLine string, markerLen int) bool {
	if markerLen > len(trimmedLine) {
		return false
	}
	info := strings.Fields(trimmedLine[markerLen:])
	if len(info) == 0 {
		return false
	}
	return strings.EqualFold(info[0], "md") || strings.EqualFold(info[0], "markdown")
}

func StripBlockquotePrefix(line string) string {
	rest := strings.TrimLeft(line, " \t")
	for {
		stripped, ok := strings.CutPrefix(rest, ">")
		if !ok {
			return rest
		}
		stripped = strings.TrimPrefix(stripped, " ")
		rest = strings.TrimLeft(stripped, " \t")
	}
}
