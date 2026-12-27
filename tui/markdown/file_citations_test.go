package markdown

import (
	"strings"
	"testing"

	"codex_go/utils"
)

func citationRenderedText(t *testing.T, source string, cwd string) string {
	t.Helper()
	rendered, err := RenderWithThemeCwd(source, 120, "", cwd)
	if err != nil {
		t.Fatalf("RenderWithThemeCwd(%q, %q) error = %v", source, cwd, err)
	}
	return utils.StripANSI(rendered)
}

func TestFileCitationDirectiveRendersAsLocalLinkPath(t *testing.T) {
	cases := []struct {
		name string
		path string
		cwd  string
		want string
	}{
		{"absolute", `/tmp/report.xlsx`, "", "/tmp/report.xlsx"},
		{"markdown significant", `/tmp/a*b*.txt`, "", "/tmp/a*b*.txt"},
		{"math significant", `/tmp/$x$/report.md`, "", "/tmp/$x$/report.md"},
		{"relative", `reports/final.xlsx`, "/repo", "reports/final.xlsx"},
		{"windows", `C:\Users\me\.codex\report.xlsx`, "", "C:/Users/me/.codex/report.xlsx"},
		{"percent literal", `reports/final%20report.xlsx`, "/repo", "reports/final%20report.xlsx"},
		{"location suffix", `/tmp/report#L10`, "", "/tmp/report:10"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := `:codex-file-citation{path="` + tc.path + `"}`
			clean := citationRenderedText(t, source, tc.cwd)
			if !strings.Contains(clean, tc.want) {
				t.Fatalf("citation %q missing %q:\n%s", source, tc.want, clean)
			}
			if strings.Contains(clean, "codex-file-citation") {
				t.Fatalf("directive text leaked into output:\n%s", clean)
			}
		})
	}
}

// TestWebFileCitationsRenderAsWebLinksLikeRust mirrors Rust #65052: an HTTP(S)
// citation path is a web address, never a local path joined with the working
// directory, and the rendered target keeps percent escapes, queries,
// fragments, and colon location spellings intact.
func TestWebFileCitationsRenderAsWebLinksLikeRust(t *testing.T) {
	destinations := []string{
		"https://docs.google.com/spreadsheets/d/example/edit?tab=Q1%20Plan#gid=123",
		"http://example.com/report%2Ffinal?download=1&name=a%20b#section",
		"https://example.com/report:10:2-20:4",
		"https://example.com/report#L10-L20",
		"https://example.com/report?range=A1:B10",
	}
	for _, cwd := range []string{"", "/repo"} {
		for _, destination := range destinations {
			source := `:codex-file-citation{path="` + destination + `" purpose="output"}`
			rendered, err := RenderWithThemeCwd(source, 400, "", cwd)
			if err != nil {
				t.Fatalf("RenderWithThemeCwd(%q, cwd %q) error = %v", destination, cwd, err)
			}
			clean := utils.StripANSI(rendered)
			if !strings.Contains(clean, destination) {
				t.Fatalf("citation %q was not preserved verbatim (cwd %q):\n%s", destination, cwd, clean)
			}
			if cwd != "" && strings.Contains(clean, cwd+"/http") {
				t.Fatalf("citation %q was joined with cwd %q:\n%s", destination, cwd, clean)
			}
			if !strings.Contains(rendered, "\x1b]8;id=cite0;"+destination+"\x07") {
				t.Fatalf("citation %q is not an OSC-8 web link (cwd %q):\n%q", destination, cwd, rendered)
			}
		}
	}
}

func TestFileCitationDirectivesStayLiteralInCodeAndHTML(t *testing.T) {
	citation := `:codex-file-citation{path="/tmp/report.xlsx" purpose="output"}`
	for i, source := range []string{
		"`" + citation + "`",
		"```text\n" + citation + "\n```\n",
	} {
		clean := citationRenderedText(t, source, "")
		if !strings.Contains(clean, citation) {
			t.Fatalf("case %d citation was rewritten inside literal markdown:\n%s", i, clean)
		}
	}
	// Unknown HTML wrappers are not parsed by the glamour renderer, but the
	// directive must never be converted into a clickable file link there.
	htmlRaw, err := RenderWithThemeCwd("<span title='"+citation+"'>", 120, "", "")
	if err != nil {
		t.Fatalf("RenderWithThemeCwd(html) error = %v", err)
	}
	if strings.Contains(htmlRaw, "\x1b]8;;") {
		t.Fatalf("citation inside HTML was converted to a hyperlink:\n%s", htmlRaw)
	}
}

