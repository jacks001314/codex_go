package tui

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"codex_go/utils"
)

// Rust parity: codex-rs/tui/src/terminal_hyperlinks.rs.

type TerminalHyperlink struct {
	Start       int
	End         int
	Destination string
	// OccurrenceID identifies one source link occurrence when the same destination
	// appears more than once (or when its rendered fragments wrap across rows).
	OccurrenceID string
}

// AnnotateWebURLsInLine wraps web URLs in a rendered terminal line with OSC-8
// hyperlink sequences. ANSI styling around a URL (e.g. cyan link text) is
// preserved because the URL bytes are a contiguous run that is wrapped in place.
func AnnotateWebURLsInLine(line string) string {
	return annotateWebURLsInLine(line, true, "")
}

// AnnotateWebURLsInLineWithIDs annotates bare URLs with deterministic occurrence
// ids. When prefix is non-empty each URL gets prefix+index, allowing repeated
// destinations and wrapped fragments to share one occurrence.
func AnnotateWebURLsInLineWithIDs(line string, prefix string) string {
	return annotateWebURLsInLine(line, true, prefix)
}

// AnnotateCompleteWebURLsInLine annotates a line that the caller rendered from
// a complete source fragment under URL-preserving wrapping (Rust #51449
// remap_source_wrapped_line). A URL that reaches the end of such a line is
// whole, so it is annotated instead of being skipped as a hard-wrapped
// fragment.
func AnnotateCompleteWebURLsInLine(line string) string {
	return annotateWebURLsInLine(line, false, "")
}

// AnnotateTruncatedWebURLsInLine links visible URL fragments in a clipped line
// to the complete destination found in the source line. Truncation ellipses
// remain outside the hyperlink.
type byteRange struct{ start, end int }

// existingOSC8Ranges returns the byte spans owned by existing OSC 8 links,
// from the opener through the matching closer. Post-render URL passes must skip
// the complete span: the opener itself carries a URL, and a linked label may
// also be a URL. Leaving either range exposed causes nested OSC 8 escapes.
func existingOSC8Ranges(line string) []byteRange {
	var ranges []byteRange
	for i := 0; i < len(line); {
		if line[i] == 0x1b && strings.HasPrefix(line[i:], "\x1b]8;") {
			if end, _, uri, ok := parseOSC8Sequence(line, i); ok && uri != "" {
				closeEnd := len(line)
				for scan := end; scan < len(line); {
					rel := strings.Index(line[scan:], "\x1b]8;")
					if rel < 0 {
						break
					}
					next := scan + rel
					nextEnd, _, nextURI, valid := parseOSC8Sequence(line, next)
					if !valid {
						break
					}
					if nextURI == "" {
						closeEnd = nextEnd
						break
					}
					scan = nextEnd
				}
				ranges = append(ranges, byteRange{start: i, end: closeEnd})
				i = closeEnd
				continue
			}
		}
		i++
	}
	return ranges
}

func overlapsAnyByteRange(start, end int, ranges []byteRange) bool {
	for _, r := range ranges {
		if start < r.end && end > r.start {
			return true
		}
	}
	return false
}

func AnnotateTruncatedWebURLsInLine(line string, source string) string {
	if !strings.Contains(line, "http") {
		return line
	}
	sourceLinks := WebLinksInText(source)
	if len(sourceLinks) == 0 {
		return line
	}
	locations := webURLPattern.FindAllStringIndex(line, -1)
	if len(locations) == 0 {
		return line
	}
	existing := existingOSC8Ranges(line)
	var sb strings.Builder
	cursor := 0
	for _, loc := range locations {
		if overlapsAnyByteRange(loc[0], loc[1], existing) {
			continue
		}
		raw := line[loc[0]:loc[1]]
		visible, trimStart := trimWebToken(raw)
		ellipsis := strings.Contains(raw, "…")
		visible = strings.TrimSuffix(visible, "…")
		if visible == "" {
			continue
		}
		destination := ""
		if ellipsis {
			for _, link := range sourceLinks {
				if visible != link.Destination && strings.HasPrefix(link.Destination, visible) {
					destination = link.Destination
					break
				}
			}
		}
		if destination == "" {
			var ok bool
			destination, ok = WebDestination(visible)
			if !ok {
				continue
			}
		}
		start := loc[0] + trimStart
		sb.WriteString(line[cursor:start])
		sb.WriteString(OSC8Hyperlink(destination, visible))
		cursor = start + len(visible)
	}
	sb.WriteString(line[cursor:])
	return sb.String()
}

