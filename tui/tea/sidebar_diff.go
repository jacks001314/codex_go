package tea

import (
	"strconv"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"
)

const sidebarDiffLinesPerChunk = 128

type sidebarDiffChunk struct {
	text  string
	lines int
}

type sidebarDiffChunkCache struct {
	index int
	lines []string
}

// openSidebarDiff synchronously opens or refreshes the synthetic Diff reader.
// It returns false when the split cannot be painted, leaving /diff on its pager
// fallback.
func (m *Model) openSidebarDiff(requestID uint64, threadID, cwd string) bool {
	if m == nil || m.State == nil || !m.sideWorkspaceEnabled() ||
		m.transcriptUnavailableForPanes() || m.overlay != nil || m.modal != nil ||
		m.appServerDisconnected || m.reviewState.IsReviewMode || m.externalWriterView() {
		return false
	}
	_, areaWidth := m.workspaceChatArea()
	if _, _, ok := sideWorkspaceWidthsForPercent(areaWidth, m.sideWidthPercentValue(), m.sideExactWidth); !ok {
		return false
	}
	parent := m.sidebarParentThreadID()
	if parent == "" {
		return false
	}
	var tab *sidebarDocumentTab
	for _, candidate := range m.sidebarDocumentsFor(parent) {
		if candidate != nil && candidate.Diff {
			tab = candidate
			break
		}
	}
	if tab == nil {
		m.sidebarDocumentCounter++
		tab = &sidebarDocumentTab{
			ID:        "diff-" + strconv.FormatUint(m.sidebarDocumentCounter, 10),
			Parent:    parent,
			Source:    threadID,
			Path:      cwd,
			Link:      -1,
			HoverLink: -1,
			Loading:   true,
			Started:   time.Now(),
			Diff:      true,
		}
		m.sidebarDocuments[parent] = append(m.sidebarDocuments[parent], tab)
	} else {
		if tab.DiffThread != threadID || tab.DiffCWD != cwd {
			// A cwd/thread switch replaces the source. Never retain a patch from
			// another workspace while the new repository is loading.
			tab.View = SidebarDocumentView{}
			tab.diffChunks = nil
			tab.diffLines = 0
			tab.diffCache = sidebarDiffChunkCache{index: -1}
			tab.Scroll = 0
			tab.readScroll = 0
			tab.DiffPinnedBottom = false
			tab.Loading = true
			tab.Started = time.Now()
		} else {
			// Refresh retains the previous reader state and position while Git runs.
			// The painted footer may reserve fewer rows than the generic scrolling
			// estimate, so treat a one-row difference as the reader's bottom edge.
			tab.DiffPinnedBottom = tab.Scroll+1 >= m.sidebarDocumentMaxScroll(tab)
			tab.Loading = tab.diffLines == 0
			if tab.Loading {
				tab.Started = time.Now()
			}
		}
	}
	tab.DiffPending = requestID
	tab.DiffThread = threadID
	tab.DiffCWD = cwd
	tab.Source = threadID
	tab.Path = cwd
	m.sideZoomed = false
	m.sidebarChooserOpen = true
	m.sidebarChooserParent = parent
	m.sidebarDocumentActive = tab.ID
	m.sidebarChooserFocused = true
	m.sidebarTabHover = -1
	m.sidebarAddHover = false
	m.notice = ""
	m.refreshTranscript()
	return true
}

func (m *Model) applySidebarDiffResult(msg DiffResultMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	for parent, tabs := range m.sidebarDocuments {
		for _, tab := range tabs {
			if tab == nil || !tab.Diff || tab.DiffPending != msg.RequestID {
				continue
			}
			// A backend/session move invalidates the reader instead of painting a
			// patch for another thread or working directory.
			if (msg.ThreadID != "" && (msg.ThreadID != tab.DiffThread || msg.ThreadID != m.currentThreadID())) ||
				(msg.CWD != "" && (msg.CWD != tab.DiffCWD || msg.CWD != strings.TrimSpace(m.sessionCWD))) {
				m.removeSidebarDocumentFromParent(parent, tab.ID)
				if m.pendingDiffRequestID == msg.RequestID {
					m.pendingDiffRequestID = 0
				}
				return nil
			}
			text := strings.TrimRight(msg.Text, "\r\n")
			switch {
			case msg.Err != nil:
				text = "Failed to compute diff: " + msg.Err.Error()
			case !msg.IsGitRepo:
				text = "`/diff` — _not inside a git repository_"
			case strings.TrimSpace(text) == "":
				text = "No changes detected."
			}
			tab.DiffPending = 0
			tab.Loading = false
			tab.View = SidebarDocumentView{Path: tab.Path}
			tab.setDiffText(text)
			if tab.DiffPinnedBottom {
				tab.Scroll = m.sidebarDocumentMaxScroll(tab)
			} else {
				tab.Scroll = clampModalInt(tab.Scroll, 0, m.sidebarDocumentMaxScroll(tab))
			}
			tab.readScroll = tab.Scroll
			tab.rendered = false
			tab.renderLines = nil
			tab.linkRowsSet = false
			if m.pendingDiffRequestID == msg.RequestID {
				m.pendingDiffRequestID = 0
			}
			m.refreshTranscript()
			return nil
		}
	}
	return nil
}

func (m *Model) removeSidebarDocumentFromParent(parent, id string) {
	tabs := m.sidebarDocumentsFor(parent)
	kept := tabs[:0]
	for _, tab := range tabs {
		if tab == nil || tab.ID != id {
			kept = append(kept, tab)
		}
	}
	if len(kept) == 0 {
		delete(m.sidebarDocuments, parent)
	} else {
		m.sidebarDocuments[parent] = kept
	}
	if m.sidebarDocumentActive == id {
		m.sidebarDocumentActive = ""
	}
	m.refreshTranscript()
}

func (tab *sidebarDocumentTab) setDiffText(text string) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if text == "" {
		text = "No changes detected."
	}
	if text == "No changes detected." {
		text = "\x1b[3m" + text + "\x1b[23m"
	}
	raw := strings.Split(text, "\n")
	if len(raw) > 1 && raw[len(raw)-1] == "" {
		raw = raw[:len(raw)-1]
	}
	tab.diffChunks = tab.diffChunks[:0]
	for start := 0; start < len(raw); start += sidebarDiffLinesPerChunk {
		end := min(start+sidebarDiffLinesPerChunk, len(raw))
		tab.diffChunks = append(tab.diffChunks, sidebarDiffChunk{
			text:  strings.Join(raw[start:end], "\n"),
			lines: end - start,
		})
	}
	tab.diffLines = len(raw)
	tab.diffCache = sidebarDiffChunkCache{index: -1}
}

func (tab *sidebarDocumentTab) diffLine(row int) string {
	if tab == nil || row < 0 || row >= tab.diffLines {
		return ""
	}
	chunkIndex := row / sidebarDiffLinesPerChunk
	if tab.diffCache.index != chunkIndex {
		chunk := tab.diffChunks[chunkIndex]
		raw := strings.Split(chunk.text, "\n")
		lines := make([]string, 0, chunk.lines)
		for _, line := range raw {
			lines = append(lines, line)
		}
		tab.diffCache = sidebarDiffChunkCache{index: chunkIndex, lines: lines}
	}
	return tab.diffCache.lines[row%sidebarDiffLinesPerChunk]
}
