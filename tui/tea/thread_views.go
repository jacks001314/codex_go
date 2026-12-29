package tea

// Rust parity: codex-rs/tui/src/app/thread_views.rs (#65785).
//
// The selected conversation's widget and transcript share one lifetime: the
// retained history, transcript viewport/scrollback, backtrack/browse state,
// recap accounting, and skill warnings all belong to the same view. Model
// embeds ThreadViews so these fields keep their existing promoted names while
// ownership moves here (Rust uses Deref/DerefMut for the same effect). Binding
// a pending view to a server thread only changes its backend-qualified key; it
// never replaces the view, its draft, or its history.

import (
	"strings"
	"time"

	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
)

// threadViewKey is the backend-qualified identity of the selected conversation
// (Rust #65785 ThreadKey). A thread id alone is ambiguous when several logical
// backends can serve the same native id.
type threadViewKey struct {
	backendID codextui.BackendID
	threadID  string
}

// threadViewAddress is either a pending backend (no server thread yet) or a
// bound thread key. A pending view keeps the presentation state it already
// holds when the server later assigns the thread id.
type threadViewAddress struct {
	backendID codextui.BackendID
	key       threadViewKey
	bound     bool
}

// threadPresentation groups the selected conversation's transcript and
// scrollback presentation state. It is embedded in ThreadViews so Model field
// promotion keeps every existing accessor working.
type threadPresentation struct {
	// transcript holds the rendered rows and scroll position of the main
	// transcript (Rust ThreadView::transcript_view).
	transcript transcriptViewport

	// Mouse selection over the owned transcript.
	transcriptSelection       transcriptMouseSelection
	transcriptSelectionRegion transcriptMouseSelectionRegion
	// pinnedPrompt is the clickable header for a scrolled-away user prompt
	// (Rust #52778).
	pinnedPrompt pinnedPromptState

	activityFollow bool
	// transcriptUnseenActivity mirrors Rust's `TranscriptView::unseen_activity`:
	// output arrived while the reader was paused away from the tail and stays
	// flagged until the transcript returns to the latest row.
	transcriptUnseenActivity bool
	// transcriptSeenRevision is the message revision that produced the frame the
	// reader is paused on; a newer revision marks unseen activity.
	transcriptSeenRevision    uint64
	transcriptSeenRevisionSet bool
	// transcriptHistoryPartial mirrors Rust's `TranscriptHistoryState::Partial`:
	// the loaded snapshot is the newest page and older messages were not loaded.
	transcriptHistoryPartial bool
	// olderHistoryCursor points at the page before the loaded window; empty
	// means nothing older exists.
	olderHistoryCursor string
	// olderHistoryLoading guards one in-flight older-history fetch.
	olderHistoryLoading bool
	// transcriptPreloadedCloud marks the bounded Cloud transcript window that
	// refills spare viewport rows after completed turns collapse (Rust #70209).
	transcriptPreloadedCloud bool
	// cloudViewportPages counts automatic refill requests, including empty pages.
	// Four is the Rust #70209 limit; an upward scroll lifts it for manual paging.
	cloudViewportPages int
	// cloudManualHistoryPaging becomes true after the reader scrolls upward,
	// turning bounded automatic refill into manual PageUp/Home paging.
	cloudManualHistoryPaging bool
	// loadOlderHistory fetches the page before olderHistoryCursor.
	loadOlderHistory OlderHistoryLoadFunc
	// followControlRow/Column/Width locate the painted return-to-latest control
	// in the composer gap so a click can jump back to the tail.
	followControlRow     int
	followControlColumn  int
	followControlWidth   int
	followControlHover   bool
	followControlPressed bool

	// mouseScroll is the live `tui.mouse_scroll_speed` accumulator for the main
	// transcript viewport (Rust #50209 `TranscriptView::pending_mouse_scroll`).
	mouseScroll codextui.MouseScrollAccumulator

	// Painted geometry from the latest layout pass, used by mouse hit testing.
	transcriptContentTopRow  int
	transcriptMessageRanges  [][2]int
	transcriptDisclosureHits map[int]transcriptDisclosureHit

	// Copy-and-follow selection state (Rust pending_follow_close).
	selectCopyClose      bool
	selectCopyExitKey    string
	selectExitGuardSpec  string
	selectExitGuardUntil time.Time

	// transcriptMessages caches the main transcript layout. The pager overlay
	// keeps its own cache on Model.
	transcriptMessages transcriptMessageCache

	// mainFind is the owned transcript's in-place Find state (Rust #50045).
	mainFind mainTranscriptFind
	// activityFocus is the owned transcript's activity-group disclosure state
	// (Rust #46734).
	activityFocus transcriptActivityFocus
	// resumeFollowAfterApproval records the patch-approval prompt that paused
	// following because the reader expanded transcript details while it was
	// open (Rust #58281 resume_after_approval).
	resumeFollowAfterApproval string
	lastTranscriptContent     string
	// lastTranscriptContentDirty defers joining the painted rows into one
	// string until a consumer needs the whole transcript text.
	lastTranscriptContentDirty        bool
	lastTranscriptLayoutGeneration    uint64
	lastTranscriptLayoutGenerationSet bool
	lastTranscriptExtraKey            string
	lastTranscriptExtraKeySet         bool
	lastTranscriptHeight              int

	// backtrack tracks the Esc-to-edit-prompt state machine and the compact /
	// detailed presentation used while the Escape prompt browser is active
	// (Rust app_backtrack::BacktrackState + browsing state). escBacktrackHint
	// advertises the second Esc in the composer footer once primed.
	backtrack        tuiapp.BacktrackState
	browsingDetails  bool
	browsingOrigin   *transcriptBrowsingOrigin
	escBacktrackHint bool

	// Active skill-load diagnostics belong to the transcript that produced
	// them (Rust ThreadView::skill_load_warnings).
	skillLoadWarnings         *chatwidget.SkillLoadWarningState
	skillLoadWarningsComplete bool

	// Recap deadline/turn accounting and the transient loading row are part of
	// the selected conversation's presentation (Rust ThreadView::recap).
	recap                 tuiapp.RecapState
	recapInFlight         bool
	recapLoadingIndex     int
	recapDeferredFeedback *historycell.HistoryCell
}

