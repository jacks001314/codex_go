package markdown

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	codextui "codex_go/tui"
	"codex_go/utils"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"github.com/yuin/goldmark/ast"
	gmtext "github.com/yuin/goldmark/text"
)

const defaultWidth = 80

// Code-block markers travel through glamour as code-block block prefixes and
// suffixes. glamour v2 hard-wraps every block to the render width, so the
// markers must be narrow enough to survive a single-column wrap; private-use
// runes keep them intact at any transcript width.
const (
	codeBlockStartMarker = "\uE020"
	codeBlockEndMarker   = "\uE021"
	localLinkBreakMarker = "\uE022"
)

type sourceCodeBlock struct {
	Code     string
	Language string
	// Mermaid marks a `mermaid` fence whose diagram the TUI renders natively
	// (Rust `markdown_render::end_codeblock`), and Closed records that the fence
	// has a real closing marker: an incomplete fence keeps plain highlighting.
	Mermaid bool
	Closed  bool
}

func Render(text string, width int) (string, error) {
	return RenderWithTheme(text, width, "")
}

func RenderWithTheme(text string, width int, themeID string) (string, error) {
	return RenderWithThemeCwd(text, width, themeID, "")
}

// RenderWithThemeCwd renders markdown for the TUI transcript, resolving local
// file links against cwd so they display the real target path instead of the
// label (Rust parity: markdown_render local file-link display). Passing an
// empty cwd renders absolute paths unchanged.
func RenderWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	return renderWithStyleSpacing(text, width, themeID, cwd, markdownStyleTranscript, false)
}

// RenderReaderWithThemeCwd renders a sidebar document preview. Reader links
// never repeat the destination after a visible label, even when the terminal
// does not advertise label-only web links.
func RenderReaderWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	return renderWithStyleSpacingMode(text, width, themeID, cwd, markdownStyleTranscript, true, true)
}

// RenderUniformListsWithThemeCwd renders completed transcript markdown with
// Rust #46899's list policy: if any sibling item wraps or spans multiple rows,
// every sibling in that list is separated by one blank line. Streaming callers
// use RenderWithThemeCwd so the live tail stays compact until completion.
func RenderUniformListsWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	return renderWithStyleSpacing(text, width, themeID, cwd, markdownStyleTranscript, true)
}

// RenderReaderUniformListsWithThemeCwd is RenderReaderWithThemeCwd with the
// completed-transcript list spacing policy.
func RenderReaderUniformListsWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	return renderWithStyleSpacingMode(text, width, themeID, cwd, markdownStyleTranscript, true, true)
}

// RenderCloudReaderUniformListsWithThemeCwd renders a Cloud document preview
// with the Cloud document-link policy (sandbox: links are readable there).
func RenderCloudReaderUniformListsWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	var rendered string
	var err error
	WithDocumentLinks(DocumentLinksCloud, func() {
		rendered, err = RenderReaderUniformListsWithThemeCwd(text, width, themeID, cwd)
	})
	return rendered, err
}

// RenderReasoningWithThemeCwd renders a completed reasoning block the way Rust's
// ReasoningSummaryCell does: the summary's markdown with the block's text dimmed
// and italicized (Rust patches the summary style over every rendered span).
// glamour renders the italic through the style variant but never emits faint, so
// the dim is re-asserted around the rendered spans.
func RenderReasoningWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	rendered, err := renderWithStyleSpacing(text, width, themeID, cwd, markdownStyleReasoning, true)
	if err != nil || strings.TrimSpace(rendered) == "" {
		return rendered, err
	}
	return dimRenderedLines(rendered), nil
}

// RenderProposedPlanWithThemeCwd renders a proposed plan's markdown inside the
// shaded plan surface. Rust #54315 applies the plan fill after Markdown layout
// and then adapts every foreground to that fill, for both streamed and
// completed plans; Go renders ANSI directly, so the same pass paints each line's
// background and re-resolves its foreground colours against it.
func RenderProposedPlanWithThemeCwd(text string, width int, themeID string, cwd string) (string, error) {
	rendered, err := RenderUniformListsWithThemeCwd(text, width, themeID, cwd)
	if err != nil || strings.TrimSpace(rendered) == "" {
		return rendered, err
	}
	level := codextui.DetectStdoutColorLevel()
	surface, background, ok := codextui.ProposedPlanSurface(level)
	if !ok {
		return rendered, nil
	}
	return applyPlanSurface(rendered, surface, background, level), nil
}

// ProposedPlanBlankLine returns a single space painted with the plan fill.
// Rust's ProposedPlanCell styles the plan block's leading and trailing padding
// lines with the same surface, so the shaded block has no visual gaps.
func ProposedPlanBlankLine() string {
	level := codextui.DetectStdoutColorLevel()
	surface, _, ok := codextui.ProposedPlanSurface(level)
	if !ok {
		return " "
	}
	return "\x1b[" + strings.Join(planBackgroundParams(surface, level), ";") + "m \x1b[0m"
}

// planSGRPattern matches SGR sequences; OSC 8 hyperlinks (ESC ] ...) never match.
var planSGRPattern = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// applyPlanSurface paints the plan fill on every rendered line and adapts each
// explicit foreground to the fill (Rust #54315 `style_proposed_plan_line`).
func applyPlanSurface(rendered string, surface codextui.TerminalColor, background codextui.RGB, level codextui.StdoutColorLevel) string {
	backgroundSGR := "\x1b[" + strings.Join(planBackgroundParams(surface, level), ";") + "m"
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		if strings.TrimSpace(line) == "" {
			// Rust still paints the plan fill on blank layout lines.
			lines[index] = backgroundSGR + "\x1b[0m"
			continue
		}
		lines[index] = backgroundSGR + planSurfaceLine(line, background, level) + "\x1b[0m"
	}
	return strings.Join(lines, "\n")
}

// planSurfaceLine rewrites one rendered line's SGR sequences for the plan
// surface: foreground colours are contrast-corrected against the fill, the
// default background is replaced by the fill, and every reset re-asserts the
// fill so nested spans cannot punch holes in the shaded block.
func planSurfaceLine(line string, background codextui.RGB, level codextui.StdoutColorLevel) string {
	return planSGRPattern.ReplaceAllStringFunc(line, func(sequence string) string {
		params := planSGRPattern.FindStringSubmatch(sequence)[1]
		if params == "" {
			return sequence
		}
		parts := strings.Split(params, ";")
		out := make([]string, 0, len(parts)+3)
		for index := 0; index < len(parts); index++ {
			switch parts[index] {
			case "38":
				if index+4 < len(parts) && parts[index+1] == "2" {
					red, rerr := strconv.Atoi(parts[index+2])
					green, gerr := strconv.Atoi(parts[index+3])
					blue, berr := strconv.Atoi(parts[index+4])
					if rerr == nil && gerr == nil && berr == nil {
						rgb := codextui.RGB{R: uint8(red), G: uint8(green), B: uint8(blue)}
						adapted := codextui.ReadableColorOn(codextui.TerminalColor{RGB: &rgb}, &background, level)
						out = append(out, planForegroundParams(adapted, level)...)
						index += 4
						continue
					}
				}
				if index+2 < len(parts) && parts[index+1] == "5" {
					value, ierr := strconv.Atoi(parts[index+2])
					if ierr == nil {
						indexValue := uint8(value)
						adapted := codextui.ReadableColorOn(codextui.TerminalColor{Index: &indexValue}, &background, level)
						out = append(out, planForegroundParams(adapted, level)...)
						index += 2
						continue
					}
				}
				out = append(out, parts[index])
			case "0":
				out = append(out, "0")
				out = append(out, planBackgroundParams(codextui.TerminalColor{RGB: &background}, level)...)
			case "49":
				out = append(out, planBackgroundParams(codextui.TerminalColor{RGB: &background}, level)...)
			default:
				out = append(out, parts[index])
			}
		}
		return "\x1b[" + strings.Join(out, ";") + "m"
	})
}

// planForegroundParams renders only the foreground component of a colour as SGR
// parameters, so it can be spliced into an existing sequence without nesting
// ESC sequences or resetting the surface.
func planForegroundParams(color codextui.TerminalColor, level codextui.StdoutColorLevel) []string {
	return planColorParams(color, true, level)
}

