// Package agentsoverview implements the interactive agents-overview dashboard
// core. It mirrors Rust codex-rs/tui/src/app/agents_overview_view.rs (#39094 /
// #39112): a full-screen, list-based dashboard of root agent sessions with
// status/project grouping, search, new-task dispatch, rename, stop and
// details rendering. The package is deliberately free of terminal and
// app-server dependencies so the dashboard can be unit-tested like the Rust
// snapshot suite and reused by both the standalone `codex agents` command and
// a future in-session `/agents` view.
package agentsoverview

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"

	bottompane "codex_go/tui/bottom_pane"
)

// Group classifies a root thread for the dashboard's status grouping.
type Group int

const (
	GroupNeedsYou Group = iota // waiting on approval or user input, or system error
	GroupWorking               // active (turn in progress)
	GroupReady                 // idle
	GroupFinished              // not loaded / closed
)

// GroupForStatus mirrors Rust AgentsOverviewGroup::for_thread for callers that
// do not have subagent identity.
func GroupForStatus(statusType string, waitingOnApproval, waitingOnUserInput bool) Group {
	return GroupForThread(statusType, waitingOnApproval, waitingOnUserInput, false)
}

// GroupForThread mirrors Rust AgentsOverviewGroup::for_thread: a failed
// subagent has finished its work and does not ask the user to act.
func GroupForThread(statusType string, waitingOnApproval, waitingOnUserInput, isSubagent bool) Group {
	switch strings.ToLower(strings.TrimSpace(statusType)) {
	case "active":
		if waitingOnApproval || waitingOnUserInput {
			return GroupNeedsYou
		}
		return GroupWorking
	case "idle":
		return GroupReady
	case "systemerror", "system_error", "error":
		if isSubagent {
			return GroupFinished
		}
		return GroupNeedsYou
	default: // "notLoaded" and unknown statuses
		return GroupFinished
	}
}

// PreviewMarkdown bounds an overview text preview to Rust's 512-character
// limit, preserving newlines and tabs for layout while stripping other control
// characters (Rust agents_overview_details::preview_markdown, #44752).
func PreviewMarkdown(text string) string {
	const previewChars = 512
	var builder strings.Builder
	kept := 0
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		if kept >= previewChars {
			break
		}
		builder.WriteRune(r)
		kept++
	}
	return builder.String()
}

// Grouping is the dashboard's task grouping mode, cycled by the toggle
// shortcut (Rust #44957 AgentsOverviewGrouping).
type Grouping int

const (
	// GroupingProject groups by project directory (or repository when linked
	// worktrees are enabled).
	GroupingProject Grouping = iota
	// GroupingDirectory groups by the canonical working directory of each task.
	// Unlike the project grouping, linked worktrees stay in their own groups
	// (Rust #56308 AgentsOverviewGrouping::Directory).
	GroupingDirectory
	// GroupingStatus groups by task status.
	GroupingStatus
	// GroupingModel groups by the task's model.
	GroupingModel
)

// Next returns the next grouping mode in the toggle cycle.
func (g Grouping) Next() Grouping {
	switch g {
	case GroupingProject:
		return GroupingDirectory
	case GroupingDirectory:
		return GroupingStatus
	case GroupingStatus:
		return GroupingModel
	case GroupingModel:
		return GroupingProject
	default:
		return GroupingProject
	}
}

// StatusFilter selects one command-center status tab. The zero value is All.
type StatusFilter int

const (
	StatusFilterAll StatusFilter = iota
	StatusFilterNeedsYou
	StatusFilterWorking
	StatusFilterReady
	StatusFilterInactive
)

var statusFilterTabs = []struct {
	label string
	group Group
	any   bool
}{
	{label: "All", any: true},
	{label: "Needs you", group: GroupNeedsYou},
	{label: "Working", group: GroupWorking},
	{label: "Ready", group: GroupReady},
	{label: "Inactive", group: GroupFinished},
}

// Label is the footer hint text for the active grouping mode (Rust
// agents_overview_render).
func (g Grouping) Label() string {
	switch g {
	case GroupingDirectory:
		return "group: directory"
	case GroupingStatus:
		return "group: status"
	case GroupingModel:
		return "group: model"
	default:
		return "group: project"
	}
}

// DisplayLabel is the title-cased grouping shown in the command-center header.
func (g Grouping) DisplayLabel() string {
	switch g {
	case GroupingDirectory:
		return "Directory"
	case GroupingStatus:
		return "Status"
	case GroupingModel:
		return "Model"
	default:
		return "Project"
	}
}

// ConfigValue is the kebab-case value persisted as
// `tui.agents_overview_grouping` (Rust #50786 AgentsOverviewGrouping::as_str).
func (g Grouping) ConfigValue() string {
	switch g {
	case GroupingDirectory:
		// Directory grouping is view-local: older clients reject this value, so
		// it is never written to configuration (Rust #56308).
		return ""
	case GroupingStatus:
		return "status"
	case GroupingModel:
		return "model"
	default:
		return "project"
	}
}

// Persisted reports whether this grouping may be written to
// `tui.agents_overview_grouping`. Directory grouping stays in memory so a
// configuration file remains readable by older clients (Rust #56308).
func (g Grouping) Persisted() bool {
	return g != GroupingDirectory
}

// ParseGroupingConfig resolves a stored `tui.agents_overview_grouping` value.
// Missing, empty, or unrecognized values fall back to the project default
// (Rust #50786 `#[serde(default)] AgentsOverviewGrouping::Project`).
func ParseGroupingConfig(value string) Grouping {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "status":
		return GroupingStatus
	case "model":
		return GroupingModel
	default:
		return GroupingProject
	}
}

// ModelName is the group label for a row's model; missing or empty names group
// as "Unknown" (Rust agents_overview_grouping::model_name).
func ModelName(model string) string {
	if name := strings.TrimSpace(model); name != "" {
		return name
	}
	return "Unknown"
}

// ReasoningEffortName renders a task's reasoning effort, using "Unknown" when
// the task has none (Rust #50727).
func ReasoningEffortName(effort string) string {
	if value := strings.TrimSpace(effort); value != "" {
		return value
	}
	return "Unknown"
}

func (g Group) Label() string {
	switch g {
	case GroupNeedsYou:
		return "Needs input"
	case GroupWorking:
		return "Working"
	case GroupReady:
		return "Ready"
	default:
		return "Inactive"
	}
}

// StatusLabel renders the row status, distinguishing a system error from
// ordinary input prompts (Rust #46837 AgentsOverviewView::status).
func (g Group) StatusLabel(statusType string) string {
	if g == GroupNeedsYou {
		switch strings.ToLower(strings.TrimSpace(statusType)) {
		case "systemerror", "system_error", "error":
			return "Error"
		}
	}
	return g.Label()
}

// StatusLabelForRow keeps subagent failures out of the user-action error label.
func (g Group) StatusLabelForRow(row *Row) string {
	if row == nil {
		return g.Label()
	}
	if row.IsSubagent && g == GroupFinished {
		return g.Label()
	}
	return g.StatusLabel(row.StatusType)
}

// Dot returns the status marker glyph (Rust: red/green filled dots and cyan/dim
// hollow dots). Styling is applied by the renderer.
func (g Group) Dot() string {
	switch g {
	case GroupNeedsYou:
		return "●"
	case GroupWorking:
		return "●"
	case GroupReady:
		return "○"
	default:
		return "○"
	}
}

