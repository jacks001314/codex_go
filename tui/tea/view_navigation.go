package tea

import (
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/tui/keymsg"
)

// Rust #70413: Back/Forward retrace main views in one TUI session. A visit
// records only the main screen (conversation or the root of Command Center,
// including which conversation has focus in a docked workspace). Temporary
// dialogs, pickers, and popups leave the recorded view unchanged.
const maxViewNavigationVisits = 100

type viewNavigationDirection int

const (
	viewNavigationBack viewNavigationDirection = iota
	viewNavigationForward
)

type viewDestinationKind int

const (
	viewDestinationConversation viewDestinationKind = iota
	viewDestinationScreen
)

type viewNavigationDestination struct {
	kind     viewDestinationKind
	screenID string
	root     string
	focused  string
}

type viewNavigation struct {
	visits []viewNavigationDestination
	// cursor indexes visits. An empty history uses -1 so the zero cursor can
	// never look like a visit at index 0 before the first record.
	cursor int
	// pending is set by the Back/Forward key handler. The outer Update loop
	// runs the transition after recording the outgoing main view.
	pending    viewNavigationDirection
	hasPending bool
	// pendingArrival identifies an asynchronous thread switch started by a
	// navigation. The destination index and visit count let failure or a
	// concurrent switch drop the pending arrival safely.
	pendingArrival *viewNavigationArrival
}

type viewNavigationArrival struct {
	index      int
	target     viewNavigationDestination
	visitsLen  int
	focusDock  bool
	closeDock  bool
	fromScreen bool
}

func newViewNavigation() viewNavigation {
	return viewNavigation{cursor: -1}
}

func (n *viewNavigation) visit(destination viewNavigationDestination) {
	if n.cursor >= 0 && n.cursor < len(n.visits) && n.visits[n.cursor] == destination {
		return
	}
	if n.cursor < 0 || n.cursor >= len(n.visits) {
		n.visits = n.visits[:0]
		n.cursor = -1
	} else {
		n.visits = n.visits[:n.cursor+1]
	}
	if len(n.visits) == maxViewNavigationVisits {
		n.visits = n.visits[1:]
	}
	n.cursor = len(n.visits)
	n.visits = append(n.visits, destination)
}

func (n *viewNavigation) next(direction viewNavigationDirection) (int, viewNavigationDestination, bool) {
	index := -1
	switch direction {
	case viewNavigationBack:
		if n.cursor <= 0 || n.cursor > len(n.visits) {
			return 0, viewNavigationDestination{}, false
		}
		index = n.cursor - 1
	case viewNavigationForward:
		if n.cursor < 0 || n.cursor+1 >= len(n.visits) {
			return 0, viewNavigationDestination{}, false
		}
		index = n.cursor + 1
	}
	if index < 0 || index >= len(n.visits) {
		return 0, viewNavigationDestination{}, false
	}
	return index, n.visits[index], true
}

func (n *viewNavigation) arrive(index int, reached viewNavigationDestination) {
	if index < 0 || index >= len(n.visits) {
		return
	}
	if n.visits[index] == reached {
		n.cursor = index
		return
	}
	cursor := n.cursor
	if index > cursor {
		cursor = index
	}
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(n.visits) {
		cursor = len(n.visits)
	}
	n.visits = append(n.visits, viewNavigationDestination{})
	copy(n.visits[cursor+1:], n.visits[cursor:])
	n.visits[cursor] = reached
	n.cursor = cursor
	if len(n.visits) > maxViewNavigationVisits {
		if n.cursor < maxViewNavigationVisits/2 {
			n.visits = n.visits[:len(n.visits)-1]
		} else {
			n.forget(0)
		}
	}
}

func (n *viewNavigation) forget(index int) {
	if index < 0 || index >= len(n.visits) {
		return
	}
	n.visits = append(n.visits[:index], n.visits[index+1:]...)
	if index < n.cursor {
		n.cursor--
	}
}