func planBackgroundParams(color codextui.TerminalColor, level codextui.StdoutColorLevel) []string {
	return planColorParams(color, false, level)
}

func planColorParams(color codextui.TerminalColor, foreground bool, level codextui.StdoutColorLevel) []string {
	parameter := "48"
	if foreground {
		parameter = "38"
	}
	resolved := color
	if color.RGB != nil && level != codextui.ColorTrue {
		resolved = codextui.BestColorForLevel(*color.RGB, level)
	}
	switch {
	case resolved.RGB != nil:
		return []string{parameter, "2", strconv.Itoa(int(resolved.RGB.R)), strconv.Itoa(int(resolved.RGB.G)), strconv.Itoa(int(resolved.RGB.B))}
	case resolved.Index != nil:
		return []string{parameter, "5", strconv.Itoa(int(*resolved.Index))}
	case foreground:
		return []string{"39"}
	default:
		return []string{"49"}
	}
}

// dimRenderedLines applies faint to every rendered line, re-asserting it after
// each span's reset so the whole block reads dimmed (Rust's style patch covers
// every span of the cell).
func dimRenderedLines(rendered string) string {
	const faintOn = "\x1b[2m"
	const reset = "\x1b[0m"
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines[index] = faintOn + strings.ReplaceAll(line, reset, reset+faintOn) + reset
	}
	return strings.Join(lines, "\n")
}

// markdownStyleKind identifies which style a render uses. The renderer itself
// depends on the style, width, theme, and colour level, so those form its cache
// key; building glamour's parser/renderer per call costs tens of kilobytes on
// every streamed frame (Rust keeps one Markdown renderer).
type markdownStyleKind int

const (
	markdownStyleTranscript markdownStyleKind = iota + 1
	markdownStyleReasoning
)

type markdownRendererKey struct {
	kind       markdownStyleKind
	width      int
	themeID    string
	colorLevel codextui.StdoutColorLevel
}

const maxCachedMarkdownRenderers = 8

var (
	// markdownRenderMu guards the renderer cache and serializes Render calls:
	// glamour's ANSIRenderer keeps a shared block stack, so one renderer cannot
	// be used concurrently.
	markdownRenderMu    sync.Mutex
	markdownRenderCache = map[markdownRendererKey]*glamour.TermRenderer{}
)

func markdownStyleFor(kind markdownStyleKind) ansi.StyleConfig {
	if kind == markdownStyleReasoning {
		return codexReasoningMarkdownStyle()
	}
	return codexMarkdownStyle()
}

// renderMarkdown reuses the glamour renderer for repeated renders with the same
// style inputs. Rust keeps its Markdown renderer alive across frames; building
// one per delta allocates a goldmark parser, renderer, and margin writers.
func renderMarkdown(kind markdownStyleKind, style ansi.StyleConfig, width int, themeID string, colorLevel codextui.StdoutColorLevel, text string) (string, error) {
	key := markdownRendererKey{kind: kind, width: width, themeID: themeID, colorLevel: colorLevel}
	markdownRenderMu.Lock()
	defer markdownRenderMu.Unlock()
	renderer := markdownRenderCache[key]
	if renderer == nil {
		created, err := glamour.NewTermRenderer(
			glamour.WithStyles(style),
			glamour.WithWordWrap(width),
			glamour.WithChromaFormatter(codextui.ChromaFormatterForLevel(colorLevel)),
		)
		if err != nil {
			return "", err
		}
		if len(markdownRenderCache) >= maxCachedMarkdownRenderers {
			clear(markdownRenderCache)
		}
		markdownRenderCache[key] = created
		renderer = created
	}
	return renderer.Render(text)
}

func renderWithStyleSpacing(text string, width int, themeID string, cwd string, kind markdownStyleKind, uniformLists bool) (string, error) {
	return renderWithStyleSpacingMode(text, width, themeID, cwd, kind, uniformLists, false)
}

func renderWithStyleSpacingMode(text string, width int, themeID string, cwd string, kind markdownStyleKind, uniformLists bool, hideAllDestinations bool) (string, error) {
	text = codextui.FollowupLabels(text)
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	if width <= 0 {
		width = defaultWidth
	}
	// A ```markdown fence that wraps a table is only unwrapped when rich table
	// rendering is enabled (Rust `code_fence.rs`/`markdown.rs` gate on
	// `preferences::current().tables`); otherwise the fence stays a code block
	// and the source is preserved.
	if CurrentRendering().Tables {
		text = UnwrapMarkdownFences(text)
	}
	colorLevel := codextui.DetectStdoutColorLevel()
	style := applyThemeMarkupColors(markdownStyleFor(kind), themeID, colorLevel)
	linkSGR := linkStyleSGR(style.Link, colorLevel)
	text, citationLinks := rewriteFileCitations(text, cwd)
	text = wrapCitationLinks(text, citationLinks, cwd, linkSGR)
	text, localLinks, webLinks, threadLinks := rewriteLinksWithInfo(text, cwd, linkSGR, true, hideAllDestinations)
	localLinks = append(citationLinks, localLinks...)
	urlPlaceholders, text := protectLongBareURLs(text, width, linkSGR)
	mathPlaceholders, text := protectMathSpans(text, width)
	// Mask math before revealing heading markers: a rejected or pending display
	// restores its source verbatim, and a heading marker injected inside that
	// span would leak an extra "# " the source never contained.
	text = revealHeadingMarkers(text)
	codeBlocks := collectSourceCodeBlocks(text)
	tables, renderText := detectSourceTables(text)
	renderLists := CurrentRendering().Lists
	if renderLists {
		renderText = rewriteTaskListMarkers(renderText)
	} else {
		renderText = escapeTaskListMarkers(renderText)
	}
	if uniformLists {
		renderText = insertListParagraphBreaks(renderText)
	}
	out, err := renderMarkdown(kind, style, width, themeID, colorLevel, renderText)
	if err != nil {
		return "", err
	}
	// Drop only Glamour-generated OSC 8 escapes. The TUI injects occurrence ids
	// before layout, and those escapes must survive so wrapped rows keep one
	// identity; stripOSC8Hyperlinks below keeps id=cx... escapes intact.
	out = stripGlamourOSC8Hyperlinks(out)
	out = adaptRenderedColorLevel(out, colorLevel)
	// glamour v2 emits the short reset "[m"; the TUI keeps the canonical
	// "[0m" so downstream span handling sees one reset spelling.
	out = strings.ReplaceAll(out, "\x1b[m", "\x1b[0m")
	// Rust wraps prose with break_words enabled but never wraps code blocks
	// ("we don't wrap code in code blocks, in order to preserve whitespace for
	// copy/paste"). Code blocks, tables, and math are still masked by markers
	// and placeholders at this point, so wrapping only touches prose rows.
	// Without it an over-long token reached the viewport and was clipped
	// instead of wrapped.
	out = wrapRenderedOverflowRows(out, width)
	out = replaceListParagraphBreakMarkers(out)
	if renderLists {
		out = stripRenderedTaskBullets(out)
	} else {
		out = hyphenUnorderedListMarkers(out)
	}
	out = colorOrderedListMarkers(out, orderedListMarkerSGRForTheme(themeID))
	if renderLists {
		out = colorUnorderedListMarkers(out, unorderedListMarkerSGRForTheme(themeID))
		out = colorTaskListMarkers(out, unorderedListMarkerSGRForTheme(themeID))
	}
	out = styleBareWebURLs(out, linkSGR)
	out = collapseBlockBlankLines(out)
	out = restoreSourceCodeBlocks(out, codeBlocks, themeID, width)
	out = restoreRenderedTables(out, tables, width, linkSGR)
	out = restoreMathPlaceholders(out, mathPlaceholders)
	out = annotateRenderedLineURLs(out)
	out = restoreWebLinkPlaceholders(out, webLinks, cwd)
	out = annotateThreadLinkLabels(out, threadLinks)
	out = annotateLocalFileLinks(out, localLinks, cwd)
	out = restoreLocalLinkLabelBreaks(out)
	out = restoreURLPlaceholders(out, urlPlaceholders, linkSGR)
	if uniformLists {
		out = strings.ReplaceAll(applyUniformListSpacing(out), codexListParagraphBreakSentinel, "")
	}
	return strings.TrimRight(out, "\n"), nil
}