// Row is one root thread shown by the dashboard.
type Row struct {
	ThreadID string
	// Archived marks a history-search result that opens read-only until the
	// user restores it (Rust #66360); selecting it no longer restores it.
	Archived bool
	Name     string
	Preview  string
	CWD      string
	// Model is the task's model; an empty value groups as "Unknown"
	// (Rust #44957).
	Model string
	// ReasoningEffort is the task's resolved reasoning effort; an empty value
	// renders as "Unknown" (Rust #50727).
	ReasoningEffort string
	GitBranch       string
	// UpdatedAt is the thread's last-update Unix timestamp in seconds.
	UpdatedAt int64
	// CreatedAt is the thread's creation Unix timestamp in seconds. The command
	// center's creation-time search ordering reads it (Rust #63208).
	CreatedAt int64
	// LastMessage is the latest agent message in the task's most recent turn,
	// previewed for the details pane (Rust agents_overview_details
	// last_message via thread/turns/list).
	LastMessage string
	// HistoryMode is the app-server history mode for the task. Rust #61709 only
	// reads saved prompt and reply previews for paginated threads because
	// listing a single legacy turn replays the entire rollout.
	HistoryMode string
	// PromptPreview is the latest prompt read from a paginated thread's newest
	// turn (Rust latest_prompt). Live user-message notifications supply the
	// equivalent preview for legacy threads.
	PromptPreview string
	Group         Group
	// StatusType is the app-server thread status type. The command center uses
	// it to distinguish a system error from a needs-input prompt (#46837).
	StatusType   string
	IsCurrent    bool
	StatusActive bool // an active turn is running (enables ctrl+x stop)
	// WaitingOnApproval and WaitingOnUserInput carry the active flags behind a
	// needs-attention task so the details pane can explain the pending request
	// (Rust #42455).
	WaitingOnApproval  bool
	WaitingOnUserInput bool
	// IsSubagent marks an orphan subagent row. Failed subagents are finished,
	// not "Needs input" (Rust #57315).
	IsSubagent bool
	// HasVoice marks the task whose session owns the running voice
	// conversation (Rust #47382).
	HasVoice bool
	// ChildThreadIDs lists descendant subagent threads folded into this root
	// row, so a child-owned voice conversation can badge its task.
	ChildThreadIDs []string
	// Source is the task's thread source (Rust SessionSource). The dashboard
	// uses it to decide whether the task may be pinned in the shared section
	// (Rust #51500 supports_shared_pinning). The host maps
	// appserver.SessionSource to this string; empty means unknown.
	Source string
	// Originator is the app-server originator. Cloud task pinning checks it
	// against the Cloud discovery allowlist (Rust #68029 supports_pinning).
	Originator string
	// Unread marks a task with an unacknowledged result (Rust #58263
	// ThreadReadState.first_unread). The command center paints a filled blue dot.
	Unread bool
	// UnreadRevision is the receipt revision behind Unread. The host sends it
	// as expectedRevision when the focused conversation is viewed.
	UnreadRevision string
	// Cloud marks a task served by the hosted Cloud backend. The marker is
	// display-only and stays with the row after a disconnect (Rust #61742
	// ThreadLabelStyle).
	Cloud bool
}

// Title mirrors Rust: thread name, else preview, else "Untitled task".
func (r Row) Title() string {
	if strings.TrimSpace(r.Name) != "" {
		return firstLine(strings.TrimSpace(r.Name))
	}
	if strings.TrimSpace(r.Preview) != "" {
		return firstLine(strings.TrimSpace(r.Preview))
	}
	return "Untitled task"
}

// firstLine mirrors Rust's display_title, which renders only the first line of
// a task name or preview.
func firstLine(value string) string {
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		return strings.TrimSpace(value[:index])
	}
	return value
}

// Completion reports how the dashboard view ended.
type Completion int

const (
	CompletionNone Completion = iota
	CompletionAccepted
	CompletionCancelled
)

// Action is an effect the host should perform after a key event. View state
// mutation happens before the action is returned.
type Action int

const (
	ActionNone Action = iota
	// ActionOpenThread opens the selected root session (completion accepted).
	ActionOpenThread
	// ActionRenameThread renames the selected row to the trimmed input.
	ActionRenameThread
	// ActionStopThread interrupts the selected row's active turn.
	ActionStopThread
	// ActionHideThread hides the selected row locally without stopping it
	// (Rust #44424). Hidden tasks stay hidden through activity and metadata
	// refreshes until explicitly resumed.
	ActionHideThread
	// ActionArchiveThread archives the selected row and its child agents after
	// confirmation (Rust #44433).
	ActionArchiveThread
	// ActionDeleteThread permanently deletes the selected row and its child
	// agents after confirmation (Rust #44433).
	ActionDeleteThread
	// ActionTogglePin pins or unpins the selected row in the shared thread
	// section (Rust #51500 agents.toggle_pin). The shared-section request and
	// the follow-up refresh live in the host.
	ActionTogglePin
	// ActionShowMore publishes the next page of history when the keyboard
	// selected "Show more" row is activated (Rust #49106
	// AppEvent::ShowMoreAgentsOverview).
	ActionShowMore
	// ActionExit closes the dashboard (exit_on_cancel standalone mode).
	ActionExit
)

// State is the mutable view state preserved across dashboard refreshes.
type State struct {
	// Input is the rename editor's contents (Rust editing_metadata input). The
	// command center no longer composes tasks, so it is only written while
	// renaming.
	Input string
	// InputCursor is the rune index of the rename cursor. It is kept visible
	// across refreshes and is used by the single-line editor.
	InputCursor int
	// VimEnabled mirrors the composer's /vim setting for the rename editor.
	VimEnabled bool
	// VimInsert starts true when a rename begins in insert mode.
	VimInsert bool
	Search    string
	Searching bool
	// SearchSort is the ordering search results use while Searching is true
	// (Rust #63208 AgentsOverviewViewState::search_sort). Browsing always uses
	// the last-update order.
	SearchSort SearchSort
	Grouping   Grouping
	// StatusFilter is the active command-center status tab (Rust #46839).
	StatusFilter StatusFilter
	Renaming     bool
	// RenameTarget keeps the renamed task visible even when its status leaves
	// the active filter (Rust AgentsOverviewViewState::rename_target).
	RenameTarget string
	// Help shows the grouped task-shortcut reference (Rust #46882).
	Help bool
	// CreatingWorktree reports that the dashboard is creating a managed
	// worktree for a new session (Rust AgentsOverviewViewState::creating_worktree):
	// the list shows progress and pauses every action but cancel/quit.
	CreatingWorktree bool
	// HiddenThreads is local visibility only; activity and metadata refreshes
	// never reveal a hidden root (Rust #44424).
	HiddenThreads map[string]struct{}
}

// SearchSort is the command center's search ordering (Rust #63208
// HistorySort): newest-created or newest-updated first.
type SearchSort int

const (
	SearchSortUpdated SearchSort = iota
	SearchSortCreated
)

// Label is the column and hint wording for the ordering.
func (s SearchSort) Label() string {
	if s == SearchSortCreated {
		return "Created"
	}
	return "Updated"
}

// Toggle cycles between the two orderings.
func (s SearchSort) Toggle() SearchSort {
	if s == SearchSortCreated {
		return SearchSortUpdated
	}
	return SearchSortCreated
}

// Timestamp reports the ordering timestamp for a row. A row without a creation
// time keeps its update time so the created ordering never drops it.
func (s SearchSort) Timestamp(row Row) int64 {
	if s == SearchSortCreated {
		if row.CreatedAt > 0 {
			return row.CreatedAt
		}
		return row.UpdatedAt
	}
	return row.UpdatedAt
}

// searchTimestamp is the timestamp the rendered list orders and labels rows by:
// the search ordering while searching, the last-update time otherwise.
func (v *View) searchTimestamp(index int) int64 {
	if v == nil || index < 0 || index >= len(v.Rows) {
		return 0
	}
	if v.State.Searching {
		return v.State.SearchSort.Timestamp(v.Rows[index])
	}
	return v.Rows[index].UpdatedAt
}

// View is the dashboard model.
// rowHit is one painted task or "Show more" row from the last render.
type rowHit struct {
	lineOffset int
	threadID   string
	showMore   bool
}