func annotateWebURLsInLine(line string, skipFragmentsAtLineEnd bool, occurrencePrefix string) string {
	if !strings.Contains(line, "http") {
		return line
	}
	locations := webURLPattern.FindAllStringIndex(line, -1)
	if len(locations) == 0 {
		return line
	}
	existing := existingOSC8Ranges(line)
	var sb strings.Builder
	cursor := 0
	ordinal := 0
	for _, loc := range locations {
		if overlapsAnyByteRange(loc[0], loc[1], existing) {
			continue
		}
		raw := line[loc[0]:loc[1]]
		trimmed, trimStart := trimWebToken(raw)
		if _, ok := WebDestination(trimmed); !ok {
			continue
		}
		urlStart := loc[0] + trimStart
		// A URL fragment that runs to the end of the line may have been hard-wrapped
		// by the renderer; annotating a truncated fragment would point the
		// hyperlink at an incomplete target. Skip such fragments (Rust remap_wrapped_line).
		if skipFragmentsAtLineEnd && isLineEnd(line, loc[1]) {
			sb.WriteString(line[cursor:loc[1]])
			cursor = loc[1]
			continue
		}
		occurrenceID := ""
		if occurrencePrefix != "" {
			occurrenceID = occurrencePrefix + strconv.Itoa(ordinal)
			ordinal++
		}
		sb.WriteString(line[cursor:urlStart])
		sb.WriteString(OSC8HyperlinkWithID(trimmed, trimmed, occurrenceID))
		cursor = urlStart + len(trimmed)
	}
	sb.WriteString(line[cursor:])
	return sb.String()
}

// StyleWebURLsInLine applies linkSGR to every detected web URL while restoring
// the SGR state that was active before each URL. Surrounding prose, emphasis,
// and other attributes therefore keep their original styling (Rust
// `style_bare_web_urls`).
func StyleWebURLsInLine(line string, linkSGR string) string {
	return styleWebURLsInLine(line, linkSGR, false)
}

// StyleBareWebURLsWithIDs styles bare URLs and gives each complete URL a
// deterministic occurrence id so later hit-testing can distinguish repeats.
func StyleBareWebURLsWithIDs(line string, linkSGR string) string {
	return styleWebURLsInLine(line, linkSGR, true)
}

func styleWebURLsInLine(line string, linkSGR string, withOccurrences bool) string {
	if linkSGR == "" || !strings.Contains(line, "http") {
		return line
	}
	locations := webURLPattern.FindAllStringIndex(line, -1)
	if len(locations) == 0 {
		return line
	}
	existing := existingOSC8Ranges(line)
	var sb strings.Builder
	var active []string
	cursor := 0
	ordinal := 0
	for _, loc := range locations {
		if overlapsAnyByteRange(loc[0], loc[1], existing) {
			continue
		}
		raw := line[loc[0]:loc[1]]
		trimmed, trimStart := trimWebToken(raw)
		if _, ok := WebDestination(trimmed); !ok {
			continue
		}
		urlStart := loc[0] + trimStart
		writeTrackedSGR(&sb, line[cursor:urlStart], &active)
		if sgrHasUnderline(active) {
			// Explicit Markdown links (and table cells that already carry link
			// style) are underlined before this pass. Glamour's GFM autolink
			// also underlines punctuation that follows a bare URL, so move that
			// suffix outside the link style while keeping the URL styled.
			sb.WriteString(trimmed)
			urlEnd := urlStart + len(trimmed)
			suffixEnd := urlEnd
			for suffixEnd < len(line) {
				r, size := utf8.DecodeRuneInString(line[suffixEnd:])
				if !isWebTokenSuffixPunctuation(r) {
					break
				}
				suffixEnd += size
			}
			if suffixEnd > urlEnd {
				sb.WriteString("\x1b[24m")
				sb.WriteString(line[urlEnd:suffixEnd])
				for _, sequence := range active {
					sb.WriteString(sequence)
				}
			}
			cursor = suffixEnd
			continue
		}
		occurrenceID := ""
		if withOccurrences {
			occurrenceID = "bare" + strconv.Itoa(ordinal)
			ordinal++
		}
		if withOccurrences {
			sb.WriteString(rawStyledWebLink(trimmed, trimmed, linkSGR, occurrenceID))
		} else {
			sb.WriteString(linkSGR)
			sb.WriteString(trimmed)
			sb.WriteString("\x1b[0m")
		}
		for _, sequence := range active {
			sb.WriteString(sequence)
		}
		cursor = urlStart + len(trimmed)
	}
	sb.WriteString(line[cursor:])
	return sb.String()
}