func TestFileCitationDirectiveEscapedAndNestedStayLiteral(t *testing.T) {
	citation := `:codex-file-citation{path=/tmp/report.xlsx}`
	source := `\` + citation + ` and ` + citation
	clean := citationRenderedText(t, source, "")
	if !strings.Contains(clean, citation) || !strings.Contains(clean, "/tmp/report.xlsx") {
		t.Fatalf("escaped citation should stay literal while the second renders:\n%s", clean)
	}

	nested := `:unsupported{value="` + citation + `"}`
	if clean := citationRenderedText(t, nested, ""); !strings.Contains(clean, nested) {
		t.Fatalf("nested citation should stay literal:\n%s", clean)
	}
}

func TestFileCitationDirectiveUnquotedAndMultiple(t *testing.T) {
	source := `:codex-file-citation{path=/tmp/a.txt purpose=output} and :codex-file-citation{path="/tmp/b.txt"}`
	clean := citationRenderedText(t, source, "")
	for _, want := range []string{"/tmp/a.txt", "/tmp/b.txt"} {
		if !strings.Contains(clean, want) {
			t.Fatalf("citation missing %q:\n%s", want, clean)
		}
	}
	if strings.Contains(clean, "codex-file-citation") {
		t.Fatalf("unprocessed directive text leaked:\n%s", clean)
	}
}

// TestFileCitationParserUsesSharedDirectiveGrammar pins the rewiring onto
// tui.ParseAssistantDirectiveWithBudget: duplicate keys are rejected and the
// directive range stops at the closing brace, excluding trailing markdown.
func TestFileCitationParserUsesSharedDirectiveGrammar(t *testing.T) {
	budget := 1 << 20
	if directive, ok := parseFileCitationDirective(`:codex-file-citation{path="/a" path="/b"}`, 0, &budget); ok {
		t.Fatalf("duplicate attribute keys must be rejected: %#v", directive)
	}
	budget = 1 << 20
	raw := `:codex-file-citation{path="/tmp/a.txt"}`
	directive, ok := parseFileCitationDirective(raw+" trailing text", 0, &budget)
	if !ok || directive.name != fileCitationName || directive.end != len(raw) {
		t.Fatalf("directive = %#v ok=%v, want end %d", directive, ok, len(raw))
	}
}

func TestFileCitationParserSupportsLiteralAndBackslashQuoting(t *testing.T) {
	budget := 1 << 20
	literalPath, ok := parseFileCitationDirective(`:codex-file-citation{path="C:\repo\" purpose="output"}`, 0, &budget)
	if !ok || literalPath.attributes["path"] != `C:\repo\` {
		t.Fatalf("literal Windows trailing separator parsed = %#v ok=%v", literalPath, ok)
	}

	budget = 1 << 20
	escaped, ok := parseFileCitationDirective(`:codex-file-citation{path="/tmp/a\"b" label="team's \"report\""}`, 0, &budget)
	if !ok || escaped.attributes["path"] != `/tmp/a"b` || escaped.attributes["label"] != `team's "report"` {
		t.Fatalf("backslash quoting parsed = %#v ok=%v", escaped, ok)
	}

	budget = 1 << 20
	unquoted, ok := parseFileCitationDirective(":codex-file-citation{path=/tmp/a*b*.txt purpose=output}", 0, &budget)
	if !ok || unquoted.attributes["path"] != "/tmp/a*b*.txt" {
		t.Fatalf("unquoted path parsed = %#v ok=%v", unquoted, ok)
	}
}

// Rust #45501 (`file_citations_preserve_adjacent_entities_and_escaped_punctuation`):
// inline math next to a citation leaves the citation path untouched, including
// its own dollar-delimited segment.
func TestFileCitationPathBetweenInlineMathLikeRust(t *testing.T) {
	InitRendering(DefaultRendering())
	t.Cleanup(func() { InitRendering(DefaultRendering()) })

	source := "$\\alpha$" + ":codex-file-citation{path=/tmp/$x$/report.md}" + "$\\beta$"
	if got := strings.TrimSpace(citationRenderedText(t, source, "")); got != "α/tmp/$x$/report.mdβ" {
		t.Fatalf("math around citation rendered = %q", got)
	}
}

func TestFileCitationDirectiveAfterLocalLinkSoftBreakRendersOnOwnLine(t *testing.T) {
	cwd := "/repo"
	source := "[first](<./first.txt>)\n:codex-file-citation{path=\"./second.txt\"}"
	clean := citationRenderedText(t, source, cwd)
	lines := strings.Split(strings.TrimSpace(clean), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if !strings.Contains(last, "./second.txt") {
		t.Fatalf("citation after soft break did not render on its own line:\n%s", clean)
	}
}

func TestFileCitationDirectiveWrapsClickableLocalLink(t *testing.T) {
	rendered, err := RenderWithThemeCwd(`:codex-file-citation{path="/repo/src/main.rs"}`, 60, "", "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered, "\x1b]8;id=cite0;file:///repo/src/main.rs\x07") {
		t.Fatalf("citation not wrapped in OSC-8 file hyperlink:\n%q", rendered)
	}
	clean := utils.StripANSI(rendered)
	if !strings.Contains(clean, "src/main.rs") || strings.Contains(clean, "codex-file-citation") {
		t.Fatalf("citation display wrong:\n%s", clean)
	}
}

// Rust #42650 also renders citations in plain-text consumers (the resume
// preview), which show the local path without Markdown or link annotations.
func TestRewriteFileCitationsForPlainTextUsesDisplayPath(t *testing.T) {
	source := `See :codex-file-citation{path="src/report.md"} for details.`
	if got := RewriteFileCitationsForPlainText(source, "/repo"); got != "See src/report.md for details." {
		t.Fatalf("plain-text citation = %q", got)
	}
	if got := RewriteFileCitationsForPlainText(source, ""); got != `See ./src/report.md for details.` {
		t.Fatalf("plain-text citation without cwd = %q", got)
	}
}

func TestRewriteFileCitationsForPlainTextKeepsLiteralRegions(t *testing.T) {
	citation := `:codex-file-citation{path=src/report.md}`
	for _, source := range []string{
		"`" + citation + "`",
		`\` + citation,
		`:unsupported{value="` + citation + `"}`,
	} {
		if got := RewriteFileCitationsForPlainText(source, "/repo"); got != source {
			t.Fatalf("literal citation rewritten: %q -> %q", source, got)
		}
	}
}
