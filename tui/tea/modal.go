package tea

import (
	"fmt"
	"strconv"
	"strings"

	bubbletea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
	"codex_go/utils"
	"codex_go/voicehost"
)

type ModalKind string

const (
	ModalKindApproval    ModalKind = "approval"
	ModalKindElicitation ModalKind = "elicitation"
	ModalKindPicker      ModalKind = "picker"
	// ModalKindVoiceChannels hosts the microphone channel multi-select
	// (Rust #49836).
	ModalKindVoiceChannels ModalKind = "voice_channels"
	ModalKindUserInput     ModalKind = "user_input"
	ModalKindUsage         ModalKind = "usage"
	ModalKindStatusLine    ModalKind = "status_line"
	// ModalKindStatuslineProvider hosts the /statusline MCP provider picker
	// (Rust #61988 statusline_picker.rs).
	ModalKindStatuslineProvider ModalKind = "statusline_provider"
	ModalKindTitle              ModalKind = "terminal_title"
	ModalKindPermissions        ModalKind = "permissions"
	ModalKindExperimental       ModalKind = "experimental"
	ModalKindRateLimitSwitch    ModalKind = "rate_limit_switch"
	ModalKindReview             ModalKind = "review"
	ModalKindSkills             ModalKind = "skills"
	ModalKindManageSkills       ModalKind = "manage_skills"
	ModalKindExternalImport     ModalKind = "external_agent_import"
	ModalKindHooksBrowser       ModalKind = "hooks_browser"
	ModalKindPluginsBrowser     ModalKind = "plugins_browser"
	ModalKindAgent              ModalKind = "agent"
	ModalKindAgents             ModalKind = "agents"
	ModalKindTheme              ModalKind = "theme"
	ModalKindPets               ModalKind = "pets"
	ModalKindMemories           ModalKind = "memories"
	ModalKindFeedback           ModalKind = "feedback"
	ModalKindAutoReview         ModalKind = "auto_review_denials"
	ModalKindGoal               ModalKind = "goal"
	ModalKindPresets            ModalKind = "presets"
	ModalKindConfig             ModalKind = "config"
	ModalKindMisalignment       ModalKind = "misalignment"
	ModalKindWindowsSandbox     ModalKind = "windows_sandbox"
	ModalKindRunningTaskExit    ModalKind = "running_task_exit"
	ModalKindWorktree           ModalKind = "worktree"
	ModalKindGeneric            ModalKind = "generic"
)

type ModalOption struct {
	ID                   string
	Label                string
	Description          string
	SelectedDescription  string
	DisabledReason       string
	DisabledGutterMarker string
	Shortcut             string
	// SecondaryShortcut is a second key that accepts the selected final model
	// or reasoning row without saving defaults (Rust #45831).
	SecondaryShortcut string
	// SecondaryFooterHint replaces the view footer while this row is selected.
	SecondaryFooterHint string
	// DisplayShortcut overrides the key hint painted after the label when it
	// differs from the routing shortcut (Rust ApprovalOption.display_shortcut).
	// The exec-approval decline row binds Esc/n but displays "esc".
	DisplayShortcut string
	Disabled        bool
	// RequireConfirmation arms the option on its first activation and only
	// runs it on a second activation (Rust SelectionItem
	// require_explicit_confirmation, #44744). Destructive options such as
	// permanent deletion keep this; archive does not.
	RequireConfirmation bool
}

type ModalRequestMsg struct {
	ID string
	// ServerRequestID identifies the app-server request whose answer this view
	// collects. It is distinct from the local view ID used by request brokers,
	// so serverRequest/resolved can dismiss the correct modal (Rust #55682).
	ServerRequestID string
	// BackendID identifies the backend that sent the request when the host
	// multiplexes several connections (Rust #58457 pending_requests). Zero
	// means the displayed backend.
	BackendID codextui.BackendID
	// ThreadID identifies the thread that owns a server request. Reused RPC
	// ids across subagent connections must only dismiss the matching prompt
	// (Rust #68751).
	ThreadID          string
	Kind              ModalKind
	Title             string
	Body              string
	Options           []ModalOption
	FooterNote        string
	FooterHint        string
	ReopenOnCancel    bool
	ColumnWidth       bottompane.ColumnWidthConfig
	DescriptionLayout bottompane.SelectionDescriptionLayout
}

type ApprovalRequestMsg struct {
	ID              string
	ServerRequestID string
	// BackendID identifies the backend that sent the request when the host
	// multiplexes several connections (Rust #58457 pending_requests). Zero
	// means the displayed backend, or the backend recorded for ThreadID.
	BackendID codextui.BackendID
	// ThreadID names the thread whose turn asked for approval. A request from a
	// background thread waits in the queue instead of covering the active
	// conversation (Rust #58720).
	ThreadID string
	Title    string
	Body     string
	Command  string
	// NotificationSubject names the request in the desktop notification
	// (command, terminal input or network host; Rust #59256). Empty falls back
	// to Command.
	NotificationSubject string
	Options             []ModalOption
	// CallID is the command execution row this approval belongs to. It is
	// needed to decide whether cancelling the request completes that row as
	// Declined (Rust #70397).
	CallID string
	// CommandApproval is true for a plain command execution approval whose
	// effective approval id and network context are absent. The TUI combines it
	// with its own running-command state to mirror Rust's has_command_row.
	CommandApproval bool
	// HasCommandRow is true when the approval owns an already-pending command
	// row. Initial command approvals set it only when the row is running;
	// sandbox retries, network approvals, and terminal-input approvals do not.
	HasCommandRow bool
	// SandboxDenialRetry distinguishes a retry approval for an attempt that
	// already ran from the initial command approval.
	SandboxDenialRetry bool
}

// AppLinkAction is one host-side effect of the app-link popup (Rust
// bottom_pane::app_link_view::AppLinkEvent). The model never performs these
// itself; Options.OnAppLinkAction forwards them to the host as they happen.
type AppLinkAction struct {
	Kind    bottompane.AppLinkEventKind
	URL     string
	AppID   string
	Enabled bool
}

// AppLinkActionOpenURL is the action that asks the host to open the
// install/sign-in URL in the user's browser.
const AppLinkActionOpenURL = bottompane.AppLinkEventOpenURL

type ModalResponse struct {
	ID          string
	Kind        ModalKind
	OptionID    string
	OptionLabel string
	Cancelled   bool
	// CommandCallID/HasCommandRow/SandboxDenialRetry let the host emit the
	// command approval decision with Rust #70397's initial-vs-retry semantics.
	CommandCallID      string
	HasCommandRow      bool
	SandboxDenialRetry bool
	Elicitation        *ElicitationDecision
	Picker             *PickerDecision
	UserInput          *UserInputDecision
}

type ModalResponseFunc func(ModalResponse) bubbletea.Cmd

type ElicitationDecision struct {
	Action  string
	Content map[string]any
	Persist string
}

type PickerDecision struct {
	Kind            string
	Value           string
	ReasoningEffort string
	Scope           string
	// SessionOnly keeps an alternate-provider model choice on the current
	// session instead of persisting it as the user default (Rust #63553).
	SessionOnly bool
	// CloudStaged marks a Cloud model choice that the TUI has staged for the
	// next turn. The host must not send thread/settings/update now (Rust
	// #65816 keeps the accepted model until the turn is admitted).
	CloudStaged bool
}

type UserInputDecision struct {
	Answers     map[string]string
	AnswerLists map[string][]string
	TimedOut    bool
}

type modalState struct {
	id              string
	serverRequestID string
	// threadID is the thread that asked for this approval; empty for requests
	// that are not thread scoped (Rust #58720).
	threadID string
	// commandCallID/HasCommandRow/SandboxDenialRetry carry the Rust #70397
	// command-row distinction to the response handler.
	commandCallID      string
	hasCommandRow      bool
	sandboxDenialRetry bool
	kind               ModalKind
	title              string
	body               string
	bodyOffset         int
	options            []ModalOption
	selected           int
	// optionScrollTop/optionVisibleRows track the rendered result viewport so
	// page navigation uses the rows that actually fit (Rust #46680).
	optionScrollTop   int
	optionVisibleRows int
	footerNote        string
	footerHint        string
	reopenOnCancel    bool
	// selectionView marks modals built from chatwidget.SelectionView (Rust's
	// bottom-pane ListSelectionView). They render the title and subtitle as a
	// single header paragraph followed by the picker's blank scroll rows, while
	// centered confirmation overlays keep the plain dialog spacing.
	selectionView bool
	// confirmationView marks Rust's `SelectionViewParams::confirmation()` dialogs
	// (centered over the retained composer). They keep the picker layout but
	// wrap their header paragraph to the dialog rect instead of the terminal.
	confirmationView bool
	// inlinePicker marks a Rust `SelectionViewParams::picker()` view that must
	// stay in the bottom pane even though its kind normally floats as a centered
	// dialog (the `/daemon` menu).
	inlinePicker      bool
	columnWidth       bottompane.ColumnWidthConfig
	descriptionLayout bottompane.SelectionDescriptionLayout
	keymapCapture     *keymapCaptureState
	// armedOptionID tracks an option whose RequireConfirmation gate has been
	// passed once; a second activation runs it (Rust #44744).
	armedOptionID string
	// sessionOnlyRequested routes the next picker response through Rust's
	// AppEvent::SelectSessionModel path instead of the persistent default path.
	sessionOnlyRequested bool
	// advancedReasoning marks the Max/Ultra-only reasoning submenu (Rust #45831).
	advancedReasoning bool

	elicitation *bottompane.ElicitationFormRequest
	// notice carries a form-validation error (for example a missing required
	// field) inside the dialog surface. Rust renders these in the form itself
	// rather than in the footer notice row.
	notice string
	// userVerification marks the openai/userVerification elicitation so its
	// title and request details carry terminal hyperlinks (Rust #51458).
	userVerification bool
	// appLink is the validated tool-suggestion popup shown in place of the plain
	// elicitation form (Rust #48015 app link view).
	appLink *bottompane.AppLinkView
	// appLinkActionsDelivered counts the view events already handed to the host.
	appLinkActionsDelivered int
	modelPicker             *codextui.ModelPicker
	// modelPickerLoading marks Rust #63553's model loading view: the picker
	// opened before the provider's catalog arrived.
	modelPickerLoading  bool
	modelReasoning      *codextui.ModelReasoningPicker
	planReasoningScope  *codextui.PlanReasoningScopePicker
	sessionPicker       *codextui.SessionPickerState
	sessionPickerNotice string
	sessionAction       *codextui.SessionSelection
	// sessionActionCommand distinguishes /logout from /delete while reusing
	// the runtime confirmation modal (#70205).
	sessionActionCommand   codextui.Command
	exitAfterSessionAction bool
	// transcriptExportLoadedOnly captures the running-turn loaded-only choice
	// when the /export picker opens (Rust #70205).
	transcriptExportLoadedOnly bool
	// unarchivePrompt hosts the archived-conversation confirmation and
	// retrySelection is the resume/fork to retry after unarchiving (Rust
	// unarchive_prompt.rs + session_start.rs).
	unarchivePrompt        *unarchivePromptState
	retrySelection         *codextui.SessionSelection
	themePicker            *codextui.ThemePicker
	themeFilter            string
	themeSubtitle          string
	themeScrollTop         int
	themeVisibleRows       int
	userInput              *codextui.RequestUserInputState
	statusLineSetup        *statusLineSetupModal
	terminalTitleSetup     *terminalTitleSetupModal
	customPrompt           *bottompane.CustomPromptView
	customPromptSubmit     func(string) bubbletea.Cmd
	goalObjective          string
	memories               *memoriesModalState
	feedback               *feedbackModalState
	configPanel            *configPanelState
	keymapPanel            *keymapPanelState
	keymapInspector        *keymapInspectorState
	manageSkills           *manageSkillsModalState
	externalAgentMigration *externalAgentMigrationModalState
	hooksBrowser           *hooksBrowserModalState
	pluginBrowser          *pluginBrowserModalState
	worktreeBrowser        *worktreeBrowserState
	// sessionCheckout hosts the `/new` and `/fork` choice between staying in
	// the current Git worktree and creating a managed checkout (Rust #43120,
	// #50416).
	sessionCheckout *sessionCheckoutPickerState
	// voiceChannels hosts the microphone channel multi-select and the device it
	// belongs to (Rust #49836 open_realtime_input_channels).
	voiceChannels      *bottompane.MultiSelectPicker
	voiceChannelDevice voicehost.AudioDevice
}

func DefaultApprovalOptions() []ModalOption {
	// Mirrors Rust's ExecApprovalOptions labels and key hints
	// (bottom_pane/approval_overlay.rs).
	return []ModalOption{
		{ID: "allow_once", Label: "Yes, proceed", Shortcut: "y"},
		{ID: "allow_session", Label: "Yes, and don't ask again for this command in this session", Shortcut: "a"},
		{ID: "deny", Label: "No, and tell Codex what to do differently", Shortcut: "d", DisplayShortcut: "esc"},
	}
}

// modalShowsOptionShortcut mirrors Rust's ApprovalOverlay row suffix: only
// approval-style surfaces append the key hint to the option label.
func (m *Model) modalShowsOptionShortcut() bool {
	if m == nil || m.modal == nil {
		return false
	}
	switch m.modal.kind {
	case ModalKindApproval, ModalKindElicitation, ModalKindPermissions, ModalKindStatuslineProvider:
		return true
	default:
		return false
	}
}

