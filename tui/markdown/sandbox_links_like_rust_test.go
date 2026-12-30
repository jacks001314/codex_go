package markdown

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
)

// Rust #70212: sandbox: links are documents only in the Cloud reader.
func TestSandboxLinksAreDocumentsOnlyInCloudReaderLikeRust(t *testing.T) {
	source := "[Full review guide](sandbox:/workspace/stack/shortcut-review.md) · [Unsent review request](sandbox:/workspace/stack/review-request.txt)"
	for _, mode := range []DocumentLinks{DocumentLinksDisabled, DocumentLinksLocal} {
		var rendered string
		WithDocumentLinks(mode, func() {
			rendered, _ = Render(source, 80)
		})
		if strings.Contains(rendered, "\x1b]8;") {
			t.Fatalf("mode %d painted sandbox link as hyperlink: %q", mode, rendered)
		}
		if !strings.Contains(rendered, "sandbox:/workspace/") {
			t.Fatalf("mode %d dropped source text: %q", mode, rendered)
		}
	}
	var rendered string
	WithDocumentLinks(DocumentLinksCloud, func() {
		rendered, _ = Render(source, 80)
		if images := LocalMarkdownImages("![x](sandbox:/workspace/photo.png)", t.TempDir()); len(images) != 0 {
			t.Fatalf("cloud sandbox image resolved as local: %#v", images)
		}
	})
	seen := map[string]bool{}
	for _, link := range codextui.OSC8LinksInLine(rendered) {
		seen[link.Destination] = true
	}
	if len(seen) != 2 || !seen["file:///workspace/stack/shortcut-review.md"] || !seen["file:///workspace/stack/review-request.txt"] {
		t.Fatalf("documents = %#v rendered=%q", seen, rendered)
	}
	for _, invalid := range []string{
		"sandbox:relative",
		"sandbox://host/file",
		"sandbox:/%2Fhost/file",
		"sandbox:/workspace/a%5Cb.md",
		"sandbox:/file?query",
		"sandbox:/x%00",
	} {
		WithDocumentLinks(DocumentLinksCloud, func() {
			if link, ok := SidebarFileLinkForDestination(invalid); ok {
				t.Fatalf("invalid sandbox %q accepted as %#v", invalid, link)
			}
		})
	}
}