// linkStyleSGR renders the Markdown link style (color and underline) as an SGR
// prefix, so bare URLs can borrow the same affordance as explicit links.
func linkStyleSGR(link ansi.StylePrimitive, level codextui.StdoutColorLevel) string {
	params := []string{}
	if link.Color != nil {
		if color := codextui.TermenvProfileForLevel(level).Color(*link.Color); color != nil {
			params = append(params, strings.Split(color.Sequence(false), ";")...)
		}
	}
	if link.Underline != nil && *link.Underline {
		params = append(params, "4")
	}
	if len(params) == 0 {
		return ""
	}
	// One combined sequence matches the SGR lipgloss v2 emits for a link span,
	// so the styled URL and the annotation use the same spelling.
	return "\x1b[" + strings.Join(params, ";") + "m"
}

// styleBareWebURLs gives detected URLs the link style while leaving code
// blocks untouched; restored tables apply the same style separately.
func styleBareWebURLs(rendered string, linkSGR string) string {
	if linkSGR == "" || !strings.Contains(rendered, "http") {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	inCode := false
	for index, line := range lines {
		plain := utils.StripANSI(line)
		if strings.Contains(plain, codeBlockStartMarker) {
			inCode = true
			continue
		}
		if strings.Contains(plain, codeBlockEndMarker) {
			inCode = false
			continue
		}
		if inCode {
			continue
		}
		lines[index] = codextui.StyleWebURLsInLine(line, linkSGR)
	}
	return strings.Join(lines, "\n")
}

var taskListSourceRE = regexp.MustCompile(`(?m)^([ \t]*(?:>[ \t]*)*)([ \t]*(?:[-*+]|\d+[.)])[ \t]+)\[([xX ])\]([ \t]+)`)

// rewriteTaskListMarkers lets glamour retain the list's indentation and ordered
// numbering while the checkbox becomes the Rust TUI's Unicode marker.
func rewriteTaskListMarkers(text string) string {
	return taskListSourceRE.ReplaceAllStringFunc(text, func(match string) string {
		parts := taskListSourceRE.FindStringSubmatch(match)
		if len(parts) != 5 {
			return match
		}
		checkbox := "☐"
		if strings.EqualFold(parts[3], "x") {
			checkbox = "☑"
		}
		return parts[1] + parts[2] + checkbox + parts[4]
	})
}

// escapeTaskListMarkers keeps task-list brackets literal when Unicode list
// markers are disabled, so glamour preserves the original bullet/numbering.
func escapeTaskListMarkers(text string) string {
	return taskListSourceRE.ReplaceAllStringFunc(text, func(match string) string {
		parts := taskListSourceRE.FindStringSubmatch(match)
		if len(parts) != 5 {
			return match
		}
		return parts[1] + parts[2] + `\[` + parts[3] + `\]` + parts[4]
	})
}

var renderedTaskBulletRE = regexp.MustCompile(`(?m)^((?:` + blockQuoteIndentToken + `)*[ \t]*)` + unorderedListMarkerToken + `([☑☐]) `)
var renderedTaskMarkerRE = regexp.MustCompile(`^((?:` + blockQuoteIndentToken + `)*[ \t]*)([☑☐]) `)
var renderedOrderedMarkerRE = regexp.MustCompile(`^(?:` + blockQuoteIndentToken + `)*[ \t]*\d+\. `)
var hyphenUnorderedListMarkerRE = regexp.MustCompile(`^((?:` + blockQuoteIndentToken + `)*)([ \t]*)` + unorderedListMarkerToken)

// hyphenUnorderedListMarkers restores Rust's textual list marker when
// `tui.rendering.lists` is disabled.
func hyphenUnorderedListMarkers(rendered string) string {
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		plain := utils.StripANSI(line)
		match := hyphenUnorderedListMarkerRE.FindStringSubmatchIndex(plain)
		if match == nil {
			continue
		}
		// The marker is matched in the plain text because glamour v2 renders
		// the blockquote indent and the bullet in separate styled spans.
		markerEnd, ok := rawIndexForVisible(line, match[5]+len(unorderedListMarkerToken))
		if !ok {
			continue
		}
		lines[index] = plain[:match[5]] + "- " + line[markerEnd:]
	}
	return strings.Join(lines, "\n")
}

// stripRenderedTaskBullets removes the bullet glamour inserts before the
// Unicode checkbox. Ordered task items keep their numbering.
func stripRenderedTaskBullets(rendered string) string {
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		plain := utils.StripANSI(line)
		match := renderedTaskBulletRE.FindStringSubmatchIndex(plain)
		if match == nil {
			continue
		}
		headEnd, ok := rawIndexForVisible(line, match[3])
		if !ok {
			continue
		}
		bulletEnd, ok := rawIndexForVisible(line, match[4])
		if !ok {
			continue
		}
		// glamour v2 styles the bullet and the checkbox in separate spans, so
		// the marker has to be located in the plain text and cut out of the
		// styled line at the matching raw offsets: drop the bullet between the
		// indentation and the checkbox and keep the checkbox span intact.
		lines[index] = line[:headEnd] + line[bulletEnd:]
	}
	return strings.Join(lines, "\n")
}

func colorTaskListMarkers(rendered string, markerSGR string) string {
	if markerSGR == "" {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		plain := utils.StripANSI(line)
		if renderedOrderedMarkerRE.MatchString(plain) {
			continue
		}
		match := renderedTaskMarkerRE.FindStringSubmatchIndex(plain)
		if match == nil {
			continue
		}
		repainted, ok := repaintPlainMarker(line, plain, match, markerSGR)
		if ok {
			lines[index] = repainted
		}
	}
	return strings.Join(lines, "\n")
}

// ansiControlRE matches the SGR (CSI) and OSC sequences the renderer emits, so
// helpers can map offsets in a line's plain text back onto its styled form.
var ansiControlRE = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")