// modalOptionIndent mirrors Rust's menu-surface inset: elicitation and
// request-user-input views render their rows inside a two-column inset, while
// the approval overlay paints its option rows at the left edge.
func (m *Model) modalOptionIndent() string {
	if m == nil || m.modal == nil {
		return ""
	}
	switch m.modal.kind {
	case ModalKindElicitation, ModalKindUserInput:
		return "  "
	default:
		return ""
	}
}

func (m *Model) modalOptionLabel(option ModalOption) string {
	label := option.Label
	if option.Disabled {
		label += " [disabled]"
	}
	if hint := m.modalOptionShortcutHint(option); hint != "" {
		label += " (" + hint + ")"
	}
	return label
}

// modalOptionShortcutHint mirrors Rust's ApprovalOption.display_shortcut: the
// hint painted after the label prefers DisplayShortcut and falls back to the
// routing key.
func (m *Model) modalOptionShortcutHint(option ModalOption) string {
	if !m.modalShowsOptionShortcut() {
		return ""
	}
	if option.DisplayShortcut != "" {
		return option.DisplayShortcut
	}
	return option.Shortcut
}

func (m *Model) openApprovalModal(message ApprovalRequestMsg) bubbletea.Cmd {
	body := strings.TrimSpace(message.Body)
	if strings.TrimSpace(message.Command) != "" {
		if body != "" {
			body += "\n"
		}
		body += "$ " + strings.TrimSpace(message.Command)
	}
	options := message.Options
	if len(options) == 0 {
		options = DefaultApprovalOptions()
	}
	m.openModal(ModalRequestMsg{
		ID:              message.ID,
		ServerRequestID: message.ServerRequestID,
		Kind:            ModalKindApproval,
		Title:           firstNonEmpty(message.Title, "Approval request"),
		Body:            body,
		Options:         options,
	})
	if m.modal != nil && m.modal.kind == ModalKindApproval {
		m.modal.threadID = strings.TrimSpace(message.ThreadID)
		m.modal.commandCallID = strings.TrimSpace(message.CallID)
		m.modal.sandboxDenialRetry = message.SandboxDenialRetry
		m.modal.hasCommandRow = m.modal.hasCommandRow || message.HasCommandRow ||
			(message.CommandApproval && !message.SandboxDenialRetry && m.hasRunningCommandRow(message.ThreadID, message.CallID))
	}
	subject := strings.TrimSpace(message.NotificationSubject)
	if subject == "" {
		subject = message.Command
	}
	return m.queueNotification(chatwidget.ExecApprovalRequestedSubjectNotification(subject))
}

// openApprovalRequest preserves every concurrent approval. Rust's bottom pane
// keeps delayed approval requests in FIFO order, so an approval that arrives
// while another approval modal is visible must not overwrite the first one.
func (m *Model) hasRunningCommandRow(threadID string, callID string) bool {
	if m == nil {
		return false
	}
	if strings.TrimSpace(threadID) != "" && strings.TrimSpace(m.currentThreadID()) != "" && strings.TrimSpace(threadID) != strings.TrimSpace(m.currentThreadID()) {
		return false
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return false
	}
	state := m.toolCalls[callID]
	return state != nil && !state.Completed && state.MessageIndex >= 0 && isShellToolName(state.ToolName)
}

func (m *Model) openApprovalRequest(message ApprovalRequestMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.modal != nil && m.modal.kind == ModalKindApproval {
		m.pendingApprovals = append(m.pendingApprovals, message)
		return nil
	}
	return m.openApprovalModal(message)
}

func (m *Model) openNextPendingApproval() bubbletea.Cmd {
	// Rust keeps a single delayed_approval_requests queue, so every path that
	// advances it must use the same thread matcher.
	return m.openNextThreadApproval()
}

func (m *Model) removePendingApproval(requestID string, threadID string) bool {
	if m == nil || requestID == "" {
		return false
	}
	for index, pending := range m.pendingApprovals {
		if threadID != "" && strings.TrimSpace(pending.ThreadID) != threadID {
			continue
		}
		if strings.TrimSpace(pending.ServerRequestID) != requestID && strings.TrimSpace(pending.ID) != requestID {
			continue
		}
		m.pendingApprovals = append(m.pendingApprovals[:index], m.pendingApprovals[index+1:]...)
		return true
	}
	return false
}

func (m *Model) openModal(message ModalRequestMsg) {
	if m != nil && m.modal == nil {
		m.statusTimer.PauseAt(m.currentTime())
	}
	options := normalizeModalOptions(message.Options)
	if len(options) == 0 {
		options = []ModalOption{{ID: "ok", Label: "OK", Shortcut: "enter"}}
	}
	columnWidth := message.ColumnWidth
	descriptionLayout := message.DescriptionLayout
	if message.Kind == ModalKindPicker {
		// Rust SelectionViewParams::picker() gives every panel picker stable
		// all-row columns and hides descriptions below a 24-column right pane.
		columnWidth = bottompane.NewColumnWidthConfig(bottompane.ColumnWidthAutoAllRows, nil)
		descriptionLayout = bottompane.NewHideWhenNarrowDescriptionLayout(24)
	}
	m.replaceModal(&modalState{
		id:                strings.TrimSpace(message.ID),
		serverRequestID:   strings.TrimSpace(message.ServerRequestID),
		threadID:          strings.TrimSpace(message.ThreadID),
		kind:              message.Kind,
		title:             firstNonEmpty(message.Title, "Select an option"),
		body:              strings.TrimSpace(message.Body),
		options:           options,
		footerNote:        strings.TrimSpace(message.FooterNote),
		footerHint:        strings.TrimSpace(message.FooterHint),
		reopenOnCancel:    message.ReopenOnCancel,
		columnWidth:       columnWidth,
		descriptionLayout: descriptionLayout,
	})
	m.quickDialMenu = false
	m.notice = ""
}

// settingsCommandHoldsQueue mirrors the Rust settings_picker predicate in
// input_flow.rs. The command carries this distinction because /tui and some
// memory prompts share a generic modal kind.
func settingsCommandHoldsQueue(command codextui.Command) bool {
	switch command {
	case codextui.CommandKeymap,
		codextui.CommandTheme,
		codextui.CommandConfig,
		codextui.CommandTUI,
		codextui.CommandExperimental,
		codextui.CommandMemories,
		codextui.CommandPets:
		return true
	default:
		return false
	}
}

// modalIsQueuePicker also covers session and checkout pickers, which do not
// start from a settings command.
func modalIsQueuePicker(modal *modalState) bool {
	if modal == nil {
		return false
	}
	switch modal.kind {
	case ModalKindPicker,
		ModalKindConfig,
		ModalKindTheme,
		ModalKindMemories,
		ModalKindPets,
		ModalKindExperimental,
		ModalKindReview:
		return true
	}
	return modal.keymapPanel != nil || modal.configPanel != nil || modal.sessionCheckout != nil || modal.sessionPicker != nil
}

func (m *Model) holdQueueForPicker() {
	if m != nil && (m.isUserTurnPendingOrRunning() || len(m.queued) > 0 || len(m.rejectedSteers) > 0) {
		m.pickerQueueHold = true
	}
}

func (m *Model) replaceModal(next *modalState) {
	if m == nil {
		return
	}
	if m.modal != nil && m.modal != next && m.modal.kind != next.kind &&
		modalKindUsesParentBackdrop(next.kind) {
		m.modalParents = append(m.modalParents, m.modal)
	}
	m.modal = next
	if modalIsQueuePicker(next) {
		m.holdQueueForPicker()
	}
}

func modalKindUsesParentBackdrop(kind ModalKind) bool {
	switch kind {
	case ModalKindGeneric,
		ModalKindReview,
		ModalKindApproval,
		ModalKindElicitation,
		ModalKindUserInput,
		ModalKindFeedback,
		ModalKindRateLimitSwitch,
		ModalKindRunningTaskExit,
		ModalKindMisalignment,
		ModalKindWindowsSandbox:
		return true
	default:
		return false
	}
}

func (m *Model) restoreParentModal() {
	if m == nil || m.modal != nil || len(m.modalParents) == 0 {
		return
	}
	m.modal = m.modalParents[len(m.modalParents)-1]
	m.modalParents = m.modalParents[:len(m.modalParents)-1]
}

func (m *Model) clearModalStack() {
	if m == nil {
		return
	}
	m.modalParents = nil
}

func normalizeModalOptions(options []ModalOption) []ModalOption {
	out := make([]ModalOption, 0, len(options))
	for i, option := range options {
		label := strings.TrimSpace(option.Label)
		if label == "" {
			continue
		}
		id := strings.TrimSpace(option.ID)
		if id == "" {
			id = fmt.Sprintf("option_%d", i+1)
		}
		out = append(out, ModalOption{
			ID:                   id,
			Label:                label,
			Description:          strings.TrimSpace(option.Description),
			SelectedDescription:  strings.TrimSpace(option.SelectedDescription),
			DisabledReason:       strings.TrimSpace(option.DisabledReason),
			DisabledGutterMarker: strings.TrimSpace(option.DisabledGutterMarker),
			Shortcut:             strings.ToLower(strings.TrimSpace(option.Shortcut)),
			SecondaryShortcut:    strings.ToLower(strings.TrimSpace(option.SecondaryShortcut)),
			SecondaryFooterHint:  strings.TrimSpace(option.SecondaryFooterHint),
			DisplayShortcut:      strings.ToLower(strings.TrimSpace(option.DisplayShortcut)),
			Disabled:             option.Disabled,
			RequireConfirmation:  option.RequireConfirmation,
		})
	}
	return out
}

// modalCancelKey reports whether the configured list.cancel binding (or the
// default Esc/Ctrl+C) cancels the current modal. Rust ListSelectionView uses
// the list keymap for cancel; Go's modal surfaces share this helper so custom
// Unicode/Super bindings work consistently.
func sidebarChooserListActionWithDefaults(config *codextui.KeymapConfig, message keymsg.KeyMsg) string {
	if action := sidebarChooserListActionWithConfig(config, message); action != "" {
		return action
	}
	return sidebarChooserListAction(message)
}

func (m *Model) modalCancelKey(message keymsg.KeyMsg) bool {
	if m == nil || m.modal == nil {
		return false
	}
	switch message.Type {
	case keymsg.KeyEsc, keymsg.KeyCtrlC:
		return true
	}
	return false
}