// isWebTokenSuffixPunctuation reports whether a rune is sentence punctuation
// that belongs to the prose around a URL rather than the URL itself.
func isWebTokenSuffixPunctuation(r rune) bool {
	return strings.ContainsRune(")]}>,.;!?'\"*", r)
}

// sgrHasUnderline reports whether the accumulated SGR state enables underline.
func sgrHasUnderline(active []string) bool {
	underlined := false
	for _, sequence := range active {
		for _, parameter := range strings.Split(sequence[2:len(sequence)-1], ";") {
			switch {
			case parameter == "4", strings.HasPrefix(parameter, "4:"):
				underlined = true
			case parameter == "24":
				underlined = false
			}
		}
	}
	return underlined
}

// writeTrackedSGR copies a segment and records the SGR sequences that remain
// active, so they can be restored after a styled URL.
func writeTrackedSGR(sb *strings.Builder, segment string, active *[]string) {
	for index := 0; index < len(segment); {
		if segment[index] != 0x1b || index+1 >= len(segment) || segment[index+1] != '[' {
			sb.WriteByte(segment[index])
			index++
			continue
		}
		end := index + 2
		for end < len(segment) && !(segment[end] >= 0x40 && segment[end] <= 0x7e) {
			end++
		}
		if end >= len(segment) {
			sb.WriteString(segment[index:])
			return
		}
		end++
		sequence := segment[index:end]
		sb.WriteString(sequence)
		if sequence[len(sequence)-1] == 'm' {
			if sgrResetsAll(sequence) {
				*active = (*active)[:0]
			} else {
				*active = append(*active, sequence)
			}
		}
		index = end
	}
}

// sgrResetsAll reports whether an SGR sequence clears every attribute.
func sgrResetsAll(sequence string) bool {
	parameters := sequence[2 : len(sequence)-1]
	if parameters == "" {
		return true
	}
	for _, parameter := range strings.Split(parameters, ";") {
		if strings.Trim(parameter, "0") != "" {
			return false
		}
	}
	return true
}

var webURLPattern = regexp.MustCompile(`https?://[^\s\x1b]+`)

func WebDestination(destination string) (string, bool) {
	safe := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, destination)
	parsed, err := url.Parse(safe)
	if err != nil || parsed.Host == "" {
		return "", false
	}
	switch parsed.Scheme {
	case "http", "https":
		return safe, true
	default:
		return "", false
	}
}

func OSC8Hyperlink(destination string, text string) string {
	safe, ok := WebDestination(destination)
	if !ok {
		return text
	}
	return "\x1b]8;;" + safe + "\x07" + text + "\x1b]8;;\x07"
}

// OSC8HyperlinkWithID wraps text in an OSC 8 hyperlink carrying an occurrence
// id. The id keeps repeated destinations and wrapped fragments distinguishable
// for hover and select-mode highlighting.
func rawStyledWebLink(destination, text, linkSGR, occurrenceID string) string {
	opener := "\x1b]8;id=" + occurrenceID + ";" + destination + "\x07"
	return linkSGR + opener + text + "\x1b]8;;\x07" + "\x1b[0m"
}

func OSC8HyperlinkWithID(destination, text, occurrenceID string) string {
	safe, ok := WebDestination(destination)
	if !ok {
		return text
	}
	if occurrenceID == "" {
		return "\x1b]8;;" + safe + "\x07" + text + "\x1b]8;;\x07"
	}
	return "\x1b]8;id=" + occurrenceID + ";" + safe + "\x07" + text + "\x1b]8;;\x07"
}

// OSC8HyperlinkKind classifies one complete OSC 8 hyperlink escape sequence.
type OSC8HyperlinkKind int

const (
	// OSC8None is not a complete OSC 8 hyperlink sequence.
	OSC8None OSC8HyperlinkKind = iota
	// OSC8Open opens a hyperlink with a non-empty URI.
	OSC8Open
	// OSC8Close closes the active hyperlink.
	OSC8Close
)

// ParseOSC8HyperlinkAt parses one OSC 8 hyperlink escape at start and returns
// its end offset, parameters, destination URI, and whether it was valid.
func ParseOSC8HyperlinkAt(text string, start int) (end int, params string, uri string, ok bool) {
	return parseOSC8Sequence(text, start)
}

