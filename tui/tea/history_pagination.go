package tea

import (
	"errors"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
)

// Rust parity: codex-rs/tui/src/app/history_pagination.rs (#46739).
//
// A resumed transcript can start with the newest page of a long thread. When
// the reader reaches the top row the next page is fetched, spliced in above the
// loaded window, and the view keeps the same prompts under the cursor. The
// backtrack ordinal shifts with the inserted prompts so rewinding still edits
// the prompt the reader selected.

// OlderHistoryLoadFunc fetches one page of transcript messages older than
// cursor for threadID.
type OlderHistoryLoadFunc func(threadID string, cursor string) (OlderHistoryPage, error)

// OlderHistoryPage is one page of messages older than the loaded window.
type OlderHistoryPage struct {
	// Messages are the page in transcript order (oldest first).
	Messages []codextui.Message
	// Cursor addresses the page before Messages; empty means none.
	Cursor string
	// HasOlder reports that Cursor still has pages behind it.
	HasOlder bool
	// SplitTurnID names a turn the page only begins: its boundary row (a final
	// message separator, completion footer or interruption notice carrying this
	// TurnID) already sits in the loaded window (Rust
	// history_pagination::split_image_insertion).
	SplitTurnID string
	// SplitImages are that turn's generated-image rows. They belong directly
	// before its boundary row rather than at the top of the prepended page.
	SplitImages []codextui.Message
}

// olderHistoryLoadedMsg carries the async result of one page fetch.
type olderHistoryLoadedMsg struct {
	threadID  string
	page      OlderHistoryPage
	err       error
	automatic bool
}

const (
	cloudViewportHistoryPageLimit = 4
	cloudViewportHistoryTimeout   = 5 * time.Second
)

// maybeLoadOlderHistory starts the next older page when the reader sits on the
// top row of a partial transcript (Rust App::maybe_load_older_history). For a
// preloaded Cloud transcript with collapsed turns it also refills spare
// viewport rows automatically, bounded to four pages (Rust #70209). An empty
// page still consumes one of those four reads; an upward scroll turns on manual
// paging, so interaction that merely pins the viewport (selection or Find) does
// not lift the bound.
func (m *Model) maybeLoadOlderHistory() bubbletea.Cmd {
	if m == nil || m.loadOlderHistory == nil || m.olderHistoryLoading || !m.transcriptHistoryPartial {
		return nil
	}
	cursor := strings.TrimSpace(m.olderHistoryCursor)
	threadID := m.currentThreadID()
	if cursor == "" || threadID == "" {
		return nil
	}
	automatic := false
	if m.transcriptPreloadedCloud {
		if m.cloudAutomaticRefillEligible() && !m.cloudManualHistoryPaging {
			if m.cloudViewportPages >= cloudViewportHistoryPageLimit {
				return nil
			}
			automatic = true
		} else if m.cloudTranscriptControlsNeedHistory() {
			return nil
		}
	}
	nearStart := false
	if m.transcriptPreloadedCloud {
		nearStart = m.transcript.YOffset <= m.cloudNearStartThreshold()
	}
	if m.overlay != nil {
		if !m.overlayTranscript {
			return nil
		}
		offset := m.overlay.YOffset()
		limit := 0
		if m.transcriptPreloadedCloud {
			limit = m.cloudNearStartThreshold()
		}
		if offset > limit {
			return nil
		}
	} else if m.transcriptPreloadedCloud {
		if !nearStart {
			return nil
		}
	} else if m.transcript.YOffset > 0 {
		return nil
	}
	if automatic {
		if m.transcript.Height <= 0 || len(m.transcript.lines) >= m.transcript.Height || !m.activityFollow || !m.transcript.AtBottom() {
			return nil
		}
	} else if m.transcriptPreloadedCloud && !m.cloudManualHistoryPaging {
		// Rust #70209: selecting text or opening Find can pin the viewport near
		// the start; only an upward scroll may turn that into manual paging.
		return nil
	}
	load := m.loadOlderHistory
	m.olderHistoryLoading = true
	if automatic {
		m.cloudViewportPages++
	}
	return func() bubbletea.Msg {
		page, err := loadOlderHistoryWithTimeout(load, threadID, cursor, automatic)
		return olderHistoryLoadedMsg{threadID: threadID, page: page, err: err, automatic: automatic}
	}
}

