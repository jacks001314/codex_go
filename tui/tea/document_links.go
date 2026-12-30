package tea

import (
	"runtime"
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/markdown"
	mousemsg "codex_go/tui/mousemsg"
)

// Rust parity: codex-rs/tui/src/transcript_view (TerminalHyperlink::document,
// TextLayout::link_at) and markdown_render::local_links::sidebar_file_link
// (#61880). A Markdown link that names a local `.md` / `.markdown` file is a
// document target: an enabled workspace resolves it to the reader instead of
// handing the path to the terminal.
//
// Go paints transcript links as `file://` OSC-8 escapes, so the target is read
// back from the painted row the same way saved-conversation links are. The
// escape stays in the output, which keeps the file link usable from the
// terminal; Ctrl-click, the Go carrier for Rust's modifier-click, prefers the
// in-app preview.

// TranscriptFileOpenRequest describes one local transcript file handoff.
type TranscriptFileOpenRequest struct {
	ThreadID string
	CWD      string
	Path     string
	Action   codextui.TerminalFileLinkAction
}

// TranscriptFileOpenResultMsg carries the handoff result. The caller keeps
// the request and conversation identity so a late result cannot open a file
// after the user clicked another link or switched conversations.
type TranscriptFileOpenResultMsg struct {
	Request  uint64
	ThreadID string
	CWD      string
	Path     string
	Location *markdown.SidebarSourceLocation
	Err      error
}

// regionDocumentLink records one painted local file target on a rendered row.
type regionDocumentLink struct {
	Start           int
	End             int
	Path            string
	Location        *markdown.SidebarSourceLocation
	FileEnvironment *protocol.MessageFileEnvironment
}

// documentLinkRanges maps each painted row to the local transcript file links
// it carries. Rust publishes every non-Reveal local link; source and Markdown
// entries also carry sidebar document metadata.
func documentLinkRanges(section string) map[int][]regionDocumentLink {
	rows := strings.Split(strings.ReplaceAll(section, "\r\n", "\n"), "\n")
	var links map[int][]regionDocumentLink
	for row, line := range rows {
		for _, link := range codextui.OSC8LinksInLine(line) {
			parsed, ok := markdown.LocalTranscriptFileLink(link.Destination)
			if !ok {
				continue
			}
			if links == nil {
				links = map[int][]regionDocumentLink{}
			}
			links[row] = append(links[row], regionDocumentLink{
				Start:    link.Start,
				End:      link.End,
				Path:     parsed.Path,
				Location: parsed.Location,
			})
		}
	}
	return links
}

// filterRegionDocuments keeps only targets whose row survived into the painted
// text, mirroring filterRegionLinks for saved-conversation links.
func filterRegionDocuments(links map[int][]regionDocumentLink, height int) map[int][]regionDocumentLink {
	if len(links) == 0 {
		return nil
	}
	filtered := make(map[int][]regionDocumentLink, len(links))
	for row, entries := range links {
		if row < 0 || row >= height {
			continue
		}
		filtered[row] = entries
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// documentLinkAt resolves the local file target painted under a cell.
func (m *Model) documentLinkAt(x, y int) (regionDocumentLink, bool) {
	if m == nil {
		return regionDocumentLink{}, false
	}
	region, ok := m.transcriptSelectionRegionAt(x, y)
	if !ok {
		return regionDocumentLink{}, false
	}
	for _, link := range region.documents[y-region.y] {
		if x-region.x >= link.Start && x-region.x < link.End {
			return link, true
		}
	}
	return regionDocumentLink{}, false
}

// handleDocumentLinkClick opens a document target in the workspace reader.
// Previews are optional: without a loader the gesture stays with the terminal,
// which still owns the `file://` escape.
func (m *Model) handleDocumentLinkClick(msg mousemsg.MouseMsg) (bool, bubbletea.Cmd) {
	if m == nil || !msg.Ctrl ||
		msg.Action != mousemsg.MouseActionPress ||
		msg.Button != mousemsg.MouseButtonLeft {
		return false, nil
	}
	link, ok := m.documentLinkAt(msg.X, msg.Y)
	if !ok {
		return false, nil
	}
	return m.openDocumentLinkTarget(link)
}

// openDocumentLinkTarget opens one resolved local transcript link. Ctrl-press
// and stationary plain release share this path so routing and delayed desktop
// fallbacks stay identical.
func (m *Model) openDocumentLinkTarget(link regionDocumentLink) (bool, bubbletea.Cmd) {
	if m == nil {
		return false, nil
	}
	// Any new file click supersedes a delayed desktop fallback, including a
	// click that opens directly in the sidebar reader.
	m.documentClickRequest++
	if link.FileEnvironment != nil || m.cloudDocuments {
		if m.onSidebarDocument == nil {
			return false, nil
		}
		return true, m.openSidebarDocumentAtEnvironment(link.Path, -1, link.Location, link.FileEnvironment, "")
	}
	if link.Location == nil && m.onOpenTranscriptFile != nil {
		imagePreview := runtime.GOOS != "windows" && m.transcriptImageProtocol() != ""
		if action, classified := codextui.TerminalFileLinkActionFor(link.Path, imagePreview); classified {
			return true, m.openTranscriptFile(link.Path, action)
		}
	}
	if m.onSidebarDocument == nil {
		return false, nil
	}
	return true, m.openSidebarDocumentAt(link.Path, -1, link.Location)
}

// openTranscriptFile starts the file handoff and falls back to the sidebar
// reader when the desktop action fails, matching Rust open_transcript_link.
func (m *Model) openTranscriptFile(path string, action codextui.TerminalFileLinkAction) bubbletea.Cmd {
	if m == nil || m.onOpenTranscriptFile == nil {
		return nil
	}
	opener := m.onOpenTranscriptFile
	threadID := m.currentThreadID()
	cwd := strings.TrimSpace(m.sessionCWD)
	m.documentClickRequest++
	request := m.documentClickRequest
	return func() bubbletea.Msg {
		err := opener(TranscriptFileOpenRequest{
			ThreadID: threadID,
			CWD:      cwd,
			Path:     path,
			Action:   action,
		})
		return TranscriptFileOpenResultMsg{
			Request:  request,
			ThreadID: threadID,
			CWD:      cwd,
			Path:     path,
			Err:      err,
		}
	}
}

func (m *Model) applyTranscriptFileOpenResult(msg TranscriptFileOpenResultMsg) bubbletea.Cmd {
	if m == nil || msg.Request == 0 || msg.Request != m.documentClickRequest {
		return nil
	}
	if msg.ThreadID != "" && msg.ThreadID != m.currentThreadID() {
		return nil
	}
	if msg.CWD != strings.TrimSpace(m.sessionCWD) {
		return nil
	}
	if msg.Err == nil {
		return nil
	}
	if m.onSidebarDocument == nil {
		m.notice = "Could not open file: " + msg.Err.Error()
		return nil
	}
	return m.openSidebarDocumentAt(msg.Path, -1, msg.Location)
}