type View struct {
	Rows         []Row
	Selected     int
	State        State
	ExitOnCancel bool
	Completion   Completion
	hints        map[string]string
	hintAllowed  map[string]bool
	// KeyChordHints replaces the normal footer and notice while a configured
	// multi-stroke binding is pending (Rust #46838 key_chord_hint).
	KeyChordHints []KeyChordHint
	// Notice replaces the footer hint rows while a connection, refresh, or
	// server-version message is active (Rust #46838). Key-chord hints take
	// priority over notices; Go has no separate chord-hint state here.
	Notice string
	// Loading reports the initial task refresh. An empty task list renders
	// "Loading tasks…" instead of "No tasks yet".
	Loading bool
	// openingThread is the task whose resume request is in flight. Its row
	// reports "Opening…" and the footer "Opening task…" until the destination
	// is ready (Rust #63146).
	openingThread string
	// FilterHint is the resolved tab/shift+tab hint shown at the right edge of
	// the status tab row when the terminal is wide enough (Rust #46839).
	FilterHint string
	// DockOpen makes the task list paint a second status and branch line per
	// row and count it when paging (Rust #62990 docked task rows).
	DockOpen bool
	// DockFocused marks the docked center as the input owner.
	DockFocused bool
	// HintMode reflects whether the Command Center owns keyboard input.
	HintMode HintMode
	// FocusHint is the resolved binding advertised by HintModeFocusable.
	FocusHint string
	// pageHeight is the visible list height from the last render. PageUp and
	// PageDown move by this many displayed rows (Rust #46837).
	pageHeight int
	// rowHits maps an absolute screen row to the task painted there, and
	// showMoreHits marks the painted "Show more" row, so a pointer click can
	// select and activate it (Rust #62990 click_row keeps the painted rects).
	rowHits      map[int]string
	showMoreHits map[int]struct{}
	pendingHits  []rowHit

	// pinRanks maps a pinned thread id to its shared-section position (Rust
	// #51500 pinned_thread_ranks). Nil means shared pinning is unavailable
	// because the server does not support shared thread sections, which
	// disables the pin shortcut.
	pinRanks              map[string]int
	devicePinRanks        map[string]int
	devicePinsLoaded      bool
	sharedPinsUnsupported bool
	// pinPending is true while a pin/unpin request is in flight (Rust
	// pin_action_pending); duplicate pin actions are suppressed meanwhile.
	pinPending bool

	// worktreesEnabled groups rows from linked checkouts of the same repository
	// under the primary checkout (Rust #43279), and projectGroups carries the
	// resolved group key/heading for every row.
	worktreesEnabled bool
	projectGroups    []projectGroup
	// directoryGroupKeys carries the canonical directory identity per row for
	// the Directory grouping (Rust #56308 directory_group_keys).
	directoryGroupKeys []string
	// workspaceGroups retains background local identity probes across row
	// refreshes. Hosts may retain and reattach it across Command Center opens.
	workspaceGroups *WorkspaceGroups

	// selectionAfterRemoval is a one-shot successor chosen before a removal
	// invalidates the displayed rows (Rust #50505 selection_after_removal). It
	// survives batched removals and duplicate removal notifications until the
	// next rebuild consumes it.
	selectionAfterRemoval string

	// UseThemeColors enables deterministic per-thread identity colors on row
	// and detail titles (Rust #44857). ThreadColor resolves a thread id to an
	// accent color ("#rrggbb"), returning "" to fall back to the default style.
	UseThemeColors bool
	ThreadColor    func(threadID string) string
	// RenderMarkdown renders the task-details prompt preview into styled,
	// already width-wrapped lines (Rust #44752). The terminal-agnostic core
	// owns the terminal markup, so callers inject it; nil keeps the plain text
	// preview.
	RenderMarkdown func(text string, width int) []string
	// RenderMarkdownCWD renders the prompt and last-message previews against the
	// task's own working directory (Rust #44752 passes `Some(row.thread.cwd)`
	// when rendering both). It takes precedence over RenderMarkdown and falls
	// back to it when it returns no lines.
	RenderMarkdownCWD func(text string, width int, cwd string) []string
	// usageLines holds the pre-rendered token/usage-estimate lines for a task,
	// shown in the details pane (Rust #44970 agents_overview.usage).
	usageLines map[string][]string

	// composer is the retained shared bottom-pane composer for new tasks
	// (Rust #42428 agents_overview_composer). Focus, draft and Vim state survive
	// refreshes and reconnects because the view object outlives them.
	composer           *bottompane.ChatComposerState
	focus              AgentsOverviewFocus
	composerVimEnabled bool
	composerVimInsert  bool

	// activity carries bounded live detail previews per task (Rust #42455
	// agents_overview.activity): reasoning headings, last messages and pending
	// attention requests.
	activity map[string]*AgentsOverviewActivity

	// History pagination (Rust #49106): paged enables the seeded window and the
	// "Show more" row, historyLimit is how many task rows are published, and
	// hasMore reports that older tasks remain retained or undiscovered.
	paged           bool
	historyLimit    int
	hasMore         bool
	showMoreLoading bool
	showMoreFailed  bool
}

// KeyChordHint is one pending multi-stroke binding shown in the dashboard
// footer.
type KeyChordHint struct {
	Keys   string
	Action string
}

// SetUsageLines replaces the pre-rendered usage lines shown in the task
// details for a thread (Rust #44970). Empty lines clear the entry.
func (v *View) SetUsageLines(threadID string, lines []string) {
	if v == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	if len(lines) == 0 {
		delete(v.usageLines, threadID)
		return
	}
	if v.usageLines == nil {
		v.usageLines = map[string][]string{}
	}
	v.usageLines[threadID] = append([]string(nil), lines...)
}

// usageLinesFor returns the usage lines for a thread.
func (v *View) usageLinesFor(threadID string) []string {
	if v == nil || v.usageLines == nil {
		return nil
	}
	lines := v.usageLines[strings.TrimSpace(threadID)]
	if len(lines) == 0 {
		return nil
	}
	return lines
}

// pruneUsageLines drops usage entries whose thread is no longer listed.
func (v *View) pruneUsageLines() {
	if v == nil || len(v.usageLines) == 0 {
		return
	}
	for threadID := range v.usageLines {
		if !containsThreadID(v.Rows, threadID) {
			delete(v.usageLines, threadID)
		}
	}
}

// projectGroup is a row's project-grouping identity. With linked worktrees
// enabled the key is the repository's shared administrative directory plus the
// directory within the checkout, and the heading points at the primary
// checkout's corresponding directory (Rust AgentsOverviewProjectGroup).
type projectGroup struct {
	commonDir   string
	relativeCWD string
	heading     string
}

func (v *View) recomputeProjectGroups() {
	if v == nil {
		return
	}
	if v.workspaceGroups == nil {
		v.workspaceGroups = NewWorkspaceGroups()
	}
	v.projectGroups, v.directoryGroupKeys = v.workspaceGroups.snapshot(v.Rows, v.worktreesEnabled)
}

// directoryGroupKey resolves a row's Directory-grouping identity. With linked
// worktrees enabled the key is the canonical path, so aliases of one directory
// group together; otherwise the reported cwd is used unchanged (Rust #56308
// directory_group_key).
func directoryGroupKey(cwd string, worktreesEnabled bool) string {
	cwd = strings.TrimSpace(cwd)
	if worktreesEnabled && cwd != "" {
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			return resolved
		}
	}
	return cwd
}

// directoryGroupAt returns a row's directory-grouping key, computing keys
// defensively if rows were applied without a refresh.
func (v *View) directoryGroupAt(index int) string {
	if v == nil || index < 0 || index >= len(v.Rows) {
		return ""
	}
	if len(v.directoryGroupKeys) != len(v.Rows) {
		v.recomputeProjectGroups()
	}
	return v.directoryGroupKeys[index]
}

// formatDirectoryDisplay renders a directory for a group heading, using `~`
// for the user's home directory (Rust status::helpers::format_directory_display).
func formatDirectoryDisplay(directory string) string {
	directory = strings.TrimSpace(directory)
	if directory == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return directory
	}
	rel, err := filepath.Rel(home, directory)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return directory
	}
	if rel == "." {
		return "~"
	}
	return "~" + string(filepath.Separator) + rel
}

// SetCreatingWorktree toggles the dashboard's "Creating worktree…" progress
// state (Rust #45276).
func (v *View) SetCreatingWorktree(creating bool) {
	if v == nil {
		return
	}
	v.State.CreatingWorktree = creating
}

// SetWorktreesEnabled toggles linked-checkout grouping (Rust #43279).
func (v *View) SetWorktreesEnabled(enabled bool) {
	if v == nil {
		return
	}
	v.worktreesEnabled = enabled
	v.recomputeProjectGroups()
}

// SetWorkspaceGroups attaches retained background grouping state. Hosts use it
// to preserve in-flight lookups across refreshes and Command Center reopens.
func (v *View) SetWorkspaceGroups(groups *WorkspaceGroups) {
	if v == nil {
		return
	}
	if groups == nil {
		groups = NewWorkspaceGroups()
	}
	v.workspaceGroups = groups
	v.recomputeProjectGroups()
}

// WorkspaceGroups returns the retained background grouping state.
func (v *View) WorkspaceGroups() *WorkspaceGroups {
	if v == nil {
		return nil
	}
	return v.workspaceGroups
}

// RefreshWorkspaceGroups applies all identities completed since the last
// snapshot. Selection is stored by row identity and remains on the same task.
func (v *View) RefreshWorkspaceGroups() {
	if v == nil {
		return
	}
	selected := v.SelectedThreadID()
	v.recomputeProjectGroups()
	if selected != "" {
		v.SelectThread(selected)
	}
}

// SetRowModel patches a listed task's model in place (Rust #44957: a
// thread/settings/updated model change reaches the command center without
// waiting for the next thread-list refresh). It reports whether a row changed.
func (v *View) SetRowModel(threadID string, model string) bool {
	if v == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	model = strings.TrimSpace(model)
	for i := range v.Rows {
		if strings.TrimSpace(v.Rows[i].ThreadID) != threadID {
			continue
		}
		if v.Rows[i].Model == model {
			return false
		}
		v.Rows[i].Model = model
		return true
	}
	return false
}

// SetRowStatus patches a listed task's status in place (Rust #62858: a Cloud
// stream thread/status/changed notification updates the overview without
// waiting for the next list refresh). It reports whether a row changed.
// MarkOpening records the task whose resume request is in flight, so its row
// and the footer report progress while the destination loads (Rust #63146).
func (v *View) MarkOpening(threadID string) {
	if v == nil {
		return
	}
	v.openingThread = threadID
}

// ClearOpening ends the opening progress once the destination is ready or the
// resume failed.
func (v *View) ClearOpening() {
	if v == nil {
		return
	}
	v.openingThread = ""
}