func (m *Model) updateModal(message keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil {
		return nil
	}
	if m.modal.id == resumeCWDPromptID && message.Type == keymsg.KeyCtrlC {
		m.modal = nil
		m.pendingResumeCWD = nil
		return bubbletea.Quit
	}
	if m.modal.configPanel != nil {
		return m.updateConfigPanelKey(message)
	}
	if m.modal.keymapPanel != nil {
		return m.updateKeymapPanelKey(message)
	}
	if m.modal.keymapInspector != nil {
		return m.updateKeymapInspector(message)
	}
	if m.modal.themePicker != nil {
		return m.updateThemePickerModal(message)
	}
	if m.modal.manageSkills != nil {
		return m.updateManageSkillsModal(message)
	}
	if m.modal.voiceChannels != nil {
		return m.updateVoiceChannelsModal(message)
	}
	if m.modal.externalAgentMigration != nil {
		return m.updateExternalAgentMigrationModal(message)
	}
	if m.modal.hooksBrowser != nil {
		return m.updateHooksBrowserModal(message)
	}
	if m.modal.pluginBrowser != nil {
		return m.updatePluginBrowserModal(message)
	}
	if m.modal.worktreeBrowser != nil {
		return m.updateWorktreeBrowserModal(message)
	}
	if m.modal.customPrompt != nil {
		return m.updateCustomPromptModal(message)
	}
	if m.modal.keymapCapture != nil {
		return m.updateKeymapCapture(message)
	}
	if m.modal != nil && m.modal.sessionAction != nil && m.keymapConfig != nil &&
		m.keymapConfig.HasCustomBinding("list", "cancel") && message.Type == keymsg.KeyRunes &&
		sidebarChooserListActionWithDefaults(m.keymapConfig, message) == "cancel" {
		m.suppressCurrentViewKeyUntilRelease()
		return m.respondModal(true)
	}
	if m.modal.memories != nil {
		return m.updateMemoriesModal(message)
	}
	if m.modal.feedback != nil {
		return m.updateFeedbackModal(message)
	}
	if m.modal.unarchivePrompt != nil {
		return m.updateUnarchivePromptModal(message)
	}
	if m.modal.kind == ModalKindExperimental {
		// The popup owns its keys: toggling, saving, and the in-flight guard
		// (Rust ExperimentalFeaturesView).
		return m.updateExperimentalModal(message)
	}
	if m.modal.sessionPicker != nil {
		return m.updateSessionPickerModal(message)
	}
	if m.modal.userInput != nil {
		userInput := m.modal.userInput
		if userInput.ConfirmUnanswered && message.Type == keymsg.KeyEsc {
			return m.respondModal(true)
		}
		if !userInput.ConfirmUnanswered && userInput.HasOptions() {
			switch message.Type {
			case keymsg.KeyTab:
				if userInput.NotesVisible {
					userInput.ClearNotes()
				} else {
					userInput.BeginNotes()
				}
				m.refreshRequestUserInputModal()
				return nil
			case keymsg.KeyEsc:
				if userInput.NotesVisible {
					userInput.ClearNotes()
					m.refreshRequestUserInputModal()
					return nil
				}
			case keymsg.KeyBackspace:
				if userInput.NotesVisible {
					userInput.BackspaceDraft()
					if userInput.Draft == "" {
						userInput.ClearNotes()
					}
					m.refreshRequestUserInputModal()
					return nil
				}
			case keymsg.KeyRunes:
				key := strings.ToLower(string(message.Runes))
				if userInput.NotesVisible {
					userInput.AppendDraft(string(message.Runes))
					m.refreshRequestUserInputModal()
					return nil
				}
				if !m.requestUserInputShortcutMatches(key) {
					userInput.BeginNotes()
					userInput.AppendDraft(string(message.Runes))
					m.refreshRequestUserInputModal()
					return nil
				}
			}
		}
		if !userInput.ConfirmUnanswered && !userInput.HasOptions() {
			switch message.Type {
			case keymsg.KeyRunes:
				userInput.AppendDraft(string(message.Runes))
				m.refreshRequestUserInputModal()
				return nil
			case keymsg.KeyBackspace:
				userInput.BackspaceDraft()
				m.refreshRequestUserInputModal()
				return nil
			}
		}
	}
	if m.modal.statusLineSetup != nil || m.modal.terminalTitleSetup != nil {
		switch message.Type {
		case keymsg.KeySpace:
			return m.toggleStatusSetupSelection()
		case keymsg.KeyRunes:
			if string(message.Runes) == " " {
				return m.toggleStatusSetupSelection()
			}
		}
	}
	if m.modal.kind == ModalKindExperimental {
		switch message.Type {
		case keymsg.KeySpace:
			m.toggleExperimentalSelection()
			return nil
		case keymsg.KeyRunes:
			if string(message.Runes) == " " {
				m.toggleExperimentalSelection()
				return nil
			}
		}
	}
	if m.modal.kind == ModalKindMisalignment {
		switch message.Type {
		case keymsg.KeyPgUp:
			m.scrollMisalignmentBody(-m.misalignmentBodyPage())
			return nil
		case keymsg.KeyPgDown:
			m.scrollMisalignmentBody(m.misalignmentBodyPage())
			return nil
		}
	}
	switch message.Type {
	case keymsg.KeyEsc:
		return m.respondModal(true)
	case keymsg.KeyCtrlC:
		// Rust #65162: approval, elicitation and picker prompts cancel on Ctrl+C.
		return m.respondModal(true)
	case keymsg.KeyEnter:
		return m.activateModalOption(m.modal.selected)
	case keymsg.KeyUp:
		m.moveModalSelection(-1)
		m.disarmModalOption()
		return nil
	case keymsg.KeyDown, keymsg.KeyTab:
		m.moveModalSelection(1)
		m.disarmModalOption()
		return nil
	case keymsg.KeyPgUp:
		m.moveModalSelectionPage(-max(m.modal.optionVisibleRows, 1))
		m.disarmModalOption()
		return nil
	case keymsg.KeyPgDown:
		m.moveModalSelectionPage(max(m.modal.optionVisibleRows, 1))
		m.disarmModalOption()
		return nil
	case keymsg.KeyHome, keymsg.KeyCtrlHome:
		m.selectModalEdge(false)
		m.disarmModalOption()
		return nil
	case keymsg.KeyEnd, keymsg.KeyCtrlEnd:
		m.selectModalEdge(true)
		m.disarmModalOption()
		return nil
	case keymsg.KeyRunes:
		key := strings.ToLower(string(message.Runes))
		if key == "" {
			return nil
		}
		if m.modal.selected >= 0 && m.modal.selected < len(m.modal.options) {
			selected := m.modal.options[m.modal.selected]
			if !selected.Disabled && strings.EqualFold(selected.SecondaryShortcut, key) {
				m.modal.sessionOnlyRequested = true
				m.disarmModalOption()
				return m.respondModal(false)
			}
		}
		for i, option := range m.modal.options {
			if option.Disabled {
				continue
			}
			if option.Shortcut == key || (m.modal.kind != ModalKindStatuslineProvider && fmt.Sprintf("%d", i+1) == key) {
				return m.activateModalOption(i)
			}
		}
	}
	return nil
}

func (m *Model) misalignmentBodyPage() int {
	if m == nil || m.height <= 0 {
		return 10
	}
	page := m.height / 2
	if page < 3 {
		page = 3
	}
	return page
}

func (m *Model) scrollMisalignmentBody(delta int) {
	if m == nil || m.modal == nil || delta == 0 {
		return
	}
	lines := strings.Split(m.modal.body, "\n")
	maxLines := m.misalignmentBodyPage()
	maxOffset := len(lines) - maxLines
	if maxOffset < 0 {
		maxOffset = 0
	}
	m.modal.bodyOffset += delta
	if m.modal.bodyOffset < 0 {
		m.modal.bodyOffset = 0
	}
	if m.modal.bodyOffset > maxOffset {
		m.modal.bodyOffset = maxOffset
	}
}

func (m *Model) renderMisalignmentBody() string {
	if m == nil || m.modal == nil {
		return ""
	}
	body := strings.TrimRight(m.modal.body, "\r\n")
	lines := strings.Split(body, "\n")
	maxLines := m.misalignmentBodyPage()
	if len(lines) <= maxLines {
		m.modal.bodyOffset = 0
		return body
	}
	maxOffset := len(lines) - maxLines
	if m.modal.bodyOffset > maxOffset {
		m.modal.bodyOffset = maxOffset
	}
	if m.modal.bodyOffset < 0 {
		m.modal.bodyOffset = 0
	}
	start := m.modal.bodyOffset
	end := start + maxLines
	if end > len(lines) {
		end = len(lines)
	}
	out := append([]string(nil), lines[start:end]...)
	if start > 0 {
		out = append([]string{"↑ older findings"}, out...)
	}
	if end < len(lines) {
		out = append(out, "↓ newer findings · PgUp/PgDn")
	}
	return strings.Join(out, "\n")
}

// activateModalOption selects an option and runs it, except that an option
// marked RequireConfirmation is only armed on the first activation (Rust
// #44744: destructive actions keep an explicit second confirmation while
// archiving acts immediately).
func (m *Model) activateModalOption(index int) bubbletea.Cmd {
	if m == nil || m.modal == nil || index < 0 || index >= len(m.modal.options) {
		return nil
	}
	option := m.modal.options[index]
	if option.Disabled {
		return nil
	}
	m.modal.selected = index
	if option.RequireConfirmation && m.modal.armedOptionID != option.ID {
		m.modal.armedOptionID = option.ID
		m.modal.footerNote = "Press enter again to confirm."
		return nil
	}
	m.modal.armedOptionID = ""
	m.modal.footerNote = ""
	return m.respondModal(false)
}

func (m *Model) disarmModalOption() {
	if m == nil || m.modal == nil || m.modal.armedOptionID == "" {
		return
	}
	m.modal.armedOptionID = ""
	m.modal.footerNote = ""
}

func (m *Model) updateCustomPromptModal(message keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil || m.modal.customPrompt == nil {
		return nil
	}
	modal := m.modal
	prompt := modal.customPrompt
	if message.Type == keymsg.KeyRunes {
		if message.Paste {
			prompt.HandlePaste(string(message.Runes))
		} else {
			for _, ch := range message.Runes {
				prompt.HandleRuneAt(ch, m.currentTime())
			}
		}
	} else {
		switch message.Type {
		case keymsg.KeyEsc:
			prompt.HandleKey("esc")
		case keymsg.KeyCtrlC:
			prompt.HandleKey("ctrl-c")
		case keymsg.KeyEnter:
			prompt.HandleKey("enter")
		case keymsg.KeyBackspace:
			prompt.HandleKey("backspace")
		case keymsg.KeyDelete:
			prompt.HandleKey("delete")
		case keymsg.KeyLeft:
			prompt.HandleKey("left")
		case keymsg.KeyRight:
			prompt.HandleKey("right")
		case keymsg.KeyUp:
			prompt.HandleKey("up")
		case keymsg.KeyDown:
			prompt.HandleKey("down")
		case keymsg.KeyHome:
			prompt.HandleKey("home")
		case keymsg.KeyEnd:
			prompt.HandleKey("end")
		default:
			prompt.HandleKey(message.String())
		}
	}
	if !prompt.IsComplete() {
		return nil
	}
	m.modal = nil
	if prompt.Completion == bottompane.CustomPromptCancelled {
		return nil
	}
	name, ok := prompt.LastSubmitted()
	if !ok || modal.customPromptSubmit == nil {
		return nil
	}
	return modal.customPromptSubmit(name)
}

func (m *Model) updateSessionPickerModal(message keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil || m.modal.sessionPicker == nil {
		return nil
	}
	picker := m.modal.sessionPicker
	switch message.Type {
	case keymsg.KeyEsc:
		if strings.TrimSpace(picker.Query) != "" {
			picker.Query = ""
			picker.SelectFirst()
			m.syncSessionPickerModalSelection()
			return nil
		}
		return m.respondModal(true)
	case keymsg.KeyCtrlC:
		return m.respondModal(true)
	case keymsg.KeyEnter:
		return m.respondModal(false)
	case keymsg.KeyUp:
		picker.Move(-1)
	case keymsg.KeyDown:
		picker.Move(1)
	case keymsg.KeyPgUp:
		picker.MovePage(-sessionPickerPageStep(m))
	case keymsg.KeyPgDown:
		picker.MovePage(sessionPickerPageStep(m))
	case keymsg.KeyHome, keymsg.KeyCtrlHome:
		picker.SelectFirst()
	case keymsg.KeyEnd, keymsg.KeyCtrlEnd:
		picker.SelectLast()
	case keymsg.KeyTab, keymsg.KeyShiftTab:
		picker.ToggleToolbarFocus()
	case keymsg.KeyLeft, keymsg.KeyRight:
		previous := picker.FilterMode
		direction := codextui.SessionFilterNext
		if message.Type == keymsg.KeyLeft {
			direction = codextui.SessionFilterPrevious
		}
		picker.ChangeFocusedToolbarValueDirection(direction)
		m.syncSessionPickerModalSelection()
		if picker.FilterMode != previous {
			// Rust start_initial_load: a filter change restarts the listing with
			// that filter's ThreadListCwdFilter (resume_picker.rs
			// change_filter_mode), so Repo can reach linked checkouts the Cwd
			// listing never returned.
			return m.sessionPickerRefreshCmd(m.modal.id, picker)
		}
		return nil
	case keymsg.KeyCtrlO:
		picker.ToggleDensity()
	case keymsg.KeyCtrlE:
		if item, ok := picker.SelectedItem(); ok {
			wasExpanded := picker.Expanded[item.ThreadID]
			picker.ToggleExpanded(item.ThreadID)
			m.syncSessionPickerModalSelection()
			if !wasExpanded {
				// The expanded row shows the conversation preview, which is
				// loaded lazily (Rust toggle_selected_expansion).
				return m.requestTranscriptPreview(item)
			}
			return nil
		}
	case keymsg.KeyCtrlT:
		if item, ok := picker.SelectedItem(); ok {
			// Rust open_selected_transcript: ctrl+t opens the selected session's
			// full transcript in the pager overlay.
			return m.openSelectedSessionTranscript(item)
		}
	case keymsg.KeyBackspace:
		if picker.Query != "" {
			runes := []rune(picker.Query)
			picker.Query = string(runes[:len(runes)-1])
			picker.SelectFirst()
		}
	case keymsg.KeyRunes:
		text := string(message.Runes)
		if text == "" {
			return nil
		}
		if picker.Action != codextui.SessionPickerResume && strings.TrimSpace(picker.Query) == "" {
			for i := range picker.VisibleItems() {
				if modelPickerShortcut(i) == text {
					picker.Select(i)
					m.syncSessionPickerModalSelection()
					return m.respondModal(false)
				}
				if i >= 8 {
					break
				}
			}
		}
		lower := strings.ToLower(text)
		switch lower {
		case "o":
			if message.Alt {
				return nil
			}
		case "e":
			if message.Alt {
				return nil
			}
		}
		if text == " " || !message.Alt {
			picker.Query += text
			picker.SelectFirst()
		}
	}
	m.syncSessionPickerModalSelection()
	if picker.PendingPageDown() || picker.ShouldLoadNextPage() || picker.SearchNeedsMorePages() || picker.NeedsMinimumRowsForView(sessionPickerListHeight(m.height)) {
		// Rust maybe_load_more_for_scroll: moving within LOAD_NEAR_THRESHOLD
		// rows of the end, or paging past the last row, starts the next page.
		// A typed query with no match keeps paging older sessions instead.
		return m.sessionPickerPageCmd(m.modal.id, picker)
	}
	return nil
}

func sessionPickerPageStep(m *Model) int {
	if m == nil || m.height <= 0 {
		return 10
	}
	step := sessionPickerListHeight(m.height)
	if step < 1 {
		return 1
	}
	return step
}

func (m *Model) syncSessionPickerModalSelection() {
	if m == nil || m.modal == nil || m.modal.sessionPicker == nil {
		return
	}
	m.modal.sessionPicker.Select(m.modal.sessionPicker.Selected)
	m.modal.selected = m.modal.sessionPicker.Selected
}

func (m *Model) requestUserInputShortcutMatches(key string) bool {
	if m == nil || m.modal == nil || strings.TrimSpace(key) == "" {
		return false
	}
	for i, option := range m.modal.options {
		if option.Disabled {
			continue
		}
		if option.Shortcut == key || fmt.Sprintf("%d", i+1) == key {
			return true
		}
	}
	return false
}

func (m *Model) moveModalSelection(delta int) {
	if m == nil || m.modal == nil || len(m.modal.options) == 0 {
		return
	}
	next := m.modal.selected
	for range m.modal.options {
		next = (next + delta) % len(m.modal.options)
		if next < 0 {
			next += len(m.modal.options)
		}
		if !m.modal.options[next].Disabled {
			m.modal.selected = next
			break
		}
	}
	m.syncModalSelectionTargets()
}

