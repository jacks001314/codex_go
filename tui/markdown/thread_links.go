package markdown

import (
	"strings"

	codextui "codex_go/tui"
)

// Rust parity: codex-rs/tui/src/thread_links.rs and markdown_render.rs
// markdown_destination (#62332). A Markdown link to a saved conversation
// renders as a label the TUI can activate. The OSC 8 escape carries the
// destination for app hit-testing and is stripped before the terminal frame.

type threadFileLink struct {
	Label        string
	ThreadID     string
	OccurrenceID string
}

func threadLinkText(threadID string, text string) string {
	return "\x1b]8;;" + codextui.ThreadLinkDestination(threadID) + "\x07" + text + "\x1b]8;;\x07"
}

// annotateThreadLinkLabels is retained for legacy callers. Modern rendering
// injects occurrence-tagged OSC 8 links before Glamour layout, so labels that
// already carry an occurrence are skipped to avoid nested hyperlinks.
func annotateThreadLinkLabels(rendered string, links []threadFileLink) string {
	if len(links) == 0 {
		return rendered
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for index, line := range lines {
		for _, link := range links {
			if link.OccurrenceID != "" || strings.Contains(line, "id="+link.OccurrenceID+";") {
				continue
			}
			needle := link.Label
			if strings.TrimSpace(needle) == "" {
				needle = codextui.ThreadLinkDestination(link.ThreadID)
			}
			if needle == "" || !strings.Contains(line, needle) {
				continue
			}
			line = strings.ReplaceAll(line, needle, threadLinkText(link.ThreadID, needle))
		}
		lines[index] = line
	}
	return strings.Join(lines, "\n")
}
