package tea

import (
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	"codex_go/tui/keymsg"
	"codex_go/tui/markdown"
	mousemsg "codex_go/tui/mousemsg"
)

// In-session `/agents` dashboard (Rust #39094/#39112). The dashboard is a
// full-screen surface in the tea Model driven by the shared
// tui/agents_overview core. Data comes from host callbacks: the remote TUI and
// an embedded session both reach their app server through host-provided
// dashboard actions (Rust #58238/#58239).

type AgentsOverviewRefreshFunc func(currentThreadID string) ([]agentsoverview.Row, error)

// AgentsOverviewSearchFunc searches task history beyond the rows already
// published by the dashboard (Rust #60286 agents_overview_discovery::HistorySearch).
// sort selects the result ordering the command center is showing (Rust #63208).
type AgentsOverviewSearchFunc func(query string, sort agentsoverview.SearchSort) ([]agentsoverview.Row, error)

type agentsOverviewSearchMsg struct {
	requestID uint64
	query     string
	sort      agentsoverview.SearchSort
	rows      []agentsoverview.Row
	err       error
}

type agentsOverviewGroupsUpdatedMsg struct {
	groups       *agentsoverview.WorkspaceGroups
	subscription *agentsoverview.WorkspaceGroupSubscription
}

// AgentsOverviewNewWorktreeFunc creates a managed worktree from the selected
// project's default branch and starts a blank session in it (Rust #45276
// new_agents_overview_worktree). The returned snapshot is the dashboard's
// attach response for the new session.
type AgentsOverviewNewWorktreeFunc func(cwd string) (AgentThreadSwitchResponse, error)

// AgentsOverviewNewSessionFunc starts a blank session in the selected checkout
// without sending an initial turn and returns the attached thread snapshot the
// dashboard switches to (Rust #45255 new_agents_overview_session). A started
// session has no rollout yet, so the snapshot is retained until its first turn.
type AgentsOverviewNewSessionFunc func(cwd string) (AgentThreadSwitchResponse, error)
type AgentsOverviewStopFunc func(threadID string) error
type AgentsOverviewRenameFunc func(threadID string, name string) error

// AgentsOverviewPinnedThreadsFunc lists the shared pinned-section tasks in
// section order and reports whether the server supports shared thread sections
// (Rust #51500 list_pinned_threads). supported=false disables pinning in the
// dashboard, which is what Rust does when the server has no shared sections.
type AgentsOverviewPinnedThreadsFunc func() (threadIDs []string, supported bool, err error)

// AgentsOverviewDevicePinsFunc returns the ordered device-local pin ids.
type AgentsOverviewDevicePinsFunc func() ([]string, error)

// AgentsOverviewDiscoverDevicePinsFunc resolves saved Cloud thread ids that
// are outside the current listing window (Rust #68029 discover_thread). The
// returned unavailable ids are confirmed not to belong to active history.
type AgentsOverviewDiscoverDevicePinsFunc func(threadIDs []string) (rows []agentsoverview.Row, unavailable []string, err error)

// AgentsOverviewTogglePinFunc pins or unpins one task in the shared section
// (Rust #51500 thread/section/move with PINNED_THREAD_SECTION_ID).
type AgentsOverviewTogglePinFunc func(threadID string, pinned bool) error

// AgentsOverviewDevicePinToggleFunc persists one device-local Cloud pin. It is
// independent of shared sections, so Cloud tasks remain pinnable offline.
type AgentsOverviewDevicePinToggleFunc func(threadID string, pinned bool) error
type AgentsOverviewArchiveFunc func(threadID string) error
type AgentsOverviewDeleteFunc func(threadID string) error

// ThreadReadAcknowledgeFunc marks the observed unread receipt revision read.
// The host sends expectedRevision and treats a newer server receipt as success
// (Rust #58263 AppServerSession::acknowledge_read).
type ThreadReadAcknowledgeFunc func(threadID, expectedRevision string)

// Agents overview lifecycle confirmation (Rust #44433): archive or permanently
// delete the selected task and its child agents after explicit confirmation.
const agentsOverviewLifecycleModalID = "agents-overview-lifecycle"

type agentsOverviewLifecycleAction string

const (
	agentsOverviewActionArchive agentsOverviewLifecycleAction = "archive"
	agentsOverviewActionDelete  agentsOverviewLifecycleAction = "delete"
)

type agentsOverviewLifecycleRequest struct {
	threadID string
	action   agentsOverviewLifecycleAction
	// cloud is captured when confirmation opens. Rust #70011 archives only the
	// selected Cloud conversation and leaves its child agents unchanged, even if
	// the row or backend ownership changes while the request is in flight.
	cloud bool
}

type agentsOverviewLifecycleMsg struct {
	threadID string
	action   agentsOverviewLifecycleAction
	cloud    bool
	err      error
}

// archiveSignInError is Rust's ARCHIVE_SIGN_IN_ERROR (#70011). The Cloud
// transport returns CloudRecoverySignInChanged to show that sign-in cannot be
// verified before the archive is dispatched.
const archiveSignInError = "Could not verify Cloud sign-in. Sign in again and reopen Codex."

const cloudArchiveSignInChanged = "Your cloud sign-in changed or expired. Sign in again to access this conversation."

type agentsOverviewListMsg struct {
	rows      []agentsoverview.Row
	err       error
	requestID int
	backendID codextui.BackendID
	// pinsKnown is true when the pin listing ran successfully, pinsSupported
	// reports whether the server has shared thread sections, and pinnedThreads
	// is the shared section order (Rust #51500 list_pinned_threads result).
	pinsKnown        bool
	pinsSupported    bool
	pinnedThreads    []string
	pinErr           error
	devicePinThreads []string
	devicePinErr     error
	devicePinRows    []agentsoverview.Row
	devicePinGone    []string
}

type agentsOverviewPinMsg struct {
	threadID  string
	pinned    bool
	err       error
	backendID codextui.BackendID
}

type agentsOverviewNewSessionMsg struct {
	response AgentThreadSwitchResponse
	err      error
}

type agentsOverviewNewWorktreeMsg struct {
	response AgentThreadSwitchResponse
	err      error
}

type agentsOverviewStopMsg struct {
	err error
}

type agentsOverviewRenameMsg struct {
	err error
}

// applyAgentsCommand mirrors Rust open_agents_overview: the dashboard opens and
// refreshes loaded root sessions for daemon, remote, and embedded targets alike
// (Rust #58239 retired the "Shared agents unavailable" selection view).
// persistAgentsOverviewGroupingCmd saves the live Command Center grouping to
// `tui.agents_overview_grouping` (Rust #50786
// App::persist_agents_overview_grouping).
func (m *Model) persistAgentsOverviewGroupingCmd() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	// Rust #56308: Directory grouping is view-local, so it is never written to
	// configuration that older clients cannot read.
	if !m.agentsOverview.State.Grouping.Persisted() {
		return nil
	}
	return m.writeSettings(settingsWriteKindAgentsOverviewGrouping, []SettingsEdit{{
		KeyPath: "tui.agents_overview_grouping",
		Value:   m.agentsOverview.State.Grouping.ConfigValue(),
	}})
}

func (m *Model) applyAgentsCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.agentsOverviewPendingDraft = nil
	m.agentsOverviewPendingDraftShellMode = nil
	m.agentsOverview = agentsoverview.New(nil, "", false)
	// Rust #67936: every open creates a new dock identity, so a selection made
	// before this reopen cannot close it.
	m.agentsOverviewDockGeneration++
	if m.agentsOverviewWorkspaceGroups == nil {
		m.agentsOverviewWorkspaceGroups = agentsoverview.NewWorkspaceGroups()
	}
	// Rust afe555b9d3 retries completed/unavailable identities on each reopen,
	// while nil queued/in-flight entries remain deduplicated.
	m.agentsOverviewWorkspaceGroups.RetryCompleted()
	m.agentsOverview.SetWorkspaceGroups(m.agentsOverviewWorkspaceGroups)
	// The inventory poll chain restarts with this dashboard (Rust #62858).
	m.agentsOverviewPolling = false
	// Rust #60271: Escape returns to the chat only when one exists; an initial
	// agents overview without a thread keeps the dashboard open.
	m.agentsOverview.ExitOnCancel = m.agentsOverviewCanReturnToChat()
	// Rust #49106: the command center publishes a recent window and offers a
	// "Show more" row for older history.
	m.agentsOverview.SetHistoryPaging(true)
	m.agentsOverview.State.VimEnabled = m.composerIsVimEnabled()
	// Rust #42428: the command center composes in the shared chat composer, so
	// the live Vim preference is synced onto the retained composer.
	m.agentsOverview.SetComposerVimEnabled(m.composerIsVimEnabled())
	// Rust #50786: a reopened Command Center restores the grouping remembered for
	// this session (App::agents_overview holds the state across opens).
	m.agentsOverview.State.Grouping = m.agentsOverviewGrouping
	m.agentsOverview.SetWorktreesEnabled(m.agentsOverviewWorktreesEnabled())
	if m.agentsOverviewWorkspaceSubscription != nil {
		m.agentsOverviewWorkspaceSubscription.Close()
	}
	m.agentsOverviewWorkspaceSubscription = m.agentsOverviewWorkspaceGroups.Subscribe()
	m.startAgentsOverviewGroupsWaiter()
	m.wireAgentsOverviewThemeColors(m.agentsOverview)
	// Rust #44424: hidden tasks stay hidden across dashboard close/reopen.
	m.agentsOverview.SetHiddenThreads(m.agentsOverviewHidden)
	m.agentsOverviewNotice = ""
	if m.appServerDisconnected && m.canRetryReconnect() {
		// Rust #63599 directs an offline overview back to the conversation,
		// where Ctrl+R restarts the connection.
		m.agentsOverviewNotice = "Reconnect failed \u2014 return to the conversation and press Ctrl+R to retry"
	}
	m.agentsOverviewBusy = false
	m.agentsOverviewArchiveError = ""
	// Invalidate pages requested by a previous dashboard session instead of
	// restarting the sequence where a late page could match (Rust #61596).
	m.agentsOverviewRefresh++
	m.agentsOverviewPending = false
	m.agentsOverviewInflight = false
	m.agentsOverviewInflightFor = codextui.BackendID{}
	m.syncAgentsOverviewBackendView()
	m.agentsOverviewLifecycle = nil
	m.agentsOverviewLifecycleProgress = ""
	m.agentsOverviewDockFocus = ""
	if m.agentsOverviewDockOpen() {
		m.agentsOverviewDockFocus = agentsOverviewDockCenter
	}
	m.applyAgentsOverviewKeymapHints()
	return m.refreshAgentsOverviewCmd()
}

// startAgentsOverviewGroupsWaiter uses the Program's asynchronous message
// sender, just like Rust's AppEventSender. Detached unit-test models have no
// sender and therefore never acquire a command that can block a test helper.
func (m *Model) startAgentsOverviewGroupsWaiter() {
	if m == nil || m.agentsOverview == nil || m.agentsOverviewWorkspaceSubscription == nil || !m.frames.attached() {
		return
	}
	groups := m.agentsOverviewWorkspaceGroups
	subscription := m.agentsOverviewWorkspaceSubscription
	go func() {
		if subscription.Wait() {
			m.frames.sendMsg(agentsOverviewGroupsUpdatedMsg{groups: groups, subscription: subscription})
		}
	}()
}