// OpeningThread reports the task whose resume request is in flight.
func (v *View) OpeningThread() string {
	if v == nil {
		return ""
	}
	return v.openingThread
}

func (v *View) SetRowStatus(threadID string, statusType string, active bool, waitingOnApproval bool, waitingOnUserInput bool) bool {
	if v == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	statusType = strings.TrimSpace(statusType)
	group := GroupForStatus(statusType, waitingOnApproval, waitingOnUserInput)
	for i := range v.Rows {
		row := &v.Rows[i]
		if strings.TrimSpace(row.ThreadID) != threadID {
			continue
		}
		if row.StatusType == statusType && row.StatusActive == active &&
			row.WaitingOnApproval == waitingOnApproval && row.WaitingOnUserInput == waitingOnUserInput &&
			row.Group == group {
			return false
		}
		row.StatusType = statusType
		row.StatusActive = active
		row.WaitingOnApproval = waitingOnApproval
		row.WaitingOnUserInput = waitingOnUserInput
		row.Group = group
		return true
	}
	return false
}

func (g projectGroup) equal(other projectGroup) bool {
	return g.commonDir == other.commonDir && g.relativeCWD == other.relativeCWD
}

// projectGroupAt returns the resolved project group for a row index, computing
// groups defensively if rows were applied without a refresh.
func (v *View) projectGroupAt(index int) projectGroup {
	if v == nil || index < 0 || index >= len(v.Rows) {
		return projectGroup{}
	}
	if len(v.projectGroups) != len(v.Rows) {
		v.recomputeProjectGroups()
	}
	return v.projectGroups[index]
}

// titleSpan styles a task title. Identity colors win over the fallback style
// when theme colors are enabled and the resolver returns an accent.
func (v *View) titleSpan(threadID string, title string, fallback spanStyle) span {
	if v != nil && v.UseThemeColors && v.ThreadColor != nil {
		if color := v.ThreadColor(threadID); color != "" {
			return threadTitleSpan(title, color, fallback)
		}
	}
	return span{text: title, style: fallback}
}

// ShortcutHintKey identifies a dashboard footer shortcut. The tea layer
// resolves the key from the user's keymap and passes it through
// SetShortcutHint so the rendered footer reflects custom bindings (Rust
// AgentsKeymap::primary_hint / #39142).
const (
	ShortcutHintSearch         = "search"
	ShortcutHintAccept         = "accept"
	ShortcutHintCancel         = "cancel"
	ShortcutHintNewTask        = "new_task"
	ShortcutHintNewWorktree    = "new_worktree"
	ShortcutHintToggleGrouping = "toggle_grouping"
	ShortcutHintRename         = "rename"
	ShortcutHintStop           = "stop"
	ShortcutHintHide           = "hide"
	ShortcutHintArchive        = "archive"
	ShortcutHintDelete         = "delete"
	// ShortcutHintTogglePin is the pin/unpin shortcut (Rust #51500
	// agents.toggle_pin); it is only advertised when the selected task can be
	// pinned.
	ShortcutHintTogglePin = "toggle_pin"
	// ShortcutHintNextGroup and ShortcutHintPreviousGroup jump to the first
	// task of an adjacent group (Rust agents.next_group/previous_group).
	ShortcutHintNextGroup     = "next_group"
	ShortcutHintPreviousGroup = "previous_group"
)

// HintMode controls which Command Center shortcuts are truthful for the pane
// that currently owns keyboard input (Rust 1d05b9851c HintFocus).
type HintMode int

const (
	// HintModeActive advertises actions owned by the Command Center.
	HintModeActive HintMode = iota
	// HintModeFocusable advertises only the binding that returns focus.
	HintModeFocusable
	// HintModeInactive suppresses Command Center shortcuts entirely.
	HintModeInactive
)

// SetShortcutHint overrides the displayed key for one dashboard action. An
// empty binding hides the hint entirely (Rust unbind); nil/absent falls back
// to the default binding.
func (v *View) SetShortcutHint(action string, binding string) {
	if v == nil {
		return
	}
	if v.hints == nil {
		v.hints = map[string]string{}
	}
	v.hints[action] = binding
}

// SetShortcutAvailable records whether the action's displayed binding is
// currently reachable after focus and editor key ownership are considered.
func (v *View) SetShortcutAvailable(action string, available bool) {
	if v == nil {
		return
	}
	if v.hintAllowed == nil {
		v.hintAllowed = map[string]bool{}
	}
	v.hintAllowed[action] = available
}

func (v *View) shortcutHint(action string, fallback string) (string, bool) {
	if v == nil {
		return fallback, true
	}
	binding, ok := v.hints[action]
	if !ok {
		return fallback, true
	}
	return binding, strings.TrimSpace(binding) != ""
}

// New creates a dashboard view. selectedThreadID restores the previous
// selection across refreshes (Rust AgentsOverviewView::new).
func New(rows []Row, selectedThreadID string, exitOnCancel bool) *View {
	selected := 0
	found := false
	for i := range rows {
		if strings.TrimSpace(rows[i].ThreadID) == strings.TrimSpace(selectedThreadID) {
			selected = i
			found = true
			break
		}
	}
	if !found {
		// Rust #50505: a requested task that is no longer displayed falls back
		// to the attached task before defaulting to the first row, so a removed
		// selection cannot silently jump to the top of the list.
		for i := range rows {
			if rows[i].IsCurrent {
				selected = i
				break
			}
		}
	}
	view := &View{
		Rows:            append([]Row(nil), rows...),
		Selected:        selected,
		ExitOnCancel:    exitOnCancel,
		workspaceGroups: NewWorkspaceGroups(),
	}
	view.recomputeProjectGroups()
	view.fitSelection()
	return view
}

// ThreadIDs returns the visible row thread ids in view order.
func (v *View) ThreadIDs() []string {
	if v == nil {
		return nil
	}
	ids := make([]string, 0, len(v.Rows))
	for i := range v.Rows {
		ids = append(ids, strings.TrimSpace(v.Rows[i].ThreadID))
	}
	return ids
}

// Counts returns the total (needs-you, working, ready) counts across all rows,
// mirroring the Rust header summary fold.
func (v *View) Counts() (needsYou, working, ready int) {
	if v == nil {
		return 0, 0, 0
	}
	for i := range v.Rows {
		switch v.Rows[i].Group {
		case GroupNeedsYou:
			needsYou++
		case GroupWorking:
			working++
		case GroupReady:
			ready++
		}
	}
	return needsYou, working, ready
}

// VisibleIndices returns row indices passing the search and hide filters,
// pinned tasks first, then sorted by project (cwd) or status group depending on
// the grouping preference. It mirrors Rust AgentsOverviewView::visible_indices
// including its #51500 pinning partition: pinned tasks keep the shared-section
// order and the remaining rows keep the active grouping order.
func (v *View) visibleIndicesUnbounded() []int {
	if v == nil {
		return nil
	}
	search := strings.ToLower(strings.TrimSpace(v.State.Search))
	statusGroup, filterByStatus := v.statusFilterGroup()
	renameTarget := v.renameTargetIndex()
	pinned := make([]int, 0, len(v.pinRanks)+len(v.devicePinRanks))
	visible := make([]int, 0, len(v.Rows))
	for i := range v.Rows {
		if v.isHidden(v.Rows[i].ThreadID) {
			continue
		}
		if search != "" && !rowMatchesSearch(v.Rows[i], search) {
			continue
		}
		// Rust #46839: the status filter combines with search and hide. The
		// row being renamed stays visible even if its status moved out of the
		// active tab.
		if filterByStatus && v.Rows[i].Group != statusGroup && i != renameTarget {
			continue
		}
		// Rust #51500: pinned tasks render first in their own group and the
		// dashboard's filters still apply to them.
		if v.isPinnedForDisplay(v.Rows[i].ThreadID) {
			pinned = append(pinned, i)
			continue
		}
		visible = append(visible, i)
	}
	v.sortPinnedBySectionPosition(pinned)
	switch v.State.Grouping {
	case GroupingModel:
		// Model grouping: sort by model name, newest task first within a group
		// (Rust #44957).
		v.sortByGroupKeyThenRecency(visible, func(index int) string {
			return ModelName(v.Rows[index].Model)
		})
	case GroupingDirectory:
		// Directory grouping: sort by canonical directory, newest task first
		// within a group (Rust #56308).
		v.sortByGroupKeyThenRecency(visible, func(index int) string {
			return v.directoryGroupAt(index)
		})
	case GroupingStatus:
		// Rust #58714: pinned tasks stay in their status group, ordered by pin
		// position, and the rest follow the caller's descending recency order.
		// Rust #63208: a search reorders the rest by the selected search sort.
		if v.State.Searching {
			v.sortByDateDesc(visible)
		}
		visible = append(pinned, visible...)
		sort.SliceStable(visible, func(a int, b int) bool {
			return v.Rows[visible[a]].Group < v.Rows[visible[b]].Group
		})
		return visible
	default:
		// Project grouping: sort by the project-group key (linked checkouts of
		// one repository share a key, Rust #43279), newest task first within a
		// group.
		v.sortByGroupKeyThenRecency(visible, func(index int) string {
			group := v.projectGroupAt(index)
			return group.commonDir + "\x00" + group.relativeCWD
		})
	}
	return append(pinned, visible...)
}

