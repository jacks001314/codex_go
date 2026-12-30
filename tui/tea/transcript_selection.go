package tea

import (
	"strings"

	"codex_go/tui/markdown"
	mousemsg "codex_go/tui/mousemsg"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/utils"
)

// transcriptMouseSelection mirrors renderedSelectionState for the fullscreen
// transcript. The owned screen captures mouse input, so the terminal cannot
// provide native drag selection over the conversation; this state selects the
// painted rows instead. Inline mode keeps selection terminal-owned.
type transcriptMouseSelection struct {
	active       bool
	anchorX      int
	anchorY      int
	endX         int
	endY         int
	snapshot     []string
	snapshotHash string
	pointerX     int
	pointerY     int
	hasPointer   bool
	pressedLink  regionLinkTarget
	moved        bool
	motionSeen   bool
}

type transcriptMouseSelectionRegion struct {
	x         int
	y         int
	w         int
	h         int
	text      []string
	links     map[int][]regionThreadLink
	documents map[int][]regionDocumentLink
	webs      map[int][]regionWebLink
	hash      string
}

func (s *transcriptMouseSelection) clear() {
	if s == nil {
		return
	}
	s.active = false
	s.anchorX = 0
	s.anchorY = 0
	s.endX = 0
	s.endY = 0
	s.snapshot = nil
	s.snapshotHash = ""
	s.pointerX = 0
	s.pointerY = 0
	s.hasPointer = false
	s.pressedLink = regionLinkTarget{}
	s.moved = false
	s.motionSeen = false
}

// captureTranscriptSelectionRegion records the painted transcript rows for the
// next gesture. The painted section is used instead of the raw transcript rows
// so widths, pinned headers, and padding match what the user sees. A changed
// transcript invalidates the selection; rows inserted above it shift the
// recorded anchors so existing selections keep following their cells.
// documentLinkRangesForTranscriptRegion binds each painted file link to the
// FileEnvironment of the message that produced its row (Rust #70212).
func (m *Model) documentLinkRangesForTranscriptRegion(section string, regionTop, height int) map[int][]regionDocumentLink {
	var links map[int][]regionDocumentLink
	if m != nil && m.cloudDocuments {
		markdown.WithDocumentLinks(markdown.DocumentLinksCloud, func() {
			links = documentLinkRanges(section)
		})
	} else {
		links = documentLinkRanges(section)
	}
	if len(links) == 0 || m == nil || !m.cloudDocuments || m.State == nil {
		return links
	}
	for row := range links {
		absoluteRow := regionTop + row
		messageIndex := -1
		for index, span := range m.transcriptMessageRanges {
			if absoluteRow >= span[0] && absoluteRow < span[1] {
				messageIndex = index
				break
			}
		}
		if messageIndex < 0 || messageIndex >= len(m.State.Messages) {
			continue
		}
		environment := m.State.Messages[messageIndex].FileEnvironment
		if environment == nil {
			continue
		}
		for index := range links[row] {
			links[row][index].FileEnvironment = cloneFileEnvironment(environment)
		}
	}
	return links
}

func (m *Model) captureTranscriptSelectionRegion(sections []string, transcriptIndex int) {
	if m == nil {
		return
	}
	if !m.fullscreenTranscript || m.rawOutput || transcriptIndex < 0 || transcriptIndex >= len(sections) {
		m.transcriptSelection.clear()
		m.transcriptSelectionRegion = transcriptMouseSelectionRegion{}
		return
	}
	text := renderedRegionLines(sections[transcriptIndex])
	if len(text) == 0 {
		m.transcriptSelection.clear()
		m.transcriptSelectionRegion = transcriptMouseSelectionRegion{}
		return
	}
	width := max(m.width, 1)
	height := len(text)
	y := sectionTop(sections, transcriptIndex)
	hash := renderedRegionHash(text)
	if m.transcriptSelection.active {
		region := m.transcriptSelectionRegion
		if region.hash != hash || region.w != width || region.h != height {
			m.transcriptSelection.clear()
		} else if deltaY := y - region.y; deltaY != 0 {
			m.transcriptSelection.anchorY += deltaY
			m.transcriptSelection.endY += deltaY
		}
	}
	m.transcriptSelectionRegion = transcriptMouseSelectionRegion{
		x:         0,
		y:         y,
		w:         width,
		h:         height,
		text:      text,
		links:     filterRegionLinks(threadLinkRanges(sections[transcriptIndex]), height),
		documents: filterRegionDocuments(m.documentLinkRangesForTranscriptRegion(sections[transcriptIndex], m.transcript.YOffset, height), height),
		webs:      filterRegionWebLinks(webLinkRanges(sections[transcriptIndex]), height),
		hash:      hash,
	}
}