// cloudNearStartThreshold mirrors Rust TranscriptView::near_start: a Cloud
// preload starts manual/automatic paging once the viewport is within one
// screen height of the oldest loaded row, rather than requiring exact y=0.
func (m *Model) cloudNearStartThreshold() int {
	if m == nil {
		return 0
	}
	return max(m.transcript.Height, 0)
}

// loadOlderHistoryWithTimeout bounds optional automatic Cloud refill reads to
// Rust #70209's SCROLLBACK_REFILL_MAX_WAIT so they cannot hold the viewport
// indefinitely. Manual paging keeps the existing unbounded request semantics.
func loadOlderHistoryWithTimeout(load OlderHistoryLoadFunc, threadID, cursor string, automatic bool) (OlderHistoryPage, error) {
	if !automatic || load == nil {
		if load == nil {
			return OlderHistoryPage{}, nil
		}
		return load(threadID, cursor)
	}
	type outcome struct {
		page OlderHistoryPage
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		page, err := load(threadID, cursor)
		done <- outcome{page: page, err: err}
	}()
	timer := time.NewTimer(cloudViewportHistoryTimeout)
	defer timer.Stop()
	select {
	case result := <-done:
		return result.page, result.err
	case <-timer.C:
		return OlderHistoryPage{}, errors.New("history request timed out")
	}
}

// cloudAutomaticRefillEligible mirrors the Rust #70209 viewport refill gates:
// owned Rich transcript, collapse enabled, no active selection/find/focus.
func (m *Model) cloudAutomaticRefillEligible() bool {
	if m == nil || !m.ownedScreen || m.rawOutput || !m.collapseTurnDetails || m.overlay != nil {
		return false
	}
	if m.transcriptPreloadedCloud && (m.transcriptSelection.active || m.renderedSelection.active || m.mainFind.active() || m.activityFocus.active || m.modal != nil) {
		return false
	}
	return true
}

// cloudTranscriptControlsNeedHistory keeps interactive transcript modes from
// requesting older history on their own.
func (m *Model) cloudTranscriptControlsNeedHistory() bool {
	if m == nil || !m.transcriptPreloadedCloud {
		return false
	}
	return m.transcriptSelection.active || m.renderedSelection.active || m.mainFind.active() || m.activityFocus.active || m.modal != nil
}

// applyOlderHistoryPage splices a loaded page above the window and keeps the
// reading position and backtrack selection on the prompts that were visible.
func (m *Model) applyOlderHistoryPage(threadID string, page OlderHistoryPage, err error) {
	m.applyOlderHistoryPageWithMode(threadID, page, err, false)
}

