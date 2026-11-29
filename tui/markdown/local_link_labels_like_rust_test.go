package markdown

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/utils"
)

func localLinkLabelRenderedText(t *testing.T, source string, cwd string) string {
	t.Helper()
	rendered, err := RenderWithThemeCwd(source, 120, "", cwd)
	if err != nil {
		t.Fatalf("RenderWithThemeCwd(%q, %q) error = %v", source, cwd, err)
	}
	return utils.StripANSI(rendered)
}

// TestLocalFileLinkPreservesLabelsLikeRust covers Rust #50695 ("Preserve local
// Markdown link labels in the TUI",
// codex-rs/tui/src/markdown_render.rs / markdown_render/local_links.rs): a local
// link renders its non-blank label next to the formatted destination as
// "label (target)", including in tables, while an empty or whitespace-only label
// renders the destination alone.
//
// Rust counterparts: `file_link_preserves_label_and_decodes_fallback_destination`,
// `file_link_preserves_path_labels_and_formats_destinations` and
// `file_link_preserves_directory_labels_and_destinations`
// (codex-rs/tui/src/markdown_render_tests.rs).
func TestLocalFileLinkPreservesLabelsLikeRust(t *testing.T) {
	cases := []struct {
		name string
		cwd  string
		link string
		want string
	}{
		{
			name: "path-like label is preserved verbatim beside the formatted destination",
			cwd:  "/Users/example/code/codex",
			link: "[/Users/example/code/codex/codex-rs/tui/src/My%20File.rs](/Users/example/code/codex/codex-rs/tui/src/My%20File.rs)",
			want: "/Users/example/code/codex/codex-rs/tui/src/My%20File.rs (codex-rs/tui/src/My File.rs)",
		},
		{
			name: "empty label shows only the destination",
			cwd:  "/repo",
			link: "[](/repo/src/lib.rs)",
			want: "src/lib.rs",
		},
		{
			name: "whitespace-only label shows only the destination",
			cwd:  "/repo",
			link: "[   ](/repo/src/lib.rs)",
			want: "src/lib.rs",
		},
		{
			name: "line-number label keeps the destination suffix",
			cwd:  "/Users/example/code/codex",
			link: "[markdown_render.rs](/Users/example/code/codex/codex-rs/tui/src/markdown_render.rs:74)",
			want: "markdown_render.rs (codex-rs/tui/src/markdown_render.rs:74)",
		},
		{
			name: "directory labels keep their trailing separator",
			cwd:  "/repo",
			link: "[dir/](./dir)",
			want: "dir/ (./dir)",
		},
		{
			name: "relative destination stays relative",
			cwd:  "/repo",
			link: "[src/lib.rs](./src/lib.rs)",
			want: "src/lib.rs (./src/lib.rs)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.TrimSpace(localLinkLabelRenderedText(t, tc.link, tc.cwd))
			// The destination is rendered as a code span, so strip the backticks
			// the plain-text extraction keeps.
			got = strings.ReplaceAll(got, "`", "")
			if got != tc.want {
				t.Fatalf("rendered local link = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLocalFileLinkLabelsInTableLikeRust pins the table-cell form of Rust #50695:
// the label and its formatted destination are appended into the active cell, so
// a table row keeps "label (target)" instead of collapsing to the destination.
func TestLocalFileLinkLabelsInTableLikeRust(t *testing.T) {
	source := "| File |\n|---|\n| [a](./src/a.rs) |\n| [b](/repo/src/b.go) |"
	got := utils.StripANSI(mustRenderCwd(t, source, "/repo"))
	for _, want := range []string{"a (./src/a.rs)", "b (src/b.go)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("table cell missing %q:\n%s", want, got)
		}
	}
}

// TestLocalFileLinkMalformedFileURLFallsBackToDestinationLikeRust pins Rust
// #50695's fallback: when the local file URL cannot be parsed the renderer shows
// the original destination instead of dropping the link. Rust counterpart: the
// `file://[` case of `file_citation_paths_preserve_markdown_significant_characters`
// (codex-rs/tui/src/markdown_render/file_citations_tests.rs).
func TestLocalFileLinkMalformedFileURLFallsBackToDestinationLikeRust(t *testing.T) {
	got := strings.TrimSpace(localLinkLabelRenderedText(t, "[label](file://[)", "/repo"))
	got = strings.ReplaceAll(got, "`", "")
	if got != "label (file://[)" {
		t.Fatalf("malformed local file URL rendered as %q, want %q", got, "label (file://[)")
	}
	citation := strings.TrimSpace(localLinkLabelRenderedText(t, `:codex-file-citation{path="file://["}`, "/repo"))
	if citation != "file://[" {
		t.Fatalf("malformed file citation rendered as %q, want %q", citation, "file://[")
	}
}

// TestMatchingFileLinkLabelsRenderOnceLikeRust covers Rust #64230: a local
// file link whose rendered label is identical to its displayed destination
// uses that label as the target instead of repeating the same path in
// parentheses. A differing label still keeps the destination visible so line
// and column anchors are not lost.
func TestMatchingFileLinkLabelsRenderOnceLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "bare relative path", source: "[docs/guide.md](docs/guide.md)", want: "docs/guide.md"},
		{name: "matching source range", source: "[source.rs:2-4](source.rs:2-4)", want: "source.rs:2-4"},
		{name: "anchor differs from label", source: "[guide.md](guide.md#L12)", want: "guide.md (guide.md#L12)"},
		{name: "descriptive label", source: "[report](guide.md#L12)", want: "report (guide.md#L12)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered := mustRenderCwd(t, tc.source, "/repo")
			got := strings.TrimSpace(codextui.StripOSC8(utils.StripANSI(rendered)))
			if got != tc.want {
				t.Fatalf("rendered local link = %q, want %q\nraw: %q", got, tc.want, rendered)
			}
		})
	}
}