func (m *Model) transcriptSelectionRegionAt(x, y int) (transcriptMouseSelectionRegion, bool) {
	if m == nil {
		return transcriptMouseSelectionRegion{}, false
	}
	region := m.transcriptSelectionRegion
	if region.w <= 0 || region.h <= 0 {
		return transcriptMouseSelectionRegion{}, false
	}
	if x >= region.x && x < region.x+region.w && y >= region.y && y < region.y+region.h {
		return region, true
	}
	return transcriptMouseSelectionRegion{}, false
}

// hasRealRange reports whether the current gesture selected more than the
// single cell where the pointer went down. Copy and highlight only apply to a
// nonempty range, matching Rust TranscriptView::selected_text (None for an
// unmoved anchor).
func (s *transcriptMouseSelection) hasRealRange() bool {
	if s == nil || !s.active || !s.moved {
		return false
	}
	return s.anchorX != s.endX || s.anchorY != s.endY
}

// handleTranscriptSelectionMouse captures a drag over the visible transcript.
// It returns true when the gesture belongs to the selection, so the mouse
// press does not fall through to overlay or wheel handling.
func (m *Model) handleTranscriptSelectionMouse(msg mousemsg.MouseMsg) (bool, bubbletea.Cmd) {
	if m == nil || !m.fullscreenTranscript || m.rawOutput {
		return false, nil
	}
	state := &m.transcriptSelection
	if msg.Button == mousemsg.MouseButtonWheelUp || msg.Button == mousemsg.MouseButtonWheelDown {
		// Rust clears the painted selection on ScrollUp/ScrollDown and lets the
		// same wheel scroll the transcript.
		state.clear()
		return false, nil
	}
	if msg.Button != mousemsg.MouseButtonLeft && msg.Action != mousemsg.MouseActionMotion {
		return false, nil
	}
	switch msg.Action {
	case mousemsg.MouseActionPress:
		if msg.Button != mousemsg.MouseButtonLeft {
			return false, nil
		}
		region, ok := m.transcriptSelectionRegionAt(msg.X, msg.Y)
		if !ok {
			if state.active {
				state.clear()
			}
			return false, nil
		}
		state.active = true
		state.anchorX, state.anchorY = msg.X, msg.Y
		state.endX, state.endY = msg.X, msg.Y
		state.pointerX, state.pointerY = msg.X, msg.Y
		state.hasPointer = true
		state.moved = false
		state.motionSeen = false
		state.pressedLink = regionLinkTarget{}
		if !msg.Ctrl && !msg.Shift && !msg.Alt {
			state.pressedLink = transcriptLinkTargetAt(region, msg.X-region.x, msg.Y-region.y)
		}
		state.snapshot = append([]string(nil), region.text...)
		state.snapshotHash = region.hash
		return true, nil
	case mousemsg.MouseActionMotion:
		if !state.active {
			return false, nil
		}
		state.motionSeen = true
		if state.pressedLink.valid() {
			if state.hasPointer && msg.X == state.pointerX && msg.Y == state.pointerY {
				// Terminals may emit a same-cell drag on press. Keep the link alive
				// without selecting the glyph under the pointer (Rust #70404).
				state.moved = true
				return true, nil
			}
			state.pressedLink = regionLinkTarget{}
		}
		state.moved = true
		m.extendTranscriptSelection(msg.X, msg.Y)
		return true, nil
	case mousemsg.MouseActionRelease:
		if msg.Button != mousemsg.MouseButtonLeft || !state.active {
			return false, nil
		}
		if state.hasPointer && (msg.X != state.pointerX || msg.Y != state.pointerY) &&
			!state.motionSeen && !state.pressedLink.valid() {
			// Older test and terminal event streams may deliver a drag
			// endpoint only on release. Preserve that behavior for plain
			// text while keeping a link press strictly stationary.
			state.moved = true
		}
		if state.moved && state.hasPointer {
			m.extendTranscriptSelection(msg.X, msg.Y)
		}
		target := regionLinkTarget{}
		if state.hasPointer && msg.X == state.pointerX && msg.Y == state.pointerY && !msg.Ctrl && !msg.Shift && !msg.Alt {
			if region, ok := m.transcriptSelectionRegionAt(msg.X, msg.Y); ok {
				current := transcriptLinkTargetAt(region, msg.X-region.x, msg.Y-region.y)
				if current.valid() && current == state.pressedLink {
					target = current
				}
			}
		}
		// A release away from the press cell cancels link activation even if
		// the pointer later returns before release. Only a real moved range is
		// eligible for selection copying.
		state.pressedLink = regionLinkTarget{}
		state.hasPointer = false
		if target.valid() {
			state.clear()
			return m.openRegionLinkTarget(target)
		}
		if !state.moved || (state.anchorX == state.endX && state.anchorY == state.endY) {
			state.clear()
			return true, nil
		}
		if m.copyOnSelectEnabled() {
			cmd := m.copyTranscriptSelection(true)
			if m.copyOnSelectClear {
				state.clear()
			}
			return true, cmd
		}
		return true, nil
	default:
		return false, nil
	}
}