func (m *Model) applyOlderHistoryPageWithMode(threadID string, page OlderHistoryPage, err error, automatic bool) {
	if m == nil || m.State == nil {
		return
	}
	m.olderHistoryLoading = false
	if strings.TrimSpace(threadID) != m.currentThreadID() {
		// The reader switched threads while the page was in flight.
		return
	}
	if err != nil {
		if automatic {
			m.cloudViewportPages = cloudViewportHistoryPageLimit
		}
		return
	}
	m.olderHistoryCursor = page.Cursor
	m.transcriptHistoryPartial = page.HasOlder
	if automatic && len(page.Messages) == 0 {
		// Empty pages count toward the four automatic reads. Returning here
		// leaves the next Update pass to schedule the next bounded fill.
		return
	}
	if len(page.Messages) == 0 {
		return
	}
	insertAt := m.sessionHeaderPrefixLen()
	inlineFollowing := m.transcript.AtBottom()
	inlineOffset := m.transcript.YOffset
	inlineRows := len(m.transcript.lines)
	overlayFollowing := true
	overlayOffset := 0
	overlayRows := 0
	if m.overlay != nil && m.overlayTranscript {
		overlayFollowing = m.overlay.AtBottom()
		overlayOffset = m.overlay.YOffset()
		overlayRows = contentLineCount(m.overlay.Content())
	}
	inserted := page.Messages
	if m.isSideConversationThread(threadID) {
		// Rust #60554 leaves interruption notices out of side threads: the
		// restored row describes the main conversation's turn boundary.
		inserted = dropInterruptionNotices(page.Messages)
	}
	if m.backtrack.HasSelection() && strings.TrimSpace(m.backtrack.BaseThreadID) == m.currentThreadID() {
		m.backtrack.NthUserMessage += tuiapp.UserCount(inserted)
	}
	if anchor := m.splitTurnAnchorIndex(page.SplitTurnID, insertAt); anchor >= 0 && len(page.SplitImages) > 0 {
		// Rust places the split turn's images directly before its boundary row,
		// after any image rows already sitting there. Everything else on the page
		// stays a normal older page.
		m.State.InsertMessages(insertAt, inserted)
		m.Transcript.NoteOlderAssistantMessages(inserted)
		m.registerCollabTranscriptRows(inserted)
		m.refreshTranscript()
		m.adjustAfterOlderPage(inlineFollowing, inlineOffset, inlineRows, overlayFollowing, overlayOffset, overlayRows)
		m.State.InsertMessages(anchor+len(inserted), page.SplitImages)
		m.refreshTranscript()
		return
	}
	inserted = append(inserted, page.SplitImages...)
	m.State.InsertMessages(insertAt, inserted)
	// Rust #62403: replies from an older page sort before everything the
	// view observed live.
	m.Transcript.NoteOlderAssistantMessages(inserted)
	m.registerCollabTranscriptRows(inserted)
	m.refreshTranscript()
	m.adjustAfterOlderPage(inlineFollowing, inlineOffset, inlineRows, overlayFollowing, overlayOffset, overlayRows)
}

// splitTurnAnchorIndex finds where a split turn's boundary row will sit after the
// page is prepended at insertAt. It returns -1 when the loaded window has no row
// for that turn, which keeps the images on the page itself.
func (m *Model) splitTurnAnchorIndex(turnID string, insertAt int) int {
	turnID = strings.TrimSpace(turnID)
	if m == nil || m.State == nil || turnID == "" {
		return -1
	}
	for index := len(m.State.Messages) - 1; index >= 0; index-- {
		message := m.State.Messages[index]
		if strings.TrimSpace(message.TurnID) != turnID {
			continue
		}
		start := index
		for start > 0 && m.State.Messages[start-1].ImageGenerated {
			start--
		}
		return start
	}
	return -1
}

// adjustAfterOlderPage keeps the reader on the rows that were visible when the
// page landed. Insertions below the reading position leave the offsets alone.
func (m *Model) adjustAfterOlderPage(inlineFollowing bool, inlineOffset, inlineRows int, overlayFollowing bool, overlayOffset, overlayRows int) {
	if !inlineFollowing {
		added := len(m.transcript.lines) - inlineRows
		m.transcript.YOffset = min(inlineOffset+added, m.transcript.maxYOffset())
	}
	if m.overlay != nil && m.overlayTranscript {
		m.syncTranscriptOverlay()
		if !overlayFollowing {
			added := contentLineCount(m.overlay.Content()) - overlayRows
			m.overlay.SetYOffset(overlayOffset + added)
		}
	}
}

// sessionHeaderPrefixLen is the number of leading transcript entries that are
// session chrome rather than conversation history (Rust history_prefix_len).
func (m *Model) sessionHeaderPrefixLen() int {
	if m == nil || m.State == nil || !m.sessionHeaderShown || len(m.State.Messages) == 0 {
		return 0
	}
	return 1
}

// isSideConversationThread reports whether threadID is one of the retained
// side conversations, which never restore interruption notices.
func (m *Model) isSideConversationThread(threadID string) bool {
	if m == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	for _, side := range m.sideConversations {
		if side != nil && strings.TrimSpace(side.SideThreadID) == threadID {
			return true
		}
	}
	return false
}

// dropInterruptionNotices removes restored interrupted-turn boundary rows.
func dropInterruptionNotices(messages []codextui.Message) []codextui.Message {
	kept := make([]codextui.Message, 0, len(messages))
	for _, message := range messages {
		if message.InterruptionNotice {
			continue
		}
		kept = append(kept, message)
	}
	return kept
}

func contentLineCount(content string) int {
	if strings.TrimRight(content, "\r\n") == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
}