// ThreadViews owns the selected conversation's presentation. Go keeps the
// history cell list on State, so the view receives it as an argument like the
// #65808 ThreadView history edits do.
type ThreadViews struct {
	// Transcript is the retained-history view from Rust #65808.
	Transcript ThreadView
	threadPresentation
	selected threadViewAddress
}

// newThreadViews builds the pending view for a fresh local task. Binding it to
// a server thread later preserves everything created here.
func newThreadViews(backendID codextui.BackendID, viewport transcriptViewport, mouseScrollSpeed *float64, loadOlderHistory OlderHistoryLoadFunc) ThreadViews {
	return ThreadViews{
		Transcript: newThreadView(),
		threadPresentation: threadPresentation{
			transcript:        viewport,
			activityFollow:    true,
			followControlRow:  -1,
			mouseScroll:       codextui.NewMouseScrollAccumulator(mouseScrollSpeed),
			loadOlderHistory:  loadOlderHistory,
			skillLoadWarnings: chatwidget.NewSkillLoadWarningState(),
			backtrack:         tuiapp.BacktrackState{NthUserMessage: tuiapp.BacktrackNoSelection},
			recapLoadingIndex: -1,
		},
		selected: threadViewAddress{backendID: backendID},
	}
}

// currentKey returns the bound thread key, or false while the view is pending.
func (v *ThreadViews) currentKey() (threadViewKey, bool) {
	if v == nil || !v.selected.bound || strings.TrimSpace(v.selected.key.threadID) == "" {
		return threadViewKey{}, false
	}
	return v.selected.key, true
}

// activeThreadID derives the selected thread from the view's backend-qualified
// key (Rust #65785 App::active_thread_id). A pending view has no thread id.
func (v *ThreadViews) activeThreadID() string {
	key, ok := v.currentKey()
	if !ok {
		return ""
	}
	return key.threadID
}

// selectedBackendID returns the backend that owns the selected view even while
// it is pending. Rust keeps this address across detach/rebind transitions so an
// unrecorded thread cannot accidentally jump to the globally displayed
// backend.
func (v *ThreadViews) selectedBackendID(fallback codextui.BackendID) codextui.BackendID {
	if v == nil || v.selected.backendID.IsZero() {
		return fallback
	}
	return v.selected.backendID
}