// ParseOSC8HyperlinkSequence classifies one complete OSC 8 hyperlink escape.
func ParseOSC8HyperlinkSequence(sequence string) OSC8HyperlinkKind {
	_, _, uri, ok := parseOSC8Sequence(sequence, 0)
	if !ok {
		return OSC8None
	}
	if uri == "" {
		return OSC8Close
	}
	return OSC8Open
}

// parseOSC8Sequence parses an OSC 8 hyperlink sequence starting at start.
// It accepts both 8;;uri and 8;params;uri forms and both BEL and ST
// terminators. end is the byte offset just past the terminator.
func parseOSC8Sequence(text string, start int) (end int, params string, uri string, ok bool) {
	if start < 0 || start+4 > len(text) || !strings.HasPrefix(text[start:], "\x1b]8;") {
		return 0, "", "", false
	}
	// OSC 8 grammar is ESC ] 8 ; params ; URI ST. The prefix already includes
	// the command number and the first semicolon, so the payload is params;URI.
	payloadStart := start + len("\x1b]8;")
	endRel, termLen := oscTerminator(text[payloadStart:])
	if endRel < 0 {
		return 0, "", "", false
	}
	payload := text[payloadStart : payloadStart+endRel]
	semi := strings.IndexByte(payload, ';')
	if semi < 0 {
		return 0, "", "", false
	}
	end = payloadStart + endRel + termLen
	return end, payload[:semi], payload[semi+1:], true
}

// osc8Parameters returns the first OSC 8 parameter and occurrence id. Standard
// params are colon-separated key=value pairs, for example id=occ-1.
// OSC8Parameters parses the first OSC 8 parameter and occurrence id.
func OSC8Parameters(params string) (first string, occurrenceID string) {
	return osc8Parameters(params)
}

// OSC8Opener writes one OSC 8 opener preserving its parameters.
func OSC8Opener(params, uri string) string {
	return osc8Opener(params, uri)
}

func osc8Parameters(params string) (first string, occurrenceID string) {
	if params == "" {
		return "", ""
	}
	parts := strings.Split(params, ":")
	if len(parts) > 0 {
		first = parts[0]
	}
	for _, part := range parts {
		if value, found := strings.CutPrefix(part, "id="); found {
			return first, value
		}
	}
	return first, ""
}

// osc8Opener preserves the original OSC 8 parameters when a transformed link
// is written back out. The returned string is empty for a close sequence.
func osc8Opener(params, uri string) string {
	if uri == "" {
		return ""
	}
	return "\x1b]8;" + params + ";" + uri + "\x07"
}

func StripOSC8(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], "\x1b]8;") {
			if end, _, _, ok := parseOSC8Sequence(text, i); ok {
				i = end
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		out.WriteRune(r)
		i += size
	}
	return out.String()
}

// OSC8LinksInLine returns the display-column ranges of OSC 8 hyperlinks in one
// rendered line. Plain web URLs are included as a fallback when the line has no
// OSC 8 links, so callers can hit-test both Markdown labels and bare URLs.
// TerminalLinksInLine returns the OSC 8 hyperlinks painted on one rendered
// line. Wrapped links can open on one row and remain open into the next row;
// the returned occurrence ids let callers group those fragments.
//
// Fallback web URL detection is used only when the row carries no OSC 8
// marker. Bare URLs that are already styled with link attributes are still
// returned by that fallback.
func TerminalLinksInLine(line string) (links []TerminalHyperlink) {
	column := 0
	destination := ""
	occurrenceID := ""
	start := 0
	for index := 0; index < len(line); {
		if strings.HasPrefix(line[index:], "\x1b]8;") {
			next, params, uri, ok := parseOSC8Sequence(line, index)
			if !ok {
				break
			}
			if uri == "" {
				if destination != "" {
					links = append(links, TerminalHyperlink{Start: start, End: column, Destination: destination, OccurrenceID: occurrenceID})
				}
				destination = ""
				occurrenceID = ""
			} else {
				destination = uri
				_, occurrenceID = osc8Parameters(params)
				start = column
			}
			index = next
			continue
		}
		if line[index] == 0x1b {
			next := skipANSISequence(line, index)
			if next <= index {
				next = index + 1
			}
			index = next
			continue
		}
		r, size := utf8.DecodeRuneInString(line[index:])
		column += DisplayWidth(string(r))
		index += size
	}
	if destination != "" {
		links = append(links, TerminalHyperlink{Start: start, End: column, Destination: destination, OccurrenceID: occurrenceID})
	}
	if len(links) == 0 {
		links = WebLinksInText(utils.StripANSI(line))
	}
	return links
}