func (m *Model) applyAgentsOverviewGroupsUpdated(message agentsOverviewGroupsUpdatedMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil ||
		message.groups == nil || message.groups != m.agentsOverviewWorkspaceGroups ||
		message.subscription == nil || message.subscription != m.agentsOverviewWorkspaceSubscription ||
		m.agentsOverview.WorkspaceGroups() != message.groups {
		return nil
	}
	m.agentsOverview.RefreshWorkspaceGroups()
	m.startAgentsOverviewGroupsWaiter()
	return nil
}

// agentsOverviewWorktreesEnabled groups linked checkouts in the dashboard when
// the session is local. Rust #54175 retired the `worktrees` feature flag, so
// availability no longer depends on it (Rust #43279).
func (m *Model) agentsOverviewWorktreesEnabled() bool {
	if m == nil {
		return false
	}
	return m.localSession
}

// agentsOverviewCanReturnToChat reports whether the dashboard has a chat to
// reveal when the user cancels (Rust #60271 AgentsOverviewView::can_return_to_chat).
func (m *Model) agentsOverviewCanReturnToChat() bool {
	if m == nil || m.State == nil {
		return false
	}
	return strings.TrimSpace(m.State.ThreadID) != "" || m.State.StartupThreadPending
}

// applyAgentsOverviewKeymapHints resolves the agents-dashboard shortcuts from
// the user's keymap so the footer renders custom bindings (Rust #39142
// AgentsKeymap::primary_hint).
func (m *Model) applyAgentsOverviewKeymapHints() {
	if m == nil || m.agentsOverview == nil {
		return
	}
	for _, hint := range []struct {
		action string
		key    string
	}{
		{action: agentsoverview.ShortcutHintSearch, key: "agents.search"},
		{action: agentsoverview.ShortcutHintNextGroup, key: "agents.next_group"},
		{action: agentsoverview.ShortcutHintPreviousGroup, key: "agents.previous_group"},
		{action: agentsoverview.ShortcutHintToggleGrouping, key: "agents.toggle_grouping"},
		{action: agentsoverview.ShortcutHintRename, key: "agents.rename"},
		{action: agentsoverview.ShortcutHintStop, key: "agents.stop"},
		{action: agentsoverview.ShortcutHintHide, key: "agents.hide"},
		{action: agentsoverview.ShortcutHintNewWorktree, key: "agents.new_worktree"},
		{action: agentsoverview.ShortcutHintTogglePin, key: "agents.toggle_pin"},
	} {
		context, action, _ := strings.Cut(hint.key, ".")
		bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, context, action)
		binding := ""
		if len(bindings) > 0 {
			binding = codextui.KeybindingDisplayLabel(bindings[0])
		}
		m.agentsOverview.SetShortcutHint(hint.action, binding)
	}
	for _, hint := range []struct {
		action string
		key    string
	}{
		{action: agentsoverview.ShortcutHintAccept, key: "list.accept"},
		{action: agentsoverview.ShortcutHintCancel, key: "list.cancel"},
	} {
		context, action, _ := strings.Cut(hint.key, ".")
		bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, context, action)
		binding := ""
		if len(bindings) > 0 {
			binding = codextui.KeybindingDisplayLabel(bindings[0])
		}
		m.agentsOverview.SetShortcutHint(hint.action, binding)
	}
}

// wireAgentsOverviewThemeColors lets the dashboard color task titles with
// deterministic per-thread identity colors from the active syntax theme
// (Rust #44857). The resolver reads the live theme id so a theme change is
// reflected on the next render.
func (m *Model) wireAgentsOverviewThemeColors(view *agentsoverview.View) {
	if view == nil {
		return
	}
	view.UseThemeColors = m.statusLineUseColors
	view.ThreadColor = func(threadID string) string {
		return codextui.ThreadColorForTheme(threadID, m.tuiTheme)
	}
	// Rust #44752: the task-details prompt preview renders markdown into styled
	// lines. The core cannot measure ANSI, so the renderer returns lines already
	// wrapped to the requested width.
	view.RenderMarkdown = func(text string, width int) []string {
		return renderAgentsOverviewMarkdown(text, width, m.tuiTheme, m.overviewCWD())
	}
	// Rust #44752 renders the prompt and last message against the task's own
	// working directory so relative links resolve like they do in the thread.
	view.RenderMarkdownCWD = func(text string, width int, cwd string) []string {
		base := strings.TrimSpace(cwd)
		if base == "" {
			base = m.overviewCWD()
		}
		return renderAgentsOverviewMarkdown(text, width, m.tuiTheme, base)
	}
}

// renderAgentsOverviewMarkdown renders one task-details preview at width,
// resolving local file links against base. A renderer failure declines the
// preview so the core falls back to plain text.
func renderAgentsOverviewMarkdown(text string, width int, theme string, base string) []string {
	if width <= 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	rendered, err := markdown.RenderWithThemeCwd(text, width, theme, base)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(rendered, "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// overviewCWD returns the working directory used to resolve local file links in
// the dashboard's markdown preview.
func (m *Model) overviewCWD() string {
	if m == nil || m.State == nil {
		return ""
	}
	return strings.TrimSpace(m.State.CWD)
}

func (m *Model) refreshAgentsOverviewCmd() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	if m.onAgentsOverviewRefresh == nil {
		m.agentsOverviewNotice = "The agents dashboard is unavailable in this runtime."
		return nil
	}
	// Rust #61596: refresh bookkeeping belongs to the backend that owns the
	// request. A disconnected backend has no cursor to page.
	owner := m.backendID
	backendState := m.agentsOverviewBackendState(owner)
	if backendState != nil && backendState.disconnected {
		return nil
	}
	if m.agentsOverviewInflight {
		// Coalesce notification-driven refreshes per backend (Rust #61596
		// pending_refresh_backends) and keep the shared slot occupied.
		m.agentsOverviewPending = m.agentsOverviewInflightFor == owner
		if backendState != nil {
			backendState.pending = true
		}
		return nil
	}
	m.agentsOverviewRefresh++
	requestID := m.agentsOverviewRefresh
	m.agentsOverviewInflight = true
	m.agentsOverviewInflightFor = owner
	currentThreadID := ""
	if m.State != nil {
		currentThreadID = strings.TrimSpace(m.State.ThreadID)
	}
	return func() bubbletea.Msg {
		rows, err := m.onAgentsOverviewRefresh(currentThreadID)
		message := agentsOverviewListMsg{rows: rows, err: err, requestID: requestID, backendID: owner}
		// Rust #51500: the same refresh also discovers the shared pinned section
		// (including tasks outside the recent-task window). A failing pin listing
		// is a warning that leaves the known pins alone.
		if err == nil && m.onAgentsOverviewPinnedThreads != nil {
			pinned, supported, pinErr := m.onAgentsOverviewPinnedThreads()
			message.pinErr = pinErr
			if pinErr == nil {
				message.pinsKnown = true
				message.pinsSupported = supported
				message.pinnedThreads = pinned
			}
		}
		if m.onAgentsOverviewDevicePins != nil {
			devicePins, deviceErr := m.onAgentsOverviewDevicePins()
			message.devicePinThreads = devicePins
			message.devicePinErr = deviceErr
			if deviceErr == nil && m.onAgentsOverviewDiscoverDevicePins != nil && len(devicePins) > 0 {
				present := make(map[string]bool, len(message.rows))
				for _, row := range message.rows {
					present[strings.TrimSpace(row.ThreadID)] = true
				}
				missing := make([]string, 0, len(devicePins))
				for _, id := range devicePins {
					id = strings.TrimSpace(id)
					if id != "" && !present[id] {
						present[id] = true
						missing = append(missing, id)
					}
				}
				if len(missing) > 0 {
					rows, unavailable, _ := m.onAgentsOverviewDiscoverDevicePins(missing)
					message.devicePinRows = rows
					message.devicePinGone = unavailable
				}
			}
		}
		return message
	}
}

// searchAgentsOverviewCmd asks the host for history matches. Results are merged
// into the published rows so the existing search filter can render them.
func (m *Model) searchAgentsOverviewCmd() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewSearch == nil || !m.agentsOverview.State.Searching {
		return nil
	}
	query := strings.ToLower(strings.TrimSpace(m.agentsOverview.State.Search))
	m.agentsOverviewSearchRequestID++
	requestID := m.agentsOverviewSearchRequestID
	sort := m.agentsOverview.State.SearchSort
	return func() bubbletea.Msg {
		// Rust debounces the first page so typing does not scan history per key.
		time.Sleep(180 * time.Millisecond)
		rows, err := m.onAgentsOverviewSearch(query, sort)
		return agentsOverviewSearchMsg{requestID: requestID, query: query, sort: sort, rows: rows, err: err}
	}
}

func (m *Model) applyAgentsOverviewSearch(message agentsOverviewSearchMsg) {
	if m == nil || m.agentsOverview == nil || message.requestID != m.agentsOverviewSearchRequestID {
		return
	}
	if !m.agentsOverview.State.Searching || strings.ToLower(strings.TrimSpace(m.agentsOverview.State.Search)) != message.query {
		return
	}
	// Rust #63208: a page scanned under the other ordering cannot advance this
	// scan, so the sort is part of the request identity.
	if message.sort != m.agentsOverview.State.SearchSort {
		return
	}
	if message.err != nil || len(message.rows) == 0 {
		return
	}
	// Record the discovered threads as known rows before appending the ones the
	// dashboard is not showing yet.
	message.rows = m.markAgentsOverviewCloudLabels(message.rows, m.backendID)
	m.mergeAgentsOverviewRows(message.rows)
	existing := make(map[string]bool, len(m.agentsOverview.Rows))
	for _, row := range m.agentsOverview.Rows {
		existing[strings.TrimSpace(row.ThreadID)] = true
	}
	for _, row := range message.rows {
		threadID := strings.TrimSpace(row.ThreadID)
		if threadID == "" || existing[threadID] || m.agentsOverviewRemoved[threadID] {
			continue
		}
		existing[threadID] = true
		// Rust #61490: a task found only by history search still belongs to the
		// backend that served the page, so a later selection routes back to it.
		m.noteThreadBackend(threadID, m.backendID)
		m.agentsOverview.Rows = append(m.agentsOverview.Rows, row)
	}
}