// bind changes the view's address without replacing the view itself. A nil or
// empty thread id returns to the pending backend state.
func (v *ThreadViews) bind(backendID codextui.BackendID, key threadViewKey, bound bool) {
	if v == nil {
		return
	}
	if !bound || strings.TrimSpace(key.threadID) == "" {
		v.selected = threadViewAddress{backendID: backendID}
		return
	}
	v.selected = threadViewAddress{backendID: key.backendID, key: key, bound: true}
}

// scrollTranscript applies whole-row wheel movement to the selected transcript.
// Rust #50209 pauses following the latest output only when a whole row moves,
// so the follow flag is derived from the viewport after (not before) the move.
func (v *ThreadViews) scrollTranscript(rows int) {
	if v == nil || rows == 0 {
		return
	}
	// Rust #58281: a manual scroll cancels the pending follow that an inline
	// expansion during an approval prompt would otherwise restore.
	v.resumeFollowAfterApproval = ""
	if rows < 0 {
		v.transcript.ScrollUp(-rows)
		v.markCloudHistoryPrefetch()
	} else {
		v.transcript.ScrollDown(rows)
	}
	v.activityFollow = v.transcript.AtBottom()
	if v.activityFollow {
		v.transcriptUnseenActivity = false
	}
}

// markCloudHistoryPrefetch lifts the automatic Cloud refill bound once the
// reader scrolls up, matching Rust #70209's prefetch-on-scroll behavior.
func (v *ThreadViews) markCloudHistoryPrefetch() {
	if v != nil && v.transcriptPreloadedCloud {
		v.cloudManualHistoryPaging = true
	}
}

// jumpToLatest returns the transcript to follow mode so freshly appended
// guidance is visible (Rust #63419 transcript_view.jump_to_latest).
func (v *ThreadViews) jumpToLatest() {
	if v == nil {
		return
	}
	v.activityFollow = true
	v.transcriptUnseenActivity = false
	v.transcript.GotoBottom()
}

// resetSelectedPresentation clears the presentation a replaced widget must not
// carry into the next thread. It mirrors the pre-#65785 reset field-for-field;
// history cells and composer drafts are cleared by their own owners.
func (v *ThreadViews) resetSelectedPresentation() {
	if v == nil {
		return
	}
	if v.skillLoadWarnings != nil {
		v.skillLoadWarnings.Clear()
	}
	v.mainFind = mainTranscriptFind{}
	v.activityFocus = transcriptActivityFocus{}
	v.activityFollow = true
	v.transcriptSelection.clear()
	v.transcriptSelectionRegion = transcriptMouseSelectionRegion{}
	v.transcriptUnseenActivity = false
	v.transcriptHistoryPartial = false
	v.transcriptPreloadedCloud = false
	v.cloudViewportPages = 0
	v.cloudManualHistoryPaging = false
	v.transcriptSeenRevisionSet = false
	v.recapDeferredFeedback = nil
}

// threadViewKey resolves a thread's backend-qualified view key. Recorded
// ownership wins over the displayed backend, matching thread routing.
func (m *Model) threadViewKey(threadID string) threadViewKey {
	if m == nil {
		return threadViewKey{}
	}
	threadID = strings.TrimSpace(threadID)
	backendID := m.ThreadViews.selectedBackendID(m.backendID)
	if owner, ok := m.threadBackendOwner(threadID); ok {
		backendID = owner
	}
	return threadViewKey{backendID: backendID, threadID: threadID}
}

// bindThreadView binds the displayed view to its server thread, or detaches it
// during a transition (Rust #65785 App::bind_thread_view). It never replaces
// the widget, draft, or history already in the view.
func (m *Model) bindThreadView(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		// Rust Address::Pending keeps the selected view's backend instead of
		// adopting a concurrently displayed backend.
		m.ThreadViews.bind(m.ThreadViews.selectedBackendID(m.backendID), threadViewKey{}, false)
		return
	}
	m.ThreadViews.bind(m.backendID, m.threadViewKey(threadID), true)
}