// rawIndexForVisible returns the raw byte offset in styled where visible has
// consumed plainBytes bytes of the line's ANSI-stripped text.
func rawIndexForVisible(styled string, plainBytes int) (int, bool) {
	consumed := 0
	for i := 0; i < len(styled); {
		if consumed == plainBytes {
			return i, true
		}
		if styled[i] == 0x1b {
			if loc := ansiControlRE.FindStringIndex(styled[i:]); loc != nil && loc[0] == 0 {
				i += loc[1]
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(styled[i:])
		if size <= 0 {
			return 0, false
		}
		consumed += size
		i += size
	}
	if consumed == plainBytes {
		return len(styled), true
	}
	return 0, false
}

// repaintPlainMarker repaints the marker captured by the second submatch group
// of match, keeping the leading indentation untouched. glamour v2 renders each
// styled token in its own span, so matching the raw line cannot work.
func repaintPlainMarker(line, plain string, match []int, markerSGR string) (string, bool) {
	headEnd, ok := rawIndexForVisible(line, match[3])
	if !ok {
		return "", false
	}
	markerEnd, ok := rawIndexForVisible(line, match[5])
	if !ok {
		return "", false
	}
	return line[:headEnd] + markerSGR + plain[match[4]:match[5]] + orderedListMarkerResetSGR + line[markerEnd:], true
}

// blockQuoteIndentToken is the indent the TUI paints in front of every
// blockquote line (Rust markdown_render's blockquote indent token; the Go TUI
// uses a box-drawing bar where Rust uses "> ").
const blockQuoteIndentToken = "\u2502 "

// orderedListMarkerRE matches the start of a rendered ordered list item: the
// optional blockquote indent tokens, then any further indentation and the
// ordinal marker itself ("1. ", "    2. ").
var orderedListMarkerRE = regexp.MustCompile(`^((?:` + blockQuoteIndentToken + `)*)([ \t]*\d+\. )`)

// unorderedListMarkerRE matches the start of a rendered unordered list item:
// the optional blockquote indent tokens, then any further indentation and the
// bullet marker itself.
// unorderedListMarkerToken is the bullet glamour paints in front of unordered
// list items (the ASCIIStyleConfig item prefix).
const unorderedListMarkerToken = "\u2022 "

var unorderedListMarkerRE = regexp.MustCompile(`^((?:` + blockQuoteIndentToken + `)*)([ \t]*` + unorderedListMarkerToken + `)`)

// orderedListMarkerSGRForTheme mirrors Rust #54217's ordered_list_marker
// (`Style::new().light_blue().patch(foreground(markup.list.numbered.markdown))`):
// the theme's list foreground wins when it styles the scope, and the LightBlue
// palette colour remains the fallback.
func orderedListMarkerSGRForTheme(themeID string) string {
	if sgr := codextui.ThemeScopeForegroundSGR(themeID, "markup.list.numbered.markdown"); sgr != "" {
		return sgr
	}
	return orderedListMarkerSGR
}

// unorderedListMarkerSGRForTheme mirrors Rust #54217's unordered_list_marker:
// the marker borrows the theme's list foreground and keeps the renderer default
// (no repaint) when the theme styles neither scope.
func unorderedListMarkerSGRForTheme(themeID string) string {
	return codextui.ThemeScopeForegroundSGR(
		themeID,
		"markup.list.unnumbered.markdown",
		"markup.list.bullet.markdown",
	)
}

// orderedListMarkerSGR is the terminal-palette colour the Rust TUI paints the
// ordered-list marker with (Rust #48800: MarkdownStyles::ordered_list_marker is
// `Style::new().light_blue()`, the bright-blue ANSI palette entry / xterm index
// 12). Rust paints palette colours through ratatui without a colour-level gate,
// so the indexed sequence is emitted directly (same convention as
// ThemeScopeForegroundSGR).
const (
	orderedListMarkerSGR      = "\x1b[38;5;12m"
	orderedListMarkerResetSGR = "\x1b[39m"
)

// colorOrderedListMarkers repaints the indentation and the "N. " marker of every
// rendered ordered list item with the terminal palette, leaving the item text in
// the default colour (Rust markdown_render `ordered_list_marker`, #48800).
//
// glamour renders an item's ordinal and ". " prefix through the enclosing block
// style, so the `Enumeration` style cannot carry the marker colour; the marker is
// therefore repainted after rendering. Rendered code blocks and tables are still
// the internal markers at this point in the pipeline, so their bodies are skipped
// and never repainted.
func colorOrderedListMarkers(rendered string, markerSGR string) string {
	if !strings.ContainsAny(rendered, "0123456789") {
		return rendered
	}
	return repaintListMarkers(rendered, orderedListMarkerRE, markerSGR)
}

// colorUnorderedListMarkers repaints the bullet of every rendered unordered list
// item with the theme's list foreground, leaving the item text in the default
// colour (Rust #54217 unordered_list_marker). It is a no-op when the theme styles
// no unordered-list scope, because the marker then keeps its own default style.
func colorUnorderedListMarkers(rendered string, markerSGR string) string {
	if markerSGR == "" {
		return rendered
	}
	return repaintListMarkers(rendered, unorderedListMarkerRE, markerSGR)
}

// repaintListMarkers wraps the leading marker matched by marker on every rendered
// list line and restores the default foreground afterwards. Rendered code blocks
// and tables are still the internal markers at this point in the pipeline, so
// their bodies are skipped and never repainted.
func repaintListMarkers(rendered string, marker *regexp.Regexp, markerSGR string) string {
	if markerSGR == "" {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	skippingCode := false
	for index, line := range lines {
		plain := utils.StripANSI(line)
		if strings.Contains(plain, codeBlockStartMarker) {
			skippingCode = true
			continue
		}
		if skippingCode {
			if strings.Contains(plain, codeBlockEndMarker) {
				skippingCode = false
			}
			continue
		}
		match := marker.FindStringSubmatchIndex(plain)
		if match == nil {
			continue
		}
		repainted, ok := repaintPlainMarker(line, plain, match, markerSGR)
		if ok {
			lines[index] = repainted
		}
	}
	return strings.Join(lines, "\n")
}

// applyThemeMarkupColors applies the active syntax theme's markup-scope
// foregrounds to Markdown prose (Rust #54217 MarkdownStyles::for_theme):
// headings, emphasis, strong, links and blockquotes borrow the theme foreground
// while keeping their existing modifiers. A scope the theme does not style keeps
// the previous fallback (no change), matching Rust's `unwrap_or_default`.
// Rust #54315 contrasts every one of those foregrounds against the terminal
// background before the renderer sees them.
func applyThemeMarkupColors(style ansi.StyleConfig, themeID string, level codextui.StdoutColorLevel) ansi.StyleConfig {
	// Rust #62840 reuses one syntax highlighter for every foreground lookup in
	// MarkdownStyles, so the theme is selected once per style build.
	resolver := codextui.NewThemeScopeResolver(themeID)
	foreground := func(scopes ...string) *string {
		// Rust #54315: every themed Markdown foreground goes through
		// `readable_color_on(fg, None)` so syntax colours stay legible on the
		// terminal background. Inline code keeps its raw syntax colour.
		if value := resolver.ForegroundValueReadable(level, scopes...); value != "" {
			return styleString(value)
		}
		return nil
	}
	patch := func(target *ansi.StyleBlock, scopes ...string) {
		if color := foreground(scopes...); color != nil {
			target.StylePrimitive.Color = color
		}
	}
	patch(&style.H1, "markup.heading.1.markdown", "markup.heading.markdown")
	patch(&style.H2, "markup.heading.2.markdown", "markup.heading.markdown")
	patch(&style.H3, "markup.heading.3.markdown", "markup.heading.markdown")
	patch(&style.H4, "markup.heading.4.markdown", "markup.heading.markdown")
	patch(&style.H5, "markup.heading.5.markdown", "markup.heading.markdown")
	patch(&style.H6, "markup.heading.6.markdown", "markup.heading.markdown")
	if color := foreground("markup.italic.markdown"); color != nil {
		style.Emph.Color = color
	}
	if color := foreground("markup.bold.markdown"); color != nil {
		style.Strong.Color = color
	}
	if color := foreground("markup.underline.link.markdown"); color != nil {
		style.Link.Color = color
	}
	if color := foreground("markup.quote.markdown"); color != nil {
		style.BlockQuote.Color = color
	}
	// Rust #46069: inline code and local file paths (rendered as code spans)
	// borrow the theme's Markdown raw-text foreground, keeping cyan when the
	// theme styles neither scope.
	if value := resolver.ForegroundValue("markup.inline.raw.string.markdown", "markup.raw.inline.markdown"); value != "" {
		style.Code.StylePrimitive.Color = styleString(value)
	}
	return style
}

var bareURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// protectLongBareURLs replaces bare web URLs that would be hard-wrapped by the
// renderer (wider than the content width) with short unique placeholders, so the
// renderer keeps them on one line. After rendering they are restored as a single
// clickable hyperlink (Rust remap_wrapped_line for over-wide URLs). URLs inside
// code blocks and markdown link destinations are left untouched.
func protectLongBareURLs(text string, width int, linkSGR string) (map[string]string, string) {
	if !strings.Contains(text, "http") {
		return nil, text
	}
	threshold := width - 5
	if threshold < 10 {
		threshold = 10
	}
	data := []byte(text)
	document := defaultMarkdownParser.Parse(gmtext.NewReader(data))
	codeRanges := collectCodeRanges(document)
	matches := bareURLPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil, text
	}
	var sb strings.Builder
	var placeholders map[string]string
	cursor := 0
	id := 0
	for _, m := range matches {
		if inCodeRange(m[0], codeRanges) {
			continue
		}
		// Skip markdown link destinations "[label](url)".
		if m[0] >= 2 && text[m[0]-1] == '(' && text[m[0]-2] == ']' {
			continue
		}
		// Table cells wrap their own content; protecting a URL here would hide
		// it from the cell wrapper and can split the placeholder.
		lineStart := strings.LastIndexByte(text[:m[0]], '\n') + 1
		line := strings.TrimSpace(text[lineStart:m[0]])
		if strings.HasPrefix(line, "|") || strings.HasPrefix(line, "> |") {
			continue
		}
		url, trimStart := codextui.TrimWebURLToken(text[m[0]:m[1]])
		// Emphasis markers around a bare URL remain Markdown syntax; the
		// placeholder will sit between them.
		url = strings.TrimRight(url, "*")
		if _, ok := codextui.WebDestination(url); !ok {
			continue
		}
		urlStart := m[0] + trimStart
		if codextui.DisplayWidth(url) <= threshold {
			continue
		}
		if placeholders == nil {
			placeholders = map[string]string{}
		}
		// Keep the token at least as short as the narrowest table column so a
		// renderer that breaks long words cannot split it.
		ph := "\uE000" + strconv.Itoa(id) + "\uE001"
		id++
		for strings.Contains(text, ph) {
			ph = "\uE000" + strconv.Itoa(id) + "\uE001"
			id++
		}
		placeholders[ph] = url
		sb.WriteString(text[cursor:urlStart])
		sb.WriteString(ph)
		cursor = urlStart + len(url)
	}
	if len(placeholders) == 0 {
		return nil, text
	}
	sb.WriteString(text[cursor:])
	return placeholders, sb.String()
}

func restoreURLPlaceholders(rendered string, placeholders map[string]string, linkSGR string) string {
	if len(placeholders) == 0 {
		return rendered
	}
	type barePlaceholder struct {
		ph  string
		url string
		ord int
	}
	items := make([]barePlaceholder, 0, len(placeholders))
	for ph, url := range placeholders {
		ord := 0
		body := strings.TrimPrefix(ph, "\uE000")
		body = strings.TrimSuffix(body, "\uE001")
		ord, _ = strconv.Atoi(body)
		items = append(items, barePlaceholder{ph: ph, url: url, ord: ord})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ord < items[j].ord })
	for _, item := range items {
		text := item.url
		if linkSGR != "" {
			text = linkSGR + item.url + "\x1b[0m"
		}
		occurrenceID := "bare" + strconv.Itoa(item.ord)
		rendered = strings.ReplaceAll(rendered, item.ph, rawOSC8LinkForDestination(item.url, text, occurrenceID))
	}
	return rendered
}

// markdownLinkRE matches simple markdown link spans "[label](dest)" (with an
// optional title) that are not necessarily preceded by "!" (image syntax).
var markdownLinkRE = regexp.MustCompile(`\[([^\]]*)\]\(([^()\s]+)(?:\s+[^)]*)?\)`)

// wrapCitationLinks injects source-level OSC 8 links for file citations so
// citations and ordinary local links share one occurrence model and preserve
// their destination when wrapped.
func wrapCitationLinks(text string, links []localFileLink, cwd, linkSGR string) string {
	if len(links) == 0 {
		return text
	}
	for i := range links {
		occurrenceID := "cite" + strconv.Itoa(i)
		links[i].OccurrenceID = occurrenceID
		fileURL := linkHyperlinkDestination(links[i].Dest, cwd)
		if fileURL == "" {
			continue
		}
		text = strings.Replace(text, "`"+links[i].Display+"`", wrapRawOSCLink(linkSGR, fileURL, "`"+links[i].Display+"`", occurrenceID), 1)
	}
	return text
}

// rewriteLocalFileLinks rewrites the label of every local file link in the
// source to the resolved target path before markdown rendering, so the
// transcript shows the real file target (optionally shortened against cwd)
// instead of the caller-provided label. Code blocks, inline code, and image
// syntax are left untouched by locating the code ranges in the parsed document
// and skipping any link match that falls inside them.
// webFileLink records a markdown link with a web destination so the rendered
// label can be wrapped in an OSC-8 hyperlink (Rust mark_buffer_hyperlinks).
type webFileLink struct {
	Label           string
	URL             string
	OccurrenceID    string
	HideDestination bool
}

func rewriteLocalFileLinks(source string, cwd string) string {
	out, _, _, _ := rewriteLinksWithInfo(source, cwd, "", false, false)
	return out
}

// rewriteLinksWithInfo rewrites local file link labels to their resolved target
// paths and returns the rewritten source plus the annotations needed to add
// OSC-8 hyperlinks afterward (local file targets and web link labels).
// nextLinkOccurrenceID returns a deterministic id for one source link
// occurrence. Glamour's own id is derived only from the destination, so repeated
// URLs would otherwise share one identity after rendering.
func nextLinkOccurrenceID(counter *int) string {
	id := *counter
	*counter++
	return "cx" + strconv.Itoa(id)
}

// wrapRawOSCLink injects a source-level OSC 8 occurrence into a Markdown label
// or bare URL. Glamour preserves the escape and replays it when the label wraps
// across rows, which gives every row of one source link the same occurrence id.
func wrapRawOSCLink(linkSGR, destination, body, occurrenceID string) string {
	if destination == "" || body == "" {
		return body
	}
	opener := "\x1b]8;id=" + occurrenceID + ";" + destination + "\x07"
	closer := "\x1b]8;;\x07"
	if linkSGR == "" {
		return opener + body + closer
	}
	return linkSGR + opener + body + closer + "\x1b[0m"
}

func rawOSC8LinkForDestination(destination, body, occurrenceID string) string {
	if destination == "" || body == "" {
		return body
	}
	if occurrenceID == "" {
		return "\x1b]8;;" + destination + "\x07" + body + "\x1b]8;;\x07"
	}
	return "\x1b]8;id=" + occurrenceID + ";" + destination + "\x07" + body + "\x1b]8;;\x07"
}

// linkBootstrapDestination returns a URL-shaped placeholder that Glamour can
// accept as a Markdown link destination without recognizing it as a web URL.
// restoreWebLinkPlaceholders swaps it for the real destination after layout.
func linkBootstrapDestination(occurrenceID string) string {
	// Keep the bootstrap out of web URL syntax while remaining a URL-shaped
	// destination that all local and app link paths accept.
	return "codex-link:" + occurrenceID
}

func rewriteLinksWithInfo(source string, cwd string, linkSGR string, occurrenceLinks bool, hideAllDestinations bool) (string, []localFileLink, []webFileLink, []threadFileLink) {
	if !strings.Contains(source, "](") {
		return source, nil, nil, nil
	}
	data := []byte(source)
	document := defaultMarkdownParser.Parse(gmtext.NewReader(data))
	codeRanges := collectCodeRanges(document)
	matches := markdownLinkRE.FindAllStringSubmatchIndex(source, -1)
	if len(matches) == 0 {
		return source, nil, nil, nil
	}
	var sb strings.Builder
	var links []localFileLink
	var webLinks []webFileLink
	var threadLinks []threadFileLink
	occurrenceCounter := 0
	cursor := 0
	for _, m := range matches {
		// Skip matches inside code blocks/code spans so code text is preserved.
		if inCodeRange(m[0], codeRanges) {
			continue
		}
		// Skip image syntax "![...](...)".
		if m[0] > 0 && source[m[0]-1] == '!' {
			continue
		}
		dest := source[m[4]:m[5]]
		label := source[m[2]:m[3]]
		if display, ok := localFileLinkDisplay(dest, cwd); ok {
			// Rust #50695/#64230: keep the author's label and formatting. When
			// its plain text is the displayed target, the label itself becomes
			// the target; otherwise append the target so anchors and normalized
			// paths remain visible. Bare relative destinations stay verbatim,
			// while explicit local paths use the formatted local-path display.
			showLabel := strings.TrimSpace(label) != ""
			labelMatchesDisplay := showLabel && stripInlineMarkdown(label) == display
			occurrenceID := ""
			if occurrenceLinks {
				occurrenceID = nextLinkOccurrenceID(&occurrenceCounter)
				fileURL := linkHyperlinkDestination(dest, cwd)
				sb.WriteString(source[cursor:m[0]])
				if showLabel {
					label = strings.ReplaceAll(label, "\\\r\n", localLinkBreakMarker+"\n")
					label = strings.ReplaceAll(label, "\\\n", localLinkBreakMarker+"\n")
					if labelMatchesDisplay {
						sb.WriteString(wrapRawOSCLink(linkSGR, fileURL, label, occurrenceID))
					} else {
						sb.WriteString(wrapRawOSCLink(linkSGR, fileURL, label, occurrenceID))
						sb.WriteString(" (")
						sb.WriteString(wrapRawOSCLink(linkSGR, fileURL, "`"+display+"`", occurrenceID))
						sb.WriteString(")")
					}
				} else {
					sb.WriteString(wrapRawOSCLink(linkSGR, fileURL, "`"+display+"`", occurrenceID))
				}
				cursor = m[1]
				links = append(links, localFileLink{Display: display, Dest: dest, OccurrenceID: occurrenceID, Label: label})
				continue
			}
			sb.WriteString(source[cursor:m[0]])
			if showLabel {
				// Glamour flattens hard breaks inside link labels into spaces. Keep a
				// private marker through layout so the authored row break can be
				// restored after hyperlink annotation.
				label = strings.ReplaceAll(label, "\\\r\n", localLinkBreakMarker+"\n")
				label = strings.ReplaceAll(label, "\\\n", localLinkBreakMarker+"\n")
				sb.WriteString(label)
				if !labelMatchesDisplay {
					sb.WriteString(" (")
				}
			}
			if !labelMatchesDisplay {
				sb.WriteString("`")
				sb.WriteString(display)
				sb.WriteString("`")
				if showLabel {
					sb.WriteString(")")
				}
			}
			cursor = m[1]
			links = append(links, localFileLink{Display: display, Dest: dest})
			continue
		}
		if threadID, ok := codextui.ThreadIDFromLink(dest); ok {
			// Rust #62332: a saved-conversation link renders its label and opens
			// inside the TUI. A blank label keeps the destination text visible.
			threadOccurrenceID := ""
			if occurrenceLinks {
				threadOccurrenceID = nextLinkOccurrenceID(&occurrenceCounter)
			}
			threadLinks = append(threadLinks, threadFileLink{Label: label, ThreadID: threadID, OccurrenceID: threadOccurrenceID})
			if !occurrenceLinks {
				if strings.TrimSpace(label) != "" {
					sb.WriteString(source[cursor:m[0]])
					sb.WriteString(label)
					cursor = m[1]
				}
				continue
			}
			occurrenceID := threadOccurrenceID
			body := label
			if strings.TrimSpace(body) == "" {
				// A label-less thread link keeps its destination visible.
				body = dest
			}
			sb.WriteString(source[cursor:m[0]])
			sb.WriteString(wrapRawOSCLink(linkSGR, dest, body, occurrenceID))
			cursor = m[1]
			continue
		}
		if webURL, ok := codextui.WebDestination(dest); ok {
			if !occurrenceLinks {
				webLinks = append(webLinks, webFileLink{Label: label, URL: webURL})
				continue
			}
			occurrenceID := nextLinkOccurrenceID(&occurrenceCounter)
			hideDest := hideAllDestinations || hideWebLinkDestination(webURL)
			webLinks = append(webLinks, webFileLink{Label: label, URL: webURL, OccurrenceID: occurrenceID, HideDestination: hideDest})
			sb.WriteString(source[cursor:m[0]])
			if strings.TrimSpace(label) != "" {
				// Rust #40471/#70422: known hyperlink-capable terminals show the
				// clickable label without repeating the destination. Unknown
				// terminals keep the visible fallback `label (url)`, matching
				// markdown_render::pop_link. The bootstrap link carries only a
				// placeholder URI so Glamour does not re-parse the real URL;
				// restoreWebLinkPlaceholders swaps it for the final target after
				// layout.
				body := wrapRawOSCLink(linkSGR, linkBootstrapDestination(occurrenceID), label, occurrenceID)
				sb.WriteString(body)
				if !hideDest {
					sb.WriteString(" (")
					sb.WriteString(wrapRawOSCLink(linkSGR, linkBootstrapDestination(occurrenceID), webURL, occurrenceID))
					sb.WriteString(")")
				}
			} else {
				// Empty labels always keep a visible destination for both terminal
				// capabilities (Rust web_links empty_web_link_labels_keep_visible).
				sb.WriteString(wrapRawOSCLink(linkSGR, linkBootstrapDestination(occurrenceID), webURL, occurrenceID))
			}
			cursor = m[1]
		}
	}
	sb.WriteString(source[cursor:])
	return sb.String(), links, webLinks, threadLinks
}

// localFileLinkDisplay returns the same target text Rust compares with a link
// label. Explicit local paths are normalized for display; bare relative file
// destinations are kept verbatim so authored anchors such as #L12 remain
// visible when their labels differ.
func localFileLinkDisplay(destination string, cwd string) (string, bool) {
	if path, ok := cloudSandboxPath(destination); ok {
		display, ok := renderLocalLinkTarget(path, cwd)
		if !ok {
			return path, true
		}
		return display, true
	}
	if strings.HasPrefix(destination, "sandbox:") {
		return "", false
	}
	if isLocalPathLikeLink(destination) {
		display, ok := renderLocalLinkTarget(destination, cwd)
		if !ok {
			return destination, true
		}
		return display, true
	}
	if _, ok := SidebarFileLinkForDestination(destination); ok {
		return destination, true
	}
	return "", false
}

func restoreLocalLinkLabelBreaks(rendered string) string {
	rendered = strings.ReplaceAll(rendered, localLinkBreakMarker+" ", "\n")
	return strings.ReplaceAll(rendered, localLinkBreakMarker, "\n")
}

// restoreWebLinkPlaceholders replaces the bootstrap destinations injected before
// Glamour layout with the final OSC 8 occurrence records. Repeated destinations
// and wrapped fragments keep the same occurrence id, while distinct source
// occurrences receive distinct ids.
func restoreWebLinkPlaceholders(rendered string, webLinks []webFileLink, cwd string) string {
	if len(webLinks) == 0 || !strings.Contains(rendered, "\x1b]8;") {
		return rendered
	}
	byOccurrence := make(map[string]webFileLink, len(webLinks))
	for _, link := range webLinks {
		if link.OccurrenceID != "" {
			byOccurrence[link.OccurrenceID] = link
		}
	}
	var out strings.Builder
	out.Grow(len(rendered))
	for i := 0; i < len(rendered); {
		if rendered[i] == 0x1b && strings.HasPrefix(rendered[i:], "\x1b]8;") {
			end, params, uri, ok := codextui.ParseOSC8HyperlinkAt(rendered, i)
			if ok {
				_, occurrenceID := codextui.OSC8Parameters(params)
				if target, found := byOccurrence[occurrenceID]; found && uri == linkBootstrapDestination(occurrenceID) {
					finalURI := linkHyperlinkDestination(target.URL, cwd)
					if finalURI != "" {
						out.WriteString(codextui.OSC8Opener(params, finalURI))
					}
					i = end
					continue
				}
			}
		}
		out.WriteByte(rendered[i])
		i++
	}
	return out.String()
}

// annotateLocalFileLinks wraps matching local file path text in each rendered
// line with an OSC-8 hyperlink pointing at the original file target, so file
// references are clickable (Rust trusted_file_destination).
func annotateLocalFileLinks(rendered string, links []localFileLink, cwd string) string {
	if len(links) == 0 {
		return rendered
	}
	// Source links that already carry an occurrence id were wrapped before
	// Glamour layout and survive in rendered form. Only annotate legacy links
	// that do not already own an OSC 8 occurrence.
	remaining := make([]localFileLink, 0, len(links))
	for _, link := range links {
		if link.OccurrenceID == "" {
			remaining = append(remaining, link)
		}
	}
	if len(remaining) == 0 {
		return rendered
	}
	links = remaining
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for i, line := range lines {
		for _, link := range links {
			if link.Display == "" {
				continue
			}
			fileURL := linkHyperlinkDestination(link.Dest, cwd)
			if fileURL == "" {
				continue
			}
			var annotated bool
			line, annotated = annotateVisibleLocalFileLink(line, link.Display, fileURL, link.OccurrenceID)
			if !annotated {
				continue
			}
		}
		lines[i] = line
	}
	annotateWrappedLocalFileLinks(lines, links, cwd)
	return strings.Join(lines, "\n")
}

// annotateVisibleLocalFileLink wraps one visible occurrence while preserving
// any SGR sequences inside it. Matching file labels can contain inline code or
// emphasis, so their visible text is not necessarily contiguous in the raw
// rendered row.
func annotateVisibleLocalFileLink(line string, display string, fileURL string, occurrenceID string) (string, bool) {
	plain := utils.StripANSI(line)
	start := strings.Index(plain, display)
	if start < 0 {
		return line, false
	}
	rawStart, ok := rawIndexForVisible(line, start)
	if !ok {
		return line, false
	}
	// Keep the style already active at the first visible byte outside the
	// hyperlink, matching the renderer's existing SGR/OSC ordering. Later
	// inline-style changes remain inside the linked range.
	for rawStart < len(line) && strings.HasPrefix(line[rawStart:], "\x1b[") {
		loc := ansiControlRE.FindStringIndex(line[rawStart:])
		if loc == nil || loc[0] != 0 {
			break
		}
		rawStart += loc[1]
	}
	rawEnd, ok := rawIndexForVisible(line, start+len(display))
	if !ok {
		return line, false
	}
	return line[:rawStart] + rawOSC8LinkForDestination(fileURL, line[rawStart:rawEnd], occurrenceID) + line[rawEnd:], true
}

// annotateWrappedLocalFileLinks links a display path that the wrapper split
// across rows. Rust #61880 keeps a link's row ranges through narrow tables and
// wrapped cells (remap_wrapped_line); the Go annotator reads the painted text,
// so it re-tiles the display across consecutive rows.
func annotateWrappedLocalFileLinks(lines []string, links []localFileLink, cwd string) {
	for index := 0; index < len(lines); index++ {
		for _, link := range links {
			if link.Display == "" || link.OccurrenceID != "" {
				continue
			}
			fileURL := linkHyperlinkDestination(link.Dest, cwd)
			if fileURL == "" {
				continue
			}
			last, ok := annotateWrappedLocalFileLink(lines, index, link.Display, fileURL, link.OccurrenceID)
			if !ok {
				continue
			}
			index = last
			break
		}
	}
}

// annotateWrappedLocalFileLink wraps one wrapped display path, starting on the
// row that shows its head, and returns the row that shows its tail. The rows
// must tile the display exactly: every intermediate row is consumed whole, so
// unrelated text that merely ends with a path fragment stays unlinked.
func annotateWrappedLocalFileLink(lines []string, start int, display string, fileURL string, occurrenceID string) (int, bool) {
	offset, head := wrappedSuffixPrefix(lines[start], display)
	if offset < 0 || head <= 0 || head >= len(display) {
		return 0, false
	}
	type fragment struct {
		row        int
		start, end int
	}
	fragments := []fragment{{row: start, start: offset, end: offset + head}}
	position := head
	row := start
	for position < len(display) {
		row++
		if row >= len(lines) {
			return 0, false
		}
		content := strings.TrimLeft(lines[row], " \t")
		if content == "" {
			return 0, false
		}
		indent := len(lines[row]) - len(content)
		matched := commonPrefixLen(content, display[position:])
		if matched == 0 {
			return 0, false
		}
		if matched < len(content) && matched < len(display)-position {
			return 0, false
		}
		fragments = append(fragments, fragment{row: row, start: indent, end: indent + matched})
		position += matched
	}
	for _, fragment := range fragments {
		line := lines[fragment.row]
		lines[fragment.row] = line[:fragment.start] +
			rawOSC8LinkForDestination(fileURL, line[fragment.start:fragment.end], occurrenceID) +
			line[fragment.end:]
	}
	return row, true
}

// wrappedSuffixPrefix returns the longest suffix of line that is a proper prefix
// of display, as (byte offset, length).
func wrappedSuffixPrefix(line string, display string) (int, int) {
	limit := len(display) - 1
	if len(line) < limit {
		limit = len(line)
	}
	for length := limit; length > 0; length-- {
		if strings.HasPrefix(display, line[len(line)-length:]) {
			return len(line) - length, length
		}
	}
	return -1, 0
}

func commonPrefixLen(left string, right string) int {
	limit := len(left)
	if len(right) < limit {
		limit = len(right)
	}
	for index := 0; index < limit; index++ {
		if left[index] != right[index] {
			return index
		}
	}
	return limit
}

// osc8FileLink wraps text in an OSC-8 hyperlink to an absolute file URL.
func osc8FileLink(fileURL string, text string) string {
	return "\x1b]8;;" + fileURL + "\x07" + text + "\x1b]8;;\x07"
}

// linkHyperlinkDestination returns the OSC-8 destination for one rendered
// annotation. A web citation keeps its URL (Rust #65052); every other link is
// a local target that the file reader addresses through a file URL.
func linkHyperlinkDestination(dest string, cwd string) string {
	if webURL, ok := codextui.WebDestination(dest); ok {
		return webURL
	}
	return localLinkFileURL(dest, cwd)
}

// collectCodeRanges returns the byte ranges of fenced/indented code blocks and
// inline code spans so link rewriting can leave code text untouched.
func collectCodeRanges(document ast.Node) [][2]int {
	var ranges [][2]int
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch block := node.(type) {
		case *ast.CodeBlock:
			ranges = appendCodeBlockRanges(ranges, block.Lines())
		case *ast.FencedCodeBlock:
			ranges = appendCodeBlockRanges(ranges, block.Lines())
		case *ast.CodeSpan:
			ranges = appendDescendantTextRanges(ranges, block)
		}
		return ast.WalkContinue, nil
	})
	return ranges
}