func (m *Model) applyAgentsOverviewList(message agentsOverviewListMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	owner := message.backendID
	if owner.IsZero() && !m.backendID.IsZero() {
		owner = m.backendID
	}
	backendState := m.agentsOverviewBackendState(owner)
	if message.requestID != 0 && message.requestID != m.agentsOverviewRefresh {
		// A page from a cancelled refresh must not consume any backend's
		// refill budget or replace the window (Rust #61596 cancel_stale_reads).
		return nil
	}
	if m.agentsOverviewInflight && m.agentsOverviewInflightFor == owner {
		m.agentsOverviewInflight = false
		m.agentsOverviewInflightFor = codextui.BackendID{}
	}
	if message.err != nil {
		if backendState != nil {
			backendState.failed = true
			backendState.pending = true
		}
		// Rust #49106: a failed page request keeps the row as a retry target.
		// Rust #63599: while offline, the notice points back to Ctrl+R instead
		// of repeating transport text already shown in the conversation.
		if m.appServerDisconnected && m.canRetryReconnect() {
			m.agentsOverviewNotice = "Reconnect failed \u2014 return to the conversation and press Ctrl+R to retry"
		} else {
			m.agentsOverviewNotice = "Failed to load shared agents: " + strings.TrimSpace(message.err.Error())
		}
		m.agentsOverviewPending = false
		m.syncAgentsOverviewBackendView()
		cmds := make([]bubbletea.Cmd, 0, 2)
		cmds = appendAgentsOverviewCmd(cmds, m.drainAgentsOverviewRefreshQueue())
		cmds = appendAgentsOverviewCmd(cmds, m.startAgentsOverviewPoll())
		return combineAgentsOverviewCmds(cmds)
	}
	message.rows = m.markAgentsOverviewCloudLabels(message.rows, owner)
	if backendState != nil {
		backendState.failed = false
		backendState.disconnected = false
	}
	if m.agentsOverviewArchiveError != "" {
		m.agentsOverviewNotice = m.agentsOverviewArchiveError
	} else {
		m.agentsOverviewNotice = ""
	}
	m.agentsOverview.SetShowMoreLoading(false)
	m.agentsOverview.SetShowMoreFailed(false)
	// Rust #62858: a fresh listing is authoritative for the rows it returns, so
	// a task this client tombstoned while it missed the unarchive is restored
	// when the listing shows it again. A task with an in-flight archive keeps
	// its removal until that request lands.
	recoveryCmds := m.recoverAgentsOverviewMissedUnarchives(m.agentsOverviewListedRows(message.rows))
	if len(m.agentsOverviewRemoved) > 0 {
		rows := make([]agentsoverview.Row, 0, len(message.rows))
		for _, row := range message.rows {
			if !m.agentsOverviewRemoved[strings.TrimSpace(row.ThreadID)] {
				rows = append(rows, row)
			}
		}
		message.rows = rows
	}
	if len(message.devicePinRows) > 0 {
		recovered := m.markAgentsOverviewCloudLabels(message.devicePinRows, owner)
		message.rows = append(message.rows, recovered...)
	}
	newRoots := m.countNewAgentsOverviewRoots(message.rows)
	message.rows = m.mergeAgentsOverviewRows(message.rows)
	if len(message.devicePinGone) > 0 {
		gone := make(map[string]bool, len(message.devicePinGone))
		for _, id := range message.devicePinGone {
			if id = strings.TrimSpace(id); id != "" {
				gone[id] = true
				delete(m.agentsOverviewKnownRows, id)
			}
		}
		rows := message.rows[:0]
		for _, row := range message.rows {
			if !gone[strings.TrimSpace(row.ThreadID)] {
				rows = append(rows, row)
			}
		}
		message.rows = rows
	}
	m.rememberAgentsOverviewReadStates(message.rows)
	if m.onAgentsOverviewDevicePins != nil && message.devicePinErr == nil {
		m.agentsOverview.SetDevicePinnedThreads(message.devicePinThreads)
	}
	switch {
	case message.pinErr != nil:
		// Rust #51500: a failed pin listing keeps the pins the dashboard already
		// knows about; only the listing error is reported.
	case message.pinsKnown:
		if message.pinsSupported {
			m.agentsOverview.SetPinnedThreads(message.pinnedThreads)
		} else {
			// Rust #51500: disable shared pinning when the server does not
			// support shared sections, while keeping saved device pins usable.
			m.agentsOverview.SetSharedPinsDisabled()
		}
	case m.onAgentsOverviewPinnedThreads == nil:
		// The host does not implement shared pinning, so the dashboard never
		// advertises the shared-pin shortcut.
		m.agentsOverview.SetSharedPinsDisabled()
	}
	m.markAgentsOverviewVoiceOwners(message.rows)
	m.agentsOverview.ApplyRefresh(message.rows, m.agentsOverview.SelectedThreadID())
	m.syncAgentsOverviewUsageLines()
	if backendState != nil {
		if backendState.refill > 0 && newRoots > 0 {
			refilled := newRoots
			if refilled > backendState.refill {
				refilled = backendState.refill
			}
			backendState.refill -= refilled
		}
		if owner == m.backendID {
			backendState.hasMore = m.agentsOverview.HasMore()
			if !backendState.hasMore {
				backendState.refill = 0
				backendState.showMore = false
			}
		}
	}
	m.syncAgentsOverviewBackendView()
	usageCmd := m.refreshAgentsOverviewUsageCmd()
	m.agentsOverviewPending = false
	cmds := append([]bubbletea.Cmd{}, recoveryCmds...)
	cmds = appendAgentsOverviewCmd(cmds, usageCmd)
	cmds = appendAgentsOverviewCmd(cmds, m.drainAgentsOverviewRefreshQueue())
	// Rust #62858: the visible dashboard keeps polling its inventory.
	cmds = appendAgentsOverviewCmd(cmds, m.startAgentsOverviewPoll())
	return combineAgentsOverviewCmds(cmds)
}

// markAgentsOverviewCloudLabels resolves each task's display marker from its
// owning backend. The rows keep the marker after a disconnect because cloud
// backend identity is tracked separately from live connections (Rust #61742).
func (m *Model) markAgentsOverviewCloudLabels(rows []agentsoverview.Row, owner codextui.BackendID) []agentsoverview.Row {
	if m == nil || len(rows) == 0 {
		return rows
	}
	for index := range rows {
		rows[index].Cloud = m.threadLabelCloud(rows[index].ThreadID, owner)
	}
	return rows
}

// combineAgentsOverviewCmds folds a list of optional commands into one command.
func combineAgentsOverviewCmds(cmds []bubbletea.Cmd) bubbletea.Cmd {
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	default:
		return bubbletea.Batch(cmds...)
	}
}

// agentsOverviewListedRows returns the root rows a listing reported, which is
// the evidence a missed unarchive leaves behind (Rust #62858 fresh page ids).
func (m *Model) agentsOverviewListedRows(rows []agentsoverview.Row) []agentsoverview.Row {
	if m == nil || len(rows) == 0 {
		return nil
	}
	listed := make([]agentsoverview.Row, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.ThreadID) == "" || row.IsSubagent {
			continue
		}
		listed = append(listed, row)
	}
	return listed
}

// recoverAgentsOverviewMissedUnarchives restores rows a fresh listing returns
// after this client had tombstoned them, reusing the unarchive path so the
// picker and the retained membership agree (Rust #62858 removes such ids from
// removed_threads when the inventory lists them again).
func (m *Model) recoverAgentsOverviewMissedUnarchives(rows []agentsoverview.Row) []bubbletea.Cmd {
	if m == nil || len(m.agentsOverviewRemoved) == 0 || len(rows) == 0 {
		return nil
	}
	var cmds []bubbletea.Cmd
	for _, row := range rows {
		threadID := strings.TrimSpace(row.ThreadID)
		if threadID == "" || !m.agentsOverviewRemoved[threadID] {
			continue
		}
		// Rust #62858 recovers this only from a fresh Cloud inventory page; the
		// tombstone of a local listing still wins over a stale row.
		if !row.Cloud {
			continue
		}
		if m.currentThreadArchivePending(threadID) {
			continue
		}
		cmds = appendAgentsOverviewCmd(cmds, m.setAgentThreadVisibility(threadID, false, true))
	}
	return cmds
}

// mergeAgentsOverviewRows keeps the command center's session membership for
// this TUI, independently of the server's current loaded/recent window (Rust
// #42104 agents_overview_threads: discovery merges into retained membership
// without evicting rows; only archive/delete removes a thread). Fresh rows keep
// the server order and refresh the retained metadata; previously discovered
// rows that the latest listing no longer returns follow in discovery order as
// unloaded sessions. Archived/deleted tombstones are never resurrected.
func (m *Model) mergeAgentsOverviewRows(rows []agentsoverview.Row) []agentsoverview.Row {
	if m == nil {
		return rows
	}
	if m.agentsOverviewKnownRows == nil {
		m.agentsOverviewKnownRows = map[string]agentsoverview.Row{}
	}
	seen := make(map[string]struct{}, len(rows)+len(m.agentsOverviewKnownRows))
	merged := make([]agentsoverview.Row, 0, len(rows)+len(m.agentsOverviewKnownRows))
	for _, row := range rows {
		threadID := strings.TrimSpace(row.ThreadID)
		if threadID == "" {
			continue
		}
		if m.agentsOverviewRemoved[threadID] {
			continue
		}
		if _, duplicate := seen[threadID]; duplicate {
			continue
		}
		seen[threadID] = struct{}{}
		if _, known := m.agentsOverviewKnownRows[threadID]; !known {
			m.agentsOverviewKnownOrder = append(m.agentsOverviewKnownOrder, threadID)
		}
		m.agentsOverviewKnownRows[threadID] = row
		merged = append(merged, row)
	}
	for _, threadID := range m.agentsOverviewKnownOrder {
		if _, listed := seen[threadID]; listed {
			continue
		}
		if m.agentsOverviewRemoved[threadID] {
			continue
		}
		row, known := m.agentsOverviewKnownRows[threadID]
		if !known {
			continue
		}
		// A retained thread is no longer loaded; Rust closes it to NotLoaded
		// before rendering the retained row.
		row.StatusType = "notLoaded"
		row.Group = agentsoverview.GroupForThread(row.StatusType, false, false, row.IsSubagent)
		row.StatusActive = false
		row.IsCurrent = false
		row.HasVoice = false
		seen[threadID] = struct{}{}
		merged = append(merged, row)
	}
	return merged
}

func agentsOverviewThreadContains(threadIDs []string, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, threadID := range threadIDs {
		if strings.TrimSpace(threadID) == target {
			return true
		}
	}
	return false
}

func (m *Model) markAgentsOverviewVoiceOwners(rows []agentsoverview.Row) {
	if m == nil {
		return
	}
	voiceOwner := strings.TrimSpace(m.VoiceConversation.ThreadID)
	voiceRunning := voiceOwner != "" && m.VoiceConversation.Running()
	for index := range rows {
		row := &rows[index]
		row.HasVoice = voiceRunning && (strings.TrimSpace(row.ThreadID) == voiceOwner ||
			agentsOverviewThreadContains(row.ChildThreadIDs, voiceOwner))
	}
}