func (m *Model) mainNavigationDestination() (viewNavigationDestination, bool) {
	if m == nil {
		return viewNavigationDestination{}, false
	}
	// Command Center is a main screen only while its dashboard input owns
	// keys. In a docked workspace the conversation is the other main view.
	if m.agentsOverview != nil && m.agentsOverviewCenterOwnsInput() {
		return viewNavigationDestination{kind: viewDestinationScreen, screenID: "agents-overview"}, true
	}
	// A docked conversation remains a Conversation destination; its focused
	// thread is whichever conversation the workspace currently displays.
	threadID := strings.TrimSpace(m.currentThreadID())
	if threadID == "" {
		return viewNavigationDestination{}, false
	}
	root := threadID
	visited := map[string]bool{}
	for !visited[root] {
		visited[root] = true
		entry, ok := m.agentEntry(root)
		if !ok {
			break
		}
		parent := strings.TrimSpace(entry.ParentThreadID)
		if parent == "" || visited[parent] {
			break
		}
		root = parent
	}
	return viewNavigationDestination{
		kind:    viewDestinationConversation,
		root:    root,
		focused: threadID,
	}, true
}

func (m *Model) recordMainView() {
	if m == nil {
		return
	}
	destination, ok := m.mainNavigationDestination()
	if ok {
		m.viewNavigation.visit(destination)
	}
}

// allowsViewNavigation mirrors Rust's key_chord_contexts().allows_view_navigation
// in the states reachable from Go's main screen.
func (m *Model) allowsViewNavigation() bool {
	if m == nil {
		return false
	}
	if m.forkInProgress || m.appServerDisconnected || m.modal != nil || m.overlay != nil ||
		m.warningsView != nil || m.quickDialMenu || m.shortcutOverlay || m.sidebarReaderFocused ||
		m.sidebarChooserFocused || m.editorActive || m.windowsSandboxSetupActive {
		return false
	}
	if m.agentsOverview != nil && m.agentsOverviewCenterOwnsInput() {
		return !m.agentsOverviewOwnsNestedInput()
	}
	if m.readOnlyThread {
		return false
	}
	return !m.transcriptInteractionOwnsInput()
}

// transcriptInteractionOwnsInput reports whether a transient transcript
// interaction owns the keys instead of the main screen.
func (m *Model) transcriptInteractionOwnsInput() bool {
	if m == nil {
		return false
	}
	return m.mainFind.active() || m.activityFocus.active || m.vimSearchMode ||
		m.transcriptSelection.active || m.renderedSelection.active || m.composerSelection.active ||
		watchOnlySidePane(m.activeSide) && m.activeSide.ShowingSide
}

// requestViewNavigation consumes a configured Back/Forward press, rejects it
// while navigation is unavailable, and records the request for Update to run
// after the outgoing main view has been recorded.
func (m *Model) requestViewNavigation(keySpec string) bool {
	if m == nil || keySpec == "" {
		return false
	}
	direction := viewNavigationBack
	if m.keyMatches("global", "back", keySpec) {
		direction = viewNavigationBack
	} else if m.keyMatches("global", "forward", keySpec) {
		direction = viewNavigationForward
	} else {
		return false
	}
	if !m.allowsViewNavigation() {
		return false
	}
	if m.pendingKeyChordPrefix == "" {
		m.cancelPrimedBrowsingForViewNavigation()
	}
	m.navigationSuppressKey()
	m.viewNavigation.pending = direction
	m.viewNavigation.hasPending = true
	return true
}

// requestViewNavigationKey is the keymsg entry point: it uses the resolved
// keySpec for matching but additionally recognizes Shift+Alt arrows on the
// physical arrow-key path (Bubble Tea encodes those as modifier bits rather
// than an alt rune).
func (m *Model) requestViewNavigationKey(msg keymsg.KeyMsg) bool {
	if m == nil {
		return false
	}
	spec := keySpecFromKeyMsg(msg)
	if spec == "" {
		return false
	}
	if msg.Alt && msg.Mod.Contains(bubbletea.ModShift) && (msg.Type == keymsg.KeyLeft || msg.Type == keymsg.KeyRight) {
		if msg.Type == keymsg.KeyLeft {
			spec = "alt-shift-left"
		} else {
			spec = "alt-shift-right"
		}
	}
	return m.requestViewNavigation(spec)
}

// configuredGlobalNavigationChord reports whether keySpec completes a
// two-stroke chord bound to global Back/Forward. Such a completion must still
// reach the dispatcher after its prefix is pending.
func (m *Model) configuredGlobalNavigationChord(keySpec string) bool {
	if m == nil || keySpec == "" {
		return false
	}
	return m.keyMatches("global", "back", keySpec) || m.keyMatches("global", "forward", keySpec)
}