func (m *Model) extendTranscriptSelection(x int, y int) {
	if m == nil || !m.transcriptSelection.active {
		return
	}
	region := m.transcriptSelectionRegion
	height := len(m.transcriptSelection.snapshot)
	if height == 0 {
		height = region.h
	}
	m.transcriptSelection.endX = clampModalInt(x, region.x, region.x+max(region.w-1, 0))
	m.transcriptSelection.endY = clampModalInt(y, region.y, region.y+max(height-1, 0))
}

func (m *Model) copyTranscriptSelection(primary bool) bubbletea.Cmd {
	text := m.transcriptSelectionText()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	clipboardCmd := m.clipboardWriteCmd("transcript selection", text, false, false)
	if !primary {
		return clipboardCmd
	}
	return bubbletea.Batch(clipboardCmd, m.publishPrimarySelectionCmd(text))
}

func (m *Model) transcriptSelectionText() string {
	if m == nil || !m.transcriptSelection.active {
		return ""
	}
	state := &m.transcriptSelection
	if !state.hasRealRange() {
		return ""
	}
	region := m.transcriptSelectionRegion
	startX, startY := state.anchorX-region.x, state.anchorY-region.y
	endX, endY := state.endX-region.x, state.endY-region.y
	if startY > endY || startY == endY && startX > endX {
		startX, endX = endX, startX
		startY, endY = endY, startY
	}
	if startY < 0 {
		startY = 0
	}
	if endY >= len(state.snapshot) {
		endY = len(state.snapshot) - 1
	}
	if endY < startY {
		return ""
	}
	lines := make([]string, 0, endY-startY+1)
	for row := startY; row <= endY; row++ {
		line := state.snapshot[row]
		from, to := 0, codextui.DisplayWidth(line)
		if row == startY {
			from = startX
		}
		if row == endY {
			to = endX + 1
		}
		lines = append(lines, strings.TrimRight(sliceDisplayCells(line, from, to), " "))
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// applyTranscriptSelection restyles the selected transcript cells with reverse
// video before the frame is joined. Only the frame that captured the selection
// is highlighted, so stale snapshots never paint over different content.
func (m *Model) applyTranscriptSelection(sections []string, transcriptIndex int) []string {
	if m == nil || !m.transcriptSelection.active {
		return sections
	}
	if transcriptIndex < 0 || transcriptIndex >= len(sections) {
		return sections
	}
	state := &m.transcriptSelection
	region := m.transcriptSelectionRegion
	if region.w <= 0 || region.h <= 0 || region.hash != state.snapshotHash {
		state.clear()
		return sections
	}
	if !state.hasRealRange() {
		return sections
	}
	lines := strings.Split(sections[transcriptIndex], "\n")
	startX, startY := state.anchorX-region.x, state.anchorY-region.y
	endX, endY := state.endX-region.x, state.endY-region.y
	if startY > endY || startY == endY && startX > endX {
		startX, endX = endX, startX
		startY, endY = endY, startY
	}
	startY = max(startY, 0)
	endY = min(endY, len(lines)-1)
	if endY < startY {
		return sections
	}
	for row := startY; row <= endY; row++ {
		from, to := 0, codextui.DisplayWidth(utils.StripANSI(lines[row]))
		if row == startY {
			from = startX
		}
		if row == endY {
			to = endX + 1
		}
		lines[row] = highlightDisplayCells(lines[row], from, to)
	}
	updated := append([]string(nil), sections...)
	updated[transcriptIndex] = strings.Join(lines, "\n")
	return updated
}