// updateAgentsOverviewKey routes keys to the dashboard while it is active.
func (m *Model) updateAgentsOverviewKey(msg keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	// A modal opened from the dashboard (Rust #44433 lifecycle confirmations)
	// owns input until it is resolved.
	if m.modal != nil {
		return m.updateModal(msg)
	}
	// Rust #53908: an in-flight archive/delete keeps the dashboard browsable
	// while blocking task switching, new tasks, and leaving the dashboard.
	if m.agentsOverviewLifecycleProgress != "" {
		return m.updateAgentsOverviewRemovalKey(msg)
	}
	// Rust #45276: creating a worktree pauses every action but cancel/quit.
	if m.agentsOverview.State.CreatingWorktree && msg.String() != "esc" && msg.String() != "ctrl+c" {
		return nil
	}
	if m.agentsOverview.State.Help {
		if msg.String() == "?" || msg.String() == "esc" {
			m.agentsOverview.State.Help = false
		}
		return nil
	}
	selectedBefore := m.agentsOverview.Selected
	keySpec := keySpecFromKeyMsg(msg)
	listAccept := m.keyMatches("list", "accept", keySpec)
	listCancel := m.keyMatches("list", "cancel", keySpec)
	if m.agentsOverview.State.Renaming {
		// Rust handles list cancel and a non-printable accept before rename
		// editor bindings; printable accept keys still edit the name.
		if listCancel && !(keySpec == "esc" && m.agentsOverview.State.VimEnabled && m.agentsOverview.State.VimInsert) {
			m.agentsOverview.Cancel()
			return nil
		}
		if listAccept && !agentsOverviewPlainTextBinding(keySpec) {
			return m.activateAgentsOverviewSelection()
		}
		if m.renameKey(msg, keySpec) {
			return nil
		}
	}
	// Rust #42428: the shared composer owns keys while it has focus.
	if m.agentsOverview.Composing() {
		return m.handleAgentsOverviewComposerKey(msg)
	}
	// Rust #42428: a plain character moves focus to the composer and becomes
	// draft text. Keys already bound to a list or agents action keep their
	// shortcut so the dashboard stays navigable from the list.
	if msg.Type == keymsg.KeyRunes && !msg.Alt && !m.agentsOverview.State.Searching &&
		!m.agentsOverview.State.Renaming && !m.agentsOverview.State.Help && msg.String() != "?" {
		if msg.Paste {
			m.handleAgentsOverviewComposerPaste(string(msg.Runes))
			return nil
		}
		if !m.agentsOverview.ComposerVimEnabled() && !m.agentsOverviewListKeyBound(keySpec) {
			m.focusAgentsOverviewComposer()
			return m.handleAgentsOverviewComposerKey(msg)
		}
	}
	switch msg.String() {
	case "up", "k":
		m.agentsOverview.MoveSelection(false)
	case "down", "j":
		m.agentsOverview.MoveSelection(true)
	case "pgup":
		m.agentsOverview.PageUp()
	case "pgdown":
		m.agentsOverview.PageDown()
	case "home":
		m.agentsOverview.JumpTop()
	case "end":
		m.agentsOverview.JumpBottom()
	case "right":
		// Rust #44344/#45255: Right opens the selected task unless metadata
		// editing owns the editor; a connection notice keeps the list.
		if m.agentsOverviewCanOpenWithRight(keySpec) {
			return m.openAgentsOverviewThread(m.agentsOverview.SelectedThreadID())
		}
	case "enter":
		return m.activateAgentsOverviewSelection()
	case "esc":
		if action := m.agentsOverview.Cancel(); action == agentsoverview.ActionExit {
			m.closeAgentsOverview()
			m.notice = ""
			return nil
		}
	case "backspace":
		if m.agentsOverview.State.Searching || m.agentsOverview.State.Renaming {
			m.agentsOverview.Backspace()
		}
	}
	if listCancel && msg.String() != "esc" {
		if action := m.agentsOverview.Cancel(); action == agentsoverview.ActionExit {
			m.closeAgentsOverview()
			m.notice = ""
		}
		return nil
	}
	if listAccept && msg.String() != "enter" &&
		(!m.agentsOverview.State.Searching || !agentsOverviewPlainTextBinding(keySpec)) &&
		(!m.agentsOverview.State.Renaming || !agentsOverviewPlainTextBinding(keySpec)) {
		return m.activateAgentsOverviewSelection()
	}
	// Rust #45255: while the search or rename field owns the editor, plain
	// characters edit it instead of triggering a dashboard shortcut.
	if m.agentsOverview.State.Searching || m.agentsOverview.State.Renaming {
		// Rust #63208: Tab switches the search between last-update and
		// creation-time order once no rename or connection notice owns the
		// keyboard and no action binds Tab.
		if m.agentsOverview.State.Searching && !m.agentsOverview.State.Renaming &&
			msg.Type == keymsg.KeyTab && strings.TrimSpace(m.agentsOverviewNotice) == "" &&
			!m.agentsOverviewListKeyBound("tab") {
			m.agentsOverview.State.SearchSort = m.agentsOverview.State.SearchSort.Toggle()
			m.agentsOverview.Selected = 0
			return m.searchAgentsOverviewCmd()
		}
		if msg.Type == keymsg.KeyRunes && !msg.Alt {
			for _, r := range msg.Runes {
				m.agentsOverview.TypeChar(r)
			}
			return nil
		}
	}
	if msg.String() == "?" {
		m.agentsOverview.ToggleHelp()
		return nil
	}
	// Rust #46839: Tab and Shift-Tab cycle the command-center status tabs,
	// unless either key is already bound to a list or agents action.
	switch msg.Type {
	case keymsg.KeyTab:
		if m.agentsOverviewFilterKeyAvailable("tab") {
			m.agentsOverview.CycleStatusFilter(true)
			return nil
		}
	case keymsg.KeyShiftTab:
		if m.agentsOverviewFilterKeyAvailable("shift-tab") {
			m.agentsOverview.CycleStatusFilter(false)
			return nil
		}
	}
	// Rust agent_center::navigation: the shifted arrow/letter bindings jump to
	// the first task of the next or previous rendered group.
	if m.keyMatches("agents", "next_group", keySpec) {
		m.agentsOverview.SelectSection(true)
		return nil
	}
	if m.keyMatches("agents", "previous_group", keySpec) {
		m.agentsOverview.SelectSection(false)
		return nil
	}
	if m.keyMatches("agents", "search", keySpec) {
		m.agentsOverview.ToggleSearch()
	}
	if m.keyMatches("agents", "resume", keySpec) {
		// Rust's agents overview sends `OpenResumePicker` for the resume action, so
		// the command center opens the same session resume picker as the chat.
		return m.openSessionPicker(codextui.SessionPickerResume)
	}
	if m.keyMatches("agents", "toggle_grouping", keySpec) {
		m.agentsOverview.ToggleGrouping()
		// Rust #50786: the selected grouping is remembered across launches. The
		// live choice stays active even if the write below fails.
		m.agentsOverviewGrouping = m.agentsOverview.State.Grouping
		return m.persistAgentsOverviewGroupingCmd()
	}
	if m.keyMatches("agents", "toggle_pin", keySpec) {
		// Rust #51500: `p` pins or unpins the selected task. The view reports
		// whether the action is available and suppresses duplicates while a pin
		// request is in flight (Rust pin_action_pending).
		if threadID, pinned, target, ok := m.agentsOverview.TogglePinTargetSelected(); ok {
			if target == agentsoverview.PinScopeDevice {
				if m.onAgentsOverviewToggleDevicePin == nil {
					m.agentsOverview.SetPinPending(false)
					return nil
				}
				return m.toggleAgentsOverviewDevicePinCmd(threadID, pinned)
			}
			if target == agentsoverview.PinScopeSharedAndDevice && !pinned {
				return m.toggleAgentsOverviewSharedAndDeviceUnpinCmd(threadID)
			}
			return m.toggleAgentsOverviewPinCmd(threadID, pinned)
		}
	}
	if m.keyMatches("agents", "new_task", keySpec) {
		return m.newAgentsOverviewSessionCmd()
	}
	if m.keyMatches("agents", "new_worktree", keySpec) {
		if m.agentsOverview == nil || !m.agentsOverviewWorktreesEnabled() {
			return nil
		}
		return m.newAgentsOverviewWorktreeCmd()
	}
	if m.keyMatches("agents", "fork", keySpec) {
		// Rust #49517 (d42056091a): `f` forks the selected conversation and opens
		// the new session.
		return m.forkAgentsOverviewSelection()
	}
	if m.keyMatches("agents", "rename", keySpec) {
		m.agentsOverview.State.VimEnabled = m.composerIsVimEnabled()
		m.agentsOverview.BeginRename()
	}
	if m.keyMatches("agents", "stop", keySpec) {
		if action := m.agentsOverview.StopSelected(); action == agentsoverview.ActionStopThread {
			return m.stopAgentsOverviewCmd(m.agentsOverview.SelectedThreadID())
		}
	}
	if m.keyMatches("agents", "archive", keySpec) {
		if action := m.agentsOverview.ArchiveSelected(); action == agentsoverview.ActionArchiveThread {
			m.openAgentsOverviewLifecycleConfirmation(agentsOverviewActionArchive)
		}
	}
	if m.keyMatches("agents", "delete", keySpec) {
		if action := m.agentsOverview.DeleteSelected(); action == agentsoverview.ActionDeleteThread {
			m.openAgentsOverviewLifecycleConfirmation(agentsOverviewActionDelete)
		}
	}
	if m.keyMatches("agents", "hide", keySpec) {
		// Rust #44424: hide the selected task locally without stopping it.
		if action := m.agentsOverview.HideSelected(); action == agentsoverview.ActionHideThread {
			m.notice = ""
		}
	}
	if keySpec == "ctrl-c" {
		return m.quitCmd()
	}
	// Rust #44970: the selected task's usage estimate follows the selection.
	if m.agentsOverview != nil && m.agentsOverview.Selected != selectedBefore {
		return m.refreshAgentsOverviewUsageCmd()
	}
	return nil
}

// updateAgentsOverviewRemovalKey routes input while an archive/delete request
// holds the server lifecycle lock. Rust's AgentsOverviewView still handles
// search, help, status-filter tabs, and list movement before the removal guard,
// so browsing stays responsive; every other action is swallowed.
func (m *Model) updateAgentsOverviewRemovalKey(msg keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	if m.agentsOverview.State.Help {
		if msg.String() == "?" || msg.String() == "esc" {
			m.agentsOverview.State.Help = false
		}
		return nil
	}
	switch msg.String() {
	case "up", "k":
		m.agentsOverview.MoveSelection(false)
		return nil
	case "down", "j":
		m.agentsOverview.MoveSelection(true)
		return nil
	case "pgup":
		m.agentsOverview.PageUp()
		return nil
	case "pgdown":
		m.agentsOverview.PageDown()
		return nil
	case "home":
		m.agentsOverview.JumpTop()
		return nil
	case "end":
		m.agentsOverview.JumpBottom()
		return nil
	case "?":
		m.agentsOverview.ToggleHelp()
		return nil
	}
	switch msg.Type {
	case keymsg.KeyTab:
		if m.agentsOverviewFilterKeyAvailable("tab") {
			m.agentsOverview.CycleStatusFilter(true)
		}
		return nil
	case keymsg.KeyShiftTab:
		if m.agentsOverviewFilterKeyAvailable("shift-tab") {
			m.agentsOverview.CycleStatusFilter(false)
		}
		return nil
	}
	keySpec := keySpecFromKeyMsg(msg)
	if msg.String() == "esc" && (m.agentsOverview.State.Searching || m.agentsOverview.State.Renaming) {
		m.agentsOverview.Cancel()
		return nil
	}
	if m.keyMatches("agents", "search", keySpec) {
		m.agentsOverview.ToggleSearch()
		return m.searchAgentsOverviewCmd()
	}
	if m.agentsOverview.State.Searching {
		if msg.String() == "backspace" {
			m.agentsOverview.Backspace()
			return m.searchAgentsOverviewCmd()
		}
		if msg.Type == keymsg.KeyRunes && !msg.Alt {
			for _, r := range msg.Runes {
				m.agentsOverview.TypeChar(r)
			}
			return m.searchAgentsOverviewCmd()
		}
	}
	return nil
}

// agentsOverviewCanOpenWithRight mirrors the composer-side guards around the
// dashboard's Right shortcut: the list owns focus, there is no notice or
// pending queued input, and Right still resolves to the active move_right
// binding. An explicit editor or Vim remap therefore keeps Right for editing.
func (m *Model) agentsOverviewCanOpenWithRight(keySpec string) bool {
	if m == nil || m.agentsOverview == nil || m.agentsOverviewNotice != "" ||
		!m.agentsOverview.CanOpenWithRight() || len(m.queued) > 0 {
		return false
	}
	if m.vimMode && !m.vimInsert {
		return m.keyMatches("vim_normal", "move_right", keySpec)
	}
	return m.keyMatches("editor", "move_right", keySpec)
}

func (m *Model) composerIsVimEnabled() bool {
	return m != nil && m.vimMode
}