func OSC8LinksInLine(line string) []TerminalHyperlink {
	return TerminalLinksInLine(line)
}

func oscTerminator(text string) (int, int) {
	for index := 0; index < len(text); index++ {
		if text[index] == 0x07 {
			return index, 1
		}
		if text[index] == 0x1b && index+1 < len(text) && text[index+1] == '\\' {
			return index, 2
		}
	}
	return -1, 0
}

func skipANSISequence(text string, start int) int {
	if start+1 >= len(text) {
		return start + 1
	}
	switch text[start+1] {
	case '[':
		index := start + 2
		for index < len(text) && !(text[index] >= 0x40 && text[index] <= 0x7e) {
			index++
		}
		if index < len(text) {
			index++
		}
		return index
	case ']':
		rest := text[start+2:]
		if end, terminator := oscTerminator(rest); end >= 0 {
			return start + 2 + end + terminator
		}
		return len(text)
	default:
		return start + 2
	}
}

func WebLinksInText(text string) []TerminalHyperlink {
	links := []TerminalHyperlink{}
	searchFrom := 0
	for _, raw := range strings.Fields(text) {
		index := strings.Index(text[searchFrom:], raw)
		if index < 0 {
			continue
		}
		rawStart := searchFrom + index
		searchFrom = rawStart + len(raw)
		candidate, offset := trimWebToken(raw)
		if destination, ok := WebDestination(candidate); ok {
			start := DisplayWidth(text[:rawStart+offset])
			links = append(links, TerminalHyperlink{
				Start:       start,
				End:         start + DisplayWidth(candidate),
				Destination: destination,
			})
		}
	}
	return links
}

// TrimWebURLToken returns the web URL at the start of a whitespace-delimited
// token, excluding surrounding and trailing punctuation, plus the byte offset
// where the URL begins.
func TrimWebURLToken(raw string) (string, int) {
	return trimWebToken(raw)
}

func trimWebToken(raw string) (string, int) {
	start := 0
	for start < len(raw) && strings.ContainsRune("()[]{}<>,.;!'\"", rune(raw[start])) {
		start++
	}
	end := len(raw)
	if end <= start {
		return "", start
	}
	// Mirror Rust's `trailing_url_end` (#51391): count delimiter balances once,
	// then trim trailing sentence punctuation, a trailing `?` used as question
	// punctuation after an unmatched closing delimiter, and unmatched closers.
	var balances [4]int
	for _, ch := range raw[start:end] {
		switch ch {
		case '(':
			balances[0]++
		case ')':
			balances[0]--
		case '[':
			balances[1]++
		case ']':
			balances[1]--
		case '{':
			balances[2]++
		case '}':
			balances[2]--
		case '<':
			balances[3]++
		case '>':
			balances[3]--
		}
	}
	for end > start {
		ch, size := utf8.DecodeLastRuneInString(raw[start:end])
		balanceIndex := -1
		switch ch {
		case ')':
			balanceIndex = 0
		case ']':
			balanceIndex = 1
		case '}':
			balanceIndex = 2
		case '>':
			balanceIndex = 3
		}
		trim := false
		switch {
		case balanceIndex >= 0:
			trim = balances[balanceIndex] < 0
			balances[balanceIndex]++
		case ch == ',' || ch == '.' || ch == ';' || ch == '!' || ch == '\'' || ch == '"':
			trim = true
		case ch == '?':
			// A `?` is question punctuation only when it follows an unmatched
			// closing delimiter; a `?` inside balanced brackets stays in the URL.
			if end-size > start {
				prev, _ := utf8.DecodeLastRuneInString(raw[start : end-size])
				switch prev {
				case ')':
					trim = balances[0] < 0
				case ']':
					trim = balances[1] < 0
				case '}':
					trim = balances[2] < 0
				case '>':
					trim = balances[3] < 0
				}
			}
		}
		if !trim {
			break
		}
		end -= size
	}
	return raw[start:end], start
}
func isLineEnd(line string, pos int) bool {
	if pos >= len(line) {
		return true
	}
	return strings.TrimSpace(utils.StripANSI(line[pos:])) == ""
}