func appendCodeBlockRanges(ranges [][2]int, lines *gmtext.Segments) [][2]int {
	if lines == nil {
		return ranges
	}
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		ranges = append(ranges, [2]int{seg.Start, seg.Stop})
	}
	return ranges
}

func appendDescendantTextRanges(ranges [][2]int, node ast.Node) [][2]int {
	_ = ast.Walk(node, func(child ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if text, ok := child.(*ast.Text); ok {
			ranges = append(ranges, [2]int{text.Segment.Start, text.Segment.Stop})
		}
		return ast.WalkContinue, nil
	})
	return ranges
}

func inCodeRange(pos int, ranges [][2]int) bool {
	for _, r := range ranges {
		if pos >= r[0] && pos < r[1] {
			return true
		}
	}
	return false
}

// annotateRenderedLineURLs wraps web URLs in each rendered line with OSC-8
// terminal hyperlinks so URLs in assistant messages are clickable, matching the
// Rust codex TUI behavior.
var renderedSGRRE = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// adaptRenderedColorLevel rewrites the truecolor sequences glamour v2 emits into
// the closest colour the terminal supports. glamour v1 took the colour profile
// as a renderer option; v2 removed it, so the adaptation happens on the rendered
// text instead.
func adaptRenderedColorLevel(rendered string, level codextui.StdoutColorLevel) string {
	if level == codextui.ColorTrue || !strings.Contains(rendered, "\x1b[") {
		return rendered
	}
	return renderedSGRRE.ReplaceAllStringFunc(rendered, func(sequence string) string {
		params := renderedSGRRE.FindStringSubmatch(sequence)[1]
		if params == "" {
			return sequence
		}
		parts := strings.Split(params, ";")
		out := make([]string, 0, len(parts))
		for index := 0; index < len(parts); index++ {
			if (parts[index] == "38" || parts[index] == "48") && index+4 < len(parts) && parts[index+1] == "2" {
				red, rerr := strconv.Atoi(parts[index+2])
				green, gerr := strconv.Atoi(parts[index+3])
				blue, berr := strconv.Atoi(parts[index+4])
				if rerr == nil && gerr == nil && berr == nil {
					hex := fmt.Sprintf("#%02x%02x%02x", red, green, blue)
					if converted := codextui.TermenvProfileForLevel(level).Color(hex); converted != nil {
						out = append(out, strings.Split(converted.Sequence(parts[index] == "48"), ";")...)
						index += 4
						continue
					}
				}
			}
			out = append(out, parts[index])
		}
		return "\x1b[" + strings.Join(out, ";") + "m"
	})
}