// updateAgentsOverviewRenameEditorKey routes keys to the single-line rename
// editor. Vim normal mode is intentionally small but honors the composer's
// /vim setting: insert entry, h/l/0/$, x/delete, and Esc recovery.
func (m *Model) renameKey(msg keymsg.KeyMsg, keySpec string) bool {
	if m == nil || m.agentsOverview == nil || !m.agentsOverview.State.Renaming {
		return false
	}
	state := &m.agentsOverview.State
	if keySpec == "enter" {
		return false
	}
	if state.VimEnabled {
		if keySpec == "esc" {
			if state.VimInsert {
				state.VimInsert = false
				return true
			}
			m.agentsOverview.Cancel()
			return true
		}
		if !state.VimInsert {
			switch keySpec {
			case "i":
				state.VimInsert = true
			case "a":
				m.agentsOverview.MoveInputCursor(1)
				state.VimInsert = true
			case "shift-i":
				m.agentsOverview.SetInputCursor(0)
				state.VimInsert = true
			case "shift-a":
				m.agentsOverview.SetInputCursor(len([]rune(state.Input)))
				state.VimInsert = true
			case "h", "left":
				m.agentsOverview.MoveInputCursor(-1)
			case "l", "right":
				m.agentsOverview.MoveInputCursor(1)
			case "0", "home":
				m.agentsOverview.SetInputCursor(0)
			case "$", "end":
				m.agentsOverview.SetInputCursor(len([]rune(state.Input)))
			case "x", "delete":
				m.agentsOverview.DeleteInputAtCursor()
			}
			return true
		}
	}
	switch keySpec {
	case "esc":
		m.agentsOverview.Cancel()
		return true
	case "backspace":
		m.agentsOverview.Backspace()
		return true
	case "left":
		m.agentsOverview.MoveInputCursor(-1)
		return true
	case "right":
		m.agentsOverview.MoveInputCursor(1)
		return true
	case "home":
		m.agentsOverview.SetInputCursor(0)
		return true
	case "ctrl-a":
		m.agentsOverview.SetInputCursor(0)
		return true
	case "end":
		m.agentsOverview.SetInputCursor(len([]rune(state.Input)))
		return true
	}
	if msg.Type == keymsg.KeyRunes && !msg.Alt {
		for _, r := range msg.Runes {
			m.agentsOverview.TypeChar(r)
		}
		return true
	}
	// A non-text key that the rename editor does not own remains available to
	// Command Center actions (Rust 1d05b9851c rename_editor_owns_key).
	return m.agentsOverviewRenameEditorOwnsBinding(keySpec)
}

// forkAgentsOverviewSelection forks the selected conversation and opens the new
// session (Rust #49517 d42056091a, agents_overview fork_action ->
// event_dispatch AgentsOverviewForkThread). The fork runs through the same
// onSessionAction hook as `/fork`, so the host creates the child thread and the
// dashboard hands the new session back to the shell; an open side conversation
// must be closed first and a pending permission-profile switch blocks the fork,
// matching Rust's guards.
func (m *Model) forkAgentsOverviewSelection() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	threadID := strings.TrimSpace(m.agentsOverview.SelectedThreadID())
	if threadID == "" {
		return nil
	}
	if strings.TrimSpace(m.pendingServerProfile) != "" {
		m.agentsOverviewNotice = "Wait for permissions to update before forking."
		return nil
	}
	if m.inSideConversation() {
		m.agentsOverviewNotice = "Close the side conversation before forking a task."
		return nil
	}
	selection := codextui.SessionSelection{
		Kind:   codextui.SessionSelectionFork,
		Target: codextui.SessionTarget{BackendID: m.backendID, ThreadID: threadID},
	}
	// The fork runs off the update loop: the dashboard paints the progress
	// notice first, keeps its rows visible, and hands the new session back to
	// the shell when forkCurrentSessionMsg arrives (Rust repaints while the
	// fork is pending instead of blocking the key handler).
	m.forkInProgress = true
	m.agentsOverviewBusy = true
	m.agentsOverviewNotice = forkInProgressNotice
	return m.beginForkCommand(forkCurrentSessionMsg{
		selection:        selection,
		sourceThreadID:   threadID,
		origin:           forkOriginAgentsOverview,
		responseID:       "fork-agents-overview",
		responseOptionID: threadID,
	})
}

// toggleAgentsOverviewSharedAndDeviceUnpinCmd removes the shared pin first and
// then the device pin. A device cleanup failure keeps both visible so the next
// keypress can retry only the local cleanup.
func (m *Model) toggleAgentsOverviewSharedAndDeviceUnpinCmd(threadID string) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewTogglePin == nil {
		m.agentsOverview.SetPinPending(false)
		return nil
	}
	owner := m.backendID
	m.agentsOverviewPinBackend = owner
	return func() bubbletea.Msg {
		if err := m.onAgentsOverviewTogglePin(threadID, false); err != nil {
			return agentsOverviewSharedAndDevicePinMsg{threadID: threadID, err: err, backendID: owner}
		}
		if m.onAgentsOverviewToggleDevicePin != nil {
			return agentsOverviewSharedAndDevicePinMsg{threadID: threadID, sharedRemoved: true, deviceErr: m.onAgentsOverviewToggleDevicePin(threadID, false), backendID: owner}
		}
		return agentsOverviewSharedAndDevicePinMsg{threadID: threadID, sharedRemoved: true, backendID: owner}
	}
}

type agentsOverviewSharedAndDevicePinMsg struct {
	threadID      string
	sharedRemoved bool
	err           error
	deviceErr     error
	backendID     codextui.BackendID
}

func (m *Model) applyAgentsOverviewSharedAndDevicePin(message agentsOverviewSharedAndDevicePinMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || message.backendID != m.agentsOverviewPinBackend {
		return nil
	}
	m.agentsOverviewPinBackend = codextui.BackendID{}
	m.agentsOverview.SetPinPending(false)
	if message.err != nil {
		m.agentsOverviewNotice = "Failed to unpin task: " + message.err.Error()
		return nil
	}
	if !message.sharedRemoved {
		return nil
	}
	m.agentsOverview.ApplyPinChange(message.threadID, false)
	if message.deviceErr != nil {
		m.agentsOverviewNotice = "Still pinned on this device. Unpin again to remove the device pin."
		return nil
	}
	m.agentsOverview.ApplyDevicePinChange(message.threadID, false)
	if message.backendID != m.backendID {
		return nil
	}
	return m.refreshAgentsOverviewCmd()
}

// toggleAgentsOverviewDevicePinCmd persists a pin in the device-local store.
func (m *Model) toggleAgentsOverviewDevicePinCmd(threadID string, pinned bool) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewToggleDevicePin == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	owner := m.backendID
	m.agentsOverviewPinBackend = owner
	return func() bubbletea.Msg {
		return agentsOverviewDevicePinMsg{threadID: threadID, pinned: pinned, err: m.onAgentsOverviewToggleDevicePin(threadID, pinned), backendID: owner}
	}
}

type agentsOverviewDevicePinMsg struct {
	threadID  string
	pinned    bool
	err       error
	backendID codextui.BackendID
}

func (m *Model) applyAgentsOverviewDevicePin(message agentsOverviewDevicePinMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	if message.backendID != m.agentsOverviewPinBackend {
		return nil
	}
	m.agentsOverviewPinBackend = codextui.BackendID{}
	m.agentsOverview.SetPinPending(false)
	if message.err != nil {
		m.agentsOverviewNotice = "Failed to update device pin: " + message.err.Error()
		return nil
	}
	m.agentsOverview.ApplyDevicePinChange(message.threadID, message.pinned)
	m.cancelAgentsOverviewRefresh(message.backendID)
	if message.backendID != m.backendID {
		return nil
	}
	return m.refreshAgentsOverviewCmd()
}

// toggleAgentsOverviewPinCmd pins or unpins one task in the shared thread
// section (Rust #51500 toggle_agents_overview_pin).
func (m *Model) toggleAgentsOverviewPinCmd(threadID string, pinned bool) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewTogglePin == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	owner := m.backendID
	m.agentsOverviewPinBackend = owner
	return func() bubbletea.Msg {
		return agentsOverviewPinMsg{
			threadID:  threadID,
			pinned:    pinned,
			err:       m.onAgentsOverviewTogglePin(threadID, pinned),
			backendID: owner,
		}
	}
}

// applyAgentsOverviewPin completes a pin/unpin request (Rust #51500
// complete_agents_overview_pin): the local pin order is updated on success, the
// failure is reported inline, and the dashboard refreshes the shared list so
// pins from outside the recent-task window appear.
func (m *Model) applyAgentsOverviewPin(message agentsOverviewPinMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	// Rust #61596: a completion belongs to the backend that started the pin.
	if message.backendID != m.agentsOverviewPinBackend {
		return nil
	}
	m.agentsOverviewPinBackend = codextui.BackendID{}
	m.agentsOverview.SetPinPending(false)
	if message.err != nil {
		text := strings.TrimSpace(message.err.Error())
		if text == "" {
			text = "unknown error"
		}
		verb := "pin"
		if !message.pinned {
			verb = "unpin"
		}
		m.agentsOverviewNotice = "Failed to " + verb + " task: " + text
		return nil
	}
	m.agentsOverview.ApplyPinChange(message.threadID, message.pinned)
	m.cancelAgentsOverviewRefresh(message.backendID)
	if message.backendID != m.backendID {
		return nil
	}
	return m.refreshAgentsOverviewCmd()
}

// newAgentsOverviewWorktreeCmd creates a worktree from the selected project's
// default branch and switches to the blank session started inside it (Rust
// #45276). The dashboard shows progress and pauses its actions meanwhile.
func (m *Model) newAgentsOverviewWorktreeCmd() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewNewWorktree == nil || m.agentsOverviewBusy {
		return nil
	}
	if m.agentsOverviewNotice != "" {
		return nil
	}
	cwd := strings.TrimSpace(m.agentsOverview.State.Input)
	if cwd == "" {
		if row := m.agentsOverview.SelectedRow(); row != nil {
			cwd = strings.TrimSpace(row.CWD)
		}
	}
	m.agentsOverviewBusy = true
	m.agentsOverview.SetCreatingWorktree(true)
	return func() bubbletea.Msg {
		response, err := m.onAgentsOverviewNewWorktree(cwd)
		return agentsOverviewNewWorktreeMsg{response: response, err: err}
	}
}

// applyAgentsOverviewNewWorktree attaches to the session started in a freshly
// created worktree, or reports why the worktree session could not start.
func (m *Model) applyAgentsOverviewNewWorktree(message agentsOverviewNewWorktreeMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.agentsOverviewBusy = false
	if m.agentsOverview != nil {
		m.agentsOverview.SetCreatingWorktree(false)
	}
	if message.err != nil || strings.TrimSpace(message.response.Entry.ThreadID) == "" {
		text := strings.TrimSpace(message.err.Error())
		if text == "" {
			text = "the server returned no thread id"
		}
		if notice, ok := m.agentsOverviewShutdownNotice(text); ok {
			m.agentsOverviewNotice = notice
			m.refreshTranscript()
			return nil
		}
		// Rust reports the worktree session failure verbatim (the app layer already
		// prefixes the start failure with "Failed to start session: "), so the
		// notice must not add a second prefix.
		m.agentsOverviewNotice = text
		m.refreshTranscript()
		return nil
	}
	return m.applyAgentsOverviewNewSession(agentsOverviewNewSessionMsg{response: message.response})
}