// rowMatchesSearch mirrors Rust #60286 matches_query plus #61926: a
// case-insensitive substring of the name, preview, or working directory, or of
// the thread ID or Git branch.
func rowMatchesSearch(row Row, search string) bool {
	if search == "" {
		return true
	}
	haystack := strings.ToLower(strings.Join([]string{row.Name, row.Preview, row.CWD}, " "))
	if strings.Contains(haystack, search) {
		return true
	}
	if strings.Contains(strings.ToLower(row.ThreadID), search) {
		return true
	}
	return strings.Contains(strings.ToLower(row.GitBranch), search)
}

// VisibleIndices caps the unbounded task order at the published history window
// when paging is enabled (Rust #49106 publishes ten tasks per page).
func (v *View) VisibleIndices() []int {
	indices := v.visibleIndicesUnbounded()
	if v == nil || !v.paged || v.historyLimit <= 0 {
		return indices
	}
	if len(indices) > v.historyLimit {
		indices = indices[:v.historyLimit]
	}
	return indices
}

// statusFilterGroup resolves the active tab. The bool is false for All.
func (v *View) statusFilterGroup() (Group, bool) {
	if v == nil {
		return 0, false
	}
	index := int(v.State.StatusFilter)
	if index < 0 || index >= len(statusFilterTabs) {
		index = int(StatusFilterAll)
	}
	tab := statusFilterTabs[index]
	return tab.group, !tab.any
}

// StatusFilterIndex returns the clamped active tab index.
func (v *View) StatusFilterIndex() int {
	if v == nil {
		return int(StatusFilterAll)
	}
	index := int(v.State.StatusFilter)
	if index < 0 || index >= len(statusFilterTabs) {
		return int(StatusFilterAll)
	}
	return index
}

// StatusFilterLabels returns the counted labels for the status tab row.
func (v *View) StatusFilterLabels() []string {
	if v == nil {
		return nil
	}
	labels := make([]string, 0, len(statusFilterTabs))
	for _, tab := range statusFilterTabs {
		count := 0
		for _, row := range v.Rows {
			if tab.any || row.Group == tab.group {
				count++
			}
		}
		labels = append(labels, tab.label+" "+formatCount(count))
	}
	return labels
}

// CycleStatusFilter moves to the next status tab. Shift-Tab moves backwards
// (Rust #46839 command_center_key).
func (v *View) CycleStatusFilter(forward bool) {
	if v == nil {
		return
	}
	step := 1
	if !forward {
		step = len(statusFilterTabs) - 1
	}
	v.State.StatusFilter = StatusFilter((v.StatusFilterIndex() + step) % len(statusFilterTabs))
	v.fitSelection()
}

// renameTargetIndex returns the row kept visible while renaming, or -1.
func (v *View) renameTargetIndex() int {
	if v == nil || !v.State.Renaming {
		return -1
	}
	target := strings.TrimSpace(v.State.RenameTarget)
	if target == "" {
		return v.Selected
	}
	for index := range v.Rows {
		if strings.TrimSpace(v.Rows[index].ThreadID) == target {
			return index
		}
	}
	return -1
}

// sortByGroupKeyThenRecency sorts rows by group key and then newest first, so a
// keyed grouping never depends on the host's list order (Rust
// AgentsOverviewGrouping::visible_indices sorts by `(key, Reverse(updated_at))`).
// Equal timestamps keep the host's order.
func (v *View) sortByGroupKeyThenRecency(indices []int, key func(index int) string) {
	less := func(left int, right int) bool {
		if leftKey, rightKey := key(left), key(right); leftKey != rightKey {
			return leftKey < rightKey
		}
		return v.searchTimestamp(left) > v.searchTimestamp(right)
	}
	for i := 1; i < len(indices); i++ {
		current := indices[i]
		j := i - 1
		for j >= 0 && less(current, indices[j]) {
			indices[j+1] = indices[j]
			j--
		}
		indices[j+1] = current
	}
}

// sortByDateDesc orders rows newest first by the rendered timestamp, keeping
// the host's order for equal stamps (Rust #63208 date_key).
func (v *View) sortByDateDesc(indices []int) {
	less := func(left int, right int) bool {
		return v.searchTimestamp(left) > v.searchTimestamp(right)
	}
	for i := 1; i < len(indices); i++ {
		current := indices[i]
		j := i - 1
		for j >= 0 && less(current, indices[j]) {
			indices[j+1] = indices[j]
			j--
		}
		indices[j+1] = current
	}
}

// SelectionAfterRemoval returns the next surviving task in displayed order
// after the current selection, falling back to the previous surviving task, and
// "" when every displayed task is being removed (Rust #50505
// AgentsOverviewView::selection_after_removal). The scan respects the active
// grouping, search filter and pinned section because it walks VisibleIndices.
func (v *View) SelectionAfterRemoval(removed map[string]struct{}) string {
	if v == nil {
		return ""
	}
	return v.selectionAfterRemovalFrom(v.Selected, removed)
}

// selectionAfterRemovalFrom anchors the successor scan on a row index.
func (v *View) selectionAfterRemovalFrom(anchor int, removed map[string]struct{}) string {
	if v == nil {
		return ""
	}
	visible := v.VisibleIndices()
	position := -1
	for i, index := range visible {
		if index == anchor {
			position = i
			break
		}
	}
	if position < 0 {
		return ""
	}
	for _, index := range visible[position:] {
		if id := strings.TrimSpace(v.Rows[index].ThreadID); !removedContains(removed, id) {
			return id
		}
	}
	for i := position - 1; i >= 0; i-- {
		if id := strings.TrimSpace(v.Rows[visible[i]].ThreadID); !removedContains(removed, id) {
			return id
		}
	}
	return ""
}

// PrepareRemoval remembers the task to select once the rows are rebuilt without
// `removed` (Rust #50505 prepare_agents_overview_removal). An already pending
// successor is kept while it is still part of the removal, so batched removals
// and duplicate removal notifications stay on one adjacent task.
func (v *View) PrepareRemoval(removed map[string]struct{}) {
	if v == nil || len(removed) == 0 {
		return
	}
	anchorID := strings.TrimSpace(v.selectionAfterRemoval)
	if anchorID == "" {
		anchorID = v.SelectedThreadID()
	}
	if _, ok := removed[anchorID]; !ok {
		return
	}
	anchor := -1
	for i := range v.Rows {
		if strings.TrimSpace(v.Rows[i].ThreadID) == anchorID {
			anchor = i
			break
		}
	}
	if anchor < 0 {
		return
	}
	v.selectionAfterRemoval = v.selectionAfterRemovalFrom(anchor, removed)
}

// PendingSelectionAfterRemoval reports the one-shot successor remembered by
// PrepareRemoval ("" when none is pending).
func (v *View) PendingSelectionAfterRemoval() string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(v.selectionAfterRemoval)
}

// successorForRebuild resolves the adjacent task to keep selected when a
// rebuild no longer displays `selected`. It covers removals the host cannot
// observe in advance (server-side deletions), which Rust #50505 handles through
// remove_agents_overview_thread before the rebuild.
func (v *View) successorForRebuild(rows []Row, selected string) string {
	if v == nil || selected == "" || containsThreadID(rows, selected) {
		return ""
	}
	removed := map[string]struct{}{}
	for i := range v.Rows {
		id := strings.TrimSpace(v.Rows[i].ThreadID)
		if id != "" && !containsThreadID(rows, id) {
			removed[id] = struct{}{}
		}
	}
	if len(removed) == 0 {
		return ""
	}
	return v.SelectionAfterRemoval(removed)
}

// removedContains reports whether the trimmed thread id is part of a removal
// set. The empty id never counts.
func removedContains(removed map[string]struct{}, threadID string) bool {
	if threadID == "" {
		return false
	}
	_, ok := removed[threadID]
	return ok
}

// selectedIndexForThreadID moves the selection onto a row index that displays
// threadID, leaving the selection untouched when the task is not in Rows.
func (v *View) selectedIndexForThreadID(threadID string) {
	if v == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	for i := range v.Rows {
		if strings.TrimSpace(v.Rows[i].ThreadID) == threadID {
			v.Selected = i
			return
		}
	}
}