var osc8HyperlinkRE = regexp.MustCompile("\x1b\\]8;[^\x07\x1b]*(?:\x07|\x1b\\\\)")

// stripGlamourOSC8Hyperlinks removes Glamour's destination-hash OSC 8
// escapes while preserving our pre-injected occurrence links (id=cx...).
func stripGlamourOSC8Hyperlinks(rendered string) string {
	if !strings.Contains(rendered, "\x1b]8;") {
		return rendered
	}
	var out strings.Builder
	out.Grow(len(rendered))
	keptOpen := 0
	for i := 0; i < len(rendered); {
		if rendered[i] == 0x1b && i+4 <= len(rendered) && strings.HasPrefix(rendered[i:], "\x1b]8;") {
			end, params, uri, ok := codextui.ParseOSC8HyperlinkAt(rendered, i)
			if ok {
				if uri == "" {
					// Preserve a closer only when its opener was one of ours.
					if keptOpen > 0 {
						keptOpen--
						out.WriteString(rendered[i:end])
					}
					i = end
					continue
				}
				if strings.Contains(params, "id=cx") || strings.Contains(params, "id=cite") || strings.Contains(params, "id=bare") {
					keptOpen++
					out.WriteString(rendered[i:end])
				}
				i = end
				continue
			}
		}
		out.WriteByte(rendered[i])
		i++
	}
	return out.String()
}