// newAgentsOverviewSessionCmd starts a blank session in the selected checkout
// without sending a turn, so running agents keep running (Rust #45255, the `n`
// shortcut).
func (m *Model) newAgentsOverviewSessionCmd() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewNewSession == nil || m.agentsOverviewBusy {
		return nil
	}
	if strings.TrimSpace(m.pendingServerProfile) != "" {
		m.agentsOverviewNotice = "Wait for permissions to update before switching tasks."
		return nil
	}
	// Rust #45255 returns early while offline or when the list is showing a
	// connection notice: a new session needs the app server.
	if m.agentsOverviewNotice != "" {
		return nil
	}
	cwd := ""
	if m.agentsOverview.State.Grouping == agentsoverview.GroupingProject ||
		m.agentsOverview.State.Grouping == agentsoverview.GroupingDirectory {
		if row := m.agentsOverview.SelectedRow(); row != nil {
			cwd = strings.TrimSpace(row.CWD)
		}
	}
	m.agentsOverviewBusy = true
	m.agentsOverviewAttachments = cloneComposerAttachments(m.attachments)
	return func() bubbletea.Msg {
		response, err := m.onAgentsOverviewNewSession(cwd)
		return agentsOverviewNewSessionMsg{response: response, err: err}
	}
}

// applyAgentsOverviewNewSession attaches to the session the dashboard just
// started. The started thread has no rollout, so its snapshot is retained and
// reused when the dashboard re-opens it before the first turn (Rust
// agents_overview.blank_sessions).
func (m *Model) applyAgentsOverviewNewSession(message agentsOverviewNewSessionMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.agentsOverviewBusy = false
	// Rust #42428: a prompt composed in the command center is sent as the new
	// session's first turn; a failed start puts it back in the composer.
	prompt := m.agentsOverviewPendingDispatch
	m.agentsOverviewPendingDispatch = ""
	if message.err != nil {
		text := strings.TrimSpace(message.err.Error())
		if text == "" {
			text = "unknown error"
		}
		if notice, ok := m.agentsOverviewShutdownNotice(text); ok {
			m.agentsOverviewNotice = notice
			m.restoreAgentsOverviewPrompt(prompt)
			return nil
		}
		m.agentsOverviewNotice = "Failed to start session: " + text
		m.restoreAgentsOverviewPrompt(prompt)
		return nil
	}
	threadID := strings.TrimSpace(message.response.Entry.ThreadID)
	if threadID == "" {
		m.agentsOverviewNotice = "Failed to start session: the server returned no thread id"
		m.restoreAgentsOverviewPrompt(prompt)
		return nil
	}
	m.setAgentsOverviewBlankSession(threadID, message.response)
	// Rust #51510 (session_lifecycle.rs): a new thread adopts the *staged* local
	// settings instead of re-deriving them from a configuration reload that may
	// have failed, so live preferences survive into the new session.
	m.applyLocalSettings(m.localSettings)
	if len(m.agentsOverviewAttachments) > 0 {
		m.attachments = cloneComposerAttachments(m.agentsOverviewAttachments)
		m.agentsOverviewAttachments = nil
	}
	// Rust attaches a new session with a fresh chat widget, so the composer
	// starts empty unless a command-center task is being dispatched.
	m.agentsOverviewPendingDraftShellMode = nil
	if prompt != "" {
		draft := prompt
		m.agentsOverviewPendingDraft = &draft
	} else {
		empty := ""
		m.agentsOverviewPendingDraft = &empty
	}
	m.agentsOverviewPendingDraftPastes = nil
	m.closeAgentsOverview()
	m.applyAgentSwitchResult(AgentSwitchResultMsg{ThreadID: threadID, Response: message.response})
	if prompt != "" {
		return bubbletea.Batch(m.refreshStatusControlsCmd(), m.submitComposer())
	}
	return m.refreshStatusControlsCmd()
}

// agentsOverviewShutdownNotice mirrors Rust #52721 for servers that omit the
// structured `serverShuttingDown` reason. The exact legacy draining message is
// required so unrelated invalid requests are not misclassified.
func (m *Model) agentsOverviewShutdownNotice(text string) (string, bool) {
	const legacyDrainingMessage = "Server is draining; retry after reconnecting"
	text = strings.TrimSpace(text)
	rest := ""
	switch {
	case text == legacyDrainingMessage:
	case strings.HasPrefix(text, legacyDrainingMessage+" "):
		rest = strings.TrimSpace(strings.TrimPrefix(text, legacyDrainingMessage))
	case text == "Failed to start session: "+legacyDrainingMessage:
		return m.agentsOverviewShutdownNotice(legacyDrainingMessage)
	case strings.HasPrefix(text, "Failed to start session: "+legacyDrainingMessage+" "):
		rest = strings.TrimSpace(strings.TrimPrefix(text, "Failed to start session: "+legacyDrainingMessage))
	default:
		return "", false
	}
	message := "New sessions are paused while active turns finish or are canceled. The default shutdown wait is up to one minute."
	embedded := m != nil && m.localSession && !m.localDaemonSession && !m.remoteAppServer
	if !embedded {
		message += " If the server restarts, Codex will reconnect automatically."
	}
	if rest != "" {
		message += " " + rest
	}
	return "Codex's background server is shutting down: " + message, true
}

// SetAgentsOverviewBlankSession records a started session whose live snapshot
// must be reused until its first turn materializes a rollout.
func (m *Model) setAgentsOverviewBlankSession(threadID string, response AgentThreadSwitchResponse) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	if m.agentsOverviewBlankSessions == nil {
		m.agentsOverviewBlankSessions = map[string]AgentThreadSwitchResponse{}
	}
	m.agentsOverviewBlankSessions[threadID] = response
}

// clearAgentsOverviewBlankSession drops a started session once it can be
// resumed normally: its first turn started, or it was closed/archived/deleted.
func (m *Model) clearAgentsOverviewBlankSession(threadID string) {
	if m == nil || len(m.agentsOverviewBlankSessions) == 0 {
		return
	}
	delete(m.agentsOverviewBlankSessions, strings.TrimSpace(threadID))
}

func (m *Model) stopAgentsOverviewCmd(threadID string) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewStop == nil || strings.TrimSpace(threadID) == "" || m.agentsOverviewBusy {
		return nil
	}
	m.agentsOverviewBusy = true
	return func() bubbletea.Msg {
		err := m.onAgentsOverviewStop(threadID)
		return agentsOverviewStopMsg{err: err}
	}
}

func (m *Model) renameAgentsOverviewCmd(name string) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil || m.onAgentsOverviewRename == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	threadID := m.agentsOverview.SelectedThreadID()
	if threadID == "" {
		return nil
	}
	m.agentsOverviewBusy = true
	return func() bubbletea.Msg {
		err := m.onAgentsOverviewRename(threadID, name)
		return agentsOverviewRenameMsg{err: err}
	}
}

// openAgentsOverviewLifecycleConfirmation shows the archive/delete confirmation
// with Cancel selected by default (Rust #44433).
func (m *Model) openAgentsOverviewLifecycleConfirmation(action agentsOverviewLifecycleAction) {
	if m == nil || m.agentsOverview == nil || m.agentsOverviewBusy {
		return
	}
	threadID := m.agentsOverview.SelectedThreadID()
	if threadID == "" {
		return
	}
	name := "Untitled task"
	selectedRow := m.agentsOverview.SelectedRow()
	if selectedRow != nil {
		name = selectedRow.Title()
	}
	isCloudArchive := action == agentsOverviewActionArchive &&
		(m.threadLabelCloud(threadID, m.backendID) || (selectedRow != nil && selectedRow.Cloud))
	title := "Archive \"" + name + "\"?"
	body := "This stops any running work in this task and its child agents, then archives them. Their history can be restored from the resume picker."
	confirmLabel := "Archive task and child agents"
	if isCloudArchive {
		// Rust #70011: Cloud archives act on the selected conversation only
		// and leave child agents unchanged.
		body = "This stops any running work in this task and archives it. Child agents stay unchanged. Its history can be restored from the resume picker."
		confirmLabel = "Archive task"
	}
	if action == agentsOverviewActionDelete {
		title = "Permanently delete \"" + name + "\"?"
		body = "This stops running work and permanently deletes this task, its child agents, and its saved side chats."
		confirmLabel = "Permanently delete task and history"
	}
	m.agentsOverviewLifecycle = &agentsOverviewLifecycleRequest{threadID: threadID, action: action, cloud: isCloudArchive}
	m.openModal(ModalRequestMsg{
		ID:    agentsOverviewLifecycleModalID,
		Kind:  ModalKindAgents,
		Title: title,
		Body:  body,
		Options: []ModalOption{
			{ID: "cancel", Label: "Cancel", Description: "Keep this task"},
			// Rust #44744: archiving acts on the first confirmation; permanent
			// deletion keeps an explicit second confirmation.
			{ID: "confirm", Label: confirmLabel, Description: "Run the confirmed lifecycle action", RequireConfirmation: action == agentsOverviewActionDelete},
		},
	})
}

func (m *Model) applyAgentsOverviewLifecycleOption(optionID string) bubbletea.Cmd {
	request := m.agentsOverviewLifecycle
	m.agentsOverviewLifecycle = nil
	if request == nil {
		return nil
	}
	if optionID != "confirm" {
		m.notice = ""
		return nil
	}
	return m.runAgentsOverviewLifecycleCmd(request)
}

func (m *Model) runAgentsOverviewLifecycleCmd(request *agentsOverviewLifecycleRequest) bubbletea.Cmd {
	if m == nil || request == nil || m.agentsOverviewBusy || strings.TrimSpace(request.threadID) == "" {
		return nil
	}
	progress := "Archiving task\u2026"
	runAvailable := m.onAgentsOverviewArchive != nil
	if request.action == agentsOverviewActionDelete {
		progress = "Deleting task\u2026"
		runAvailable = m.onAgentsOverviewDelete != nil
	}
	if !runAvailable {
		m.agentsOverviewNotice = "The agents dashboard is unavailable in this runtime."
		return nil
	}
	m.agentsOverviewBusy = true
	// Rust #53908: hide the affected task immediately and keep the dashboard
	// browsable while the server completes the request.
	progress += "  You can still browse."
	m.agentsOverviewLifecycleProgress = progress
	m.agentsOverviewLifecycle = request
	action := request.action
	threadID := request.threadID
	if m.agentsOverview != nil {
		removed := map[string]struct{}{strings.TrimSpace(threadID): {}}
		m.agentsOverview.PrepareRemoval(removed)
		m.agentsOverview.HideThread(threadID)
	}
	m.refreshTranscript()
	cloud := request.cloud
	return func() bubbletea.Msg {
		var err error
		if action == agentsOverviewActionDelete {
			err = m.onAgentsOverviewDelete(threadID)
		} else {
			err = m.onAgentsOverviewArchive(threadID)
		}
		return agentsOverviewLifecycleMsg{threadID: threadID, action: action, cloud: cloud, err: err}
	}
}

