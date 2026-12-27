package markdown

import (
	"strings"
	"testing"

	"codex_go/utils"
)

func TestRenderWithThemeHighlightsCodeAndChangesTheme(t *testing.T) {
	source := "```go\npackage main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n```"
	dracula, err := RenderWithTheme(source, 80, "dracula")
	if err != nil {
		t.Fatal(err)
	}
	github, err := RenderWithTheme(source, 80, "github")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dracula, "\x1b[") || !strings.Contains(github, "\x1b[") {
		t.Fatalf("expected ANSI highlighted code dracula=%q github=%q", dracula, github)
	}
	if dracula == github {
		t.Fatalf("theme render did not change:\n%s", dracula)
	}
}

func TestRenderWithThemeWrappedURLNotMisAnnotated(t *testing.T) {
	url := "https://example.com/" + strings.Repeat("a", 80)
	source := "See " + url + " end"
	rendered, err := RenderWithTheme(source, 40, "")
	if err != nil {
		t.Fatal(err)
	}
	// A URL that the renderer hard-wraps must not be annotated with a truncated
	// hyperlink target (it would open an incomplete URL).
	if strings.Contains(rendered, "\x1b]8;;https://example\x07") {
		t.Fatalf("wrapped URL fragment annotated with a truncated target:\n%q", rendered)
	}
}

func TestRenderWithThemeLongURLClickable(t *testing.T) {
	url := "https://example.com/" + strings.Repeat("a", 80)
	source := "See " + url + " end"
	rendered, err := RenderWithTheme(source, 40, "")
	if err != nil {
		t.Fatal(err)
	}
	opener := "\x1b]8;id=bare0;" + url + "\x07"
	openerIndex := strings.Index(rendered, opener)
	closeIndex := -1
	if openerIndex >= 0 {
		if relative := strings.Index(rendered[openerIndex+len(opener):], "\x1b]8;;\x07"); relative >= 0 {
			closeIndex = openerIndex + len(opener) + relative
		}
	}
	if openerIndex < 0 || closeIndex < 0 || !strings.Contains(rendered[openerIndex:closeIndex], url) {
		t.Fatalf("long URL not annotated as one full hyperlink:\n%q", rendered)
	}
	if !hasUnderlineSGR(rendered[openerIndex:closeIndex]) {
		t.Fatalf("long URL lost its link underline styling:\n%q", rendered)
	}
	if strings.ContainsRune(rendered, '\uE000') {
		t.Fatalf("long-URL placeholder leaked into output:\n%q", rendered)
	}
}

func TestRenderWithThemePreservesCodeLinesAtNarrowWidth(t *testing.T) {
	source := "```c\nvoid swap(int *a, int *b) {\n    int temp = *a;\n}\n```"
	rendered, err := RenderWithTheme(source, 12, "dracula")
	if err != nil {
		t.Fatal(err)
	}
	clean := utils.StripANSI(rendered)
	if !containsExactLine(clean, "void swap(int *a, int *b) {") || !containsExactLine(clean, "    int temp = *a;") {
		t.Fatalf("fenced code source lines were wrapped:\n%s", clean)
	}
	if strings.Contains(clean, codeBlockStartMarker) || strings.Contains(clean, codeBlockEndMarker) {
		t.Fatalf("internal code markers leaked into output:\n%s", clean)
	}
}

func TestRenderWithThemeRestoresMultipleCodeBlocks(t *testing.T) {
	source := "first\n\n```go\nfunc main() {}\n```\n\nsecond\n\n```unknown-language\na_very_long_identifier_without_spaces\n```"
	rendered, err := RenderWithTheme(source, 16, "github")
	if err != nil {
		t.Fatal(err)
	}
	clean := utils.StripANSI(rendered)
	for _, want := range []string{"func main() {}", "a_very_long_identifier_without_spaces"} {
		if !containsExactLine(clean, want) {
			t.Fatalf("code block line %q was not restored:\n%s", want, clean)
		}
	}
}

func TestRenderWithThemeStylesInlineMarkdown(t *testing.T) {
	source := "# Title\n\n**bold** and *italic* and `code`\n\n## Subheading"
	rendered, err := RenderWithTheme(source, 60, "")
	if err != nil {
		t.Fatal(err)
	}
	clean := utils.StripANSI(rendered)
	// Rust paints the ATX markers as part of the heading (start_heading), so
	// "# Title" and "## Subheading" stay visible in styled output.
	for _, literal := range []string{"**bold**", "*italic*"} {
		if strings.Contains(clean, literal) {
			t.Fatalf("markdown marker %q leaked into styled output:\n%s", literal, clean)
		}
	}
	for _, want := range []string{"# Title", "## Subheading", "bold", "italic", "code"} {
		if !strings.Contains(clean, want) {
			t.Fatalf("styled content missing %q:\n%s", want, clean)
		}
	}
	if !strings.Contains(rendered, "\x1b[") {
		t.Fatalf("expected ANSI styling for inline markdown, got no escapes:\n%s", rendered)
	}
}