// SelectedRow returns the currently selected row when it is visible.
func (v *View) SelectedRow() *Row {
	if v == nil {
		return nil
	}
	visible := v.VisibleIndices()
	for _, index := range visible {
		if index == v.Selected {
			return &v.Rows[index]
		}
	}
	return nil
}

// fitSelection ensures the selection is on a visible index.
func (v *View) fitSelection() {
	if v == nil {
		return
	}
	// Rust #49106: the "Show more" row is a valid selection target.
	if v.hasMore && v.Selected == ShowMoreIndex {
		return
	}
	visible := v.VisibleIndices()
	if len(visible) == 0 {
		return
	}
	for _, index := range visible {
		if index == v.Selected {
			return
		}
	}
	v.Selected = visible[0]
}

// MoveSelection mirrors Rust move_selection.
func (v *View) MoveSelection(forward bool) {
	if v == nil || v.State.Renaming {
		return
	}
	selectable := v.SelectableIndices()
	if len(selectable) == 0 {
		return
	}
	current := 0
	for i, index := range selectable {
		if index == v.Selected {
			current = i
			break
		}
	}
	if forward {
		v.Selected = selectable[(current+1)%len(selectable)]
	} else {
		if current == 0 {
			v.Selected = selectable[len(selectable)-1]
		} else {
			v.Selected = selectable[current-1]
		}
	}
}

// JumpTop / JumpBottom mirror the Rust ListAction jump bindings.
func (v *View) JumpTop() {
	if v == nil || v.State.Renaming {
		return
	}
	visible := v.VisibleIndices()
	if len(visible) == 0 {
		return
	}
	v.Selected = visible[0]
}

func (v *View) JumpBottom() {
	if v == nil || v.State.Renaming {
		return
	}
	selectable := v.SelectableIndices()
	if len(selectable) == 0 {
		return
	}
	v.Selected = selectable[len(selectable)-1]
}

// PageDown / PageUp move by the visible viewport and stop at either end
// (Rust #46837 page_selection).
func (v *View) PageDown() {
	v.pageSelection(true)
}

func (v *View) PageUp() {
	v.pageSelection(false)
}

func (v *View) pageSelection(forward bool) {
	if v == nil || v.State.Renaming {
		return
	}
	selectable := v.SelectableIndices()
	if len(selectable) == 0 {
		return
	}
	// Rust #63145: page by displayed rows, not by task count, so group
	// headings and detail rows cannot scroll tasks out of the page.
	height := v.pageHeight
	if height < 1 {
		height = 1
	}
	entries := v.displayedPageEntries(v.VisibleIndices())
	if len(entries) == 0 {
		return
	}
	selectedPos := -1
	if v.hasMore && v.Selected == ShowMoreIndex {
		selectedPos = len(entries)
	} else {
		for position, entry := range entries {
			if entry.kind == pageEntryTask && entry.index == v.Selected {
				selectedPos = position
				break
			}
		}
	}
	if selectedPos < 0 {
		selectedPos = 0
	}
	if v.hasMore && v.Selected == ShowMoreIndex {
		if !forward {
			for position := len(entries) - 1; position >= 0; position-- {
				if entries[position].kind == pageEntryTask {
					v.Selected = entries[position].index
					return
				}
			}
		}
		return
	}
	start, accumulated := selectedPos, 1
	for start > 0 {
		added := 1
		if entries[start-1].kind == pageEntryGroup {
			added = 2 // heading and the gap that precedes it
		}
		if accumulated+added > height {
			break
		}
		accumulated += added
		start--
	}
	end := min(start+height, len(entries))
	pageSize := 0
	for _, entry := range entries[start:end] {
		if entry.kind == pageEntryTask {
			pageSize++
		}
	}
	if pageSize < 1 {
		pageSize = 1
	}
	if forward {
		// Look one page of rows past the visible page, taking up to pageSize
		// tasks so the destination keeps the selection visible after the move.
		nextEnd := min(end+(end-start), len(entries))
		next := -1
		seen := 0
		for position := selectedPos + 1; position < nextEnd; position++ {
			if entries[position].kind != pageEntryTask {
				continue
			}
			seen++
			next = position
			if seen == pageSize {
				break
			}
		}
		if next < 0 {
			for position := nextEnd; position < len(entries); position++ {
				if entries[position].kind == pageEntryTask {
					next = position
					break
				}
			}
		}
		if next >= 0 {
			v.Selected = entries[next].index
		}
		return
	}
	// Leave one row of overlap in case the destination needs its heading.
	next := -1
	seen := 0
	for position := selectedPos - 1; position >= 0; position-- {
		if entries[position].kind != pageEntryTask {
			continue
		}
		seen++
		next = position
		if seen == pageSize {
			break
		}
	}
	if next >= 0 {
		v.Selected = entries[next].index
	}
}

// pageEntryKind identifies one rendered command-center row in the sequence the
// list paints: group headings, the blank gap before a heading, and task rows.
type pageEntryKind int

const (
	pageEntryTask pageEntryKind = iota
	pageEntryGroup
	pageEntryGap
)

type pageEntry struct {
	kind  pageEntryKind
	index int
}

// displayedPageEntries mirrors the row sequence renderRows paints, so paging
// and scroll-to-selection count the same rows (Rust #63145 center_rows).
func (v *View) displayedPageEntries(visible []int) []pageEntry {
	if v == nil {
		return nil
	}
	entries := make([]pageEntry, 0, len(visible)*2)
	hasPrevious := false
	previous := 0
	for _, index := range visible {
		if hasPrevious && !v.sameGroup(v.State.Grouping, previous, index) {
			entries = append(entries, pageEntry{kind: pageEntryGap})
			entries = append(entries, pageEntry{kind: pageEntryGroup, index: index})
		} else if !hasPrevious {
			entries = append(entries, pageEntry{kind: pageEntryGroup, index: index})
		}
		entries = append(entries, pageEntry{kind: pageEntryTask, index: index})
		previous = index
		hasPrevious = true
	}
	return entries
}

// ToggleGrouping cycles project -> directory -> status -> model grouping
// (Rust #44957, #56308).
func (v *View) ToggleGrouping() {
	if v == nil {
		return
	}
	v.State.Grouping = v.State.Grouping.Next()
	v.fitSelection()
}

// sameGroup reports whether two rows share the active grouping's group (Rust
// AgentsOverviewView::same_group).
func (v *View) sameGroup(grouping Grouping, left int, right int) bool {
	if v == nil || left < 0 || right < 0 || left >= len(v.Rows) || right >= len(v.Rows) {
		return false
	}
	switch grouping {
	case GroupingStatus:
		return v.Rows[left].Group == v.Rows[right].Group
	}
	// Rust #51500: outside status grouping, pinned tasks form their own group.
	leftPinned := v.isPinnedForDisplay(v.Rows[left].ThreadID)
	rightPinned := v.isPinnedForDisplay(v.Rows[right].ThreadID)
	if leftPinned || rightPinned {
		return leftPinned && rightPinned
	}
	switch grouping {
	case GroupingModel:
		return ModelName(v.Rows[left].Model) == ModelName(v.Rows[right].Model)
	case GroupingDirectory:
		return v.directoryGroupAt(left) == v.directoryGroupAt(right)
	default:
		return v.projectGroupAt(left).equal(v.projectGroupAt(right))
	}
}

// groupHeading is the rendered header for a row's group (Rust #44957).
func (v *View) groupHeading(grouping Grouping, index int) string {
	if v == nil || index < 0 || index >= len(v.Rows) {
		return ""
	}
	switch grouping {
	case GroupingStatus:
		// Rust #58714: status grouping keeps pinned tasks under their status
		// heading and marks them in the title instead.
		return v.Rows[index].Group.Label()
	}
	// Rust #51500: pinned tasks render under their own "Pinned" header.
	if v.isPinnedForDisplay(v.Rows[index].ThreadID) {
		return PinnedGroupHeading
	}
	switch grouping {
	case GroupingModel:
		return ModelName(v.Rows[index].Model)
	case GroupingDirectory:
		return formatDirectoryDisplay(v.Rows[index].CWD)
	default:
		return v.projectGroupAt(index).heading
	}
}

// ToggleSearch enters or leaves search mode (Rust ctrl+f).
func (v *View) ToggleSearch() {
	if v == nil || v.State.Renaming {
		return
	}
	v.State.Searching = !v.State.Searching
	if !v.State.Searching {
		v.State.Search = ""
	}
}

// ToggleHelp shows or hides the grouped shortcut reference (Rust #46882).
func (v *View) ToggleHelp() {
	if v == nil || v.State.Renaming || v.State.Searching {
		return
	}
	v.State.Help = !v.State.Help
}