// moveModalSelectionPage moves by enabled options without wrapping, so a page
// key never jumps from the end of a long picker back to its start.
func (m *Model) moveModalSelectionPage(delta int) {
	if m == nil || m.modal == nil || len(m.modal.options) == 0 || delta == 0 {
		return
	}
	sign := 1
	if delta < 0 {
		sign = -1
		delta = -delta
	}
	next := m.modal.selected
	for moved := 0; moved < delta; {
		candidate := next + sign
		if candidate < 0 || candidate >= len(m.modal.options) {
			break
		}
		next = candidate
		if !m.modal.options[next].Disabled {
			moved++
		}
	}
	if next == m.modal.selected || m.modal.options[next].Disabled {
		return
	}
	m.modal.selected = next
	m.syncModalSelectionTargets()
}

// selectModalEdge selects the first or last enabled option.
func (m *Model) selectModalEdge(fromEnd bool) {
	if m == nil || m.modal == nil || len(m.modal.options) == 0 {
		return
	}
	start, end, step := 0, len(m.modal.options), 1
	if fromEnd {
		start, end, step = len(m.modal.options)-1, -1, -1
	}
	for index := start; index != end; index += step {
		if !m.modal.options[index].Disabled {
			m.modal.selected = index
			m.syncModalSelectionTargets()
			return
		}
	}
}

func (m *Model) syncModalSelectionTargets() {
	if m == nil || m.modal == nil {
		return
	}
	if m.modal.modelPicker != nil {
		m.modal.modelPicker.Select(m.modal.selected)
	}
	if m.modal.modelReasoning != nil {
		m.modal.modelReasoning.Select(m.modal.selected)
	}
	if m.modal.planReasoningScope != nil {
		m.modal.planReasoningScope.Select(m.modal.selected)
	}
	if m.modal.sessionPicker != nil {
		m.modal.sessionPicker.Select(m.modal.selected)
	}
}