// TestMatchingFormattedFileLinkLabelKeepsFormattingAndTargetLikeRust pins the
// other half of Rust #64230: inline formatting remains authored while one
// hyperlink spans the complete visible label.
func TestMatchingFormattedFileLinkLabelKeepsFormattingAndTargetLikeRust(t *testing.T) {
	rendered := mustRenderCwd(t, "[`guide`.md](guide.md)", "/repo")
	visible := strings.TrimSpace(codextui.StripOSC8(utils.StripANSI(rendered)))
	if visible != "guide.md" {
		t.Fatalf("visible text = %q, want %q\nraw: %q", visible, "guide.md", rendered)
	}
	if !strings.Contains(rendered, "\x1b[") {
		t.Fatalf("formatted label lost its inline style: %q", rendered)
	}
	links := codextui.OSC8LinksInLine(rendered)
	if len(links) != 1 || links[0].Start != 0 || links[0].End != len("guide.md") || links[0].Destination != "file:///repo/guide.md" {
		t.Fatalf("formatted label links = %#v", links)
	}
}

// TestMatchingFormattedFileLinkInNarrowTableLikeRust exercises the table-cell
// path from Rust's narrow_table_record_labels_keep_local_file_targets test.
func TestMatchingFormattedFileLinkInNarrowTableLikeRust(t *testing.T) {
	source := "| [./**guide**.md](./guide.md) | A | B | C | D | E | F | G |\n" +
		"| --- | --- | --- | --- | --- | --- | --- | --- |\n" +
		"| 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 |"
	for _, width := range []int{20, 50} {
		rendered, err := RenderWithThemeCwd(source, width, "", "/repo")
		if err != nil {
			t.Fatalf("width %d: render: %v", width, err)
		}
		visible := codextui.StripOSC8(utils.StripANSI(rendered))
		if strings.Count(visible, "./guide.md") != 1 {
			t.Fatalf("width %d: matching path count = %d, want 1\n%s", width, strings.Count(visible, "./guide.md"), visible)
		}
		links := codextui.OSC8LinksInLine(rendered)
		if len(links) != 1 || links[0].End-links[0].Start != len("./guide.md") {
			t.Fatalf("width %d: table links = %#v", width, links)
		}
	}
}

// TestMultilineFileLinkLabelKeepsAuthoredBreakLikeRust guards Rust #64230's
// non-matching multiline-label path: the authored hard break remains, and the
// destination is still appended after the final label row.
func TestMultilineFileLinkLabelKeepsAuthoredBreakLikeRust(t *testing.T) {
	rendered := mustRenderCwd(t, "[first\\\nsecond](guide.md)", "/repo")
	var lines []string
	for _, line := range strings.Split(codextui.StripOSC8(utils.StripANSI(rendered)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if got, want := strings.Join(lines, "\n"), "first\nsecond (guide.md)"; got != want {
		t.Fatalf("multiline local link = %q, want %q\nraw: %q", got, want, rendered)
	}
}

func mustRenderCwd(t *testing.T, source string, cwd string) string {
	t.Helper()
	rendered, err := RenderWithThemeCwd(source, 120, "", cwd)
	if err != nil {
		t.Fatalf("RenderWithThemeCwd error = %v", err)
	}
	return rendered
}