func TestRenderWithThemeAddsOSC8Hyperlinks(t *testing.T) {
	source := "Visit https://example.com/path for details."
	rendered, err := RenderWithTheme(source, 60, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered, "\x1b]8;id=bare0;https://example.com/path\x07") {
		t.Fatalf("expected OSC-8 hyperlink in rendered output:\n%s", rendered)
	}
	// The visible text still contains the URL.
	clean := utils.StripANSI(rendered)
	if !strings.Contains(clean, "https://example.com/path") {
		t.Fatalf("URL text missing after annotation:\n%s", clean)
	}
}

func TestRenderWithThemeMarksLinkLabel(t *testing.T) {
	source := "See [docs](https://example.com/docs) for details."
	rendered, err := RenderWithTheme(source, 60, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered, "https://example.com/docs\x07docs\x1b]8;;\x07") {
		t.Fatalf("web link label not wrapped in an OSC-8 hyperlink:\n%q", rendered)
	}
}

func TestRenderWithThemeRendersBoxDrawingTable(t *testing.T) {
	source := "| Name | Value |\n|---|---|\n| alpha | 1 |\n| beta | 22 |"
	rendered, err := RenderWithTheme(source, 60, "")
	if err != nil {
		t.Fatal(err)
	}
	clean := utils.StripANSI(rendered)
	if strings.Contains(clean, "|") {
		t.Fatalf("table still uses ASCII pipe separator:\n%s", clean)
	}
	for _, want := range []string{"\u2501", "\u2500"} {
		if !strings.Contains(clean, want) {
			t.Fatalf("box-drawing table missing %q:\n%s", want, clean)
		}
	}
	for _, want := range []string{"Name", "Value", "alpha", "1", "beta", "22"} {
		if !strings.Contains(clean, want) {
			t.Fatalf("table content missing %q:\n%s", want, clean)
		}
	}
}

// hasUnderlineSGR reports whether text carries an SGR that enables underline.
// glamour v2 combines colour and attribute codes in one sequence, so the v1
// spelling "\x1b[4m" no longer appears on its own.
func hasUnderlineSGR(text string) bool {
	for _, match := range renderedSGRRE.FindAllStringSubmatch(text, -1) {
		for _, param := range strings.Split(match[1], ";") {
			if param == "4" {
				return true
			}
		}
	}
	return false
}

func containsExactLine(text string, want string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if line == want {
			return true
		}
	}
	return false
}

// A reasoning block renders dimmed and italicized like Rust's
// ReasoningSummaryCell, while the normal markdown render stays unstyled. The
// italic comes from the style variant and the dim from re-asserting faint around
// the rendered spans (glamour v1.0.0 defines but never applies
// StylePrimitive.Faint).
func TestRenderReasoningWithThemeDimsAndItalicizesLikeRust(t *testing.T) {
	body := "Checking the tests now."
	reasoning, err := RenderReasoningWithThemeCwd(body, 40, "", "")
	if err != nil {
		t.Fatalf("RenderReasoningWithThemeCwd() error = %v", err)
	}
	plain, err := RenderWithThemeCwd(body, 40, "", "")
	if err != nil {
		t.Fatalf("RenderWithThemeCwd() error = %v", err)
	}
	// glamour styles each span separately, so compare the visible text.
	if !strings.Contains(utils.StripANSI(reasoning), body) {
		t.Fatalf("reasoning render = %q", reasoning)
	}
	italic := func(value string) bool { return strings.Contains(value, "\x1b[3m") }
	faint := func(value string) bool { return strings.Contains(value, "\x1b[2m") }
	if !italic(reasoning) {
		t.Fatalf("reasoning render is not italic: %q", reasoning)
	}
	if !faint(reasoning) {
		t.Fatalf("reasoning render is not dimmed: %q", reasoning)
	}
	if italic(plain) {
		t.Fatalf("normal render is italic: %q", plain)
	}
	if faint(plain) {
		t.Fatalf("normal render is dimmed: %q", plain)
	}
}
