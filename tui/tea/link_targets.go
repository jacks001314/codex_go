package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/markdown"
	mousemsg "codex_go/tui/mousemsg"
)

// regionWebLink records one painted HTTP(S) link occurrence in a region row.
// The visible text has OSC 8 escapes stripped, so the hit test uses ranges
// parsed from the raw painted section.
type regionWebLink struct {
	Start       int
	End         int
	Destination string
}

// regionLinkTarget is the stable identity of one link under a transcript cell.
// All fields are comparable so release can verify the target did not change
// between press and release, matching Rust TranscriptView::reader_link_at.
type regionLinkTarget struct {
	kind     regionLinkKind
	threadID string
	path     string
	line     int
	column   int
	hasLoc   bool
	url      string
	envID    string
	envCWD   string
	envRoots string
	hasEnv   bool
}

type regionLinkKind uint8

const (
	regionLinkNone regionLinkKind = iota
	regionLinkThread
	regionLinkDocument
	regionLinkWeb
)

func webLinkRanges(section string) map[int][]regionWebLink {
	rows := strings.Split(strings.ReplaceAll(section, "\r\n", "\n"), "\n")
	var links map[int][]regionWebLink
	for row, line := range rows {
		for _, link := range codextui.TerminalLinksInLine(line) {
			destination, ok := codextui.WebDestination(link.Destination)
			if !ok {
				continue
			}
			if links == nil {
				links = map[int][]regionWebLink{}
			}
			links[row] = append(links[row], regionWebLink{
				Start:       link.Start,
				End:         link.End,
				Destination: destination,
			})
		}
	}
	return links
}

func filterRegionWebLinks(links map[int][]regionWebLink, height int) map[int][]regionWebLink {
	if len(links) == 0 {
		return nil
	}
	filtered := make(map[int][]regionWebLink, len(links))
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

func regionThreadTarget(threadID string) regionLinkTarget {
	return regionLinkTarget{kind: regionLinkThread, threadID: threadID}
}

func regionDocumentTarget(link regionDocumentLink) regionLinkTarget {
	target := regionLinkTarget{kind: regionLinkDocument, path: link.Path}
	if link.FileEnvironment != nil {
		target.hasEnv = true
		target.envID = link.FileEnvironment.EnvironmentID
		if link.FileEnvironment.CWD != nil {
			target.envCWD = *link.FileEnvironment.CWD
		}
		target.envRoots = strings.Join(link.FileEnvironment.WorkspaceRoots, "\x00")
	}
	if link.Location != nil {
		target.line = link.Location.Line
		target.column = link.Location.Column
		target.hasLoc = true
	}
	return target
}

func splitEnvironmentRoots(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, "\x00")
}

func regionWebTarget(destination string) regionLinkTarget {
	return regionLinkTarget{kind: regionLinkWeb, url: destination}
}

func (t regionLinkTarget) valid() bool {
	return t.kind != regionLinkNone
}

func transcriptLinkTargetAt(region transcriptMouseSelectionRegion, column, row int) regionLinkTarget {
	if threadID, ok := threadLinkInRanges(region.links, column, row); ok {
		return regionThreadTarget(threadID)
	}
	for _, link := range region.documents[row] {
		if column >= link.Start && column < link.End {
			return regionDocumentTarget(link)
		}
	}
	for _, link := range region.webs[row] {
		if column >= link.Start && column < link.End {
			return regionWebTarget(link.Destination)
		}
	}
	return regionLinkTarget{}
}

func renderedLinkTargetAt(region renderedRegion, column, row int) regionLinkTarget {
	if threadID, ok := threadLinkInRanges(region.links, column, row); ok {
		return regionThreadTarget(threadID)
	}
	for _, link := range region.documents[row] {
		if column >= link.Start && column < link.End {
			return regionDocumentTarget(link)
		}
	}
	for _, link := range region.webs[row] {
		if column >= link.Start && column < link.End {
			return regionWebTarget(link.Destination)
		}
	}
	return regionLinkTarget{}
}

func (m *Model) transcriptLinkTargetAt(x, y int) (regionLinkTarget, bool) {
	region, ok := m.transcriptSelectionRegionAt(x, y)
	if !ok {
		return regionLinkTarget{}, false
	}
	target := transcriptLinkTargetAt(region, x-region.x, y-region.y)
	return target, target.valid()
}

func (m *Model) renderedLinkTargetAt(x, y int) (regionLinkTarget, bool) {
	region, ok := m.renderedSelectionRegionAt(x, y)
	if !ok {
		return regionLinkTarget{}, false
	}
	target := renderedLinkTargetAt(region, x-region.x, y-region.y)
	return target, target.valid()
}

// linkTargetAt resolves a thread, document, or web link painted under a cell.
// Side-pane thread links win first, matching the existing Ctrl-click path.
func (m *Model) linkTargetAt(x, y int) regionLinkTarget {
	if m == nil {
		return regionLinkTarget{}
	}
	if threadID, ok := m.sidePaneThreadLinkAt(x, y); ok {
		return regionThreadTarget(threadID)
	}
	if target, ok := m.transcriptLinkTargetAt(x, y); ok {
		return target
	}
	if target, ok := m.renderedLinkTargetAt(x, y); ok {
		return target
	}
	return regionLinkTarget{}
}

// handleWebLinkClick opens an HTTP(S) link immediately on Ctrl-press, the Go
// carrier for Rust's modified-click behavior (#46884). Thread and document
// links keep their dedicated immediate handlers.
func (m *Model) handleWebLinkClick(msg mousemsg.MouseMsg) (bool, bubbletea.Cmd) {
	if m == nil || !msg.Ctrl || msg.Action != mousemsg.MouseActionPress ||
		msg.Button != mousemsg.MouseButtonLeft {
		return false, nil
	}
	target := m.linkTargetAt(msg.X, msg.Y)
	if target.kind != regionLinkWeb {
		return false, nil
	}
	return m.openRegionLinkTarget(target)
}

func (m *Model) openRegionLinkTarget(target regionLinkTarget) (bool, bubbletea.Cmd) {
	if m == nil || !target.valid() {
		return false, nil
	}
	switch target.kind {
	case regionLinkThread:
		return true, m.openThreadLink(target.threadID)
	case regionLinkDocument:
		link := regionDocumentLink{Path: target.path}
		if target.hasEnv {
			environment := &protocol.MessageFileEnvironment{EnvironmentID: target.envID, WorkspaceRoots: splitEnvironmentRoots(target.envRoots)}
			if target.envCWD != "" {
				cwd := target.envCWD
				environment.CWD = &cwd
			}
			link.FileEnvironment = environment
		}
		if target.hasLoc {
			link.Location = &markdown.SidebarSourceLocation{Line: target.line, Column: target.column}
		}
		return m.openDocumentLinkTarget(link)
	case regionLinkWeb:
		opener := m.onOpenURL
		if opener == nil {
			return false, nil
		}
		destination := target.url
		return true, func() bubbletea.Msg {
			return OpenURLResultMsg{URL: destination, Err: opener(destination)}
		}
	default:
		return false, nil
	}
}