// applyAgentsOverviewLifecycleResult finishes an archive/delete RPC (Rust
// #44433): refresh the dashboard, keep it open when the current task was
// removed, and report failures without dropping the attachment or draft.
func (m *Model) applyAgentsOverviewLifecycleResult(msg agentsOverviewLifecycleMsg) bubbletea.Cmd {
	m.agentsOverviewLifecycleProgress = ""
	m.agentsOverviewBusy = false
	m.agentsOverviewLifecycle = nil
	if msg.err != nil {
		// The read may have started before the failed mutation; discard it so
		// stale task state cannot land afterwards (Rust #61596).
		m.cancelAgentsOverviewRefresh(m.backendID)
		label := "archive"
		if msg.action == agentsOverviewActionDelete {
			label = "delete"
		}
		if m.agentsOverview != nil {
			m.agentsOverview.UnhideThread(msg.threadID)
		}
		if msg.action == agentsOverviewActionArchive && msg.cloud && strings.TrimSpace(msg.err.Error()) == cloudArchiveSignInChanged {
			m.agentsOverviewNotice = archiveSignInError
		} else {
			m.agentsOverviewNotice = "Failed to " + label + " task: " + strings.TrimSpace(msg.err.Error())
		}
		m.refreshTranscript()
		return nil
	}
	m.agentsOverviewNotice = ""
	m.noteAgentsOverviewRemovedThread(msg.threadID)
	if m.agentsOverviewRemoved == nil {
		m.agentsOverviewRemoved = map[string]bool{}
	}
	m.agentsOverviewRemoved[strings.TrimSpace(msg.threadID)] = true
	// Rust #50505: choose the adjacent surviving task before the refresh can
	// rebuild the list without the removed task, so archiving or deleting the
	// selected task cannot jump the selection to the top of the list.
	if m.agentsOverview != nil {
		m.agentsOverview.PrepareRemoval(map[string]struct{}{strings.TrimSpace(msg.threadID): {}})
	}
	// Rust #45255: a removed task drops its retained (unmaterialized) session.
	m.clearAgentsOverviewBlankSession(msg.threadID)
	m.dropPendingSteersForThread(msg.threadID)
	var agentCmd bubbletea.Cmd
	if msg.action == agentsOverviewActionArchive {
		if msg.cloud {
			// Rust #70011: Cloud archives remove only the selected task; child
			// agents remain visible and are not marked archived.
			agentCmd = m.setAgentPickerThreadVisibilitySingle(msg.threadID, true)
		} else {
			agentCmd = m.setAgentPickerThreadVisibility(msg.threadID, true)
		}
	} else if msg.action == agentsOverviewActionDelete {
		m.removeAgentEntry(msg.threadID)
	}
	// Removing the current task leaves the dashboard open but unattached.
	if m.State != nil && strings.TrimSpace(m.State.ThreadID) == strings.TrimSpace(msg.threadID) {
		m.switchThreadID("")
		m.State.SetThreadName("")
	}
	if m.agentsOverview != nil {
		m.agentsOverview.UnhideThread(msg.threadID)
	}
	// Reads started before the mutation can carry stale task or approval state.
	m.cancelAgentsOverviewRefresh(m.backendID)
	refreshCmd := m.refreshAgentsOverviewCmd()
	if agentCmd == nil {
		return refreshCmd
	}
	if refreshCmd == nil {
		return agentCmd
	}
	return bubbletea.Batch(agentCmd, refreshCmd)
}

// openAgentsOverviewThread closes the dashboard and attaches to the selected
// root session through the same switch-agent path used by the subagent
// picker (Rust select_agents_overview_thread). The current thread's composer
// draft is preserved per-thread and the target thread's saved draft is
// restored after the switch completes (Rust input_states / restore).
func (m *Model) openAgentsOverviewThread(threadID string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if m.currentThreadArchivePending(threadID) {
		// Rust #61619 ignores a selection for a task that is still being
		// archived; the row is hidden until the request resolves.
		m.notice = "This task is still being archived."
		return nil
	}
	current := ""
	if m.State != nil {
		current = strings.TrimSpace(m.State.ThreadID)
	}
	if threadID != "" && threadID != current && strings.TrimSpace(m.pendingServerProfile) != "" {
		m.addErrorHistoryMessage("Wait for permissions to update before switching tasks.")
		m.refreshTranscript()
		m.closeAgentsOverview()
		return nil
	}
	// Rust #63146: the destination's replay can outlast the press window, so
	// extend the held-key guard before the switch stops painting the dashboard.
	m.rearmActivationKeyGuard()
	// Rust #67936: snapshot the auto-close decision before the resume replaces
	// the local settings, and before the dashboard can be reopened.
	if m.agentsOverview != nil {
		m.suppressCurrentViewKeyUntilRelease()
	}
	selection := m.agentsOverviewDockedSelection(threadID)
	// Rust #44424: explicitly resuming a task clears its local hide.
	if m.agentsOverview != nil {
		m.agentsOverview.UnhideThread(threadID)
	}
	delete(m.agentsOverviewHidden, threadID)
	if threadID == "" {
		m.closeAgentsOverview()
		m.notice = "This session is no longer available."
		return nil
	}
	// Rust #66360: an archived task opens like any other, so its history is
	// readable before the user decides to restore it. The server reports the
	// restriction, and U in the archived view restores and resumes it.
	if m.agentsOverview != nil && m.agentsOverview.State.Searching {
		// Keep the query available until the destination opens; a failed open
		// leaves the query and its matches in place.
		m.agentsOverviewSelectedSearchThread = threadID
	}
	if threadID == current {
		m.notice = "Already showing this session."
		if !m.keepDockedAgentsOverviewAfterOpen() {
			m.closeAgentsOverview()
		}
		return nil
	}
	// Rust select_agents_overview_thread: preserve the current thread's
	// composer draft so returning to it restores what was being composed. The
	// composer is empty here (the /agents slash command consumed it), but the
	// capture keeps the per-thread draft map consistent across chained
	// switches and mirrors the Rust input_states lifecycle.
	if current != "" && current != threadID {
		m.captureAgentsOverviewDraft(current)
	}
	m.agentsOverviewPendingDraftShellMode = nil
	if saved, ok := m.agentsOverviewDrafts[threadID]; ok {
		if mode, exists := m.agentsOverviewDraftShellModes[threadID]; exists {
			m.agentsOverviewPendingDraftShellMode = &mode
		}
		delete(m.agentsOverviewDraftShellModes, threadID)
		draft := saved
		m.agentsOverviewPendingDraft = &draft
		m.agentsOverviewPendingDraftPastes = append([]composerPendingPaste(nil), m.agentsOverviewDraftPastes[threadID]...)
		delete(m.agentsOverviewDrafts, threadID)
		delete(m.agentsOverviewDraftPastes, threadID)
	} else {
		// Rust builds a fresh chat widget when attaching to a thread without
		// a preserved input state, so the composer starts empty instead of
		// carrying the previous thread's draft.
		empty := ""
		m.agentsOverviewPendingDraft = &empty
	}
	if blank, ok := m.agentsOverviewBlankSessions[threadID]; ok {
		// A session started from the command center has no rollout yet, so
		// thread/resume would fail; reuse its live snapshot instead (Rust #45255
		// agents_overview.blank_sessions).
		if !m.keepDockedAgentsOverviewAfterOpen() {
			m.closeAgentsOverview()
			m.applyAgentSwitchResult(AgentSwitchResultMsg{ThreadID: threadID, Response: blank})
			return m.refreshStatusControlsCmd()
		}
		m.applyAgentSwitchResult(AgentSwitchResultMsg{ThreadID: threadID, Response: blank})
		m.finishAgentsOverviewDockedSelection(selection)
		return m.refreshStatusControlsCmd()
	}
	if m.onSwitchAgent != nil {
		// Rust #63146: keep the outgoing command-center frame visible and mark
		// the row while the destination loads; AgentSwitchResultMsg closes it.
		if m.agentsOverview != nil {
			m.agentsOverview.MarkOpening(threadID)
		}
		m.agentsOverviewOpening = threadID
		m.agentsOverviewPendingDockSelection = &selection
		return m.applyAgentModalOption(threadID)
	}
	if m.keepDockedAgentsOverviewAfterOpen() {
		m.agentsOverviewPendingDockSelection = &selection
	} else {
		m.closeAgentsOverview()
	}
	return m.applyAgentModalOption(threadID)
}

// finishAgentsOverviewSelectedSearch ends the history query once its selected
// result opened (Rust #66360 finish_selected_search). A failed open keeps it.
func (m *Model) finishAgentsOverviewSelectedSearch(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || strings.TrimSpace(m.agentsOverviewSelectedSearchThread) != threadID {
		return
	}
	m.agentsOverviewSelectedSearchThread = ""
	if m.agentsOverview == nil {
		return
	}
	if m.agentsOverview.State.Searching {
		m.agentsOverview.State.Search = ""
		m.agentsOverview.State.Searching = false
		m.resetAgentsOverviewCursorStyle()
	}
}

// markAgentsOverviewThreadRestored clears a listed archive flag after the thread
// attached, so the overview stops calling a live task archived when a restore
// notification never arrived (Rust #66360 update_archived_thread).
func (m *Model) markAgentsOverviewThreadRestored(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	delete(m.archivedAgentThreads, threadID)
	if m.agentsOverview == nil {
		return
	}
	for index := range m.agentsOverview.Rows {
		row := &m.agentsOverview.Rows[index]
		if strings.TrimSpace(row.ThreadID) == threadID && row.Archived {
			row.Archived = false
		}
	}
}

// captureAgentsOverviewDraft stores the composer draft for a thread so it can
// be restored when the dashboard re-attaches to it (Rust input_states). The
// textarea has no read API for the cursor column, so the draft is the
// composer value (the cursor lands at the end on restore).
func (m *Model) captureAgentsOverviewDraft(threadID string) {
	if m == nil {
		return
	}
	if threadID == "" {
		return
	}
	if m.agentsOverviewDrafts == nil {
		m.agentsOverviewDrafts = map[string]string{}
	}
	draft := m.composerText()
	if strings.TrimSpace(draft) == "" && len(m.pendingPastes) == 0 {
		delete(m.agentsOverviewDrafts, threadID)
		delete(m.agentsOverviewDraftShellModes, threadID)
		delete(m.agentsOverviewDraftPastes, threadID)
		return
	}
	m.agentsOverviewDrafts[threadID] = draft
	if m.agentsOverviewDraftShellModes == nil {
		m.agentsOverviewDraftShellModes = map[string]bool{}
	}
	m.agentsOverviewDraftShellModes[threadID] = m.isBangShellCommand()
	if len(m.pendingPastes) == 0 {
		delete(m.agentsOverviewDraftPastes, threadID)
		return
	}
	if m.agentsOverviewDraftPastes == nil {
		m.agentsOverviewDraftPastes = map[string][]composerPendingPaste{}
	}
	m.agentsOverviewDraftPastes[threadID] = append([]composerPendingPaste(nil), m.pendingPastes...)
}

// restorePendingAgentsOverviewDraft applies the saved draft for the thread
// the dashboard just attached to (Rust restore_thread_input_state). It is
// invoked from the switch-result path after a successful attach.
func (m *Model) restorePendingAgentsOverviewDraft() {
	if m == nil || m.agentsOverviewPendingDraft == nil {
		return
	}
	draft := *m.agentsOverviewPendingDraft
	mode := m.agentsOverviewPendingDraftShellMode
	m.agentsOverviewPendingDraft = nil
	m.agentsOverviewPendingDraftShellMode = nil
	if mode != nil {
		m.setComposerPromptWithMode(draft, *mode)
	} else {
		m.setComposerPrompt(draft)
	}
	m.restorePendingPastes(m.agentsOverviewPendingDraftPastes)
	m.agentsOverviewPendingDraftPastes = nil
}

// discardPendingAgentsOverviewDraft drops a pending draft after a failed
// switch so it is not restored onto the wrong thread later.
func (m *Model) discardPendingAgentsOverviewDraft() {
	if m != nil {
		m.agentsOverviewPendingDraft = nil
		m.agentsOverviewPendingDraftShellMode = nil
	}
}

