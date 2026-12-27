package tui

import (
	"strings"

	"github.com/google/uuid"
)

// Rust parity: codex-rs/tui/src/thread_links.rs (#62332).
//
// Markdown links to a saved conversation on the current app server are handled
// inside the TUI. They must never reach the terminal as OSC 8 links, because a
// terminal hands those to the desktop app instead of switching the conversation
// in place. The escape is kept in the painted frame so the app can hit-test the
// label, and stripped again on the way to the terminal.

// CodexThreadLinkPrefix is the destination prefix of a saved-conversation link.
const CodexThreadLinkPrefix = "codex://threads/"

// ThreadIDFromLink returns the canonical thread id of a `codex://threads/<id>`
// destination. Only an exact, canonical link is navigable: a web URL that
// merely ends in a thread id, a link with an extra path segment, query, or
// fragment, or a non-canonical id all resolve to false.
func ThreadIDFromLink(destination string) (string, bool) {
	id, ok := strings.CutPrefix(destination, CodexThreadLinkPrefix)
	if !ok {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return "", false
	}
	canonical := parsed.String()
	if canonical != id {
		return "", false
	}
	return canonical, true
}

// ThreadLinkDestination builds the destination of a saved-conversation link.
func ThreadLinkDestination(threadID string) string {
	return CodexThreadLinkPrefix + strings.TrimSpace(threadID)
}

// MarkdownDestination reports the app-side destination of a Markdown link.
// Saved-conversation links keep their own scheme, while terminal links stay
// restricted to safe web URLs (Rust markdown_destination).
func MarkdownDestination(destination string) (string, bool) {
	if threadID, ok := ThreadIDFromLink(destination); ok {
		return ThreadLinkDestination(threadID), true
	}
	return WebDestination(destination)
}

// StripThreadLinkHyperlinks removes OSC 8 sequences that point at a saved
// conversation while keeping the visible label. Frame output goes through this
// so the terminal never launches the desktop app for a link the TUI handled.
func StripThreadLinkHyperlinks(text string) string {
	if !strings.Contains(text, CodexThreadLinkPrefix) {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	stripOpened := false
	for index := 0; index < len(text); {
		if strings.HasPrefix(text[index:], "\x1b]8;") {
			next, _, uri, ok := parseOSC8Sequence(text, index)
			if !ok {
				out.WriteString(text[index:])
				break
			}
			if uri == "" {
				if stripOpened {
					stripOpened = false
				} else {
					out.WriteString(text[index:next])
				}
				index = next
				continue
			}
			wasStripping := stripOpened
			_, isThreadLink := ThreadIDFromLink(uri)
			if isThreadLink {
				stripOpened = true
				index = next
				continue
			}
			if wasStripping {
				stripOpened = false
			}
			out.WriteString(text[index:next])
			index = next
			continue
		}
		out.WriteByte(text[index])
		index++
	}
	return out.String()
}