// stripOSC8Hyperlinks removes the terminal hyperlink escapes glamour emits.
func stripOSC8Hyperlinks(rendered string) string {
	if !strings.Contains(rendered, "\x1b]8;") {
		return rendered
	}
	return osc8HyperlinkRE.ReplaceAllString(rendered, "")
}

func annotateRenderedLineURLs(rendered string) string {
	if !strings.Contains(rendered, "http") {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = codextui.AnnotateWebURLsInLineWithIDs(line, "bare")
	}
	return strings.Join(lines, "\n")
}

// codexMarkdownStyle returns the glamour style config used for the TUI
// transcript. It aligns the markdown rendering with the Rust codex TUI
// (codex-rs/tui/src/markdown_render.rs): bold/italic/headings/code/links are
// styled instead of being emitted as literal markers, blockquotes use a box
// drawing indent, and tables use box drawing separators.
func codexMarkdownStyle() ansi.StyleConfig {
	style := styles.ASCIIStyleConfig
	zeroMargin := uint(0)
	style.Document.Margin = &zeroMargin

	style.H1 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Bold: styleBool(true), Underline: styleBool(true)}}
	style.H2 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Bold: styleBool(true)}}
	style.H3 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Bold: styleBool(true), Italic: styleBool(true)}}
	style.H4 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Italic: styleBool(true)}}
	style.H5 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Italic: styleBool(true)}}
	style.H6 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Italic: styleBool(true)}}
	style.Strong = ansi.StylePrimitive{Bold: styleBool(true)}
	style.Emph = ansi.StylePrimitive{Italic: styleBool(true)}
	// Rust MarkdownStyles::code falls back to `Style::new().cyan()`. glamour
	// only honours numeric ANSI palette indices and hex colours, so the palette
	// index 6 (cyan) is used instead of the colour name.
	style.Code = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: styleString("6")}}
	style.Strikethrough = ansi.StylePrimitive{CrossedOut: styleBool(true)}
	style.Link = ansi.StylePrimitive{Color: styleString("6"), Underline: styleBool(true)}
	style.BlockQuote = ansi.StyleBlock{
		StylePrimitive: ansi.StylePrimitive{Color: styleString("green")},
		Indent:         styleUint(1),
		IndentToken:    styleString(blockQuoteIndentToken),
	}
	style.Table = ansi.StyleTable{
		CenterSeparator: styleString("\u2502"),
		ColumnSeparator: styleString("\u2502"),
		RowSeparator:    styleString("\u2500"),
	}

	// Disable glamour's own code block styling; the Go TUI applies its own
	// syntax highlighting via HighlightCodeANSI so the theme is honored.
	style.CodeBlock.Theme = ""
	style.CodeBlock.Chroma = nil
	style.CodeBlock.StyleBlock = ansi.StyleBlock{}
	style.CodeBlock.BlockPrefix = codeBlockStartMarker + "\n"
	style.CodeBlock.BlockSuffix = "\n" + codeBlockEndMarker

	return style
}