func (m *Model) cancelPrimedBrowsingForViewNavigation() {
	if m == nil {
		return
	}
	if m.backtrack.Primed {
		m.resetBacktrackState()
	}
	m.clearComposerPasteWindow()
}

func (m *Model) navigationSuppressKey() {
	if m == nil {
		return
	}
	m.suppressCurrentViewKeyUntilRelease()
}

// takePendingViewNavigation removes a queued request so Update executes it
// exactly once and after recordMainView.
func (m *Model) takePendingViewNavigation() (viewNavigationDirection, bool) {
	if m == nil || !m.viewNavigation.hasPending {
		return viewNavigationBack, false
	}
	direction := m.viewNavigation.pending
	m.viewNavigation.hasPending = false
	return direction, true
}

// applyPendingViewNavigation drives history until a destination is displayed
// or no further reachable entry remains. It returns the command for the final
// destination (which may be asynchronous).
func (m *Model) applyPendingViewNavigation() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	direction, ok := m.takePendingViewNavigation()
	if !ok {
		return nil
	}
	current, ok := m.mainNavigationDestination()
	if !ok {
		return nil
	}
	for {
		index, target, ok := m.viewNavigation.next(direction)
		if !ok {
			return nil
		}
		if current == target {
			m.viewNavigation.forget(index)
			continue
		}
		if target.kind == viewDestinationScreen {
			if target.screenID == "agents-overview" {
				cmd := m.showViewNavigationScreen()
				if reached, ok := m.mainNavigationDestination(); ok && reached != current {
					m.viewNavigation.arrive(index, reached)
				}
				return cmd
			}
			m.viewNavigation.forget(index)
			continue
		}
		cmd, arrived, unavailable := m.revisitViewNavigationConversation(index, target)
		if unavailable {
			m.viewNavigation.forget(index)
			continue
		}
		if !arrived {
			// Async switch: AgentSwitchResultMsg will call arrive on success.
			return cmd
		}
		if reached, ok := m.mainNavigationDestination(); ok && reached != current {
			m.viewNavigation.arrive(index, reached)
		}
		return cmd
	}
}

func (m *Model) showViewNavigationScreen() bubbletea.Cmd {
	if m.agentsOverview == nil {
		return m.applyAgentsCommand()
	}
	if m.agentsOverviewDockConversationFocused() {
		m.focusAgentsOverviewDockCenter()
		return nil
	}
	return nil
}

