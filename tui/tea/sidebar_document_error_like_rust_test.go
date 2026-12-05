package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
)

// Rust #62362: a failed preview names the file and its directory, classifies
// missing files and permission errors, and keeps other failures' detail.
func TestSidebarDocumentOpenErrorNamesPathLikeRust(t *testing.T) {
	view := SidebarDocumentView{
		Path: "/workspace/docs/notes.md",
		Err:  "open /workspace/docs/notes.md: no such file or directory",
	}
	tab := &sidebarDocumentTab{Path: view.Path, View: view}
	plain := ansi.Strip(strings.Join(sidebarDocumentOpenErrorLines(tab, view, 60), "\n"))
	for _, want := range []string{"File not found", "notes.md", "in /workspace/docs/", "This file may have moved since the link was added."} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing-file preview = %q, want %q", plain, want)
		}
	}

	view.Err = "fs/readFile: Permission denied"
	plain = ansi.Strip(strings.Join(sidebarDocumentOpenErrorLines(tab, view, 60), "\n"))
	for _, want := range []string{"Permission denied", "notes.md", "Check your read access, then reopen the link."} {
		if !strings.Contains(plain, want) {
			t.Fatalf("permission preview = %q, want %q", plain, want)
		}
	}

	view.Err = "Connection changed. Reopen this file to try again."
	plain = ansi.Strip(strings.Join(sidebarDocumentOpenErrorLines(tab, view, 60), "\n"))
	if !strings.Contains(plain, "Could not open file") || !strings.Contains(plain, view.Err) {
		t.Fatalf("other failure preview = %q, want the retained detail", plain)
	}
}

// The attempted path stays readable in a narrow pane: the filename and the
// directory wrap instead of being truncated by the pane width.
func TestSidebarDocumentOpenErrorWrapsNarrowPaneLikeRust(t *testing.T) {
	view := SidebarDocumentView{
		Path: "/workspace/some/deeply/nested/directory/notes-with-a-long-name.md",
		Err:  "The system cannot find the file specified.",
	}
	tab := &sidebarDocumentTab{Path: view.Path, View: view}
	const width = 14
	lines := sidebarDocumentOpenErrorLines(tab, view, width)
	if len(lines) < 4 {
		t.Fatalf("narrow preview lines = %d, want the wrapped path", len(lines))
	}
	plain := make([]string, len(lines))
	for index, line := range lines {
		plain[index] = ansi.Strip(line)
		if got := codextui.DisplayWidth(plain[index]); got > width {
			t.Fatalf("line %q width = %d, want <= %d", plain[index], got, width)
		}
	}
	joined := strings.Join(plain, "\n")
	// The long filename and the directory both wrap instead of losing their
	// tails; the fragments below prove every part reaches the pane.
	for _, want := range []string{"File not found", "notes-with-a-l", "ong-name.md", "in /workspace/", "This file may"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("narrow preview = %q, want %q", joined, want)
		}
	}
}

func TestSidebarDocumentPreviewUnavailableMessagesLikeRust(t *testing.T) {
	tab := &sidebarDocumentTab{Path: "/archive/example.zip"}
	for _, test := range []struct {
		err     string
		heading string
		hint    string
	}{
		{err: "Not a UTF-8 text file", heading: "No preview available for this file"},
		{err: "Not a text file", heading: "No preview available for this file"},
		{err: "File previews on Windows hosts are unavailable", heading: "Preview unavailable on Windows"},
		{err: "file is too large to read: limit is 999 bytes", heading: "File too large to preview", hint: "limit is 999 bytes"},
		{err: "This 256.0 MiB file is too large to preview.", heading: "File too large to preview", hint: "256.0 MiB"},
	} {
		plain := ansi.Strip(strings.Join(sidebarDocumentOpenErrorLines(tab, SidebarDocumentView{Err: test.err}, 24), "\n"))
		flattened := strings.Join(strings.Fields(plain), " ")
		if !strings.Contains(flattened, test.heading) {
			t.Fatalf("%q preview missing heading %q:\n%s", test.err, test.heading, plain)
		}
		if test.hint != "" && !strings.Contains(plain, test.hint) {
			t.Fatalf("%q preview missing hint %q:\n%s", test.err, test.hint, plain)
		}
		if test.hint == "" && strings.HasSuffix(plain, "\n") {
			t.Fatalf("%q preview retained an empty hint row: %q", test.err, plain)
		}
	}
}