func (m *Model) respondModal(cancelled bool) bubbletea.Cmd {
	if m == nil || m.modal == nil {
		return nil
	}
	defer func() {
		m.syncStatusTimerPause(m.currentTime())
	}()
	modal := m.modal
	if modal.appLink != nil {
		return m.respondAppLinkModal(modal, cancelled)
	}
	if cancelled && modal.kind == ModalKindWindowsSandbox && modal.reopenOnCancel {
		m.notice = ""
		return nil
	}
	response := ModalResponse{
		ID:                 modal.id,
		Kind:               modal.kind,
		Cancelled:          cancelled,
		CommandCallID:      modal.commandCallID,
		HasCommandRow:      modal.hasCommandRow,
		SandboxDenialRetry: modal.sandboxDenialRetry,
	}
	if !cancelled && modal.sessionPicker != nil {
		if item, ok := modal.sessionPicker.SelectedItem(); ok {
			response.OptionID = firstNonEmpty(item.ThreadID, item.Path)
			response.OptionLabel = item.DisplayTitle()
		}
	} else if !cancelled && len(modal.options) > 0 {
		if modal.options[modal.selected].Disabled {
			return nil
		}
		response.OptionID = modal.options[modal.selected].ID
		response.OptionLabel = modal.options[modal.selected].Label
	} else if cancelled {
		m.notice = "Cancelled"
	}
	if modal.kind == ModalKindGeneric && modal.id == sideTabCloseModalID {
		m.modal = nil
		return m.respondSideTabCloseModal(response.OptionID, cancelled)
	}
	if modal.kind == ModalKindGeneric && modal.id == resumeCWDPromptID {
		return m.finishResumeCWDPrompt(response)
	}
	if modal.kind == ModalKindElicitation {
		decision, ok := m.resolveElicitationModal(modal, response.OptionID, cancelled)
		if !ok {
			return nil
		}
		response.Elicitation = decision
	}
	// A fork chosen in the session picker runs off the update loop like every
	// other fork (Rust spawns the fork and repaints): close the picker, paint
	// the progress notice, and let forkCurrentSessionMsg finish the switch.
	if !cancelled && modal.kind == ModalKindPicker && modal.sessionPicker != nil {
		if selection, ok := modal.sessionPicker.Selection(); ok &&
			selection.Kind == codextui.SessionSelectionFork && !m.forkInProgress {
			m.modal = nil
			m.forkInProgress = true
			m.notice = forkInProgressNotice
			m.refreshTranscript()
			return m.closeSessionPickerTerminalMode(m.beginForkCommand(forkCurrentSessionMsg{
				selection:        selection,
				sourceThreadID:   strings.TrimSpace(selection.Target.ThreadID),
				origin:           forkOriginPicker,
				responseID:       modal.id,
				responseOptionID: response.OptionID,
			}))
		}
	}
	notice := ""
	// Rust #61619: archiving the displayed task returns to the command center
	// immediately and lets the server finish in the background. The task stays
	// hidden, its draft and approvals are retained, and a failure makes it
	// visible again instead of exiting or dropping the conversation.
	if !cancelled && modal.exitAfterSessionAction && modal.sessionAction != nil &&
		modal.sessionAction.Kind == codextui.SessionSelectionArchive &&
		m.commandCenterAvailable() &&
		strings.TrimSpace(modal.sessionAction.Target.ThreadID) == m.currentThreadID() {
		selection := *modal.sessionAction
		m.modal = nil
		response.Picker = &PickerDecision{Kind: string(selection.Kind), Value: strings.TrimSpace(selection.Target.ThreadID)}
		var callback bubbletea.Cmd
		if m.onModalResponse != nil {
			callback = m.onModalResponse(response)
		}
		archive := m.beginCurrentThreadArchive(selection)
		switch {
		case archive == nil:
			return callback
		case callback == nil:
			return archive
		default:
			return bubbletea.Batch(archive, callback)
		}
	}
	if modal.kind == ModalKindPicker && (modal.modelPicker != nil || modal.modelReasoning != nil || modal.planReasoningScope != nil || modal.sessionPicker != nil || modal.sessionAction != nil) {
		decision, pickerNotice, complete := m.resolveModelPickerModal(modal, response.OptionID, cancelled)
		if !complete {
			// Archive/delete selections replace the full-screen picker with a
			// normal confirmation modal. Restore the inline terminal first.
			if modal.sessionPicker != nil && m.modal != modal {
				return m.closeSessionPickerTerminalMode(nil)
			}
			return nil
		}
		if modal.sessionActionCommand == codextui.CommandLogout {
			m.modal = nil
			if cancelled || response.OptionID != "confirm" {
				m.notice = "Cancelled"
				return nil
			}
			return m.applyLogoutCommand()
		}
		response.Picker = decision
		notice = pickerNotice
	}
	if modal.kind == ModalKindPicker && modal.sessionCheckout != nil {
		checkout := modal.sessionCheckout
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		switch response.OptionID {
		case sessionCheckoutCreateChoice:
			return m.startManagedWorktree(checkout.Mode, checkout.Name)
		case sessionCheckoutCurrentChoice:
			return m.startSessionCheckout(checkout.Mode, checkout.Name)
		default:
			return nil
		}
	}
	if modal.kind == ModalKindUserInput && modal.userInput != nil {
		decision, complete, ok := m.resolveRequestUserInputModal(modal, response.OptionID, cancelled)
		if !ok {
			return nil
		}
		if !complete {
			return nil
		}
		response.UserInput = decision
	}
	if modal.kind == ModalKindUsage {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyUsageModalOption(response.OptionID)
	}
	if modal.kind == ModalKindWindowsSandbox {
		m.modal = nil
		if cancelled {
			m.notice = ""
			return nil
		}
		return m.applyWindowsSandboxModalOption(response.OptionID)
	}
	if modal.kind == ModalKindPermissions {
		m.modal = nil
		m.permissionPopupPending = false
		if cancelled {
			m.notice = "Cancelled"
			return m.settlePermissionPopup()
		}
		return bubbletea.Batch(m.applyPermissionsModalOption(response.OptionID), m.settlePermissionPopup())
	}
	if modal.kind == ModalKindRateLimitSwitch {
		if m.rateLimitSwitchPrompt == chatwidget.RateLimitSwitchPromptRecovering {
			// Enter, Esc and the notice's single Dismiss row all close the
			// recovery notice; the prompt stays Shown so a recovered account is
			// not asked to switch models again (Rust #60435). Cancelling a picker
			// leaves no notice behind, so drop the placeholder respondModal set.
			m.closeRateLimitRecoveryNotice()
			m.notice = ""
			return nil
		}
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyRateLimitSwitchModalOption(response.OptionID)
	}
	if modal.kind == ModalKindReview {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyReviewModalOption(response.OptionID, response.OptionLabel)
	}
	if modal.kind == ModalKindSkills {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applySkillsModalOption(response.OptionID)
	}
	if modal.kind == ModalKindAgent {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyAgentModalOption(response.OptionID)
	}
	if modal.kind == ModalKindAgents {
		m.modal = nil
		if modal.id == agentsOverviewLifecycleModalID {
			if cancelled {
				m.notice = "Cancelled"
				return nil
			}
			return m.applyAgentsOverviewLifecycleOption(response.OptionID)
		}
		if cancelled {
			m.notice = ""
			return nil
		}
		// Rust #58239: the command center no longer offers a background-server
		// start action, so an agents-scoped modal outside the lifecycle flow just
		// closes.
		m.notice = ""
		return nil
	}
	if modal.kind == ModalKindTheme {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyThemeModalOption(response.OptionID)
	}
	if modal.kind == ModalKindPets {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyPetsModalOption(response.OptionID)
	}
	if modal.kind == ModalKindAutoReview {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyAutoReviewDenialSelection(response.OptionID)
	}
	if modal.kind == ModalKindRunningTaskExit {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyRunningTaskExit(response.OptionID)
	}
	if modal.kind == ModalKindGoal {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyGoalModalOption(response.OptionID, modal.goalObjective)
	}
	if modal.kind == ModalKindPresets {
		m.modal = nil
		if cancelled {
			m.quickDialPending = nil
			m.quickDialPrefills = nil
			m.notice = "Cancelled"
			return nil
		}
		return m.applyQuickDialModalOption(modal.id, response.OptionID)
	}
	if modal.kind == ModalKindMisalignment {
		m.modal = nil
		if cancelled {
			return m.showMisalignmentPrecaution()
		}
		return m.applyMisalignmentModalOption(modal.id, response.OptionID)
	}
	if modal.kind == ModalKindStatusLine && modal.statusLineSetup != nil {
		if !cancelled && modal.selected >= 0 && modal.selected < len(modal.options) &&
			modal.options[modal.selected].ID == statuslineProviderPickerActionID {
			// Rust #61988 keeps the item editor open underneath the picker.
			return m.openStatuslineProviderPicker()
		}
		if !cancelled && modal.selected >= 0 && modal.selected < len(modal.options) &&
			modal.options[modal.selected].ID == statuslineCreateCustomActionID {
			// Rust #62037: the authoring row opens a fresh conversation instead of
			// committing the item selection.
			return m.startStatuslineAuthoring()
		}
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.commitStatusLineSetup(modal.statusLineSetup)
	}
	if modal.kind == ModalKindStatuslineProvider {
		m.modal = nil
		if cancelled {
			m.cancelStatuslineProviderPicker()
			return nil
		}
		return m.applyStatuslineProviderPickerOption(response.OptionID)
	}
	if modal.kind == ModalKindTitle && modal.terminalTitleSetup != nil {
		m.modal = nil
		if cancelled {
			return m.cancelTerminalTitleSetup()
		}
		return m.commitTerminalTitleSetup(modal.terminalTitleSetup)
	}
	if modal.kind == ModalKindGeneric && isKeymapModalID(modal.id) {
		m.modal = nil
		if cancelled {
			return m.cancelKeymapModal(modal.id)
		}
		return m.applyKeymapModalOption(modal.id, response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.TUIModePickerViewID {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyTUIModeModalOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.CopyTargetPickerViewID {
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyCopyTargetModalOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.TranscriptExportPickerViewID {
		loadedOnly := modal.transcriptExportLoadedOnly
		m.modal = nil
		if cancelled {
			m.notice = "Cancelled"
			return nil
		}
		return m.applyTranscriptExportModalOptionWithLoadedOnly(response.OptionID, loadedOnly)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.PlanImplementationViewID {
		m.modal = nil
		if cancelled {
			m.notice = ""
			return nil
		}
		return m.applyPlanImplementationModalOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.VoicePickerViewID {
		m.modal = nil
		if cancelled {
			// Rust #49437: the voice catalog is a submenu of "Voice settings",
			// so esc returns to its parent instead of closing the hierarchy.
			m.notice = ""
			m.openVoiceSettingsView()
			return nil
		}
		return m.applyVoicePickerOption(response.OptionID)
	}
	// Rust #49437/#49836: the voice settings hierarchy navigates between its
	// own views, so cancel returns to the parent menu instead of closing.
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.VoiceSettingsViewID {
		m.modal = nil
		if cancelled {
			return nil
		}
		m.notice = ""
		return m.applyVoiceSettingsOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.VoiceSoundDevicesViewID {
		m.modal = nil
		if cancelled {
			m.notice = ""
			m.openVoiceSettingsView()
			return nil
		}
		return m.applyVoiceSoundDevicesOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.VoiceDevicePickerViewID {
		m.modal = nil
		if cancelled {
			m.notice = ""
			m.openVoiceSoundDevicesView()
			return nil
		}
		return m.applyVoiceDevicePickerOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.SafetyBufferingPromptViewID {
		m.modal = nil
		if cancelled {
			return nil
		}
		return m.applySafetyBufferingModalOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.RemoteControlMenuViewID {
		m.modal = nil
		if cancelled {
			return nil
		}
		return m.applyRemoteControlMenuOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.RemoteControlPairingViewID {
		// The pairing view only acknowledges the code; there is nothing to run.
		m.modal = nil
		return nil
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.DaemonMenuViewID {
		m.modal = nil
		if cancelled {
			return nil
		}
		if response.OptionID == chatwidget.DaemonMenuItemRestart {
			return m.confirmDaemonRestart()
		}
		return m.confirmDaemonUpdate(codextui.DaemonUpdateSource(response.OptionID))
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.DaybreakPromptViewID {
		m.modal = nil
		if cancelled || response.OptionID != chatwidget.DaybreakEnableItem {
			return nil
		}
		return m.setDaybreakPreference(true)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.SafetyRecourseViewID {
		m.modal = nil
		if cancelled {
			return nil
		}
		return m.applySafetyRecourseModalOption(response.OptionID)
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.DaemonRestartConfirmViewID {
		m.modal = nil
		if cancelled || response.OptionID != chatwidget.DaemonMenuItemRestartAndReconnect {
			return nil
		}
		return m.runDaemonRestart()
	}
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.DaemonConfirmViewID {
		m.modal = nil
		if cancelled || response.OptionID != chatwidget.DaemonMenuItemUpdateAndExit {
			return nil
		}
		return m.runDaemonUpdate(m.daemonConfirmSource)
	}
	// Rust #43074: the apps failure popup's Retry action re-runs the directory
	// request; catalog rows keep their existing modal-response handling.
	if modal.kind == ModalKindGeneric && modal.id == chatwidget.AppsSelectionViewID &&
		!cancelled && response.OptionID == string(chatwidget.AppsActionRetry) {
		m.modal = nil
		m.notice = ""
		return m.applyAppsCommand()
	}
	m.modal = nil
	if !cancelled && len(modal.options) > 0 {
		if notice != "" {
			m.notice = notice
		} else {
			m.notice = modal.options[modal.selected].Label
		}
	}
	var callback bubbletea.Cmd
	if m.onModalResponse != nil {
		callback = m.onModalResponse(response)
	}
	// Rust #65816 refreshes the status surfaces as soon as a Cloud model
	// selection is staged, so the terminal title follows the status line.
	if m.stagesCloudModelSelections() && pickerDecisionChangesModel(response.Picker) {
		callback = bubbletea.Batch(callback, m.refreshStatusControlsCmd())
	}
	var nextApprovalCmd bubbletea.Cmd
	if modal.kind == ModalKindApproval {
		// The answered thread may no longer be waiting; refresh the picker and
		// notice before the next request surfaces (Rust #58720).
		m.refreshThreadApprovalViews()
		nextApprovalCmd = m.openNextThreadApproval()
	}
	if modal.exitAfterSessionAction && !cancelled && response.Picker != nil {
		if modal.sessionAction != nil &&
			modal.sessionAction.Kind == codextui.SessionSelectionDelete &&
			m.sharedServerCommandCenterAvailable() {
			return m.closeSessionPickerTerminalMode(bubbletea.Sequence(callback, m.applyAgentsCommand()))
		}
		return m.closeSessionPickerTerminalMode(bubbletea.Sequence(callback, bubbletea.Quit))
	}
	if modal.sessionPicker != nil {
		return m.closeSessionPickerTerminalMode(callback)
	}
	if nextApprovalCmd != nil {
		if callback == nil {
			return nextApprovalCmd
		}
		return bubbletea.Batch(callback, nextApprovalCmd)
	}
	return callback
}

func pickerDecisionChangesModel(decision *PickerDecision) bool {
	if decision == nil {
		return false
	}
	switch decision.Kind {
	case "model", "model_reasoning", "plan_reasoning_scope", "session_model":
		return true
	default:
		return false
	}
}

// respondAppLinkModal drives the validated tool-suggestion popup: the selected
// option activates the app-link view's action, the resulting host-side effects
// reach the host, and the popup closes (resolving the elicitation) once the view
// completes. Mirrors Rust's bottom-pane app link view over AppEventSender
// (#48015).
func (m *Model) respondAppLinkModal(modal *modalState, cancelled bool) bubbletea.Cmd {
	view := modal.appLink
	if view == nil {
		m.modal = nil
		return nil
	}
	if cancelled {
		view.Cancel()
	} else {
		labels := view.ActionLabels()
		if modal.selected < 0 || modal.selected >= len(labels) {
			return nil
		}
		view.SelectedAction = modal.selected
		view.ActivateSelectedAction()
	}
	actions := m.deliverAppLinkActions(modal, view)
	if view.IsComplete() {
		m.modal = nil
		response := ModalResponse{ID: modal.id, Kind: modal.kind}
		if decision := appLinkElicitationDecision(view); decision != nil {
			response.Elicitation = decision
		}
		callback := m.runAppLinkActions(actions)
		if m.onModalResponse == nil {
			return callback
		}
		return bubbletea.Sequence(callback, m.onModalResponse(response))
	}
	// The flow moved to its confirmation screen; refresh the popup in place.
	modal.body = strings.Join(view.Rows(firstPositive(m.width-4, 76)), "\n")
	modal.options = appLinkModalOptions(view)
	modal.selected = 0
	return m.runAppLinkActions(actions)
}

// runAppLinkActions hands the popup's host-side effects to the host.
func (m *Model) runAppLinkActions(actions []AppLinkAction) bubbletea.Cmd {
	if m == nil || m.onAppLinkAction == nil || len(actions) == 0 {
		return nil
	}
	commands := make([]bubbletea.Cmd, 0, len(actions))
	for _, action := range actions {
		if command := m.onAppLinkAction(action); command != nil {
			commands = append(commands, command)
		}
	}
	if len(commands) == 0 {
		return nil
	}
	return bubbletea.Sequence(commands...)
}

// deliverAppLinkActions returns the view events not yet handed to the host.
func (m *Model) deliverAppLinkActions(modal *modalState, view *bottompane.AppLinkView) []AppLinkAction {
	events := view.Events()
	if modal.appLinkActionsDelivered >= len(events) {
		return nil
	}
	pending := events[modal.appLinkActionsDelivered:]
	modal.appLinkActionsDelivered = len(events)
	actions := make([]AppLinkAction, 0, len(pending))
	for _, event := range pending {
		actions = append(actions, AppLinkAction{
			Kind:    event.Kind,
			URL:     event.URL,
			AppID:   event.AppID,
			Enabled: event.Enabled,
		})
	}
	return actions
}

// appLinkElicitationDecision maps a completed app-link view onto the
// elicitation decision the host resolves with.
func appLinkElicitationDecision(view *bottompane.AppLinkView) *ElicitationDecision {
	if view == nil {
		return nil
	}
	for _, event := range view.Events() {
		if event.Kind != bottompane.AppLinkEventResolveElicitation {
			continue
		}
		return &ElicitationDecision{Action: string(event.Decision)}
	}
	return nil
}

// appLinkModalOptions renders the app-link view's actions as modal options.
func appLinkModalOptions(view *bottompane.AppLinkView) []ModalOption {
	labels := view.ActionLabels()
	options := make([]ModalOption, 0, len(labels))
	for i, label := range labels {
		options = append(options, ModalOption{ID: fmt.Sprintf("app_link_%d", i), Label: label})
	}
	return options
}

func (m *Model) closeSessionPickerTerminalMode(next bubbletea.Cmd) bubbletea.Cmd {
	if m == nil || !m.sessionPickerAltScreen {
		return next
	}
	m.sessionPickerAltScreen = false
	return next
}

func (m *Model) resolveRequestUserInputModal(modal *modalState, optionID string, cancelled bool) (*UserInputDecision, bool, bool) {
	if modal == nil || modal.userInput == nil {
		return &UserInputDecision{Answers: map[string]string{}, AnswerLists: map[string][]string{}}, true, true
	}
	if modal.userInput.ConfirmUnanswered {
		if cancelled || optionID == "go_back" {
			modal.userInput.CloseUnansweredConfirmation()
			modal.userInput.JumpToFirstUnanswered()
			m.notice = ""
			m.refreshRequestUserInputModal()
			return nil, false, false
		}
		if optionID == "proceed" {
			return &UserInputDecision{
				Answers:     modal.userInput.ResponseAnswers(),
				AnswerLists: modal.userInput.ResponseAnswerLists(),
			}, true, true
		}
	}
	if cancelled {
		return &UserInputDecision{Answers: map[string]string{}, AnswerLists: map[string][]string{}}, true, true
	}
	question, ok := modal.userInput.CurrentQuestion()
	if !ok {
		return &UserInputDecision{Answers: modal.userInput.ResponseAnswers(), AnswerLists: modal.userInput.ResponseAnswerLists()}, true, true
	}
	var complete bool
	if len(question.Options) > 0 {
		index := modal.selected
		if strings.HasPrefix(optionID, "option_") {
			if _, err := fmt.Sscanf(optionID, "option_%d", &index); err != nil {
				index = modal.selected
			}
		}
		maxOptions := len(question.Options)
		otherSelected := question.IsOther && index == maxOptions
		if index < 0 || index >= maxOptions && !otherSelected {
			m.notice = "Select an answer."
			return nil, false, false
		}
		label := codextui.RequestUserInputOtherOptionLabel
		if !otherSelected {
			label = question.Options[index].Label
		}
		if otherSelected && !modal.userInput.NotesVisible {
			// Rust #38624: accepting the generated "Other" option opens the
			// notes editor instead of submitting the response; the answer is
			// committed only when notes are submitted afterward.
			modal.userInput.BeginNotes()
			modal.userInput.Draft = ""
			m.refreshRequestUserInputModal()
			return nil, false, false
		}
		complete = modal.userInput.CommitOptionAnswer(label, modal.userInput.Draft)
	} else {
		complete = modal.userInput.CommitFreeformAnswer(modal.userInput.Draft)
	}
	if complete && modal.userInput.UnansweredCount() > 0 {
		modal.userInput.OpenUnansweredConfirmation()
		m.refreshRequestUserInputModal()
		return nil, false, false
	}
	if !complete {
		m.refreshRequestUserInputModal()
		return nil, false, false
	}
	return &UserInputDecision{
		Answers:     modal.userInput.ResponseAnswers(),
		AnswerLists: modal.userInput.ResponseAnswerLists(),
	}, true, true
}

func (m *Model) resolveModelPickerModal(modal *modalState, optionID string, cancelled bool) (*PickerDecision, string, bool) {
	if cancelled || modal == nil {
		return nil, "", true
	}
	if modal.sessionOnlyRequested {
		switch {
		case modal.modelReasoning != nil:
			effort, ok := modal.modelReasoning.EffortByID(optionID)
			if !ok {
				return nil, "", true
			}
			return m.resolveSessionModelPickerSelection(modal.modelReasoning.Model.ID, effort.Effort)
		case modal.modelPicker != nil:
			option, ok := modal.modelPicker.OptionByID(optionID)
			if !ok {
				return nil, "", true
			}
			return m.resolveSessionModelPickerSelection(option.ID, option.DefaultReasoning())
		default:
			return nil, "", true
		}
	}
	if modal.sessionAction != nil {
		selection := *modal.sessionAction
		if optionID != "confirm" {
			return nil, "Cancelled", true
		}
		// Logout has no session selection; the confirmation flag stops the
		// follow-up logout from being treated as a session handoff.
		if modal.sessionActionCommand == codextui.CommandLogout {
			return &PickerDecision{Kind: string(codextui.CommandLogout), Value: string(codextui.CommandLogout)}, "", true
		}
		decision, notice, ok := m.applySessionSelection(selection)
		return decision, notice, ok
	}
	if modal.sessionPicker != nil {
		selection, ok := modal.sessionPicker.Selection()
		if !ok {
			return nil, "", true
		}
		switch selection.Kind {
		case codextui.SessionSelectionArchive, codextui.SessionSelectionDelete:
			m.openSessionActionConfirmation(selection)
			return nil, "", false
		default:
			if selection.Kind == codextui.SessionSelectionResume {
				return m.applyResumePickerSelection(selection)
			}
			decision, notice, complete := m.applySessionSelection(selection)
			return decision, notice, complete
		}
	}
	if modal.planReasoningScope != nil {
		scopeOption, ok := modal.planReasoningScope.OptionByID(optionID)
		if !ok {
			return nil, "", true
		}
		modelID := modal.planReasoningScope.Model.ID
		effort := modal.planReasoningScope.Effort
		if m.stageCloudModelSelection(modelID, effort) {
			notice := strings.TrimSpace(m.State.RenderSetting("Model", m.modelDisplayName(modelID)))
			notice += "\n" + strings.TrimSpace(m.State.RenderSetting("Plan Reasoning", effort))
			return &PickerDecision{
				Kind:            "plan_reasoning_scope",
				Value:           modelID,
				ReasoningEffort: effort,
				Scope:           string(scopeOption.Scope),
				SessionOnly:     m.modelSelectionIsSessionOnly(),
				CloudStaged:     true,
			}, notice, true
		}
		m.State.Model = modelID
		m.refreshServiceTierCommands()
		notice := strings.TrimSpace(m.State.RenderSetting("Model", m.State.Model))
		switch scopeOption.Scope {
		case codextui.PlanReasoningScopeAllModes:
			m.State.ReasoningEffort = effort
			m.State.PlanModeReasoningEffort = effort
			notice += "\n" + strings.TrimSpace(m.State.RenderSetting("Reasoning", m.State.ReasoningEffort))
			notice += "\n" + strings.TrimSpace(m.State.RenderSetting("Plan Reasoning", m.State.PlanModeReasoningEffort))
		default:
			m.State.PlanModeReasoningEffort = effort
			notice += "\n" + strings.TrimSpace(m.State.RenderSetting("Plan Reasoning", m.State.PlanModeReasoningEffort))
		}
		return &PickerDecision{
			Kind:            "plan_reasoning_scope",
			Value:           modelID,
			ReasoningEffort: effort,
			Scope:           string(scopeOption.Scope),
			SessionOnly:     m.modelSelectionIsSessionOnly(),
		}, notice, true
	}
	if modal.modelReasoning != nil {
		effort, ok := modal.modelReasoning.EffortByID(optionID)
		if !ok {
			return nil, "", true
		}
		if m.State.ShouldPromptPlanReasoningScope(modal.modelReasoning.Model.ID, effort.Effort) {
			m.openPlanReasoningScopePicker(modal.modelReasoning.Model, effort.Effort)
			return nil, "", false
		}
		if m.stageCloudModelSelection(modal.modelReasoning.Model.ID, effort.Effort) {
			notice := strings.TrimSpace(m.State.RenderSetting("Model", m.modelDisplayName(modal.modelReasoning.Model.ID))) + "\n" +
				strings.TrimSpace(m.State.RenderSetting("Reasoning", effort.Effort))
			return &PickerDecision{
				Kind:            "model_reasoning",
				Value:           modal.modelReasoning.Model.ID,
				ReasoningEffort: effort.Effort,
				SessionOnly:     m.modelSelectionIsSessionOnly(),
				CloudStaged:     true,
			}, notice, true
		}
		m.State.Model = modal.modelReasoning.Model.ID
		m.State.ReasoningEffort = effort.Effort
		m.refreshServiceTierCommands()
		notice := strings.TrimSpace(m.State.RenderSetting("Model", m.State.Model)) + "\n" +
			strings.TrimSpace(m.State.RenderSetting("Reasoning", m.State.ReasoningEffort))
		return &PickerDecision{Kind: "model_reasoning", Value: m.State.Model, ReasoningEffort: m.State.ReasoningEffort, SessionOnly: m.modelSelectionIsSessionOnly()}, notice, true
	}
	if modal.modelPicker == nil {
		return nil, "", true
	}
	option, ok := modal.modelPicker.OptionByID(optionID)
	if !ok {
		return nil, "", true
	}
	if option.RequiresAdvancedReasoningPicker() {
		m.openAdvancedReasoningPicker(option)
		return nil, "", false
	}
	if option.NeedsReasoningPicker() {
		m.openModelReasoningPicker(option)
		return nil, "", false
	}
	reasoning := option.DefaultReasoning()
	if m.State.ShouldPromptPlanReasoningScope(option.ID, reasoning) {
		m.openPlanReasoningScopePicker(option, reasoning)
		return nil, "", false
	}
	if m.stageCloudModelSelection(option.ID, reasoning) {
		return &PickerDecision{
			Kind:            "model",
			Value:           option.ID,
			ReasoningEffort: reasoning,
			SessionOnly:     m.modelSelectionIsSessionOnly(),
			CloudStaged:     true,
		}, strings.TrimSpace(m.State.RenderSetting("Model", m.modelDisplayName(option.ID))), true
	}
	m.State.Model = option.ID
	if reasoning != "" {
		m.State.ReasoningEffort = reasoning
	}
	// A manual model change releases any Reserve-switch hold.
	m.clearRateLimitRecoveryHold()
	m.refreshServiceTierCommands()
	return &PickerDecision{Kind: "model", Value: option.ID, ReasoningEffort: m.State.ReasoningEffort, SessionOnly: m.modelSelectionIsSessionOnly()}, strings.TrimSpace(m.State.RenderSetting("Model", m.State.Model)), true
}

func (m *Model) resolveElicitationModal(modal *modalState, optionID string, cancelled bool) (*ElicitationDecision, bool) {
	if cancelled {
		return &ElicitationDecision{Action: string(bottompane.ElicitationCancel)}, true
	}
	if modal == nil || modal.elicitation == nil {
		switch optionID {
		case "accept":
			return &ElicitationDecision{Action: string(bottompane.ElicitationAccept)}, true
		case "decline":
			return &ElicitationDecision{Action: string(bottompane.ElicitationDecline)}, true
		default:
			return &ElicitationDecision{Action: string(bottompane.ElicitationCancel)}, true
		}
	}
	request := modal.elicitation
	if request.ResponseMode == bottompane.ElicitationApprovalAction {
		if len(request.Fields) > 0 {
			request.SetValue(request.Fields[0].Name, optionID)
		}
		decision, err := request.Submit()
		if err != nil {
			modal.notice = err.Error()
			return nil, false
		}
		return elicitationDecisionFromBottomPane(decision), true
	}
	switch optionID {
	case "accept":
		decision, err := request.Submit()
		if err != nil {
			modal.notice = err.Error()
			return nil, false
		}
		return elicitationDecisionFromBottomPane(decision), true
	case "decline":
		return &ElicitationDecision{Action: string(bottompane.ElicitationDecline)}, true
	default:
		return &ElicitationDecision{Action: string(bottompane.ElicitationCancel)}, true
	}
}

func elicitationDecisionFromBottomPane(decision bottompane.ElicitationDecision) *ElicitationDecision {
	return &ElicitationDecision{
		Action:  string(decision.Action),
		Content: cloneAnyMap(decision.Content),
		Persist: decision.Persist,
	}
}

func cloneAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func (m *Model) updateThemePickerModal(message keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil || m.modal.themePicker == nil {
		return nil
	}
	modal := m.modal
	picker := modal.themePicker
	switch message.Type {
	case keymsg.KeyEsc:
		picker.Cancel()
		m.modal = nil
		m.notice = "Cancelled"
		return nil
	case keymsg.KeyEnter:
		if !themePickerSelectionVisible(modal) {
			return nil
		}
		themeID := picker.Confirm()
		m.modal = nil
		if strings.TrimSpace(themeID) == "" {
			m.notice = "Unknown theme"
			m.refreshTranscript()
			return nil
		}
		return m.setTUITheme(themeID)
	case keymsg.KeyUp:
		picker.MoveFiltered(-1, modal.themeFilter)
		return nil
	case keymsg.KeyDown, keymsg.KeyTab:
		picker.MoveFiltered(1, modal.themeFilter)
		return nil
	case keymsg.KeyPgUp:
		m.moveThemePickerFilteredBy(-max(modal.themeVisibleRows, 1))
		return nil
	case keymsg.KeyPgDown:
		m.moveThemePickerFilteredBy(max(modal.themeVisibleRows, 1))
		return nil
	case keymsg.KeyHome, keymsg.KeyCtrlHome:
		picker.SelectFirstFiltered(modal.themeFilter)
		modal.themeScrollTop = 0
		return nil
	case keymsg.KeyEnd, keymsg.KeyCtrlEnd:
		indices := picker.FilteredIndices(modal.themeFilter)
		if len(indices) > 0 {
			picker.Select(indices[len(indices)-1])
			modal.themeScrollTop = max(len(indices)-max(modal.themeVisibleRows, 1), 0)
		}
		return nil
	case keymsg.KeyBackspace:
		if modal.themeFilter != "" {
			runes := []rune(modal.themeFilter)
			modal.themeFilter = string(runes[:len(runes)-1])
			ensureThemePickerSelection(modal)
		}
		return nil
	case keymsg.KeyRunes:
		text := string(message.Runes)
		if text == "" {
			return nil
		}
		modal.themeFilter += text
		ensureThemePickerSelection(modal)
		return nil
	}
	return nil
}

func ensureThemePickerSelection(modal *modalState) {
	if modal == nil || modal.themePicker == nil {
		return
	}
	indices := modal.themePicker.FilteredIndices(modal.themeFilter)
	if len(indices) == 0 {
		return
	}
	for _, index := range indices {
		if index == modal.themePicker.Selected {
			return
		}
	}
	modal.themePicker.Select(indices[0])
}

func (m *Model) moveThemePickerFilteredBy(delta int) {
	if m == nil || m.modal == nil || m.modal.themePicker == nil {
		return
	}
	picker := m.modal.themePicker
	indices := picker.FilteredIndices(m.modal.themeFilter)
	if len(indices) == 0 {
		return
	}
	position := 0
	for index, themeIndex := range indices {
		if themeIndex == picker.Selected {
			position = index
			break
		}
	}
	position = clampModalInt(position+delta, 0, len(indices)-1)
	picker.Select(indices[position])
}

func themePickerSelectionVisible(modal *modalState) bool {
	if modal == nil || modal.themePicker == nil {
		return false
	}
	indices := modal.themePicker.FilteredIndices(modal.themeFilter)
	for _, index := range indices {
		if index == modal.themePicker.Selected {
			return true
		}
	}
	return false
}

// modalLineCount counts rendered rows after dropping trailing newlines.
func modalLineCount(text string) int {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

func clampModalInt(value int, low int, high int) int {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

// modalOptionBudget returns the rows available to the picker's result
// viewport. The status and footer rows stay visible and the transcript keeps
// its minimum height. Rust caps every popup list at MAX_POPUP_ROWS (8) rows so
// pickers keep a uniform size regardless of terminal height
// (bottom_pane/popup_consts.rs).
func (m *Model) modalOptionBudget(prefixRows int, suffixRows int) int {
	available := max(m.height-6-prefixRows-suffixRows, 1)
	return min(available, modalMaxOptionRows)
}

// modalMaxOptionRows mirrors Rust's MAX_POPUP_ROWS.
const modalMaxOptionRows = 8

// modalOptionWindow keeps the selected option visible and reserves rows for
// the ↑/↓ overflow indicators when the result viewport is smaller than the
// option list.
func modalOptionWindow(total int, selected int, scrollTop int, budget int) (start int, rows int, above bool, below bool) {
	if total <= 0 {
		return 0, 0, false, false
	}
	if budget <= 0 {
		budget = 1
	}
	if total <= budget {
		return 0, total, false, false
	}
	rows = max(budget, 1)
	selected = clampModalInt(selected, 0, total-1)
	start = clampModalInt(scrollTop, 0, total-rows)
	if selected < start {
		start = selected
	}
	if selected >= start+rows {
		start = selected + 1 - rows
	}
	start = clampModalInt(start, 0, total-rows)
	return start, rows, start > 0, start+rows < total
}

func (m *Model) renderModal() string {
	if m == nil || m.modal == nil {
		return ""
	}
	if m.modal.configPanel != nil {
		return m.renderConfigPanel()
	}
	if m.modal.keymapPanel != nil {
		return m.renderKeymapPanel()
	}
	if m.modal.keymapInspector != nil {
		return m.renderKeymapInspector()
	}
	if m.modal.kind == ModalKindWindowsSandbox {
		return m.renderWindowsSandboxModal()
	}
	if m.modal.themePicker != nil {
		return m.renderThemePickerModal()
	}
	if m.modal.manageSkills != nil {
		return m.renderManageSkillsModal()
	}
	if m.modal.voiceChannels != nil {
		return m.renderVoiceChannelsModal()
	}
	if m.modal.externalAgentMigration != nil {
		return m.renderExternalAgentMigrationModal()
	}
	if m.modal.hooksBrowser != nil {
		return m.renderHooksBrowserModal()
	}
	if m.modal.pluginBrowser != nil {
		return m.renderPluginBrowserModal()
	}
	if m.modal.worktreeBrowser != nil {
		return m.renderWorktreeBrowserModal()
	}
	if m.modal.customPrompt != nil {
		return strings.Join(m.modal.customPrompt.Rows(), "\n")
	}
	if m.modal.feedback != nil && m.modal.feedback.stage == feedbackStageNote {
		return m.renderFeedbackNoteModal()
	}
	if m.modal.keymapCapture != nil {
		return m.renderKeymapCapture()
	}
	if m.modal.unarchivePrompt != nil {
		return m.modal.unarchivePrompt.render()
	}
	if m.modal.sessionPicker != nil {
		return m.renderSessionPickerModal()
	}
	var builder strings.Builder
	title := m.modal.title
	body := m.modal.body
	if m.modal.notice != "" {
		if strings.TrimSpace(body) != "" {
			body += "\n"
		}
		body += m.modal.notice
	}
	footerNote := m.modal.footerNote
	if m.modal.userVerification {
		// Rust #51458 renders the verification title and request details with
		// HyperlinkText, so URLs stay clickable and keep their complete target.
		title = annotationWrappedText(title, max(m.width-2, 8))
		body = annotationWrappedText(body, max(m.width-4, 8))
	}
	if m.modal.id == chatwidget.SafetyBufferingPromptViewID {
		title = strings.Join(codextui.WrapLines([]string{title}, codextui.WrapOptions{
			Width:      max(m.width-2, 8),
			BreakWords: true,
		}), "\n")
		body = strings.Join(codextui.WrapLines(strings.Split(body, "\n"), codextui.WrapOptions{
			Width:      max(m.width-4, 8),
			BreakWords: true,
		}), "\n")
		footerNote = strings.Join(codextui.WrapLines([]string{footerNote}, codextui.WrapOptions{
			Width:      max(m.width-4, 8),
			BreakWords: true,
		}), "\n")
	}
	if m.modal.confirmationView {
		// Rust renders the confirmation header paragraph inside the dialog rect
		// and wraps it there (Wrap { trim: false }).
		title = strings.Join(codextui.WrapLines([]string{title}, codextui.WrapOptions{
			Width:      max(m.width-2, 8),
			BreakWords: true,
		}), "\n")
		body = strings.Join(codextui.WrapLines(strings.Split(body, "\n"), codextui.WrapOptions{
			Width:      max(m.width-4, 8),
			BreakWords: true,
		}), "\n")
	}
	// listLayout covers every view Rust builds through ListSelectionView: inline
	// pickers, centered confirmations, and pickers whose kind usually floats.
	listLayout := m.modal.selectionView || m.modal.confirmationView || m.modal.inlinePicker
	if m.modal.kind == ModalKindPicker && !m.ownedScreen {
		// SelectionViewParams::picker uses PickerSurface::Panel, whose content
		// starts one row below the shaded panel edge. OwnedTranscript already
		// supplies that row as the bottom pane's shared top inset.
		builder.WriteString("\n")
	}
	builder.WriteString("  ")
	builder.WriteString(title)
	builder.WriteString("\n")
	if m.modal.kind == ModalKindMisalignment {
		body = m.renderMisalignmentBody()
	}
	if listLayout {
		// Rust builds the picker header as one paragraph (bold title over the
		// dim subtitle) and leaves the spacing below it to the list's header
		// gap and blank scroll-indicator rows.
		if body != "" {
			builder.WriteString(indentLines(body, "  "))
			builder.WriteString("\n")
		}
	} else {
		if body != "" || len(m.modal.options) > 0 {
			// Rust's pickers keep a one-row header gap between the title and the
			// result list (selection_picker_layout header_gap).
			builder.WriteString("\n")
		}
		if body != "" {
			builder.WriteString(indentLines(body, "  "))
			builder.WriteString("\n")
			if m.modalOptionIndent() != "" {
				builder.WriteString("\n")
			}
		}
	}
	footerDefault := "Esc cancel | Enter choose"
	if m.modal.kind == ModalKindPicker {
		footerDefault = "enter select \u00b7 esc back"
	}
	if m.modal.kind == ModalKindApproval {
		footerDefault = "Press enter to confirm or esc to cancel"
	}
	footer := firstNonEmpty(m.modal.footerHint, footerDefault)
	if m.modal.selected >= 0 && m.modal.selected < len(m.modal.options) {
		if hint := strings.TrimSpace(m.modal.options[m.modal.selected].SecondaryFooterHint); hint != "" {
			footer = hint
		}
	}
	if m.modal.statusLineSetup != nil || m.modal.terminalTitleSetup != nil {
		footer = firstNonEmpty(m.modal.footerHint, "space toggle \u00b7 enter save \u00b7 esc cancel")
	} else if m.modal.kind == ModalKindExperimental {
		parts := []string{"space toggle"}
		if accept := m.listPrimaryHint("accept"); accept != "" {
			parts = append(parts, accept+" save")
		}
		if cancel := m.listPrimaryHint("cancel"); cancel != "" {
			parts = append(parts, cancel+" cancel")
		}
		footer = firstNonEmpty(m.modal.footerHint, strings.Join(parts, " \u00b7 "))
	}
	if m.modal.userInput != nil {
		switch {
		case m.modal.userInput.ConfirmUnanswered:
			footer = "Press enter to confirm or esc to go back"
		case m.modal.userInput.NotesVisible:
			footer = "Tab or Esc clear notes | Enter submit answer"
		}
	}
	prefixRows := modalLineCount(builder.String())
	suffixRows := modalLineCount(footerNote) + modalLineCount(footer)
	optionBudget := m.modalOptionBudget(prefixRows, suffixRows)
	if listLayout && m.modal.descriptionLayout.Mode != bottompane.SelectionDescriptionHideWhenNarrow {
		// MAX_POPUP_ROWS limits selectable items, but wrapped rows consume more
		// terminal lines. Shrink the item window until its visual rows, including
		// both scroll indicators, fit beside the header and footer.
		visualBudget := max(m.height-prefixRows-suffixRows, 1)
		if m.ownedScreen && m.modal.kind == ModalKindPicker {
			// An owned-screen picker can reuse the transcript pane's boundary row;
			// Rust gives the result viewport that extra visual line.
			visualBudget++
		}
		optionBudget = m.fitModalListOptionBudget(optionBudget, visualBudget)
		if m.ownedScreen && m.modal.kind == ModalKindPicker && len(m.modal.options) > optionBudget {
			m.modal.optionScrollTop = max(m.modal.selected+1-optionBudget, 0)
		}
	}

	// A modal whose picker hides narrow descriptions renders through the
	// responsive option renderer (Rust #46691 replaced stacking with hiding).
	if m.modal.descriptionLayout.Mode == bottompane.SelectionDescriptionHideWhenNarrow {
		if listLayout {
			builder.WriteString("\n")
		}
		visualBudget := max(m.height-prefixRows-suffixRows-1, 1)
		if m.ownedScreen && m.modal.kind == ModalKindPicker {
			visualBudget++
		}
		builder.WriteString(m.renderResponsiveModalOptions(modalMaxOptionRows, visualBudget))
		builder.WriteString("\n")
		if footerNote != "" {
			builder.WriteString(footerNote)
			builder.WriteString("\n")
		}
		builder.WriteString("  " + footer)
		return strings.TrimRight(builder.String(), "\n")
	}
	start, visible, above, below := modalOptionWindow(
		len(m.modal.options),
		m.modal.selected,
		m.modal.optionScrollTop,
		optionBudget,
	)
	m.modal.optionScrollTop = start
	m.modal.optionVisibleRows = visible
	overflow := len(m.modal.options) > optionBudget
	if listLayout {
		// ListSelectionView always keeps the header gap before the result
		// viewport. Overflow adds its blank/painted upper indicator after that;
		// it does not replace the gap (selection_picker_layout).
		builder.WriteString("\n")
	}
	if overflow {
		// Rust reserves one indicator row above and below the result list
		// (selection_picker_layout) and paints the arrow when the window is
		// scrolled, leaving the row blank at the ends of the list.
		if above {
			builder.WriteString("\u2191\n")
		} else {
			builder.WriteString("\n")
		}
	} else if listLayout {
		// The list keeps a blank upper indicator even when every item fits.
		builder.WriteString("\n")
	}
	// Rust's list rows pair the numbered label with a description column
	// (selection_row_layout): the name column is padded, there is no dash, and
	// the selected row fills the pane width. Approval rows keep their key hint.
	enabledOrdinal := make([]int, len(m.modal.options))
	enabledTotal := 0
	for index, option := range m.modal.options {
		if option.Disabled {
			continue
		}
		enabledTotal++
		enabledOrdinal[index] = enabledTotal
	}
	numberWidth := len(strconv.Itoa(max(enabledTotal, 1)))
	selectionLabel := func(option ModalOption) string {
		if !listLayout {
			return m.modalOptionLabel(option)
		}
		// Rust's build_name_spans appends the dim disabled marker only when the
		// row carries a reason; a plain disabled row keeps its bare label.
		label := option.Label
		if strings.TrimSpace(option.DisabledReason) != "" {
			label += " (disabled)"
		}
		return label
	}
	nameWidth := 0
	for i := start; i < start+visible && i < len(m.modal.options); i++ {
		option := m.modal.options[i]
		label := selectionLabel(option)
		if width := codextui.DisplayWidth(label); width > nameWidth {
			nameWidth = width
		}
	}
	for i := start; i < start+visible && i < len(m.modal.options); i++ {
		option := m.modal.options[i]
		selected := i == m.modal.selected
		prefix := codextui.NumberedSelectionPrefix(i, selected)
		if listLayout {
			// Rust numbers only enabled rows and leaves the gutter blank for a
			// disabled one (selection_row_layout auto_number_shortcuts).
			if ordinal := enabledOrdinal[i]; ordinal > 0 {
				prefix = codextui.SelectionPrefix(selected) + strconv.Itoa(ordinal) + ". "
			} else {
				prefix = codextui.SelectionPrefix(selected) + strings.Repeat(" ", numberWidth+2)
			}
		}
		check := ""
		if m.modal.statusLineSetup != nil || m.modal.terminalTitleSetup != nil {
			check = "[ ] "
			if setupOptionSelected(m.modal, option.ID) {
				check = "[x] "
			}
		}
		label := selectionLabel(option)
		line := m.modalOptionIndent() + prefix + check + label
		description := option.Description
		if option.DisabledReason != "" {
			if listLayout {
				reason := strings.TrimSpace(option.DisabledReason)
				if description != "" {
					description += " (disabled: " + reason + ")"
				} else {
					description = "disabled: " + reason
				}
			} else {
				if description != "" {
					description += "\n"
				}
				description += option.DisabledReason
			}
		}
		if description != "" {
			pad := nameWidth - codextui.DisplayWidth(label)
			if pad < 0 {
				pad = 0
			}
			gap := strings.Repeat(" ", pad+2)
			if listLayout && !strings.Contains(description, "\n") {
				// Rust's list rows wrap the description column at the pane edge
				// and align the continuation lines under it.
				descStart := codextui.DisplayWidth(line + gap)
				wrapped := codextui.WrapLines([]string{description}, codextui.WrapOptions{
					Width:      max(m.width-descStart, 8),
					BreakWords: true,
				})
				for index, part := range wrapped {
					row := line + gap + part
					if index > 0 {
						row = strings.Repeat(" ", descStart) + part
					}
					if selected {
						row = codextui.RenderSelectedRowFilled(row, max(m.width, 1))
					}
					builder.WriteString(row)
					builder.WriteString("\n")
				}
				continue
			}
			line += gap + description
		}
		if selected {
			line = codextui.RenderSelectedRowFilled(line, max(m.width, 1))
		}
		builder.WriteString(line)
		builder.WriteString("\n")
	}
	if overflow && below {
		builder.WriteString("\u2193\n")
	} else if overflow {
		builder.WriteString("\n")
	} else if listLayout {
		// Rust keeps one blank "below" indicator row between the results and the
		// footer hint.
		builder.WriteString("\n")
	}
	if footerNote != "" {
		builder.WriteString("  " + footerNote)
		builder.WriteString("\n")
	}
	builder.WriteString("  " + footer)
	return strings.TrimRight(builder.String(), "\n")
}

// annotationWrappedText wraps each explicit line and annotates complete web
// URLs with OSC-8 targets while leaving other text unchanged.
func annotationWrappedText(text string, width int) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	lines := codextui.WrapLines(strings.Split(text, "\n"), codextui.WrapOptions{
		Width:      max(width, 1),
		BreakWords: true,
	})
	for i := range lines {
		lines[i] = codextui.AnnotateCompleteWebURLsInLine(lines[i])
	}
	return strings.Join(lines, "\n")
}

func (m *Model) renderResponsiveModalOptions(itemBudget int, visualBudget int) string {
	if m == nil || m.modal == nil {
		return ""
	}
	enabledNumber := 0
	enabledCount := 0
	for _, option := range m.modal.options {
		if !option.Disabled {
			enabledCount++
		}
	}
	// Rust auto_number_shortcuts numbers only the digit shortcuts 1-9; a larger
	// catalog must not widen the gutter for every visible single-digit row.
	numberWidth := len(fmt.Sprintf("%d", min(max(enabledCount, 1), 9)))
	rows := make([]bottompane.GenericDisplayRow, 0, len(m.modal.options))
	for index, option := range m.modal.options {
		prefix := ""
		if option.Disabled {
			markerWidth := codextui.DisplayWidth(option.DisabledGutterMarker)
			if option.DisabledGutterMarker != "" {
				prefix = codextui.SelectionPrefix(false) + strings.Repeat(" ", max(numberWidth-markerWidth, 0)) + option.DisabledGutterMarker + "  "
			} else {
				prefix = codextui.SelectionPrefix(false) + strings.Repeat(" ", numberWidth+2)
			}
		} else {
			enabledNumber++
			prefix = codextui.SelectionPrefix(index == m.modal.selected) + fmt.Sprintf("%*d. ", numberWidth, enabledNumber)
		}
		description := option.Description
		if index == m.modal.selected && option.SelectedDescription != "" {
			description = option.SelectedDescription
		}
		name := option.Label
		if hint := m.modalOptionShortcutHint(option); hint != "" {
			name += " (" + hint + ")"
		}
		rows = append(rows, bottompane.GenericDisplayRow{
			Name:           name,
			NamePrefix:     prefix,
			Description:    description,
			DisabledReason: option.DisabledReason,
			IsDisabled:     option.Disabled,
		})
	}
	width := m.width
	if width <= 0 {
		width = 1
	}
	// Wrapped descriptions can render more lines than options, so shrink the
	// option budget until the rendered rows plus their overflow indicators fit.
	budget := min(max(itemBudget, 1), len(rows))
	initialBudget := budget
	var (
		start   int
		visible int
		above   bool
		below   bool
		lines   []string
	)
	for {
		ownedPicker := m.ownedScreen && m.modal.kind == ModalKindPicker
		if budget < initialBudget && m.modal.selected+1 < len(rows) && !ownedPicker {
			m.modal.optionScrollTop = max(m.modal.selected+2-budget, 0)
		} else if budget < initialBudget && ownedPicker {
			m.modal.optionScrollTop = max(m.modal.selected+1-budget, 0)
		}
		start, visible, above, below = modalOptionWindow(
			len(rows),
			m.modal.selected,
			m.modal.optionScrollTop,
			budget,
		)
		state := bottompane.ScrollState{
			SelectedIdx:  m.modal.selected,
			ScrollTop:    start,
			HasSelection: true,
		}
		lines = bottompane.RenderGenericRowsWithDescriptionLayout(
			rows,
			state,
			visible,
			"",
			width,
			m.modal.columnWidth,
			m.modal.descriptionLayout,
		)
		if indent := m.modalOptionIndent(); indent != "" {
			for i := range lines {
				lines[i] = indent + lines[i]
			}
		}
		indicatorRows := 0
		if above {
			indicatorRows++
		}
		if below {
			indicatorRows++
		}
		if len(lines)+indicatorRows <= visualBudget || visible <= 1 {
			break
		}
		// A single item can occupy several wrapped rows, so subtracting the
		// visual overflow from an item count can skip the largest fitting window.
		budget--
	}
	m.modal.optionScrollTop = start
	m.modal.optionVisibleRows = visible
	// Rust reserves an indicator row above and below the result list whenever
	// the list overflows the popup (selection_picker_layout), painting the
	// arrow only while the window is scrolled off either end.
	overflow := len(rows) > visible
	if overflow {
		marker := " "
		if above {
			marker = "\u2191"
		}
		lines = append([]string{marker}, lines...)
	}
	if overflow {
		marker := " "
		if below {
			marker = "\u2193"
		}
		lines = append(lines, marker)
	} else {
		// ListSelectionView owns blank above/below indicator rows even when the
		// complete result set fits, keeping header/footer spacing stable.
		lines = append([]string{""}, lines...)
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// fitModalListOptionBudget converts the item-count cap into a window whose
// wrapped visual rows fit the terminal. Rust measures ListSelectionView rows
// before selection_picker_layout allocates its result area.
func (m *Model) fitModalListOptionBudget(itemBudget int, visualBudget int) int {
	if m == nil || m.modal == nil || len(m.modal.options) == 0 {
		return max(itemBudget, 1)
	}
	itemBudget = min(max(itemBudget, 1), len(m.modal.options))
	initialBudget := itemBudget
	ownedPicker := m.ownedScreen && m.modal.kind == ModalKindPicker
	if ownedPicker && len(m.modal.options) > itemBudget {
		// OwnedTranscript anchors the current item at the bottom of the result
		// window before measuring wrapped rows, leaving the extra row above it.
		m.modal.optionScrollTop = max(m.modal.selected+1-itemBudget, 0)
	}
	for itemBudget > 1 {
		if itemBudget < initialBudget && m.modal.selected+1 < len(m.modal.options) && !ownedPicker {
			// When wrapping, Rust's clipped result area keeps one row after the
			// selected item instead of pinning selection to the bottom edge in an
			// inline pane. An owned pane keeps the selected item at the bottom and
			// spends the extra visual row above it.
			m.modal.optionScrollTop = max(m.modal.selected+2-itemBudget, 0)
		} else if itemBudget < initialBudget && ownedPicker {
			m.modal.optionScrollTop = max(m.modal.selected+1-itemBudget, 0)
		}
		start, visible, _, _ := modalOptionWindow(
			len(m.modal.options),
			m.modal.selected,
			m.modal.optionScrollTop,
			itemBudget,
		)
		rows := m.measureModalListWindow(start, visible)
		if len(m.modal.options) > visible {
			rows += 2
		}
		if rows <= visualBudget {
			break
		}
		itemBudget--
	}
	return itemBudget
}

func (m *Model) measureModalListWindow(start int, visible int) int {
	if m == nil || m.modal == nil || visible <= 0 {
		return 0
	}
	enabledOrdinal := make([]int, len(m.modal.options))
	enabledTotal := 0
	for index, option := range m.modal.options {
		if option.Disabled {
			continue
		}
		enabledTotal++
		enabledOrdinal[index] = enabledTotal
	}
	numberWidth := len(strconv.Itoa(max(enabledTotal, 1)))
	selectionLabel := func(option ModalOption) string {
		label := option.Label
		if strings.TrimSpace(option.DisabledReason) != "" {
			label += " (disabled)"
		}
		return label
	}
	end := min(start+visible, len(m.modal.options))
	nameWidth := 0
	for index := start; index < end; index++ {
		nameWidth = max(nameWidth, codextui.DisplayWidth(selectionLabel(m.modal.options[index])))
	}
	rows := 0
	for index := start; index < end; index++ {
		option := m.modal.options[index]
		prefix := codextui.SelectionPrefix(index == m.modal.selected) + strings.Repeat(" ", numberWidth+2)
		if ordinal := enabledOrdinal[index]; ordinal > 0 {
			prefix = codextui.SelectionPrefix(index == m.modal.selected) + strconv.Itoa(ordinal) + ". "
		}
		check := ""
		if m.modal.statusLineSetup != nil || m.modal.terminalTitleSetup != nil {
			check = "[ ] "
			if setupOptionSelected(m.modal, option.ID) {
				check = "[x] "
			}
		}
		label := selectionLabel(option)
		line := m.modalOptionIndent() + prefix + check + label
		description := option.Description
		if option.DisabledReason != "" {
			reason := strings.TrimSpace(option.DisabledReason)
			if description != "" {
				description += " (disabled: " + reason + ")"
			} else {
				description = "disabled: " + reason
			}
		}
		if description == "" || strings.Contains(description, "\n") {
			rows += max(modalLineCount(description), 1)
			continue
		}
		gap := max(nameWidth-codextui.DisplayWidth(label), 0) + 2
		descStart := codextui.DisplayWidth(line) + gap
		rows += len(codextui.WrapLines([]string{description}, codextui.WrapOptions{
			Width:      max(m.width-descStart, 8),
			BreakWords: true,
		}))
	}
	return rows
}

func (m *Model) renderSessionPickerModal() string {
	if m == nil || m.modal == nil || m.modal.sessionPicker == nil {
		return ""
	}
	width := m.width
	if width <= 0 {
		width = 80
	}
	contentWidth := width
	if contentWidth > 2 {
		contentWidth -= 2
	}
	picker := m.modal.sessionPicker
	var builder strings.Builder
	builder.WriteString(m.modal.title)
	builder.WriteString("\n\n")
	builder.WriteString(picker.SearchLine(contentWidth))
	builder.WriteString("\n\n")
	if notice := strings.TrimSpace(m.modal.sessionPickerNotice); notice != "" {
		builder.WriteString(notice)
		builder.WriteString("\n\n")
	}
	maxRows := sessionPickerListHeight(m.height)
	rows := picker.RenderWindow(contentWidth, m.currentTime(), maxRows)
	for index := 0; index < maxRows; index++ {
		if index < len(rows) {
			builder.WriteString(rows[index])
		}
		builder.WriteString("\n")
	}
	for _, row := range picker.FooterLines(contentWidth+1, true) {
		builder.WriteString(row)
		builder.WriteString("\n")
	}
	return strings.TrimRight(builder.String(), "\n")
}

func sessionPickerListHeight(height int) int {
	if height <= 0 {
		return 10
	}
	// Rust reserves four rows above the list and four for the footer.
	value := height - 8
	if value < 3 {
		return 3
	}
	return value
}

func (m *Model) renderThemePickerModal() string {
	if m == nil || m.modal == nil || m.modal.themePicker == nil {
		return ""
	}
	width := m.width
	if width <= 0 {
		width = 80
	}
	contentWidth := width
	if contentWidth > 2 {
		contentWidth -= 2
	}
	layout := codextui.ComputeThemePreviewLayout(contentWidth)
	var builder strings.Builder
	// Rust's theme picker paints its header, search row, and footer with the
	// standard two-column popup inset; result rows keep the selection marker at
	// the left edge.
	const themePickerInset = "  "
	builder.WriteString(themePickerInset)
	builder.WriteString(m.modal.title)
	builder.WriteString("\n")
	subtitle := strings.TrimSpace(m.modal.themeSubtitle)
	if subtitle != "" {
		builder.WriteString(renderThemePickerDimLine(themePickerInset+subtitle, contentWidth))
		builder.WriteString("\n")
	}
	builder.WriteString("\n")

	listWidth := layout.ListWidth
	if listWidth <= 0 {
		listWidth = contentWidth
	}
	picker := m.modal.themePicker
	previewWidth := layout.SideWidth
	if previewWidth > 2 {
		previewWidth -= 2
	}
	var previewRows []string
	if layout.Wide {
		previewRows = renderThemePreviewRows(codextui.ThemePreviewRows(previewWidth), previewWidth, picker.PreviewThemeID())
	} else {
		previewRows = renderThemePreviewRows(codextui.NarrowThemePreviewRows(contentWidth), contentWidth, picker.PreviewThemeID())
	}
	maxRows := max(m.height-6, 8)
	subtitleRows := 0
	if subtitle != "" {
		subtitleRows = 1
	}
	// Controls and at least a few results take precedence over the preview.
	if !layout.Wide && previewRows != nil {
		required := 4 + subtitleRows + 1 + 3 + 1 + len(previewRows)
		if maxRows < required {
			previewRows = nil
		}
	}
	themeBudget := maxRows - 4 - subtitleRows - 1 // title/blank/blank/footer + prompt
	if !layout.Wide && previewRows != nil {
		themeBudget -= len(previewRows) + 1
	}
	themeBudget = max(themeBudget, 1)
	// Rust caps every popup at MAX_POPUP_ROWS (bottom_pane/popup_consts.rs).
	themeBudget = min(themeBudget, 8)

	indices := picker.FilteredIndices(m.modal.themeFilter)
	selectedPosition := 0
	for position, index := range indices {
		if index == picker.Selected {
			selectedPosition = position
			break
		}
	}
	start, visible, above, below := modalOptionWindow(
		len(indices),
		selectedPosition,
		m.modal.themeScrollTop,
		themeBudget,
	)
	m.modal.themeScrollTop = start
	m.modal.themeVisibleRows = visible
	prompt := themePickerInset + renderThemePickerSearchPrompt(m.modal.themeFilter, listWidth)
	listRows := []string{prompt}
	if above {
		listRows = append(listRows, "\u2191")
	}
	if len(indices) == 0 {
		listRows = append(listRows, renderThemePickerDimLine("  no matches", listWidth))
	} else {
		listRows = append(listRows, m.renderThemePickerRows(indices[start:start+visible], listWidth)...)
	}
	if below {
		listRows = append(listRows, "\u2193")
	}
	if layout.Wide {
		builder.WriteString(joinThemePickerColumns(listRows, previewRows, listWidth, previewWidth))
	} else {
		for _, row := range listRows {
			builder.WriteString(row)
			builder.WriteString("\n")
		}
		if previewRows != nil {
			builder.WriteString("\n")
			for _, row := range previewRows {
				builder.WriteString(row)
				builder.WriteString("\n")
			}
		}
	}
	builder.WriteString("\n")
	builder.WriteString(renderThemePickerDimLine(themePickerInset+firstNonEmpty(m.modal.footerHint, "enter select \u00b7 esc back"), contentWidth))
	return strings.TrimRight(builder.String(), "\n")
}

func (m *Model) renderThemePickerRows(indices []int, width int) []string {
	if m == nil || m.modal == nil || m.modal.themePicker == nil {
		return nil
	}
	picker := m.modal.themePicker
	rows := make([]string, 0, len(indices))
	for _, index := range indices {
		if index < 0 || index >= len(picker.Themes) {
			continue
		}
		theme := picker.Themes[index]
		selected := index == picker.Selected
		row := codextui.SelectionPrefix(selected) + codextui.ThemePickerDisplayName(theme)
		if theme.ID == picker.Current {
			row += " (current)"
		}
		if width > 0 {
			row = codextui.TruncateWithEllipsis(row, width)
		}
		if selected {
			row = codextui.RenderSelectedRow(row)
		}
		rows = append(rows, row)
	}
	return rows
}

func renderThemePickerSearchPrompt(filter string, width int) string {
	text := "Type to filter themes..."
	if strings.TrimSpace(filter) != "" {
		text = "Filter: " + filter
	}
	return renderThemePickerDimLine(codextui.TruncateWithEllipsis(text, width), width)
}

func renderThemePickerDimLine(text string, width int) string {
	if width > 0 {
		text = codextui.TruncateWithEllipsis(text, width)
	}
	return codextui.ForcedColorStyle().Foreground(lipgloss.Color("8")).Render(text)
}

func renderThemePreviewRows(rows []string, width int, themeID string) []string {
	out := make([]string, 0, len(rows))
	palette := codextui.ThemePreviewPaletteForID(themeID)
	contextStyle := codextui.ForcedColorStyle().Foreground(lipgloss.Color(palette.Foreground))
	addStyle := codextui.ForcedColorStyle().
		Foreground(lipgloss.Color(palette.InsertForeground)).
		Background(lipgloss.Color(palette.InsertBackground))
	removeStyle := codextui.ForcedColorStyle().
		Foreground(lipgloss.Color(palette.DeleteForeground)).
		Background(lipgloss.Color(palette.DeleteBackground))
	for _, row := range rows {
		if width > 0 {
			row = codextui.TruncateWithEllipsis(row, width)
		}
		switch {
		case strings.Contains(row, " + "):
			row = addStyle.Render(row)
		case strings.Contains(row, " - "):
			row = removeStyle.Render(row)
		default:
			row = contextStyle.Render(row)
		}
		out = append(out, row)
	}
	return out
}

func joinThemePickerColumns(left []string, right []string, listWidth int, sideWidth int) string {
	rows := len(left)
	if len(right) > rows {
		rows = len(right)
	}
	var builder strings.Builder
	for i := 0; i < rows; i++ {
		leftLine := ""
		if i < len(left) {
			leftLine = left[i]
		}
		rightLine := ""
		if i < len(right) {
			rightLine = right[i]
		}
		builder.WriteString(padRightDisplayStyled(leftLine, listWidth))
		if strings.TrimSpace(utils.StripANSI(rightLine)) != "" {
			builder.WriteString("  ")
			builder.WriteString(rightLine)
		}
		if i+1 < rows {
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func padRightDisplayStyled(value string, width int) string {
	if width <= 0 {
		return ""
	}
	padding := width - codextui.DisplayWidth(utils.StripANSI(value))
	if padding <= 0 {
		return value
	}
	return value + strings.Repeat(" ", padding)
}