// BeginRename starts renaming the selected row. It returns false when the
// current input is not empty.
func (v *View) BeginRename() bool {
	row := v.SelectedRow()
	if v == nil || v.State.Input != "" || row == nil {
		return false
	}
	v.setRenameInput(row.Title())
	v.State.VimInsert = true
	v.State.Search = ""
	v.State.Searching = false
	v.State.Renaming = true
	v.State.RenameTarget = strings.TrimSpace(row.ThreadID)
	return true
}

func (v *View) setRenameInput(text string) {
	if v == nil {
		return
	}
	v.State.Input = filterLineBreaks(text)
	v.State.InputCursor = len([]rune(v.State.Input))
}

// singleLineViewport returns the visible rune window that keeps the rename
// cursor in view (Rust #50216 TextArea::single_line_viewport).
func (v *View) singleLineViewport(width int) string {
	if v == nil || width <= 0 {
		return ""
	}
	type grapheme struct {
		text  string
		width int
		start int
		end   int
	}
	graphemes := make([]grapheme, 0, len(v.State.Input))
	iterator := uniseg.NewGraphemes(v.State.Input)
	offset := 0
	for iterator.Next() {
		text := iterator.Str()
		graphemes = append(graphemes, grapheme{
			text:  text,
			width: uniseg.StringWidth(text),
			start: offset,
			end:   offset + len(text),
		})
		offset += len(text)
	}
	totalWidth := 0
	for _, item := range graphemes {
		totalWidth += item.width
	}
	if totalWidth <= width {
		return v.State.Input
	}
	cursor := v.State.InputCursor
	if cursor < 0 {
		cursor = 0
	}
	cursorOffset := len(v.State.Input)
	runeOffset := 0
	for byteOffset := range v.State.Input {
		if runeOffset == cursor {
			cursorOffset = byteOffset
			break
		}
		runeOffset++
	}
	cursorIndex := len(graphemes) - 1
	for i := range graphemes {
		if cursorOffset < graphemes[i].end {
			cursorIndex = i
			break
		}
	}
	if cursorIndex < 0 {
		cursorIndex = 0
	}
	start := cursorIndex
	used := 0
	for start >= 0 {
		if used+graphemes[start].width > width {
			break
		}
		used += graphemes[start].width
		start--
	}
	start++
	end := cursorIndex
	for end+1 < len(graphemes) && used+graphemes[end+1].width <= width {
		end++
		used += graphemes[end].width
	}
	return v.State.Input[graphemes[start].start:graphemes[end].end]
}

// CanOpenWithRight reports whether Right should open the selected task
// (Rust #44344/#45255: MoveRight activates unless metadata editing owns the
// editor).
func (v *View) CanOpenWithRight() bool {
	if v == nil || v.State.Renaming || v.State.Searching {
		return false
	}
	return v.SelectedRow() != nil
}

// Activate mirrors Rust AgentsOverviewView::activate (#45255): apply the
// rename when renaming with a non-empty name, otherwise open the selected
// thread (clearing an active search).
func (v *View) Activate() Action {
	if v == nil {
		return ActionNone
	}
	// Rust #49106: the "Show more" row requests the next page instead of
	// opening a task, even while a search is active.
	if v.hasMore && v.Selected == ShowMoreIndex {
		if action, ok := v.ShowMoreAgentsOverview(); ok {
			return action
		}
		return ActionNone
	}
	trimmed := strings.TrimSpace(v.State.Input)
	if v.State.Renaming && trimmed != "" {
		if row := v.SelectedRow(); row != nil {
			v.State.Renaming = false
			v.State.RenameTarget = ""
			v.State.Input = ""
			v.State.InputCursor = 0
			v.fitSelection()
			return ActionRenameThread
		}
		v.State.Renaming = false
		v.State.RenameTarget = ""
		v.State.Input = ""
		v.State.InputCursor = 0
		v.fitSelection()
		return ActionNone
	}
	if row := v.SelectedRow(); row != nil && !v.State.Renaming {
		// Rust #66360 keeps the query while the open is in flight, so a failed
		// open leaves the result in place; the caller ends the search once the
		// destination attached.
		v.Completion = CompletionAccepted
		return ActionOpenThread
	}
	return ActionNone
}

// Cancel mirrors Rust ListAction::Cancel: clear search, then input/rename,
// then exit when exit_on_cancel.
func (v *View) Cancel() Action {
	if v == nil {
		return ActionNone
	}
	if v.State.Searching {
		v.State.Search = ""
		v.State.Searching = false
		v.fitSelection()
		return ActionNone
	}
	if v.State.Input != "" || v.State.Renaming {
		v.State.Input = ""
		v.State.InputCursor = 0
		v.State.Renaming = false
		v.State.RenameTarget = ""
		v.fitSelection()
		return ActionNone
	}
	if v.ExitOnCancel {
		v.Completion = CompletionCancelled
		return ActionExit
	}
	return ActionNone
}

// StopSelected returns ActionStopThread for an active selected row, else none.
func (v *View) StopSelected() Action {
	row := v.SelectedRow()
	if v == nil || row == nil || !row.StatusActive {
		return ActionNone
	}
	return ActionStopThread
}

// ArchiveSelected returns ActionArchiveThread for a selected row, else none
// (Rust #44433). The confirmation and server lifecycle work live in the host.
func (v *View) ArchiveSelected() Action {
	if v == nil || v.SelectedRow() == nil {
		return ActionNone
	}
	return ActionArchiveThread
}

// DeleteSelected returns ActionDeleteThread for a selected row, else none
// (Rust #44433).
func (v *View) DeleteSelected() Action {
	if v == nil || v.SelectedRow() == nil {
		return ActionNone
	}
	return ActionDeleteThread
}

// isHidden reports whether threadID is hidden locally (Rust #44424).
func (v *View) isHidden(threadID string) bool {
	if v == nil || v.State.HiddenThreads == nil {
		return false
	}
	_, ok := v.State.HiddenThreads[strings.TrimSpace(threadID)]
	return ok
}

// HideSelected hides the selected row locally without stopping its task and
// moves the selection to the next visible row (Rust #44424).
func (v *View) HideSelected() Action {
	row := v.SelectedRow()
	if v == nil || row == nil {
		return ActionNone
	}
	threadID := strings.TrimSpace(row.ThreadID)
	if threadID == "" {
		return ActionNone
	}
	if v.State.HiddenThreads == nil {
		v.State.HiddenThreads = map[string]struct{}{}
	}
	if v.State.Renaming {
		// Rust #45978: while renaming, leave the selection where it is so the
		// draft cannot transfer to a neighboring task, and cancel the rename
		// when its target is the hidden row.
		target := strings.TrimSpace(v.State.RenameTarget)
		v.State.HiddenThreads[threadID] = struct{}{}
		if target == "" || target == threadID {
			v.State.Renaming = false
			v.State.RenameTarget = ""
			v.State.Input = ""
			v.State.InputCursor = 0
		}
		v.fitSelection()
		return ActionHideThread
	}
	removed := map[string]struct{}{threadID: {}}
	// Rust #50505: pick the adjacent surviving task in displayed order (next,
	// else previous) before the row can leave the list, so a later rebuild keeps
	// the same task selected.
	successor := v.SelectionAfterRemoval(removed)
	v.State.HiddenThreads[threadID] = struct{}{}
	v.selectionAfterRemoval = successor
	if successor == "" {
		// Nothing survives the hide: fall back to the first displayed row.
		v.Selected = 0
	} else {
		v.selectedIndexForThreadID(successor)
	}
	v.fitSelection()
	return ActionHideThread
}

// UnhideThread makes a hidden task visible again; explicit resume clears the
// local hide (Rust #44424).
func (v *View) UnhideThread(threadID string) {
	if v == nil || v.State.HiddenThreads == nil {
		return
	}
	delete(v.State.HiddenThreads, strings.TrimSpace(threadID))
	v.fitSelection()
}

// HideThread hides threadID without requiring it to be selected and keeps the
// adjacent surviving task selected (Rust #53908 hides an archive/delete target
// immediately while the request is still pending).
func (v *View) HideThread(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if v == nil || threadID == "" {
		return false
	}
	if v.State.HiddenThreads == nil {
		v.State.HiddenThreads = map[string]struct{}{}
	}
	successor := strings.TrimSpace(v.selectionAfterRemoval)
	if successor == "" {
		successor = v.SelectionAfterRemoval(map[string]struct{}{threadID: {}})
	}
	v.State.HiddenThreads[threadID] = struct{}{}
	if successor == "" {
		v.Selected = 0
	} else {
		v.selectedIndexForThreadID(successor)
	}
	v.fitSelection()
	return true
}

// HiddenThreads returns a copy of the locally hidden thread ids so callers can
// preserve them across dashboard close/reopen (Rust #44424).
func (v *View) HiddenThreads() map[string]struct{} {
	if v == nil || len(v.State.HiddenThreads) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(v.State.HiddenThreads))
	for id := range v.State.HiddenThreads {
		out[id] = struct{}{}
	}
	return out
}