func (m *Model) closeAgentsOverview() {
	if m == nil {
		return
	}
	m.resetAgentsOverviewCursorStyle()
	if m.agentsOverview != nil {
		m.agentsOverviewHidden = m.agentsOverview.HiddenThreads()
		// Rust keeps workspace.view alive while workspace.fraction decays,
		// so retain the painted dock column for the closing slide.
		m.snapshotClosingAgentsOverviewDock()
	}
	m.agentsOverview = nil
	if m.agentsOverviewWorkspaceSubscription != nil {
		m.agentsOverviewWorkspaceSubscription.Close()
		m.agentsOverviewWorkspaceSubscription = nil
	}
	m.agentsOverviewDockFocus = ""
	m.agentsOverviewOpening = ""
	m.agentsOverviewPolling = false
	m.agentsOverviewNotice = ""
	m.agentsOverviewBusy = false
	m.agentsOverviewRefresh++
	m.agentsOverviewPending = false
	m.agentsOverviewInflight = false
	m.agentsOverviewInflightFor = codextui.BackendID{}
	m.agentsOverviewPinBackend = codextui.BackendID{}
	m.agentsOverviewLifecycle = nil
	m.agentsOverviewLifecycleProgress = ""
	m.refreshTranscript()
}

// agentsOverviewCursorStyleSequence mirrors Rust #50216: the shared rename
// editor uses a steady bar while Vim Insert is active and returns to the
// terminal's default user shape otherwise.
func (m *Model) agentsOverviewCursorStyleSequence() string {
	if m == nil {
		return ""
	}
	desired := m.agentsOverview != nil &&
		m.agentsOverview.State.Renaming &&
		m.agentsOverview.State.VimEnabled &&
		m.agentsOverview.State.VimInsert
	if desired == m.agentsOverviewCursorBar {
		return ""
	}
	m.agentsOverviewCursorBar = desired
	if desired {
		return "\x1b[6 q"
	}
	return "\x1b[0 q"
}

func (m *Model) resetAgentsOverviewCursorStyle() {
	if m == nil || !m.agentsOverviewCursorBar {
		return
	}
	m.agentsOverviewCursorBar = false
	if m.petRuntime != nil && m.petRuntime.out != nil {
		m.petRuntime.mu.Lock()
		_, _ = m.petRuntime.out.Write([]byte("\x1b[0 q"))
		m.petRuntime.mu.Unlock()
	}
}

// renderAgentsOverview renders the dashboard full-screen (Rust: full-screen
// dashboard opened by /agents).
func (m *Model) renderAgentsOverview() string {
	if m == nil || m.agentsOverview == nil {
		return ""
	}
	m.syncAgentsOverviewRenderState()
	return strings.Join(m.agentsOverview.RenderStyled(m.width, m.height), "\n")
}

// syncAgentsOverviewRenderState refreshes the view fields the dashboard reads
// right before a render, shared by the full-screen and docked paths.
func (m *Model) syncAgentsOverviewRenderState() {
	if m == nil || m.agentsOverview == nil {
		return
	}
	m.agentsOverview.Notice = strings.TrimSpace(m.agentsOverviewNotice)
	if m.agentsOverview.Notice == "" {
		m.agentsOverview.Notice = strings.TrimSpace(m.agentsOverviewServerVersionNotice)
	}
	if progress := strings.TrimSpace(m.agentsOverviewLifecycleProgress); progress != "" && strings.TrimSpace(m.agentsOverviewNotice) == "" {
		m.agentsOverview.Notice = progress
	}
	m.agentsOverview.KeyChordHints = m.agentsOverviewKeyChordHints()
	m.agentsOverview.FilterHint = m.agentsOverviewFilterHint()
	m.agentsOverview.Loading = (m.agentsOverviewInflight || m.agentsOverviewPending) && len(m.agentsOverview.Rows) == 0
	// Rust #62990: the docked center paints a second status and branch line
	// per task.
	m.agentsOverview.DockOpen = m.agentsOverviewDockOpen()
	m.agentsOverview.DockFocused = m.agentsOverviewDockOpen() && m.agentsOverviewDockFocus == agentsOverviewDockCenter
	m.agentsOverview.HintMode = agentsoverview.HintModeActive
	m.agentsOverview.FocusHint = ""
	if m.agentsOverview.DockOpen && !m.agentsOverview.DockFocused {
		m.agentsOverview.HintMode = agentsoverview.HintModeInactive
		if hint := m.agentsOverviewFocusHint(); hint != "" {
			m.agentsOverview.HintMode = agentsoverview.HintModeFocusable
			m.agentsOverview.FocusHint = hint
		}
	}
	m.syncAgentsOverviewHintAvailability()
}

func (m *Model) agentsOverviewFocusHint() string {
	if m == nil {
		return ""
	}
	bindings, _, custom := codextui.ResolvedKeymapBindings(m.keymapConfig, "global", "open_agents")
	if custom {
		for _, binding := range bindings {
			if completion, ok := codextui.LeaderSpecCompletion(binding); ok {
				prefixes, err := codextui.LeaderKeybindings(m.keymapConfig)
				if err == nil && len(prefixes) > 0 {
					return codextui.KeybindingDisplayLabel(prefixes[0] + " " + completion)
				}
				continue
			}
			if strings.TrimSpace(binding) != "" {
				return codextui.KeybindingDisplayLabel(binding)
			}
		}
		return ""
	}
	prefixes, err := codextui.LeaderKeybindings(m.keymapConfig)
	if err != nil || len(prefixes) == 0 {
		return ""
	}
	prefix := prefixes[0]
	actions, _, ok := m.leaderBindingsFor(prefix, nil)
	if !ok || actions["a"] != "global.open_agents" {
		return ""
	}
	return codextui.KeybindingDisplayLabel(prefix + " a")
}

func (m *Model) syncAgentsOverviewHintAvailability() {
	if m == nil || m.agentsOverview == nil {
		return
	}
	for _, item := range []struct {
		viewAction string
		context    string
		action     string
	}{
		{agentsoverview.ShortcutHintAccept, "list", "accept"},
		{agentsoverview.ShortcutHintCancel, "list", "cancel"},
		{agentsoverview.ShortcutHintToggleGrouping, "agents", "toggle_grouping"},
	} {
		bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, item.context, item.action)
		available := len(bindings) > 0
		if available && (m.agentsOverview.State.Searching || m.agentsOverview.State.Renaming) {
			available = m.agentsOverviewEditingAllowsBinding(item.action, bindings[0])
		}
		m.agentsOverview.SetShortcutAvailable(item.viewAction, available)
	}
}

func (m *Model) agentsOverviewEditingAllowsBinding(action string, binding string) bool {
	binding = strings.TrimSpace(binding)
	if binding == "" || m == nil || m.agentsOverview == nil {
		return false
	}
	plain := agentsOverviewPlainTextBinding(binding)
	if action == "cancel" {
		return true
	}
	if action == "accept" {
		return !plain
	}
	if m.agentsOverview.State.Renaming {
		return !m.agentsOverviewRenameEditorOwnsBinding(binding)
	}
	return !plain && binding != "backspace"
}

func agentsOverviewPlainTextBinding(binding string) bool {
	parts := strings.Fields(strings.ToLower(strings.TrimSpace(binding)))
	if len(parts) != 1 {
		return false
	}
	key := parts[0]
	if strings.Contains(key, "ctrl-") || strings.Contains(key, "alt-") || strings.Contains(key, "super-") {
		return false
	}
	key = strings.TrimPrefix(key, "shift-")
	return len([]rune(key)) == 1 || key == "space"
}

func (m *Model) agentsOverviewRenameEditorOwnsBinding(binding string) bool {
	context := "editor"
	if m.agentsOverview.State.VimEnabled && !m.agentsOverview.State.VimInsert {
		context = "vim_normal"
	}
	for _, action := range codextui.KeymapActions(codextui.KeymapActionFilter{}) {
		if action.Context == context && codextui.KeymapActionHasBinding(m.keymapConfig, context, action.Action, binding) {
			return true
		}
	}
	return agentsOverviewPlainTextBinding(binding)
}

// agentsOverviewFilterKeyAvailable reports whether key is free to drive the
// status-tab cycle (Rust #46839 center_shortcut_keys precedence).
func (m *Model) agentsOverviewFilterKeyAvailable(key string) bool {
	return !m.agentsOverviewListKeyBound(key)
}

func (m *Model) agentsOverviewFilterHint() string {
	if m == nil {
		return ""
	}
	keys := make([]string, 0, 2)
	if m.agentsOverviewFilterKeyAvailable("tab") {
		keys = append(keys, "tab")
	}
	if m.agentsOverviewFilterKeyAvailable("shift-tab") {
		keys = append(keys, "shift+tab")
	}
	if len(keys) == 0 {
		return ""
	}
	return strings.Join(keys, "/") + " filter"
}

func (m *Model) agentsOverviewKeyChordHints() []agentsoverview.KeyChordHint {
	if m == nil {
		return nil
	}
	keys := strings.TrimSpace(m.pendingKeyChordPrefix)
	if keys == "" {
		return nil
	}
	return []agentsoverview.KeyChordHint{{Keys: keys, Action: "chord\u2026"}}
}

// activateAgentsOverviewSelection runs the action of the selected row, shared
// by Enter and a pointer click (Rust #62990 click_row activates the clicked
// task).
func (m *Model) activateAgentsOverviewSelection() bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	name := strings.TrimSpace(m.agentsOverview.State.Input)
	switch action := m.agentsOverview.Activate(); action {
	case agentsoverview.ActionRenameThread:
		return m.renameAgentsOverviewCmd(name)
	case agentsoverview.ActionOpenThread:
		return m.openAgentsOverviewThread(m.agentsOverview.SelectedThreadID())
	case agentsoverview.ActionShowMore:
		return m.showMoreAgentsOverviewCmd()
	}
	return nil
}

// updateAgentsOverviewMouse selects and opens the task painted under a left
// click. Rust #62990 click_row moves focus to the list and activates the row;
// metadata editors, help, lifecycle work and modals keep their input.
func (m *Model) updateAgentsOverviewMouse(msg mousemsg.MouseMsg) (bubbletea.Cmd, bool) {
	if m == nil || m.agentsOverview == nil {
		return nil, false
	}
	if msg.Action != mousemsg.MouseActionPress || msg.Button != mousemsg.MouseButtonLeft {
		return nil, false
	}
	if m.modal != nil || m.agentsOverviewLifecycleProgress != "" ||
		m.agentsOverview.State.CreatingWorktree || m.agentsOverview.State.Help ||
		m.agentsOverview.State.Renaming {
		return nil, false
	}
	if m.agentsOverview.ShowMoreAtRow(msg.Y) {
		if !m.agentsOverview.SelectShowMore() {
			return nil, false
		}
		m.agentsOverview.FocusList()
		return m.activateAgentsOverviewSelection(), true
	}
	threadID, ok := m.agentsOverview.ThreadAtRow(msg.Y)
	if !ok || !m.agentsOverview.SelectThread(threadID) {
		return nil, false
	}
	m.agentsOverview.FocusList()
	return m.activateAgentsOverviewSelection(), true
}

// applyThreadScopedSettingsUpdated patches a listed task's model from a
// non-active thread's settings update (Rust #44957: the command center reflects
// a model change without waiting for the next thread-list refresh).
func (m *Model) applyThreadScopedSettingsUpdated(msg ThreadScopedSettingsUpdatedMsg) bubbletea.Cmd {
	if m == nil || m.agentsOverview == nil {
		return nil
	}
	if !m.agentsOverview.SetRowModel(msg.ThreadID, msg.Settings.Model) {
		return nil
	}
	m.refreshTranscript()
	return nil
}