// revisitViewNavigationConversation reopens a recorded conversation through
// the normal attachment path. unavailable means the destination is removed or
// archived. arrived is false when an async AgentSwitchResultMsg is in flight.
func (m *Model) revisitViewNavigationConversation(index int, target viewNavigationDestination) (cmd bubbletea.Cmd, arrived bool, unavailable bool) {
	target.root = strings.TrimSpace(target.root)
	target.focused = strings.TrimSpace(target.focused)
	if target.focused == "" {
		target.focused = target.root
	}
	if target.focused == "" {
		return nil, false, true
	}
	if m.agentsOverviewRemoved[target.focused] || m.agentsOverviewRemoved[target.root] || m.agentThreadArchived(target.focused) {
		return nil, false, true
	}
	// Open the recorded focused thread. A docked workspace keeps the Command
	// Center visible when returning from its root; a standalone Command Center
	// closes. openAgentsOverviewThread already preserves the draft and applies
	// the user's close-on-switch preference for a docked center.
	fromScreen := m.agentsOverview != nil && m.agentsOverviewCenterOwnsInput()
	focusDock := m.agentsOverviewWorkspaceOpen() && fromScreen
	closeDock := m.agentsOverview != nil && !focusDock
	if focusDock && !m.agentsOverviewCanReturnToChat() {
		return nil, false, true
	}
	alreadyThere := strings.TrimSpace(m.currentThreadID()) == target.focused
	if alreadyThere {
		if focusDock {
			if m.focusAgentsOverviewDockConversation() {
				return nil, true, false
			}
			// The overview has no live chat to focus: show the conversation on
			// its full-screen path instead.
			m.closeAgentsOverview()
			return nil, true, false
		}
		if m.agentsOverview != nil {
			m.closeAgentsOverview()
		}
		return nil, true, false
	}
	// From a conversation-focused dock (not Command Center), going to a
	// different recorded conversation uses the docked task-opening path.
	if m.agentsOverview != nil && !fromScreen {
		previous := strings.TrimSpace(m.currentThreadID())
		m.captureAgentsOverviewDraft(previous)
		if saved, ok := m.agentsOverviewDrafts[target.focused]; ok {
			draft := saved
			m.agentsOverviewPendingDraft = &draft
			m.agentsOverviewPendingDraftPastes = append([]composerPendingPaste(nil), m.agentsOverviewDraftPastes[target.focused]...)
			delete(m.agentsOverviewDrafts, target.focused)
			delete(m.agentsOverviewDraftPastes, target.focused)
		} else {
			empty := ""
			m.agentsOverviewPendingDraft = &empty
		}
	}
	// Record the pending arrival before asking the switcher to run. The
	// current visit count lets a concurrent switch invalidate this arrival.
	previousCurrent := strings.TrimSpace(m.currentThreadID())
	m.viewNavigation.pendingArrival = &viewNavigationArrival{
		index:      index,
		target:     target,
		visitsLen:  len(m.viewNavigation.visits),
		focusDock:  focusDock,
		closeDock:  closeDock,
		fromScreen: fromScreen,
	}
	if m.agentsOverview != nil && !fromScreen {
		// A conversation-focused dock is already attached to the target.
		m.closeAgentsOverview()
	}
	var openCmd bubbletea.Cmd
	if m.agentsOverview != nil {
		openCmd = m.openAgentsOverviewThread(target.focused)
	} else {
		openCmd = m.applyAgentModalOptionAllowed(target.focused, true)
	}
	nowCurrent := strings.TrimSpace(m.currentThreadID())
	if nowCurrent == target.focused || (m.onSwitchAgent == nil && m.agentsOverviewOpening == "") {
		m.viewNavigation.pendingArrival = nil
		if focusDock {
			if m.agentsOverview != nil {
				m.finishViewNavigationDockFocus(target.focused)
			}
		} else if m.agentsOverview != nil && closeDock {
			m.closeAgentsOverview()
		}
		if nowCurrent == target.focused || !strings.EqualFold(nowCurrent, previousCurrent) || nowCurrent == "" {
			return openCmd, nowCurrent == target.focused, false
		}
		return openCmd, false, true
	}
	return openCmd, false, false
}

// finishViewNavigationDockFocus hands input back to the conversation while
// keeping the dock open after a navigation switch.
func (m *Model) finishViewNavigationDockFocus(threadID string) {
	if m == nil || m.agentsOverview == nil {
		return
	}
	if !m.viewingAgentsOverviewThread(threadID) {
		return
	}
	m.focusAgentsOverviewDockConversation()
}

// completePendingViewNavigationArrival runs after AgentSwitchResultMsg applies
// a successful switch. It moves the history cursor only when the target is
// actually displayed, and cancels pending arrivals after a failed switch.
func (m *Model) completePendingViewNavigationArrival(threadID string, err error) bubbletea.Cmd {
	arrival := m.viewNavigation.pendingArrival
	if arrival == nil {
		return nil
	}
	if err != nil || len(m.viewNavigation.visits) != arrival.visitsLen ||
		strings.TrimSpace(threadID) != strings.TrimSpace(arrival.target.focused) {
		m.viewNavigation.pendingArrival = nil
		return nil
	}
	if m.State == nil || strings.TrimSpace(m.currentThreadID()) != strings.TrimSpace(arrival.target.focused) {
		return nil
	}
	m.viewNavigation.pendingArrival = nil
	// The target is visible. Restore the recorded focus and dock state using
	// the recorded destination rather than the temporary opening selection.
	reached, ok := m.mainNavigationDestination()
	if !ok {
		return nil
	}
	if arrival.focusDock && m.agentsOverview != nil {
		m.finishViewNavigationDockFocus(arrival.target.focused)
	} else if arrival.closeDock && m.agentsOverview != nil {
		m.closeAgentsOverview()
	}
	m.viewNavigation.arrive(arrival.index, reached)
	return nil
}