// SetHiddenThreads restores locally hidden thread ids.
func (v *View) SetHiddenThreads(hidden map[string]struct{}) {
	if v == nil || len(hidden) == 0 {
		return
	}
	cloned := make(map[string]struct{}, len(hidden))
	for id := range hidden {
		cloned[id] = struct{}{}
	}
	v.State.HiddenThreads = cloned
	v.fitSelection()
}

// editingMetadata reports whether the search or rename field owns text input
// (Rust AgentsOverviewViewState::editing_metadata).
func (v *View) editingMetadata() bool {
	return v != nil && (v.State.Searching || v.State.Renaming)
}

// TypeChar appends a rune to the search or rename field (Rust KeyCode::Char,
// which is only consumed while editing metadata; otherwise the character is a
// dashboard shortcut).
func (v *View) TypeChar(character rune) {
	if !v.editingMetadata() {
		return
	}
	if v.State.Searching {
		v.editInput(func(current string) string { return current + string(character) })
		return
	}
	v.insertRenameText(string(character))
}

// Backspace pops the last rune of the search or rename field (Rust
// KeyCode::Backspace while editing metadata).
func (v *View) Backspace() {
	if !v.editingMetadata() {
		return
	}
	if v.State.Searching {
		v.editInput(func(current string) string {
			runes := []rune(current)
			if len(runes) == 0 {
				return current
			}
			return string(runes[:len(runes)-1])
		})
		return
	}
	runes := []rune(v.State.Input)
	if v.State.InputCursor <= 0 || len(runes) == 0 {
		return
	}
	cursor := min(v.State.InputCursor, len(runes))
	runes = append(runes[:cursor-1], runes[cursor:]...)
	v.State.Input = string(runes)
	v.State.InputCursor = cursor - 1
}

// MoveInputCursor moves the rename cursor by delta runes.
func (v *View) MoveInputCursor(delta int) {
	if v == nil || !v.State.Renaming {
		return
	}
	runes := []rune(v.State.Input)
	cursor := v.State.InputCursor + delta
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(runes) {
		cursor = len(runes)
	}
	v.State.InputCursor = cursor
}

// SetInputCursor moves the rename cursor to a rune index.
func (v *View) SetInputCursor(index int) {
	if v == nil || !v.State.Renaming {
		return
	}
	runes := []rune(v.State.Input)
	if index < 0 {
		index = 0
	}
	if index > len(runes) {
		index = len(runes)
	}
	v.State.InputCursor = index
}

// DeleteInputAtCursor removes the rune under the rename cursor.
func (v *View) DeleteInputAtCursor() {
	if v == nil || !v.State.Renaming {
		return
	}
	runes := []rune(v.State.Input)
	cursor := v.State.InputCursor
	if cursor < 0 || cursor >= len(runes) {
		return
	}
	v.State.Input = string(append(runes[:cursor], runes[cursor+1:]...))
}

func (v *View) insertRenameText(text string) {
	if v == nil || !v.State.Renaming {
		return
	}
	text = filterLineBreaks(text)
	runes := []rune(v.State.Input)
	cursor := v.State.InputCursor
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(runes) {
		cursor = len(runes)
	}
	insert := []rune(text)
	next := make([]rune, 0, len(runes)+len(insert))
	next = append(next, runes[:cursor]...)
	next = append(next, insert...)
	next = append(next, runes[cursor:]...)
	v.State.Input = string(next)
	v.State.InputCursor = cursor + len(insert)
}

// filterLineBreaks keeps the single-line rename editor free of carriage
// returns and newlines (Rust #50216 TextArea::filter_line_breaks).
func filterLineBreaks(text string) string {
	text = strings.ReplaceAll(text, "\r", "")
	return strings.ReplaceAll(text, "\n", "")
}

func (v *View) clearRenameInput() {
	if v == nil {
		return
	}
	v.State.Input = ""
	v.State.InputCursor = 0
}

// Paste inserts sanitized pasted text at the active editor cursor (Rust
// handle_paste; the task composer that owned pasted images is gone).
func (v *View) Paste(text string) {
	if !v.editingMetadata() {
		return
	}
	text = strings.ReplaceAll(text, "\r", "")
	if v.State.Searching {
		text = strings.ReplaceAll(text, "\n", " ")
		v.editInput(func(current string) string { return current + text })
		return
	}
	v.insertRenameText(text)
}

// editInput applies an edit to the search field while searching and to the
// rename field otherwise, restarting the search selection like Rust's
// edit_input.
func (v *View) editInput(edit func(current string) string) {
	if v.State.Searching {
		v.State.Search = edit(v.State.Search)
		v.fitSelection()
		return
	}
	v.State.Input = edit(v.State.Input)
}

// ApplyRefresh replaces the rows while preserving the selection (Rust
// apply_agents_overview_thread_refresh). Renaming cancels if the selected
// thread disappeared.
func (v *View) ApplyRefresh(rows []Row, selectedThreadID string) {
	if v == nil {
		return
	}
	pending := strings.TrimSpace(v.selectionAfterRemoval)
	v.selectionAfterRemoval = ""
	selected := strings.TrimSpace(selectedThreadID)
	if pending != "" {
		// Rust #50505: the successor chosen before the removal wins over the
		// task the host would otherwise keep selected.
		selected = pending
	}
	if selected == "" {
		selected = v.SelectedThreadID()
	}
	if successor := v.successorForRebuild(rows, selected); successor != "" {
		selected = successor
	}
	view := New(rows, selected, v.ExitOnCancel)
	view.State = v.State
	view.worktreesEnabled = v.worktreesEnabled
	view.workspaceGroups = v.workspaceGroups
	view.usageLines = v.usageLines
	// Rust #42428: the shared composer, its focus and its Vim state are
	// retained across refreshes and reconnects instead of being rebuilt.
	view.composer = v.composer
	view.focus = v.focus
	view.composerVimEnabled = v.composerVimEnabled
	view.composerVimInsert = v.composerVimInsert
	// Rust #42455: retained previews follow the task list; previews for tasks
	// that disappeared are dropped.
	view.activity = v.activity
	view.pruneActivityRows()
	// Rust #49106: the published history window and the "Show more" state
	// survive refreshes; only the availability of another page is recomputed.
	view.paged = v.paged
	view.historyLimit = v.historyLimit
	view.showMoreLoading = v.showMoreLoading
	view.showMoreFailed = v.showMoreFailed
	// Rust #51500: a refresh keeps the pinned-section order and any in-flight
	// pin request.
	view.pinRanks = v.pinRanks
	view.devicePinRanks = v.devicePinRanks
	view.devicePinsLoaded = v.devicePinsLoaded
	view.sharedPinsUnsupported = v.sharedPinsUnsupported
	view.pinPending = v.pinPending
	view.recomputeProjectGroups()
	view.pruneUsageLines()
	view.refreshHistoryPaging()
	// Hidden roots stay hidden across refreshes; if the restored selection
	// points at one, move it to a visible row.
	view.fitSelection()
	if selected != "" && !containsThreadID(view.Rows, selected) && view.State.Renaming {
		view.State.Renaming = false
		view.State.RenameTarget = ""
		view.State.Input = ""
		view.State.InputCursor = 0
	}
	*v = *view
}

// SelectThread moves the selection to the visible task with this id and
// reports whether it is on screen (Rust #62990 click_row selects the clicked
// task before activating it).
func (v *View) SelectThread(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if v == nil || threadID == "" {
		return false
	}
	for _, index := range v.VisibleIndices() {
		if index < 0 || index >= len(v.Rows) {
			continue
		}
		if strings.TrimSpace(v.Rows[index].ThreadID) == threadID {
			v.Selected = index
			return true
		}
	}
	return false
}

// SelectShowMore moves the selection to the painted "Show more" row when
// another page exists.
func (v *View) SelectShowMore() bool {
	if v == nil || !v.hasMore {
		return false
	}
	v.Selected = ShowMoreIndex
	return true
}

func (v *View) SelectedThreadID() string {
	if v == nil || v.Selected < 0 || v.Selected >= len(v.Rows) {
		return ""
	}
	return strings.TrimSpace(v.Rows[v.Selected].ThreadID)
}

func containsThreadID(rows []Row, threadID string) bool {
	for i := range rows {
		if strings.TrimSpace(rows[i].ThreadID) == threadID {
			return true
		}
	}
	return false
}

// Prompt returns the metadata editor's label, input and placeholder text,
// mirroring Rust AgentsOverviewView::render's editor row. The command center
// has no task composer, so browsing renders nothing.
func (v *View) Prompt() (label, input, placeholder string) {
	if v == nil {
		return "", "", ""
	}
	switch {
	case v.State.Searching:
		return "Search › ", v.State.Search, ""
	case v.State.Renaming:
		return "Rename › ", v.State.Input, ""
	default:
		return "", "", ""
	}
}