func styleBool(value bool) *bool       { return &value }
func styleString(value string) *string { return &value }
func styleUint(value uint) *uint       { return &value }

func collectSourceCodeBlocks(source string) []sourceCodeBlock {
	data := []byte(source)
	document := defaultMarkdownParser.Parse(gmtext.NewReader(data))
	blocks := []sourceCodeBlock{}
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch block := node.(type) {
		case *ast.FencedCodeBlock:
			language := codeLanguageToken(string(block.Language(data)))
			collected := sourceCodeBlock{
				Code:     string(block.Lines().Value(data)),
				Language: language,
			}
			if language == "mermaid" && block.Lines().Len() > 0 {
				start := block.Lines().At(0).Start
				end := block.Lines().At(block.Lines().Len() - 1).Stop
				collected.Mermaid = true
				collected.Closed = mermaidHasClosingFence(source, start, end)
			}
			blocks = append(blocks, collected)
		case *ast.CodeBlock:
			blocks = append(blocks, sourceCodeBlock{Code: string(block.Lines().Value(data))})
		}
		return ast.WalkContinue, nil
	})
	return blocks
}

func codeLanguageToken(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		return ""
	}
	if index := strings.IndexAny(language, ", \t"); index >= 0 {
		language = language[:index]
	}
	return strings.TrimSpace(language)
}

func restoreSourceCodeBlocks(rendered string, blocks []sourceCodeBlock, themeID string, width int) string {
	if len(blocks) == 0 || !renderedContainsCodeBlockMarkers(rendered, len(blocks)) {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	blockIndex := 0
	skippingRenderedCode := false
	for _, line := range lines {
		plain := utils.StripANSI(line)
		if markerIndex := strings.Index(plain, codeBlockStartMarker); markerIndex >= 0 && blockIndex < len(blocks) {
			indent := plain[:markerIndex]
			block := blocks[blockIndex]
			var blockLines []string
			switch {
			case block.Mermaid && block.Closed && CurrentRendering().Mermaid:
				// Rust subtracts the block's indentation from the wrap width so a
				// diagram only widens the transcript as far as the fence allows.
				innerWidth := width - codextui.DisplayWidth(indent)
				blockLines = renderMermaidFence(block.Code, innerWidth, themeID)
			default:
				highlighted := codextui.HighlightCodeANSI(block.Code, block.Language, themeID)
				if highlighted != "" {
					blockLines = strings.Split(strings.ReplaceAll(highlighted, "\r\n", "\n"), "\n")
				}
			}
			if len(blockLines) == 0 {
				out = append(out, indent)
			} else {
				for _, codeLine := range blockLines {
					out = append(out, indent+codeLine)
				}
			}
			blockIndex++
			skippingRenderedCode = true
			continue
		}
		if skippingRenderedCode {
			if strings.Contains(plain, codeBlockEndMarker) {
				skippingRenderedCode = false
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func renderedContainsCodeBlockMarkers(rendered string, expected int) bool {
	starts := 0
	ends := 0
	for _, line := range strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n") {
		plain := utils.StripANSI(line)
		if strings.Contains(plain, codeBlockStartMarker) {
			starts++
		}
		if strings.Contains(plain, codeBlockEndMarker) {
			ends++
		}
	}
	return starts == expected && ends == expected
}

// codexReasoningMarkdownStyle mirrors Rust's reasoning block styling: the
// summary's markdown keeps its own inline markup, but the block's text is dimmed
// and italicized (ReasoningSummaryCell::lines patches the summary style over
// every rendered span, and glamour inherits these onto the inline children).
func codexReasoningMarkdownStyle() ansi.StyleConfig {
	style := codexMarkdownStyle()
	dimItalic := ansi.StylePrimitive{Faint: styleBool(true), Italic: styleBool(true)}
	style.Text = dimItalic
	style.Paragraph = ansi.StyleBlock{StylePrimitive: dimItalic}
	return style
}
