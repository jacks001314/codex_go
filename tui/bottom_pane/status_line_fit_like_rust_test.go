package bottompane

import (
	"strings"
	"testing"

	"codex_go/tui"
)

func statusLineForFit(items ...StatusLineSegment) StatusLine {
	line, ok := StatusLineFromSegments(items, true)
	if !ok {
		panic("empty status line")
	}
	return line
}

// TestStatusLineFitKeepsEllipsisOutsideHrefLikeRust mirrors Rust #57883: the
// footer fits the status line to the width beside right-hand indicators while
// keeping the ellipsis outside the hyperlink and clipping the link to the
// visible prefix.
func TestStatusLineFitKeepsEllipsisOutsideHrefLikeRust(t *testing.T) {
	line := statusLineForFit(
		StatusLineSegment{Item: StatusLineModelName, Text: "ｶﾞ"},
		StatusLineSegment{Item: StatusLinePullRequestNumber, Text: "PR #42"},
	)
	text, links := line.FitToWidth(8, "https://example.com/pr/42")
	if !strings.HasSuffix(text, "…") {
		t.Fatalf("fitted text lacks ellipsis: %q", text)
	}
	if tui.DisplayWidth(text) > 8 {
		t.Fatalf("fitted width = %d", tui.DisplayWidth(text))
	}
	if len(links) != 1 {
		t.Fatalf("links = %#v", links)
	}
	if links[0].End > tui.DisplayWidth(strings.TrimSuffix(text, "…")) {
		t.Fatalf("link %#v reaches into the ellipsis (%q)", links[0], text)
	}
	if links[0].Destination != "https://example.com/pr/42" {
		t.Fatalf("destination = %q", links[0].Destination)
	}
}

// TestStatusLineFitHandlesArabicPrefixLikeRust covers a right-to-left prefix
// whose grapheme width differs from a naive rune count.
func TestStatusLineFitHandlesArabicPrefixLikeRust(t *testing.T) {
	line := statusLineForFit(
		StatusLineSegment{Item: StatusLineStatus, Text: "لا"},
		StatusLineSegment{Item: StatusLinePullRequestNumber, Text: "PR #42"},
	)
	text, links := line.FitToWidth(8, "https://example.com/pr/42")
	if tui.DisplayWidth(text) > 8 {
		t.Fatalf("fitted width = %d for %q", tui.DisplayWidth(text), text)
	}
	if len(links) != 1 {
		t.Fatalf("links = %#v", links)
	}
	visible := tui.DisplayWidth(strings.TrimSuffix(text, "…"))
	if links[0].End > visible {
		t.Fatalf("link %#v reaches into the ellipsis (%q)", links[0], text)
	}
	if links[0].Start >= links[0].End {
		t.Fatalf("link clipped to nothing: %#v", links[0])
	}
}

// TestStatusLineFitKeepsUnlinkedLineUnchangedLikeRust: without a safe URL the
// status line has no hyperlink and keeps its full text when it fits.
func TestStatusLineFitKeepsUnlinkedLineUnchangedLikeRust(t *testing.T) {
	line := statusLineForFit(
		StatusLineSegment{Item: StatusLineModelName, Text: "gpt-5"},
		StatusLineSegment{Item: StatusLinePullRequestNumber, Text: "PR #7"},
	)
	text, links := line.FitToWidth(80, "")
	if text != "gpt-5 · PR #7" || len(links) != 0 {
		t.Fatalf("unlinked fit = %q %#v", text, links)
	}
	if text, links := line.FitToWidth(80, "file:///tmp/x"); text != "gpt-5 · PR #7" || len(links) != 0 {
		t.Fatalf("unsafe url fit = %q %#v", text, links)
	}
}

// TestStatusLineOneRowTruncatesLogicalLineLikeRust covers Rust's native
// one-row viewport: wrapping is disabled and the original line is fitted at
// the right edge instead of keeping the first wrapped row.
func TestStatusLineOneRowTruncatesLogicalLineLikeRust(t *testing.T) {
	status := "GPT-5.6-Sol medium · D:\\qax\\reagent\\dev\\codex_go"
	rows := WrapStyledStatusRows(status, 46, 1)
	if len(rows) != 1 {
		t.Fatalf("rows = %#v, want one fitted row", rows)
	}
	if got := tui.DisplayWidth(rows[0]); got != 46 {
		t.Fatalf("row width = %d, want 46: %q", got, rows[0])
	}
	if !strings.Contains(rows[0], "D:\\qax") || !strings.HasSuffix(rows[0], "…") {
		t.Fatalf("one-row status = %q, want path prefix and ellipsis", rows[0])
	}
}

// TestStatusLineEllipsisKeepsForegroundLikeRust covers Rust's cell painting:
// the truncation marker belongs to the final path span and keeps its colour.
func TestStatusLineEllipsisKeepsForegroundLikeRust(t *testing.T) {
	const pathColor = "\x1b[38;2;170;223;167m"
	status := pathColor + "D:\\qax\\reagent\\dev\\codex_go\\very-long-workspace" + "\x1b[0m"
	rows := WrapStyledStatusRows(status, 24, 1)
	if len(rows) != 1 {
		t.Fatalf("rows = %#v, want one fitted row", rows)
	}
	if !strings.Contains(rows[0], "\u2026\x1b[0m") {
		t.Fatalf("ellipsis escaped the path foreground: %q", rows[0])
	}
}

// TestStatusLineMultiRowBreaksAfterWindowsDriveLikeRust covers Rust's Unicode
// line opportunity after a drive colon in an owned multi-row status surface.
func TestStatusLineMultiRowBreaksAfterWindowsDriveLikeRust(t *testing.T) {
	status := "GPT-5.6-Sol medium · D:\\qax\\reagent\\dev\\codex_go\\a-very-long-workspace"
	rows := WrapStyledStatusRows(status, 46, 3)
	if len(rows) != 3 {
		t.Fatalf("rows = %#v, want three visible rows", rows)
	}
	if rows[0] != "GPT-5.6-Sol medium · D:" {
		t.Fatalf("first row = %q, want drive prefix on the model row", rows[0])
	}
	if !strings.HasPrefix(rows[1], "\\qax") {
		t.Fatalf("second row = %q, want path continuation", rows[1])
	}
}
