package tea

import (
	mousemsg "codex_go/tui/mousemsg"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textarea"
	bubbletea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/google/uuid"

	appsapi "codex_go/apps"
	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/config"
	"codex_go/eventmap"
	"codex_go/features"
	"codex_go/filesearch"
	"codex_go/plugin"
	"codex_go/protocol"
	"codex_go/review"
	"codex_go/sessionlock"
	"codex_go/shell"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	"codex_go/tui/analytics"
	"codex_go/tui/anim"
	tuiapp "codex_go/tui/app"
	bottompane "codex_go/tui/bottom_pane"
	composerhistory "codex_go/tui/bottom_pane/chat_composer"
	mentionsv2 "codex_go/tui/bottom_pane/mentions_v2"
	chatwidget "codex_go/tui/chatwidget"
	execcell "codex_go/tui/exec_cell"
	"codex_go/tui/footerhint"
	historycell "codex_go/tui/history_cell"
	idecontext "codex_go/tui/ide_context"
	"codex_go/tui/keymsg"
	"codex_go/tui/markdown"
	"codex_go/tui/overlay"
	pets "codex_go/tui/pets"
	"codex_go/tui/recap"
	streamingpkg "codex_go/tui/streaming"
	"codex_go/tui/styles"
	"codex_go/tui/transcript_image"
	tuiterm "codex_go/tui/tui"
	"codex_go/utils"
	"codex_go/voicehost"
	"codex_go/worktree"
)

const (
	defaultWidth          = 80
	defaultHeight         = 24
	defaultComposerHeight = 3
	minTranscriptHeight   = 3
	maxBottomLines        = 6
	regionChromeMinWidth  = 100
	footerHelpText        = "? for shortcuts"
	// imagePasteRepeatWindow mirrors Rust's IMAGE_PASTE_REPEAT_WINDOW (#51411):
	// the sliding window that suppresses auto-repeat image-paste presses.
	imagePasteRepeatWindow = 250 * time.Millisecond
)

// SubmitFunc lets the runtime layer attach prompt execution without coupling
// the terminal model to app or turn packages.
type SubmitFunc func(prompt string) bubbletea.Cmd

type SubmitRequest struct {
	Prompt string
	// ClientID identifies this TUI submission. Rust #42451 assigns one id per
	// submission and passes it through turn/start and turn/steer so a completion
	// receipt acknowledges the matching pending steer, even when two submissions
	// have identical text. It stays stable across retries and queueing.
	ClientID string
	// Model, when set, overrides the session model for this submission (used
	// by safety-buffered retries with the server-selected faster model and by
	// a staged Cloud selection carried into the next turn).
	Model string
	// ReasoningEffort accompanies a staged Cloud model selection and overrides
	// the turn's effort together with Model.
	ReasoningEffort        string
	ServiceTier            string
	AdditionalInstructions string
	Attachments            []bottompane.ComposerAttachment
	MentionBindings        []string
	MentionCatalog         chatwidget.SubmissionMentionCatalog
	// TextElements are the composer's structured byte-range elements (mentions
	// and placeholders); they are mapped onto the trimmed prompt and sent as the
	// turn input's text_elements (Rust #44027 textarea elements).
	TextElements      []ComposerTextElement
	IDEContext        *idecontext.IdeContext
	CollaborationMode *chatwidget.CollaborationMode
	// InternalInputItems are turn input items that reach the model but are not
	// rendered as a user message. Goal continuations use them to start work on
	// an active objective without a visible prompt (mirrors Rust's internal
	// goal steering input).
	InternalInputItems []any
	// TurnTrigger overrides the turn metadata trigger (Rust
	// `TurnStartParams::turn_trigger`). The interactive TUI defaults to "user";
	// goal continuations request "goal" (#46569).
	TurnTrigger string
	// HistoryInitialization overrides how the embedded runner classifies the
	// thread's starting history. A plan implemented after clearing context uses
	// "cleared", matching Rust's ThreadStartSource::Clear.
	HistoryInitialization string
	// AdditionalContext carries Rust's turn/start `additionalContext` entries
	// ("<name>": {"kind": ..., "value": ...}). A remote or daemon-backed host
	// cannot receive InternalInputItems, so the goal runtime's continuation
	// prompt reaches the model through this map instead, without being rendered
	// as a user message.
	AdditionalContext map[string]any
	// CyberAccessProgram is the selected explicit cyber program for this turn
	// (standard/daybreak_blue/daybreak_red). Rust #49859 computes it from the
	// account, model catalog and thread Daybreak setting.
	CyberAccessProgram string
	// DaybreakPaused marks a turn submitted while Daybreak was paused for a
	// Standard-only serving model (Rust #70381). A safety retry of this turn
	// must explicitly preserve Standard access across the fork.
	DaybreakPaused bool
	// ResponsesAPIClientMetadata adds per-turn Responses client metadata.
	// Misalignment continuation uses it for `misalignment_override`.
	ResponsesAPIClientMetadata map[string]string
	// LiteralInput marks queued input whose leading `!` was revealed only by
	// paste expansion. It must be submitted as literal model input with shell
	// escapes disabled (Rust #39604 QueuedInputAction::Literal).
	LiteralInput bool
	// Source records why the submission was sent. Cloud question answers use
	// native start-or-steer admission instead of the generic turn/start request
	// (Rust #60462 UserMessageSource).
	Source SubmitSource
	// DuringTurn marks a submission that arrived while a turn was running.
	DuringTurn bool
}

// SubmitSource mirrors Rust's `UserMessageSource` (#60462).
type SubmitSource string

const (
	// SubmitSourcePrompt is ordinary composer input.
	SubmitSourcePrompt SubmitSource = "prompt"
	// SubmitSourceQuestionAnswer is a reply to an asynchronous agent question.
	SubmitSourceQuestionAnswer SubmitSource = "question_answer"
	// SubmitSourceSafetyRecourse is a safety explanation continuation.
	SubmitSourceSafetyRecourse SubmitSource = "safety_recourse"
)

// probeTerminalColorsForTUI runs the bounded terminal color probe only when the
// TUI owns real terminal stdio, so tests and piped sessions are untouched. It
// returns the input the TUI should read: keystrokes that arrived during the
// probe window come back as leftover bytes and are replayed ahead of the
// terminal, mirroring Rust's terminal_probe::startup + startup_replay_input.
var terminalStartupProbeConsumed atomic.Bool

// PrepareTerminal runs the bounded startup probe before the first frame and
// returns the input the TUI should read, with keystrokes typed during the probe
// window replayed ahead of the terminal. Launchers call it once before they
// resolve terminal ownership (Rust #47417 decides the alternate screen from the
// probe's Apple Terminal identity); Run calls it again and reuses the result.
func PrepareTerminal(input io.Reader, output io.Writer) io.Reader {
	return probeTerminalColorsForTUI(input, output)
}

func probeTerminalColorsForTUI(input io.Reader, output io.Writer) io.Reader {
	if terminalStartupProbeConsumed.Load() {
		return input
	}
	inputFile, inputOK := input.(*os.File)
	outputFile, outputOK := output.(*os.File)
	if !inputOK || !outputOK || inputFile == nil || outputFile == nil {
		return input
	}
	inputInfo, err := inputFile.Stat()
	if err != nil || inputInfo.Mode()&os.ModeCharDevice == 0 {
		return input
	}
	outputInfo, err := outputFile.Stat()
	if err != nil || outputInfo.Mode()&os.ModeCharDevice == 0 {
		return input
	}
	if !terminalStartupProbeConsumed.CompareAndSwap(false, true) {
		return input
	}
	result := codextui.ProbeTerminalStartupWithReplies(codextui.DefaultTerminalProbeTimeout)
	return newReplayInputReaderWithReplies(result.Leftover, input, result)
}

type SubmitRequestFunc func(request SubmitRequest) bubbletea.Cmd

// FreshPlanPrepareFunc creates a fresh thread and prepares an approved plan
// before the TUI clears the old transcript. The returned command must produce
// FreshPlanPreparedMsg.
type FreshPlanPrepareFunc func(plan string) bubbletea.Cmd

// UserShellCommandFunc runs one `!` shell command for a conversation. The
// returned command performs the host call and reports acceptance or failure
// through UserShellCommandResultMsg; the command's own turn/item events arrive
// through the host's normal event stream (Rust #61216 thread/shellCommand).
type UserShellCommandFunc func(threadID string, command string) bubbletea.Cmd

// UserShellCommandResultMsg reports the outcome of a UserShellCommandFunc.
// A nil Err means the host accepted the command and its events will follow.
type UserShellCommandResultMsg struct {
	ThreadID string
	Command  string
	Err      error
}

type SteerRequestFunc func(request SubmitRequest, clientID string) error

type InterruptFunc func() bubbletea.Cmd

type ExternalEditorFunc func(seed string) bubbletea.Cmd

// ExternalEditorDirectoryFunc resolves a protected directory for external
// editor buffer files at editor-open time (Rust #38830). The directory must
// not be writable under the session's filesystem policy.
type ExternalEditorDirectoryFunc func(cwd string) (string, error)

type KeymapEditFunc func(edit codextui.KeymapEdit) (*codextui.KeymapConfig, string, error)

type ExternalEditorFinishedMsg struct {
	Text string
	Err  error
}

type queuedSubmission struct {
	Request      SubmitRequest
	ParseCommand bool
	Literal      bool
	// OwnerTurnID is the turn that was running when the input was queued. A
	// reopened Cloud thread uses it to keep input from an interrupted turn
	// available for review (Rust #68767).
	OwnerTurnID string
	// ProtectDraftOnRecall prevents recalling recovered input over a live
	// draft, and holds it from automatic resubmission.
	ProtectDraftOnRecall bool
}

type pendingSteerSubmission struct {
	ID      string
	Request SubmitRequest
	// TurnID is the turn this steer was admitted to. A steer for another turn
	// survives an interruption of the current one (Rust #68767).
	TurnID string
	// NeedsConfirmation marks a steer recovered from a stream gap. Only a
	// matching receipt may release follow-ups queued behind it.
	NeedsConfirmation bool
}

type SessionActionFunc func(selection codextui.SessionSelection) (*codextui.SessionSummary, error)

// WorkingDirectoryChangeFunc changes the active local session's working
// directory, preserving conversation history (Rust #38894 /cd). The
// implementation forks the current thread at the new cwd (or starts a fresh
// thread when there is no resumable rollout), archives the old thread, and
// returns the replacement session summary for the model to attach.
type WorkingDirectoryChangeFunc func(threadID string, cwd string) (*codextui.SessionSummary, error)

type SessionResumeFunc func(selection codextui.SessionSelection) (SessionResumeResponse, error)

// BackendSwitchFunc prepares a conversation owned by another backend before the
// displayed session is replaced (Rust #58457 resume_backend_session). The host
// resolves the owning backend through the connection it can reach; a nil
// implementation reports cross-backend selections as unavailable.
type BackendSwitchFunc func(request BackendSwitchRequest) (BackendSwitchResult, error)

// SafetyRecourseContinueFunc forks the blocked turn's chat before that turn and
// prepares the selected rewrite there (Rust #57365 continue_with_rewrite).
type SafetyRecourseContinueFunc func(threadID, turnID, prompt string) bubbletea.Cmd

// StartManagedWorktreeFunc creates a managed checkout for the active session
// and returns the conversation now attached to it (Rust #43120). Mode is "new"
// (fresh conversation) or "fork" (continue the current conversation).
type StartManagedWorktreeFunc func(mode string, name string, cwd string, threadID string) (SessionResumeResponse, error)

type ThreadRenameFunc func(threadID string, name string) error

// CloudTitleGenerateFunc generates a Cloud conversation title with the
// selected Cloud account, without starting a temporary thread (Rust #61600).
type CloudTitleGenerateFunc = RecapGenerateFunc

// CloudThreadNameSaveFunc saves an automatic Cloud title outside the
// conversation command queue. It must preserve an existing saved name that no
// longer matches expected (Rust AutomaticThreadName::save).
type CloudThreadNameSaveFunc func(threadID string, title string, expected string) error

// approvalsReviewerFromState restores the thread reviewer the session state
// carries so the first permission-menu render matches the daemon.
func approvalsReviewerFromState(state *codextui.State) chatwidget.ApprovalsReviewer {
	if state == nil {
		return chatwidget.ApprovalsReviewerUser
	}
	switch chatwidget.ApprovalsReviewer(strings.TrimSpace(state.ApprovalsReviewer)) {
	case chatwidget.ApprovalsReviewerAutoReview:
		return chatwidget.ApprovalsReviewerAutoReview
	default:
		return chatwidget.ApprovalsReviewerUser
	}
}

// PermissionSelection carries one picker decision to the connected app server
// (Rust #46008 PermissionProfileSelection). Empty approval and reviewer fields
// preserve the server's active values, matching an omitted update parameter.
type PermissionSelection struct {
	ProfileID         string
	ApprovalPolicy    string
	ApprovalsReviewer string
	DisplayLabel      string
}

// DaybreakUpdateFunc persists a thread's Daybreak preference.
type DaybreakUpdateFunc func(threadID string, enabled bool) error

type LogoutFunc func() error

// SessionResumeTurn carries the status of one restored turn. The TUI needs the
// status of the turn that owned queued input before it can resume follow-ups
// (Rust #68767).
type SessionResumeTurn struct {
	ID     string
	Status string
}

type SessionResumeResponse struct {
	Summary    *codextui.SessionSummary
	Messages   []codextui.Message
	Status     string
	Turns      []SessionResumeTurn
	TokenUsage *protocol.ThreadTokenUsage
	// WorkingStatusHeader seeds the live reasoning summary heading for a resumed
	// in-progress turn (Rust #43921).
	WorkingStatusHeader string
	// WorkingReasoningTurnID / WorkingReasoningItemID seed the resumed turn's
	// active reasoning identity so unrelated reasoning notifications cannot move
	// the live heading (Rust #43921 StatusState).
	WorkingReasoningTurnID string
	WorkingReasoningItemID string
	// ThreadSettings carries the resumed thread's server-owned settings
	// (Rust #43253/#43330/#43340); nil when the server did not report them.
	ThreadSettings *appserver.Settings
	// ReadOnly marks a resume that fell back to a read-only history snapshot
	// because another app owns the conversation (Rust #43253).
	ReadOnly bool
	// HistoryNotice is shown after a read-only snapshot recovered only turn
	// summaries (Rust #45980). Empty for a complete snapshot.
	HistoryNotice string
	// HasOlderHistory reports that only the newest history page was loaded, so
	// the transcript footer advertises earlier messages (Rust
	// TranscriptHistoryState::Partial).
	HasOlderHistory bool
	// OlderHistoryCursor is the page cursor for the messages before Messages;
	// empty means the window starts at the beginning of the thread.
	OlderHistoryCursor string
	// PreloadedCloud marks a bounded Cloud transcript window that may refill
	// spare viewport rows automatically after completed turns collapse
	// (Rust #70209).
	PreloadedCloud bool
	// ProviderError carries the model provider admission failure that made this
	// resume a read-only snapshot (Rust #58202), so the transcript stays readable
	// and the composer offers continuing the chat in a fresh session.
	ProviderError *appserver.ModelProviderError
	// CompletedTurns seeds the automatic-recap accounting for the resumed thread
	// (Rust RecapState::seed_from_turns).
	CompletedTurns int
	// WorkingTurnStartedAtMS restores the Working timer of a replayed in-progress
	// turn so the elapsed time already spent is kept (Rust #54047
	// ChatWidget::on_replayed_task_started). Nil keeps the zero-time fallback.
	WorkingTurnStartedAtMS *int64
}

type AgentThreadReaderFunc func(currentThreadID string) ([]codextui.AgentThreadEntry, error)

type AgentThreadSwitchFunc func(threadID string) (AgentThreadSwitchResponse, error)

// ThreadApprovalReconnectFunc reattaches the threads that had an approval
// outstanding when the app-server connection went away. The host resumes each
// thread on a fresh connection; the server replays the requests it still holds
// and they reach the TUI through the normal approval path (Rust #58720
// refresh_pending_thread_approvals after reconnect).
type ThreadApprovalReconnectFunc func(threadIDs []string) bubbletea.Cmd

type AgentThreadSwitchResponse struct {
	Entry    codextui.AgentThreadEntry
	Messages []codextui.Message
	Status   string
	// Model / Provider are the switched-to thread's app-server metadata
	// (Rust #43360): restoring them keeps later turns on the thread's model.
	Model    string
	Provider string
	// WorkingStatusHeader seeds the live reasoning summary heading for a
	// switched-to in-progress turn (Rust #43921).
	WorkingStatusHeader string
	// WorkingReasoningTurnID / WorkingReasoningItemID seed the switched-to
	// turn's active reasoning identity (Rust #43921 StatusState).
	WorkingReasoningTurnID string
	WorkingReasoningItemID string
	// ThreadSettings carries the resumed thread's server-owned settings
	// (Rust #43253/#43330); nil when the server did not report them.
	ThreadSettings *appserver.Settings
	// ReadOnly marks a switch that fell back to a frozen read-only history
	// snapshot because another app server already owns the task (Rust #44969).
	ReadOnly bool
	// HistoryNotice is shown after a read-only snapshot recovered only turn
	// summaries (Rust #45980). Empty for a complete snapshot.
	HistoryNotice string
	// HasOlderHistory reports that only the newest history page was loaded
	// (Rust TranscriptHistoryState::Partial).
	HasOlderHistory bool
	// OlderHistoryCursor is the page cursor for the messages before Messages.
	OlderHistoryCursor string
	// PreloadedCloud marks a bounded Cloud transcript window that may refill
	// spare viewport rows automatically after completed turns collapse
	// (Rust #70209).
	PreloadedCloud bool
	// ProviderError carries the provider admission failure that made this
	// switch a read-only snapshot (Rust #58202).
	ProviderError *appserver.ModelProviderError
	// RolloutPath is the frozen conversation's saved history path, offered by
	// the continuation draft.
	RolloutPath string
}

type TokenActivityReaderFunc func(view chatwidget.TokenActivityView) (chatwidget.TokenActivityResponse, error)

type RateLimitResetCreditsReaderFunc func() (int64, error)

type RateLimitResetCreditConsumerFunc func(idempotencyKey string) (chatwidget.RateLimitResetConsumeOutcome, error)

type RateLimitsReaderFunc func() ([]codextui.RateLimitStatus, error)

type TerminalTitleWriterFunc func(sequence string) bubbletea.Cmd

type NotificationPostFunc func(message string, method codextui.NotificationMethod) bubbletea.Cmd

// GitDiffReaderFunc computes `/diff` for a working directory. The second
// argument is the session permission profile to apply, or empty for the
// server defaults (Rust #63400 get_git_diff).
type GitDiffReaderFunc func(cwd string, permissionProfile string) (string, bool, error)

type StopBackgroundTerminalsFunc func() bubbletea.Cmd

type DebugConfigReaderFunc func() ([]string, error)

type GoalReaderFunc func(threadID string) (*appserver.Goal, error)

type GoalSetterFunc func(threadID string, objective *string, tokenBudget *int64, status *appserver.GoalStatus) (appserver.Goal, error)

type GoalClearerFunc func(threadID string) (bool, error)

// EnsureThreadFunc starts the session's thread when a local command needs a
// thread id before the session's first turn. A daemon- or remote-backed TUI
// creates its thread lazily with the first submitted turn, so /goal has to be
// able to start one itself (Rust starts the thread during startup).
type EnsureThreadFunc func() bubbletea.Cmd

// StartupThreadReleaseFunc releases an untouched launch thread after the TUI
// successfully switches to another task (Rust #65665).
type StartupThreadReleaseFunc func(threadID string) error

type StatusLineGitSummaryReaderFunc func(cwd string, lookup codextui.PullRequestLookup) (codextui.StatusLineGitSummary, error)

// GoalEditTextFunc resolves the text shown in the /goal edit prompt from the
// stored objective, loading materialized goal objective files when the stored
// objective is a managed file reference (mirrors Rust objective_text_for_edit).
type GoalEditTextFunc func(threadID string, objective string) (string, error)

// GoalDraftMaterializeFunc materializes a goal draft (images, remote URLs,
// oversized objective) into app-server files and returns the objective to
// persist, mirroring Rust goal_files::materialize_goal_draft.
type GoalDraftMaterializeFunc func(draft codextui.GoalDraft) (string, error)

// GoalContinuationFunc starts an automatic continuation turn toward an active
// goal, mirroring the Rust app-server's goal runtime effects after /goal set
// or resume. The TUI supplies the internal continuation input so the model
// starts working without a visible user message.
type GoalContinuationFunc func(goal appserver.Goal, cyberAccessProgram string) bubbletea.Cmd

type SettingsEdit struct {
	KeyPath string
	Value   any
}

type SettingsWriteResult struct {
	FeatureSettings map[string]bool
	// WriteStatus is the config batch write's outcome (Rust
	// WriteStatus::OkOverridden, #42639). A successful write can still be
	// overridden by a higher-priority configuration layer, and the TUI reports
	// that instead of a plain success message.
	WriteStatus config.WriteStatus
	// MultiAgentV2MaxConcurrentThreads carries
	// features.multi_agent_v2.max_concurrent_threads_per_session for the
	// Ultra reasoning warning (Rust #45831).
	MultiAgentV2MaxConcurrentThreads int
	UseMemories                      *bool
	GenerateMemories                 *bool
	FeedbackEnabled                  *bool
	DisablePasteBurst                bool
	// DaybreakDefault is the configured Daybreak preference for a *new* thread
	// (`daybreak`, Rust Config::daybreak_enabled, #49861/#49856). The TUI's
	// bootstrap thread is persistent, so Rust's `!config.ephemeral` guard
	// always holds here.
	DaybreakDefault bool
	// ReasoningSummary is the connected app server's effective
	// `model_reasoning_summary` (Rust #62904/#62905 config/read). An empty
	// string means unset; ReasoningSummaryAvailable reports whether the read
	// produced a value at all.
	ReasoningSummary          string
	ReasoningSummaryAvailable bool
	// AnimationsEnabled is the effective `tui.animations` value after the host
	// motion preference is applied (Rust #44666). Nil preserves the current
	// value.
	AnimationsEnabled *bool
	// StatusLineUseColors is the configured `tui.status_line_use_colors`
	// value (Rust #44857). Nil preserves the current value.
	StatusLineUseColors *bool
	// StatusLineItems and TerminalTitleItems are the configured ordered item
	// lists. A nil pointer preserves the live value; a non-nil pointer may
	// contain an empty list, which explicitly disables that surface.
	StatusLineItems    *[]string
	TerminalTitleItems *[]string
	// StatusLineProvider is the saved `tui.status_line_provider` selection.
	// Nil preserves the live value during a settings reload.
	StatusLineProvider *config.StatusLineProviderSelection
	// QuestionEscBack is the configured `tui.question_esc_back` value (Rust
	// #42889). Nil preserves the current value.
	QuestionEscBack *bool
	// AutoRecap is the configured `tui.auto_recap` value (Rust local_settings).
	// Nil preserves the current value; the config default is enabled.
	AutoRecap *bool
	// Recap2026Seen records whether the 2026 recap was watched or dismissed.
	Recap2026Seen bool
	// PromptSuggestions is the configured `tui.prompt_suggestions` value.
	// Nil preserves the current value; the config default is disabled.
	PromptSuggestions *bool
	// ShowTooltips is the configured `tui.show_tooltips` value (Rust
	// local_settings). Nil preserves the current value; the config default is
	// enabled.
	ShowTooltips *bool
	// ShowServerVersionNotice is the configured
	// `tui.show_server_version_notice` value (Rust #43698). Nil preserves the
	// current value; the config default is enabled.
	ShowServerVersionNotice *bool
	// FullscreenTranscript is the configured `tui.fullscreen_transcript` value
	// (Rust #46883). Nil preserves the current value; the config default is
	// enabled.
	FullscreenTranscript *bool
	// CollapseTurnDetails is the configured `tui.collapse_turn_details` value
	// (Rust #60554). Nil preserves the current value; the config default is
	// disabled.
	CollapseTurnDetails *bool
	// AlternateScreenMode is the configured `tui.alternate_screen` mode
	// (`always`/`never`/`auto`). Empty means auto.
	AlternateScreenMode   string
	Personality           chatwidget.Personality
	Notifications         *chatwidget.NotificationsSetting
	NotificationMethod    codextui.NotificationMethod
	NotificationCondition codextui.NotificationCondition
	// RightClickPaste is the configured `tui.right_click_paste` value (#48118).
	// Nil preserves the current value; the config default is `auto`.
	RightClickPaste *string
	// CopyOnSelect is the configured `tui.copy_on_select` value (`auto`,
	// `always`, `never`). Nil preserves the current value.
	CopyOnSelect *string
	// CopyOnSelectClearSelection is `tui.copy_on_select_clear_selection`.
	CopyOnSelectClearSelection *bool
	// StartInVimMode is the configured `tui.vim_mode_default` value.
	StartInVimMode *bool
	// ResumeCWD is the configured `tui.resume_cwd` mode (`ask`, `current`,
	// `session`). Nil preserves the current value.
	ResumeCWD *string
	// MaxConversationWidth is the configured `tui.max_conversation_width`
	// cap in terminal columns (Rust #65216).
	MaxConversationWidth int
	// MaxConversationWidthSet distinguishes an explicit unset (0 columns)
	// from a settings record that never resolved the preference.
	MaxConversationWidthSet bool
	// RemoteCWDOverride is the explicit `--cd` value for a remote workspace.
	// Rust treats it as the only usable "current" directory there; when it is
	// empty, Current directory is unavailable for remote resumes.
	RemoteCWDOverride string
	// ExplicitCWDOverride is the explicit `--cd` value for a local session.
	// Rust's effective_resume_cwd_mode selects Current whenever a cwd override
	// is present, regardless of the saved `tui.resume_cwd` preference (#65030).
	// `/cd` is not an override: it only changes the remembered Current folder.
	ExplicitCWDOverride string
	// MouseScrollSpeed is the configured `tui.mouse_scroll_speed` multiplier for
	// transcript wheel scrolling (Rust #50209). Nil preserves the current value;
	// the resolved default is one row per event.
	MouseScrollSpeed       *float64
	PermissionRequirements *chatwidget.PermissionRequirements
	// ServiceTierRequirements carries the server's configRequirements/read
	// response the settings load already performs, so the TUI can constrain its
	// model catalog's service tiers (Rust #51253). Nil leaves the catalog alone.
	ServiceTierRequirements *config.ConfigRequirementsReadResponse
	HideRateLimitModelNudge *bool
	TUITheme                string
	TUIPet                  string
	// HistoryPersistence is the configured `history.persistence` value
	// (`save-all`/`none`). Empty keeps Rust's default.
	HistoryPersistence string
	SessionPickerView  string
	// AgentsOverviewGrouping carries the configured
	// `tui.agents_overview_grouping` value (Rust #50786). Empty keeps the current
	// Command Center grouping.
	AgentsOverviewGrouping string
	// CloseCommandCenterOnChatSwitch carries the configured
	// `tui.close_command_center_on_chat_switch` value (Rust #67936). Nil keeps
	// the current preference.
	CloseCommandCenterOnChatSwitch *bool
	// QuickDials carries the configured `tui.presets` entries (Rust #54379),
	// keyed by a single digit from 0 to 9. Nil keeps the current set; an empty
	// non-nil map clears it.
	QuickDials map[string]config.TUIPreset
	// PresetSetReadOnly / PresetClearReadOnly mark slots owned by a non-user
	// config layer (Rust #54380). Set uses the highest layer; clear is blocked
	// when any non-user layer defines the slot.
	PresetSetReadOnly      map[string]bool
	PresetClearReadOnly    map[string]bool
	PluginUserMarketplaces map[string]bool
	PluginGitMarketplaces  map[string]bool
	// Rendering carries the resolved `tui.rendering` preferences so a settings
	// change refreshes the Markdown renderers (Rust
	// `markdown_render::preferences::init(local_settings.tui.rendering)`). Nil
	// preserves the current preferences.
	Rendering *RenderingSettings
	// Effects carries the per-effect preferences (Rust `TuiEffects`). Nil
	// preserves the current value.
	Effects  *EffectsSettings
	FilePath string
}

// RenderingSettings is the resolved rich-rendering preference set (Rust
// `TuiRendering`); every renderer defaults to on.
type RenderingSettings struct {
	Mermaid bool
	Math    bool
	Tables  bool
	Lists   bool
}

// EffectsSettings is the resolved per-effect preference set (Rust `TuiEffects`),
// each subordinate to `tui.animations`; every effect defaults to on.
type EffectsSettings struct {
	Starfield bool
	Shimmer   bool
	Welcome   bool
	Effort    bool
	Progress  bool
	Title     bool
}

// DefaultEffectsSettings mirrors `TuiEffects::default` (every effect on).
func DefaultEffectsSettings() EffectsSettings {
	return EffectsSettings{
		Starfield: true,
		Shimmer:   true,
		Welcome:   true,
		Effort:    true,
		Progress:  true,
		Title:     true,
	}
}

// effectsSettingsOrDefault resolves the per-effect preferences, defaulting to
// every effect enabled when the host supplies none.
func effectsSettingsOrDefault(effects *EffectsSettings) EffectsSettings {
	if effects == nil {
		return DefaultEffectsSettings()
	}
	return *effects
}

type SettingsWriteFunc func(edits []SettingsEdit) (SettingsWriteResult, error)

type CollaborationModeUpdateFunc func(threadID string, mode chatwidget.CollaborationMode) error

type MemorySettingsWriteFunc func(threadID string, useMemories bool, generateMemories bool, generateChanged bool) (SettingsWriteResult, error)

type MemoryResetFunc func() error

type FeedbackSubmitFunc func(params appserver.FeedbackUploadParams) (appserver.FeedbackUploadResponse, error)

// FeedbackSaveFunc writes a local diagnostic ZIP (Rust #60542 feedback/save) and
// reports the archive path. A nil hook means this runtime cannot save locally.
type FeedbackSaveFunc func(params appserver.FeedbackSaveParams) (appserver.FeedbackSaveResponse, error)

type IDEContextReaderFunc func(cwd string) (*idecontext.IdeContext, error)

type AutoReviewDenialApproveFunc func(threadID string, entry chatwidget.AutoReviewDenialEntry) error

type WindowsSandboxSetupFunc func(mode chatwidget.WindowsSandboxMode, cwd string) (WindowsSandboxSetupOutcome, error)
type DesktopThreadOpenFunc func(threadID string) error
type ExternalAgentDetectFunc func(cwd string, migrationSource string) (config.ExternalAgentConfigDetectResponse, error)
type ExternalAgentImportCompletion struct {
	Completed config.ExternalAgentConfigImportCompletedNotification
	Err       error
}
type ExternalAgentImportFunc func(items []config.ExternalAgentConfigMigrationItem, migrationSource string) (config.ExternalAgentConfigImportResponse, <-chan ExternalAgentImportCompletion, error)
type RolloutPathReaderFunc func(threadID string) (string, error)

type HooksListReaderFunc func(target codextui.HooksListTarget) (appserver.HookListEntry, error)

type HookConfigWriteFunc func(params config.ConfigBatchWriteParams) error

type PluginListReaderFunc func(cwd string, forceRefetch bool) (plugin.PluginListResponse, error)

type PluginReadFunc func(params plugin.PluginReadParams) (plugin.PluginReadResponse, error)

type PluginInstallFunc func(params plugin.PluginInstallParams) (plugin.PluginInstallResponse, error)

type PluginUninstallFunc func(params plugin.PluginUninstallParams) (plugin.PluginUninstallResponse, error)

type PluginEnabledWriteFunc func(pluginID string, enabled bool) error

type MarketplaceAddFunc func(params plugin.MarketplaceAddParams) (plugin.MarketplaceAddResponse, error)

type MarketplaceRemoveFunc func(params plugin.MarketplaceRemoveParams) (plugin.MarketplaceRemoveResponse, error)

type MarketplaceUpgradeFunc func(params plugin.MarketplaceUpgradeParams) (plugin.MarketplaceUpgradeResponse, error)

type PluginOpenURLFunc func(target string) error

type SkillsListReaderFunc func(cwd string, forceReload bool) (appserver.SkillsListResponse, error)

type SkillEnabledWriteFunc func(path string, enabled bool) (effectiveEnabled bool, err error)

type FuzzyFileSearchReaderFunc func(query string, cwd string, cancellationToken string) (appserver.FuzzyFileSearchResponse, error)

// TaskMentionSearchFunc searches same-host tasks for the mention popup (Rust
// task_mentions::spawn_search). It is only provided when the thread's app server
// serves the codex_tui task tools, mirroring
// chat_widget.set_task_mentions_enabled(task_tools_available).
type TaskMentionSearchFunc func(ctx context.Context, query string, currentThreadID string, cwd string) ([]codextui.TaskMention, error)

type AppListReaderFunc func(threadID string, forceRefetch bool) (appsapi.AppListResponse, error)

type ReviewStartFunc func(params review.StartParams) (review.StartResponse, error)

type ReviewStartCommandFunc func(params review.StartParams) bubbletea.Cmd

type CompactStartCommandFunc func(threadID string) bubbletea.Cmd

type ReviewBranchesReaderFunc func(cwd string) (currentBranch string, branches []string, err error)

type ReviewCommitsReaderFunc func(cwd string, limit int) ([]chatwidget.ReviewCommitEntry, error)

type StatusMsg struct {
	Status string
}

// AuthRecoveryMsg mirrors Rust's authentication recovery history entries:
// started recovery is an info line, completion is a check-marked line.
type AuthRecoveryMsg struct {
	Completed bool
	Message   string
}

// ModelRetryStatusMsg is a transient model transport status. Unlike warnings,
// it is an Activity row and must not be persisted in conversation history.
type ModelRetryStatusMsg struct {
	Message string
	Active  bool
}

// CloudStreamDisconnectedMsg reports that the Cloud reply stream of ThreadID
// was lost and a quiet reopen is in flight. Submitted input is held in the
// composer queue until the stream settles (Rust #60969).
type CloudStreamDisconnectedMsg struct {
	ThreadID string
}

// CloudStreamReconnectedMsg reports that ThreadID has a live stream again, so
// held input may be released.
type CloudStreamReconnectedMsg struct {
	ThreadID string
}

// WorkingStatusHeaderMsg replaces the working indicator's header with the
// latest streaming reasoning summary line (Rust #43921). An empty Text (or
// Text for another thread) clears the override so the default header returns.
type WorkingStatusHeaderMsg struct {
	ThreadID string
	Text     string
}

type ModelCompactionStatusMsg struct {
	Message string
	Active  bool
}

// ModelSafetyBufferingMsg delivers a model/safetyBuffering/updated app-server
// notification to the tea model (Rust #42380).
type ModelSafetyBufferingMsg struct {
	ThreadID        string
	TurnID          string
	Model           string
	UseCases        []string
	Reasons         []string
	ShowBufferingUI bool
	FasterModel     *string
}

type CompactStartResultMsg struct {
	Err error
}

type TurnCompletedMsg struct {
	ThreadID         string
	TurnID           string
	AssistantMessage string
	// DurationMS is the protocol turn duration, when the completion carried one.
	DurationMS *int64
	// Failed marks an app-server turn that completed with a failed status. The
	// error cell was already rendered from the error notification, so the
	// completion must not be reported as a success.
	Failed bool
	Err    error
}

type TurnInterruptedMsg struct {
	TurnID   string
	ThreadID string
	Err      error
}

// ApprovalDecisionMsg reports the resolved decision for a command approval.
// CallID identifies the pending command row that the decision replaces.
type ApprovalDecisionMsg struct {
	ThreadID       string
	CallID         string
	Command        []string
	CommandDisplay string
	Decision       historycell.ReviewDecision
	// HasCommandRow mirrors Rust #70397's ExecApprovalRequest::has_command_row:
	// an initial command approval with a tracked running row reports its
	// refusal on that row instead of inserting a duplicate cancellation cell.
	HasCommandRow bool
	// SandboxDenialRetry marks a second approval for an attempt that already
	// ran inside the sandbox. Cancelling it must retain that attempt's exit
	// code and output while still showing the cancellation cell.
	SandboxDenialRetry bool
}

// NewSessionStartFailedMsg reports that a replacement thread could not be
// started before any thread existed (Rust #42671): the submitted message goes
// back to the composer and the active thread stays untouched.
type NewSessionStartFailedMsg struct {
	ErrorMessage string
	Request      SubmitRequest
}

// FreshPlanPreparedMsg reports the host-side result of creating a clear-source
// thread and preparing its approved-plan handoff.
type FreshPlanPreparedMsg struct {
	ThreadID string
	Request  SubmitRequest
	Err      error
}

// AppServerDisconnectMsg reports that the TUI's app-server connection failed at
// the transport level. Rust recovers through App::begin_reconnect, whose
// ChatWidget::pause_for_disconnect retires local voice media before the TUI
// goes offline (#52756).
type AppServerDisconnectMsg struct{}

// ClipboardWriteResultMsg delivers an asynchronous clipboard write result.
type ClipboardWriteResultMsg struct {
	RequestID uint64
	Label     string
	Err       error
	Warnings  bool
}

// ClipboardBusyMsg reports a copy rejected because another clipboard write is
// still in flight (Rust #47847 rejects rather than queuing).
type ClipboardBusyMsg struct {
	Label string
}

// AccountStatusUpdatedMsg replaces the status account display after an
// app-server account/updated notification (Rust #50199).
type AccountStatusUpdatedMsg struct {
	Display string
	// Workspace is the selected ChatGPT workspace display value. It is empty
	// when the account has no workspace or the provider does not own it.
	Workspace         string
	HasChatGPTAccount bool
	EmailRequestID    string
	// PlanType is the raw account plan reported with the update. It replaces
	// the account plan and clears any quota plan that belonged to the previous
	// account (Rust update_account_state, #61978).
	PlanType string
}

// AccountEmailLoadedMsg carries the asynchronous account email read started by
// AccountStatusUpdatedMsg. RequestID prevents an obsolete identity from
// overwriting a newer account update.
type AccountEmailLoadedMsg struct {
	RequestID string
	Email     string
	Workspace string
	// PlanType is the raw plan from account/read. A fresh account read may be
	// less cached than the token behind the notification (Rust
	// on_account_email_loaded, #61978).
	PlanType string
}

type reviewTokenSnapshot struct {
	Total         codextui.TokenUsage
	Last          codextui.TokenUsage
	ContextWindow *int64
}

type MCPStartupUpdateMsg struct {
	Name   string
	Status chatwidget.McpStartupStatus
}

type MCPStartupInventoryMsg struct {
	Servers []historycell.McpServerStatus
}

// StartupConfigWarningMsg carries one app-server ConfigWarning notification into
// the model. During startup the warning coalesces into the startup warnings
// entry; afterwards it takes the normal warning path (Rust chatwidget
// ServerNotification::ConfigWarning).
type StartupConfigWarningMsg struct {
	Message string
}

// StartupSkillsListMsg carries the startup `skills/list` result, which feeds the
// skill inventory and the invalid SKILL.md warnings (Rust
// AppEvent::SkillsListLoaded).
type StartupSkillsListMsg struct {
	CWD        string
	Scope      string
	Generation uint64
	Response   appserver.SkillsListResponse
	Err        error
}

type MCPInventoryResultMsg struct {
	RequestID uint64
	Servers   []historycell.McpServerStatus
	Err       error
}

// MCPLoginStart identifies one OAuth attempt and the single terminal completion
// the host will deliver for it.
type MCPLoginStart struct {
	LoginID     string
	Completions <-chan MCPLoginCompletedMsg
}

// MCPLoginStartedMsg reports the result of asking the host to start OAuth.
type MCPLoginStartedMsg struct {
	RequestID string
	Name      string
	ThreadID  string
	// EnvironmentID is the registration scope the login targeted (Rust #61257).
	EnvironmentID string
	Result        MCPLoginStart
	Err           error
}

// MCPLoginCompletedMsg carries one MCP OAuth completion for the originating
// thread (Rust ServerNotification::McpServerOauthLoginCompleted).
type MCPLoginCompletedMsg struct {
	Name     string
	ThreadID string
	LoginID  string
	Success  bool
	Error    string
}

// ModelListScopedFunc loads a model catalog and reports whether the server
// honored the requested provider (Rust #63553 startup list fallback).
type ModelListScopedFunc func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, bool, error)

// ModelsResultMsg is delivered when an async model-list refresh completes.
type ModelsResultMsg struct {
	RequestID uint64
	// Provider is the model provider whose catalog produced Options; an empty
	// value is the app-server default catalog (Rust #63553).
	Provider string
	Options  []codextui.ModelPickerOption
	Err      error
	// Scoped reports whether the server honored Provider; ScopedKnown is false
	// for hosts that cannot tell.
	Scoped      bool
	ScopedKnown bool
}

type MCPStartupFinishAfterLagMsg struct{}

type ThreadEventMsg struct {
	Event protocol.ThreadEvent
}

// ThreadLineageMetadata carries the fork parent of a thread/started
// notification (Rust #61183). The event's ThreadID names the child; the title
// is resolved separately because the notification only carries the parent id.
type ThreadLineageMetadata struct {
	ForkedFromID string
}

type ThreadScopedEventMsg struct {
	ThreadID string
	Event    protocol.ThreadEvent
}

// WarningEventMsg carries one runtime warning to the warning display state so
// the footer badge and the warnings viewer count it, mirroring Rust's
// EventMsg::Warning handling. The embedded TUI receives warnings from the exec
// stream as `warning-*` error items; ThreadID scopes a side-thread warning.
type WarningEventMsg struct {
	ThreadID string
	Message  string
}

// TerminalInteractionMsg carries one unified-exec terminal interaction from the
// app server (Rust #43921): an empty Stdin polls a background terminal and owns
// the status row until the streak is flushed.
type TerminalInteractionMsg struct {
	ThreadID  string
	ItemID    string
	ProcessID string
	Stdin     string
}

// ThreadScopedSettingsUpdatedMsg carries one thread's server-owned settings
// update for a thread that is not active, so the agents dashboard can patch its
// retained row immediately (Rust #44957). Active-thread updates use
// ThreadSettingsUpdatedMsg and apply to the session state.
type ThreadScopedSettingsUpdatedMsg struct {
	ThreadID string
	Settings appserver.Settings
}

// VoiceNotificationMsg carries one decoded realtime notification into the
// model's local voice session state.
type VoiceNotificationMsg struct {
	Notification chatwidget.VoiceNotification
}

// VoiceAnswerResultMsg reports the outcome of applying a remote answer.
type VoiceAnswerResultMsg struct {
	AttemptID uint64
	Err       error
	// Cause is the bounded voice failure cause (Rust RealtimeFailureCause),
	// carried from the typed WebRTC error when one is available.
	Cause string
	// Message is the user-facing failure text chosen by the runtime layer. It
	// preserves a stored WebRTC error instead of the less specific control
	// send failure.
	Message string
}

// VoiceSettingsMsg carries the supported voices and the saved preference.
type VoiceSettingsMsg struct {
	Voices  []string
	Names   map[string]string
	Current string
	// Audio carries the machine-local device preferences (Rust #49437
	// LocalSettings::audio: audio.microphone/speaker/microphone_channel).
	Audio chatwidget.VoiceAudioPreferences
	Err   error
}

// VoiceSavedMsg reports a persisted voice preference.
type VoiceSavedMsg struct {
	// EffectiveVoice is non-nil when configuration was read successfully; empty means no preference.
	EffectiveVoice *string
	Voice          string
	Err            error
	// Saved reports that the preference reached disk even though its effective
	// value could not be confirmed.
	Saved bool
}

// VoiceHelperAttachedMsg reports that the local helper started and owns the
// offer, which the strip needs before it can call capture live.
type VoiceHelperAttachedMsg struct {
	AttemptID uint64
}

// VoiceSpeechResultMsg reports the outcome of asking the app-server to speak an
// answer into the realtime conversation.
type VoiceSpeechResultMsg struct {
	ItemID string
	Err    error
}

// voiceMeterTickMsg samples the local helper's audio levels while a voice
// session runs.
type voiceMeterTickMsg struct{}

// voiceMeterTickCmd schedules the next level sample.
func voiceMeterTickCmd() bubbletea.Cmd {
	return bubbletea.Tick(chatwidget.VoiceMicrophoneMeterInterval, func(time.Time) bubbletea.Msg {
		return voiceMeterTickMsg{}
	})
}

type HookOutputEntry struct {
	Kind string
	Text string
}

type HookRunMsg struct {
	ID            string
	ThreadID      string
	TurnID        string
	EventName     string
	Status        string
	StatusMessage string
	Entries       []HookOutputEntry
	Running       bool
}

type HistoryCellMsg struct {
	Cell historycell.HistoryCell
}

type RateLimitSnapshotMsg struct {
	Snapshot chatwidget.RateLimitSnapshot
}

type RateLimitsResultMsg struct {
	RequestID uint64
	Limits    []codextui.RateLimitStatus
	Err       error
}

type TokenActivityResultMsg struct {
	RequestID uint64
	View      chatwidget.TokenActivityView
	Response  chatwidget.TokenActivityResponse
	Err       error
}

type RateLimitResetCreditsResultMsg struct {
	RequestID      uint64
	AvailableCount int64
	Err            error
}

type RateLimitResetConsumeResultMsg struct {
	RequestID      uint64
	IdempotencyKey string
	Outcome        chatwidget.RateLimitResetConsumeOutcome
	Err            error
}

type DiffResultMsg struct {
	RequestID uint64
	// ThreadID and CWD let applyDiffResult drop a diff computed for another
	// thread or working directory (Rust #63400).
	ThreadID  string
	CWD       string
	Text      string
	IsGitRepo bool
	Err       error
	// Sidebar routes the result to the synchronously opened Diff document tab.
	// A result without it keeps the narrow/full-screen pager fallback.
	Sidebar bool
}

type DebugConfigResultMsg struct {
	Lines []string
	Err   error
}

type GoalResultMsg struct {
	RequestID uint64
	Action    string
	ThreadID  string
	Objective string
	Goal      *appserver.Goal
	Cleared   bool
	Replacing bool
	Err       error
}

type GoalEditTextMsg struct {
	ThreadID  string
	Objective string
	Goal      appserver.Goal
	Err       error
}

type GoalDraftMaterializeMsg struct {
	RequestID   uint64
	Action      string
	ThreadID    string
	Objective   string
	TokenBudget *int64
	Status      *appserver.GoalStatus
	Replacing   bool
	Err         error
}

type GoalUpdatedMsg struct {
	Goal appserver.Goal
}

type GoalClearedMsg struct {
	ThreadID string
}

type SettingsWriteResultMsg struct {
	RequestID uint64
	Kind      string
	Result    SettingsWriteResult
	Err       error
}

type WindowsSandboxSetupResultMsg struct {
	Mode    chatwidget.WindowsSandboxMode
	Outcome WindowsSandboxSetupOutcome
	Err     error
}

type MemoryResetResultMsg struct {
	Err error
}

type FeedbackSubmitResultMsg struct {
	Category    feedbackCategory
	IncludeLogs bool
	// Destination records where the report went (Rust #60542).
	Destination feedbackDestination
	Response    appserver.FeedbackUploadResponse
	// SavedPath is the local diagnostic ZIP a save produced.
	SavedPath string
	Err       error
}

type GuardianReviewMsg struct {
	ThreadID string
	Event    chatwidget.GuardianAssessmentEvent
}

type AutoReviewDenialApproveResultMsg struct {
	Entry chatwidget.AutoReviewDenialEntry
	Err   error
}

type WindowsSandboxSetupCompletedMsg struct {
	Completion WindowsSandboxSetupCompletion
}

type HooksListResultMsg struct {
	Target codextui.HooksListTarget
	Entry  appserver.HookListEntry
	Err    error
}

type HookConfigWriteResultMsg struct {
	RequestID   uint64
	ErrorPrefix string
	Err         error
}

type PluginListResultMsg struct {
	CWD      string
	Response plugin.PluginListResponse
	Err      error
}

type MentionPluginInventoryResultMsg struct {
	Response plugin.PluginListResponse
	Err      error
}

type MentionFileSearchResultMsg struct {
	Generation uint64
	Query      string
	Matches    []filesearch.FileMatch
	Err        error
}

// TaskMentionSearchResultMsg carries one task-mention search result (Rust
// task_mentions::spawn_search -> AppEvent::TaskSearchResult).
type TaskMentionSearchResultMsg struct {
	Generation uint64
	Query      string
	Matches    []codextui.TaskMention
	Err        error
}

type AppListResultMsg struct {
	ThreadID        string
	ScopeGeneration uint64
	ForceRefetch    bool
	Response        appsapi.AppListResponse
	Err             error
}

type AgentListResultMsg struct {
	CurrentThreadID string
	RequestID       uint64
	Entries         []codextui.AgentThreadEntry
	Err             error
}

// AgentThreadVisibilityMsg carries a thread archive/unarchive notification into
// the agent picker's visibility state (Rust #50345).
type AgentThreadVisibilityMsg struct {
	ThreadID string
	Archived bool
}

// AgentThreadStatusMsg carries a thread/status/changed notification into the
// agents overview so a Cloud thread changed by another client updates in place
// (Rust #62858).
type AgentThreadStatusMsg struct {
	ThreadID           string
	StatusType         string
	Active             bool
	WaitingOnApproval  bool
	WaitingOnUserInput bool
}

// AgentThreadReadStateMsg carries a thread/readState/changed notification into
// the command center and focused-conversation acknowledgement state (Rust
// #58263).
type AgentThreadReadStateMsg struct {
	ThreadID string
	Unread   bool
	Revision string
}

type AgentSwitchResultMsg struct {
	ThreadID string
	Response AgentThreadSwitchResponse
	Err      error
}

type AgentNavigateResultMsg struct {
	CurrentThreadID string
	Entries         []codextui.AgentThreadEntry
	Direction       int
	Err             error
}

type ReviewStartResultMsg struct {
	Target   chatwidget.ReviewTarget
	Response review.StartResponse
	Err      error
}

type ReviewBranchesResultMsg struct {
	CurrentBranch string
	Branches      []string
	Err           error
}

type ReviewCommitsResultMsg struct {
	Entries []chatwidget.ReviewCommitEntry
	Err     error
}

type SkillsListResultMsg struct {
	CWD      string
	Response appserver.SkillsListResponse
	Err      error
}

type SkillEnabledWriteResultMsg struct {
	RequestID uint64
	Path      string
	Enabled   bool
	Err       error
}

type ExternalAgentDetectResultMsg struct {
	Results []ExternalAgentSourceDetectResult
}

type ExternalAgentSourceDetectResult struct {
	MigrationSource string
	Label           string
	Response        config.ExternalAgentConfigDetectResponse
	Err             error
}

type ExternalAgentImportResultMsg struct {
	Selected   []config.ExternalAgentConfigMigrationItem
	Source     string
	Response   config.ExternalAgentConfigImportResponse
	Completion <-chan ExternalAgentImportCompletion
	Err        error
}

type ExternalAgentImportCompletedResultMsg struct {
	ImportID string
	Result   ExternalAgentImportCompletion
}

type SkillsInventoryResultMsg struct {
	CWD        string
	Scope      string
	Generation uint64
	Response   appserver.SkillsListResponse
	Err        error
}

type LogoutResultMsg struct {
	Err error
}

type StreamStartedMsg struct {
	Messages <-chan bubbletea.Msg
}

type SteerResultMsg struct {
	ClientID string
	Err      error
}

type SteerCommittedMsg struct {
	Count int
}

type streamEnvelopeMsg struct {
	Batch    []bubbletea.Msg
	Messages <-chan bubbletea.Msg
	Done     bool
}

type Options struct {
	// BackendID identifies the app-server backend that lists and owns the
	// sessions this model can select (Rust #54681). A zero value binds the
	// model to this process's embedded/daemon backend.
	BackendID codextui.BackendID
	// OnProgramReady receives the program's message channel once it exists, so
	// hosts outside the model can deliver messages (Rust #63184's
	// `open_in_codex` queued previews).
	OnProgramReady func(send func(bubbletea.Msg))
	// ServerOwnedSettings marks a conversation whose execution settings live on
	// the app server (Rust ThreadParamsMode::Cloud). A speed selected here is
	// scoped to the next new turn and must not be written to user config.
	ServerOwnedSettings bool
	// TerminalSizeContext is the launch context recorded with
	// `codex.tui.start` and reused for `codex.tui.terminal_size` (Rust #53859).
	// It never carries the terminal size buckets themselves.
	TerminalSizeContext map[string]string
	// TerminalSizeExporter is the resolved `[otel].metrics_exporter`, and
	// TerminalSizeAnalyticsEnabled the raw `analytics.enabled` value. Together
	// they decide whether terminal-size observations are eligible.
	TerminalSizeExporter         config.OtelExporterKind
	TerminalSizeAnalyticsEnabled *bool
	// StatuslineMetrics is the launch-scoped `/statusline` counter set
	// (Rust App::statusline_metrics). A nil value keeps every statusline
	// observation off, which is what a host without a metrics client wants.
	StatuslineMetrics *StatuslineMetrics
	// TerminalSizeReader probes the terminal geometry (tests override it).
	TerminalSizeReader func() (int, int)
	// TerminalSizeSettleDelay is how long a resize must stay stable before it
	// is observed; zero uses Rust's 15 seconds.
	TerminalSizeSettleDelay time.Duration
	// OnTerminalSizeObservation overrides the metrics recorder (tests).
	OnTerminalSizeObservation func(context map[string]string, analyticsEnabled bool, reason string, width int, height int)
	Width                     int
	Height                    int
	// ConversationInset renders the conversation into a sub-rectangle of the
	// viewport, leaving the surrounding cells to the embedding host
	// (Rust #58718). Nil keeps the full-screen layout.
	ConversationInset *ConversationRect
	// NoAltScreen is the launcher-resolved terminal ownership. True keeps the
	// inline buffer and leaves the wheel to the terminal (Rust
	// TranscriptMode::Terminal); the launcher derives it from
	// `tui.fullscreen_transcript`, `tui.alternate_screen`, and --no-alt-screen.
	NoAltScreen bool
	// AlternateScreenMode is the configured `tui.alternate_screen` value.
	// `auto` and `always` own the screen (Rust's default transcript mode);
	// `never` keeps the terminal-owned inline buffer.
	AlternateScreenMode string
	Placeholder         string
	// Profile is the named config profile selected for this invocation
	// (Rust #57516), shown by the status line's profile item.
	Profile             string
	ModelPickerOptions  []codextui.ModelPickerOption
	ServiceTierCommands []bottompane.ServiceTierCommand
	// ServiceTierRequirements carries the server's configRequirements/read
	// response so the model catalog's service tiers are constrained by the
	// server's reported speed policies before the picker and the service-tier
	// commands read them (Rust #51253
	// service_tier_resolution::constrain_server_service_tiers, called by the TUI
	// bootstrap in app_server_session.rs after model/list + configRequirements/read).
	// Nil leaves the catalog untouched.
	ServiceTierRequirements *config.ConfigRequirementsReadResponse
	SessionPickerItems      []codextui.SessionSummary
	SessionPickerCWD        string
	SessionPickerView       string
	// CloseCommandCenterOnChatSwitch seeds the /config
	// `tui.close_command_center_on_chat_switch` toggle (Rust #67936): the
	// Command Center sidebar closes once a chat picked in /agents is on screen.
	// Nil defaults to disabled.
	CloseCommandCenterOnChatSwitch *bool
	// OnListSessionPickerItems lists sessions from the connected backend when
	// the picker opens, so in-app resumes see sessions created after startup
	// (Rust #58280). scope mirrors ThreadListCwdFilter plus
	// ThreadListParams.archived, and cursor continues the listing (Rust
	// PaginationState). Nil keeps the startup snapshot.
	OnListSessionPickerItems SessionPickerItemsFunc
	// SessionPickerNotice preserves already-loaded sessions when a later remote
	// history page fails (Rust #51230's inline "Could not load more sessions").
	SessionPickerNotice string
	// AgentsOverviewGrouping seeds the Command Center grouping from the
	// configured `tui.agents_overview_grouping` value (Rust #50786).
	AgentsOverviewGrouping string
	ShowSessionHeader      bool
	SessionHeaderVersion   string
	// ShowTooltips mirrors Rust's `tui.show_tooltips` preference: when enabled
	// the session header shows a startup tooltip resolved against the current
	// keybindings. A nil value keeps tooltips off, so callers that do not opt in
	// (including tests) render a deterministic header.
	ShowTooltips *bool
	// ShowServerVersionNotice mirrors Rust's
	// `tui.show_server_version_notice` preference (#43698).
	ShowServerVersionNotice *bool
	// FullscreenTranscript seeds the stored `tui.fullscreen_transcript`
	// preference for the `/tui` picker. Nil defaults to enabled.
	FullscreenTranscript *bool
	// CollapseTurnDetails seeds `tui.collapse_turn_details` (Rust #60554): the
	// full-screen transcript summarizes tool calls and collapses completed turns.
	// Nil defaults to disabled.
	CollapseTurnDetails       *bool
	OnSubmit                  SubmitFunc
	OnSubmitRequest           SubmitRequestFunc
	OnPrepareFreshPlan        FreshPlanPrepareFunc
	OnUserShellCommand        UserShellCommandFunc
	OnSteerRequest            SteerRequestFunc
	OnInterrupt               InterruptFunc
	OnInterruptMCPStartup     InterruptFunc
	OnExternalEditor          ExternalEditorFunc
	OnExternalEditorDirectory ExternalEditorDirectoryFunc
	KeymapConfig              *codextui.KeymapConfig
	OnKeymapEdit              KeymapEditFunc
	OnModalResponse           ModalResponseFunc
	// OnAppLinkAction performs the app-link popup's host-side effects (opening
	// the install/sign-in URL). It is called as the effects happen, so the popup
	// can stay open on its confirmation screen (Rust #48015 app link view over
	// AppEvent::OpenUrlInBrowser).
	OnAppLinkAction          func(action AppLinkAction) bubbletea.Cmd
	OnSessionAction          SessionActionFunc
	OnWorkingDirectoryChange WorkingDirectoryChangeFunc
	// OnReloadSettingsForCWD reloads the client-owned TUI preferences for a
	// directory the session is about to change into (Rust
	// session_lifecycle's rebuild_config_for_cwd + local_settings refresh).
	// A nil hook keeps the live preferences.
	OnReloadSettingsForCWD func(cwd string) (SettingsWriteResult, error)
	OnResumeSession        SessionResumeFunc
	// OnUnarchiveThread unarchives a displayed conversation before the TUI
	// resumes it (Rust #61486: `U` in the archived read-only view). A nil hook
	// keeps unarchiving unavailable and reports the failure as a notice.
	OnUnarchiveThread func(threadID string) error
	// OnSwitchBackendSession prepares a picker selection owned by another
	// backend (Rust #58457). Nil keeps such selections unavailable without
	// touching the displayed conversation.
	OnSwitchBackendSession BackendSwitchFunc
	// OnContinueSafetyRecourse forks the blocked turn's chat and prepares the
	// selected safer rewrite there (Rust #57365 AppEvent::ContinueSafetyRecourse).
	// Nil keeps the rewrite in the composer when the host cannot fork.
	OnContinueSafetyRecourse SafetyRecourseContinueFunc
	// OnPromptEdit branches before a transcript prompt selected via backtrack
	// ("Esc Esc to edit previous message") and returns the branched session.
	// A nil hook leaves prompt editing unavailable for this runtime.
	OnPromptEdit   PromptEditFunc
	OnRenameThread ThreadRenameFunc
	OnLogout       LogoutFunc
	OnReadAgents   AgentThreadReaderFunc
	OnSwitchAgent  AgentThreadSwitchFunc
	// OnReconnectThreadApprovals rebuilds the background approval queue after a
	// transport failure. Nil leaves disconnected approvals dropped.
	OnReconnectThreadApprovals ThreadApprovalReconnectFunc
	AgentsOverviewEmbedded     bool
	OnAgentsOverviewRefresh    AgentsOverviewRefreshFunc
	// OnAgentsOverviewSearch searches task history beyond the published rows
	// (Rust #60286). Nil keeps search local to the loaded rows.
	OnAgentsOverviewSearch AgentsOverviewSearchFunc
	// OnAcknowledgeThreadRead marks a focused conversation's observed receipt
	// read. Nil disables automatic read acknowledgement (Rust #58263).
	OnAcknowledgeThreadRead ThreadReadAcknowledgeFunc
	// OnAgentsOverviewUsage reads the selected task's usage estimate for the
	// dashboard details (Rust #44970). Nil disables the token/usage surface.
	OnAgentsOverviewUsage       AgentsOverviewUsageReaderFunc
	OnAgentsOverviewNewSession  AgentsOverviewNewSessionFunc
	OnAgentsOverviewNewWorktree AgentsOverviewNewWorktreeFunc
	OnAgentsOverviewStop        AgentsOverviewStopFunc
	OnAgentsOverviewRename      AgentsOverviewRenameFunc
	OnAgentsOverviewArchive     AgentsOverviewArchiveFunc
	OnAgentsOverviewDelete      AgentsOverviewDeleteFunc
	// OnAgentsOverviewPinnedThreads lists the shared pinned-section tasks and
	// reports whether the server supports shared thread sections (Rust #51500).
	// Nil disables pinning in the dashboard, as does supported=false.
	OnAgentsOverviewPinnedThreads AgentsOverviewPinnedThreadsFunc
	// OnAgentsOverviewTogglePin pins or unpins one task in the shared section
	// (Rust #51500 thread/section/move).
	OnAgentsOverviewTogglePin AgentsOverviewTogglePinFunc
	// OnAgentsOverviewToggleDevicePin persists device-local Cloud task pins.
	OnAgentsOverviewToggleDevicePin AgentsOverviewDevicePinToggleFunc
	// OnAgentsOverviewDevicePins loads the ordered device-local Cloud pins.
	OnAgentsOverviewDevicePins AgentsOverviewDevicePinsFunc
	// OnAgentsOverviewDiscoverDevicePins resolves saved Cloud ids outside the
	// current listing window.
	OnAgentsOverviewDiscoverDevicePins AgentsOverviewDiscoverDevicePinsFunc
	// OnAgentsOverviewPinRequest is the app-server transport for shared task
	// pinning (Rust #51500): "thread/list" for the pinned section and
	// "thread/section/move" to pin or unpin a task. When set, the TUI derives
	// OnAgentsOverviewPinnedThreads and OnAgentsOverviewTogglePin from it, so the
	// host only adapts its client.
	OnAgentsOverviewPinRequest AgentsOverviewPinRequestFunc
	OnClipboardWrite           func(text string) error
	// OnExportTranscript renders the active conversation as Markdown for
	// /export (Rust transcript_export.rs). A nil hook leaves /export
	// unavailable for this runtime.
	OnExportTranscript TranscriptExportFunc
	// OnGenerateRecap runs the temporary structured recap turn for /recap (Rust
	// recap.rs). A nil hook leaves /recap unavailable for this runtime.
	OnGenerateRecap RecapGenerateFunc
	// OnSuggestThreadName runs the temporary structured title turn for the
	// /rename suggestion (Rust #40495). Nil keeps the plain rename prompt.
	OnSuggestThreadName RecapGenerateFunc
	// OnGenerateCloudThreadTitle generates automatic titles through the Cloud
	// backend itself (Rust #61600). When set, automatic titles no longer start a
	// temporary thread, and OnSaveCloudThreadName persists them.
	OnGenerateCloudThreadTitle CloudTitleGenerateFunc
	// OnSaveCloudThreadName persists an automatic Cloud title. Nil falls back to
	// OnRenameThread.
	OnSaveCloudThreadName CloudThreadNameSaveFunc
	// AutoRecap is the configured `tui.auto_recap` value (Rust local_settings).
	// Nil keeps scheduled recaps enabled, matching Rust's config default.
	AutoRecap *bool
	// Recap2026Seen is the persisted tui.recap_2026_seen preference.
	Recap2026Seen bool
	// PromptSuggestions is the configured `tui.prompt_suggestions` value.
	// Nil keeps follow-up suggestions disabled, matching Rust's config default.
	PromptSuggestions *bool
	// MouseScrollSpeed is the configured `tui.mouse_scroll_speed` multiplier for
	// transcript wheel events (Rust #50209, local_settings.rs). Nil uses the
	// default of one row per wheel event; a non-finite or non-positive value
	// falls back to that same default.
	MouseScrollSpeed *float64
	// RightClickPaste is the configured `tui.right_click_paste` value (#48118):
	// `auto` (the Windows/Linux default), `on` (also macOS) or `off`. An empty
	// value or an unknown spelling resolves to `auto`.
	RightClickPaste string
	// CopyOnSelect is the configured `tui.copy_on_select` value.
	CopyOnSelect string
	// CopyOnSelectClearSelection is `tui.copy_on_select_clear_selection`.
	CopyOnSelectClearSelection bool
	// StartInVimMode is the configured `tui.vim_mode_default` value.
	StartInVimMode bool
	// ResumeCWD is the configured `tui.resume_cwd` mode.
	ResumeCWD string
	// RemoteCWDOverride is the explicit `--cd` for a remote workspace.
	RemoteCWDOverride string
	// ExplicitCWDOverride is the explicit `--cd` for a local session.
	ExplicitCWDOverride string
	// OnClipboardRead, when set, supplies clipboard text for the fullscreen
	// right-click paste fallback (#48118). Nil reads the system clipboard.
	OnClipboardRead func() (string, error)
	// OnClipboardForward writes a copy through OSC 52 to the attached terminal
	// (Rust #52557). Nil uses the controlling TTY or stdout.
	OnClipboardForward func(text string, tmux bool) error
	// ClipboardEnvironment overrides HERDR_ENV/SSH/TMUX/WSL detection. Nil
	// reads the process environment at copy time.
	ClipboardEnvironment *codextui.ClipboardEnvironment
	// ShowRawReasoning is the configured `show_raw_agent_reasoning` value
	// (Rust config default false). It selects the raw chain-of-thought variant
	// of a reasoning block, mirroring RawReasoningVisibility::Visible.
	ShowRawReasoning bool
	// OnUpdateDaybreak persists the thread preference toggled by /daybreak and
	// the refusal picker. A nil hook keeps the change session-only.
	OnUpdateDaybreak DaybreakUpdateFunc
	// OnLoadTranscriptPreview lazily loads a session's newest transcript lines
	// for the resume picker's expanded rows (Rust
	// resume_picker_transcript_preview.rs). Nil leaves expanded rows without a
	// conversation preview.
	OnLoadTranscriptPreview TranscriptPreviewFunc
	// LoadOlderHistory fetches the page of transcript messages before cursor
	// (Rust app/history_pagination.rs). Nil leaves the transcript unbudgeted.
	LoadOlderHistory OlderHistoryLoadFunc
	// OnReadSessionTranscript loads a session's full transcript for the resume
	// picker's ctrl+t overlay (Rust PickerLoadRequest::Transcript). Nil leaves
	// the overlay showing a failure notice.
	OnReadSessionTranscript SessionTranscriptFunc
	// OnAcknowledgeSessionRead marks the picker transcript's observed receipt
	// read and returns the resulting state (Rust #58264). Nil leaves unread
	// dots until the next backend listing.
	OnAcknowledgeSessionRead SessionReadAcknowledgeFunc
	// OnAnalyticsChats lists recent local roots for the analytics Top chats
	// section (Rust #45765). Nil leaves the section unavailable, as it does for
	// runtimes without a thread source.
	OnAnalyticsChats analytics.AnalyticsChatLister
	// OnAnalyticsTaskThreads lists the descendants of one local root, including
	// archived pages, for the consumer Top chats table (Rust #45768). Nil leaves
	// the consumer ranking unavailable.
	OnAnalyticsTaskThreads analytics.AnalyticsTaskDescendantLister
	// OnVoiceConversationStart starts a local voice session. A nil hook leaves
	// /voice unavailable for this runtime.
	OnVoiceConversationStart func(threadID string, attemptID uint64) bubbletea.Cmd
	// VoiceLockDetector overrides the platform session lock detector; tests
	// inject one and nil uses sessionlock.SystemDetector (Rust #59330).
	VoiceLockDetector sessionlock.Detector
	// OnVoiceNotifications streams realtime voice notifications for the local
	// helper session. The router that owns the session must outlive the start
	// request, so a nil hook would leave the session stuck in connecting.
	OnVoiceNotifications func() <-chan VoiceNotificationMsg
	// OnVoiceApplyAnswer hands a remote answer to the local helper.
	OnVoiceApplyAnswer func(threadID string, attemptID uint64, answer string) bubbletea.Cmd
	// OnVoiceCloseHelper closes and reaps the local helper.
	// notifyServer asks the app-server to end the voice session; a caller that
	// already lost the shared connection passes false. The returned error is the
	// stop request's outcome, which the TUI classifies as app_server_request.
	OnVoiceCloseHelper func(notifyServer bool) error
	// OnVoiceSetMicrophoneMuted applies the microphone state to the helper.
	OnVoiceSetMicrophoneMuted func(muted bool) error
	// OnVoicePeaks samples and clears the helper's audio levels.
	OnVoicePeaks func() (uint16, uint16)
	// OnVoiceSettings fetches the supported voices and the saved preference.
	OnVoiceSettings func() bubbletea.Cmd
	// OnVoiceSaveVoice persists a voice preference.
	OnVoiceSaveVoice func(voice string) bubbletea.Cmd
	// OnVoiceListDevices enumerates the local audio devices for one direction
	// through the voice helper (Rust #49437 App::list_realtime_devices).
	OnVoiceListDevices func(kind voicehost.AudioDeviceKind) bubbletea.Cmd
	// OnVoiceSaveDevice persists audio.microphone / audio.speaker on the TUI's
	// machine (Rust #49437 App::persist_realtime_device).
	OnVoiceSaveDevice func(kind voicehost.AudioDeviceKind, name *string) bubbletea.Cmd
	// OnVoiceSaveInputChannel persists audio.microphone_channel (Rust #49836
	// App::persist_realtime_input_channel).
	OnVoiceSaveInputChannel func(channel *chatwidget.MicrophoneChannels) bubbletea.Cmd
	// OnVoiceAppendSpeech speaks a delegated answer into the realtime session.
	OnVoiceAppendSpeech func(itemID string, text string) bubbletea.Cmd
	// OnClipboardWriteRich, when set, receives the rendered HTML fragment plus
	// the plain Markdown for whole-response copies so rich-text destinations
	// keep formatting (Rust #42847). Code/blockquote copies stay plain.
	OnClipboardWriteRich func(html string, text string) error
	OnReadTokenActivity  TokenActivityReaderFunc
	// OnReadPlanHistory reads seven days of consumer allowance history for
	// /usage plan (Rust #45766/#68950). It is always available.
	OnReadPlanHistory             func() (*analytics.Report, error)
	OnReadRateLimitResetCredits   RateLimitResetCreditsReaderFunc
	OnConsumeRateLimitResetCredit RateLimitResetCreditConsumerFunc
	OnReadRateLimits              RateLimitsReaderFunc
	OnReadRateLimitSnapshots      RateLimitSnapshotsReaderFunc
	// OnReadThreadUsage reads the active thread's billing estimate for /status
	// (Rust #44970). Nil keeps the thread-usage surface disabled.
	OnReadThreadUsage ThreadUsageReaderFunc
	// OnResolveStatuslineProvider resolves the saved `tui.status_line_provider`
	// MCP tool for one displayed thread and working directory (Rust #61979
	// ResolvedStatuslineProvider::lookup). A nil hook leaves the built-in status
	// line in place.
	OnResolveStatuslineProvider func(ctx context.Context, request StatuslineProviderReadRequest) (StatuslineProvider, error)
	// OnReadStatuslineProvider renders the resolved provider's advertised
	// resource with the displayed thread's statusline snapshot. A nil hook keeps
	// the built-in status line in place.
	OnReadStatuslineProvider func(ctx context.Context, request StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error)
	// OnDiscoverStatuslineProviders probes MCP servers for the /statusline
	// provider picker (Rust #61988 refresh_statusline_providers). Nil keeps the
	// picker rows limited to the saved provider and the default status line.
	OnDiscoverStatuslineProviders StatuslineProviderDiscoveryFunc
	// OnReadBackendBanner reads and validates the backend-owned inline banner
	// plus the ordinary-usage recovery inputs (Rust backend_banners). Nil leaves
	// the banner surface unused.
	OnReadBackendBanner func() (BackendBannerRead, error)
	// OnReadSecuritySetup reads the optional account-security reminder for the
	// verified local ChatGPT identity (Rust #49715). Nil disables the surface.
	OnReadSecuritySetup func() (string, *SecuritySetupNotice, error)
	// OnReadGatewayOrganizationNotice reads the enrolled gateway's announcement
	// and local dismissal state (Rust #68916). Nil disables this surface.
	OnReadGatewayOrganizationNotice func() (*codextui.GetWorkspaceMessagesResponse, error)
	// OnDismissGatewayOrganizationNotice saves an explicit local dismissal via
	// app-server. It is not called when a turn or other UI dismisses a banner.
	OnDismissGatewayOrganizationNotice func(scopeID string, messageID string) error
	// OnBackendBannerAction dispatches a selected CTA by backend order. The app
	// resolves the action (open URL / credits nudge / reset credits).
	OnBackendBannerAction func(action BackendBannerAction) bubbletea.Cmd
	// RequiresOpenAIAuth is the session provider's requires_openai_auth
	// capability (Rust ChatWidget::requires_openai_auth). Nil derives it from
	// the session provider (implicit/OpenAI => true).
	RequiresOpenAIAuth   *bool
	OnWriteTerminalTitle TerminalTitleWriterFunc
	// OnClearTerminal writes the terminal clear sequence used by `/clear`.
	// It defaults to printing directly to the terminal output.
	OnClearTerminal TerminalTitleWriterFunc
	// OnWriteProgramStatus writes the OSC 7501/21337 lifecycle sequence
	// (Rust #54114). Defaults to printing it to the terminal output.
	OnWriteProgramStatus TerminalTitleWriterFunc
	OnPostNotification   NotificationPostFunc
	// DiffPermissionProfileAllowed lets `/diff` carry the session permission
	// profile. The host clears it when launch flags defined permissions the
	// command/exec boundary cannot replay (Rust #63400 diff_permission_profile).
	DiffPermissionProfileAllowed bool
	OnReadGitDiff                GitDiffReaderFunc
	// OnReadStatusLineGitSummary resolves branch stats and optional PR metadata
	// through the workspace command boundary (Rust #65607).
	OnReadStatusLineGitSummary StatusLineGitSummaryReaderFunc
	OnStopBackgroundTerminals  StopBackgroundTerminalsFunc
	// OnListBackgroundTerminals reads the displayed thread's live background
	// terminals after history replay (Rust #59319 RestoreBackgroundTerminals).
	OnListBackgroundTerminals ListBackgroundTerminalsFunc
	LocalDaemonSession        bool
	// DaemonCLIExecutable is the launching Codex CLI's executable path, which
	// the /daemon menu uses to manage the local background server
	// (Rust TuiCli::daemon_cli_executable).
	DaemonCLIExecutable string
	// DaemonCLIVersion is that CLI's own version, shown in the "Use this CLI
	// build" confirmation (Rust's package manifest version fallback).
	DaemonCLIVersion string
	// DaemonCLIPackage reports whether that CLI has a complete local package, so
	// its build can be copied into the daemon's releases directory.
	DaemonCLIPackage bool
	// DaemonManaged reports whether Codex verified that it manages the local
	// background server and can restart it.
	DaemonManaged bool
	// DaemonUpdatesBlockedReason carries managed policy's daemon update error
	// (Rust #62690). When set the /daemon menu offers no update actions.
	DaemonUpdatesBlockedReason string
	// DaemonVersion is the running local daemon's app-server version, when known.
	DaemonVersion string
	// RemoteControlRun performs `/rc` operations against the verified local
	// background server. A nil runner leaves the menu unavailable, which is
	// what Rust shows when it cannot verify that daemon (Rust
	// remote_control::verified_daemon_session).
	RemoteControlRun RemoteControlRunFunc
	// ServerAddress and ServerVersion feed the /status "Server" row
	// (Rust #46905). ServerAddress is already sanitized for display; for a
	// local daemon the row says "Local background server" instead.
	ServerAddress string
	ServerVersion string
	// RemoteAppServer reports an explicit remote app server, whose daemon cannot
	// be managed from this host.
	RemoteAppServer bool
	// LocalSession reports that the session's workspace and executors are
	// local, so agents-overview project grouping may expand across linked
	// worktrees (Rust #43279).
	LocalSession bool
	// AnimationsEnabled is the effective `tui.animations` value: the configured
	// preference combined with the host motion preference (Rust #44666). Nil
	// defaults to enabled.
	AnimationsEnabled *bool
	// Effects carries the per-effect preferences (Rust `TuiEffects`), each
	// subordinate to AnimationsEnabled. Nil defaults to every effect enabled.
	Effects *EffectsSettings
	// StatusLineUseColors is the configured `tui.status_line_use_colors` value
	// (Rust #44857). Nil defaults to enabled.
	StatusLineUseColors *bool
	// QuickDials carries the configured `tui.presets` entries (Rust #54379),
	// keyed by a single digit from 0 to 9.
	QuickDials map[string]config.TUIPreset
	// PresetSetReadOnly / PresetClearReadOnly carry config-layer ownership.
	PresetSetReadOnly   map[string]bool
	PresetClearReadOnly map[string]bool
	// QuestionEscBack is the configured `tui.question_esc_back` value (Rust
	// #42889): Escape returns from an async question to the composer while
	// preserving the answer draft. Nil defaults to enabled.
	QuestionEscBack *bool
	// Managed worktree support (Rust #43120/#43286). WorktreesEnabled and
	// LocalWorktreeOperations gate the `/worktree` command;
	// WorktreeRepositoryAvailable overrides the Git-repository check;
	// OnWorktreeOwnerLookup resolves a worktree owner thread summary;
	// OnStartManagedWorktree creates the checkout and returns the attached
	// session; OnManagedWorktreeChanged refreshes session discovery after a
	// deletion.
	WorktreesEnabled            bool
	LocalWorktreeOperations     bool
	WorktreeSettings            worktree.WorktreeSettings
	WorktreeRepositoryAvailable func(cwd string) bool
	OnWorktreeOwnerLookup       func(threadID string) (codextui.WorktreeOwnerLookup, bool)
	OnStartManagedWorktree      StartManagedWorktreeFunc
	OnManagedWorktreeChanged    func()
	// OnListPermissionProfiles discovers the connected app server's named
	// permission profiles for the /permissions picker (Rust #43340). The boolean
	// reports the server's explicit-profile mode: false means the server has no
	// configured permission profiles, so the picker falls back to its local
	// built-in presets. Nil keeps the picker on local presets only.
	OnListPermissionProfiles func() ([]chatwidget.CustomPermissionProfile, bool, error)
	// OnListModelProviders browses the connected app server's provider catalog
	// (Rust #59541 app::provider).
	OnListModelProviders ModelProviderListFunc
	// OnWriteModelProviderConfig persists provider edits through the connected
	// app server's modelProvider/config/write method.
	OnWriteModelProviderConfig ModelProviderConfigWriteFunc
	// OnSetModelProviderDefault persists the new-chat provider through the
	// dedicated modelProvider/default/set method (Rust #61438). Nil falls back to
	// the generic configuration write path, which older servers still accept.
	OnSetModelProviderDefault ModelProviderDefaultSetFunc
	// ModelProviderClientOverride pins the provider selected by this client's
	// launch settings. While set, the server's new-chat default is read-only.
	ModelProviderClientOverride string
	// SidebarWidthPercent is the saved `tui.sidebar_width_percent` value for
	// the side-by-side conversation layout (Rust #59595); 0 uses the default.
	SidebarWidthPercent int
	// MaxConversationWidth is the saved `tui.max_conversation_width` value
	// (Rust #65216): the widest the transcript and prompt box may paint. 0
	// uses the available width.
	MaxConversationWidth int
	// OnListCollaborationModes discovers the connected app server's
	// collaborationMode/list catalog at startup and reconnect (Rust #42401,
	// ModelCatalog::with_collaboration_modes). Nil keeps the builtin presets; a
	// failing or unsupported discovery installs an empty catalog, exactly like an
	// app server without collaboration-mode support.
	OnListCollaborationModes CollaborationModeLister
	// OnUpdateThreadPermissions asks the connected app server to adopt a
	// permission selection for the thread (Rust #43340/#46008;
	// thread/settings/update). Built-in presets are routed through the server
	// too so the confirmed settings stay authoritative.
	OnUpdateThreadPermissions func(threadID string, selection PermissionSelection) error
	// TerminalSize overrides the terminal-size probe used by the tmux resize
	// monitor (Rust #43603); nil uses the process terminal.
	TerminalSize      func() (int, int, error)
	OnReadDebugConfig DebugConfigReaderFunc
	OnReadGoal        GoalReaderFunc
	OnSetGoal         GoalSetterFunc
	OnClearGoal       GoalClearerFunc
	// OnEnsureThread starts the session thread for a command that needs a
	// thread id before the first turn (see EnsureThreadFunc). Nil leaves the
	// command waiting for the thread that its own submission starts.
	OnEnsureThread EnsureThreadFunc
	// StartupThreadID identifies an eagerly-created launch thread that is safe
	// to unload if the user immediately opens another task. A remote lazy
	// startup leaves this empty and records its first thread.started event.
	StartupThreadID           string
	OnReleaseStartupThread    StartupThreadReleaseFunc
	OnGoalEditText            GoalEditTextFunc
	OnGoalDraftMaterialize    GoalDraftMaterializeFunc
	OnGoalContinuation        GoalContinuationFunc
	OnWriteSettings           SettingsWriteFunc
	OnUpdateCollaborationMode CollaborationModeUpdateFunc
	OnWriteMemorySettings     MemorySettingsWriteFunc
	OnResetMemories           MemoryResetFunc
	OnSubmitFeedback          FeedbackSubmitFunc
	// OnSaveFeedback writes a local diagnostic ZIP for the report editor's
	// Ctrl+S action (Rust #60542). Nil keeps local saves unavailable.
	OnSaveFeedback             FeedbackSaveFunc
	OnReadIDEContext           IDEContextReaderFunc
	OnApproveAutoReviewDenial  AutoReviewDenialApproveFunc
	OnStartWindowsSandboxSetup WindowsSandboxSetupFunc
	// WindowsSandboxLevel is the startup sandbox level resolved from the
	// effective config, so the slash popup can advertise
	// /setup-default-sandbox before the first app-server state refresh.
	WindowsSandboxLevel chatwidget.WindowsSandboxLevel
	// OnReadWindowsSandboxState refreshes the app-server-owned Windows sandbox
	// level and requirements for a working directory (Rust #45821).
	OnReadWindowsSandboxState   WindowsSandboxStateReaderFunc
	WindowsSandboxStartupPrompt *WindowsSandboxStartupPrompt
	OnOpenDesktopThread         DesktopThreadOpenFunc
	OnDetectExternalAgent       ExternalAgentDetectFunc
	OnImportExternalAgent       ExternalAgentImportFunc
	OnReadRolloutPath           RolloutPathReaderFunc
	OnReadHooks                 HooksListReaderFunc
	OnWriteHookConfig           HookConfigWriteFunc
	OnReadPlugins               PluginListReaderFunc
	OnReadPlugin                PluginReadFunc
	OnInstallPlugin             PluginInstallFunc
	OnUninstallPlugin           PluginUninstallFunc
	OnWritePluginEnabled        PluginEnabledWriteFunc
	OnAddMarketplace            MarketplaceAddFunc
	OnRemoveMarketplace         MarketplaceRemoveFunc
	OnUpgradeMarketplace        MarketplaceUpgradeFunc
	OnOpenPluginURL             PluginOpenURLFunc
	// OnOpenURL opens a rendered terminal hyperlink from an app-owned row,
	// used by Ctrl-click composer-gap tips (Rust #46931).
	OnOpenURL func(string) error
	// OnOpenTranscriptFile hands a typed local transcript file link to the
	// desktop. A failure falls back to the sidebar reader when the click is
	// still current (Rust #68987).
	OnOpenTranscriptFile func(TranscriptFileOpenRequest) error
	// OnPrimarySelectionWrite publishes copy-on-select text to X11 PRIMARY
	// (Rust #49112/#53753).
	OnPrimarySelectionWrite func(string) error
	// OnPrimarySelectionRead supplies middle-click paste text from PRIMARY.
	OnPrimarySelectionRead func() (string, error)
	// OnPrimarySelectionRelease releases/clears PRIMARY ownership on focus loss.
	OnPrimarySelectionRelease func() error
	// StartupAnnouncement is the host-supplied announcement tip preferred in
	// the fullscreen composer gap until the first user turn (Rust #46931).
	StartupAnnouncement *string
	// OnFetchStartupAnnouncement loads the announcement asynchronously so the
	// first frame is never delayed by network I/O (Rust #46931 prewarmed cache).
	OnFetchStartupAnnouncement func() (string, bool)
	PluginUserMarketplaces     map[string]bool
	PluginGitMarketplaces      map[string]bool
	OnReadSkills               SkillsListReaderFunc
	OnWriteSkillEnabled        SkillEnabledWriteFunc
	OnFuzzyFileSearch          FuzzyFileSearchReaderFunc
	OnSearchTasks              TaskMentionSearchFunc
	// OnReadExperimentalFeatures reads the app server's experimentalFeature/list
	// catalog for the /experimental popup (Rust experimental_features::fetch).
	OnReadExperimentalFeatures ExperimentalFeaturesReaderFunc
	// OnTaskToolsAvailable reports whether a thread persisted the task-tool
	// capability from an earlier process (Rust
	// AppServerSession::task_tools_available capability directory).
	OnTaskToolsAvailable  func(threadID string) bool
	OnReadApps            AppListReaderFunc
	OnStartReview         ReviewStartFunc
	OnStartReviewCommand  ReviewStartCommandFunc
	OnStartCompactCommand CompactStartCommandFunc
	// OnSafetyBufferingRetry, when set, stops the current attempt and retries
	// it with the server-selected faster model after user confirmation (Rust
	// #42380). prompt is the last user message that triggered the buffered
	// turn so the host can re-submit it on the retried thread.
	OnSafetyBufferingRetry func(threadID, turnID, model, prompt string, daybreakPaused bool) bubbletea.Cmd
	OnStartSide            SideStartFunc
	OnCloseSide            SideCloseFunc
	// OnListSideChats discovers the saved side chats for the chooser; nil keeps
	// the chooser on its retained tabs only.
	OnListSideChats SideChatListFunc
	// OnReadSideChatPrompts reads the latest user prompts for the visible rows.
	OnReadSideChatPrompts SideChatPromptFunc
	// OnSidebarFiles snapshots the chooser's file inventory; nil leaves the
	// Files group empty.
	OnSidebarFiles SidebarFilesFunc
	// OnSidebarDocument loads a file preview for a chooser row; nil leaves file
	// rows inert.
	OnSidebarDocument SidebarDocumentFunc
	// OnSidebarDocumentStat reports a preview's change stamp so the pane can
	// refresh an edited file (Rust #62583 watch.rs). Nil stats the local path.
	OnSidebarDocumentStat func(path string) (string, error)
	// OnSidebarDocumentNeedsConfirmation reports whether a preview the model
	// asked to show must wait for the user's confirmation first, because the
	// backend has no in-process permissions reader (Rust #63184
	// State::AwaitingOpen). Nil opens model requests directly.
	OnSidebarDocumentNeedsConfirmation func(request SidebarDocumentRequest) bool
	// OnOpenSideChat attaches a saved side chat that is not retained in memory.
	OnOpenSideChat       SideOpenFunc
	OnReadReviewBranches ReviewBranchesReaderFunc
	OnReadReviewCommits  ReviewCommitsReaderFunc

	HasChatGPTAccount              bool
	ChatGPTPlanType                string
	AvailableRateLimitResetCredits *int64
	StatusLineItems                []string
	TerminalTitleItems             []string
	StatusLineProvider             *config.StatusLineProviderSelection
	Notifications                  *chatwidget.NotificationsSetting
	NotificationMethod             codextui.NotificationMethod
	NotificationCondition          codextui.NotificationCondition
	PermissionRequirements         *chatwidget.PermissionRequirements
	BackgroundProcesses            []historycell.UnifiedExecProcessDetails
	MCPServers                     []historycell.McpServerStatus
	OnReadMCPInventory             func(detail bool) ([]historycell.McpServerStatus, error)
	OnStartMCPLogin                func(name, environmentID, threadID string) (MCPLoginStart, error)
	OnListModels                   func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, error)
	// OnListModelsScoped is OnListModels plus whether the server could scope the
	// list to the provider (Rust #63553's unscoped fallback).
	OnListModelsScoped ModelListScopedFunc
	// DefaultModelProvider names the configured provider a new thread uses. A
	// model picked on another provider applies to the current session only
	// (Rust #63553). Empty disables that distinction.
	DefaultModelProvider string
	// StartupConfigWarnings carries the requirement-driven config warnings known
	// at startup so they coalesce into the startup warnings entry (Rust
	// config.startup_warnings -> ConfigWarning notifications).
	StartupConfigWarnings []string
	InitialMessages       <-chan bubbletea.Msg
	InitialHistoryCells   []historycell.HistoryCell
	FeatureSettings       map[string]bool
	// StatuslineFeatureEnabled overrides where this launch's custom status line
	// gate comes from (Rust #62387 startup::statusline_enabled). A caller that
	// read the connected app server's effective configuration sets it so a failed
	// read leaves the gate off instead of falling back to the TUI's own
	// configuration; nil derives the gate from FeatureSettings.
	StatuslineFeatureEnabled *bool
	// MultiAgentV2MaxConcurrentThreads feeds the Ultra reasoning concurrency
	// warning in the session-only model picker (Rust #45831).
	MultiAgentV2MaxConcurrentThreads int
	UseMemories                      *bool
	GenerateMemories                 *bool
	FeedbackEnabled                  *bool
	DisablePasteBurst                bool
	// WindowsTerminalMappedInput enables decoding of Windows Terminal's
	// single-key Shift+Enter sequence.
	WindowsTerminalMappedInput bool
	// DaybreakDefault seeds a new thread's Daybreak preference (Rust
	// `params.daybreak_enabled = config.daybreak_enabled && !ephemeral`,
	// #49861). The live value is still gated by the cli_daybreak feature.
	DaybreakDefault bool
	// ReasoningSummary / ReasoningSummaryAvailable seed the /config picker
	// with the connected app server's effective `model_reasoning_summary`
	// (Rust #62905 config_panel_reasoning_summary).
	ReasoningSummary          string
	ReasoningSummaryAvailable bool
	Personality               chatwidget.Personality
	HideRateLimitModelNudge   *bool
	TUITheme                  string
	TUIPet                    string
	CodexHome                 string
	// HistoryPersistence is the resolved `history.persistence` value
	// (`save-all`/`none`). Empty keeps Rust's default of persisting history.
	HistoryPersistence string
	PetEnv             map[string]string
	PetFetch           pets.AssetFetchFunc
	TUIThemeStyles     *styles.Styles
}

// terminalFileLinkHostOverride lets tests pin terminal capability decisions.
var terminalFileLinkHostOverride func() (codextui.FileLinkHost, bool)

type Model struct {
	// ThreadViews groups the selected conversation's widget presentation:
	// transcript viewport/scrollback, follow/selection state, backtrack state,
	// recap accounting, and skill warnings share one lifetime with its retained
	// history (Rust #65785). Embedding keeps the existing promoted field names.
	ThreadViews

	State *codextui.State

	// backendID is the logical backend every session selection is stamped
	// with (Rust #54681). It survives connection replacement: picker targets
	// from another backend are rejected before resume/fork/unarchive.
	backendID codextui.BackendID
	// cloudBackends records which logical backends host Cloud conversations.
	// Connection loss must not clear it: labels keep their marker after a
	// disconnect (Rust #61742 BackendRegistry::cloud_backends).
	cloudBackends map[codextui.BackendID]bool
	// serverOwnedSettings is true for native Cloud conversations whose speed is
	// conversation-scoped rather than persisted as a user default (Rust #61178).
	serverOwnedSettings bool
	// cloudDocuments marks native Cloud conversations so sandbox: links and
	// previews use the Cloud document policy.
	cloudDocuments bool
	// threadBackend records which backend serves each thread this model has
	// displayed (Rust #58457 thread ownership tracking). Recorded ownership wins
	// over a picker row's stale listing stamp, so an adopted session does not
	// switch again on the next selection.
	threadBackend map[string]codextui.BackendID
	// pendingBackendRequests parks server requests that belong to a backend
	// other than the displayed one (Rust #58457 pending_requests). They replay
	// once that backend is displayed and are dropped when resolved or when the
	// connection goes away. Notifications, including realtime voice events, are
	// never parked.
	pendingBackendRequests []pendingBackendRequest

	// Terminal-size observations (Rust #53859): the launch context captured at
	// startup, the eligibility inputs, and the resize settle state.
	terminalSizeContext          map[string]string
	terminalSizeExporter         config.OtelExporterKind
	terminalSizeAnalyticsEnabled *bool
	statuslineMetrics            *StatuslineMetrics
	terminalSizeReader           func() (int, int)
	terminalSizeSettleDelay      time.Duration
	terminalSizeRecorder         func(context map[string]string, analyticsEnabled bool, reason string, width int, height int)
	terminalSizeLastTurnID       string
	terminalSizeSettledColumns   string
	terminalSizeSettledRows      string
	terminalSizeLastWidth        int
	terminalSizeLastHeight       int
	terminalSizeInitialized      bool
	terminalSizePending          *terminalSizePendingSettle
	terminalSizeGeneration       uint64
	terminalSizeScheduled        uint64

	// Styles is the centralized theme configuration.
	Styles styles.Styles

	// Sub-components (new architecture — being incrementally adopted).
	// Transcript is promoted from ThreadViews above.
	Composer  ComposerComponent
	StatusBar StatusBarComponent

	// VoiceConversation is the local voice session state owned by this model.
	VoiceConversation chatwidget.VoiceConversationState
	// onVoiceConversationStart starts a voice session when the runtime layer has
	// wired a packaged helper to this model.
	onVoiceConversationStart func(threadID string, attemptID uint64) bubbletea.Cmd
	// voiceLockDetector observes the desktop session lock for the active call
	// (Rust #59330). Nil uses the platform detector.
	voiceLockDetector sessionlock.Detector
	voiceLockStop     chan struct{}
	// onVoiceNotifications delivers realtime notifications from the session's
	// persistent runtime router.
	onVoiceNotifications func() <-chan VoiceNotificationMsg
	// onVoiceApplyAnswer hands a remote answer to the local helper.
	onVoiceApplyAnswer func(threadID string, attemptID uint64, answer string) bubbletea.Cmd
	// onVoiceCloseHelper closes and reaps the local helper.
	onVoiceCloseHelper func(notifyServer bool) error
	// onVoiceSetMicrophoneMuted applies the microphone state to the helper.
	onVoiceSetMicrophoneMuted func(muted bool) error
	// onVoicePeaks samples and clears the helper's audio levels.
	onVoicePeaks func() (uint16, uint16)
	// onVoiceSettings fetches the supported voices and the saved preference.
	onVoiceSettings func() bubbletea.Cmd
	// onVoiceSaveVoice persists a voice preference.
	onVoiceSaveVoice func(voice string) bubbletea.Cmd
	// onVoiceListDevices enumerates the local audio devices for one direction.
	onVoiceListDevices func(kind voicehost.AudioDeviceKind) bubbletea.Cmd
	// onVoiceSaveDevice persists audio.microphone / audio.speaker.
	onVoiceSaveDevice func(kind voicehost.AudioDeviceKind, name *string) bubbletea.Cmd
	// onVoiceSaveInputChannel persists audio.microphone_channel.
	onVoiceSaveInputChannel func(channel *chatwidget.MicrophoneChannels) bubbletea.Cmd
	// onVoiceAppendSpeech speaks a delegated answer into the conversation.
	onVoiceAppendSpeech func(itemID string, text string) bubbletea.Cmd
	// voicePreference is the voice the user last selected.
	voicePreference string
	// voiceChoices is the server voice catalog behind the "Choose a voice" row
	// (Rust #49437).
	voiceChoices []string
	voiceNames   map[string]string
	// voiceAudio is the machine-local device preference set shown by the voice
	// settings hierarchy (Rust #49437 LocalSettings::audio).
	voiceAudio chatwidget.VoiceAudioPreferences
	// voiceDeviceKind and voiceDevices hold the helper listing behind the open
	// device picker (Rust #49437 RealtimeDevicesListed).
	voiceDeviceKind voicehost.AudioDeviceKind
	voiceDevices    []voicehost.AudioDevice
	// renderedVoiceTranscripts tracks captions already written to the
	// transcript, so a re-render cannot duplicate them.
	renderedVoiceTranscripts map[chatwidget.VoiceTranscriptRecord]bool
	// retainedVoiceCaptions keeps completed captions per thread so a thread
	// switch can restore them before later typed turns (Rust #44749).
	retainedVoiceCaptions map[string][]retainedVoiceCaption
	// liveVoiceTranscript renders the caption that is still streaming with the
	// split-flap board (Rust #43656 live_transcript_cell).
	liveVoiceTranscript liveVoiceTranscriptState
	// voiceAttemptCounter identifies each local startup attempt so late async
	// results can be discarded.
	voiceAttemptCounter uint64
	// audioMeterHistory holds recent microphone/speaker intensities for the
	// voice strip, newest last.
	audioMeterHistory []voiceMeterSample
	// speakerActiveUntil keeps the "speaking" activity visible after silence.
	speakerActiveUntil time.Time
	// voiceStripStartedAt anchors the strip's connecting spinner.
	voiceStripStartedAt time.Time
	// voiceStripActivity is the last rendered activity label.
	voiceStripActivity string
	// realtimeHelperAttached reports whether the local helper is running, which
	// the strip treats as live capture while the session is still starting.
	realtimeHelperAttached bool

	// Animation
	animEngine *anim.Engine
	// statusProjectRootCache mirrors Rust ChatWidget::status_line_project_root_name_cache:
	// the status line renders on every frame, so the repository root is resolved
	// once per working directory instead of probing ancestor directories per draw.
	statusProjectRootCache *cachedStatusProjectRoot
	// frames is the Rust FrameRequester equivalent. It coalesces animation frame
	// requests and notifies the Program, so an idle UI draws nothing.
	frames frameRequester

	// Overlay stack (new architecture)
	overlays *overlay.Overlay

	composer textarea.Model
	// composerScroll/composerManual track owned-screen wheel browsing without
	// moving the caret (Rust #50109). composerTopRow is the zero-based screen
	// row where the composer section starts, and composerRows includes its
	// painted border.
	composerScroll int
	composerManual bool
	composerTopRow int
	composerRows   int
	// composerImageTiles/composerImageOverlays carry the draft thumbnail strip
	// (Rust #58261): the text cells reserved by the last View and the rasters
	// the graphics runtime paints over them.
	composerImageTiles    []composerThumbnail
	composerImageOverlays []transcriptImageOverlay
	composerImageCache    map[string]composerTileCacheEntry
	// composerContentRowsCache memoizes the composer wrap pass. A frame asks
	// for the prompt height several times (layout, reserved rows, scroll,
	// selection), and each pass is linear in the draft.
	composerContentRowsCache composerRowsCache
	composerLastValue        string
	composerLastCursor       int
	// composerSelection tracks mouse-selected editable text; composerTextTopRow
	// and composerTextLeft locate its painted textarea inside the frame.
	composerSelection composerTextSelection
	// composerRightClickCopy marks the pending clipboard write as a right-click
	// copy, which collapses the selection only after the write succeeds.
	composerRightClickCopy bool
	composerTextTopRow     int
	composerTextLeft       int
	composerPromptWidth    int
	// composerCaretX/composerCaretRow place the terminal's own bar cursor over
	// the draft. Rust paints no block cell into the composer text, so the
	// caret must be a real cursor rather than a reverse-video character.
	composerCaretX       int
	composerCaretRow     int
	composerCaretVisible bool
	composerLinkValue    string
	composerLinkCache    []composerHyperlink
	composerLinkValid    bool
	// composerSparkle is the one-shot Astra starfield state (Rust #46096).
	sparkle              composerSparkleState
	sparkleObservedModel string
	// welcomeBlossom is the settled fullscreen welcome animation (Rust #48513).
	welcomeBlossom welcomeBlossomState
	// suppressWelcomeBlossom hides the empty-state animation while a centered
	// dialog renders its retained backdrop.
	suppressWelcomeBlossom bool
	// renderedSelection owns mouse selection over painted status/footer rows
	// (Rust #52270); transcript selection stays terminal-owned.
	renderedSelection renderedSelectionState
	// composerPrefix holds the leading `!`/`/` marker that is rendered as the
	// prompt instead of living in the editable text (#54742).
	composerPrefix composerPrefix
	// windowsKeySequence buffers the seven-key Shift+Enter sequence emitted by
	// Windows Terminal before deciding whether to replay it or insert a newline.
	windowsKeySequence           []keymsg.KeyMsg
	windowsKeySequenceGeneration uint64
	windowsTerminalMappedInput   bool
	// activationKeyGuard mirrors Rust's view-transition key guard: the key that
	// caused a view transition is swallowed until release or a bounded window
	// lapses. activationKey is the most recent key event the guard can arm with.
	activationKeyGuard     *activationKeyGuard
	activationKey          keymsg.KeyMsg
	activationKeyAt        time.Time
	activationKeyAvailable bool
	// baseCommandCopy carries Rust's per-event BaseCommandCopy decision (#71421)
	// from layout resolution to selection surfaces. It is transient for the
	// duration of one Update and reset afterwards.
	baseCommandCopy BaseCommandCopy
	// keyUpdate is true while the message being handled is a key press, so view
	// transitions can tell key activations from mouse or async ones.
	keyUpdate bool
	// mouseScrollSpeed seeds transcript overlays created later; it always holds
	// the resolved (default-or-configured) multiplier.
	mouseScrollSpeed float64
	// mouseCapturePolicy is the requested terminal mouse policy for the active
	// surface (Rust #57284 MouseCapture).
	mouseCapturePolicy mouseCapturePolicy
	// mouseCaptureActive records the state last sent to the terminal so policy
	// changes emit exactly one enable/disable command.
	mouseCaptureActive bool
	// overlayMouseCapture is the policy an open overlay requests.
	overlayMouseCapture mouseCapturePolicy
	// threadTransitionGuardUntil consumes Enter/Escape buffered across a prompt
	// rewind or a locked/agents-overview fork (Rust #63193 typeahead drain).
	threadTransitionGuardUntil time.Time
	overlay                    *chatwidget.TranscriptOverlay
	// overlayRenderedMessages retains the message list used to render the
	// transcript overlay so overlay link activation resolves the environment
	// of the exact message that painted the link (Rust #70212).
	overlayRenderedMessages []codextui.Message
	// assistantFileEnvironments binds a streaming agent_message item to its
	// originating Cloud computer before completion (Rust #70212).
	assistantFileEnvironments map[string]*protocol.MessageFileEnvironment
	slashPopup                slashCommandPopup
	// slashArgumentDismissed keeps an Esc-dismissed argument popup closed
	// for the exact draft it was dismissed on (Rust dismissed_argument_token).
	slashArgumentDismissed string
	agentsOverview         *agentsoverview.View
	// viewNavigation is the Rust #70413 Back/Forward history for main screens.
	viewNavigation viewNavigation
	// agentsOverviewDockFocus is the docked Command Center's input owner:
	// agentsOverviewDockCenter or agentsOverviewDockConversation, empty while
	// the dock is closed (Rust #62986 workspace focus).
	agentsOverviewDockFocus string
	// agentsOverviewDockRendering guards the conversation column render so it
	// does not paint the Command Center again.
	agentsOverviewDockRendering bool
	// agentsOverviewDockWidth is the dragged dock width, or zero for the
	// default 36 columns (Rust workspace.width).
	agentsOverviewDockWidth int
	// agentsOverviewDockDragging marks a live divider drag.
	agentsOverviewDockDragging bool
	// agentsOverviewDockMotion slides the docked Command Center between
	// zero and its settled width (Rust workspace.motion).
	agentsOverviewDockMotion paneMotionState
	// agentsOverviewDockFraction is the slide fraction used by the last
	// painted frame, so pointer hit tests follow the dock while it moves.
	agentsOverviewDockFraction float64
	// agentsOverviewClosingLines retains the settled dock column so a closing
	// slide can keep shrinking what was painted after the view is gone.
	agentsOverviewClosingLines []string
	agentsOverviewClosingWidth int
	// agentsOverviewOpening is the task whose resume request is in flight while
	// the command center keeps its frame visible (Rust #63146).
	agentsOverviewOpening string
	// agentsOverviewDockGeneration identifies the current Command Center dock
	// (Rust #67936 workspace dock_id). A selection snapshots it so a sidebar the
	// user reopened in the meantime is not closed by that selection.
	agentsOverviewDockGeneration uint64
	// agentsOverviewPendingDockSelection carries the auto-close snapshot for the
	// resume request in flight.
	agentsOverviewPendingDockSelection *agentsOverviewDockedSelection
	// agentsOverviewSelectedSearchThread is the history search result whose
	// open is in flight, so the query survives until it opens (Rust #66360
	// selected_search_thread).
	agentsOverviewSelectedSearchThread string
	// analyticsDashboard is the retained /usage analytics view. It keeps its
	// navigation state across open/close and cancels pending loads on close
	// (Rust #45764 App::retained_analytics).
	analyticsDashboard *analyticsDashboard
	// recapPlayer owns the annual recap while it is playing. Local history is
	// read asynchronously before the player is created.
	recapPlayer          yearRecapPlayer
	recapTestLoader      func() bubbletea.Cmd
	recapAccount         recap.Account
	recapShownAt         time.Time
	recapOffered         bool
	recapBannerSelection int
	recapPreferenceSeen  bool
	recapChecking        bool
	recapCheckGeneration uint64
	recapCheckCancel     chan struct{}
	recapLoadGeneration  uint64
	recapGraphics        string
	// analyticsLive builds the account analytics client. It is nil in normal
	// use, which signs in through the local ChatGPT store.
	analyticsLive func(endDate time.Time) *analytics.Live
	// analyticsChats lists recent local roots for the Top chats section. Nil
	// leaves the section unavailable (Rust #45765).
	analyticsChats analytics.AnalyticsChatLister
	// analyticsTaskThreads lists descendants for the consumer Top chats table.
	analyticsTaskThreads analytics.AnalyticsTaskDescendantLister
	// agentsOverviewRemoved tombstones archived/deleted tasks so a delayed
	// dynamic-tool registration cannot restore their rows (Rust #46946).
	agentsOverviewRemoved map[string]bool
	// agentsOverviewKnownRows retains sessions this TUI has discovered so the
	// command center keeps them after they leave the server's loaded/recent
	// window (Rust #42104 AgentsOverviewThreads membership).
	agentsOverviewKnownRows  map[string]agentsoverview.Row
	agentsOverviewKnownOrder []string
	agentsOverviewNotice     string
	// agentsOverviewArchiveError keeps a failed background archive visible
	// across the command-center refresh it triggers (Rust #61619 keeps the
	// error until the user leaves or dismisses it).
	agentsOverviewArchiveError string
	agentsOverviewBusy         bool
	agentsOverviewRefresh      int
	agentsOverviewPending      bool
	agentsOverviewInflight     bool
	// agentsOverviewPolling records that the visible dashboard's 10-second
	// inventory poll is scheduled, so a completed refresh does not start a
	// second timer chain (Rust #62858 cloud_inventory_poll).
	agentsOverviewPolling bool
	// hoverPointerX/Y record the last pointer position so the next draw can
	// recolour the link under it (Rust #62390 link_hover).
	hoverPointerX   int
	hoverPointerY   int
	hoverPointerSet bool
	// hoverTargetActive records that the last draw recoloured a clickable
	// target, so View can switch the OSC 22 pointer shape (Rust #62390
	// set_pointer_shape).
	hoverTargetActive bool
	// linkPointer remembers the OSC 22 shape already written, and
	// linkPointerTerminal caches the terminal identity used to gate it.
	linkPointer         linkPointerState
	linkPointerTerminal *shell.TerminalInfo
	// collabTranscriptRows remembers rendered collab tool calls so a late
	// subagent nickname can relabel them (Rust #63444).
	collabTranscriptRows []collabTranscriptRow
	// collabAgentNicknames caches every nickname the agent list reported, so a
	// resolved row keeps its label after its thread leaves the list (Rust
	// #63444 keeps archived subagent metadata for older rows).
	collabAgentNicknames map[string]string
	// agentsOverviewInflightFor names the backend that owns the shared refresh
	// slot, and agentsOverviewBackends keeps queued refreshes, Show more
	// requests, refill counts, and failures per backend (Rust #61596).
	agentsOverviewInflightFor codextui.BackendID
	agentsOverviewBackends    map[codextui.BackendID]*agentsOverviewBackendRefresh
	// agentsOverviewPinBackend owns the in-flight pin change so a completion
	// from another backend cannot clear it (Rust #61596 AgentsOverviewPinToggled).
	agentsOverviewPinBackend codextui.BackendID
	// unreadThreadRevisions retains the receipt revision behind each visible
	// unread result. A focused conversation acknowledges it at most once per
	// view (Rust #58263).
	unreadThreadRevisions map[string]string
	focusedConversation   string
	attemptedReadRevision string
	frozenReadReceipt     *threadReadReceipt
	// agentsOverviewGrouping is the live Command Center grouping kept across
	// dashboard opens (Rust #50786 AgentsOverviewState::grouping).
	agentsOverviewGrouping              agentsoverview.Grouping
	agentsOverviewWorkspaceGroups       *agentsoverview.WorkspaceGroups
	agentsOverviewWorkspaceSubscription *agentsoverview.WorkspaceGroupSubscription
	agentsOverviewDrafts                map[string]string
	agentsOverviewDraftShellModes       map[string]bool
	agentsOverviewPendingDraftShellMode *bool
	// footerHintOverride replaces the passive footer row while a local
	// operation blocks the conversation (Rust set_footer_hint_override).
	footerHintOverride string
	// pendingCurrentArchives tracks background `/archive` requests so the
	// target task stays hidden until the server answers (Rust #61619).
	pendingCurrentArchives map[string]*pendingCurrentArchive
	// agentsOverviewDraftPastes keeps the pending large pastes of a saved draft
	// so returning to that thread restores its placeholders too (Rust
	// ThreadComposerState::pending_pastes).
	agentsOverviewDraftPastes        map[string][]composerPendingPaste
	agentsOverviewPendingDraftPastes []composerPendingPaste
	// agentsOverviewCursorBar tracks the DECSCUSR steady-bar cursor used by the
	// Vim-insert rename editor (Rust #50216 cursor_style).
	agentsOverviewCursorBar bool
	// agentsOverviewAttachments holds the pending image attachments for the
	// dashboard's new-task prompt (Rust #44027).
	agentsOverviewAttachments []bottompane.ComposerAttachment
	// computerActivityGroup accumulates adjacent CUA MCP calls into one
	// compact history cell (Rust #43576).
	computerActivityGroup        *historycell.ComputerActivityCell
	computerActivityMessageIndex int
	// activeExecCell accumulates adjacent exploring commands (read/list/search)
	// into one cell, keeping intervening reasoning in transcript order
	// (Rust #46565: ExecCell::add_call and activity-group reasoning).
	activeExecCell             *execcell.ExecCell
	activeExecCellMessageIndex int
	// pendingBackgroundCommands retains the committed group that owns each
	// unfinished unified-exec startup. The process can finish after the turn
	// flushes activeExecCell, so its late result must replace that group's
	// original transcript row rather than append a second cell (Rust #64015).
	pendingBackgroundCommands map[string]*backgroundCommandDisplayState
	// readOnlyThread marks a conversation opened read-only because another app
	// owns it (Rust #43253).
	readOnlyThread bool
	// archivedThread marks the read-only view shown because the conversation was
	// archived, either before it opened or by another client while displayed
	// (Rust ChatWidget::ReadOnlyThread::Archived, #61486). It is only meaningful
	// while readOnlyThread is set.
	archivedThread bool
	// readOnlyDraft retains the composer draft while the external-writer view
	// hides it, so a retry or a fork can continue with the same input
	// (Rust #43253/#47185 capture_thread_input_state).
	readOnlyDraft *composerInputState
	// forkInProgress marks a fork started from the locked conversation view. The
	// pending fork owns the keyboard and replaces the notice with its progress
	// line (Rust #47185 fork_in_progress).
	forkInProgress bool
	// outgoingThreadID names the conversation a resume, fork, or agent switch
	// just left. Rust #61216 drains that thread's outgoing events before the
	// replacement is installed; a notification already queued for it must be
	// dropped here so a late thread/started cannot switch the view back.
	outgoingThreadID string
	// lineageThreadID and lineageForkedFrom remember the fork line painted for
	// the displayed thread, so a thread/started notification that follows a
	// resume summary does not paint it twice (Rust #61183).
	lineageThreadID   string
	lineageForkedFrom string
	// providerError carries the provider admission failure that kept the chat
	// readable but read-only (Rust #58202), and providerErrorRolloutPath is the
	// frozen conversation's saved history path used by the continuation draft.
	providerError            *appserver.ModelProviderError
	providerErrorRolloutPath string
	// threadUnavailable marks a replay-only conversation whose server is still
	// connected (Rust #46566). Drafts stay editable and recovery/local commands
	// remain available, but ordinary submissions are rejected.
	threadUnavailable bool
	// workingDirectoryChangePending tracks a deferred /cd request so another
	// one is rejected until it finishes (Rust #43376).
	workingDirectoryChangePending bool
	// sizeMonitorEnabled polls the terminal size under tmux, where SIGWINCH can
	// be lost (Rust #43603); terminalSize is the injectable probe.
	sizeMonitorEnabled         bool
	terminalSize               func() (int, int, error)
	agentsOverviewHidden       map[string]struct{}
	agentsOverviewPendingDraft *string
	// agentsOverviewUsage caches per-task usage estimates/totals, and
	// agentsOverviewUsageDisabled records an account-wide unavailable
	// capability (Rust #44970). The pending thread/request pair guards an
	// in-flight fetch so only the latest result applies.
	agentsOverviewUsage               map[string]*agentsOverviewUsageEntry
	agentsOverviewUsageDisabled       bool
	agentsOverviewUsagePendingThread  string
	agentsOverviewUsagePendingRequest uint64
	agentsOverviewUsageNextRequest    uint64
	overlayMessages                   transcriptMessageCache
	// transcriptImages draws bounded Kitty/Sixel previews for local image
	// artifacts in the owned fullscreen transcript (Rust #54216).
	transcriptImages     *transcriptImageRuntime
	transcriptImageCache transcriptImageCache
	transcriptImageCell  transcript_image.CellSize
	transcriptImagePlans []transcriptImagePlan
	// markdownImageLoading bounds local Markdown decoding to one background
	// request. Loaded misses are cached too, so a failed preview never spins.
	markdownImageLoading  *transcriptImageCacheKey
	markdownImageRequests []inlineMarkdownImageRequest
	// transcriptImageFrameRows is the row count of the last composed View. The
	// graphics writer anchors it to the bottom of the inline terminal.
	transcriptImageFrameRows int

	width       int
	height      int
	noAltScreen bool
	// conversationInset, when set, restricts the conversation pane to a
	// sub-rectangle of the viewport (Rust #58718).
	conversationInset *ConversationRect
	// conversationInsetRendering stays true while viewString paints the
	// caller-owned rectangle after temporarily clearing conversationInset.
	conversationInsetRendering bool
	// insetRenderOriginX/Y record where the inset frame's origin lands in
	// viewport coordinates while its body is painted, so absolutely positioned
	// graphics (transcript previews) are drawn inside the rectangle.
	insetRenderOriginX int
	insetRenderOriginY int
	// ownedScreen records whether this launch paints the alternate screen
	// itself. Rust's owned transcript, including bounded composer scrolling,
	// only applies there.
	ownedScreen bool
	// alternateScroll records the terminal's initial DEC private mode 1007 and
	// whether this TUI changed it (Rust #61697).
	alternateScroll alternateScrollState
	// localSettings is the staged record of this launcher's client-owned
	// preferences (Rust #51510 App::local_settings): only a successful
	// configuration reload replaces it, and it is applied to the live state when
	// a new thread starts, so a failed reload can never clobber live settings.
	localSettings          LocalSettings
	overlayAltScreen       bool
	sessionPickerAltScreen bool
	overlayTranscript      bool
	// quickDials is the live reusable-preset set (Rust LocalSettings.tui
	// quick_dials). quickDialMenu owns the passive HUD above the composer.
	quickDials           map[string]config.TUIPreset
	presetSetReadOnly    map[string]bool
	presetClearReadOnly  map[string]bool
	quickDialMenu        bool
	quickDialGuardSpec   string
	quickDialGuardUntil  time.Time
	quickDialWriteSlot   int
	quickDialWriteDelete bool
	quickDialPending     *config.TUIPreset
	quickDialPrefills    map[string]config.TUIPreset
	// shortcutOverlay mirrors Rust FooterMode::ShortcutOverlay: pressing `?`
	// on an empty composer swaps the passive hint row for the shortcut
	// reference until the next key.
	shortcutOverlay bool
	// shortcutOverlayKeyboard tracks the guide's view switch (Rust
	// ShortcutView::Keyboard). It resets whenever the guide opens or closes.
	shortcutOverlayKeyboard bool
	rateLimitWarnings       chatwidget.RateLimitWarningState
	warningDisplay          chatwidget.WarningDisplayState

	terminalFocused bool
	rawOutput       bool
	// livePalette is the live terminal color subscription (Rust #65221/#65238);
	// it stays nil on terminals that do not report live palette changes.
	livePalette *tuiterm.PaletteSource
	// livePalettePayload records the last sequence the subscription emitted, so
	// tests can observe queries that are batched with other commands.
	livePalettePayload string
	// daybreakEnabled mirrors Rust `ChatWidget::daybreak_enabled` (#49861): the
	// current thread's Daybreak preference, gated by the cli_daybreak feature.
	daybreakEnabled bool
	// daybreakPauseNoticeModel records the Standard-only model for which the
	// pause warning was already shown on this thread (Rust #70381).
	daybreakPauseNoticeModel string
	rateLimitSwitchPrompt    chatwidget.RateLimitSwitchPromptState
	hideRateLimitModelNudge  bool
	rateLimitSwitchModel     string
	rateLimitSwitchReasoning string
	// rateLimitRecoveryDeadline and rateLimitRecoverySecondsShown drive the five
	// second recovery notice that replaces a visible switch prompt once account
	// usage recovers (Rust #60435).
	rateLimitRecoveryDeadline     time.Time
	rateLimitRecoverySecondsShown int
	// rateLimitReadSeq numbers started account usage reads, and
	// rateLimitStaleThrough remembers the newest read that a rolling update has
	// already outrun, so a late read cannot confirm recovery (Rust #60435).
	rateLimitReadSeq      uint64
	rateLimitStaleThrough uint64

	statusStyle lipgloss.Style
	footerStyle lipgloss.Style
	bottomStyle lipgloss.Style

	lastTurnError              string
	needsFinalMessageSeparator bool
	activeAssistantDeltaItemID string
	// deferredSubAgentActivity preserves answer ordering while an assistant
	// stream is active (Rust #46867).
	deferredSubAgentActivity []protocol.ThreadItem
	mcpStartup               chatwidget.McpStartupRoundState
	mcpStartupHeader         string
	// workingStatusHeader is the live reasoning summary line shown as the
	// working indicator's header (Rust #43921).
	workingStatusHeader string
	// workingHeaderStartedAt restarts the summary-shimmer phase whenever the
	// header text changes (Rust StatusIndicatorWidget::update_header, #43921).
	workingHeaderStartedAt time.Time
	// reasoningSummaryBuffers accumulates streaming reasoning summaries per
	// item so the status row can show the latest usable line (Rust #43921).
	reasoningSummaryBuffers map[string]string
	// reasoningItemID is the active reasoning item allowed to move the live
	// heading; reasoningResumeTurnID marks a resumed in-progress turn whose
	// first reasoning update may arrive without an item/started event
	// (Rust #43921 StatusState).
	reasoningItemID       string
	reasoningResumeTurnID string
	// commandLifecycle tracks unified-exec processes and the background-terminal
	// wait streak that owns the status row until output arrives (Rust #43921).
	commandLifecycle chatwidget.CommandLifecycleState
	mcpStartupActive bool
	// startupWarningsComplete switches late warnings from the coalesced
	// startup entry (owned by ThreadView) back to the normal warning path.
	startupWarningsComplete bool
	sessionHeaderShown      bool
	// sessionHeaderEnabled mirrors Options.ShowSessionHeader for sessions
	// started later through /new, /clear, resume, or an agent switch.
	sessionHeaderEnabled bool
	// sessionHeaderVersion is reused when a later fresh, resumed, forked, or
	// cleared session re-inserts the compact borderless header (Rust #48562).
	sessionHeaderVersion string
	// showTooltips mirrors Rust's `local_settings.tui.show_tooltips`.
	showTooltips bool
	// showServerVersionNotice mirrors Rust's
	// `local_settings.tui.show_server_version_notice` (#43698).
	showServerVersionNotice bool
	// serverVersionWarningAdded prevents duplicating the retained warning when a
	// settings reload re-enables notices.
	serverVersionWarningAdded bool
	// agentsOverviewServerVersionNotice is the compact service-version line
	// rendered in the command-center footer.
	agentsOverviewServerVersionNotice string
	// fullscreenTranscript is the stored next-launch renderer preference
	// (`tui.fullscreen_transcript`); the running renderer is unchanged.
	fullscreenTranscript bool
	// collapseTurnDetails is the live `tui.collapse_turn_details` preference
	// (Rust #60554): the full-screen transcript summarizes tool calls and
	// collapses completed turns. The config default is disabled.
	collapseTurnDetails bool
	// closeCommandCenterOnChatSwitch is the live
	// `tui.close_command_center_on_chat_switch` preference (Rust #67936): the
	// Command Center sidebar closes once a chat picked in /agents is on screen.
	// The config default is disabled.
	closeCommandCenterOnChatSwitch bool
	// tuiModeWrite holds the pending `/tui` save value so a failed write never
	// changes the stored preference.
	tuiModeWrite *bool
	// turnTips mirrors Rust's `App::turn_tips`: the foreground turn's tip
	// cadence and exposure state (see turn_tips.go).
	turnTips turnTips
	// composerTips holds the prewarmed startup announcement tip that feeds the
	// transcript session header (Rust #47954).
	composerTips composerTips
	// warningsView hosts the retained-warnings viewer while it is open
	// (#48205/#48206); warningsFlash shows a copy result in its footer.
	warningsView  *bottompane.WarningsView
	warningsFlash string
	// warningCells are the warning-bearing history cells retained for the viewer
	// and footer count (Rust's `warning_entries(transcript_cells)`).
	warningCells []historycell.WarningCell
	// turnFinalAnswerSeen records that the running turn produced a final-answer
	// item, which is what makes it eligible for a completion tip. The TUI's item
	// events do not carry a turn id, so the flag pairs the item with the turn
	// boundary the id-keyed cadence checks.
	turnFinalAnswerSeen     bool
	initialMessages         <-chan bubbletea.Msg
	notice                  string
	retryActivityMessage    string
	retryActivityActive     bool
	compactionActive        bool
	compactionID            string
	compactionStartedAt     time.Time
	bottom                  []string
	attachments             []bottompane.ComposerAttachment
	composerMentionBindings []string
	// composerElements tracks the composer's structured text elements (byte
	// ranges plus placeholders) so mentions reach the turn input as
	// text_elements (Rust textarea::text_elements).
	composerElements []ComposerTextElement
	// pendingPastes mirrors Rust ChatComposer::pending_pastes: a large paste is
	// replaced by a "[Pasted Content N chars]" placeholder in the composer and
	// the original text is spliced back in on submit (chat_composer.rs:471,
	// user_messages.rs:331-354).
	pendingPastes             []composerPendingPaste
	misalignmentPolicyStopped bool
	misalignmentReview        *misalignmentReview
	misalignmentReviewSerial  uint64
	currentTurnID             string
	currentTurnThreadID       string
	pendingGeneratedImages    map[string][]pendingGeneratedImage
	// userTurnPendingStart mirrors Rust input_queue.user_turn_pending_start:
	// a user turn was dispatched but its turn/started has not arrived yet, so
	// the server has no active turn to steer (chatwidget/input_queue.rs:35,
	// input_flow.rs:64-81).
	userTurnPendingStart bool
	// persistentTurn pins whether the running turn uses the persistent
	// reasoning effort. It is captured at submission (including a staged Cloud
	// selection) and re-read from accepted settings for replayed turns, matching
	// Rust #67313 turn_lifecycle.persistent_turn.
	persistentTurn bool
	// sleepItemID tracks the in-flight sleep item of a persistent turn so the
	// footer can show the sleeping indicator until that exact item completes.
	sleepItemID string
	// delegatedTurns is the append-only set of turns opened by a realtime voice
	// handoff. Rust keeps the marker past TurnCompleted (ThreadEventStore::
	// delegated_turns); the thread-scoped reset clears it on a thread switch.
	delegatedTurns     map[string]struct{}
	delegatedTurnOrder []string
	// typedRealtimeItems records reasoning/agent items that started before a
	// voice handoff steered their turn. Rust keeps those visible
	// (RealtimeAgentItemOrigin::Typed).
	typedRealtimeItems map[string]struct{}
	// pendingSafetyRecourse carries the active turn's moderation block notice
	// and its validated explanation/rewrites (Rust #57363 safety_recourse).
	pendingSafetyRecourse        *chatwidget.PendingSafetyRecourse
	safetyRecourseThreadID       string
	safetyRecourseTurnID         string
	safetyRecoursePrompts        []chatwidget.SafetyRecourseSuggestion
	safetyRecoursePickerThreadID string
	safetyRecoursePickerTurnID   string
	onContinueSafetyRecourse     SafetyRecourseContinueFunc
	modal                        *modalState
	// modalParents retains dialogs covered by a child dialog so cancel/submit
	// restores the parent backdrop (Rust #50504 ViewStack).
	modalParents []*modalState
	// pendingApprovals mirrors Rust BottomPane::delayed_approval_requests:
	// approval prompts arriving while another approval is visible wait in FIFO
	// order instead of replacing the visible request.
	pendingApprovals []ApprovalRequestMsg
	// approvalPromptDelay mirrors Rust's APPROVAL_PROMPT_TYPING_IDLE_DELAY:
	// an approval that arrives while the composer is active waits until the
	// composer has been idle for one second.
	approvalPromptDelay approvalPromptDelayState
	// approvalThreadID records the thread the approval queue was last
	// reconciled against. Rust replays the primary-thread buffer once the
	// primary thread becomes known (app/thread_routing.rs
	// enqueue_primary_thread_request); Go watches the same transition through
	// State.ThreadID.
	approvalThreadID            string
	skillPopup                  skillPopupState
	mentionPopup                *mentionsv2.Popup
	mentionDismissedToken       string
	mentionFileSearchGeneration uint64
	// mentionTasks holds the current task-mention search results; the search is
	// only wired when the thread's app server has the task tools available
	// (Rust chat_widget.set_task_mentions_enabled).
	mentionTasks                []codextui.TaskMention
	mentionTaskSearchGeneration uint64
	// taskToolThreads records the threads whose app server accepted the codex_tui
	// task-tool namespace (Rust AppServerSession::task_tools_available).
	taskToolThreads map[string]bool
	// taskSearchGeneration mirrors mentionTaskSearchGeneration for the search
	// command, which checks it after the debounce to drop superseded requests
	// (Rust task_mentions::spawn_search generation).
	taskSearchGeneration *atomic.Uint64
	// taskMentionSearchCancel stops the in-flight task-mention search. Rust's
	// TaskSearch::spawn cancels the search it replaces and drops with the
	// session (#62132).
	taskMentionSearchCancel       context.CancelFunc
	mentionPluginInventory        []plugin.PluginSummary
	mentionPluginInventoryReady   bool
	mentionPluginInventoryLoading bool
	mentionPluginInventoryErr     string
	modelPickerOpts               []codextui.ModelPickerOption
	// modelPickerOptsByProvider caches catalogs by provider so refreshing an
	// alternate provider keeps the default (and every other) catalog available
	// (Rust #63553 ModelCatalog::models_by_provider).
	modelPickerOptsByProvider map[string][]codextui.ModelPickerOption
	// modelPickerProvider names the provider whose catalog modelPickerOpts
	// holds (Rust #63553 ModelCatalog::provider).
	modelPickerProvider string
	// modelCatalogRefreshPending requests a provider-scoped catalog refresh
	// after a thread switch to a provider without a cached list.
	modelCatalogRefreshPending bool
	// modelProviderWritePending is Rust #63553's provider_write lock per
	// backend: a default-provider save is in flight there, so that backend's
	// picker catalog may not match the saved default.
	modelProviderWritePending map[codextui.BackendID]bool
	// modelProviderWriteChanged marks a backend whose default provider was
	// confirmed or possibly switched; its untagged catalog is unsafe for the
	// rest of the session (Rust provider_writes is per backend).
	modelProviderWriteChanged map[codextui.BackendID]bool
	// modelPickerUnscoped marks providers whose catalog the server could not
	// scope; Rust #63553 keeps their choices on the current session.
	modelPickerUnscoped map[string]bool
	// modelPickerCatalogBackend names the backend whose picker catalog the
	// fields above hold (Rust #63553 ModelCatalog::for_backend).
	modelPickerCatalogBackend codextui.BackendID
	// modelPickerCatalogsStash holds other backends' catalogs so a backend
	// switch neither leaks nor discards them.
	modelPickerCatalogsStash map[codextui.BackendID]modelPickerCatalogSnapshot
	serviceTierCommands      []bottompane.ServiceTierCommand
	// cloudStagedModels holds per-thread model/effort choices selected for the
	// next Cloud turn but not yet admitted by the server. Rust keeps the same
	// tuple in PendingCloudTurnSettings; the status line reads it before the
	// accepted session settings change (Rust #65816).
	cloudStagedModels map[string]cloudModelSelection
	// cloudStagedSubmissionThreadID records the thread whose next admitted turn
	// carries cloudStagedModels, so a replayed turn.started cannot accept a
	// selection the user has not submitted.
	cloudStagedSubmissionThreadID string

	// savedServiceTier is Rust's config.service_tier: the user's persisted
	// selection that the effective tier is recomputed from when the model or
	// catalog changes (Rust #50472 refresh_effective_service_tier).
	savedServiceTier string
	// serviceTierRequirements is the server's configRequirements/read snapshot
	// the catalog constraining is driven from (Rust #51253).
	serviceTierRequirements *config.ConfigRequirementsReadResponse
	sessionItems            []codextui.SessionSummary
	sessionCWD              string
	// backendOverrides keeps each backend's interactive settings apart (Rust
	// #65410 RuntimeOverrides); baselineOverrides is what an unvisited backend
	// starts from.
	backendOverrides  map[codextui.BackendID]backendRuntimeOverrides
	baselineOverrides backendRuntimeOverrides
	// profile is the named config profile from --profile (Rust #57516).
	profile                 string
	sessionPickerLoadNotice string
	// sessionWorkspaceRoots mirrors the active thread's server-authoritative
	// runtime workspace roots (Rust #46494). Client config paths belong to the
	// client host, so a Session-sourced fork must forward the roots the server
	// already resolved for the active session instead of the local config.
	sessionWorkspaceRoots  []string
	sessionPickerDensity   codextui.SessionListDensity
	skillsInventory        *appserver.SkillsListResponse
	skillsInventoryCWD     string
	skillsInventoryErr     string
	skillsInventoryLoading bool
	// skillsInventoryScope identifies the connection/account the catalog was
	// read through, and generation discards responses that arrive after the
	// account changed (Rust #68763).
	skillsInventoryScope      string
	skillsInventoryGeneration uint64
	skillsInventoryCache      map[string]*appserver.SkillsListResponse
	// skillPopupRefreshKey records the one background refresh requested for the
	// open popup, so typing does not start a lookup per keystroke.
	skillPopupRefreshKey         string
	agentItems                   []codextui.AgentThreadEntry
	archivedAgentThreads         map[string]bool
	activeAgentLabel             string
	nextAgentRefreshRequestID    uint64
	pendingAgentRefreshRequestID uint64
	// pendingAgentLinkSwitchThreadID defers a transcript link click until
	// agent discovery finishes, so the linked agent opens with its real entry
	// (Rust #62159).
	pendingAgentLinkSwitchThreadID string
	// pendingAgentLinkSwitchBackendID records the backend the deferred link
	// was painted under, so a resume that switched backends drops it (Rust
	// #62159 backend ancestry).
	pendingAgentLinkSwitchBackendID codextui.BackendID
	pendingAgentRefreshThreadID     string
	// agentPickerVisibilityChanged records archive/unarchive changes that raced
	// an in-flight picker refresh. The result is patched with these values and a
	// follow-up refresh is queued (Rust #50345).
	agentPickerVisibilityChanged map[string]bool
	agentPickerRefreshFollowUp   bool
	// agentThreadArchiveCause distinguishes a self-archive from an archive
	// cascaded by an ancestor, so parent unarchive only restores its own subtree.
	agentThreadArchiveCause map[string]string
	backgroundProcesses     []historycell.UnifiedExecProcessDetails
	mcpServers              []historycell.McpServerStatus
	onReadMCPInventory      func(detail bool) ([]historycell.McpServerStatus, error)
	onStartMCPLogin         func(name, environmentID, threadID string) (MCPLoginStart, error)
	pendingMCPLoginStart    *mcpLoginStartRequest
	activeMCPLoginIDs       map[string]string
	mcpLoginResultsByThread map[string][]MCPLoginCompletedMsg
	nextMCPLoginRequestID   uint64
	onListModels            func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, error)
	onListModelsScoped      ModelListScopedFunc
	// defaultModelProvider is the configured provider new threads use.
	defaultModelProvider   string
	nextModelsRequestID    uint64
	pendingModelsRequestID uint64
	// pendingModelsRequestBackend records the backend a model catalog request
	// was issued for, so a backend switch cannot apply its late response.
	pendingModelsRequestBackend      codextui.BackendID
	nextMCPInventoryRequestID        uint64
	pendingMCPInventoryRequestID     uint64
	pendingMCPInventoryMessageIndex  int
	pendingMCPInventoryDetail        bool
	featureSettings                  map[string]bool
	multiAgentV2MaxConcurrentThreads int
	disablePasteBurst                bool
	personality                      chatwidget.Personality
	tuiTheme                         string
	tuiPet                           string
	vimMode                          bool
	vimModeDefault                   bool
	resumeCWD                        string
	remoteCWDOverride                string
	explicitCWDOverride              string
	pendingResumeCWD                 *pendingResumeCWD
	pendingConfigPanelSave           *configPanelPendingSave
	// legacyVimEscapeRecovery enables splitting legacy terminals' Alt+character
	// encoding back into Esc plus the character (Rust #42584). It is disabled on
	// Windows, which does not share the Unix Esc-prefix ambiguity.
	legacyVimEscapeRecovery bool
	// vimInsert is the Vim mode state when vimMode is enabled: false = normal
	// mode (keys dispatch vim_normal actions), true = insert mode (keys type
	// normally until Esc). Rust starts the composer in Vim normal mode when
	// /vim is enabled (bottom_pane/chat_composer.rs).
	vimInsert bool
	// vimYank is the text of the single-entry composer register for Vim normal
	// mode (yanks and kills store it, p pastes it after the cursor). The
	// Ctrl-Y kill buffer below is the same register.
	vimYank         string
	vimYankLinewise bool
	// vimRegisterElements holds the structured elements of the Vim register
	// with ranges relative to vimYank; composerKillBufferImages holds the local
	// images inside it. A paste re-registers the elements and re-attaches
	// images under fresh labels (Rust #57564 rich Vim register).
	vimRegisterElements []ComposerTextElement
	// composerKillBuffer is the single-entry editor kill buffer for the
	// composer (ctrl-k / ctrl-u / kill_whole_line cut into it; ctrl-y yanks it
	// back), mirroring Rust bottom_pane/textarea.rs kill_buffer. Vim yanks and
	// deletes store it too, so ctrl-y restores rich register contents.
	composerKillBuffer string
	// composerKillBufferImages carries the local image attachments whose
	// placeholders were cut into composerKillBuffer, with ranges relative to
	// the buffer text. A yank rehydrates them with fresh labels (Rust #57502
	// kill_buffer_images / KillBufferSnapshot.images).
	composerKillBufferImages []composerKillBufferImage
	// vimPendingOp tracks a pending Vim line operator (d or y) waiting for its
	// repeat key, enabling dd / yy / cc.
	vimPendingOp string
	// vimPendingObject tracks a pending Vim text-object selection after an
	// operator: "inner" (i) or "around" (a), waiting for the object key
	// (w / W / ( / ) / b).
	vimPendingObject string
	// vimPendingReplace tracks the Vim `r` replacement: the next typed
	// character replaces the grapheme under the cursor without leaving normal
	// mode (Rust #39661 vim_normal.replace_char).
	vimPendingReplace bool
	// vimReplaceMode tracks Vim replace mode (R): typed characters overwrite
	// the draft under the cursor until Esc returns to normal mode (Rust #42194).
	vimReplaceMode     bool
	vimReplaceRecovery []vimReplaceRecoveryEntry
	// editHistory is the bounded composer undo/redo history shared by Vim and
	// plain editing (Rust edit_history.rs, #41941/#42140/#61951).
	editHistory editHistory
	// vimPendingFind tracks a pending Vim find/till motion (f/F/t/T): the next
	// typed character is the search target. vimFindKind: 0=find, 1=till;
	// vimFindForward is true for f/t; vimFindOperator carries a pending d/y/c
	// when the find is an operator motion ("" for plain navigation).
	vimPendingFind  bool
	vimFindKind     int
	vimFindForward  bool
	vimFindOperator string
	// vimHasLastFindChange records the last f/F/t/T delete or change so `.`
	// can replay it with the same grapheme target (Rust #40785).
	vimHasLastFindChange   bool
	vimLastFindKind        int
	vimLastFindForward     bool
	vimLastFindTarget      rune
	vimLastFindOperator    string
	vimLastFindInsertText  []rune
	vimFindChangeRecording bool
	vimApplyingFindEdit    bool
	// vimPendingG tracks the first key of the `gg` buffer-top jump chord
	// (mirrors Rust vim_commands.rs jump_top). Once pending, the next `g`
	// completes the chord and jumps to the top buffer line; any other key
	// cancels the chord and is dispatched normally.
	vimPendingG bool
	// vimCountDigits accumulates the numeric prefix typed in Vim Normal mode
	// (Rust #66562 vim_counts.rs). Digits 1-9 are reserved while the prefix is
	// active; a leading zero remains the move_line_start motion. vimCountExpires
	// is the bare-count deadline; zero means the prefix has not started.
	vimCountDigits   int
	vimCountOperator int
	vimCountExpires  time.Time
	// vimOperatorCount carries the count attached to a pending d/y/c operator
	// so `2d3w` multiplies to six (Rust #66562 vim_counts.rs).
	vimOperatorCount int
	// vimLastEdit flags a semantic counted editor edit for dot-repeat.
	vimHasLastEditorEdit bool
	vimLastEditorOp      string
	vimLastEditorTarget  string
	vimLastEditorMotion  vimMotion
	vimLastEditorCount   int
	vimLastEditorPending string
	// vimHasLastToggleCase records the last completed `~` edit and its count so
	// `.` repeats the same number of characters (Rust #70261).
	vimHasLastToggleCase   bool
	vimLastToggleCaseCount int
	// vimSearchMode tracks active Vim composer search query entry (Rust #41586
	// bottom_pane/textarea/vim_search.rs). While active, typed runes accumulate
	// into vimSearchQuery; Enter performs the search and Esc cancels it.
	vimSearchMode bool
	// vimSearchQuery is the query being entered (or the last executed query).
	vimSearchQuery string
	// vimSearchForward is true for a forward search (/), false for backward (?).
	vimSearchForward bool
	// vimSearchMatches caches the byte offsets of the current query's matches.
	vimSearchMatches []vimSearchRange
	// vimSearchIndex is the current match index into vimSearchMatches.
	vimSearchIndex int
	// vimSearchOp is the pending d/y/c operator carried into a search so the
	// accepted search applies it over the cursor->match range (Rust #41586
	// bottom_pane/textarea/vim_search.rs operator transaction). Empty when the
	// search is a plain motion.
	vimSearchOp string
	// vimHasLastDelete and vimLastDeleteWord record the last completed Vim
	// delete for dot-repeat (`.`): vimLastDeleteWord mirrors the Rust
	// VimCommandState::last_change word-delete edit (#40521).
	vimHasLastDelete   bool
	vimLastDeleteWord  bool
	vimLastDeleteCount int
	vimHasLastReplace  bool
	vimLastReplaceText []rune
	// vimHasLastPaste records the last Vim paste for dot-repeat (`.`), which
	// replays with the live register like Vim (Rust #57564).
	vimHasLastPaste bool
	petRuntime      *petRuntime
	petCodexHome    string
	petEnv          map[string]string
	// tmuxImageProbe carries the tmux client fields for pane-local Kitty
	// passthrough images (Rust #59579).
	tmuxImageProbe             *pets.TmuxProbe
	petFetch                   pets.AssetFetchFunc
	petLoadPending             string
	petLoadGeneration          uint64
	onSubmit                   SubmitFunc
	onSubmitRequest            SubmitRequestFunc
	onPrepareFreshPlan         FreshPlanPrepareFunc
	onUserShellCommand         UserShellCommandFunc
	onSteerRequest             SteerRequestFunc
	onInterrupt                InterruptFunc
	onInterruptMCPStartup      InterruptFunc
	localDaemonSession         bool
	daemonCLIExecutable        string
	daemonCLIVersion           string
	daemonCLIPackage           bool
	daemonVersion              string
	daemonManaged              bool
	daemonUpdatesBlockedReason string
	pendingDaemonRestart       bool
	remoteControlRun           RemoteControlRunFunc
	remoteControlPending       bool
	remoteAppServer            bool
	// pendingUpdateAction records the update the TUI wants the CLI to run after
	// it exits (Rust App::pending_update_action).
	pendingUpdateAction codextui.UpdateAction
	daemonConfirmSource codextui.DaemonUpdateSource
	localSession        bool
	animationsEnabled   bool
	// effects holds the per-effect preferences (Rust `TuiEffects`); each is
	// subordinate to animationsEnabled.
	effects EffectsSettings
	// reasoningEffort* mirrors Rust ChatComposer's active effort tier and its
	// one-shot native status-line transition. Replayed settings replace the
	// baseline; only live Max/Ultra changes retain the outgoing footer.
	reasoningEffortObserved   bool
	reasoningEffortTier       reasoningEffortTier
	reasoningEffortTransition *reasoningEffortStatusTransition
	statusLineUseColors       bool
	questionEscBack           bool
	// asyncQuestions retains pending async questions with their drafts
	// (Rust #42891 bottom_pane.questions).
	asyncQuestions bottompane.AsyncQuestions
	// completionBoundaries records per-turn footer levels, mirroring Rust
	// ChatWidget.turn_lifecycle.rendered_completion_turn_ids. A later completion
	// for the same turn may upgrade timing metadata but never adds a second row.
	completionBoundaries map[string]completionBoundaryLevel
	// asyncQuestionOptions tracks the scroll window of the expanded question's
	// choices so PageUp/PageDown can page through an oversized choice without
	// changing the selection (Rust #62209 async_questions/options.rs).
	asyncQuestionOptions asyncQuestionOptionsViewport
	// asyncQuestionMainDraft stashes the composer draft while the async question
	// editor owns the composer, because Go uses one composer where Rust keeps a
	// separate main composer and question editor.
	asyncQuestionMainDraft    string
	asyncQuestionMainElements []ComposerTextElement
	// asyncQuestionAnswerInFlight marks an accepted question answer so the
	// new-prompt question clearing (#44328) does not drop the remaining
	// questions.
	asyncQuestionAnswerInFlight bool
	// Managed worktree support (Rust #43120/#43286).
	worktreesEnabled         bool
	localWorktreeOperations  bool
	worktreeSettings         worktree.WorktreeSettings
	worktreeRepoCheck        func(cwd string) bool
	onWorktreeOwnerLookup    func(threadID string) (codextui.WorktreeOwnerLookup, bool)
	onStartManagedWorktree   func(mode string, name string, cwd string, threadID string) (SessionResumeResponse, error)
	onManagedWorktreeChanged func()
	managedWorktreeStarting  bool
	worktreePopupRequestID   string
	// Named permission profile discovery and pending selection (Rust #43340).
	onListPermissionProfiles   func() ([]chatwidget.CustomPermissionProfile, bool, error)
	onListModelProviders       ModelProviderListFunc
	onWriteModelProviderConfig ModelProviderConfigWriteFunc
	onSetModelProviderDefault  ModelProviderDefaultSetFunc
	providerClientOverride     string
	// configProviderGeneration invalidates in-flight model provider browser
	// requests when the popup is dismissed or reopened (Rust #59541). It lives
	// on the model so closing the configuration panel does not reset it.
	configProviderGeneration  uint64
	onUpdateThreadPermissions func(threadID string, selection PermissionSelection) error
	permissionProfiles        []chatwidget.CustomPermissionProfile
	permissionProfilesLoading bool
	// permissionProfilesExplicit records the server's explicit-profile mode from
	// the last discovery, and permissionProfilesDiscovered whether one has run
	// (Rust #43340 PermissionDiscovery).
	permissionProfilesExplicit   bool
	permissionProfilesDiscovered bool
	permissionProfilesErr        string
	pendingServerProfile         string
	// permissionPopupPending is true between a `/permissions` request and the
	// app opening its view (Rust #55682 ChatWidget::permission_popup_pending).
	permissionPopupPending bool
	// permissionDiscoveryGeneration drops server responses that a thread,
	// account, or modal change has made stale (Rust #42453
	// permission_popup_request_is_current).
	permissionDiscoveryGeneration uint64
	// onListCollaborationModes and collaborationModes are Rust's ModelCatalog
	// collaboration inventory (#42401): the server catalog replaces the builtin
	// presets once discovery has run.
	onListCollaborationModes     CollaborationModeLister
	collaborationModes           []chatwidget.CollaborationModeMask
	collaborationModesDiscovered bool
	// queueAutoSendSuppressed holds queued prompts while a permission selection
	// is outstanding (Rust input_queue.suppress_queue_autosend).
	queueAutoSendSuppressed bool
	// pickerQueueHold mirrors Rust input_queue.wait_for_picker. A settings or
	// session picker opened while a turn is active must not let queued input
	// replace it when the turn ends. The hold is released after the picker or
	// its eventual handoff closes.
	pickerQueueHold bool
	// recoveredQueueHold mirrors Rust input_queue.recovered_queue when a queued
	// /plan is rejected: it keeps later follow-ups paused instead of being sent.
	recoveredQueueHold bool
	// pendingFeatureEnableLabel names the feature whose opt-in write is in
	// flight, so its notice uses the same label Rust reports (#43113).
	pendingFeatureEnableLabel          string
	agentsOverviewEmbedded             bool
	onAgentsOverviewRefresh            AgentsOverviewRefreshFunc
	onAgentsOverviewSearch             AgentsOverviewSearchFunc
	agentsOverviewSearchRequestID      uint64
	onAcknowledgeThreadRead            ThreadReadAcknowledgeFunc
	onAgentsOverviewUsage              AgentsOverviewUsageReaderFunc
	onAgentsOverviewNewSession         AgentsOverviewNewSessionFunc
	onAgentsOverviewNewWorktree        AgentsOverviewNewWorktreeFunc
	onAgentsOverviewStop               AgentsOverviewStopFunc
	onAgentsOverviewRename             AgentsOverviewRenameFunc
	onAgentsOverviewArchive            AgentsOverviewArchiveFunc
	onAgentsOverviewDelete             AgentsOverviewDeleteFunc
	onAgentsOverviewPinnedThreads      AgentsOverviewPinnedThreadsFunc
	onAgentsOverviewTogglePin          AgentsOverviewTogglePinFunc
	onAgentsOverviewToggleDevicePin    AgentsOverviewDevicePinToggleFunc
	onAgentsOverviewDevicePins         AgentsOverviewDevicePinsFunc
	onAgentsOverviewDiscoverDevicePins AgentsOverviewDiscoverDevicePinsFunc
	agentsOverviewLifecycle            *agentsOverviewLifecycleRequest
	// agentsOverviewBlankSessions retains the live snapshot of a session started
	// from the command center until its first turn materializes a rollout
	// (Rust #45255 agents_overview.blank_sessions).
	agentsOverviewBlankSessions map[string]AgentThreadSwitchResponse
	// agentsOverviewPendingDispatch carries a task prompt composed in the
	// command center across the session start so it is submitted once the new
	// session attaches (Rust #42428 DispatchAgentsOverviewTask).
	agentsOverviewPendingDispatch string
	// agentsOverviewLifecycleProgress is non-empty while an archive/delete RPC
	// runs; navigation and task switching are blocked during that window
	// (Rust #44433).
	agentsOverviewLifecycleProgress string
	onExternalEditor                ExternalEditorFunc
	externalEditorDirectory         ExternalEditorDirectoryFunc
	keymapConfig                    *codextui.KeymapConfig
	keymapSelectedContext           string
	keymapSelectedAction            string
	copyTargets                     []chatwidget.CopyTarget
	onKeymapEdit                    KeymapEditFunc
	onModalResponse                 ModalResponseFunc
	onAppLinkAction                 func(action AppLinkAction) bubbletea.Cmd
	onSessionAction                 SessionActionFunc
	onWorkingDirectoryChange        WorkingDirectoryChangeFunc
	onReloadSettingsForCWD          func(cwd string) (SettingsWriteResult, error)
	onResumeSession                 SessionResumeFunc
	onUnarchiveThread               func(threadID string) error
	onSwitchBackendSession          BackendSwitchFunc
	// backendSwitchSeq identifies cross-backend handoffs so a late result from
	// an abandoned switch is ignored (Rust #61481).
	backendSwitchSeq           uint64
	pendingBackendSwitch       *pendingBackendSwitch
	backendSwitchCmd           bubbletea.Cmd
	onPromptEdit               PromptEditFunc
	onRenameThread             ThreadRenameFunc
	onLogout                   LogoutFunc
	onReadAgents               AgentThreadReaderFunc
	onSwitchAgent              AgentThreadSwitchFunc
	onReconnectThreadApprovals ThreadApprovalReconnectFunc
	// statusCopyTargets holds the most recent /status output for /copy
	// (Rust #43055); cleared by any other command, user message, or response.
	statusCopyTargets *statusCopyTargets
	// backgroundThreadEvents buffers app-server notifications for non-active
	// (subagent) threads so switching to them can replay in-progress activity
	// instead of showing an empty transcript (Rust parity: ThreadEventStore).
	backgroundThreadEvents map[string][]protocol.ThreadEvent
	// backgroundThreadMessages parks the visible prefix of a running thread
	// while another thread is selected. Returning before persistence catches up
	// restores it before replaying backgroundThreadEvents (Rust #65646).
	backgroundThreadMessages map[string][]codextui.Message
	clipboardWrite           func(text string) error
	clipboardWriteRich       func(html string, text string) error
	// rightClickPaste implements the fullscreen right-click fallback (#48118): a
	// right-button press reads the clipboard off the update loop and the text is
	// delivered at the next render while the same thread/draft/cursor stays
	// eligible. clipboardReadPending is Rust's worker `is_busy` guard.
	rightClickPasteMode      tuiapp.RightClickPasteMode
	copyOnSelectMode         string
	copyOnSelectClear        bool
	rightClickPasteEnv       tuiapp.PasteEnvironment
	rightClickPasteTarget    *tuiapp.RightClickPasteTarget
	rightClickPasteResult    *rightClickPasteResult
	clipboardRead            func() (string, error)
	clipboardReadPending     bool
	clipboardBusy            bool
	clipboardForward         func(text string, tmux bool) error
	clipboardEnvironment     *codextui.ClipboardEnvironment
	clipboardWorker          *clipboardWorker
	clipboardSetupTimeout    time.Duration
	nextClipboardRequestID   uint64
	pendingClipboardRequest  uint64
	onExportTranscript       TranscriptExportFunc
	onGenerateRecap          RecapGenerateFunc
	onSuggestThreadName      RecapGenerateFunc
	onUpdateDaybreak         DaybreakUpdateFunc
	onLoadTranscriptPreview  TranscriptPreviewFunc
	onReadSessionTranscript  SessionTranscriptFunc
	onAcknowledgeSessionRead SessionReadAcknowledgeFunc
	onListSessionPickerItems SessionPickerItemsFunc
	// sessionTranscriptThreadID identifies the picker transcript overlay's
	// session so a late load result is ignored after the overlay changes.
	sessionTranscriptThreadID string
	// sessionTranscriptRevision is the receipt observed when the transcript
	// overlay was opened; it is acknowledged once the overlay renders in a
	// focused terminal (Rust #58264).
	sessionTranscriptRevision string
	sessionTranscriptReady    bool
	// dynamicToolThreads tracks tasks the TUI started or resumed while serving a
	// codex_tui dynamic tool call (Rust DynamicToolThreadStarted).
	dynamicToolThreads map[string]bool
	// dynamicToolMessageIndex retains each dynamic call's transcript row so a
	// completion updates the original position instead of appending out of order.
	dynamicToolMessageIndex     map[string]int
	disableAutoRecap            bool
	promptSuggestionsEnabled    bool
	promptSuggestion            *promptSuggestionState
	nextPromptSuggestionID      uint64
	promptSuggestionTabAccepted bool
	composerPlaceholder         string
	// showRawReasoning selects the raw chain-of-thought variant of a reasoning
	// block (Rust config show_raw_agent_reasoning, RawReasoningVisibility).
	showRawReasoning              bool
	onReadTokenActivity           TokenActivityReaderFunc
	onReadPlanHistory             func() (*analytics.Report, error)
	pendingPlanHistoryRequestID   uint64
	onReadRateLimitResetCredits   RateLimitResetCreditsReaderFunc
	onConsumeRateLimitResetCredit RateLimitResetCreditConsumerFunc
	onReadRateLimits              RateLimitsReaderFunc
	rateLimitSnapshotsReader      RateLimitSnapshotsReaderFunc
	onReadThreadUsage             ThreadUsageReaderFunc
	threadUsage                   *ThreadUsageEstimate
	threadUsageDisabled           bool
	threadUsagePendingRequestID   uint64
	threadUsageStatusTargets      []threadUsageStatusTarget
	threadUsageNextRequestID      uint64
	threadUsageRetryAttempts      int
	// threadUsageRequested mirrors Rust ThreadUsageState::requested: once the
	// configured status surfaces asked for an estimate, refreshes reuse the
	// stored value instead of re-fetching on every render.
	threadUsageRequested bool
	// threadUsageSurfaceSelected mirrors Rust thread_usage_is_selected: a
	// status-line or terminal-title item currently wants the estimate.
	threadUsageSurfaceSelected bool
	// Settlement polling after a turn mirrors Rust
	// refresh_thread_usage_after_turn: billing catches up over a few minutes,
	// so the estimate is re-read until it grows past the pre-turn baseline.
	threadUsageSettlementActive                bool
	threadUsageSettlementAttempts              int
	threadUsageSettlementBaselineCreditsMicros int64
	threadUsageSettlementBaselineUSDMicros     *int64
	onReadSecuritySetup                        func() (string, *SecuritySetupNotice, error)
	onReadGatewayOrganizationNotice            func() (*codextui.GetWorkspaceMessagesResponse, error)
	onDismissGatewayOrganizationNotice         func(scopeID string, messageID string) error
	gatewayOrganization                        gatewayOrganizationNoticeState
	onReadBackendBanner                        func() (BackendBannerRead, error)
	onBackendBannerAction                      func(action BackendBannerAction) bubbletea.Cmd
	requiresOpenAIAuthOverride                 *bool
	backendBanner                              backendBannerState
	securitySetupNotice                        *SecuritySetupNotice
	securitySetupIdentity                      string
	securitySetupDismissed                     bool
	securitySetupRequestID                     uint64
	// reserveReturn is the task-local model to restore when ordinary usage
	// recovers from the reserve model (Rust ReserveReturnModel).
	reserveReturn *ReserveReturn
	// rateLimitRecoveryPending holds user turns while the session waits for the
	// backend-authorized Reserve switch, so a prompt is not sent on the blocked
	// model (Rust input_queue.rate_limit_recovery_pending).
	rateLimitRecoveryPending bool
	codexHome                string
	mentionUsage             *mentionUsage
	// commandUsage ranks slash-command matches by recent dispatches, stored
	// separately from `$` selections (Rust #65034).
	commandUsage                   *mentionUsage
	modelCatalogOpts               []codextui.ModelPickerOption
	warnedMissingChatGPTModel      bool
	nextModelCatalogRequestID      uint64
	pendingModelCatalogRequestID   uint64
	nextStatusRateLimitRequestID   uint64
	pendingStatusRateLimitRequests map[uint64]pendingStatusRateLimitRequest
	terminalTitleWriter            TerminalTitleWriterFunc
	terminalClearWriter            TerminalTitleWriterFunc
	// programStatusWriter writes OSC 7501/21337 lifecycle updates.
	programStatusWriter TerminalTitleWriterFunc
	// programStatusAfterTurn retains a completed or failed live turn until the
	// user interacts again (Rust #54114 status_state::program_status_after_turn).
	programStatusAfterTurn             codextui.ProgramStatus
	notificationPost                   NotificationPostFunc
	notifications                      chatwidget.NotificationState
	notificationSettings               chatwidget.NotificationsSetting
	notificationMethod                 codextui.NotificationMethod
	notificationCondition              codextui.NotificationCondition
	onReadGitDiff                      GitDiffReaderFunc
	diffPermissionProfileAllowed       bool
	onReadStatusLineGitSummary         StatusLineGitSummaryReaderFunc
	onStopBackgroundTerminals          StopBackgroundTerminalsFunc
	onListBackgroundTerminals          ListBackgroundTerminalsFunc
	pendingTerminalRestore             *terminalRestoreState
	terminalRestoreID                  uint64
	backgroundTerminalRestoreRequested bool
	onReadDebugConfig                  DebugConfigReaderFunc
	onReadGoal                         GoalReaderFunc
	onSetGoal                          GoalSetterFunc
	onClearGoal                        GoalClearerFunc
	onEnsureThread                     EnsureThreadFunc
	unusedStartupThreadID              string
	unusedStartupThreadReleased        bool
	onReleaseStartupThread             StartupThreadReleaseFunc
	onGoalEditText                     GoalEditTextFunc
	onGoalDraftMaterialize             GoalDraftMaterializeFunc
	onGoalContinuation                 GoalContinuationFunc
	pendingGoalDraft                   *codextui.GoalDraft
	onWriteSettings                    SettingsWriteFunc
	onUpdateCollaborationMode          CollaborationModeUpdateFunc
	onWriteMemorySettings              MemorySettingsWriteFunc
	onResetMemories                    MemoryResetFunc
	onSubmitFeedback                   FeedbackSubmitFunc
	onReadIDEContext                   IDEContextReaderFunc
	ideContext                         chatwidget.IdeContextState
	onApproveAutoReviewDenial          AutoReviewDenialApproveFunc
	toolRequestRuntime                 chatwidget.ToolRequestRuntimeState
	useMemories                        bool
	generateMemories                   bool
	feedbackEnabled                    bool
	// feedbackLocalSaveAvailable reports whether this runtime can save a
	// diagnostic ZIP locally (Rust #60542): the local app server does,
	// remote connections do not.
	feedbackLocalSaveAvailable         bool
	onSaveFeedback                     FeedbackSaveFunc
	windowsSandboxSetup                WindowsSandboxSetupFunc
	onReadWindowsSandboxState          WindowsSandboxStateReaderFunc
	windowsSandboxLevel                chatwidget.WindowsSandboxLevel
	windowsSandboxRefreshPending       bool
	windowsSandboxSetupChoiceRequired  bool
	onOpenDesktopThread                DesktopThreadOpenFunc
	appsScopeGeneration                uint64
	onDetectExternalAgent              ExternalAgentDetectFunc
	onImportExternalAgent              ExternalAgentImportFunc
	pendingExternalAgentImports        map[string]bool
	onReadRolloutPath                  RolloutPathReaderFunc
	windowsSandboxSetupActive          bool
	windowsSandboxSetupMode            chatwidget.WindowsSandboxMode
	windowsSandboxSetupStatus          chatwidget.WindowsSandboxSetupStatus
	onReadHooks                        HooksListReaderFunc
	onWriteHookConfig                  HookConfigWriteFunc
	hookWriteQueue                     []hookConfigWriteOperation
	hookWriteActive                    bool
	nextHookWriteRequestID             uint64
	hookLifecycle                      chatwidget.HookLifecycleState
	onReadPlugins                      PluginListReaderFunc
	onReadPlugin                       PluginReadFunc
	onInstallPlugin                    PluginInstallFunc
	onUninstallPlugin                  PluginUninstallFunc
	onWritePluginEnabled               PluginEnabledWriteFunc
	onAddMarketplace                   MarketplaceAddFunc
	onRemoveMarketplace                MarketplaceRemoveFunc
	onUpgradeMarketplace               MarketplaceUpgradeFunc
	onOpenPluginURL                    PluginOpenURLFunc
	onOpenURL                          func(string) error
	onPrimarySelectionWrite            func(string) error
	onPrimarySelectionRead             func() (string, error)
	onPrimarySelectionRelease          func() error
	primarySelectionPublished          bool
	primarySelectionDocument           string
	nextPrimarySelectionReadID         uint64
	pendingPrimarySelectionRead        uint64
	onFetchStartupAnnouncement         func() (string, bool)
	pluginUserMarketplaces             map[string]bool
	pluginGitMarketplaces              map[string]bool
	pluginRuntime                      chatwidget.PluginsRuntimeState
	pluginToggleDesired                map[string]bool
	pluginToggleActive                 map[string]bool
	onReadSkills                       SkillsListReaderFunc
	onWriteSkillEnabled                SkillEnabledWriteFunc
	nextSkillWriteRequestID            uint64
	onFuzzyFileSearch                  FuzzyFileSearchReaderFunc
	onSearchTasks                      TaskMentionSearchFunc
	onReadExperimentalFeatures         ExperimentalFeaturesReaderFunc
	onTaskToolsAvailable               func(threadID string) bool
	onReadApps                         AppListReaderFunc
	onStartReview                      ReviewStartFunc
	onStartReviewCommand               ReviewStartCommandFunc
	onStartCompactCommand              CompactStartCommandFunc
	onSafetyBufferingRetry             func(threadID, turnID, model, prompt string, daybreakPaused bool) bubbletea.Cmd
	safetyBuffering                    chatwidget.SafetyBufferingState
	safetyBufferingThreadID            string
	safetyBufferingFasterModel         string
	safetyBufferingDaybreakPaused      bool
	turnSubmitRequests                 map[string]SubmitRequest
	reviewState                        chatwidget.ReviewState
	reviewTurnID                       string
	reviewTokenSnapshot                *reviewTokenSnapshot
	onStartSide                        SideStartFunc
	onCloseSide                        SideCloseFunc
	onListSideChats                    SideChatListFunc
	onReadSideChatPrompts              SideChatPromptFunc
	onSidebarFiles                     SidebarFilesFunc
	onSidebarDocument                  SidebarDocumentFunc
	onSidebarDocumentStat              func(path string) (string, error)
	onSidebarDocumentNeedsConfirmation func(request SidebarDocumentRequest) bool
	// sidebarDocumentWatchScheduled keeps at most one refresh sweep armed so a
	// load never stacks a second timer chain.
	sidebarDocumentWatchScheduled bool
	onOpenSideChat                SideOpenFunc
	onReadReviewBranches          ReviewBranchesReaderFunc
	onReadReviewCommits           ReviewCommitsReaderFunc
	activeSide                    *activeSideConversation
	// paneStatusText retains the plain status line of each thread so side panes
	// can render their own dimmed status content (Rust #61141).
	paneStatusText map[string]string
	// paneStatusStyled keeps the themed status line for panes wide enough to
	// show it without rewrapping.
	paneStatusStyled map[string]string
	// paneStatusSpans retains the structured status so panes can rewrap it and
	// keep its colours (Rust #61141).
	paneStatusSpans map[string][]paneStatusSpan
	// sideZoomed shows the focused conversation full width (Rust #59595).
	sideZoomed bool
	// sideWidthPercent is the saved sidebar share of the split; 0 means the
	// default 50%.
	sideWidthPercent int
	// maxConversationWidth is the live `tui.max_conversation_width` cap on
	// the transcript and prompt box (Rust #65216); 0 uses every column.
	maxConversationWidth int
	// sideExactWidth pins the sidebar column count at one terminal width.
	sideExactWidth sideExactWidth
	// sideResize is the active keyboard resize preview, if any.
	sideResize *sidePaneResize
	// sidebarReaderFocused marks the watch-only subagent reader as the input
	// owner, so arrows scroll its transcript (Rust #62157 pane focus).
	sidebarReaderFocused bool
	// sidebarReaderSelection is the pointer selection inside that transcript
	// (Rust #62157 reuses the transcript view's selection in the reader).
	sidebarReaderSelection sidebarDocumentSelection
	// sidebarReaderFind is that transcript's Find state (Rust #62157 reuses
	// the transcript view's search).
	sidebarReaderFind sidebarDocumentFind
	// sidebarReaderFindScroll is where the reader sat when Find opened, so
	// cancelling a query restores it (Rust Search::saved_position).
	sidebarReaderFindScroll      int
	sidebarReaderFindScrollSaved bool
	// paneMotion drives the sidebar open/close slide (Rust #59739).
	paneMotion paneMotionState
	// sidebarClosingLines retains the last settled right column so a closing
	// slide can shrink what was painted after the pane state is gone.
	sidebarClosingLines []string
	sidebarClosingWidth int
	// sidePaneRendering guards the focused-column render: while the focused
	// conversation is drawn at its pane size, viewString must stay on the
	// single-conversation path instead of splitting itself again.
	sidePaneRendering bool
	// sideDrag is the active mouse divider drag (Rust #59527).
	sideDrag *sidePaneDrag
	// sideConversations retains every side conversation, keyed by its parent
	// thread. Thread navigation hides the active side instead of deleting it
	// (Rust #52184), so returning to a parent can reopen the existing side with
	// /side.
	sideConversations map[string]*activeSideConversation
	// sidebarTabs keeps sibling side chats per parent in creation order so the
	// chooser can reopen any of them (Rust #59784).
	sidebarTabs           map[string][]*activeSideConversation
	sidebarChooserOpen    bool
	sidebarChooserParent  string
	sidebarChooserFocused bool
	// sidebarHidden retains the pane's semantic content while removing its
	// layout and focus. A collapsed header can restore this exact content.
	sidebarHidden bool
	sidebarChoice int
	// sidebarChooserPainted records the semantic row map and selection the
	// terminal last displayed. Keyboard activation compares it with the live
	// chooser so an async refresh cannot retarget Enter before the next frame.
	sidebarChooserPainted sidebarChooserPaintedInputState
	// sidebarChoices caches the saved side chats from the last discovery, and
	// sidebarPrompts the latest user prompt per visible chat (Rust #60319).
	sidebarChoices        []SideChatChoice
	sidebarPrompts        map[string]string
	sidebarPromptsRequest uint64
	// sidebarFiles is the chooser's Files inventory (Rust sidebar_files::Files),
	// together with the workspace and preview constraints its rows paint.
	sidebarFiles                  []markdown.SidebarFileLink
	sidebarFilesLoading           bool
	sidebarFilesCwd               string
	sidebarFilePreviewUnavailable string
	sidebarFilesRequest           uint64
	// pendingSidebarOpens queues `open_in_codex` previews whose calling thread
	// is not visible yet (Rust #63184).
	pendingSidebarOpens map[string][]sidebarOpenRequest
	// sidebarDocuments keeps the file previews opened from the chooser, in tab
	// order per parent conversation (Rust SidebarPane::documents + tabs).
	// sidebarDocumentActive is the preview the pane shows, or empty when the
	// chooser owns it again.
	sidebarDocuments       map[string][]*sidebarDocumentTab
	sidebarDocumentActive  string
	sidebarDocumentCounter uint64
	// sidebarPromotedFiles keeps completed patch and image paths per parent so
	// reopening the chooser still lists them (Rust notice_sidebar_file_item).
	sidebarPromotedFiles map[string][]markdown.SidebarFileLink
	// sidebarOpenedFiles keeps the previews a parent opened, so the Files group
	// still lists them after the tab closes (Rust SidebarPane::opened_files).
	sidebarOpenedFiles map[string][]markdown.SidebarFileLink
	// sidebarChooserScroll mirrors Rust ChooserScroll: the wheel can move the
	// viewport away from the keyboard selection.
	sidebarChooserScroll    sidebarChooserScroll
	sidebarShowingFilePath  bool
	sidebarFilePathScroll   int
	sidebarDiscovery        SideChatDiscoveryKind
	sidebarDiscoveryRetry   bool
	sidebarDiscoveryError   string
	sidebarDiscoveryRequest uint64
	// sidebarDiscoveryStarted anchors the chooser's loading glyph frames so the
	// spinner matches Rust motion::loading_glyph.
	sidebarDiscoveryStarted time.Time
	// sidebarTabHover is the tab index the pointer is over, or -1 (Rust #59928).
	sidebarTabHover int
	// sidebarChooserHover is the chooser row index the pointer is over, or -1
	// (Rust sidebar_chooser.rs `SidebarStyle::hovered_choice`).
	sidebarChooserHover int
	// sidebarAgentTrees tracks each primary conversation's spawn tree so the
	// chooser can list subagents and their statuses (Rust #62149
	// sidebar_subagents::Overview).
	sidebarAgentTrees map[string]*sidebarAgentTree
	// pendingSidebarSubagent records a transcript load started from the
	// Subagents list; its AgentSwitchResultMsg opens the watch-only pane
	// instead of switching the main conversation (Rust #62157).
	pendingSidebarSubagent *sidebarSubagentOpen
	// sidePaneThreadLinks holds the saved-conversation links painted in the
	// passive side pane, in absolute frame coordinates, so a Ctrl-click inside
	// a watch-only reader opens the linked agent (Rust #62159's unfocused-pane
	// source).
	sidePaneThreadLinks map[int][]regionThreadLink
	sidebarAgentRequest uint64
	// pendingSideTabCloseThreadID holds the tab waiting on the close
	// confirmation, so a replaced dialog cannot close a different chat.
	pendingSideTabCloseThreadID string
	// sideOpenRequest supersedes saved-chat attach requests so only the latest
	// completion switches conversations (Rust #60599).
	sideOpenRequest int
	// sideOpeningThreadID is the saved chat the chooser is preparing.
	sideOpeningThreadID string
	// sideOpenState mirrors Rust sidebar_chooser::OpenState: the chooser keeps
	// the pending target while it waits, loads, or fails so the row can paint
	// "Waiting to open…" / "Opening…" / "Retry · {error}".
	sideOpenState   sideOpenState
	sideOpenError   string
	sideOpenStarted time.Time
	// sideOpenFlights are the saved-chat attaches still running, keyed by
	// parent+child (Rust saved_openings.active). Rust allows two at a time and
	// parks the next target in OpenState::Waiting.
	sideOpenFlights map[string]*sideOpenFlight
	// sideOpenQueued is the target parked in OpenState::Waiting until a flight
	// releases its slot (Rust waiting_saved_chat -> StartQueuedSavedChat).
	sideOpenQueued *sideOpenTarget
	// sidebarAddHover highlights the trailing "+" while the pointer is on it
	// (Rust #60319 hover target for the add button).
	sidebarAddHover bool
	// sidebarHideHover/sidebarRestoreHover highlight visibility controls.
	sidebarHideHover    bool
	sidebarRestoreHover bool
	// sidebarRestore* records the exact collapsed-header hit target.
	sidebarRestoreRow   int
	sidebarRestoreStart int
	sidebarRestoreEnd   int
	// sidebarTabStripTop is the painted screen row of the sidebar tab strip, or
	// -1 when nothing paints one (Rust #59928 sidebar_tab_strip.rs hit). The
	// strip owns the pane's first row, so the renderer records where that row
	// landed and the pointer hit test reads it back instead of assuming row 0.
	sidebarTabStripTop int
	// sidebarPress is the sidebar control a pointer pressed down on and has not
	// released over yet (Rust App::sidebar_press). Rust activates a tab, the
	// add button or a chooser row only when the release lands on the same
	// painted target, so a drag never fires the control it started on.
	sidebarPress *sidebarPress
	// shortcutHUDArea is the last full-frame guide area. Pointer routing uses
	// the same rectangle the renderer painted, so the guide owns covered cells.
	shortcutHUDArea shortcutHUDRect
	// sideDividerHover accents the pane divider while the pointer is over it
	// (Rust app/link_hover.rs PointerShape::Resize -> side_pane::paint_divider).
	sideDividerHover           bool
	abandonedSideThreads       map[string]struct{}
	sideStartPending           bool
	statusControls             *chatwidget.StatusControlsState
	statusLineConfiguredByUser bool
	// statusLineProvider is the live local `tui.status_line_provider` choice.
	statusLineProvider *config.StatusLineProviderSelection
	// statuslineProviderChange is the selection a pending save moves from and
	// to, kept until the write lands so `/statusline` can report the change kind
	// (Rust save_status_line_provider's `previous`/`provider` pair).
	statuslineProviderChange *statuslineProviderChange
	// statusLineExtension carries prepared provider-supplied status content
	// (Rust StatusLine extension variant). Native configured status lines stay
	// on the span renderer when this is nil.
	statusLineExtension *bottompane.StatusLine
	// statuslineProviderRead is the footer read bound to the displayed thread,
	// saved provider, and working directory (Rust ActiveStatuslineRead, #61979).
	statuslineProviderRead *activeStatuslineProviderRead
	// statuslineFeatureEnabled is the custom status line gate this launch read
	// from the connected app server's effective configuration (Rust #62387
	// ChatWidget::statusline_feature_enabled). It is deliberately not re-read
	// from featureSettings, so saving the /experimental toggle or reloading local
	// status line preferences only takes effect on the next launch.
	statuslineFeatureEnabled bool

	// appServerDisconnected records Rust #63258's offline composer state: the
	// transport failed, so only local commands run and the slash popup explains
	// which commands need the server.
	appServerDisconnected bool
	// reconnectFailed records that the transport is offline and no attempt is
	// running, so Ctrl+R may start one (Rust #63599 can_retry_reconnect).
	reconnectFailed bool
	// reconnectAttemptThreadID names the conversation a running Ctrl+R
	// attempt is rejoining.
	reconnectAttemptThreadID string
	// reconnectAutoDeadline bounds the automatic reconnect loop started at
	// disconnect (Rust #63599 reconnect(): one shared 120-second budget).
	reconnectAutoDeadline time.Time
	// reconnectAutoAttempts counts the delayed attempts spent in that budget.
	reconnectAutoAttempts int
	// reconnectAutoGeneration invalidates a scheduled attempt after a manual
	// retry, a success or a newer disconnect.
	reconnectAutoGeneration int
	// reconnectAttemptStarted drives the elapsed timer shown only while a
	// reconnect attempt runs (Rust #63599).
	reconnectAttemptStarted time.Time
	// statuslineDisconnected hides provider content while the app-server
	// transport is down (Rust #61985 statusline_disconnected): reads would only
	// fail, so the built-in status line takes the footer until a new session
	// attaches.
	statuslineDisconnected  bool
	statuslineProviderToken uint64
	statuslineProviderReady *statuslineReadyGate
	// statuslinePickedProvider is the provider object the /statusline picker handed
	// back for the next reader (Rust provider_from_picker). It is consumed once and
	// only when it still matches the saved selection.
	statuslinePickedProvider      *StatuslineProvider
	onResolveStatuslineProvider   func(context.Context, StatuslineProviderReadRequest) (StatuslineProvider, error)
	onReadStatuslineProvider      func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error)
	onDiscoverStatuslineProviders StatuslineProviderDiscoveryFunc
	// statuslinePicker is the open /statusline provider picker (Rust #61988).
	statuslinePicker     *statuslineProviderPickerState
	statuslinePickerScan uint64
	// threadSettingsConfirmed mirrors Rust's flag of the same name: approval and
	// service-tier values stay out of the provider snapshot until the server has
	// reported the thread's settings.
	threadSettingsConfirmed   bool
	statusSurfaceOverrides    statusSurfaceOverrides
	lastTerminalTitleSequence string
	// Time-varying terminal-title animation state (Rust #46832): progress
	// drives the working spinner and title drives the blocked prefix blink.
	terminalTitleSpinnerText     string
	terminalTitleActionRequired  bool
	terminalTitleActionHidden    bool
	terminalTitleAnimationOrigin time.Time
	terminalTitleAnimationReady  bool
	rateLimitSnapshots           map[string]chatwidget.RateLimitSnapshot
	approvalsReviewer            chatwidget.ApprovalsReviewer
	permissionRequirements       chatwidget.PermissionRequirements
	pullRequestPermissionContext string
	permissionItems              []chatwidget.PermissionMenuItem
	pendingPermissionItem        *chatwidget.PermissionMenuItem
	pendingPermissionSessionOnly bool
	// pendingPermissionProfileArgs is the inline `/permissions` request waiting
	// for the server catalog (Rust InlinePermissionProfileSelection::Discovering).
	pendingPermissionProfileArgs string
	hideFullAccessWarning        bool
	experimentalItems            []chatwidget.ExperimentalFeatureOption
	// experimentalFeaturesStatus is the popup's discovery status line and
	// experimentalFeaturesGeneration guards stale catalog reads (Rust
	// ExperimentalFeaturesView discovery_status/catalog_rx).
	experimentalFeaturesStatus     string
	experimentalFeaturesGeneration uint64
	// pendingExperimentalFeatureUpdates holds the requested enablement of an
	// in-flight /experimental save so the readback can warn when a higher-priority
	// setting overrides it (Rust experimental_features::write readback).
	pendingExperimentalFeatureUpdates map[string]bool
	// experimentalFeatureBaseline is the popup's save baseline (Rust
	// initial_enabled), experimentalFeatureUnconfirmed keeps the rows whose save is
	// not yet confirmed for an explicit retry, and experimentalFeaturesSaving
	// guards a second save while one is in flight.
	experimentalFeatureBaseline    map[string]bool
	experimentalFeatureUnconfirmed []string
	experimentalFeaturesSaving     bool
	currentGoal                    *appserver.Goal
	// threadGoals keeps the last observed goal per thread. The TUI displays one
	// thread at a time and side conversations are ephemeral forks with no goal
	// state, so the parent thread's goal must not leak into a side transcript.
	threadGoals           map[string]*appserver.Goal
	goalStatusTickActive  bool
	goalObservedAt        time.Time
	pendingGoalObjective  string
	hasChatGPTAccount     bool
	accountEmailRequestID string
	// accountPlanType is the plan the signed-in account reports and
	// quotaPlanType is the plan a full Codex quota read confirmed. The effective
	// chatGPTPlanType prefers the quota plan so thread usage bills with the plan
	// that actually serves requests (Rust #61978).
	accountPlanType                  string
	quotaPlanType                    string
	chatGPTPlanType                  string
	availableRateLimitResetCredits   *int64
	nextUsageRequestID               uint64
	nextThreadNameSuggestionID       uint64
	automaticThreadTitlePending      bool
	automaticThreadTitleThreadID     string
	automaticThreadTitleExpected     string
	automaticThreadTitleEpoch        atomic.Uint64
	onGenerateCloudThreadTitle       CloudTitleGenerateFunc
	onSaveCloudThreadName            CloudThreadNameSaveFunc
	cloudTitleSaves                  *cloudTitleSavesState
	pendingTokenActivityRequestID    uint64
	pendingRateLimitResetRequestID   uint64
	pendingRateLimitResetForPopup    bool
	pendingRateLimitResetPostConsume bool
	nextDiffRequestID                uint64
	pendingDiffRequestID             uint64
	nextGoalRequestID                uint64
	pendingGoalRequestID             uint64
	nextSettingsRequestID            uint64
	pendingSettingsRequestID         uint64
	submitted                        []string
	inputHistory                     []string
	inputHistoryElements             [][]ComposerTextElement
	inputHistoryIndex                int
	inputHistoryDraft                string
	inputHistoryDraftElements        []ComposerTextElement
	inputHistoryActive               bool
	// inputHistoryBash records, per history entry, whether it was submitted from
	// shell mode (Rust #58412 keeps is_bash_mode with the draft) so recall restores
	// a literal leading `!` for ordinary messages.
	inputHistoryBash []bool
	// inputHistoryDraftBash is the shell mode of the draft saved when recall began.
	inputHistoryDraftBash        bool
	historySearch                *composerhistory.HistorySearchSession
	historySearchElements        []ComposerTextElement
	historySearchPreviewText     string
	historySearchAttachments     []bottompane.ComposerAttachment
	historySearchMentionBindings []string
	submitRequests               []SubmitRequest
	queued                       []queuedSubmission
	threadQueuedInput            map[string]queuedThreadInput
	threadQuestionStates         map[string]threadAsyncQuestionState
	resumedQueueThreadID         string
	pendingSteers                []pendingSteerSubmission
	steerInterruptThreadID       string
	steerInterruptTurnID         string
	// cloudResyncThreadID is the Cloud conversation whose history is being
	// refetched; live events for it wait in cloudResyncHeldEvents instead of
	// repainting a transcript the fetch is about to replace (Rust #63211).
	cloudResyncThreadID   string
	cloudResyncHeldEvents []protocol.ThreadEvent
	// cloudStreamDisconnectedThreadID holds submitted input while the Cloud
	// reply stream of that conversation is being reopened (Rust #60969).
	cloudStreamDisconnectedThreadID string
	// pendingSteersThreadID is the thread that owns pendingSteers. Steers for
	// other threads are parked in threadPendingSteers, mirroring Rust #42451's
	// per-thread ThreadInputState snapshots.
	pendingSteersThreadID    string
	threadPendingSteers      map[string][]pendingSteerSubmission
	rejectedSteers           []queuedSubmission
	editorActive             bool
	toolCalls                map[string]*toolCallDisplayState
	pendingApprovalDecisions []ApprovalDecisionMsg
	mcpToolCalls             map[string]*mcpToolCallDisplayState
	webSearches              map[string]*webSearchDisplayState
	renderedFileChanges      map[string]bool
	activeProposedPlans      map[string]*proposedPlanDisplayState
	latestProposedPlan       string
	sawProposedPlanThisTurn  bool
	startedThreadIDs         map[string]bool
	completedThreadIDs       map[string]bool
	pendingThreadName        bool
	taskStartedAt            time.Time
	// statusIndicatorHidden mirrors Rust bottom_pane::hide_status_indicator: a
	// streamed assistant tail owns the surface, so the inline working row is
	// removed until tool activity or commentary completion re-shows it.
	statusIndicatorHidden bool
	// lastTurnElapsedSeconds holds the pause-aware turn clock captured when the
	// completion notification arrives. The local runner emits turn.completed
	// before TurnCompletedMsg, and marking the turn idle resets taskStartedAt;
	// the captured value lets the completion footer keep Rust's "Worked for …".
	lastTurnElapsedSeconds *int64
	// statusTimer is the pause-aware clock independent of the optional status
	// row (Rust #41913).
	statusTimer codextui.StatusTimer
	// statusRowTickActive is true while the status row's frame chain is live.
	// Rust #67981 stops it entirely while animations are disabled.
	statusRowTickActive bool
	// hookRunDeadlines tracks each hook's 300ms reveal delay so fast hooks stay
	// hidden and concurrent hooks share one summary (Rust #42118).
	hookRunDeadlines map[string]time.Time
	// leaderChordPending tracks a pressed leader prefix waiting for a
	// completion key (Rust #54381 open_presets).
	leaderChordPending   bool
	leaderChordStartedAt time.Time
	// leaderChordPrefix is the pressed leader key, painted by the shared
	// shortcut guide while the completion is pending (Rust #60637).
	leaderChordPrefix     string
	leaderChordCompletion string
	leaderChordAction     string
	leaderChordActions    map[string]string
	// pendingKeyChordPrefix stores the first stroke of a configured two-stroke
	// binding. activeKeyChord carries the completed chord through the current
	// key dispatch so existing keyMatches-based action handlers stay unchanged.
	pendingKeyChordPrefix  string
	pendingKeyChordStarted time.Time
	activeKeyChord         string

	composerPasteEnterUntil *time.Time
	// composerPasteBurst mirrors Rust's PasteBurst for the main composer: a
	// rapid unbracketed paste arrives as individual rune events, so the burst
	// detector keeps newlines inside the paste instead of submitting them.
	composerPasteBurst bottompane.PasteBurst
	// composerLastCharAt is when the composer last received a character event,
	// mirroring Rust PasteBurst's plain-char timestamp (Rust #45454): a Tab that
	// follows a short prefix - including a single Unicode rune inserted without a
	// held first character - still belongs to the paste burst.
	composerLastCharAt *time.Time
	// suppressImagePasteUntil mirrors Rust #51411: legacy terminals report key
	// auto-repeat as new presses, so an image-paste burst is suppressed within a
	// sliding 250 ms window that refreshes after each suppressed press and after
	// a paste. Any other key press clears the window so a fresh paste proceeds.
	suppressImagePasteUntil time.Time
	now                     func() time.Time

	onOpenTranscriptFile                   func(TranscriptFileOpenRequest) error
	documentClickRequest                   uint64
	terminalFileLinksNeedWorkspaceAfterGap bool
}

// transcriptMessageKey identifies the render inputs for a single transcript
// message. Two messages with the same key always render to the same display
// lines, so an unchanged message can reuse its cached lines instead of being
// re-wrapped and re-rendered on every frame.
type transcriptMessageKey struct {
	role           codextui.MessageRole
	text           string
	rawText        string
	transcriptText string
	width          int
	themeID        string
	raw            bool
	expanded       bool
	transcriptOnly bool
	rawReasoning   bool
	imagePath      string
	hasActivities  bool
}

type transcriptMessageCacheEntry struct {
	valid bool
	key   transcriptMessageKey
	lines []string
}

// transcriptMessageRenderKey captures every message input that feeds the
// cached display lines. The layout pass and the prefix-reuse check share it so
// a cached entry can never be reused with inputs the renderer did not see.
func transcriptMessageRenderKey(message *codextui.Message, width int, themeID string, raw bool, expanded bool, showRawReasoning bool) transcriptMessageKey {
	return transcriptMessageKey{
		role:           message.Role,
		text:           message.Text,
		rawText:        message.RawText,
		transcriptText: message.TranscriptText,
		width:          width,
		themeID:        themeID,
		raw:            raw,
		expanded:       expanded,
		transcriptOnly: message.TranscriptOnly,
		rawReasoning:   showRawReasoning,
		imagePath:      message.ImagePath,
		hasActivities:  hasTranscriptActivityIDs(message.ActivityIDs),
	}
}

// hasTranscriptActivityIDs mirrors normalizeActivityIDs(...) > 0 without
// allocating: every per-frame key check would otherwise build a slice per
// activity cell.
func hasTranscriptActivityIDs(ids []string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// transcriptMessageCache stores per-message display lines indexed by message
// position. It is invalidated lazily by comparing the message key: a message
// whose content or render inputs changed is re-rendered, while unchanged
// messages reuse their cached lines. This keeps the per-frame cost of a
// streaming turn proportional to the changed message instead of the whole
// history (Rust parity: committed history cells cache their display lines).
type transcriptMessageCache struct {
	messages []transcriptMessageCacheEntry
	// messagesRevision is the State revision observed when the cache was last
	// filled. Every transcript mutation bumps it, so an unchanged revision lets
	// a frame skip the O(messages) key scan entirely (Rust's cell cache checks
	// the cell revision rather than re-fingerprinting the whole transcript).
	messagesRevision uint64
	messagesState    *codextui.State
	revisionValid    bool
	imageFiles       []transcriptImageFileState
	// layoutGeneration increments whenever a frame rebuilds the row layout.
	// The idle path can then tell a cache hit from a rebuilt tail without
	// materializing the transcript text.
	layoutGeneration uint64
	// layout memoizes the joined transcript, its message ranges, and its image
	// placements. It is validated by the same revision/key fast path as the
	// line cache, so it can only be reused when nothing that feeds the layout
	// changed; the win is skipping the per-message join on a static frame.
	layout transcriptLayoutCacheEntry
	// rangesOnly memoizes renderTranscriptMessagesWithRanges, the image-free
	// projection used by the pinned prompt header on every frame. Only message
	// render inputs and layout flags take part in its key, which is exactly the
	// contract of that projection (no image resolution, no disclosure rows).
	rangesOnly rangesOnlyCacheEntry
}

type transcriptLayoutCacheEntry struct {
	valid              bool
	variant            string
	width              int
	themeID            string
	raw                bool
	expandedHistory    bool
	expandedKey        string
	cwd                string
	rawReasoning       bool
	cloudDocuments     bool
	disclosureControls bool
	hideStartupTips    bool
	generation         uint64
	content            string
	contentValid       bool
	ranges             [][2]int
	plans              []transcriptImagePlan
	lines              []string
	// rowStarts record where each message's painted rows begin so a rebuild can
	// reuse the unchanged prefix and only re-lay out the changed cell.
	rowStarts []int
	// groupable[i] carries the user-prompt grouping context after message i so
	// a resumed rebuild continues the same grouping decision.
	groupable []bool
}

type rangesOnlyCacheEntry struct {
	valid           bool
	width           int
	themeID         string
	raw             bool
	expandedHistory bool
	cwd             string
	rawReasoning    bool
	content         string
	ranges          [][2]int
}

type toolCallDisplayState struct {
	ID               string
	CallID           string
	ToolName         string
	Input            string
	MessageIndex     int
	StartedAt        time.Time
	ExecSource       execcell.ExecCommandSource
	Completed        bool
	PlanUpdate       bool
	DeclinedApproval bool
}

type backgroundCommandDisplayState struct {
	Cell         execcell.ExecCell
	MessageIndex int
}

type mcpToolCallDisplayState struct {
	ID           string
	Invocation   historycell.McpInvocation
	MessageIndex int
}

type webSearchDisplayState struct {
	ID           string
	MessageIndex int
}

type proposedPlanDisplayState struct {
	Text         strings.Builder
	MessageIndex int
}

func NewModel(state *codextui.State, options Options) *Model {
	if state == nil {
		state = codextui.NewState(nil)
	}
	// Rust #54681: a picker and the session-start path must agree on the
	// backend that owns a selected thread ID. Fresh startup keeps the
	// launch-owner identity; a remote TUI passes its own.
	if options.BackendID.IsZero() {
		options.BackendID = codextui.ProcessBackendID()
	}
	// Rust #49145: the /status card drops the reasoning summaries setting while a
	// server connection (remote server or local background daemon) owns the model
	// settings; the app attaches that connection kind to the tea options
	// (app/remote_tui.go sets LocalDaemonSession / RemoteAppServer).
	// Rust #62905: the /config reasoning-summary row renders the connected
	// app server's effective value, which the host seeds from config/read.
	if summary := strings.TrimSpace(options.ReasoningSummary); summary != "" {
		state.ReasoningSummary = summary
	}
	state.ReasoningSummaryAvailable = state.ReasoningSummaryAvailable || options.ReasoningSummaryAvailable
	state.RemoteConnection = options.LocalDaemonSession || options.RemoteAppServer
	if state.RemoteConnection {
		state.ServerConnection = &codextui.ServerConnectionStatus{
			Address:     strings.TrimSpace(options.ServerAddress),
			Version:     strings.TrimSpace(options.ServerVersion),
			LocalDaemon: options.LocalDaemonSession,
		}
	}
	// Rust #51500: the pinned-section discovery and the pin/unpin request are the
	// TUI's own flow, driven by one injected app-server request function. Hosts
	// that implement either callback directly keep it.
	pinnedThreads := options.OnAgentsOverviewPinnedThreads
	togglePin := options.OnAgentsOverviewTogglePin
	toggleDevicePin := options.OnAgentsOverviewToggleDevicePin
	devicePins := options.OnAgentsOverviewDevicePins
	discoverDevicePins := options.OnAgentsOverviewDiscoverDevicePins
	if options.OnAgentsOverviewPinRequest != nil {
		if pinnedThreads == nil {
			pinnedThreads = PinnedThreadsReader(options.OnAgentsOverviewPinRequest)
		}
		if togglePin == nil {
			togglePin = PinToggler(options.OnAgentsOverviewPinRequest)
		}
	}
	composer := textarea.New()
	composer.Prompt = "\u203a "
	composer.Placeholder = firstNonEmpty(options.Placeholder, "Ask Codex to do anything")
	composer.ShowLineNumbers = false
	composer.CharLimit = 0
	applyComposerTextareaStyles(&composer)
	composer.SetHeight(defaultComposerHeight)
	composer.SetWidth(defaultWidth)
	composer.Focus()
	transcript := newTranscriptViewport(defaultWidth, defaultHeight-defaultComposerHeight-2)
	// Rust #50209: the wheel moves one row per event, scaled by the configurable
	// `tui.mouse_scroll_speed` with fractional accumulation, so the viewport's
	// own fixed three-row wheel handling stays off.
	transcript.MouseWheelEnabled = false
	clipboardWrite := options.OnClipboardWrite
	if clipboardWrite == nil {
		clipboardWrite = defaultClipboardWrite()
	}
	clipboardWriteRich := options.OnClipboardWriteRich
	if clipboardWriteRich == nil && options.OnClipboardWrite == nil {
		clipboardWriteRich = defaultRichClipboardWriter(clipboardWrite)
	}
	clipboardRead := options.OnClipboardRead
	if clipboardRead == nil {
		clipboardRead = defaultClipboardRead()
	}
	clipboardForward := options.OnClipboardForward
	if clipboardForward == nil {
		clipboardForward = codextui.WriteTerminalClipboard
	}
	var clipboardEnvironment *codextui.ClipboardEnvironment
	if options.ClipboardEnvironment != nil {
		value := *options.ClipboardEnvironment
		clipboardEnvironment = &value
	}

	model := &Model{
		ThreadViews:                  newThreadViews(options.BackendID, transcript, options.MouseScrollSpeed, options.LoadOlderHistory),
		State:                        state,
		backendID:                    options.BackendID,
		cloudBackends:                initialCloudBackends(options),
		terminalSizeContext:          cloneStringMapTea(options.TerminalSizeContext),
		terminalSizeExporter:         options.TerminalSizeExporter,
		terminalSizeAnalyticsEnabled: cloneBoolPtrTea(options.TerminalSizeAnalyticsEnabled),
		statuslineMetrics:            options.StatuslineMetrics,
		terminalSizeReader:           options.TerminalSizeReader,
		terminalSizeSettleDelay:      options.TerminalSizeSettleDelay,
		terminalSizeRecorder:         options.OnTerminalSizeObservation,
		Styles:                       applyThemeAccent(resolveStyles(options.TUIThemeStyles), options.TUITheme),
		Composer:                     newComposerComponent(options.Placeholder),
		StatusBar:                    newStatusBarComponent(),
		legacyVimEscapeRecovery:      legacyVimEscapeRecoverySupported(),
		vimModeDefault:               options.StartInVimMode,
		vimMode:                      options.StartInVimMode,
		vimInsert:                    options.StartInVimMode,
		resumeCWD:                    normalizeResumeCWD(options.ResumeCWD),
		remoteCWDOverride:            strings.TrimSpace(options.RemoteCWDOverride),
		explicitCWDOverride:          strings.TrimSpace(options.ExplicitCWDOverride),
		mouseScrollSpeed:             codextui.NormalizeMouseScrollSpeed(options.MouseScrollSpeed),
		composer:                     composer,
		noAltScreen:                  options.NoAltScreen,
		ownedScreen:                  options.usesOwnedScreen(),
		alternateScroll:              newAlternateScrollState(),
		mouseCaptureActive:           options.usesOwnedScreen(),
		composerTopRow:               -1,
		composerTextTopRow:           -1,
		quickDials:                   cloneTUIPresets(options.QuickDials),
		presetSetReadOnly:            cloneBoolMapTea(options.PresetSetReadOnly),
		presetClearReadOnly:          cloneBoolMapTea(options.PresetClearReadOnly),
		localSettings: LocalSettings{
			Tui: SettingsWriteResult{
				ReasoningSummary:          strings.TrimSpace(options.ReasoningSummary),
				ReasoningSummaryAvailable: options.ReasoningSummaryAvailable,
				QuickDials:                cloneTUIPresets(options.QuickDials),
				PresetSetReadOnly:         cloneBoolMapTea(options.PresetSetReadOnly),
				PresetClearReadOnly:       cloneBoolMapTea(options.PresetClearReadOnly),
			},
			AlternateScreen: options.NoAltScreen,
		},
		quickDialWriteSlot:      -1,
		terminalFocused:         true,
		statusStyle:             lipgloss.NewStyle().Bold(true),
		footerStyle:             secondaryFooterStyle(),
		bottomStyle:             lipgloss.NewStyle(),
		modelPickerOpts:         codextui.ConstrainServerServiceTierOptions(append([]codextui.ModelPickerOption(nil), options.ModelPickerOptions...), options.ServiceTierRequirements),
		serviceTierCommands:     serviceTierCommandsForPolicy(options.FeatureSettings, constrainServiceTierCommandsByRequirements(options.ServiceTierRequirements, options.ServiceTierCommands)),
		savedServiceTier:        strings.TrimSpace(state.ServiceTier),
		serviceTierRequirements: options.ServiceTierRequirements,
		serverOwnedSettings:     options.ServerOwnedSettings,
		cloudDocuments:          options.ServerOwnedSettings,
		sessionItems:            append([]codextui.SessionSummary(nil), options.SessionPickerItems...),
		sessionCWD:              strings.TrimSpace(options.SessionPickerCWD),
		backendOverrides:        map[codextui.BackendID]backendRuntimeOverrides{},
		baselineOverrides: backendRuntimeOverrides{
			CWD:               strings.TrimSpace(firstNonEmpty(options.SessionPickerCWD, state.CWD)),
			ApprovalPolicy:    strings.TrimSpace(state.ApprovalPolicy),
			ApprovalsReviewer: strings.TrimSpace(state.ApprovalsReviewer),
			PermissionProfile: strings.TrimSpace(normalizePermissionProfileID(state.Sandbox)),
		},
		profile:                            strings.TrimSpace(options.Profile),
		sessionPickerLoadNotice:            strings.TrimSpace(options.SessionPickerNotice),
		sessionPickerDensity:               normalizeSessionPickerDensityTea(options.SessionPickerView),
		agentsOverviewGrouping:             agentsoverview.ParseGroupingConfig(options.AgentsOverviewGrouping),
		backgroundProcesses:                cloneUnifiedExecProcessDetails(options.BackgroundProcesses),
		mcpServers:                         cloneMcpServerStatuses(options.MCPServers),
		onReadMCPInventory:                 options.OnReadMCPInventory,
		onStartMCPLogin:                    options.OnStartMCPLogin,
		activeMCPLoginIDs:                  map[string]string{},
		mcpLoginResultsByThread:            map[string][]MCPLoginCompletedMsg{},
		onListModels:                       options.OnListModels,
		onListModelsScoped:                 options.OnListModelsScoped,
		defaultModelProvider:               strings.TrimSpace(options.DefaultModelProvider),
		pendingMCPInventoryMessageIndex:    -1,
		mcpStartup:                         chatwidget.NewMcpStartupRoundState(),
		initialMessages:                    options.InitialMessages,
		featureSettings:                    cloneBoolMapTea(options.FeatureSettings),
		statuslineFeatureEnabled:           statuslineFeatureEnabledForLaunch(options),
		multiAgentV2MaxConcurrentThreads:   options.MultiAgentV2MaxConcurrentThreads,
		daybreakEnabled:                    daybreakFeatureEnabledForAccount(options.FeatureSettings, options.HasChatGPTAccount, state.AccountDisplay) && options.DaybreakDefault,
		disablePasteBurst:                  options.DisablePasteBurst,
		windowsTerminalMappedInput:         options.WindowsTerminalMappedInput,
		personality:                        initialPersonality(state, options.Personality),
		tuiTheme:                           strings.TrimSpace(options.TUITheme),
		tuiPet:                             normalizePetIDTea(options.TUIPet),
		onSubmit:                           options.OnSubmit,
		onSubmitRequest:                    options.OnSubmitRequest,
		onPrepareFreshPlan:                 options.OnPrepareFreshPlan,
		onUserShellCommand:                 options.OnUserShellCommand,
		onSteerRequest:                     options.OnSteerRequest,
		onInterrupt:                        options.OnInterrupt,
		onInterruptMCPStartup:              options.OnInterruptMCPStartup,
		localDaemonSession:                 options.LocalDaemonSession,
		daemonCLIExecutable:                strings.TrimSpace(options.DaemonCLIExecutable),
		daemonCLIVersion:                   strings.TrimSpace(options.DaemonCLIVersion),
		daemonCLIPackage:                   options.DaemonCLIPackage,
		daemonVersion:                      strings.TrimSpace(options.DaemonVersion),
		daemonManaged:                      options.DaemonManaged,
		daemonUpdatesBlockedReason:         strings.TrimSpace(options.DaemonUpdatesBlockedReason),
		remoteControlRun:                   options.RemoteControlRun,
		remoteAppServer:                    options.RemoteAppServer,
		localSession:                       options.LocalSession,
		animationsEnabled:                  options.AnimationsEnabled == nil || *options.AnimationsEnabled,
		conversationInset:                  options.ConversationInset,
		effects:                            effectsSettingsOrDefault(options.Effects),
		statusLineUseColors:                options.StatusLineUseColors == nil || *options.StatusLineUseColors,
		questionEscBack:                    options.QuestionEscBack == nil || *options.QuestionEscBack,
		asyncQuestions:                     *bottompane.NewAsyncQuestions(),
		worktreesEnabled:                   options.WorktreesEnabled,
		localWorktreeOperations:            options.LocalWorktreeOperations,
		worktreeSettings:                   options.WorktreeSettings,
		worktreeRepoCheck:                  options.WorktreeRepositoryAvailable,
		onWorktreeOwnerLookup:              options.OnWorktreeOwnerLookup,
		onStartManagedWorktree:             options.OnStartManagedWorktree,
		onManagedWorktreeChanged:           options.OnManagedWorktreeChanged,
		onListPermissionProfiles:           options.OnListPermissionProfiles,
		onListModelProviders:               options.OnListModelProviders,
		onWriteModelProviderConfig:         options.OnWriteModelProviderConfig,
		onSetModelProviderDefault:          options.OnSetModelProviderDefault,
		providerClientOverride:             strings.TrimSpace(options.ModelProviderClientOverride),
		sideWidthPercent:                   options.SidebarWidthPercent,
		maxConversationWidth:               options.MaxConversationWidth,
		onListCollaborationModes:           options.OnListCollaborationModes,
		onUpdateThreadPermissions:          options.OnUpdateThreadPermissions,
		terminalSize:                       options.TerminalSize,
		sizeMonitorEnabled:                 terminalSizeMonitorNeeded(runtime.GOOS, os.Getenv),
		agentsOverviewEmbedded:             options.AgentsOverviewEmbedded,
		viewNavigation:                     newViewNavigation(),
		onAgentsOverviewRefresh:            options.OnAgentsOverviewRefresh,
		onAgentsOverviewSearch:             options.OnAgentsOverviewSearch,
		onAcknowledgeThreadRead:            options.OnAcknowledgeThreadRead,
		onAgentsOverviewUsage:              options.OnAgentsOverviewUsage,
		agentsOverviewUsage:                map[string]*agentsOverviewUsageEntry{},
		onAgentsOverviewNewSession:         options.OnAgentsOverviewNewSession,
		onAgentsOverviewNewWorktree:        options.OnAgentsOverviewNewWorktree,
		onAgentsOverviewStop:               options.OnAgentsOverviewStop,
		onAgentsOverviewRename:             options.OnAgentsOverviewRename,
		onAgentsOverviewArchive:            options.OnAgentsOverviewArchive,
		onAgentsOverviewDelete:             options.OnAgentsOverviewDelete,
		onAgentsOverviewPinnedThreads:      pinnedThreads,
		onAgentsOverviewTogglePin:          togglePin,
		onAgentsOverviewToggleDevicePin:    toggleDevicePin,
		onAgentsOverviewDevicePins:         devicePins,
		onAgentsOverviewDiscoverDevicePins: discoverDevicePins,
		analyticsChats:                     options.OnAnalyticsChats,
		analyticsTaskThreads:               options.OnAnalyticsTaskThreads,
		agentsOverviewDrafts:               map[string]string{},
		onExternalEditor:                   options.OnExternalEditor,
		externalEditorDirectory:            options.OnExternalEditorDirectory,
		keymapConfig:                       options.KeymapConfig.Clone(),
		onKeymapEdit:                       options.OnKeymapEdit,
		onModalResponse:                    options.OnModalResponse,
		onAppLinkAction:                    options.OnAppLinkAction,
		onSessionAction:                    options.OnSessionAction,
		onWorkingDirectoryChange:           options.OnWorkingDirectoryChange,
		onReloadSettingsForCWD:             options.OnReloadSettingsForCWD,
		onResumeSession:                    options.OnResumeSession,
		onUnarchiveThread:                  options.OnUnarchiveThread,
		onSwitchBackendSession:             options.OnSwitchBackendSession,
		onContinueSafetyRecourse:           options.OnContinueSafetyRecourse,
		onPromptEdit:                       options.OnPromptEdit,
		onRenameThread:                     options.OnRenameThread,
		onLogout:                           options.OnLogout,
		onReadAgents:                       options.OnReadAgents,
		onSwitchAgent:                      options.OnSwitchAgent,
		onReconnectThreadApprovals:         options.OnReconnectThreadApprovals,
		backgroundThreadEvents:             map[string][]protocol.ThreadEvent{},
		backgroundThreadMessages:           map[string][]codextui.Message{},
		sideConversations:                  map[string]*activeSideConversation{},
		threadGoals:                        map[string]*appserver.Goal{},
		sidebarTabs:                        map[string][]*activeSideConversation{},
		sidebarDocuments:                   map[string][]*sidebarDocumentTab{},
		clipboardWrite:                     clipboardWrite,
		clipboardWriteRich:                 clipboardWriteRich,
		clipboardRead:                      clipboardRead,
		clipboardForward:                   clipboardForward,
		clipboardEnvironment:               clipboardEnvironment,
		clipboardSetupTimeout:              5 * time.Second,
		rightClickPasteMode:                tuiapp.ParseRightClickPasteMode(options.RightClickPaste),
		copyOnSelectMode:                   normalizeCopyOnSelectMode(options.CopyOnSelect),
		copyOnSelectClear:                  options.CopyOnSelectClearSelection,
		rightClickPasteEnv:                 detectRightClickPasteEnvironment(),
		onExportTranscript:                 options.OnExportTranscript,
		onGenerateRecap:                    options.OnGenerateRecap,
		onSuggestThreadName:                options.OnSuggestThreadName,
		onGenerateCloudThreadTitle:         options.OnGenerateCloudThreadTitle,
		onSaveCloudThreadName:              options.OnSaveCloudThreadName,
		cloudTitleSaves:                    &cloudTitleSavesState{},
		onUpdateDaybreak:                   options.OnUpdateDaybreak,
		onLoadTranscriptPreview:            options.OnLoadTranscriptPreview,
		onReadSessionTranscript:            options.OnReadSessionTranscript,
		onAcknowledgeSessionRead:           options.OnAcknowledgeSessionRead,
		onListSessionPickerItems:           options.OnListSessionPickerItems,
		disableAutoRecap:                   options.AutoRecap != nil && !*options.AutoRecap,
		recapPreferenceSeen:                options.Recap2026Seen,
		recapCheckCancel:                   make(chan struct{}),
		promptSuggestionsEnabled:           options.PromptSuggestions != nil && *options.PromptSuggestions,
		composerPlaceholder:                firstNonEmpty(options.Placeholder, "Ask Codex to do anything"),
		showRawReasoning:                   options.ShowRawReasoning,
		onReadTokenActivity:                options.OnReadTokenActivity,
		onReadPlanHistory:                  options.OnReadPlanHistory,
		onReadRateLimitResetCredits:        options.OnReadRateLimitResetCredits,
		onConsumeRateLimitResetCredit:      options.OnConsumeRateLimitResetCredit,
		onReadRateLimits:                   options.OnReadRateLimits,
		rateLimitSnapshotsReader:           options.OnReadRateLimitSnapshots,
		onReadThreadUsage:                  options.OnReadThreadUsage,
		onReadBackendBanner:                options.OnReadBackendBanner,
		onReadSecuritySetup:                options.OnReadSecuritySetup,
		onReadGatewayOrganizationNotice:    options.OnReadGatewayOrganizationNotice,
		onDismissGatewayOrganizationNotice: options.OnDismissGatewayOrganizationNotice,
		onBackendBannerAction:              options.OnBackendBannerAction,
		requiresOpenAIAuthOverride:         options.RequiresOpenAIAuth,
		pendingStatusRateLimitRequests:     map[uint64]pendingStatusRateLimitRequest{},
		terminalTitleWriter:                options.OnWriteTerminalTitle,
		terminalClearWriter:                terminalSequenceWriterOrDefault(options.OnClearTerminal),
		programStatusWriter:                terminalRawSequenceWriterOrDefault(options.OnWriteProgramStatus),
		notificationPost:                   options.OnPostNotification,
		notificationSettings:               notificationSettingsOrDefault(options.Notifications),
		notificationMethod:                 notificationMethodOrDefault(options.NotificationMethod),
		notificationCondition:              notificationConditionOrDefault(options.NotificationCondition),
		onReadGitDiff:                      options.OnReadGitDiff,
		diffPermissionProfileAllowed:       options.DiffPermissionProfileAllowed,
		onReadStatusLineGitSummary:         options.OnReadStatusLineGitSummary,
		onStopBackgroundTerminals:          options.OnStopBackgroundTerminals,
		onListBackgroundTerminals:          options.OnListBackgroundTerminals,
		onReadDebugConfig:                  options.OnReadDebugConfig,
		onReadGoal:                         options.OnReadGoal,
		onSetGoal:                          options.OnSetGoal,
		onClearGoal:                        options.OnClearGoal,
		onEnsureThread:                     options.OnEnsureThread,
		unusedStartupThreadID:              strings.TrimSpace(options.StartupThreadID),
		onReleaseStartupThread:             options.OnReleaseStartupThread,
		onGoalEditText:                     options.OnGoalEditText,
		onGoalDraftMaterialize:             options.OnGoalDraftMaterialize,
		onGoalContinuation:                 options.OnGoalContinuation,
		onWriteSettings:                    options.OnWriteSettings,
		onUpdateCollaborationMode:          options.OnUpdateCollaborationMode,
		onWriteMemorySettings:              options.OnWriteMemorySettings,
		onResetMemories:                    options.OnResetMemories,
		onSubmitFeedback:                   options.OnSubmitFeedback,
		onReadIDEContext:                   options.OnReadIDEContext,
		onApproveAutoReviewDenial:          options.OnApproveAutoReviewDenial,
		useMemories:                        boolPtrValueTeaDefault(options.UseMemories, true),
		generateMemories:                   boolPtrValueTeaDefault(options.GenerateMemories, true),
		feedbackEnabled:                    boolPtrValueTeaDefault(options.FeedbackEnabled, true),
		feedbackLocalSaveAvailable:         options.OnSaveFeedback != nil,
		onSaveFeedback:                     options.OnSaveFeedback,
		windowsSandboxSetup:                options.OnStartWindowsSandboxSetup,
		windowsSandboxLevel:                options.WindowsSandboxLevel,
		onReadWindowsSandboxState:          options.OnReadWindowsSandboxState,
		onOpenDesktopThread:                options.OnOpenDesktopThread,
		onDetectExternalAgent:              options.OnDetectExternalAgent,
		onImportExternalAgent:              options.OnImportExternalAgent,
		pendingExternalAgentImports:        map[string]bool{},
		onReadRolloutPath:                  options.OnReadRolloutPath,
		onVoiceConversationStart:           options.OnVoiceConversationStart,
		voiceLockDetector:                  options.VoiceLockDetector,
		onVoiceNotifications:               options.OnVoiceNotifications,
		onVoiceApplyAnswer:                 options.OnVoiceApplyAnswer,
		onVoiceCloseHelper:                 options.OnVoiceCloseHelper,
		onVoiceSetMicrophoneMuted:          options.OnVoiceSetMicrophoneMuted,
		onVoicePeaks:                       options.OnVoicePeaks,
		onVoiceSettings:                    options.OnVoiceSettings,
		onVoiceSaveVoice:                   options.OnVoiceSaveVoice,
		onVoiceListDevices:                 options.OnVoiceListDevices,
		onVoiceSaveDevice:                  options.OnVoiceSaveDevice,
		onVoiceSaveInputChannel:            options.OnVoiceSaveInputChannel,
		onVoiceAppendSpeech:                options.OnVoiceAppendSpeech,
		onReadHooks:                        options.OnReadHooks,
		onWriteHookConfig:                  options.OnWriteHookConfig,
		onReadPlugins:                      options.OnReadPlugins,
		onReadPlugin:                       options.OnReadPlugin,
		onInstallPlugin:                    options.OnInstallPlugin,
		onUninstallPlugin:                  options.OnUninstallPlugin,
		onWritePluginEnabled:               options.OnWritePluginEnabled,
		onAddMarketplace:                   options.OnAddMarketplace,
		onRemoveMarketplace:                options.OnRemoveMarketplace,
		onUpgradeMarketplace:               options.OnUpgradeMarketplace,
		onOpenPluginURL:                    options.OnOpenPluginURL,
		onOpenURL:                          options.OnOpenURL,
		onOpenTranscriptFile:               options.OnOpenTranscriptFile,
		onPrimarySelectionWrite:            options.OnPrimarySelectionWrite,
		onPrimarySelectionRead:             options.OnPrimarySelectionRead,
		onPrimarySelectionRelease:          options.OnPrimarySelectionRelease,
		onFetchStartupAnnouncement:         options.OnFetchStartupAnnouncement,
		pluginUserMarketplaces:             cloneBoolMapTea(options.PluginUserMarketplaces),
		pluginGitMarketplaces:              cloneBoolMapTea(options.PluginGitMarketplaces),
		onReadSkills:                       options.OnReadSkills,
		onWriteSkillEnabled:                options.OnWriteSkillEnabled,
		onFuzzyFileSearch:                  options.OnFuzzyFileSearch,
		onSearchTasks:                      options.OnSearchTasks,
		onReadExperimentalFeatures:         options.OnReadExperimentalFeatures,
		onTaskToolsAvailable:               options.OnTaskToolsAvailable,
		onReadApps:                         options.OnReadApps,
		onStartReview:                      options.OnStartReview,
		onStartReviewCommand:               options.OnStartReviewCommand,
		onStartCompactCommand:              options.OnStartCompactCommand,
		onSafetyBufferingRetry:             options.OnSafetyBufferingRetry,
		onStartSide:                        options.OnStartSide,
		onCloseSide:                        options.OnCloseSide,
		onListSideChats:                    options.OnListSideChats,
		onReadSideChatPrompts:              options.OnReadSideChatPrompts,
		onSidebarFiles:                     options.OnSidebarFiles,
		onSidebarDocument:                  options.OnSidebarDocument,
		onSidebarDocumentStat:              options.OnSidebarDocumentStat,
		onSidebarDocumentNeedsConfirmation: options.OnSidebarDocumentNeedsConfirmation,
		onOpenSideChat:                     options.OnOpenSideChat,
		onReadReviewBranches:               options.OnReadReviewBranches,
		onReadReviewCommits:                options.OnReadReviewCommits,
		statusLineConfiguredByUser:         options.StatusLineItems != nil,
		statusLineProvider:                 options.StatusLineProvider.Clone(),
		onResolveStatuslineProvider:        options.OnResolveStatuslineProvider,
		onReadStatuslineProvider:           options.OnReadStatuslineProvider,
		onDiscoverStatuslineProviders:      options.OnDiscoverStatuslineProviders,
		rateLimitSnapshots:                 map[string]chatwidget.RateLimitSnapshot{},
		rateLimitSwitchPrompt:              chatwidget.RateLimitSwitchPromptIdle,
		hideRateLimitModelNudge:            boolPtrValueTea(options.HideRateLimitModelNudge),
		approvalsReviewer:                  approvalsReviewerFromState(state),
		permissionRequirements:             clonePermissionRequirementsTea(options.PermissionRequirements),
		hasChatGPTAccount:                  options.HasChatGPTAccount,
		accountPlanType:                    strings.TrimSpace(options.ChatGPTPlanType),
		chatGPTPlanType:                    strings.TrimSpace(options.ChatGPTPlanType),
		availableRateLimitResetCredits:     cloneInt64PtrTea(options.AvailableRateLimitResetCredits),
		toolCalls:                          map[string]*toolCallDisplayState{},
		mcpToolCalls:                       map[string]*mcpToolCallDisplayState{},
		renderedFileChanges:                map[string]bool{},
		webSearches:                        map[string]*webSearchDisplayState{},
		activeProposedPlans:                map[string]*proposedPlanDisplayState{},
		startedThreadIDs:                   map[string]bool{},
		completedThreadIDs:                 map[string]bool{},
		now:                                time.Now,
	}
	if shouldWarmClipboardReader(options.OnClipboardRead != nil, options.usesOwnedScreen(), model.rightClickPasteEnv, model.rightClickPasteMode) {
		warmDefaultClipboardReader()
	}
	// Rust #48761: the hidden-output disclosure hints use the configured
	// `open_transcript` shortcut, resolved on every render so a runtime remap is
	// reflected immediately.
	codextui.SetOpenTranscriptHintProvider(model.openTranscriptHint)
	if threadID := strings.TrimSpace(state.ThreadID); threadID != "" {
		model.markThreadCompleted(threadID)
	}
	if strings.TrimSpace(state.CLIVersion) == "" {
		state.CLIVersion = strings.TrimSpace(options.SessionHeaderVersion)
	}
	state.HasChatGPTAccount = options.HasChatGPTAccount
	if state.RequiresOpenAIAuth == nil && options.RequiresOpenAIAuth != nil {
		requiresOpenAIAuth := *options.RequiresOpenAIAuth
		state.RequiresOpenAIAuth = &requiresOpenAIAuth
	}
	if strings.TrimSpace(state.Personality) == "" && strings.TrimSpace(string(options.Personality)) != "" {
		state.Personality = string(model.personality)
	}
	model.syncTaskRunningTimer()
	model.animEngine = anim.NewEngine(20)
	// Rust initializes the terminal-title animation clock with the chat widget
	// and derives every spinner/blink phase from wall-clock elapsed time.
	model.terminalTitleAnimationOrigin = model.currentTime()
	model.overlays = overlay.NewOverlay(true)
	model.statusControls = chatwidget.NewStatusControlsState(model.statusControlsRuntime())
	// Seed the status-line color preference from `tui.status_line_use_colors`
	// (Rust #44857).
	model.statusControls.StatusLineUseThemeColors = model.statusLineUseColors
	if options.StatusLineItems != nil {
		model.statusControls.StatusLineConfigured = true
		model.statusControls.StatusLineIDs = append([]string(nil), options.StatusLineItems...)
	}
	if options.TerminalTitleItems != nil {
		model.statusControls.TerminalTitleConfigured = true
		model.statusControls.TerminalTitleIDs = append([]string(nil), options.TerminalTitleItems...)
	}
	model.setReasoningEffortBaseline(state.EffectiveReasoningEffort())
	// Seed the animation phase without emitting output, so ordinary updates do
	// not have to treat the first frame as a title change. Init writes the
	// initial static title once the program starts.
	model.syncTerminalTitleAnimation()
	model.resize(firstPositive(options.Width, defaultWidth), firstPositive(options.Height, defaultHeight))
	// Rust #53859 seeds the settle state from the size sampled during init, so
	// the first frame is not mistaken for a resize.
	model.terminalSizeLastWidth = model.width
	model.terminalSizeLastHeight = model.height
	model.terminalSizeSettledColumns, model.terminalSizeSettledRows = terminalSizeTagPair(model.width, model.height)
	model.terminalSizeInitialized = true
	model.showTooltips = options.ShowTooltips != nil && *options.ShowTooltips
	model.showServerVersionNotice = options.ShowServerVersionNotice == nil || *options.ShowServerVersionNotice
	model.fullscreenTranscript = options.FullscreenTranscript == nil || *options.FullscreenTranscript
	model.collapseTurnDetails = options.CollapseTurnDetails != nil && *options.CollapseTurnDetails
	model.closeCommandCenterOnChatSwitch = options.CloseCommandCenterOnChatSwitch != nil && *options.CloseCommandCenterOnChatSwitch
	model.statusTimer = codextui.NewStatusTimer(model.currentTime())
	model.sessionHeaderEnabled = options.ShowSessionHeader
	model.sessionHeaderVersion = strings.TrimSpace(options.SessionHeaderVersion)
	model.sparkleObservedModel = strings.TrimSpace(model.State.Model)
	model.welcomeBlossom = newWelcomeBlossomState()
	if strings.TrimSpace(model.State.ThreadID) == "" && len(model.State.Messages) == 0 {
		model.markFreshAstraSparkle()
	}
	if options.ShowSessionHeader {
		model.addStartupSessionHeader(model.sessionHeaderVersion)
	}
	model.appendDaybreakNewTurnNotice()
	for _, cell := range options.InitialHistoryCells {
		if cell != nil {
			model.addHistoryCell(cell)
		}
	}
	for _, warning := range options.StartupConfigWarnings {
		model.applyStartupConfigWarning(warning)
	}
	model.applyServerVersionNotice()
	if options.WindowsSandboxStartupPrompt != nil {
		model.openWindowsSandboxEnablePrompt(*options.WindowsSandboxStartupPrompt)
	}
	model.transcriptImageCell = transcript_image.TerminalCellSize()
	model.transcriptImages = newTranscriptImageRuntime(nil, options.PetEnv)
	model.refreshTranscript()
	model.petCodexHome = strings.TrimSpace(options.CodexHome)
	model.codexHome = strings.TrimSpace(options.CodexHome)
	model.mentionUsage = newMentionUsage(model.codexHome, options.HistoryPersistence)
	model.commandUsage = newSlashCommandUsage(model.codexHome, options.HistoryPersistence)
	model.petEnv = options.PetEnv
	model.tmuxImageProbe = probeTmuxImageSupport(model.petEnv)
	model.petFetch = options.PetFetch
	if model.petFetch == nil {
		model.petFetch = pets.HTTPAssetFetch(nil)
	}
	model.petRuntime = newPetRuntime(nil, model.petEnv)
	if petID := normalizePetIDTea(options.TUIPet); model.petsEnabled() && petID != "" && petID != chatwidget.DisabledPetID && model.petImageSupport().Supported() && model.petCodexHome != "" {
		model.petLoadPending = petID
	}
	// The initial refresh above ran before the terminal environment was
	// installed. Re-render now so resumed image entries can reserve preview rows.
	model.refreshTranscript()
	model.composerTips = newComposerTips(options.StartupAnnouncement)
	return model
}

func NewProgram(ctx context.Context, state *codextui.State, options Options, input io.Reader, output io.Writer) *bubbletea.Program {
	program, _ := newProgramWithModel(ctx, state, options, input, output)
	return program
}

func newProgramWithModel(ctx context.Context, state *codextui.State, options Options, input io.Reader, output io.Writer) (*bubbletea.Program, *Model) {
	options = resolveProgramSize(options, input, output)
	model := NewModel(state, options)
	programOptions := []bubbletea.ProgramOption{}
	if ctx != nil {
		programOptions = append(programOptions, bubbletea.WithContext(ctx))
	}
	if input != nil {
		programOptions = append(programOptions, bubbletea.WithInput(input))
	}
	var program *bubbletea.Program
	if output != nil {
		model.petRuntime.setOutput(output)
		model.transcriptImages.setOutput(output)
		if model.terminalTitleWriter == nil {
			// Rust writes the managed terminal title in both inline and owned
			// (alternate-screen) modes. Bubble Tea's Printf command is ignored
			// while the alternate screen is active, so the default writer emits
			// the OSC directly through the frame-output lock.
			model.terminalTitleWriter = model.writeTerminalTitleSequence
		}
		writer := &petOutputWriter{runtime: model.petRuntime, images: model.transcriptImages, recap: func() string { value := model.recapGraphics; model.recapGraphics = ""; return value }}
		// A released tmux placeholder mirrors Rust's invalidate_viewport: the
		// next frame must rewrite every text row. Re-sending the current size
		// makes Bubble Tea's renderer repaint without changing the layout.
		writer.repaint = func() {
			if program != nil {
				program.Send(bubbletea.WindowSizeMsg{Width: model.width, Height: model.height})
			}
		}
		programOptions = append(programOptions, bubbletea.WithOutput(writer))
	}
	// Rust parity: the launcher resolves `tui.fullscreen_transcript`,
	// `tui.alternate_screen`, and `--no-alt-screen` into NoAltScreen
	// (TranscriptMode::resolve). An owned screen captures the mouse so the wheel
	// scrolls the transcript instead of the terminal scrollback; inline mode
	// leaves both gestures to the terminal.
	programOptions = append(programOptions, bubbletea.WithFilter(jobControlFilter(ctx, func() jobControlTerminal { return program })))
	program = bubbletea.NewProgram(model, programOptions...)
	if options.OnProgramReady != nil {
		options.OnProgramReady(program.Send)
	}
	// Rust parity: FrameRequester notifies the TUI event loop. Bubble Tea's
	// Program.Send is that notification channel, so animation frames are drawn
	// only while a surface asks for them.
	model.frames.attach(program.Send)
	return program, model
}

// usesOwnedScreen reports whether this launch owns the full screen. Rust's
// TranscriptMode::resolve owns the screen when fullscreen transcripts and the
// alternate screen are both enabled; the launcher folds both settings (and
// --no-alt-screen) into NoAltScreen. `never` is also honored here so Options
// built directly by tests and embedders keep the terminal-owned inline buffer.
func (o Options) usesOwnedScreen() bool {
	if o.NoAltScreen {
		return false
	}
	if o.FullscreenTranscript != nil && !*o.FullscreenTranscript {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(o.AlternateScreenMode), "never")
}

// resolveProgramSize fills in the terminal size when the caller did not
// provide explicit dimensions.
func resolveProgramSize(options Options, input io.Reader, output io.Writer) Options {
	// Bubble Tea only queries the terminal size when it can detect the output
	// as a real terminal. The ambient pet wraps the output writer, so that
	// detection never fires and the Model would otherwise render at the
	// default 80x24 size. Query the terminal up front so the initial layout
	// matches the actual pane, preventing composer/status row wrapping in
	// narrow terminals.
	if options.Width <= 0 || options.Height <= 0 {
		if width, height, ok := detectTerminalSize(input, output); ok {
			options.Width = width
			options.Height = height
		}
	}
	return options
}

// detectTerminalSize reports the terminal dimensions for the given input and
// output handles. It prefers the output handle (mirroring Bubble Tea's own
// resize check), then the input handle, then stderr. On Windows the console
// size can only be queried through an output handle: GetConsoleScreenBufferInfo
// fails for console input handles, so stderr is the fallback when stdout is
// not a terminal (for example when it is redirected).
func detectTerminalSize(input io.Reader, output io.Writer) (int, int, bool) {
	probe := func(fd uintptr) (int, int, bool) {
		width, height, err := term.GetSize(fd)
		if err != nil || width <= 0 || height <= 0 {
			return 0, 0, false
		}
		return width, height, true
	}
	if file, ok := output.(interface{ Fd() uintptr }); ok {
		if width, height, ok := probe(file.Fd()); ok {
			return width, height, true
		}
	}
	if file, ok := input.(interface{ Fd() uintptr }); ok {
		if width, height, ok := probe(file.Fd()); ok {
			return width, height, true
		}
	}
	if width, height, ok := probe(os.Stderr.Fd()); ok {
		return width, height, true
	}
	return 0, 0, false
}

func Run(ctx context.Context, state *codextui.State, options Options, input io.Reader, output io.Writer) (*Model, error) {
	defer clearTerminalProgramStatusOnExit(output)
	defer closeDefaultClipboardReader()
	// Install the terminal's OSC 10/11 default colors before the input loop
	// starts so the summary shimmer can blend against the real palette
	// (Rust terminal_probe::default_colors at TUI startup). Keys typed during
	// that window are replayed into the input loop instead of being dropped.
	terminalInput := input
	input = probeTerminalColorsForTUI(input, output)
	program, initialModel := newProgramWithModel(ctx, state, options, input, output)
	// Rust AlternateScreen::restore returns DEC private mode 1007 to the state
	// recorded by the startup probe before the process releases the terminal
	// (#61697). A failed earlier cleanup leaves the state dirty, so this call
	// retries it. The deferred restore also covers Bubble Tea's panic path.
	defer func() {
		initialModel.restoreAlternateScroll()
		initialModel.restorePointerShape(output)
	}()
	final, err := program.Run()
	// Rust #57391: reports the terminal generated while mouse/focus reporting
	// was still enabled must be drained before stdin returns to the shell.
	// Panic unwinding flushes queued input without waiting for a DA1 reply.
	// The drain needs the real terminal handle, not the replayed reader.
	codextui.DrainPendingTerminalReportsWithMouse(
		terminalInput,
		output,
		!errors.Is(err, bubbletea.ErrProgramPanic),
		initialModel.mouseCaptureActive,
	)
	if err != nil {
		return nil, err
	}
	model, ok := final.(*Model)
	if !ok {
		return nil, nil
	}
	// Rust #61600: pending Cloud title saves get a bounded chance to finish
	// before the connection they use is closed.
	model.cloudTitleSaves.shutdown(3 * time.Second)
	model.mentionUsage.flush()
	model.commandUsage.flush()
	if model.petRuntime != nil {
		model.petRuntime.clearImmediately()
	}
	if model.transcriptImages != nil {
		model.transcriptImages.releaseFiles()
	}
	clearTerminalTitleOnExit(model, output)
	return model, nil
}

func resolveStyles(custom *styles.Styles) styles.Styles {
	if custom != nil {
		return *custom
	}
	return styles.DefaultDark()
}

// applyThemeAccent resolves the shared accent for active and selected controls
// from the current theme (Rust #46504 style::accent_style): on truecolor and
// 256-colour terminals the theme's `codex.accent` replaces the fixed accent,
// while lower colour depths keep the existing fallback.
func applyThemeAccent(base styles.Styles, themeID string) styles.Styles {
	if accent := codextui.ThemeAccentSGR(themeID, codextui.DetectStdoutColorLevel()); accent != "" {
		base.Dialog.Highlight = accent
	}
	return base
}
func (m *Model) Init() bubbletea.Cmd {
	commands := []bubbletea.Cmd{m.composer.Focus()}
	// Rust alternate_screen::configure_input disables DEC private mode 1007
	// whenever the owned transcript captures the mouse, so a terminal never
	// rewrites the wheel into Up/Down keys before the transcript sees it.
	if m.ownedScreen {
		m.configureAlternateScroll(false)
	}
	if m.sizeMonitorEnabled {
		// Rust #43603: recover resize notifications tmux can drop.
		commands = append(commands, m.sizeMonitorTickCmd())
	}
	// Rust parity: animation frames run only while a surface animates. Programs
	// drive them through the FrameRequester; models built without a Program
	// (tests, embedders) keep the command-driven tick chain.
	if !m.frames.attached() && m.animEngine != nil {
		commands = append(commands, m.animEngine.TickCmd())
	}
	// Rust StatusIndicatorWidget::render owns the live row's frame cadence
	// (32 ms while progress/shimmer animate, one second otherwise).
	commands = append(commands, m.statusRowTickCmd())
	// Rust #42372 app/rate_limit_refresh.rs: poll account limits more often
	// as usage approaches exhaustion so Luna Reserve reacts promptly.
	if m.rateLimitPollEnabled() {
		commands = append(commands, m.rateLimitPollTickCmd())
	}
	m.syncFrameDemand()
	if m.statusControls != nil {
		commands = append(commands, m.applyTerminalTitleResult(m.statusControls.RefreshTerminalTitle()))
	}
	if m.petLoadPending != "" {
		commands = append(commands, m.takePendingPetLoadCmd())
	}
	if m.onReadBackendBanner != nil {
		commands = append(commands, m.backendBannerCmd())
	}
	if m.onReadSecuritySetup != nil {
		commands = append(commands, m.securitySetupCmd())
	}
	if m.onReadGatewayOrganizationNotice != nil {
		commands = append(commands, m.gatewayOrganizationNoticeCmd())
	}
	if m.onReadSkills != nil {
		// Rust refresh_startup_skills: the initial skills refresh runs in the
		// background so the first frame is not delayed.
		commands = append(commands, m.startupSkillsCmd())
	}
	if m.onFetchStartupAnnouncement != nil {
		commands = append(commands, m.startupAnnouncementCmd())
	}
	if m.onListCollaborationModes != nil && !m.collaborationModesDiscovered {
		// Rust #42401: optional discovery runs beside the other startup requests
		// with a two-second bound, so an unavailable server never blocks the
		// first frame.
		commands = append(commands, m.discoverCollaborationModes())
	}
	if m.initialMessages != nil {
		commands = append(commands, waitForStream(m.initialMessages))
	}
	return bubbletea.Batch(commands...)
}

// Update handles one message and reconciles the shared frame chains afterwards.
// Rust's frame_requester schedules draws from widget state rather than from a
// permanently running tick, so every state change re-derives what should be
// ticking. See frame_demand.go.
func (m *Model) Update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	m.baseCommandCopy = BaseCommandCopyAllowed
	if key, ok := keymsg.FromTea(message); ok {
		// Rust #65162/#71421: the focused keymap resolves the keyboard layout
		// before any shortcut or chord can act on the physical key, and reports
		// whether a base-layout Command+C may be used as selection copy.
		resolved, baseCommandCopy := m.resolveKeyLayout(key)
		message = resolved
		m.baseCommandCopy = baseCommandCopy
		if keymsg.Key(resolved).IsRelease {
			// Releases are consumed by the held-key guard only; they never reach
			// business handlers, shortcuts, or the draft.
			m.activationKeyGuard.consume(resolved, true, m.currentTime())
			m.keyUpdate = false
			m.baseCommandCopy = BaseCommandCopyAllowed
			return m, nil
		}
	} else if mouse, ok := mousemsg.FromTea(message); ok {
		message = mouse
	}
	if key, ok := message.(keymsg.KeyMsg); ok {
		// Rust route_key_chord_event: the view-transition guard sees the physical
		// key before any shortcut or modal handler can act on it. This runs
		// before layout resolution rewrites a fallback on the next view, so a
		// held Command+C stays guarded across focus/Shift transitions.
		if m.activationKeyGuard.consume(key, false, m.currentTime()) {
			m.keyUpdate = false
			m.baseCommandCopy = BaseCommandCopyAllowed
			return m, nil
		}
		m.activationKey = key
		m.activationKeyAt = m.currentTime()
		m.activationKeyAvailable = true
	}
	_, keyUpdate := message.(keymsg.KeyMsg)
	m.keyUpdate = keyUpdate
	beforeDaybreakEnabled := m.daybreakEnabled
	beforeDaybreakPausedModel := ""
	beforeDaybreakThread := ""
	beforeDaybreakModel := ""
	beforeDaybreakSupport := daybreakSupportUnknown
	beforeDaybreakEffective := false
	beforeDaybreakSide := false
	if m.State != nil {
		beforeDaybreakThread = strings.TrimSpace(m.currentThreadID())
		beforeDaybreakModel, _, _ = m.selectedModelAndEffortForStatus()
		beforeDaybreakSupport = m.modelDaybreakSupport(beforeDaybreakModel)
		beforeDaybreakPausedModel = m.pausedDaybreakModel()
		beforeDaybreakEffective = m.daybreakEnabledForModel(beforeDaybreakModel)
		beforeDaybreakSide = m.isDaybreakSideChatThread(beforeDaybreakThread)
	}
	model, cmd := m.update(message)
	next, ok := model.(*Model)
	if !ok || next == nil {
		m.keyUpdate = false
		m.baseCommandCopy = BaseCommandCopyAllowed
		return model, cmd
	}
	next.recordMainView()
	if navigationCmd := next.applyPendingViewNavigation(); navigationCmd != nil {
		if cmd == nil {
			cmd = navigationCmd
		} else {
			cmd = bubbletea.Batch(cmd, navigationCmd)
		}
	}
	if next.recapOffered && next.recapPreferenceSeen {
		next.recapOffered = false
		next.recapBannerSelection = 0
	}
	if offerCmd := next.prepareYearRecapOffer(); offerCmd != nil {
		cmd = bubbletea.Batch(cmd, offerCmd)
	}
	next.keyUpdate = false
	next.baseCommandCopy = BaseCommandCopyAllowed
	// Frame requests are delivered through the Program (Rust FrameRequester),
	// so this never rewrites the command the message handler returned.
	next.syncFrameDemand()
	if restoreCmd := next.consumeBackgroundTerminalRestore(); restoreCmd != nil {
		if cmd == nil {
			cmd = restoreCmd
		} else {
			cmd = bubbletea.Batch(cmd, restoreCmd)
		}
	}
	if providerCmd := next.refreshOpenProviderBrowserCmd(); providerCmd != nil {
		if cmd == nil {
			cmd = providerCmd
		} else {
			cmd = bubbletea.Batch(cmd, providerCmd)
		}
	}
	if catalogCmd := next.consumeModelCatalogRefresh(); catalogCmd != nil {
		if cmd == nil {
			cmd = catalogCmd
		} else {
			cmd = bubbletea.Batch(cmd, catalogCmd)
		}
	}
	if replayCmd := next.reconcileApprovalThread(); replayCmd != nil {
		if cmd == nil {
			cmd = replayCmd
		} else {
			cmd = bubbletea.Batch(cmd, replayCmd)
		}
	}
	if delayCmd := next.syncApprovalPromptDelay(); delayCmd != nil {
		if cmd == nil {
			cmd = delayCmd
		} else {
			cmd = bubbletea.Batch(cmd, delayCmd)
		}
	}
	if historyCmd := next.maybeLoadOlderHistory(); historyCmd != nil {
		if cmd == nil {
			cmd = historyCmd
		} else {
			cmd = bubbletea.Batch(cmd, historyCmd)
		}
	}
	if next.State != nil && strings.TrimSpace(next.currentThreadID()) == beforeDaybreakThread {
		afterModel, _, _ := next.selectedModelAndEffortForStatus()
		afterSupport := next.modelDaybreakSupport(afterModel)
		afterPausedModel := next.pausedDaybreakModel()
		afterEffective := next.daybreakEnabledForModel(afterModel)
		afterSide := next.isDaybreakSideChatThread(beforeDaybreakThread)
		previousPauseNoticeModel := next.daybreakPauseNoticeModel
		stateChanged := afterModel != beforeDaybreakModel ||
			afterSupport != beforeDaybreakSupport ||
			afterPausedModel != beforeDaybreakPausedModel
		noticeChanged := previousPauseNoticeModel != afterPausedModel
		// Explicit /daybreak changes only the saved preference, matching Rust
		// set_daybreak_enabled, which does not emit model-switch notices.
		if (stateChanged || noticeChanged) &&
			(beforeDaybreakThread == "" || next.daybreakEnabled == beforeDaybreakEnabled) {
			wasPaused := beforeDaybreakPausedModel != ""
			if !stateChanged {
				wasPaused = previousPauseNoticeModel != ""
			}
			next.notifyDaybreakChange(wasPaused)
		}
		next.daybreakPauseNoticeModel = afterPausedModel
		if stateChanged || noticeChanged || afterEffective != beforeDaybreakEffective || afterSide != beforeDaybreakSide {
			next.ensureStatusControls()
			next.syncStatusControlsRuntime()
			next.refreshSlashPopup()
		}
	}
	if pickerQueueCmd := next.maybeReleasePickerQueue(); pickerQueueCmd != nil {
		cmd = bubbletea.Batch(cmd, pickerQueueCmd)
	}
	if queueCmd := next.consumeResumedQueue(); queueCmd != nil {
		cmd = bubbletea.Batch(cmd, queueCmd)
	}
	if switchCmd := next.consumeBackendSwitchCmd(); switchCmd != nil {
		cmd = bubbletea.Batch(cmd, switchCmd)
	}
	return next, cmd
}

// update handles one message. Rust #54114: deliberate input acknowledges a
// retained turn result first, and the message may change the lifecycle state
// reported to the terminal.
func (m *Model) update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	if m == nil {
		return m, nil
	}
	if handled, cmd := m.handleJobControl(message); handled {
		return m, cmd
	}
	m.syncPatchApprovalFollow()
	// Rust's keypress inspector asks for raw key capture: it must see every
	// key (Esc included) before any global shortcut handler.
	if m.modal != nil && m.modal.keymapInspector != nil {
		switch msg := message.(type) {
		case keymsg.KeyMsg:
			return m, m.updateKeymapInspector(msg)
		case keymapInspectorTickMsg:
			return m, nil
		}
	}
	if _, key := message.(keymsg.KeyMsg); key {
		// Rust #47847: a text read is bound to its UI owner; new input makes a
		// late PRIMARY result stale.
		m.pendingPrimarySelectionRead = 0
	}
	m.acknowledgeProgramStatusOnInput(message)
	if handled, cmd := m.handleWindowsMappedShiftEnter(message); handled {
		return m, cmd
	}
	if handled, cmd := m.handleCtrlInsertCopy(message); handled {
		return m, cmd
	}
	if handled, cmd := m.handleShiftInsertPaste(message); handled {
		return m, cmd
	}
	model, cmd := m.updateMessage(message)
	next, ok := model.(*Model)
	if !ok || next == nil {
		return model, cmd
	}
	next.restoreParentModal()
	if ackCmd := next.pickerTranscriptAckCmd(); ackCmd != nil {
		cmd = bubbletea.Batch(cmd, ackCmd)
	}
	next.observeSparkleModel()
	statusCmd := next.refreshTerminalProgramStatusCmd()
	settleCmd := next.terminalSizeSettleCmd()
	titleCmd := next.terminalTitleStatusCmd()
	mouseCmd := next.syncMouseCapture()
	if statusCmd == nil && settleCmd == nil && titleCmd == nil && mouseCmd == nil {
		return model, cmd
	}
	return model, bubbletea.Batch(cmd, statusCmd, settleCmd, titleCmd, mouseCmd)
}

// copyActiveSelection copies the currently active surface selection. It
// mirrors Rust text_selection::is_copy_key precedence and keeps mouse copy
// clearing semantics for the managed transcript/rendered regions.
func (m *Model) copyActiveSelection() (bool, bubbletea.Cmd) {
	if m == nil {
		return false, nil
	}
	if m.composerSelection.active {
		return true, m.copyComposerSelection(false)
	}
	if m.transcriptSelection.active {
		cmd := m.copyTranscriptSelection(false)
		m.transcriptSelection.clear()
		m.refreshTranscript()
		return true, cmd
	}
	if m.renderedSelection.active {
		cmd := m.copyRenderedSelection(false)
		m.renderedSelection.clear()
		m.refreshTranscript()
		return true, cmd
	}
	if m.sidebarDocumentVisible() && m.sidebarChooserFocused {
		if tab := m.sidebarDocumentActiveTab(); tab != nil && tab.Selection.active {
			cmd := m.copySidebarDocumentSelection(tab, false)
			tab.Selection.clear()
			m.refreshTranscript()
			return true, cmd
		}
	}
	if m.sidebarReaderFocused && m.sidebarReaderSelection.active {
		side := m.activeSide
		if side != nil {
			text := m.sidebarReaderSelectionText(side)
			if strings.TrimSpace(text) != "" {
				m.sidebarReaderSelection.clear()
				m.refreshTranscript()
				return true, m.clipboardWriteCmd("selection", text, false, false)
			}
		}
	}
	return false, nil
}

// handleCtrlInsertCopy maps Bubble Tea v1's undecoded Ctrl+Insert CSI
// sequence to the shared selection copy path (#50215). Confirmed composer
// copies clear the selection like mouse copy; failures retain it.
func (m *Model) handleCtrlInsertCopy(message bubbletea.Msg) (bool, bubbletea.Cmd) {
	if m == nil {
		return false, nil
	}
	text, ok := message.(interface{ String() string })
	if !ok || text.String() != "?CSI[50 59 53 126]?" {
		return false, nil
	}
	if m.composerSelection.active {
		cmd := m.copyComposerSelection(false)
		m.composerRightClickCopy = true
		return true, cmd
	}
	if m.transcriptSelection.active {
		cmd := m.copyTranscriptSelection(false)
		m.transcriptSelection.clear()
		m.refreshTranscript()
		return true, cmd
	}
	if m.renderedSelection.active {
		cmd := m.copyRenderedSelection(false)
		m.renderedSelection.clear()
		m.refreshTranscript()
		return true, cmd
	}
	return false, nil
}

func (m *Model) updateMessage(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	// A terminal theme change refreshes the live palette instead of waiting for an
	// external editor handoff (Rust #65238).
	if isLivePaletteThemeEvent(message) {
		return m, m.requestLivePaletteRefresh()
	}
	if m == nil {
		return m, nil
	}
	if loaded, ok := message.(olderHistoryLoadedMsg); ok {
		m.applyOlderHistoryPageWithMode(loaded.threadID, loaded.page, loaded.err, loaded.automatic)
		return m, nil
	}
	if key, ok := message.(keymsg.KeyMsg); ok {
		m.prepareComposerSparkleKey(key)
	}
	m.flushMCPLoginResultsForCurrentThread()
	// #48118: real input, focus changes and resizes invalidate a pending
	// fullscreen right-click paste before the message is handled, so a late
	// clipboard result can never overwrite newer input.
	if event, ok := rightClickPasteEventFor(message); ok {
		m.invalidateRightClickPaste(event)
	}
	// Route through overlay when dialog is active
	if m.overlays != nil && m.overlays.Active() {
		if _, ok := message.(keymsg.KeyMsg); ok {
			return m, m.overlays.Update(message)
		}
	}
	if next, cmd, handled := m.updateYearRecap(message); handled {
		return next, cmd
	}
	switch msg := message.(type) {
	case yearRecapOfferMsg:
		if msg.generation == m.recapCheckGeneration {
			m.recapChecking = false
			m.recapCheckCancel = nil
			if msg.offer && !m.recapPreferenceSeen && m.modal == nil && m.overlay == nil && m.composerIsEmpty() && !m.isTaskRunning() && m.yearRecapIdle() {
				m.recapOffered = true
				m.recapBannerSelection = 0
			}
		}
		return m, nil
	case yearRecapLoadMsg:
		return m, m.applyYearRecapLoaded(msg)
	case analyticsPollMsg:
		dashboard := m.analyticsDashboard
		if dashboard == nil || !dashboard.active || dashboard.generation != msg.generation {
			return m, nil
		}
		dashboard.pollReports()
		return m, dashboard.nextPollCmd()
	case statusRowTickMsg:
		m.statusRowTickActive = false
		return m, m.ensureStatusRowTick()
	case rateLimitPollTickMsg:
		if !m.rateLimitPollEnabled() {
			return m, nil
		}
		return m, m.rateLimitPollReadCmd()
	case rateLimitPollResultMsg:
		return m, m.applyRateLimitPollResult(msg)
	case rateLimitRecoveryTickMsg:
		return m, m.tickRateLimitRecoveryPrompt(m.currentTime())
	case anim.TickMsg:
		if m.animEngine != nil {
			cmd := m.animEngine.Advance()
			if m.retryActivityActive {
				m.renderRetryActivity()
			}
			return m, cmd
		}
		return m, nil
	case frameRequestMsg:
		// Rust FrameRequester draw: advance the shared animation tick and ask
		// for the next frame only while a surface still animates.
		if m.animEngine == nil || !m.frameDemandActive() {
			return m, nil
		}
		m.animEngine.Tick()
		if m.retryActivityActive {
			m.renderRetryActivity()
		}
		m.frames.requestAnim(m.animEngine.FrameDelay())
		return m, nil
	case inlineMarkdownImageLoadedMsg:
		m.applyInlineMarkdownImageLoaded(msg)
		return m, nil
	case petLoadMsg:
		return m, m.applyPetLoad(msg)
	case petTickMsg:
		return m, bubbletea.Batch(m.petDrawCmd(), m.petTickCmd())
	case BackendBannerResultMsg:
		m.retireYearRecap()
		return m, bubbletea.Batch(m.applyBackendBannerResult(msg), m.applyBackendBannerFallbackCmd())
	case SecuritySetupResultMsg:
		m.retireYearRecap()
		m.applySecuritySetupResult(msg)
		return m, nil
	case GatewayOrganizationNoticeResultMsg:
		noticeBefore := m.gatewayOrganizationBannerVisible()
		cmd := m.applyGatewayOrganizationNoticeResult(msg)
		if m.gatewayOrganizationBannerVisible() && !noticeBefore {
			m.retireYearRecap()
		}
		return m, cmd
	case gatewayOrganizationNoticePollMsg:
		if !m.terminalFocused {
			return m, nil
		}
		return m, m.gatewayOrganizationNoticeCmd()
	case ModelCatalogResultMsg:
		m.applyModelCatalogResult(msg)
		return m, m.applyBackendBannerFallbackCmd()
	case CollaborationModesResultMsg:
		m.applyCollaborationModesResult(msg)
		return m, nil
	case terminalSizeSettleMsg:
		return m, m.applyTerminalSizeSettle(msg.generation)
	case bubbletea.WindowSizeMsg:
		codextui.InvalidateTerminalProgramStatus()
		m.resize(msg.Width, msg.Height)
		// Rust probes live default colors only after protected startup decisions
		// have completed; the first window size is this TUI's equivalent point.
		return m, m.enableLivePaletteCmd()
	case bubbletea.ModeReportMsg:
		if isLivePaletteModeReport(msg.Mode) {
			return m, m.applyLivePaletteModeReport(msg.Value)
		}
		return m, nil
	case bubbletea.ForegroundColorMsg:
		m.applyLivePaletteColor(10, livePaletteRGB(msg.Color))
		return m, nil
	case bubbletea.BackgroundColorMsg:
		m.applyLivePaletteColor(11, livePaletteRGB(msg.Color))
		return m, nil
	case bubbletea.FocusMsg:
		m.clearLeaderChord()
		codextui.InvalidateTerminalProgramStatus()
		m.terminalFocused = true
		pollCmd := m.resetGatewayOrganizationNoticePoll()
		// Rust #64752 redraws on focus gain, so the composer sparkle only has to
		// resume painting here.
		m.sparkle.blurred = false
		m.noteRecapFocusGained()
		// Rust #65238 refreshes the default colors on focus regain so a theme
		// change made in another window cannot leave a stale composer tint.
		refreshPalette := m.requestLivePaletteRefresh()
		if m.animEngine == nil {
			return m, refreshPalette
		}
		// Rust #44879: frame scheduling resumes on focus, but the sparkle
		// deadline keeps running on wall-clock time while unfocused.
		return m, bubbletea.Batch(refreshPalette, m.animEngine.EnsureRunning(), pollCmd)
	case bubbletea.BlurMsg:
		m.clearLeaderChord()
		m.terminalFocused = false
		// Rust #64752 keeps an idle focus loss free of terminal output: the star
		// paint stops only when it had something to clear, and an active blossom
		// replay is settled so the stored frame becomes the static decoration.
		m.sparkle.blurred = true
		m.welcomeBlossom.replayStartedAt = time.Time{}
		m.focusedConversation = ""
		m.composerSelection.clear()
		m.renderedSelection.clear()
		m.transcriptSelection.clear()
		if m.animEngine != nil {
			m.animEngine.Pause()
		}
		return m, bubbletea.Batch(m.noteRecapFocusLost(), m.releasePrimarySelectionCmd())
	case StatusMsg:
		if warning, ok := warningMessageFromStatus(msg.Status); ok {
			m.setStatus("warning")
			m.applyWarningMessage(warning)
			return m, m.refreshStatusControlsCmd()
		}
		m.setStatus(msg.Status)
		m.refreshTranscript()
		return m, m.refreshStatusControlsCmd()
	case statuslineProviderResolveMsg:
		return m, m.applyStatuslineProviderResolve(msg)
	case statuslineProviderReadMsg:
		return m, m.applyStatuslineProviderRead(msg)
	case statuslineProviderPollMsg:
		return m, m.applyStatuslineProviderPoll(msg)
	case statuslinePickerDiscoveryMsg:
		m.applyStatuslinePickerDiscovery(msg)
		return m, nil
	case AuthRecoveryMsg:
		m.applyAuthRecoveryMessage(msg)
		return m, nil
	case CloudStreamDisconnectedMsg:
		m.applyCloudStreamDisconnected(msg)
		return m, m.refreshStatusControlsCmd()
	case CloudStreamReconnectedMsg:
		return m, m.applyCloudStreamReconnected(msg)
	case CloudConversationResyncMsg:
		return m, m.applyCloudConversationResync(msg)
	case ModelRetryStatusMsg:
		if msg.Active {
			m.retryActivityMessage = strings.TrimSpace(msg.Message)
			m.retryActivityActive = m.retryActivityMessage != ""
			m.renderRetryActivity()
		} else {
			m.clearRetryActivity()
		}
		return m, nil
	case ModelCompactionStatusMsg:
		if msg.Active {
			m.startCompactionActivity("", 0, msg.Message)
		} else {
			m.finishCompactionActivity("", false)
		}
		return m, nil
	case ModelSafetyBufferingMsg:
		m.applySafetyBufferingUpdate(msg)
		return m, nil
	case TurnModerationMetadataMsg:
		return m, m.applyTurnModerationMetadata(msg)
	case SafetyRecourseRewriteReadyMsg:
		return m, m.applySafetyRecourseRewriteReady(msg)
	case SafetyRecourseRewriteFailedMsg:
		return m, m.applySafetyRecourseRewriteFailed(msg)
	case AccountStatusUpdatedMsg:
		return m, batchSideCommands(m.applyAccountStatusUpdated(msg), m.refreshStatusControlsCmd())
	case BackgroundTerminalsLoadedMsg:
		m.restoreBackgroundTerminals(msg)
		return m, nil
	case AccountEmailLoadedMsg:
		if applied, command := m.applyAccountEmailLoaded(msg); applied {
			return m, batchSideCommands(command, m.refreshStatusControlsCmd())
		}
		return m, nil
	case NewSessionStartFailedMsg:
		m.applyNewSessionStartFailed(msg)
		return m, m.refreshStatusControlsCmd()
	case FreshPlanPreparedMsg:
		return m, m.applyFreshPlanPrepared(msg)
	case backendSwitchResultMsg:
		return m, m.applyBackendSwitchResult(msg)
	case TurnCompletedMsg:
		if m.applyInactiveThreadTurnCompleted(msg) {
			return m, m.refreshStatusControlsCmd()
		}
		if cmd, recovered := m.recoverStaleActiveSideThread(msg); recovered {
			m.flushDeferredSubAgentActivity()
			return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd(), m.refreshThreadUsageAfterTurn())
		}
		cmd := m.applyTurnCompleted(msg)
		recapStatus := appserver.TurnStatusCompleted
		if msg.Err != nil || msg.Failed {
			recapStatus = appserver.TurnStatusFailed
		}
		return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd(), m.submitNextQueued(), m.noteRecapTurnFinished(recapStatus))
	case AppServerDisconnectMsg:
		reconnectThreads := m.retireThreadApprovalsForReconnect()
		m.dropStaleBackendRequests(m.backendID)
		m.handleAppServerDisconnect()
		// Rust #63599: startup notifications from the disconnected transport
		// can no longer finish, so stale MCP startup activity must not keep
		// local commands busy. A real running turn keeps its busy state.
		m.clearStaleMCPStartupOnDisconnect()
		// Rust #63258: the composer keeps working offline, but the slash popup
		// marks server-dependent commands and local ones stay runnable.
		m.setAppServerDisconnected(true)
		// Rust #63599: with no attempt in flight the connection has failed; an
		// eligible conversation offers a fresh Ctrl+R attempt and keeps its
		// draft editable.
		m.reconnectFailed = true
		m.showReconnectFailed(m.canRetryReconnect())
		autoReconnect := m.beginAutoReconnect()
		// Rust #61985: a disconnected transport cancels provider reads and shows
		// the built-in status line instead of a stale provider footer.
		m.statuslineDisconnected = true
		if m.statuslinePicker != nil {
			// Rust #61988 keeps the picker open while offline: the default row
			// stays selectable and provider rows turn unavailable.
			m.statuslinePicker.offline = true
			m.statuslinePicker.discovering = false
			m.renderStatuslineProviderPicker()
		}
		// Rust #61596: a disconnected backend has no registered request handle,
		// so its "Show more" row disappears and stale reads are cancelled.
		if state := m.agentsOverviewBackendState(m.backendID); state != nil {
			state.disconnected = true
		}
		m.cancelAgentsOverviewRefresh(m.backendID)
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), m.reconnectThreadApprovalsCmd(reconnectThreads), autoReconnect)
	case ReconnectAutoAttemptMsg:
		return m, m.applyReconnectAutoAttempt(msg)
	case ReconnectAttemptFinishedMsg:
		return m, m.applyReconnectAttemptFinished(msg)
	case TurnInterruptedMsg:
		if m.applyInactiveThreadTurnInterrupted(msg) {
			return m, m.refreshStatusControlsCmd()
		}
		if msg.TurnID != "" && m.currentTurnID != "" && msg.TurnID != m.currentTurnID {
			return m, nil
		}
		m.applyTurnInterrupted(msg)
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), m.submitNextQueued(), m.noteRecapTurnFinished(appserver.TurnStatusInterrupted), m.refreshThreadUsageAfterTurn())
	case ApprovalDecisionMsg:
		m.applyApprovalDecision(msg)
		return m, nil
	case ClipboardWriteResultMsg:
		if handled, cmd := m.applySidebarDocumentPathCopyResult(msg); handled {
			return m, cmd
		}
		m.applyClipboardWriteResult(msg)
		return m, m.finishSelectCopyClose(msg.Err == nil)
	case ClipboardBusyMsg:
		if handled, cmd := m.applySidebarDocumentPathBusy(msg.Label); handled {
			return m, cmd
		}
		m.selectCopyClose = false
		m.notice = "Copy already in progress; try again after it finishes"
		return m, nil
	case sidebarDocumentPathFeedbackExpiredMsg:
		m.applySidebarDocumentPathFeedbackExpired()
		return m, nil
	case SteerResultMsg:
		m.applySteerResult(msg)
		// A steer rejected after the turn ended would otherwise wait for the
		// next user prompt; Rust retries it as a fresh turn instead
		// (user_message_submission.rs:159-166). submitNextQueued is a no-op
		// while the turn is still running.
		return m, m.submitNextQueued()
	case SteerCommittedMsg:
		m.commitPendingSteers(msg.Count)
		return m, nil
	case UserShellCommandResultMsg:
		return m, m.applyUserShellCommandResult(msg)
	case MCPStartupUpdateMsg:
		return m, m.applyMCPStartupUpdate(msg)
	case StartupConfigWarningMsg:
		m.applyStartupConfigWarning(msg.Message)
		return m, nil
	case StartupSkillsListMsg:
		m.applyStartupSkillsList(msg)
		return m, nil
	case MCPStartupInventoryMsg:
		m.mcpServers = cloneMcpServerStatuses(msg.Servers)
		return m, nil
	case MCPInventoryResultMsg:
		m.applyMCPInventoryResult(msg)
		return m, nil
	case MCPLoginStartedMsg:
		return m, m.applyMCPLoginStarted(msg)
	case MCPLoginCompletedMsg:
		return m, m.applyMCPLoginCompleted(msg)
	case ModelsResultMsg:
		m.applyModelsResult(msg)
		return m, nil
	case MCPStartupFinishAfterLagMsg:
		return m, m.finishMCPStartupAfterLag()
	case ExternalEditorFinishedMsg:
		m.applyExternalEditorFinished(msg)
		// The editor may have changed the terminal theme while it owned the
		// screen (Rust #65221), so recheck ownership and refresh the palette.
		return m, bubbletea.Batch(m.refreshSkillPopup(), m.livePaletteProbeCmd())
	case ThreadEventMsg:
		if m.holdCloudResyncEvent(msg.Event) {
			return m, nil
		}
		if m.lateSideTurnCompleted(msg.Event) {
			// A late side completion cannot append a parent footer or clear the
			// parent's current turn. Release the side image before the completion
			// message arrives.
			m.flushGeneratedImages(firstNonEmpty(msg.Event.TurnID, m.currentTurnID))
			m.refreshTranscript()
			return m, m.refreshStatusControlsCmd()
		}
		cmd := m.applyThreadEvent(msg.Event)
		if m.agentsOverview != nil {
			cmd = bubbletea.Batch(cmd, m.refreshAgentsOverviewCmd())
		}
		return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd())
	case ThreadScopedEventMsg:
		cmd := m.applyThreadScopedEvent(msg)
		if m.agentsOverview != nil {
			cmd = bubbletea.Batch(cmd, m.refreshAgentsOverviewCmd())
		}
		return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd())
	case WarningEventMsg:
		if threadID := strings.TrimSpace(msg.ThreadID); threadID != "" && (m.State == nil || threadID != strings.TrimSpace(m.State.ThreadID)) {
			return m, nil
		}
		// Rust's ServerNotification::Warning arm coalesces initialization
		// diagnostics: before the startup window closes an ordinary warning joins
		// the retained StartupWarningsCell (source "Startup"); only later warnings
		// become their own "Warning" history cell.
		if message := strings.TrimSpace(msg.Message); !m.startupWarningsComplete {
			if message != "" && m.warningDisplay.ShouldDisplay(message) {
				m.mergeStartupWarnings(historycell.NewStartupWarnings([]string{message}))
			}
			return m, m.refreshStatusControlsCmd()
		}
		m.applyWarningMessage(msg.Message)
		return m, m.refreshStatusControlsCmd()
	case TerminalInteractionMsg:
		return m, m.applyTerminalInteraction(msg)
	case ThreadScopedSettingsUpdatedMsg:
		return m, m.applyThreadScopedSettingsUpdated(msg)
	case statusLineGitSummaryMsg:
		return m, m.applyStatusLineGitSummary(msg)
	case VoiceNotificationMsg:
		cmd := m.handleVoiceNotification(msg.Notification)
		// Keep exactly one reader outstanding while the session is live.
		return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd(), m.waitVoiceNotificationCmd())
	case VoiceSessionLockedMsg:
		return m, bubbletea.Batch(m.applyVoiceSessionLocked(msg), m.refreshStatusControlsCmd())
	case VoiceAnswerResultMsg:
		cmd := m.handleVoiceAnswerResult(msg)
		return m, bubbletea.Batch(cmd, m.refreshStatusControlsCmd())
	case VoiceSettingsMsg:
		m.applyVoiceSettings(msg)
		return m, nil
	case VoiceHelperAttachedMsg:
		if m.VoiceConversation.Running() && msg.AttemptID == m.VoiceConversation.AttemptID {
			m.realtimeHelperAttached = true
			m.voiceStripStartedAt = m.currentTime()
		} else if !m.VoiceConversation.Running() {
			// The attempt was reset while the helper was starting, so nothing
			// else will close it (Rust aborts the startup, #52756).
			_ = m.retireVoiceHelper(false)
		}
		return m, m.refreshStatusControlsCmd()
	case VoiceDevicesMsg:
		m.applyVoiceDevices(msg)
		return m, nil
	case VoiceDeviceSavedMsg:
		m.applyVoiceDeviceSaved(msg)
		return m, nil
	case VoiceInputChannelSavedMsg:
		m.applyVoiceInputChannelSaved(msg)
		return m, nil
	case VoiceSavedMsg:
		m.applyVoiceSaved(msg)
		return m, nil
	case VoiceSpeechResultMsg:
		m.handleVoiceSpeechResult(msg)
		return m, m.refreshStatusControlsCmd()
	case voiceMeterTickMsg:
		if !m.VoiceConversation.Running() {
			return m, nil
		}
		m.sampleVoicePeaks()
		return m, voiceMeterTickCmd()
	case voiceTranscriptFrameMsg:
		return m, m.handleVoiceTranscriptFrame(msg)
	case turnTipTickMsg:
		// A turn-tip deadline only needs a frame: the working tip is computed
		// while rendering, so the message itself has no state to apply.
		return m, nil
	case configNotificationTestMsg:
		return m, m.postConfigTestNotification()
	case configPanelProvidersLoadedMsg:
		return m, m.applyConfigPanelProvidersLoaded(msg)
	case configPanelProviderWriteResultMsg:
		return m, m.applyConfigPanelProviderWriteResult(msg)
	case asyncQuestionCountdownMsg:
		return m, m.asyncQuestionCountdownCmd()
	case permissionProfilesLoadedMsg:
		return m, m.applyPermissionProfilesLoaded(msg)
	case terminalSizePollMsg:
		m.applyTerminalSizePoll()
		return m, m.sizeMonitorTickCmd()
	case WorktreeBrowserLoadedMsg:
		return m, m.applyWorktreeBrowserLoaded(msg)
	case WorktreeBrowserRemovedMsg:
		m.applyWorktreeBrowserRemoved(msg)
		return m, nil
	case managedWorktreeStartMsg:
		return m, m.applyManagedWorktreeStart(msg)
	case ThreadSettingsUpdatedMsg:
		cmd := m.applyThreadSettingsUpdated(msg)
		if m.windowsSandboxRefreshPending {
			return m, bubbletea.Batch(cmd, m.refreshWindowsSandboxStateCmd())
		}
		return m, cmd
	case HookRunMsg:
		return m, m.applyHookRun(msg)
	case hookStatusTickMsg:
		return m, m.ensureHookStatusTick(m.currentTime())
	case HistoryCellMsg:
		m.applyHistoryCell(msg.Cell)
		return m, nil
	case RateLimitSnapshotMsg:
		cmd := m.applyRateLimitSnapshot(msg.Snapshot)
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), cmd)
	case RateLimitsResultMsg:
		return m, m.applyRateLimitsResult(msg)
	case threadUsageResultMsg:
		return m, m.applyThreadUsageResult(msg)
	case threadUsageRetryMsg:
		return m, m.applyThreadUsageRetry(msg)
	case threadUsageSettlementMsg:
		return m, m.applyThreadUsageSettlement(msg)
	case TokenActivityResultMsg:
		m.applyTokenActivityResult(msg)
		return m, nil
	case PlanHistoryResultMsg:
		m.applyPlanHistoryResult(msg)
		return m, nil
	case RateLimitResetCreditsResultMsg:
		m.applyRateLimitResetCreditsResult(msg)
		return m, nil
	case RateLimitResetConsumeResultMsg:
		return m, m.applyRateLimitResetConsumeResult(msg)
	case DiffResultMsg:
		return m, m.applyDiffResult(msg)
	case RecapGeneratedMsg:
		return m, m.applyRecapGeneratedMsg(msg)
	case ThreadNameSuggestedMsg:
		return m, m.applyThreadNameSuggested(msg)
	case AutomaticThreadNameSavedMsg:
		return m, m.applyAutomaticThreadNameSaved(msg)
	case recapCheckMsg:
		return m, m.applyRecapCheck(m.currentTime())
	case CyberPolicyErrorMsg:
		return m, m.applyCyberPolicyErrorMsg(msg)
	case TranscriptPreviewMsg:
		m.applyTranscriptPreview(msg)
		return m, nil
	case SessionTranscriptMsg:
		m.applySessionTranscript(msg)
		return m, nil
	case SessionTranscriptAcknowledgedMsg:
		m.applySessionTranscriptAcknowledged(msg)
		return m, nil
	case SessionPickerRefreshMsg:
		return m, m.applySessionPickerRefresh(msg)
	case SessionPickerRepoFilterMsg:
		return m, m.applySessionPickerRepoFilter(msg)
	case SessionResumeLookupMsg:
		return m, m.applySessionResumeLookup(msg)
	case DynamicToolThreadStartedMsg:
		return m, m.applyDynamicToolThreadStarted(msg)
	case DebugConfigResultMsg:
		m.applyDebugConfigResult(msg)
		return m, nil
	case GoalResultMsg:
		return m, bubbletea.Batch(m.applyGoalResult(msg), m.refreshStatusControlsCmd(), m.ensureGoalStatusTick())
	case GoalEditTextMsg:
		return m, bubbletea.Batch(m.applyGoalEditTextResult(msg), m.refreshStatusControlsCmd(), m.ensureGoalStatusTick())
	case GoalDraftMaterializeMsg:
		return m, bubbletea.Batch(m.applyGoalDraftMaterializeResult(msg), m.refreshStatusControlsCmd())
	case ReviewStartResultMsg:
		m.applyReviewStartResult(msg)
		return m, m.refreshStatusControlsCmd()
	case CompactStartResultMsg:
		return m, m.applyCompactStartResult(msg)
	case SideStartResultMsg:
		return m, m.applySideStartResult(msg)
	case SideCloseResultMsg:
		return m, m.applySideCloseResult(msg)
	case currentArchiveSideCleanupMsg:
		return m, m.applyCurrentArchiveSideCleanup(msg)
	case currentThreadArchiveMsg:
		return m, m.applyCurrentThreadArchive(msg)
	case archiveWaitFinishedMsg:
		return m, m.applyArchiveWaitFinished(msg)
	case SideParentStatusChangeMsg:
		m.applySideParentStatusChange(msg)
		return m, nil
	case ReviewBranchesResultMsg:
		m.applyReviewBranchesResult(msg)
		return m, nil
	case ReviewCommitsResultMsg:
		m.applyReviewCommitsResult(msg)
		return m, nil
	case GoalUpdatedMsg:
		m.applyGoalUpdated(msg.Goal, true)
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), m.ensureGoalStatusTick())
	case GoalClearedMsg:
		m.applyGoalCleared(msg.ThreadID, true)
		m.goalStatusTickActive = false
		return m, m.refreshStatusControlsCmd()
	case goalTickMsg:
		return m, m.updateGoalStatusTick()
	case SettingsWriteResultMsg:
		m.applySettingsWriteResult(msg)
		// Rust #67981: a row that stopped its clock while animations were off restarts
		// as soon as the settings record turns them back on.
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), m.takePendingPetLoadCmd(), m.ensureStatusRowTick())
	case ModelSelectionSyncMsg:
		m.applyModelSelectionSync(msg)
		return m, m.refreshStatusControlsCmd()
	case MemoryResetResultMsg:
		m.applyMemoryResetResult(msg)
		return m, nil
	case FeedbackSubmitResultMsg:
		m.applyFeedbackSubmitResult(msg)
		return m, nil
	case GuardianReviewMsg:
		m.applyGuardianReview(msg)
		return m, nil
	case AutoReviewDenialApproveResultMsg:
		m.applyAutoReviewDenialApproveResult(msg)
		return m, nil
	case WindowsSandboxSetupResultMsg:
		return m, m.applyWindowsSandboxSetupResult(msg)
	case WindowsSandboxSetupCompletedMsg:
		return m, m.applyWindowsSandboxSetupCompleted(msg.Completion)
	case WindowsSandboxSetupValidatedMsg:
		return m, m.applyWindowsSandboxSetupValidated(msg)
	case WindowsSandboxStateMsg:
		return m, m.applyWindowsSandboxStateMsg(msg)
	case HooksListResultMsg:
		m.applyHooksListResult(msg)
		return m, nil
	case HookConfigWriteResultMsg:
		return m, m.applyHookConfigWriteResult(msg)
	case PluginListResultMsg:
		return m, m.applyPluginListResult(msg)
	case PluginReadResultMsg:
		return m, m.applyPluginReadResult(msg)
	case PluginInstallResultMsg:
		return m, m.applyPluginInstallResult(msg)
	case PluginUninstallResultMsg:
		return m, m.applyPluginUninstallResult(msg)
	case PluginEnabledWriteResultMsg:
		return m, m.applyPluginEnabledWriteResult(msg)
	case MarketplaceAddResultMsg:
		return m, m.applyMarketplaceAddResult(msg)
	case MarketplaceRemoveResultMsg:
		return m, m.applyMarketplaceRemoveResult(msg)
	case MarketplaceUpgradeResultMsg:
		return m, m.applyMarketplaceUpgradeResult(msg)
	case PluginOpenURLResultMsg:
		m.applyPluginOpenURLResult(msg)
		return m, nil
	case OpenURLResultMsg:
		m.applyOpenURLResult(msg)
		return m, nil
	case TranscriptFileOpenResultMsg:
		return m, m.applyTranscriptFileOpenResult(msg)
	case PrimarySelectionReadResultMsg:
		m.applyPrimarySelectionRead(msg)
		return m, nil
	case PrimarySelectionWriteResultMsg:
		m.applyPrimarySelectionWriteResult(msg)
		return m, nil
	case StartupAnnouncementMsg:
		m.applyStartupAnnouncement(msg)
		return m, nil
	case MentionPluginInventoryResultMsg:
		m.applyMentionPluginInventoryResult(msg)
		return m, nil
	case MentionFileSearchResultMsg:
		m.applyMentionFileSearchResult(msg)
		return m, nil
	case TaskMentionSearchResultMsg:
		m.applyTaskMentionSearchResult(msg)
		return m, nil
	case TaskToolsAvailableMsg:
		m.applyTaskToolsAvailable(msg)
		return m, nil
	case ExperimentalFeaturesResultMsg:
		m.applyExperimentalFeaturesResult(msg)
		return m, nil
	case AppListResultMsg:
		m.applyAppListResult(msg)
		return m, nil
	case SidebarAgentsLoadedMsg:
		return m, m.applySidebarAgentsLoaded(msg)
	case AgentListResultMsg:
		return m, m.applyAgentListResult(msg)
	case AgentThreadVisibilityMsg:
		return m, m.setAgentThreadVisibilityFromNotification(msg.ThreadID, msg.Archived)
	case AgentThreadStatusMsg:
		return m, m.applyAgentThreadStatus(msg)
	case AgentThreadReadStateMsg:
		m.applyAgentThreadReadState(msg)
		return m, nil
	case agentsOverviewListMsg:
		return m, m.applyAgentsOverviewList(msg)
	case agentsOverviewGroupsUpdatedMsg:
		return m, m.applyAgentsOverviewGroupsUpdated(msg)
	case agentsOverviewSearchMsg:
		m.applyAgentsOverviewSearch(msg)
		return m, nil
	case agentsOverviewUsageLoadedMsg:
		return m, m.applyAgentsOverviewUsageLoaded(msg)
	case agentsOverviewUsageRefreshMsg:
		return m, m.refreshAgentsOverviewUsageCmd()
	case agentsOverviewNewSessionMsg:
		return m, m.applyAgentsOverviewNewSession(msg)
	case agentsOverviewNewWorktreeMsg:
		return m, m.applyAgentsOverviewNewWorktree(msg)
	case agentsOverviewPinMsg:
		return m, m.applyAgentsOverviewPin(msg)
	case agentsOverviewDevicePinMsg:
		return m, m.applyAgentsOverviewDevicePin(msg)
	case agentsOverviewSharedAndDevicePinMsg:
		return m, m.applyAgentsOverviewSharedAndDevicePin(msg)
	case remoteControlFinishedMsg:
		return m, m.handleRemoteControlFinished(msg)
	case agentsOverviewStopMsg:
		if msg.err != nil {
			m.agentsOverviewNotice = "Failed to stop background task: " + strings.TrimSpace(msg.err.Error())
		} else {
			m.agentsOverviewNotice = ""
		}
		m.agentsOverviewBusy = false
		return m, m.refreshAgentsOverviewCmd()
	case agentsOverviewRenameMsg:
		if msg.err != nil {
			m.agentsOverviewNotice = "Failed to rename task: " + strings.TrimSpace(msg.err.Error())
		} else {
			m.agentsOverviewNotice = ""
		}
		m.agentsOverviewBusy = false
		return m, m.refreshAgentsOverviewCmd()
	case agentsOverviewLifecycleMsg:
		return m, m.applyAgentsOverviewLifecycleResult(msg)
	case agentsOverviewPollMsg:
		return m, m.applyAgentsOverviewPoll()
	case KeyChordRevealMsg:
		// The pending prefix is state; a message only forces the delayed redraw.
		return m, nil
	case KeyChordTimeoutMsg:
		if m.pendingKeyChordPrefix != "" && m.pendingKeyChordStarted.Equal(msg.Started) {
			m.clearKeyChord()
		}
		return m, nil
	case rightClickPasteReadMsg:
		m.applyRightClickPasteRead(msg)
		return m, nil
	case AgentSwitchResultMsg:
		opening := m.agentsOverviewOpening
		m.applyAgentSwitchResult(msg)
		if msg.Err == nil {
			m.finishAgentsOverviewSelectedSearch(msg.ThreadID)
			m.markAgentsOverviewThreadRestored(msg.ThreadID)
		}
		if opening != "" && opening == strings.TrimSpace(msg.ThreadID) {
			pending := m.agentsOverviewPendingDockSelection
			m.agentsOverviewPendingDockSelection = nil
			if m.agentsOverview != nil && msg.Err != nil {
				m.agentsOverview.ClearOpening()
				m.agentsOverviewOpening = ""
			} else if pending != nil && m.agentsOverviewWorkspaceOpen() {
				m.finishAgentsOverviewDockedSelection(*pending)
			} else if !m.keepDockedAgentsOverviewAfterOpen() {
				m.closeAgentsOverview()
			}
		}
		// Rust #63184: returning to the calling conversation shows the file the
		// model asked for while another thread was visible.
		navigationCmd := m.completePendingViewNavigationArrival(msg.ThreadID, msg.Err)
		return m, batchSideCommands(m.refreshStatusControlsCmd(), m.drainPendingSidebarOpens(), navigationCmd)
	case SidebarOpenRequestMsg:
		return m, m.applySidebarOpenRequest(msg)
	case SideChatsLoadedMsg:
		return m, m.applySideChatsLoaded(msg)
	case SideChatPromptsLoadedMsg:
		return m, m.applySideChatPrompts(msg)
	case SidebarFilesLoadedMsg:
		return m, m.applySidebarFilesLoaded(msg)
	case SidebarFilePromotedMsg:
		return m, m.applySidebarFilePromoted(msg)
	case SidebarDocumentLoadedMsg:
		return m, batchSideCommands(m.applySidebarDocumentLoaded(msg), m.sidebarDocumentWatchCmd())
	case sidebarDocumentWatchTickMsg:
		return m, m.applySidebarDocumentWatchTick()
	case SideOpenResultMsg:
		return m, m.applySideOpenResult(msg)
	case WorkingDirectoryChangeResultMsg:
		m.applyWorkingDirectoryChangeResult(msg)
		// The replacement session can change the cwd, project root, and title,
		// all of which feed the terminal title.
		return m, bubbletea.Batch(m.refreshStatusControlsCmd(), m.takePendingPetLoadCmd())
	case WorkingStatusHeaderMsg:
		m.applyWorkingStatusHeader(msg)
		return m, nil
	case PromptSuggestionResultMsg:
		m.applyPromptSuggestionResult(msg)
		return m, nil
	case AgentNavigateResultMsg:
		return m, m.applyAgentNavigateResult(msg)
	case SkillsListResultMsg:
		m.applySkillsListResult(msg)
		return m, nil
	case SkillEnabledWriteResultMsg:
		return m, m.applySkillEnabledWriteResult(msg)
	case ExternalAgentDetectResultMsg:
		return m, m.applyExternalAgentDetectResult(msg)
	case ExternalAgentImportResultMsg:
		return m, m.applyExternalAgentImportResult(msg)
	case ExternalAgentImportCompletedResultMsg:
		m.applyExternalAgentImportCompletedResult(msg)
		return m, nil
	case SkillsInventoryResultMsg:
		m.applySkillsInventoryResult(msg)
		return m, nil
	case statuslineAuthoringSkillsMsg:
		m.applyStatuslineAuthoringSkills(msg)
		return m, nil
	case LogoutResultMsg:
		return m, m.applyLogoutResult(msg)
	case StreamStartedMsg:
		return m, waitForStream(msg.Messages)
	case ModalRequestMsg:
		if owner, ok := m.requestBackendOwner(msg.BackendID, ""); ok && m.deferBackendRequest(owner, nil, &msg) {
			return m, nil
		}
		m.openModal(msg)
		return m, nil
	case approvalPromptDelayMsg:
		return m, m.applyApprovalPromptDelay(msg)
	case ApprovalRequestMsg:
		return m, m.routeApprovalRequest(msg)
	case ElicitationRequestMsg:
		return m, m.openElicitationModal(msg)
	case ElicitationAbandonedMsg:
		return m, m.applyElicitationAbandoned(msg)
	case ServerRequestResolvedMsg:
		return m, m.applyServerRequestResolved(msg)
	case RequestUserInputMsg:
		return m, m.openRequestUserInputModal(msg)
	case requestUserInputTimeoutMsg:
		return m, m.applyRequestUserInputTimeout(msg)
	case forkCurrentSessionMsg:
		return m, m.applyForkCurrentSessionResult(msg)
	case streamEnvelopeMsg:
		var cmds []bubbletea.Cmd
		for _, streamMessage := range msg.Batch {
			if cmd := m.applyStreamMessage(streamMessage); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		if !msg.Done {
			cmds = append(cmds, waitForStream(msg.Messages))
		}
		return m, bubbletea.Batch(cmds...)
	case keymsg.KeyMsg:
		// Capture chat row-scroll eligibility before any handler can end an
		// active transcript interaction. Rust computes its keymap context set
		// first, so a key that exits Find or activity focus does not scroll in
		// the same press (#65774).
		chatScrollAllowed := m.fullscreenChatScrollAllowed()
		// Rust #61481: a cross-backend handoff leaves the update loop running,
		// so the draft stays editable and Ctrl+C can abandon the switch.
		if cmd, handled := m.updateBackendSwitchKey(msg); handled {
			return m, cmd
		}
		// Rust #59595/#59824: keyboard resize mode consumes arrows, h/l, shift
		// arrows and Enter/Esc before any other handler sees them.
		if handled, cmd := m.handleSidePaneResizeKey(msg); handled {
			return m, cmd
		}
		// Rust #47185 (app/input.rs): a fork started from the locked view owns
		// the keyboard until it completes, so a repeated shortcut cannot act on
		// the resulting view.
		if m.forkInProgress {
			// An explicit exit is never swallowed: a backend that never answers
			// must not trap the process in the pending fork. Everything else
			// belongs to the fork until it completes.
			if msg.Type != keymsg.KeyCtrlC && msg.Type != keymsg.KeyCtrlD {
				return m, nil
			}
		}
		if m.promptSuggestionTabAccepted {
			if msg.Type == keymsg.KeyTab {
				return m, nil
			}
			m.promptSuggestionTabAccepted = false
		}
		if msg.Type == keymsg.KeyEsc && m.renderedSelection.active {
			m.renderedSelection.clear()
			return m, nil
		}
		if msg.Type == keymsg.KeyEsc && m.transcriptSelection.active {
			m.transcriptSelection.clear()
			m.refreshTranscript()
			return m, nil
		}
		m.resetComposerFollow()
		m.activeKeyChord = ""
		if m.modal != nil {
			m.pendingKeyChordPrefix = ""
			m.pendingKeyChordStarted = time.Time{}
		}
		// Rust #51411: any key other than the image-paste shortcut clears the
		// suppression window so a fresh paste can proceed immediately.
		if m != nil && !isImagePasteKey(msg) {
			m.suppressImagePasteUntil = time.Time{}
		}
		// Rust #42584: legacy terminals encode Alt+character the same way as
		// Esc followed by that character. When Vim can consume the Esc and no
		// active binding claims the Alt stroke, replay both halves in order.
		if m.shouldRecoverVimInsertEscape(msg, m.legacyVimEscapeRecovery) {
			_, escapeCmd := m.update(keymsg.KeyMsg{Type: keymsg.KeyEsc})
			msg.Alt = false
			recoveredModel, characterCmd := m.update(msg)
			return recoveredModel, bubbletea.Sequence(escapeCmd, characterCmd)
		}
		// The warnings viewer (#48205/#48206) owns the keyboard while it is open;
		// no key is forwarded to the draft.
		if m.warningsView != nil {
			return m, m.updateWarningsViewKey(msg)
		}
		// Rust #54381: a key held across a preset-menu action must not reach the
		// child view. Bubble Tea reports auto-repeat as repeated presses, so the
		// guard uses a bounded window like Rust's legacy repeat handling.
		if !(msg.Type == keymsg.KeyRunes && msg.Paste) &&
			m.consumeQuickDialKeyGuard(keySpecFromKeyMsg(msg)) {
			return m, nil
		}
		// Rust #57224: a held Enter/Esc/q that left transcript selection must not
		// submit the preserved composer draft.
		if !(msg.Type == keymsg.KeyRunes && msg.Paste) &&
			m.consumeSelectExitGuard(keySpecFromKeyMsg(msg)) {
			return m, nil
		}
		// Rust #63193: a rewind or fork restores the composer while earlier
		// keystrokes may still be buffered, so a held Enter cannot submit the
		// restored prompt and a trailing Escape cannot reopen browsing.
		if !(msg.Type == keymsg.KeyRunes && msg.Paste) &&
			m.consumeThreadTransitionGuard(msg) {
			return m, nil
		}
		// Rust #54381: pasting dismisses the passive preset HUD and is then
		// handled as normal composer input.
		if msg.Type == keymsg.KeyRunes && msg.Paste {
			m.quickDialMenu = false
		}
		if m.quickDialMenu {
			if cmd, handled := m.updateQuickDialMenuKey(msg); handled {
				return m, cmd
			}
		}
		if msg.Type == keymsg.KeyRunes && msg.Paste {
			m.pendingKeyChordPrefix = ""
			m.pendingKeyChordStarted = time.Time{}
			m.clearLeaderChord()
			pasted := string(msg.Runes)
			// Rust #64054 routes Paste to focused sidebar content before any
			// composer/dashboard paste handler. A document Find editor owns its
			// pasted query; other focused sidebar states consume it unchanged.
			if m.sidebarChooserFocused && m.sidebarDocumentVisible() {
				m.pasteSidebarDocumentFind(m.sidebarDocumentActiveTab(), pasted)
				return m, nil
			}
			if m.sidebarChooserFocused && m.sidebarChooserVisible() {
				return m, nil
			}
			// Rust #45262: an active Ctrl+R search owns pastes. Empty or
			// sanitized-empty pastes are consumed without changing the match.
			if m.historySearch != nil && m.historySearch.Active && m.modal == nil {
				draft, _ := m.historySearch.AppendPastedQuery(pasted)
				m.showHistorySearchDraft(draft)
				m.clearComposerPasteWindow()
				return m, nil
			}
			// Handle bracketed paste before overlays, popups and keymaps. Windows
			// Terminal commonly delivers Ctrl+V/right-click paste through this
			// path rather than as KeyCtrlV.
			if pasted != "" && m.modal == nil {
				if m.mainFind.active() && m.overlay == nil {
					m.editMainTranscriptFindQuery(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: msg.Runes})
					return m, nil
				}
				// Rust #45764: the analytics dashboard owns the screen, so a
				// paste can never reach the retained composer draft.
				if m.analyticsDashboard != nil && m.analyticsDashboard.active {
					return m, nil
				}
				// Rust #44027: the dashboard composer owns typing/paste while
				// the overview is open.
				if m.agentsOverview != nil {
					for _, r := range pasted {
						m.agentsOverview.TypeChar(r)
					}
					return m, nil
				}
				// Rust #42897: pasting opens the editable Other choice.
				if m.asyncQuestions.Expanded() && m.asyncQuestions.HasOptions() {
					m.asyncQuestions.SelectOther()
				}
				m.beginComposerPasteEdit()
				m.insertComposerPaste(pasted)
				m.finishComposerEdit()
				m.extendComposerPasteWindow(m.currentTime())
				m.refreshSlashPopup()
				return m, m.refreshSkillPopup()
			}
		}
		if m.overlay != nil {
			return m, m.updateTranscriptOverlayKey(msg)
		}
		if m.analyticsDashboard != nil && m.analyticsDashboard.active {
			m.analyticsDashboard.handleKey(m, msg)
			return m, m.analyticsDashboard.nextPollCmd()
		}
		if m.agentsOverview != nil {
			if handled, cmd := m.handleDockedAgentsOverviewKey(msg); handled {
				return m, cmd
			}
			if m.agentsOverviewCenterOwnsInput() {
				// Rust #70413: the root Command Center accepts Back/Forward
				// until a nested editor (search, rename, help, ...) owns the keys.
				// Chords still complete before navigation is checked.
				if handled, cmd := m.handleKeyChordKey(keySpecFromKeyMsg(msg), m.currentTime()); handled {
					return m, cmd
				}
				// Completed chords (and an already-pending leader prefix) are
				// routed before direct Back/Forward and before Agents' h/l.
				if handled, cmd := m.handleAgentsOverviewWorkspaceChord(keySpecFromKeyMsg(msg)); handled {
					return m, cmd
				}
				if m.requestViewNavigationKey(msg) {
					return m, nil
				}
				return m, m.updateAgentsOverviewKey(msg)
			}
		}
		if m.readOnlyThread {
			if m.providerError != nil {
				// Rust #58202: a chat blocked by a provider change advertises
				// continue/new/other-chats instead of the external-writer keys.
				return m, m.handleProviderErrorKey(msg, keySpecFromKeyMsg(msg))
			}
			// Rust #43253: a conversation owned by another app accepts only the
			// notice's advertised keys (R retry, exit, transcript).
			return m, m.handleReadOnlyThreadKey(msg, keySpecFromKeyMsg(msg))
		}
		if handled, cmd := m.handleShortcutOverlayKey(msg); handled {
			return m, cmd
		}
		if m.transcriptSelection.active || m.renderedSelection.active || m.composerSelection.active {
			keySpec := keySpecFromKeyMsg(msg)
			// Pending chords complete before a selection copy is considered.
			if m.leaderChordPending || m.pendingKeyChordPrefix != "" || m.activeKeyChord != "" {
				if handled, cmd := m.handleKeyChordKey(keySpec, m.currentTime()); handled {
					return m, cmd
				}
				if handled, cmd := m.handleLeaderChordKey(keySpec, nil); handled {
					return m, cmd
				}
			}
		}
		selKey := m.baseCommandCopy.SelectionKey(msg)
		if m.composerSelection.active {
			if msg.Type == keymsg.KeyEsc {
				m.composerSelection.clear()
				return m, nil
			}
			if keymsg.IsCopyKey(keymsg.Key(selKey)) {
				cmd := m.copyComposerSelection(false)
				return m, cmd
			}
			if handled, cmd := m.triggerConfiguredKeyChord(keySpecFromKeyMsg(msg)); handled {
				return m, cmd
			}
			if m.baseCommandCopy == BaseCommandCopySuppressed {
				if handled, cmd := m.dispatchActiveLayoutGlobalAction(msg, keySpecFromKeyMsg(msg)); handled {
					return m, cmd
				}
			}
		}
		if m.transcriptSelection.active {
			if keymsg.IsCopyKey(keymsg.Key(selKey)) {
				cmd := m.copyTranscriptSelection(false)
				m.transcriptSelection.clear()
				m.refreshTranscript()
				return m, cmd
			}
			if handled, cmd := m.triggerConfiguredKeyChord(keySpecFromKeyMsg(msg)); handled {
				return m, cmd
			}
			if m.baseCommandCopy == BaseCommandCopySuppressed {
				if handled, cmd := m.dispatchActiveLayoutGlobalAction(msg, keySpecFromKeyMsg(msg)); handled {
					return m, cmd
				}
			}
			m.transcriptSelection.clear()
		}
		if m.renderedSelection.active {
			if keymsg.IsCopyKey(keymsg.Key(selKey)) {
				cmd := m.copyRenderedSelection(false)
				m.renderedSelection.clear()
				m.refreshTranscript()
				return m, cmd
			}
			if handled, cmd := m.triggerConfiguredKeyChord(keySpecFromKeyMsg(msg)); handled {
				return m, cmd
			}
			if m.baseCommandCopy == BaseCommandCopySuppressed {
				if handled, cmd := m.dispatchActiveLayoutGlobalAction(msg, keySpecFromKeyMsg(msg)); handled {
					return m, cmd
				}
			}
			m.renderedSelection.clear()
		}
		if m.mainFind.active() && msg.Type == keymsg.KeyCtrlC {
			// Rust #50039: Ctrl+C cancels Find and restores the pre-search
			// presentation instead of interrupting or quitting the session.
			m.cancelMainTranscriptFind()
			return m, nil
		}
		// Rust #51411: Alt+V is the keymap's fixed image-paste alias alongside
		// Ctrl+V, and Bubble Tea delivers it as an Alt rune rather than a
		// dedicated key type. It shares the same suppression window.
		if isImagePasteKey(msg) && msg.Type != keymsg.KeyCtrlV &&
			m.modal == nil && m.overlay == nil {
			return m, m.pasteClipboardShortcut()
		}
		switch msg.Type {
		case keymsg.KeyCtrlC:
			// Rust #65162: lists and approval prompts reserve Ctrl+C for
			// cancellation, even while a background turn keeps running.
			if m.modal != nil && (m.modal.kind == ModalKindApproval || m.modal.kind == ModalKindElicitation || m.modal.kind == ModalKindPicker) {
				if m.modalCancelKey(msg) {
					m.suppressCurrentViewKeyUntilRelease()
					return m, m.respondModal(true)
				}
				return m, m.updateModal(msg)
			}
			if m.sidebarDocumentVisible() && m.sidebarChooserFocused {
				// Rust side_focus: Ctrl+C over the focused sidebar hides the pane
				// and returns to the parent composer.
				tab := m.sidebarDocumentActiveTab()
				cmd := m.closeSidebarDocumentTab(tab.ID)
				return m, batchSideCommands(cmd, m.closeSidebarChooser())
			}
			if m.sidebarChooserVisible() && m.sidebarChooserFocused {
				// Rust #60319: Ctrl+C dismisses the chooser and returns focus to
				// the main composer, preserving its draft.
				m.suppressCurrentViewKeyUntilRelease()
				return m, batchSideCommands(m.closeSidebarChooser(), m.focusMainComposer())
			}
			if m.modal != nil && m.modal.kind == ModalKindExperimental {
				return m, m.updateModal(msg)
			}
			if m.modal != nil && (m.modal.customPrompt != nil || m.modal.manageSkills != nil || m.modal.externalAgentMigration != nil || m.modal.hooksBrowser != nil || m.modal.pluginBrowser != nil || m.modal.keymapInspector != nil) {
				return m, m.updateModal(msg)
			}
			if m.modal != nil && m.modal.sessionPicker != nil {
				return m, m.respondModal(true)
			}
			if m.isTaskRunning() {
				if m.localDaemonSession && m.composerIsEmpty() && !m.inSideConversation() {
					m.openRunningTaskExitMenu()
					return m, nil
				}
				return m, m.interruptRunningTask()
			}
			if m.inSideConversation() {
				return m, m.returnFromSideConversation()
			}
			return m, m.quitCmd()
		case keymsg.KeyCtrlD:
			if m.modal != nil && (m.modal.externalAgentMigration != nil || m.modal.hooksBrowser != nil || m.modal.pluginBrowser != nil || m.modal.keymapInspector != nil) {
				return m, m.updateModal(msg)
			}
			return m, m.quitCmd()
		case keymsg.KeyCtrlV:
			// Bubble Tea does not provide a portable text-paste message on all
			// terminals. Read the native clipboard explicitly and insert it into
			// the focused composer.
			if m.modal == nil && m.overlay == nil {
				return m, m.pasteClipboardShortcut()
			}
		}
		if m.modal != nil {
			cmd := m.updateModal(msg)
			if m.modal == nil {
				cmd = bubbletea.Batch(cmd, m.maybeReleasePickerQueue())
			}
			return m, cmd
		}
		if m.sidebarDocumentVisible() && m.sidebarChooserFocused {
			if keymsg.IsCopyKey(keymsg.Key(selKey)) {
				if handled, cmd := m.copyActiveSelection(); handled {
					return m, cmd
				}
			}
			if handled, cmd := m.updateSidebarDocumentKey(msg); handled {
				return m, cmd
			}
			// The focused reader consumes the keys it does not bind so they
			// cannot reach the parent composer underneath.
			return m, nil
		}
		if m.sidebarChooserVisible() && m.sidebarChooserFocused {
			if handled, cmd := m.updateSidebarChooserKey(msg); handled {
				return m, cmd
			}
			// Rust #59767: the chooser owns input while focused, so completion
			// popups and repeated activation keys never consume its keys.
			return m, nil
		}
		if m.sidebarReaderFocused {
			if keymsg.IsCopyKey(keymsg.Key(selKey)) {
				if handled, cmd := m.copyActiveSelection(); handled {
					return m, cmd
				}
			}
			if cmd, handled := m.updateSidebarReaderKey(msg); handled {
				return m, cmd
			}
		}
		if m.windowsSandboxSetupActive {
			return m, nil
		}
		if m.mainFind.active() {
			if handled, cmd := m.updateMainTranscriptFindKey(msg); handled {
				return m, cmd
			}
		}
		if m.activityFocus.active {
			if handled, cmd := m.updateTranscriptActivityFocusKey(msg); handled {
				return m, cmd
			}
		}
		if cmd, handled := m.handleSecuritySetupKey(msg); handled {
			return m, cmd
		}
		if cmd, handled := m.handleBackendBannerKey(msg); handled {
			return m, cmd
		}
		if cmd, handled := m.handleYearRecapBannerKey(msg); handled {
			return m, cmd
		}
		if cmd, handled := m.handleGatewayOrganizationNoticeKey(msg); handled {
			return m, cmd
		}
		// Rust #45454: an unmodified Tab inside a paste burst is captured before
		// any popup or shortcut dispatch, so pasted indentation is never mistaken
		// for a completion, submit, or queue action.
		if msg.Type == keymsg.KeyTab {
			now := m.currentTime()
			if m.shouldPasteBurstTabInsertInsteadOfShortcut(now) {
				m.insertComposerPasteTab()
				m.extendComposerPasteWindow(now)
				return m, nil
			}
		}
		if cmd, handled := m.updateSkillPopupKey(msg); handled {
			return m, cmd
		}
		if cmd, handled := m.updateSlashPopupKey(msg); handled {
			return m, cmd
		}
		keySpec := keySpecFromKeyMsg(msg)
		if m.handlePromptSuggestionKey(msg, keySpec) {
			return m, nil
		}
		if handled, cmd := m.handleKeyChordKey(keySpec, m.currentTime()); handled {
			return m, cmd
		}
		if handled, cmd := m.handleLeaderChordKey(keySpec, nil); handled {
			return m, cmd
		}
		// Rust #70413: Back/Forward run against the main screens. The outer
		// Update executes the queued direction after recording this view.
		if m.requestViewNavigationKey(msg) {
			return m, nil
		}
		// Rust #65774: configured chat row-scroll shortcuts move the owned
		// transcript one wrapped row without touching the composer draft.
		if m.applyFullscreenChatScrollKey(keySpec, chatScrollAllowed) {
			return m, nil
		}
		if m.keyMatches("chat", "open_presets", keySpec) {
			return m, m.openQuickDialMenu()
		}
		if msg.Alt && m.composerIsEmpty() && len(m.attachments) == 0 {
			switch msg.Type {
			case keymsg.KeyLeft:
				return m, m.navigateAgent(-1)
			case keymsg.KeyRight:
				return m, m.navigateAgent(1)
			}
		}
		if msg.Type == keymsg.KeyEsc && !m.slashPopup.Active && !m.skillPopup.Active {
			// Rust #62157: Esc leaves the watch-only subagent reader for the
			// Subagents list with the same agent selected, ahead of backtrack
			// priming because the reader owns Escape while it is open.
			if cmd, handled := m.escapeWatchOnlyReader(); handled {
				m.suppressCurrentViewKeyUntilRelease()
				return m, cmd
			}
		}
		// Rust app_backtrack: Esc primes/advances prompt editing, Enter confirms
		// a primed selection, and any other key cancels the primed state.
		switch msg.Type {
		case keymsg.KeyEsc:
			if m.shouldHandleBacktrackEsc() {
				// Rust #46739 remembers the owned reading position before the
				// first Escape returns a paused viewport to latest.
				if !m.backtrack.Primed && !m.backtrack.OverlayPreviewActive && m.browsingOrigin == nil {
					m.browsingOrigin = &transcriptBrowsingOrigin{offset: m.transcript.YOffset}
				}
				cmd := m.handleBacktrackEscKey()
				// Rust's owned-transcript Esc handler returns a paused viewport
				// to latest in the same press that primes backtrack.
				if m.canReturnToLatest() && !m.backtrack.OverlayPreviewActive {
					m.jumpToTranscriptLatest()
				}
				return m, cmd
			}
			if m.shouldRejectSideBacktrackEsc() {
				m.rejectSideBacktrackEsc()
				return m, nil
			}
		case keymsg.KeyEnter:
			if tuiapp.ShouldConfirmBacktrackFromMain(m.backtrack.Primed, m.backtrack.NthUserMessage, m.backtrackComposerEmpty()) {
				return m, m.confirmBacktrackFromMain()
			}
		}
		if m.backtrack.Primed && tuiapp.ShouldResetPrimedBacktrackOnKeyPress(true, keySpec) {
			m.resetBacktrackState()
		}
		// Rust #41917: a plain Left press on an empty, focused composer opens
		// the agents overview in local-daemon sessions. Explicit editor/Vim
		// remaps and every transient input surface take precedence.
		if PlainKey(keymsg.KeyLeft).IsPress(msg) && m.agentsNavigationAvailable() {
			return m, m.applyAgentsCommand()
		}
		if m.keyMatches("global", "toggle_side_conversation", keySpec) ||
			(keySpec == "ctrl-7" && m.keyMatches("global", "toggle_side_conversation", "ctrl-/")) {
			return m, m.toggleSideConversation()
		}
		if m.keyMatches("global", "clear_terminal", keySpec) {
			// Rust #58266: Ctrl+L clears the screen without discarding the
			// transcript; only the terminal's painted output is replaced.
			return m, m.clearTerminalForCommand()
		}
		if m.keyMatches("global", "open_transcript", keySpec) {
			return m, m.openTranscriptOverlay()
		}
		if m.keyMatches("global", "find_transcript", keySpec) {
			// Rust #46734 (app/input.rs:584-597): the global find-transcript
			// shortcut opens the transcript and starts its search bar.
			return m, m.openTranscriptFind()
		}
		if m.keyMatches("global", "select_transcript", keySpec) {
			// Rust #57223: open the transcript with keyboard selection active.
			return m, m.beginTranscriptSelection()
		}
		if m.keyMatches("global", "focus_activity", keySpec) {
			m.focusTranscriptActivity()
			return m, nil
		}
		if m.keyMatches("global", "open_agents", keySpec) {
			return m, m.applyAgentsCommand()
		}
		if m.canHideAllSidebars() && m.keyMatches("global", "hide_all_sidebars", keySpec) {
			return m, m.hideAllSidebars()
		}
		if m.keyMatches("global", "open_warnings", keySpec) {
			m.openWarningsView()
			return m, nil
		}
		if m.keyMatches("global", "copy", keySpec) {
			m.copyLastAgentResponse()
			return m, nil
		}
		if m.keyMatches("global", "toggle_raw_output", keySpec) {
			return m, m.toggleRawOutputMode()
		}
		if m.applyTranscriptNavigationKey(msg) {
			return m, nil
		}
		if cmd, handled := m.applyAsyncQuestionKey(msg, keySpec); handled {
			return m, cmd
		}
		if cmd, handled := m.applyPermissionShortcutKey(keySpec); handled {
			return m, cmd
		}
		if m.applyActiveHistorySearchKey(msg, keySpec) {
			return m, nil
		}
		if m.applyEditQueuedMessageKey(msg, keySpec) {
			return m, nil
		}
		if m.applyEditorKillYankKey(msg, keySpec) {
			return m, nil
		}
		if m.applyVimModeKey(msg, keySpec) {
			return m, nil
		}
		// Rust #63599: Ctrl+R starts a fresh reconnect attempt in an eligible
		// disconnected conversation. Vim Normal mode keeps Ctrl+R redo because
		// the composer only accepts the shortcut in Insert mode.
		if m.appServerDisconnected && keySpec == "ctrl-r" && m.acceptsReconnectShortcut() {
			if cmd := m.retryReconnect(); cmd != nil {
				m.clearComposerPasteWindow()
				return m, cmd
			}
		}
		if m.applyComposerEditHistoryKey(keySpec) {
			return m, nil
		}
		if m.handleReturnToLatestKey(msg) {
			return m, nil
		}
		if m.maybeBeginHistorySearch(keySpec) {
			return m, nil
		}
		if m.applyInputHistoryKey(msg) {
			return m, m.refreshSkillPopup()
		}
		now := m.currentTime()
		if msg.Type == keymsg.KeyRunes {
			m.noteComposerRunes(msg.Runes, now)
		}
		if m.isTaskRunning() && m.keyMatches("chat", "interrupt_turn", keySpec) {
			m.clearComposerPasteWindow()
			for _, pending := range m.pendingSteers {
				if !pending.NeedsConfirmation && (pending.TurnID == "" || pending.TurnID == m.currentTurnID) {
					m.steerInterruptThreadID = m.currentThreadID()
					m.steerInterruptTurnID = m.currentTurnID
					break
				}
			}
			return m, m.interruptRunningTask()
		}
		if m.keyMatches("chat", "toggle_voice_mute", keySpec) {
			m.clearComposerPasteWindow()
			m.toggleVoiceMicrophoneFromKey()
			return m, m.refreshStatusControlsCmd()
		}
		if m.keyMatches("chat", "toggle_voice", keySpec) {
			m.clearComposerPasteWindow()
			return m, m.toggleVoiceConversationFromKey()
		}
		if m.keyMatches("global", "open_external_editor", keySpec) {
			m.clearComposerPasteWindow()
			return m, m.openExternalEditor()
		}
		if msg.Type == keymsg.KeyEnter {
			if m.shouldPasteBurstEnterInsertNewline(now) {
				m.extendComposerPasteWindow(now)
				return m, m.insertComposerNewline()
			}
		}
		if (m.threadUnavailable || m.appServerDisconnected) && m.keyMatches("composer", "submit", keySpec) {
			// Rust #46566/#63258: restricted input keeps drafts editable while only
			// recovery and local commands may be submitted.
			m.clearComposerPasteWindow()
			// Rust #61710: a highlighted completion (including one selected with
			// a custom submit key) dispatches instead of the raw draft. A blocked
			// row and its draft stay untouched.
			if m.slashPopup.Active {
				if !m.restrictedPopupCommandAllowed() {
					return m, nil
				}
				cmd, _ := m.dispatchSelectedSlashCommand()
				return m, cmd
			}
			return m, m.submitComposer()
		}
		if m.keyMatches("composer", "submit", keySpec) {
			m.clearComposerPasteWindow()
			if m.asyncQuestions.Expanded() && m.asyncQuestions.UnansweredCount() > 0 {
				// Rust #60462: an answer submitted during a turn reaches the
				// running turn through Cloud's start-or-steer admission instead of
				// waiting in the queue.
				if m.isUserTurnPendingOrRunning() {
					return m, m.submitAsyncQuestionAnswerDuringTurn()
				}
				return m, m.submitAsyncQuestionAnswer(false)
			}
			if m.isUserTurnPendingOrRunning() {
				if cmd, handled := m.submitRunningSlashCommand(); handled {
					return m, cmd
				}
				// Rust input_flow.rs:63-81: a prompt whose turn/start has not
				// produced turn/started yet has no active turn to steer, so
				// Enter queues it as a follow-up instead of recording a
				// rejected steer that waits for the end of the turn.
				if m.userTurnPendingStart {
					return m, m.queueComposer(true)
				}
				return m, m.steerComposer()
			}
			return m, m.submitComposer()
		}
		if m.keyMatches("composer", "queue", keySpec) {
			m.clearComposerPasteWindow()
			if m.asyncQuestions.Expanded() && m.asyncQuestions.UnansweredCount() > 0 {
				return m, m.submitAsyncQuestionAnswer(true)
			}
			if m.isUserTurnPendingOrRunning() {
				if cmd, handled := m.submitRunningSlashCommand(); handled {
					return m, cmd
				}
				// Rust #67313 handle_queue_key: during a persistent turn Tab sends
				// ordinary prompts as steering input. Shell and slash commands keep
				// their existing dispatch paths instead of becoming steering text.
				if m.persistentTurn && m.isAgentTurnRunning() && !m.isBangShellCommand() &&
					!m.composerStartsSlashCommand() {
					return m, m.steerComposer()
				}
				return m, m.queueComposer(true)
			}
			if m.shouldSubmitOnTab() {
				return m, m.submitComposer()
			}
		}
		if msg.Type != keymsg.KeyRunes {
			m.clearComposerPasteWindow()
		}
		if m.keyMatches("editor", "insert_newline", keySpec) {
			return m, m.insertComposerNewline()
		}
	case mousemsg.MouseMsg:
		// Rust #67596: wheel reports still arrive while capture is off, so the
		// vertical wheel keeps scrolling, but a queued press, release, drag or
		// motion belongs to the terminal's own gesture and is dropped.
		if !m.forwardsMouseEvent(msg) {
			return m, nil
		}
		if m.mouseCapturePolicy == mouseCaptureDisabled {
			// A wheel can arrive before the draw that cancels a lost drag.
			m.overlay.EndPointerDrag()
		}
		if m.agentsOverview != nil {
			// Rust #62986: the dock owns presses over its own pane and the
			// divider; the conversation column keeps its usual handling.
			if cmd, handled := m.handleAgentsOverviewDockMouse(msg); handled {
				return m, cmd
			}
			// Rust #62990: a click selects and opens the painted task row.
			if cmd, handled := m.updateAgentsOverviewMouse(msg); handled {
				return m, cmd
			}
		}
		// Rust #62390: the painted link under the pointer is highlighted on the
		// next draw, which this message already triggers.
		if msg.Action == mousemsg.MouseActionMotion {
			m.hoverPointerX, m.hoverPointerY, m.hoverPointerSet = msg.X, msg.Y, true
		}
		if m.pendingBackendSwitch != nil {
			// The handoff accepts only the right-click paste trigger; other
			// transcript and navigation gestures wait for adoption.
			if cmd := m.startRightClickPaste(msg); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
		if m.shortcutHUDContains(msg) && !isMouseWheel(msg.Button) &&
			(m.leaderChordPending || m.pendingKeyChordPrefix != "" || m.quickDialMenu) {
			if msg.Action == mousemsg.MouseActionPress {
				m.pendingKeyChordPrefix = ""
				m.pendingKeyChordStarted = time.Time{}
				m.quickDialMenu = false
				m.clearLeaderChord()
			}
			m.sidebarPress = nil
			return m, nil
		}
		if m.shouldDismissShortcutForMouse(msg) {
			m.pendingKeyChordPrefix = ""
			m.pendingKeyChordStarted = time.Time{}
			m.quickDialMenu = false
			m.clearLeaderChord()
		}
		if handled, cmd := m.handleSidePaneMouse(msg); handled {
			return m, cmd
		}
		if m.handleWarningsViewMouse(msg) {
			return m, nil
		}
		if handled, cmd := m.handleComposerSelectionMouse(msg); handled {
			return m, cmd
		}
		// Rust #50109: a wheel gesture over a scrollable owned-screen prompt
		// browses the draft and leaves transcript selection, search, and
		// activity focus untouched.
		if m.handleComposerWheel(msg) {
			return m, nil
		}
		if m.handlePinnedPromptClick(msg) {
			return m, nil
		}
		if handled, cmd := m.handleFollowControlMouse(msg); handled {
			return m, cmd
		}
		if handled, cmd := m.startPrimarySelectionPaste(msg); handled {
			return m, cmd
		}
		if handled, cmd := m.handleComposerGapLinkClick(msg); handled {
			return m, cmd
		}
		if handled, cmd := m.handleThreadLinkClick(msg); handled {
			return m, cmd
		}
		if handled, cmd := m.handleDocumentLinkClick(msg); handled {
			return m, cmd
		}
		if handled, cmd := m.handleWebLinkClick(msg); handled {
			return m, cmd
		}
		// Rust pointer_down toggles an activity disclosure before it starts a
		// text selection, so the control wins an unmodified left press.
		if m.handleTranscriptDisclosureClick(msg) {
			return m, nil
		}
		// A left press that misses the control clears activity focus but keeps
		// explicitly expanded details (Rust pointer_down).
		m.dismissTranscriptActivityFocusOnClick(msg)
		if handled, cmd := m.handleRenderedSelectionMouse(msg); handled {
			if msg.Action == mousemsg.MouseActionPress {
				// A painted status/footer/tip surface inside the transcript wins
				// the press, so the two selection modes never stay active together.
				m.transcriptSelection.clear()
			}
			return m, cmd
		}
		if handled, cmd := m.handleTranscriptSelectionMouse(msg); handled {
			return m, cmd
		}
		if m.handleWelcomeBlossomClick(msg) {
			return m, nil
		}
		if m.overlay != nil {
			return m, m.updateTranscriptOverlayMouse(msg)
		}
		// Rust #50209: a host that reports wheel motion scrolls the transcript
		// through the configurable multiplier applied to one row per event.
		// Rust #48805 (codex-rs/tui/src/app/owned_transcript.rs
		// ::handle_owned_transcript_event) keeps a modal's input ownership but
		// still lets the wheel move the visible transcript, while a completion
		// popup keeps refusing every gesture - the wheel included.
		if rows, wheel := m.transcriptWheelRows(msg); wheel {
			if m.slashPopup.Active || m.skillPopup.Active || m.mentionPopup != nil {
				return m, nil
			}
			m.scrollTranscriptRows(rows)
			return m, nil
		}
		// #48118: an unmodified right-button press is the fullscreen fallback
		// trigger when no overlay, modal or selection owns the input.
		if cmd := m.startRightClickPaste(msg); cmd != nil {
			return m, cmd
		}
		// An owned screen has already handled the transcript wheel above. Inline
		// mode leaves unconsumed gestures to the terminal so native scrollback,
		// selection/copy, and paste keep working (Rust TranscriptMode::Terminal).
		return m, nil
	}

	var cmd bubbletea.Cmd
	m.transcript, cmd = m.transcript.Update(message)
	if _, mouse := message.(mousemsg.MouseMsg); mouse {
		m.activityFollow = m.transcript.AtBottom()
	}
	if key, ok := message.(keymsg.KeyMsg); ok && recordsComposerApprovalDelayActivity(key) {
		m.recordComposerActivityAt(m.currentTime())
	}
	var composerCmd bubbletea.Cmd
	composerBefore := m.composer.Value()
	if key, ok := message.(keymsg.KeyMsg); ok {
		message = m.resolveComposerEditorBinding(key)
	}
	m.beginComposerEdit(message)
	if handled, prefixCmd := m.handleComposerPrefixKey(message); handled {
		composerCmd = prefixCmd
		m.syncComposerElements(composerBefore)
		m.finishComposerEdit()
		m.refreshSlashPopup()
		return m, bubbletea.Batch(cmd, composerCmd)
	}
	if key, ok := message.(keymsg.KeyMsg); ok {
		if handled, selectionCmd := m.applyComposerSelectionKey(key); handled {
			m.syncComposerPrefixAfterEdit(composerBefore)
			m.syncComposerElements(composerBefore)
			m.finishComposerEdit()
			m.refreshSlashPopup()
			return m, bubbletea.Batch(cmd, selectionCmd)
		}
	}
	m.composer, composerCmd = m.composer.Update(mousemsg.OriginalMessage(keymsg.OriginalMessage(message)))
	m.syncComposerPrefixAfterEdit(composerBefore)
	m.syncComposerElements(composerBefore)
	m.finishComposerEdit()
	m.refreshSlashPopup()
	skillPopupCmd := m.refreshSkillPopup()
	return m, bubbletea.Batch(cmd, composerCmd, skillPopupCmd)
}

// composerCursorShape mirrors Rust ChatComposer::cursor_style_with_options.
// A focused Vim Normal draft uses a steady block; Insert and interactive
// footers keep a steady bar. Bubble Tea has no default-shape constant, but its
// cursor encoder maps shape -1 with Blink=false to DECSCUSR 0 (DefaultUserShape).
const composerCursorDefaultShape = bubbletea.CursorShape(-1)

func (m *Model) composerCursorShape() (bubbletea.CursorShape, bool) {
	if m == nil {
		return composerCursorDefaultShape, false
	}
	if m.composerFooterOwnsCursor() || (m.vimMode && m.vimInsert) {
		return bubbletea.CursorBar, false
	}
	if m.composerCursorUsesSteadyBlock() {
		return bubbletea.CursorBlock, false
	}
	return composerCursorDefaultShape, false
}

// composerFooterOwnsCursor mirrors Rust TranscriptFooter::is_interactive for
// the shell surfaces that replace the composer footer and take input focus.
func (m *Model) composerFooterOwnsCursor() bool {
	return m != nil && (m.activityFocus.active || m.mainFind.active() ||
		m.transcriptSelection.active || m.sideResize != nil ||
		m.sidebarReaderFind.active())
}

func (m *Model) composerCursorUsesSteadyBlock() bool {
	return m != nil && m.terminalFocused && m.vimMode && !m.vimInsert &&
		!m.vimSearchMode && !m.vimReplaceMode &&
		(m.historySearch == nil || !m.historySearch.Active)
}

// composerCursorStyleSequence returns the DECSCUSR sequence that Bubble Tea's
// cursor encoder produces for the selected shape and blink state. Keeping this
// mapping next to the cursor choice makes the default-user-shape reset explicit
// in tests instead of relying on a display-text block.
func (m *Model) composerCursorStyleSequence() string {
	shape, blink := m.composerCursorShape()
	style := int(shape)*2 + 1
	if !blink {
		style++
	}
	return fmt.Sprintf("\x1b[%d q", style)
}

func (m *Model) View() bubbletea.View {
	if m == nil {
		return bubbletea.NewView("")
	}
	if m.recapPlayer != nil {
		m.recapGraphics = ""
		view := m.recapPlayer.View()
		if graphics, ok := m.recapPlayer.(interface{ TakeGraphicsPayload() string }); ok {
			m.recapGraphics = graphics.TakeGraphicsPayload()
		}
		view.AltScreen = true
		view.Cursor = nil
		return view
	}
	content := m.frameOutput()
	m.suppressPetForTerminalSurface()
	content = m.preserveVirtualPetPlaceholders(content)
	content = m.pointerShapeOutput() + content
	v := bubbletea.NewView(content)
	if m.composerCaretVisible && m.composerCaretRow >= 0 && m.composerCaretRow < strings.Count(v.Content, "\n")+1 {
		cursor := bubbletea.NewCursor(m.composerCaretX, m.composerCaretRow)
		cursor.Shape, cursor.Blink = m.composerCursorShape()
		v.Cursor = cursor
	}
	v.AltScreen = !m.noAltScreen && (m.ownedScreen || m.overlayAltScreen || m.sessionPickerAltScreen)
	v.ReportFocus = true
	if m.mouseCaptureActive {
		v.MouseMode = bubbletea.MouseModeCellMotion
		if m.linkHoverApplies() {
			// Hover feedback needs motion reports even without a held button
			// (Rust #62390).
			v.MouseMode = bubbletea.MouseModeAllMotion
		}
	}
	v.KeyboardEnhancements.ReportEventTypes = true
	v.KeyboardEnhancements.ReportAlternateKeys = true
	return v
}

// preserveVirtualPetPlaceholders changes only the frame handed to Bubble Tea's
// fullscreen renderer. The logical view remains ordinary text for selection,
// click geometry, snapshots, and scrollback. Keeping real placeholder cells in
// the renderer buffer prevents its clear-to-end-of-line optimization from
// erasing the visible tmux frame before the following image pass replaces it.
func (m *Model) preserveVirtualPetPlaceholders(content string) string {
	if m == nil || !m.ownedScreen || m.petRuntime == nil || m.forkInProgress ||
		m.shortcutHUDArea.width > 0 || m.shortcutHUDArea.height > 0 {
		return content
	}
	area, imageID, ok := m.petRuntime.pendingVirtualDraw()
	if !ok {
		return content
	}
	lines := strings.Split(content, "\n")
	startX := int(area.x)
	endX := startX + int(area.columns)
	for row := 0; row < int(area.rows); row++ {
		y := int(area.y) + row
		if y < 0 || y >= len(lines) {
			continue
		}
		line := padANSIWidth(lines[y], endX)
		prefix := ansi.Cut(line, 0, startX)
		suffix := ansi.Cut(line, endX, max(ansi.StringWidth(line), endX))
		placeholder := pets.VirtualKittyPlaceholderRow(pets.VirtualKittyPlacement(imageID), row, int(area.columns))
		lines[y] = prefix + placeholder + suffix
	}
	return strings.Join(lines, "\n")
}

func (m *Model) ViewContent() string {
	return m.frameOutput()
}

// terminalFileLinkHost reports whether this process may publish transcript
// file URLs to the terminal (Rust terminal_capabilities::terminal_file_link_host,
// #68986). Tests inject the host through terminalFileLinkHostOverride.
func (m *Model) terminalFileLinkHost() (codextui.FileLinkHost, bool) {
	if terminalFileLinkHostOverride != nil {
		return terminalFileLinkHostOverride()
	}
	return codextui.TerminalFileLinkHost()
}

// terminalFileLinksAvailable mirrors Rust terminal_file_link_workspace and the
// app-level suppression states: links are suppressed offline, in a remote or
// WSL pane, during a modal/selection, and while the displayed workspace is not
// the local session workspace. SSH sessions can publish links for the session
// host when Rust's file_link_host selects FileLinkHost::Named.
func (m *Model) terminalFileLinksAvailable() bool {
	if m == nil || m.State == nil || m.remoteAppServer || m.appServerDisconnected || m.terminalFileLinksNeedWorkspaceAfterGap {
		return false
	}
	if m.rightClickPasteEnv.WSL {
		return false
	}
	if m.rawOutput || m.modal != nil || m.overlay != nil || m.transcriptSelection.active {
		return false
	}
	cwd := strings.TrimSpace(m.sessionCWD)
	return cwd != "" && strings.TrimSpace(m.State.CWD) == cwd
}

// rewriteTranscriptTerminalFileLinks turns rendered local file links into an
// app-internal marker. The marker supports in-app Ctrl-click previews on every
// transport. frameOutput resolves it into a terminal file URL only when the
// terminal host and workspace are usable (Rust #68986).
func (m *Model) rewriteTranscriptTerminalFileLinks(transcript string) string {
	if !strings.Contains(transcript, "file://") {
		return transcript
	}
	return codextui.MarkerLocalFileLinkHyperlinks(transcript)
}

// resolveTerminalFileLinks is the final terminal-output half of #68986. Only
// app-marked transcript links are changed, leaving sidebar previews and web
// links untouched.
func (m *Model) resolveTerminalFileLinks(frame string) string {
	if !strings.Contains(frame, codextui.LocalFileLinkMarkerPrefix) {
		return frame
	}
	host, ok := m.terminalFileLinkHost()
	enabled := m.terminalFileLinksAvailable()
	return codextui.ResolveTerminalFileLinkHyperlinks(frame, strings.TrimSpace(m.sessionCWD), host, enabled && ok)
}

// frameOutput is the painted frame with app-only hyperlinks stripped.
// Saved-conversation links stay in the model text so clicks can hit-test
// them, but the terminal must never receive an OSC 8 target that would
// launch the desktop app (Rust thread_links.rs #62332).
func (m *Model) frameOutput() string {
	if m == nil {
		return ""
	}
	hovered := m.applyLinkHover(m.viewString())
	hovered = m.resolveTerminalFileLinks(hovered)
	return codextui.StripThreadLinkHyperlinks(hovered)
}

func (m *Model) viewString() string {
	streamingpkg.SetStreamTheme(m.activeTUITheme())
	if m == nil {
		return ""
	}
	if !m.sidePaneRendering {
		m.shortcutHUDArea = shortcutHUDRect{}
	}
	m.composerCaretVisible = false
	if inset := m.conversationInset; inset != nil && m.conversationInsetApplies() {
		return m.renderConversationInset(*inset)
	}
	defer m.publishTranscriptImages()
	m.transcriptContentTopRow = -1
	m.sidebarTabStripTop = -1
	m.sidebarRestoreRow = -1
	m.sidebarRestoreStart = -1
	m.sidebarRestoreEnd = -1
	m.composerTopRow = -1
	m.composerTextTopRow = -1
	m.followControlRow = -1
	m.followControlColumn = 0
	m.followControlWidth = 0
	m.flushMCPLoginResultsForCurrentThread()
	// #48118: a completed right-click clipboard read is delivered only here, on
	// the synchronized render, matching Rust's "only a draw may deliver a read".
	m.deliverRightClickPasteAtRender()
	m.ensureSize()
	m.observeFocusedThreadRead()
	if m.agentsOverviewNarrowConversationFillsScreen() {
		// Rust #62986 workspace_areas: without room for both panes the
		// pane that owns input fills the screen, so a conversation-focused
		// workspace still paints the transcript instead of the dashboard.
		m.agentsOverviewDockRendering = true
		frame := m.viewString()
		m.agentsOverviewDockRendering = false
		return frame
	}
	m.syncStatusTimerPause(m.currentTime())
	m.syncTranscriptHeight()
	m.storePetDrawRequest()
	if m.overlay != nil {
		m.hideTranscriptImages()
		if m.overlayTranscript {
			m.syncTranscriptOverlay()
		}
		return m.composeWithKeyChordHUD(m.overlay.View())
	}
	if m.analyticsDashboard != nil && m.analyticsDashboard.active {
		m.hideTranscriptImages()
		return m.analyticsDashboard.render(m, m.width, m.height)
	}
	if len(m.agentsOverviewClosingLines) > 0 && !m.agentsOverviewDockRendering {
		if closing := m.renderClosingAgentsOverviewDock(); closing != "" {
			return closing
		}
	}
	if m.agentsOverview != nil && !m.agentsOverviewDockRendering {
		if docked := m.renderAgentsOverviewDock(); docked != "" {
			return docked
		}
		m.hideTranscriptImages()
		return m.renderAgentsOverview() + m.agentsOverviewCursorStyleSequence()
	}
	// Rust renders the session picker as a temporary full-screen surface. It
	// must not be appended below the transcript, where the transcript viewport
	// would push the picker to the bottom of the terminal and clip its rows.
	if m.modal != nil && m.modal.sessionPicker != nil {
		m.hideTranscriptImages()
		return m.composeWithKeyChordHUD(m.renderSessionPickerModal())
	}
	// Rust centers only confirmation views (SelectionViewParams::confirmation):
	// the dialog floats over the retained composer while ordinary pickers stay
	// inline in the bottom pane.
	if m.modal != nil && !m.modal.inlinePicker && (modalCenteredOverlayKind(m.modal.kind) || m.modal.confirmationView) {
		return m.composeWithKeyChordHUD(m.renderCenteredModalOverlay())
	}
	if width := m.cappedConversationWidth(); width < m.width {
		return m.renderCappedConversation(width)
	}
	return m.renderConversationBody()
}

// renderConversationBody paints the transcript, the bottom pane and the rows
// below it at the model's current layout width. It is viewString past the
// surfaces that own the whole frame, so `tui.max_conversation_width` can
// paint it once at the capped width (Rust #65216).
func (m *Model) renderConversationBody() string {
	m.refreshTranscript()
	m.composerPromptWidth = codextui.DisplayWidth(m.composer.Prompt)

	statusLine := m.statusLineContent()
	// A collapsed sidebar owns one restore row above the transcript. Otherwise
	// Rust's bottom pane owns no header rows.
	restoreHeader := m.renderSidebarRestoreHeader()
	m.transcriptContentTopRow = 0
	if restoreHeader != "" {
		m.transcriptContentTopRow = 1
	}
	m.locateInlineMarkdownImageRequests()
	m.requestVisibleInlineMarkdownImage()
	// Rust #58992: with `tui_workspace`, the parent conversation stays visible
	// beside its side conversation. Each column paints its own bottom pane, so
	// the split frame is complete on its own and nothing may be appended below
	// it.
	if panes, ok := m.renderSideWorkspace(m.width, m.sideWorkspaceHeight()); ok {
		m.transcriptImageFrameRows = strings.Count(panes, "\n") + 1
		return m.overlayKeyChordHUD(panes)
	}
	transcript := m.transcript.View()
	transcript = m.rewriteTranscriptTerminalFileLinks(transcript)
	transcript = m.applyPinnedPromptHeader(transcript, 0)
	sections := []string{}
	if restoreHeader != "" {
		sections = append(sections, restoreHeader)
	}
	transcriptIndex := -1
	if transcript != "" {
		transcriptIndex = len(sections)
		sections = append(sections, transcript)
	}
	composerIndex := -1
	footerIndex := -1
	previewIndex := -1
	workingIndex := -1
	hudIndex := -1
	warningBodyIndex := -1
	statusIndex := -1
	followControlIndex := -1
	// Rust wraps the entire bottom pane in a one-row top inset. The row stays
	// present when a popup, shortcut guide, or picker replaces the ordinary
	// composer stack; in owned mode it may also carry the follow control.
	followControl := m.renderFollowControlRow()
	if m.followControlWidth > 0 {
		followControlIndex = len(sections)
	}
	sections = append(sections, followControl)
	if bottom := m.renderBottomPane(); bottom != "" {
		previewIndex = len(sections)
		sections = append(sections, m.bottomStyle.Render(bottom))
	}
	if modal := m.renderModal(); modal != "" {
		sections = append(sections, m.bottomStyle.Render(modal))
	} else if m.editorActive {
		sections = append(sections, m.bottomStyle.Render("Save and close external editor to continue."))
	} else if m.windowsSandboxSetupActive {
		sections = append(sections, m.bottomStyle.Render(m.renderWindowsSandboxSetupStatus()))
	} else if m.warningsView != nil {
		// Rust's warnings viewer occupies the bottom pane without replacing the
		// retained draft (#48205/#48206).
		if viewer := m.renderWarningsView(m.width); viewer != "" {
			warningBodyIndex = len(sections)
			sections = append(sections, m.bottomStyle.Render(viewer))
		}
	} else if m.providerError != nil {
		// Rust #58202: a provider admission failure keeps the transcript
		// readable and replaces the composer with the recovery notice.
		sections = append(sections, m.bottomStyle.Render(m.renderProviderErrorNotice()))
	} else if m.readOnlyThread {
		// Rust #43253: the read-only notice replaces the composer.
		sections = append(sections, m.bottomStyle.Render(m.renderReadOnlyThreadNotice()))
	} else {
		if banner := m.renderBackendBanner(); banner != "" {
			sections = append(sections, m.bottomStyle.Render(banner))
		} else if banner := m.renderSecuritySetupBanner(); banner != "" {
			sections = append(sections, m.bottomStyle.Render(banner))
		} else if banner := m.renderGatewayOrganizationBanner(); banner != "" {
			sections = append(sections, m.bottomStyle.Render(banner))
		} else if banner := m.renderYearRecapBanner(); banner != "" {
			sections = append(sections, m.bottomStyle.Render(banner))
		}
		// Rust folds hook activity into the status row (inline, or a
		// `  \u2514 ` overflow line), so the standalone hook row is only needed
		// while that row is hidden.
		if hook := m.renderHookStatus(m.currentTime()); hook != "" && !m.statusRowVisible() {
			sections = append(sections, m.footerStyle.Render(hook))
		}
		if working := m.renderWorkingIndicator(); working != "" {
			workingIndex = len(sections)
			sections = append(sections, m.bottomStyle.Render(working))
		}
		// Rust anchors command/skill suggestions directly above the composer.
		if popup := m.renderSkillPopup(); popup != "" {
			sections = append(sections, popup)
		}
		if popup := m.renderSlashPopup(); popup != "" {
			sections = append(sections, popup)
		}
		overlay := m.renderShortcutOverlay()
		if overlay != "" {
			sections = append(sections, m.bottomStyle.Render(overlay))
		}
		// Rust paints the composer as a full-width shaded block with a blank
		// padding row above and below the prompt. The row above the block stays
		// blank (Rust #47954 moved startup tips into the transcript), and a
		// suggestion popup sits directly on the composer instead of using it.
		composer := m.renderComposerWindow()
		composerStripRows := 0
		if strip, tiles := m.composerThumbnailStrip(m.width); strip != "" {
			// Rust #58261: the thumbnail strip sits above the draft inside the
			// composer block, keeping the editable image references intact.
			composer = strip + composer
			m.composerImageTiles = tiles
			composerStripRows = strings.Count(strip, "\n")
		} else {
			m.composerImageTiles = nil
		}
		// Rust #43683 renders the voice controls inside the composer block,
		// one row below its top padding, with a gap above the draft. Keeping
		// them out of the passive footer also keeps the status line visible.
		if voice, _, ok := m.voiceStripLayout(m.width); ok {
			lines := make([]string, 0, 2)
			for _, line := range bottompane.VoiceStripLines(m.width, voice) {
				lines = append(lines, m.footerStyle.Render(fitTerminalLine(line, m.width)))
			}
			composer = strings.Join(lines, "\n") + "\n\n" + composer
			composerStripRows += len(lines) + 1
		}
		composer = m.applyComposerSparkle(composer, m.currentTime())
		composer = m.annotateInlineComposerHyperlinks(composer)
		composer = m.renderComposerRegion(composer)
		m.composerTopRow = 0
		for _, section := range sections {
			m.composerTopRow += sectionHeight(section)
		}
		m.composerRows = m.composerSectionRows()
		m.composerPromptWidth = codextui.DisplayWidth(m.composer.Prompt)
		m.composerTextTopRow = m.composerTopRow + 1 + composerStripRows
		m.composerTextLeft = 0
		if m.composerCaretVisible {
			m.composerCaretRow += 1 + composerStripRows
		}
		composerIndex = len(sections)
		sections = append(sections, composer)
		if strings.TrimSpace(statusLine) != "" {
			statusIndex = len(sections)
			sections = append(sections, m.renderStatusLineSection(statusLine))
		}
		if m.vimSearchMode {
			sections = append(sections, m.renderVimSearchFooter())
		}
	}
	footerLine, footerAlreadyStyled := "", false
	footerVisible := false
	if !m.composerSurfaceSuppressed() {
		footerLine, footerAlreadyStyled = m.footerHelpLine()
		footerVisible = m.shouldRenderFooterHintRow(statusLine, footerLine)
	}
	// Rust paints the side conversation context label on the passive hint row,
	// so a steady-state label does not claim a row of its own.
	sideOnFooter := footerVisible && m.footerRowCarriesSideLabel(footerLine, footerAlreadyStyled)
	sideLabel := strings.TrimSpace(m.visibleSideContextLabel())
	sideBase := strings.TrimSpace(m.sideContextLabel())
	notice := strings.TrimSpace(m.notice)
	// A notice shares the composer's rows, so a bottom-pane view (modal or
	// picker) replaces it entirely. The stored notice keeps the full label.
	if notice != "" && m.modal == nil && !(sideOnFooter && notice == sideBase) {
		sections = append(sections, m.noticeRow(m.notice))
	}
	if sideLabel != "" && sideLabel != notice && !sideOnFooter {
		sections = append(sections, m.noticeRow(sideLabel))
	}
	if agentLabel := strings.TrimSpace(m.activeAgentLabel); agentLabel != "" && agentLabel != strings.TrimSpace(m.notice) {
		sections = append(sections, m.footerStyle.Render(fitTerminalLine(agentLabel, m.width)))
	}
	if m.ideContext.Enabled && !(footerVisible && strings.Contains(m.footerIndicatorLineVisible(), "IDE context")) {
		sections = append(sections, m.footerStyle.Render("IDE context"))
	}
	if footerVisible {
		footerIndex = len(sections)
		sections = append(sections, m.renderFooterHelpSection(footerLine, footerAlreadyStyled))
	}
	if m.ownedScreen {
		// Rust's flex layout keeps the frame inside the terminal: the transcript
		// and flexible activity rows shrink before the composer does.
		sections = clipSectionsToHeight(
			sections,
			m.height,
			&transcriptIndex,
			&composerIndex,
			&statusIndex,
			&footerIndex,
			&workingIndex,
			&hudIndex,
			&previewIndex,
			&warningBodyIndex,
			&followControlIndex,
		)
	}
	if m.composerCaretVisible && composerIndex >= 0 && composerIndex < len(sections) {
		row := 0
		for _, section := range sections[:composerIndex] {
			row += sectionHeight(section)
		}
		m.composerCaretRow += row
	} else {
		m.composerCaretVisible = false
	}
	m.captureRenderedSelectionRegions(sections, statusIndex, footerIndex)
	m.captureTurnTipSelectionRegions(sections, workingIndex, transcriptIndex)
	m.captureWarningsSelectionRegion(sections, warningBodyIndex)
	m.captureTranscriptSelectionRegion(sections, transcriptIndex)
	sections = m.applyTranscriptSelection(sections, transcriptIndex)
	sections = m.applyRenderedSelection(sections)
	sections = m.insertWelcomeBlossom(sections, composerIndex, transcriptIndex)
	if followControlIndex >= 0 && followControlIndex < len(sections) {
		m.followControlRow = 0
		for _, section := range sections[:followControlIndex] {
			m.followControlRow += sectionHeight(section)
		}
	} else {
		m.followControlRow = -1
	}
	rendered := lipgloss.JoinVertical(lipgloss.Left, sections...)
	m.transcriptImageFrameRows = strings.Count(rendered, "\n") + 1
	m.publishTranscriptImages()
	// Rust paints the pending chord guide as a floating panel over the frame
	// instead of reserving rows, so the composer never moves when it appears.
	return m.overlayKeyChordHUD(rendered)
}

// currentFooterGoalStatusIndicator mirrors Rust ChatWidget::goal_status_indicator
// (#67313 + #70621): ordinary goal indicators win, then persistent idle or
// running/sleeping indicators take over when no collaboration mode is active.
func (m *Model) currentFooterGoalStatusIndicator() *bottompane.FooterGoalStatusIndicator {
	if m == nil || m.currentCollaborationModeIndicator() != "" {
		return nil
	}
	if features.Enabled(m.featureSettings, "goals") && m.currentGoal != nil {
		var activeTurnStartedAt *time.Time
		if m.isAgentTurnRunning() {
			if m.taskStartedAt.IsZero() {
				m.taskStartedAt = m.currentTime()
			}
			activeTurnStartedAt = &m.taskStartedAt
		}
		indicator, ok := chatwidget.NewGoalStatusState(*m.currentGoal, m.goalObservedAt).Indicator(m.currentTime(), activeTurnStartedAt)
		if ok {
			usage := ""
			if indicator.Usage != nil {
				usage = *indicator.Usage
			}
			mapped := &bottompane.FooterGoalStatusIndicator{Usage: usage, HasUsage: indicator.Usage != nil}
			switch indicator.Kind {
			case chatwidget.GoalStatusIndicatorActive:
				mapped.Kind = bottompane.GoalStatusActive
			case chatwidget.GoalStatusIndicatorPaused:
				mapped.Kind = bottompane.GoalStatusPaused
			case chatwidget.GoalStatusIndicatorBlocked:
				mapped.Kind = bottompane.GoalStatusBlocked
			case chatwidget.GoalStatusIndicatorUsageLimited:
				mapped.Kind = bottompane.GoalStatusUsageLimited
			case chatwidget.GoalStatusIndicatorBudgetLimited:
				mapped.Kind = bottompane.GoalStatusBudgetLimited
			case chatwidget.GoalStatusIndicatorComplete:
				mapped.Kind = bottompane.GoalStatusComplete
			default:
				return nil
			}
			return mapped
		}
	}
	if !m.isAgentTurnRunning() {
		if m.selectedReasoningEffortIsPersistent() {
			return &bottompane.FooterGoalStatusIndicator{Kind: bottompane.GoalStatusPersistent}
		}
		return nil
	}
	if !m.persistentTurn {
		return nil
	}
	if strings.TrimSpace(m.sleepItemID) != "" {
		return &bottompane.FooterGoalStatusIndicator{Kind: bottompane.GoalStatusSleeping}
	}
	elapsed := uint64(max(m.statusTimer.ElapsedAt(m.currentTime())/time.Second, 0))
	return &bottompane.FooterGoalStatusIndicator{Kind: bottompane.GoalStatusPersistent, ElapsedSeconds: &elapsed}
}

// currentCollaborationModeIndicator mirrors Rust collaboration_mode_indicator:
// Plan mode is visible only while collaboration modes are enabled.
func (m *Model) currentCollaborationModeIndicator() bottompane.CollaborationModeIndicator {
	if m == nil || m.State == nil || !m.State.PlanMode || !features.Enabled(m.featureSettings, "collaboration_modes") {
		return ""
	}
	return bottompane.CollaborationModePlan
}

func (m *Model) hasInfinityPrefix() bool {
	if m == nil || m.currentCollaborationModeIndicator() != "" {
		return false
	}
	return bottompane.FooterGoalStatusHasInfinityPrefix(m.currentFooterGoalStatusIndicator())
}

func (m *Model) hasPersistentIndicator() bool {
	if m == nil || m.currentCollaborationModeIndicator() != "" {
		return false
	}
	return bottompane.FooterGoalStatusHasPersistentIndicator(m.currentFooterGoalStatusIndicator())
}

// footerIndicatorLine is the right-aligned footer row content. Plan mode is
// intentionally rendered by the status header in Go, so the footer row only
// carries persistent indicators and IDE context.
func (m *Model) footerIndicatorLine() string {
	if m == nil {
		return ""
	}
	return bottompane.FooterIndicatorRowLine("", m.currentFooterGoalStatusIndicator(), m.ideContext.Enabled, false)
}

// footerIndicatorRowEnabled mirrors Rust FooterState::status_line_enabled: the
// right-aligned indicator (persistent goal or IDE context) only paints when the
// status line is enabled. In Go the built-in status line is enabled by default
// and becomes disabled when the user explicitly configures an empty item list.
func (m *Model) footerIndicatorRowEnabled() bool {
	if m == nil || m.statusControls == nil {
		return true
	}
	if m.statusLineConfiguredByUser && len(m.statusControls.ConfiguredStatusLineItems()) == 0 {
		return false
	}
	return true
}

// footerIndicatorLineVisible is the indicator row gated by status_line_enabled.
func (m *Model) footerIndicatorLineVisible() string {
	if !m.footerIndicatorRowEnabled() {
		return ""
	}
	return m.footerIndicatorLine()
}

func (m *Model) passiveFooterHintSeparator() string {
	if m != nil && m.hasPersistentIndicator() {
		return bottompane.FooterRowJoiner
	}
	return bottompane.FooterContextJoiner
}

func (m *Model) footerHelpLine() (string, bool) {
	footerLine := footerHelpText
	footerAlreadyStyled := false
	if override := strings.TrimSpace(m.footerHintOverride); override != "" {
		// Rust ChatWidget::set_footer_hint_override paints progress in the
		// passive footer row while a local operation blocks the conversation.
		return override, false
	}
	if m.shortcutOverlay {
		// Rust paints the close hint in the passive row while the reference is
		// open (shortcut_overlay::close_hint).
		return "? / " + PlainKey(keymsg.KeyEsc).Label() + " close", false
	}
	if searchLine, ok := m.historySearchFooterLine(); ok {
		footerLine = searchLine
		footerAlreadyStyled = true
	} else if m.mainFind.active() {
		footerLine = m.mainFind.barLine()
	} else if m.activityFocus.active {
		footerLine = m.activityFocusBarLine(m.width)
	} else if m.escBacktrackHint {
		// Rust show_esc_backtrack_hint replaces the composer footer with the
		// second-Esc prompt once backtrack mode is primed.
		footerLine = bottompane.EscHintLine(true)
	} else {
		usageNotice := ""
		if m.usageNoticeApplies() {
			usageNotice, _ = m.usageNoticeLine(max(m.width-2, 1))
		}
		if usageNotice != "" {
			// Rust #47096: the quota notice owns the composer gap row and
			// prefers half its width over the passive key hints.
			footerLine = usageNotice
		} else if followLine := m.transcriptFollowFooterLine(); followLine != "" {
			// Rust's transcript footer replaces the passive key hints while
			// output is unseen or the reader can return to the latest row.
			footerLine = followLine
		} else {
			footerLine = strings.Join(m.passiveFooterHintSegmentsWithSide(), m.passiveFooterHintSeparator())
		}
		if usageNotice == "" {
			// Rust #48205/#48206: the passive hint row right-aligns the retained
			// warning count (with its open-warnings shortcut) when it fits.
			m.warningDisplay.SyncWarnings(m.retainedWarningCells())
			if m.passiveWarningNoticeApplies() {
				// The footer row is drawn after a two-column indent
				// (renderFooterHelpSection) and keeps one clear cell at the
				// terminal's right edge (Rust warning_notice_layout), so the
				// notice budget excludes both.
				footerLine = bottompane.WarningNoticeLine(max(m.width-3, 1), footerLine, m.warningDisplay.WarningCount(), m.warningsShortcutLabel())
			}
		}
	}
	return footerLine, footerAlreadyStyled
}

// passiveFooterHintText mirrors Rust's `FooterMode` hint selection for the
// passive footer row: `? for shortcuts` belongs to an empty composer, a draft
// swaps it for the queue hint while a task runs, and otherwise the row stays
// empty (Rust still reserves it).
func (m *Model) passiveFooterHintText() string {
	if m == nil {
		return ""
	}
	if !m.composerIsEmpty() {
		if m.isTaskRunning() && !m.persistentTurn {
			return PlainKey(keymsg.KeyTab).Label() + " to queue message"
		}
		return ""
	}
	if hint := m.streamingInterruptHint(); hint != "" {
		return hint
	}
	return footerHelpText
}

// passiveFooterHintSegments returns the hints that share the passive row. Rust
// #60683 fits whole hints to the available width instead of clipping a hint in
// the middle, so the segments are packed before rendering.
func (m *Model) passiveFooterHintSegments() []string {
	if m == nil {
		return nil
	}
	var segments []string
	if m.agentsNavigationAvailable() {
		agentsKey := PlainKey(keymsg.KeyLeft).Label()
		if m.hasInfinityPrefix() && agentsKey == "\u2190" {
			agentsKey = "left"
		}
		segments = append(segments, agentsKey+" for agents")
	}
	if hint := m.passiveFooterHintText(); hint != "" {
		segments = append(segments, hint)
	}
	if !m.composerIsEmpty() {
		if hint := m.streamingInterruptHint(); hint != "" {
			segments = append(segments, hint)
		}
	}
	return segments
}

// streamingInterruptHint keeps the configured interrupt affordance visible in
// the passive composer footer while an assistant stream owns and hides the
// status row (Rust #64018). A pending steer owns the footer instead, and an
// offline stream cannot accept an interrupt. Escape remains the first Vim
// insert transition, so the user must press it twice; /agents and /subagents
// reserve Escape for their composer command interaction.
func (m *Model) streamingInterruptHint() string {
	if m == nil || !m.isTaskRunning() || !m.statusIndicatorHidden || m.appServerDisconnected ||
		len(m.pendingSteers) > 0 || strings.TrimSpace(m.Transcript.activeAssistantDeltaItemID) == "" {
		return ""
	}
	binding := m.interruptHintBinding()
	if binding == "" {
		return ""
	}
	if strings.EqualFold(binding, "esc") && m.composerIsAgentCommand() {
		return ""
	}
	if strings.EqualFold(binding, "esc") && m.vimMode && m.vimInsert {
		return binding + " twice to interrupt"
	}
	return binding + " to interrupt"
}

func (m *Model) composerIsAgentCommand() bool {
	if m == nil || m.composerPrefix != composerPrefixNone {
		return false
	}
	line := m.composerText()
	if before, _, ok := strings.Cut(line, "\n"); ok {
		line = before
	}
	name, _, _, ok := parseSlashArgumentName(line)
	return ok && (name == "agents" || name == "subagents")
}

// passiveFooterHintSegmentsWithSide appends the side conversation context
// label to the passive hints. Rust's passive_hints keeps navigation and
// actions on the left of the row and adds the side label as the last left
// label (Kind order: Agents, Shortcuts, Action, Side).
func (m *Model) passiveFooterHintSegmentsWithSide() []string {
	segments := m.passiveFooterHintSegments()
	if label := strings.TrimSpace(m.visibleSideContextLabel()); label != "" {
		segments = append(segments, label)
	}
	return segments
}

// footerRowCarriesSideLabel reports whether the painted passive row already
// shows the side conversation context label, so the label does not claim a
// row of its own.
func (m *Model) footerRowCarriesSideLabel(footerLine string, alreadyStyled bool) bool {
	if m == nil || alreadyStyled || footerLine == "" {
		return false
	}
	if strings.TrimSpace(m.visibleSideContextLabel()) == "" {
		return false
	}
	joined := strings.Join(m.passiveFooterHintSegmentsWithSide(), m.passiveFooterHintSeparator())
	return footerLine == joined || footerLine == strings.Join(m.passiveFooterHintSegmentsWithSide(), " \u00b7 ")
}

func (m *Model) renderFooterHelpSection(footerLine string, alreadyStyled bool) string {
	// Rust indents the passive hint row by LIVE_PREFIX_COLS (2) so it lines up
	// with the composer text and the status line. Persistent/IDE indicators
	// share this row on the right and reserve a spare cell when the indicator
	// starts with an ambiguous-width infinity glyph (#70621).
	innerWidth := max(m.width-2, 1)
	indicator := m.footerIndicatorLineVisible()
	if indicator != "" {
		indicatorWidth := codextui.DisplayWidth(indicator)
		positionWidth := innerWidth
		if m.hasInfinityPrefix() {
			positionWidth = max(innerWidth-1, 1)
		}
		if !alreadyStyled {
			segments := m.passiveFooterHintSegmentsWithSide()
			separator := m.passiveFooterHintSeparator()
			joined := strings.Join(segments, separator)
			if len(segments) > 0 && joined == footerLine {
				if label := strings.TrimSpace(m.visibleSideContextLabel()); label != "" && segments[len(segments)-1] == label {
					return m.renderSideFooterHintRow(segments[:len(segments)-1], label, innerWidth)
				}
				if fits := leftFitsWithIndicator(segments, separator, positionWidth, indicatorWidth); fits {
					left := strings.Join(segments, separator)
					gap := max(positionWidth-codextui.DisplayWidth(left)-indicatorWidth, 1)
					return renderPassiveFooterLine("  " + left + strings.Repeat(" ", gap) + indicator)
				}
			}
		}
		if strings.TrimSpace(footerLine) != "" {
			left := fitTerminalLine(footerLine, innerWidth)
			leftWidth := codextui.DisplayWidth(left)
			gap := max(positionWidth-leftWidth-indicatorWidth, 1)
			if leftWidth+gap+indicatorWidth <= positionWidth {
				if alreadyStyled {
					return "  " + left + strings.Repeat(" ", gap) + indicator
				}
				return renderPassiveFooterLine("  " + left + strings.Repeat(" ", gap) + indicator)
			}
		}
		if indicatorWidth <= positionWidth {
			plain := strings.Repeat(" ", max(positionWidth-indicatorWidth, 0)) + indicator
			if alreadyStyled {
				return "  " + plain
			}
			return renderPassiveFooterLine("  " + plain)
		}
	}
	if !alreadyStyled {
		segments := m.passiveFooterHintSegmentsWithSide()
		separator := m.passiveFooterHintSeparator()
		joined := strings.Join(segments, separator)
		if len(segments) > 0 && (joined == footerLine || strings.Join(segments, " \u00b7 ") == footerLine) {
			if label := strings.TrimSpace(m.visibleSideContextLabel()); label != "" && segments[len(segments)-1] == label {
				return m.renderSideFooterHintRow(segments[:len(segments)-1], label, innerWidth)
			}
			rows := renderFooterHintRows(segments, innerWidth, m.footerHintRowBudget(), separator)
			lines := make([]string, 0, len(rows))
			for _, row := range rows {
				lines = append(lines, renderPassiveFooterLine("  "+row))
			}
			return strings.Join(lines, "\n")
		}
	}
	line := "  " + fitTerminalLine(footerLine, innerWidth)
	if alreadyStyled {
		return line
	}
	return renderPassiveFooterLine(line)
}

func leftFitsWithIndicator(segments []string, separator string, positionWidth int, indicatorWidth int) bool {
	if len(segments) == 0 {
		return true
	}
	leftWidth := codextui.DisplayWidth(strings.Join(segments, separator))
	return leftWidth+1+indicatorWidth <= positionWidth
}

// footerHintRowBudget caps passive hint rows. Inline scrollback keeps one row;
// the owned screen can use a second row when the terminal has room.
func (m *Model) footerHintRowBudget() int {
	if m == nil || !m.ownedScreen || m.height <= 0 || m.height < 18 {
		return 1
	}
	return 2
}

// renderFooterHintRows packs whole hints into rows, dropping overflow hints
// rather than splitting a shortcut from its label (Rust #60683).
func renderFooterHintRows(segments []string, width int, budget int, separators ...string) []string {
	if width < 1 || budget < 1 || len(segments) == 0 {
		return nil
	}
	separator := bottompane.FooterContextJoiner
	if len(separators) > 0 && separators[0] != "" {
		separator = separators[0]
	}
	rows := footerhint.WrapHintRows(segments, width, 3, codextui.DisplayWidth)
	if len(rows) > budget {
		rows = rows[:budget]
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, strings.Join(row, separator))
	}
	return out
}

// renderSideFooterHintRow paints the passive row that carries the side
// conversation context label. Rust's passive hints keep the label on the same
// row as the key hints, dropping `? for shortcuts` first and `← for agents`
// second so the label keeps its text; a label that still overflows is clipped
// at the row width (bottom_pane/chat_composer/passive_hints.rs fit()).
func (m *Model) renderSideFooterHintRow(hints []string, label string, width int) string {
	width = max(width, 1)
	fits := func(hints []string) bool {
		total := codextui.DisplayWidth(label)
		for _, hint := range hints {
			total += codextui.DisplayWidth(hint) + 3
		}
		return total <= width
	}
	kept := hints
	if !fits(kept) {
		kept = nil
		candidates := make([][]string, 0, 2)
		// Rust drops the shortcuts hint before the agents hint.
		if len(hints) > 1 {
			candidates = append(candidates, hints[:len(hints)-1])
		}
		candidates = append(candidates, nil)
		for _, candidate := range candidates {
			if fits(candidate) {
				kept = candidate
				break
			}
		}
	}
	labelWidth := width
	if len(kept) > 0 {
		plainWidth := 0
		for _, hint := range kept {
			plainWidth += codextui.DisplayWidth(hint) + 3
		}
		labelWidth = max(width-plainWidth, 1)
	}
	styledLabel := m.renderSideContextLine(label, labelWidth)
	if len(kept) == 0 {
		return "  " + styledLabel
	}
	separator := m.passiveFooterHintSeparator()
	plain := strings.Join(kept, separator)
	return renderPassiveFooterLine("  "+plain+separator) + styledLabel
}

// shouldRenderFooterHintRow mirrors Rust #60681 and #62174: a non-empty footer
// always renders, no footer row is needed without a status line, and a visible
// status line still reserves one blank row when the composer block leaves room,
// so typing the first character (which drops the shortcut hint) cannot move the
// caret vertically.
func (m *Model) shouldRenderFooterHintRow(statusLine string, footerLine string) bool {
	if strings.TrimSpace(footerLine) != "" || strings.TrimSpace(m.footerIndicatorLineVisible()) != "" {
		return true
	}
	if strings.TrimSpace(statusLine) == "" {
		return true
	}
	if m == nil || !m.ownedScreen {
		return false
	}
	reserved := m.composerSectionRowsExceptVoice() + m.statusLineSectionRows() + 1
	return m.height > reserved
}

// statusLineRowBudget mirrors FooterLayout: status content and passive hints
// share a two-row inline cap (up to four rows on an owned screen), and the
// first visible hint row is reserved before status wrapping is measured.
func (m *Model) statusLineRowBudget() int {
	limit := 2
	if m != nil && m.ownedScreen {
		limit = min(4, (m.height+2)/4)
	}
	if m == nil || m.height <= 0 {
		return max(limit, 1)
	}
	hintRows := m.footerHintRowsForLayout()
	limit = max(limit-min(hintRows, 1), 1)
	// Use the voice-free composer block here: the strip's own fit check reads
	// the bottom-row reservation, which includes the status rows this budget
	// decides. Including the strip would make the two measurements recurse.
	remaining := m.height - m.composerSectionRowsExceptVoice() - hintRows - 1
	budget := min(limit, max(remaining, 1))
	if m.ownedScreen && m.height <= 20 && hintRows > 0 {
		// On short owned screens, the composer and its passive hint leave two
		// native status rows. Taller screens retain the ordinary three-row
		// allocation after reserving the hint from the four-row cap.
		budget = min(budget, 2)
	}
	if budget > 1 && m.shortcutOverlay {
		// FooterLayout reserves one basic status row before shortening the
		// shortcut guide. On short owned screens the guide consumes every other
		// available row; a 30-row viewport can keep two wrapped status rows after
		// painting the complete guide.
		budget = min(budget, max(1, m.height/30+1))
	}
	if m.ownedScreen && m.slashPopup.Active {
		budget = min(budget, 3)
	}
	// Rust #60681 prioritizes transcript space. Ordinary owned status surfaces
	// keep at least four transcript rows, while command popups measure and clip
	// their own body around a three-row native status cap.
	if budget > 1 && remaining-budget < minStatusLineTranscriptRows {
		if !(m.ownedScreen && m.slashPopup.Active) {
			budget = 1
		}
	}
	return budget
}

// footerHintRowsForLayout measures the rows FooterLayout allocates beside the
// status surface without consulting statusLineContent, avoiding a recursive
// status-budget calculation.
func (m *Model) footerHintRowsForLayout() int {
	if m == nil || m.composerSurfaceSuppressed() {
		return 0
	}
	line, alreadyStyled := m.footerHelpLine()
	if strings.TrimSpace(line) == "" && strings.TrimSpace(m.footerIndicatorLineVisible()) == "" {
		return 0
	}
	if !alreadyStyled {
		segments := m.passiveFooterHintSegmentsWithSide()
		joined := strings.Join(segments, m.passiveFooterHintSeparator())
		if len(segments) > 0 && (joined == line || strings.Join(segments, " \u00b7 ") == line) {
			return len(renderFooterHintRows(segments, max(m.width-2, 1), m.footerHintRowBudget(), m.passiveFooterHintSeparator()))
		}
	}
	return 1
}

// statusLineContent returns the status content painted below the composer.
func (m *Model) statusLineContent() string {
	if m == nil {
		return ""
	}
	m.syncReasoningEffortFromState()
	// Rust #61219: a thread viewed without a live attachment (saved history,
	// an external-writer snapshot, or a closed/unavailable conversation) hides
	// the status line and context usage. Token-usage notifications can arrive
	// for those snapshots too; they must not make the footer visible again.
	// An interactive resume clears both states, including a read-only
	// permission profile, which is not itself a history view.
	if m.readOnlyThread || m.threadUnavailable {
		return ""
	}
	if m.statusLineExtension != nil {
		rows := m.extensionStatusLineRows(m.extensionStatusLineContentWidth(), m.statusLineRowBudget(), bottompane.StatusLineFocused)
		if len(rows) == 0 {
			return m.extensionStatusIndicatorLabel(max(m.width-2, 1))
		}
		values := make([]string, 0, len(rows))
		for _, row := range rows {
			values = append(values, row.Plain)
		}
		return strings.Join(values, "\n")
	}
	statusLine := m.renderStatusHeader()
	if m.renderedSelection.active && m.renderedSelection.region != renderedRegionStatus {
		// Reuse the existing status row so the selectable footer and tip rows
		// keep their painted positions while the selection hint is visible.
		statusLine = "Selecting text \u00b7 esc cancel"
	}
	return statusLine
}

// statusLineSectionRows returns how many rows the status section paints so
// the layout reserves the same space the renderer uses (Rust #60681/#60682).
func (m *Model) statusLineSectionRows() int {
	if m == nil {
		return 0
	}
	if m.readOnlyThread || m.threadUnavailable {
		return 0
	}
	if m.statusLineExtension != nil {
		height := m.extensionStatusLineHeight(m.extensionStatusLineContentWidth(), m.statusLineRowBudget())
		if height == 0 && m.extensionStatusIndicatorLabel(max(m.width-2, 1)) != "" {
			return 1
		}
		return height
	}
	status := m.statusLineContent()
	if strings.TrimSpace(status) == "" {
		return 0
	}
	return len(wrapStatusLineRows(status, max(m.width-2, 1), m.statusLineRowBudget()))
}

// minStatusLineTranscriptRows is the smallest transcript window Rust keeps
// before granting the status line more than one row.
const minStatusLineTranscriptRows = 4

// renderStatusLineSection paints the persistent status line below the composer
// at the same two-column indent Rust uses for the footer hint row. Long status
// lines wrap within the row budget instead of clipping the trailing items.
func (m *Model) renderStatusLineSection(status string) string {
	if m != nil && m.statusLineExtension != nil && !m.readOnlyThread && !m.threadUnavailable {
		return m.renderExtensionStatusSection()
	}
	width := max(m.width-2, 1)
	rows := wrapStatusLineRows(status, width, m.statusLineRowBudget())
	if len(rows) == 0 {
		return ""
	}
	m.startReasoningEffortStatusTransition()
	for index, row := range rows {
		rows[index] = "  " + row
	}
	return strings.Join(rows, "\n")
}

// wrapStatusLineRows wraps styled status content at the full available width.
// The native footer and the status-line row budget share the bottom-pane
// renderer so measurement and painting cannot drift (Rust #60031/#60032).
func wrapStatusLineRows(status string, width int, maxRows int) []string {
	return bottompane.WrapStyledStatusRows(status, width, maxRows)
}

// passiveWarningNoticeApplies mirrors `show_warning_notice`'s reachable gates:
// the notice shares the passive footer row, which exists on an empty composer or
// a draft while no task runs, and never competes with a modal, an open popup or
// the Vim search prompt (the esc-backtrack hint already replaces the row).
func (m *Model) passiveWarningNoticeApplies() bool {
	if m == nil {
		return false
	}
	if m.modal != nil || m.slashPopup.Active || m.skillPopup.Active || m.mentionPopup != nil {
		return false
	}
	if m.vimSearchMode {
		return false
	}
	if m.composerIsEmpty() {
		return true
	}
	return !m.isTaskRunning()
}

// warningsShortcutLabel resolves the open-warnings binding label for the notice
// (Rust's `show_warnings_key`, falling back to `/warnings`).
func (m *Model) warningsShortcutLabel() string {
	if m == nil {
		return "/warnings"
	}
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, "global", "open_warnings")
	if len(bindings) == 0 {
		return "/warnings"
	}
	return codextui.KeybindingDisplayLabel(strings.TrimSpace(bindings[0]))
}

// voiceStripState builds the composer strip for the current session. It reports
// false when no strip should render.
func (m *Model) voiceStripState() (bottompane.VoiceStripState, bool) {
	if m == nil {
		return bottompane.VoiceStripState{}, false
	}
	phase := m.VoiceConversation.Phase
	if phase != chatwidget.VoicePhaseStarting && phase != chatwidget.VoicePhaseActive {
		return bottompane.VoiceStripState{}, false
	}
	// Rust #43683 renders the strip only for the conversation's own thread; a
	// parked (background) session must not paint on another thread's composer.
	threadID := strings.TrimSpace(m.VoiceConversation.ThreadID)
	if threadID == "" || m.State == nil || threadID != strings.TrimSpace(m.State.ThreadID) {
		return bottompane.VoiceStripState{}, false
	}
	stripPhase := bottompane.VoiceStripConnecting
	if phase == chatwidget.VoicePhaseActive {
		stripPhase = bottompane.VoiceStripActive
	}
	state := bottompane.VoiceStripState{
		Phase:           stripPhase,
		MicrophoneLive:  m.voiceMicrophoneIsListening(),
		MicrophoneMuted: m.VoiceConversation.MicrophoneMuted,
		Activity:        m.voiceStripActivityLabel(),
		MuteHint:        m.voiceMuteHint(),
		StartedAt:       m.voiceStripStartedAt,
		// Rust #46835: reduced motion hides the meter histories and stops
		// meter-driven redraws, so the strip must follow `tui.animations`
		// instead of assuming the animated layout.
		Animations: m.animationsEnabled,
	}
	for _, sample := range m.audioMeterHistory {
		state.MicrophoneHistory = append(state.MicrophoneHistory, sample.microphone)
		state.SpeakerHistory = append(state.SpeakerHistory, sample.speaker)
	}
	return state, true
}

// voiceStripLayout resolves the strip state and its row count. It reports false
// when the strip must not render: no session, another thread's session, a
// surface that replaces the composer, or a composer too short to keep the draft
// row visible (Rust #43683 hides the strip when vertical space is needed).
func (m *Model) voiceStripLayout(width int) (bottompane.VoiceStripState, int, bool) {
	state, ok := m.voiceStripState()
	if !ok {
		return bottompane.VoiceStripState{}, 0, false
	}
	height := bottompane.VoiceStripHeight(width, state.Animations)
	if height <= 0 || m.composerSurfaceSuppressed() || !m.voiceStripFitsComposer(height) {
		return bottompane.VoiceStripState{}, 0, false
	}
	return state, height, true
}

// voiceStripRows returns the rows the strip reserves above the draft: the strip
// itself plus the gap row Rust paints between it and the textarea. Zero when
// the strip does not render.
func (m *Model) voiceStripRows(width int) int {
	if _, height, ok := m.voiceStripLayout(width); ok {
		return height + 1
	}
	return 0
}

// voiceStripLines renders the composer strip, or nothing when it does not fit.
func (m *Model) voiceStripLines(width int) []string {
	state, _, ok := m.voiceStripLayout(width)
	if !ok {
		return nil
	}
	return bottompane.VoiceStripLines(width, state)
}

// voiceStripFitsComposer mirrors Rust's clipped-composer rule: the strip only
// renders while the composer block can still hold its two padding rows, the
// strip, the gap below it, and one draft row.
func (m *Model) voiceStripFitsComposer(stripHeight int) bool {
	if m == nil || m.height <= 0 {
		return true
	}
	return m.height >= stripHeight+4+m.nonComposerBottomRows()
}

// nonComposerBottomRows counts the bottom rows painted outside the composer
// block, so the strip's fit check can measure against the real terminal.
func (m *Model) nonComposerBottomRows() int {
	return max(m.bottomReservedRowsExceptVoice()-m.composerSectionRowsExceptVoice(), 0)
}

// voiceMicrophoneIsListening mirrors the Rust check: capture counts as live
// once the session is active, or while starting with a helper attached.
func (m *Model) voiceMicrophoneIsListening() bool {
	if m == nil || m.VoiceConversation.MicrophoneMuted {
		return false
	}
	if strings.TrimSpace(m.VoiceConversation.ThreadID) == "" ||
		m.VoiceConversation.ThreadID != m.State.ThreadID {
		return false
	}
	switch m.VoiceConversation.Phase {
	case chatwidget.VoicePhaseActive:
		return true
	case chatwidget.VoicePhaseStarting:
		return m.realtimeHelperAttached
	default:
		return false
	}
}

// voiceStripActivityLabel selects the activity shown beside the marker.
func (m *Model) voiceStripActivityLabel() string {
	if m == nil {
		return ""
	}
	switch {
	case m.VoiceConversation.Phase == chatwidget.VoicePhaseStarting:
		return "connecting"
	case m.VoiceConversation.MicrophoneMuted:
		return "muted"
	// Rust #43651: an interrupted assistant turn is acknowledged before the
	// speaker meters take over again.
	case m.VoiceConversation.VoiceInterruptionAcknowledged(m.currentTime()):
		return "heard"
	case m.VoiceConversation.SpeakerPeak > 0 || m.currentTime().Before(m.speakerActiveUntil):
		return "speaking"
	default:
		return "listening"
	}
}

// noteVoiceUserCaption mirrors Rust #43651: a spoken user caption interrupts
// the assistant, so the speaker samples and their activity hold are cleared
// before the caption renders.
func (m *Model) noteVoiceUserCaption() {
	if m == nil {
		return
	}
	if m.VoiceConversation.AcknowledgeVoiceInterruption(m.currentTime()) != chatwidget.VoiceSpeakerMute {
		return
	}
	m.speakerActiveUntil = time.Time{}
	m.clearSpeakerMeterSample()
}

// clearSpeakerMeterSample zeroes the newest rendered speaker sample so the
// meter drops to silence immediately, matching Rust's speaker_level = 0.
func (m *Model) clearSpeakerMeterSample() {
	if m == nil || len(m.audioMeterHistory) == 0 {
		return
	}
	last := m.audioMeterHistory[len(m.audioMeterHistory)-1]
	last.speaker = 0
	m.audioMeterHistory[len(m.audioMeterHistory)-1] = last
}

// voiceMuteHint renders the configured mute binding, when one exists.
func (m *Model) voiceMuteHint() string {
	if m == nil {
		return ""
	}
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, "chat", "toggle_voice_mute")
	if len(bindings) == 0 {
		return ""
	}
	return bindings[0]
}

// voiceMicrophoneListening mirrors Rust's realtime_microphone_is_listening: the
// active conversation owns the current thread and capture is not muted.
func (m *Model) voiceMicrophoneListening() bool {
	if m == nil || m.State == nil {
		return false
	}
	if m.VoiceConversation.Phase != chatwidget.VoicePhaseActive || m.VoiceConversation.MicrophoneMuted {
		return false
	}
	threadID := strings.TrimSpace(m.VoiceConversation.ThreadID)
	return threadID != "" && threadID == m.State.ThreadID
}

func (m *Model) regionChromeEnabled() bool {
	return m != nil && m.width >= regionChromeMinWidth && m.height >= 16
}

func (m *Model) renderStatusRegion(status string) string {
	return lipgloss.NewStyle().
		Width(max(m.width-2, 1)).
		Padding(0, 1).
		Background(lipgloss.Color("236")).
		Render(status)
}

func (m *Model) renderActivityRegion(content string) string {
	label := " ACTIVITY "
	lineWidth := max(m.width-lipgloss.Width(label), 0)
	header := lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render(label + strings.Repeat("─", lineWidth))
	return lipgloss.JoinVertical(lipgloss.Left, header, content)
}

func (m *Model) renderComposerRegion(content string) string {
	// Rust paints the composer with `user_message_style()` (`chat_composer.rs`
	// Block::default().style(style).render(composer_rect, buf)): a full-width
	// shaded block with one padding row above and below the prompt. When the
	// terminal palette is unknown, Rust leaves the block unstyled, so those
	// rows stay blank instead of becoming horizontal borders. The textarea's
	// two-column prompt gutter supplies the left inset.
	width := max(m.width, 1)
	if bgSGR, ok := composerSurfaceSGR(); ok {
		return paintComposerSurface("\n"+content+"\n", bgSGR, width)
	}
	return lipgloss.NewStyle().Width(width).Render("\n" + content + "\n")
}

// annotateComposerHyperlinks wraps visible HTTP(S) URLs in each rendered
// composer line with OSC-8 terminal hyperlinks so links the user types are
// clickable, mirroring the Rust composer hyperlink handling (#40720). URLs
// split across soft-wrapped lines may be annotated as fragments, which is an
// acknowledged rough edge until the full wrap-aware cache is wired.
func annotateComposerHyperlinks(content string) string {
	if !strings.Contains(content, "http") {
		return content
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = codextui.AnnotateWebURLsInLine(line)
	}
	return strings.Join(lines, "\n")
}

// applyWorkingStatusHeader records the live reasoning summary heading shown by
// the working indicator. Updates for another thread are ignored, and an empty
// Text restores the default header (Rust #43921).
func (m *Model) applyWorkingStatusHeader(msg WorkingStatusHeaderMsg) {
	if m == nil {
		return
	}
	threadID := strings.TrimSpace(msg.ThreadID)
	if threadID != "" && m.State != nil {
		if current := strings.TrimSpace(m.State.ThreadID); current != "" && threadID != current {
			return
		}
	}
	m.setWorkingStatusHeader(msg.Text)
}

// setWorkingStatusHeader updates the live status header and restarts the
// summary-shimmer phase only when the text actually changes (Rust
// StatusIndicatorWidget::update_header, #43921).
func (m *Model) setWorkingStatusHeader(text string) {
	if m == nil {
		return
	}
	text = strings.TrimSpace(text)
	if m.workingStatusHeader == text {
		return
	}
	m.workingStatusHeader = text
	m.workingHeaderStartedAt = m.currentTime()
}

// applyReasoningSummaryDelta accumulates a streaming reasoning summary fragment
// and shows the latest usable line as the working indicator's header. Only the
// active reasoning item may move the heading, and the heading is held while a
// safety-buffering wait or an active compaction owns the status row
// (Rust #43921).
func (m *Model) applyReasoningSummaryDelta(delta *protocol.Delta) {
	if m == nil || delta == nil {
		return
	}
	// Rust gates reasoning deltas on is_realtime_delegated_reasoning_item.
	if m.suppressRealtimeDelta(delta.ItemID) {
		return
	}
	itemID := strings.TrimSpace(delta.ItemID)
	if itemID == "" {
		return
	}
	if m.reasoningItemID != "" && itemID != m.reasoningItemID {
		// Unrelated reasoning while an active item is known (Rust gates deltas
		// on the active reasoning item id).
		return
	}
	if m.reasoningItemID == "" {
		// A resumed in-progress turn's first reasoning update can arrive without
		// an item/started event; adopt it as the active item.
		m.reasoningItemID = itemID
		m.reasoningResumeTurnID = ""
	}
	if m.reasoningSummaryBuffers == nil {
		m.reasoningSummaryBuffers = map[string]string{}
	}
	m.reasoningSummaryBuffers[itemID] += delta.Text
	if m.reasoningHeaderUpdateBlocked() {
		return
	}
	header, ok := chatwidget.LatestSummaryLine(m.reasoningSummaryBuffers[itemID])
	if !ok {
		return
	}
	m.setWorkingStatusHeader(header)
}

// applyReasoningItemStarted mirrors Rust ChatWidget::on_reasoning_item_started:
// a new item whose id differs from a resumed item closes the previous snapshot,
// re-selecting an already active item is a no-op, and otherwise the new item
// becomes the only one allowed to move the heading while the previous usable
// heading is retained until a new summary line arrives.
func (m *Model) applyReasoningItemStarted(itemID string) {
	if m == nil {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return
	}
	if strings.TrimSpace(m.reasoningResumeTurnID) != "" && m.reasoningItemID != itemID {
		m.finalizeReasoningSummary()
	}
	if m.reasoningItemID == itemID {
		return
	}
	m.reasoningItemID = itemID
	m.reasoningResumeTurnID = ""
	if m.reasoningSummaryBuffers != nil {
		delete(m.reasoningSummaryBuffers, itemID)
	}
	m.restoreReasoningStatusHeader()
}

// finalizeReasoningSummary mirrors Rust ChatWidget::on_agent_reasoning_final's
// status behavior: the last useful summary stays in the heading through later
// tool activity and empty reasoning items; only the active identity is cleared.
func (m *Model) finalizeReasoningSummary() {
	if m == nil {
		return
	}
	m.reasoningItemID = ""
	m.reasoningResumeTurnID = ""
}

// completeReasoningItem consumes a completed reasoning item. The completed
// parts are authoritative when the stream omitted or partially delivered its
// deltas; an empty completion preserves the live buffer (Rust #59698).
func (m *Model) completeReasoningItem(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	itemID := strings.TrimSpace(item.ID)
	if itemID == "" {
		itemID = m.reasoningItemID
	}
	m.replaceReasoningParts(itemID, reasoningSummaryParts(item), reasoningContentParts(item))
	m.commitReasoningSummaryBlock(itemID, item)
	m.finalizeReasoningSummary()
}

// replaceReasoningParts replaces an item's streamed summary with the complete
// parts carried by an item event. Empty completions do not erase the deltas
// (Rust #59698 replace_reasoning_parts). Raw reasoning is appended only when
// the session exposes it.
func (m *Model) replaceReasoningParts(itemID string, summary []string, content []string) {
	if m == nil {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		itemID = strings.TrimSpace(m.reasoningItemID)
	}
	if itemID == "" {
		return
	}
	parts := append([]string(nil), summary...)
	if m.showRawReasoning {
		parts = append(parts, content...)
	}
	allEmpty := true
	for _, part := range parts {
		if part != "" {
			allEmpty = false
			break
		}
	}
	if allEmpty {
		return
	}
	if m.reasoningSummaryBuffers == nil {
		m.reasoningSummaryBuffers = map[string]string{}
	}
	m.reasoningSummaryBuffers[itemID] = strings.Join(parts, "\n\n")
	m.restoreReasoningStatusHeader()
}

func reasoningSummaryParts(item *protocol.ThreadItem) []string {
	if item == nil {
		return nil
	}
	if len(item.Summary) > 0 {
		return append([]string(nil), item.Summary...)
	}
	if len(item.Content) == 0 {
		if text := itemText(item); text != "" {
			return []string{text}
		}
	}
	return nil
}

// commitReasoningSummaryBlock records a completed reasoning item as a
// transcript-only block, mirroring Rust ChatWidget::on_agent_reasoning_final's
// new_reasoning_summary_block (retained in the expanded transcript only). An
// entry already restored for the same item - a switched-to thread's
// non-trailing active item - is replaced in place so the block is not
// duplicated when the item later completes (Rust ReasoningReplay restores the
// active item instead of committing its snapshot).
func (m *Model) commitReasoningSummaryBlock(itemID string, item *protocol.ThreadItem) {
	if m == nil || m.State == nil || item == nil {
		return
	}
	parts := make([]string, 0, len(item.Summary))
	for _, part := range item.Summary {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		// A restored item may carry only live deltas; Rust falls back to the
		// accumulated reasoning buffer.
		if buffered := strings.TrimSpace(m.reasoningSummaryBuffers[itemID]); buffered != "" {
			parts = []string{buffered}
		}
	}
	block := historycell.NewReasoningSummaryBlock(parts)
	content := strings.TrimSpace(block.Content)
	// Rust chains the item's raw content into the block's parts when
	// show_raw_agent_reasoning is enabled; both variants travel with the entry
	// and the renderer picks one, like the app-server's reasoning projection.
	rawContent := ""
	if rawParts := append(append([]string(nil), parts...), reasoningContentParts(item)...); len(rawParts) > len(parts) {
		rawContent = strings.TrimSpace(historycell.NewReasoningSummaryBlock(rawParts).Content)
	}
	if content == "" && rawContent == "" {
		return
	}
	// Rust streaming.rs: while an activity group is the active cell it keeps the
	// reasoning in transcript order; otherwise the block becomes its own
	// transcript-only history cell.
	if m.appendReasoningToActiveActivityGroup(itemID, content, rawContent) {
		return
	}
	message := codextui.Message{
		Role:             codextui.RoleHistory,
		Text:             content,
		RawText:          content,
		ReasoningRawText: rawContent,
		TranscriptOnly:   true,
		ItemID:           itemID,
	}
	if index := m.reasoningTranscriptIndex(itemID); index >= 0 {
		m.State.Messages[index] = message
		m.State.BumpMessagesRevision()
		return
	}
	m.State.Messages = append(m.State.Messages, message)
	m.State.BumpMessagesRevision()
}

// appendReasoningToActiveActivityGroup attaches a completed reasoning block to
// the active activity group, mirroring Rust's
// `transcript.active_cell.append_reasoning(cell)` (#46565). It reports whether a
// group accepted the block; otherwise the caller commits it as its own
// transcript-only entry.
func (m *Model) appendReasoningToActiveActivityGroup(itemID string, content string, rawContent string) bool {
	if m == nil {
		return false
	}
	if group := m.computerActivityGroup; group != nil && m.computerActivityMessageIndex >= 0 {
		if group.AppendReasoning(itemID, content, rawContent) {
			m.rerenderComputerActivityGroup()
			return true
		}
	}
	if cell := m.activeExecCell; cell != nil && m.activeExecCellMessageIndex >= 0 {
		if cell.AppendReasoning(itemID, content, rawContent) {
			m.rerenderActiveExecCell()
			return true
		}
	}
	return false
}

// renderActivityReasoning renders one reasoning block attached to an activity
// group, matching the transcript rendering of a standalone reasoning entry.
func (m *Model) renderActivityReasoning(reasoning codextui.ActivityReasoning, width int) []string {
	if m == nil {
		return reasoningBlockLines(reasoning.Content, reasoning.RawContent, width, "", "", false)
	}
	return reasoningBlockLines(reasoning.Content, reasoning.RawContent, width, m.activeTUITheme(), m.sessionCWD, m.showRawReasoning)
}

// transcriptWidth returns the render width shared by the group re-renders.
func (m *Model) transcriptWidth() int {
	width := 0
	if m != nil {
		width = m.width
	}
	if width < 20 {
		width = 20
	}
	return width
}

// rerenderComputerActivityGroup re-renders the active computer-activity group's
// message, including any attached reasoning in the expanded transcript.
func (m *Model) rerenderComputerActivityGroup() {
	if m == nil || m.computerActivityGroup == nil || m.computerActivityMessageIndex < 0 {
		return
	}
	width := m.transcriptWidth()
	cell := *m.computerActivityGroup
	m.computerActivityMessageIndex = m.upsertHistoryCellWithActivity(
		m.computerActivityMessageIndex,
		*m.computerActivityGroup,
		cell.DisplayLines(width),
		cell.RawLines(),
		cell.TranscriptLinesWithReasoning(width, m.renderActivityReasoning),
		cell.ActivityDisclosure(width),
		cell.ActivityIDs(),
	)
}

// reasoningContentParts returns an item's raw reasoning content parts, the half
// Rust appends to a reasoning block when raw reasoning is visible.
func reasoningContentParts(item *protocol.ThreadItem) []string {
	if item == nil || len(item.Content) == 0 {
		return nil
	}
	parts := make([]string, 0, len(item.Content))
	for _, part := range item.Content {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// reasoningTranscriptIndex returns the position of a transcript-only reasoning
// entry for the item, or -1.
func (m *Model) reasoningTranscriptIndex(itemID string) int {
	if m == nil || m.State == nil || strings.TrimSpace(itemID) == "" {
		return -1
	}
	for index := len(m.State.Messages) - 1; index >= 0; index-- {
		message := m.State.Messages[index]
		if message.TranscriptOnly && strings.TrimSpace(message.ItemID) == strings.TrimSpace(itemID) {
			return index
		}
	}
	return -1
}

// applyRestoredReasoningHeading re-derives the live heading from the restored
// reasoning block's matching variant, so the status row shows what the
// transcript does. Rust restore_active_reasoning_item chains the item's raw
// content into the delta buffer only when show_raw_agent_reasoning is enabled,
// so the snapshot heading must follow the same variant
// (RawReasoningVisibility).
func (m *Model) applyRestoredReasoningHeading() {
	if m == nil || m.State == nil {
		return
	}
	itemID := strings.TrimSpace(m.reasoningItemID)
	if itemID == "" {
		return
	}
	for _, message := range m.State.Messages {
		if !message.TranscriptOnly || strings.TrimSpace(message.ItemID) != itemID {
			continue
		}
		text := message.Text
		if m.showRawReasoning && strings.TrimSpace(message.ReasoningRawText) != "" {
			text = message.ReasoningRawText
		}
		if line, ok := chatwidget.LatestSummaryLine(text); ok {
			m.setWorkingStatusHeader(line)
		}
		return
	}
}

// itemText reads an item's text, tolerating a nil item.
func itemText(item *protocol.ThreadItem) string {
	if item == nil {
		return ""
	}
	if strings.TrimSpace(item.Text) != "" {
		return strings.TrimSpace(item.Text)
	}
	return strings.TrimSpace(item.Message)
}

// restoreReasoningStatusHeader re-derives the heading from the active item's
// buffer, retaining the previous usable heading while the new buffer has none
// (Rust #43921).
func (m *Model) restoreReasoningStatusHeader() {
	if m == nil || m.reasoningHeaderUpdateBlocked() {
		return
	}
	if m.reasoningItemID == "" {
		return
	}
	header, ok := chatwidget.LatestSummaryLine(m.reasoningSummaryBuffers[m.reasoningItemID])
	if !ok {
		return
	}
	m.setWorkingStatusHeader(header)
}

// reasoningHeaderUpdateBlocked reports whether another status owner must keep
// the heading (Rust: safety buffering wait, unified-exec wait streak, active
// compaction, pending guardian review).
func (m *Model) reasoningHeaderUpdateBlocked() bool {
	if m == nil {
		return true
	}
	return m.safetyBuffering.IsWaiting() ||
		m.commandLifecycle.UnifiedExecWait != nil ||
		m.compactionActive ||
		!m.toolRequestRuntime.PendingGuardianReviewStatus.IsEmpty()
}

// noteUnifiedExecCommandStarted records a unified-exec startup command so a
// later empty-stdin terminal interaction can own the status row (Rust #43921
// track_unified_exec_process_begin).
func (m *Model) noteUnifiedExecCommandStarted(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	if execCommandSourceForItem(item) != execcell.ExecSourceUnifiedExecStartup {
		return
	}
	callID := strings.TrimSpace(item.CallID)
	if callID == "" {
		callID = strings.TrimSpace(item.ID)
	}
	processID := strings.TrimSpace(metadataString(item.Metadata, "processId"))
	command := strings.TrimSpace(item.Command)
	if command == "" {
		command = strings.TrimSpace(item.Text)
	}
	m.commandLifecycle.TrackUnifiedExecProcessBegin(callID, processID, command)
}

// noteUnifiedExecCommandCompleted ends the tracked process and releases the wait
// streak that owned its status row (Rust #43921 on_command_execution_completed).
func (m *Model) noteUnifiedExecCommandCompleted(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	callID := strings.TrimSpace(item.CallID)
	if callID == "" {
		callID = strings.TrimSpace(item.ID)
	}
	processID := strings.TrimSpace(metadataString(item.Metadata, "processId"))
	if wait := m.commandLifecycle.UnifiedExecWait; wait != nil && processID != "" && wait.ProcessID == processID {
		m.finishUnifiedExecWaitStreak()
	}
	// Rust #59319: a terminal that finishes while its restore request is
	// pending must not come back as live when the list arrives.
	if pending := m.pendingTerminalRestore; pending != nil && callID != "" {
		pending.exited[callID] = struct{}{}
	}
	m.commandLifecycle.TrackUnifiedExecProcessEnd(callID, processID)
}

// applyTerminalInteraction routes one unified-exec terminal interaction through
// the command lifecycle (Rust #43921 on_terminal_interaction): an empty stdin
// poll shows the waiting status and starts/extends the wait streak, a typed
// stdin flushes it and renders the interaction, and a process change flushes the
// previous streak.
func (m *Model) applyTerminalInteraction(msg TerminalInteractionMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if threadID := strings.TrimSpace(msg.ThreadID); threadID != "" && m.State != nil {
		if current := strings.TrimSpace(m.State.ThreadID); current != "" && threadID != current {
			return nil
		}
	}
	result := m.commandLifecycle.OnTerminalInteraction(
		strings.TrimSpace(msg.ProcessID),
		msg.Stdin,
		m.isTaskRunning(),
	)
	if result.FlushedWait != nil {
		m.finishUnifiedExecWaitStreak()
	}
	if result.WaitingStatus {
		// The status row shows the waiting header while the reasoning heading is
		// retained underneath and restored on flush.
		m.setWorkingStatusHeader(result.Status)
	}
	if result.InsertedInteraction != nil {
		m.applyHistoryCell(historycell.NewUnifiedExecInteraction(
			result.InsertedInteraction.CommandDisplay,
			result.InsertedInteraction.Stdin,
		))
	}
	m.refreshTranscript()
	return nil
}

// finishUnifiedExecWaitStreak clears the wait streak and restores the reasoning
// heading (Rust flush_unified_exec_wait_streak).
func (m *Model) finishUnifiedExecWaitStreak() {
	if m == nil {
		return
	}
	// OnTerminalInteraction already clears the streak before reporting a flushed
	// wait, so decide from the current state instead of the flush result.
	hadWait := m.commandLifecycle.UnifiedExecWait != nil
	waitingHeader := strings.EqualFold(strings.TrimSpace(m.workingStatusHeader), "Waiting for background terminal")
	if _, ok := m.commandLifecycle.FlushUnifiedExecWaitStreak(); !ok && !hadWait && !waitingHeader {
		return
	}
	if waitingHeader {
		m.setWorkingStatusHeader("")
	}
	m.restoreReasoningStatusHeader()
}

// resetReasoningSummaryHeader clears the live reasoning status heading at a
// turn boundary (Rust #43921).
func (m *Model) resetReasoningSummaryHeader() {
	if m == nil {
		return
	}
	m.reasoningSummaryBuffers = nil
	m.setWorkingStatusHeader("")
	m.reasoningItemID = ""
	m.reasoningResumeTurnID = ""
}

func fitTerminalLine(line string, width int) string {
	line = strings.ReplaceAll(line, "\r", " ")
	line = strings.ReplaceAll(line, "\n", " ")
	if width <= 0 {
		return line
	}
	// Rust truncates by display width with a single-cell ellipsis
	// (line_truncation::truncate_line_with_ellipsis_if_overflow), so a line of
	// wide characters keeps its columns and the marker costs one cell.
	return codextui.TruncateWithEllipsis(line, width)
}

func (m *Model) SubmittedPrompts() []string {
	if m == nil || len(m.submitted) == 0 {
		return nil
	}
	out := make([]string, len(m.submitted))
	copy(out, m.submitted)
	return out
}

func (m *Model) SubmittedRequests() []SubmitRequest {
	if m == nil || len(m.submitRequests) == 0 {
		return nil
	}
	out := make([]SubmitRequest, len(m.submitRequests))
	for i := range m.submitRequests {
		out[i] = cloneSubmitRequest(m.submitRequests[i])
	}
	return out
}

func (m *Model) QueuedRequests() []SubmitRequest {
	if m == nil || len(m.queued) == 0 {
		return nil
	}
	out := make([]SubmitRequest, len(m.queued))
	for i := range m.queued {
		out[i] = cloneSubmitRequest(m.queued[i].Request)
	}
	return out
}

func (m *Model) ComposerValue() string {
	if m == nil {
		return ""
	}
	return m.composerText()
}

func (m *Model) insertComposerNewline() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.composer.InsertString("\n")
	return nil
}

// insertComposerPasteTab appends one level of pasted indentation. Rust's
// textarea keeps the literal tab; Go's composer (bubbles/textarea) sanitizes
// input text, so the tab is stored as the textarea's tab expansion.
func (m *Model) insertComposerPasteTab() {
	if m == nil {
		return
	}
	m.composer.InsertString("\t")
}

func (m *Model) currentTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

// isImagePasteKey reports the fixed image-paste shortcuts: Ctrl+V and the
// keymap's Alt+V alias, which Bubble Tea delivers as an Alt rune (Rust #51411).
func isImagePasteKey(msg keymsg.KeyMsg) bool {
	if msg.Type == keymsg.KeyCtrlV {
		return true
	}
	return msg.Type == keymsg.KeyRunes && msg.Alt && !msg.Paste && len(msg.Runes) == 1 &&
		(msg.Runes[0] == 'v' || msg.Runes[0] == 'V')
}

// noteImagePastePress applies Rust #51411's sliding suppression window for the
// image-paste shortcut. It refreshes the window to `now + imagePasteRepeatWindow`
// and reports whether the press landed inside it, so the caller can ignore an
// auto-repeat. Any other key press clears the window (see the KeyMsg handler).
func (m *Model) noteImagePastePress(now time.Time) bool {
	if m == nil {
		return false
	}
	suppressed := now.Before(m.suppressImagePasteUntil)
	m.suppressImagePasteUntil = now.Add(imagePasteRepeatWindow)
	return suppressed
}

// refreshImagePasteWindow restarts Rust #51411's suppression window once an
// image paste completes, matching ChatWidget::paste_image.
func (m *Model) refreshImagePasteWindow() {
	if m == nil {
		return
	}
	m.suppressImagePasteUntil = m.currentTime().Add(imagePasteRepeatWindow)
}

func (m *Model) noteComposerRunes(runes []rune, now time.Time) {
	if m == nil || len(runes) == 0 || m.disablePasteBurst {
		return
	}
	// Rust PasteBurst::note_plain_char records every text-producing event, so a
	// Tab arriving right after a short prefix is still part of the burst.
	m.composerLastCharAt = &now
	if len(runes) <= 1 {
		// Rapid single-rune events are how an unbracketed paste reaches the
		// model; once the burst detector sees paste-like typing, newlines in
		// the same burst must be inserted instead of submitting (Rust #45116).
		if _, pasteLike := m.composerPasteBurst.OnPlainCharNoHold(now); pasteLike {
			m.extendComposerPasteWindow(now)
			return
		}
		// Terminal readers hand a paste over in chunks, so consecutive chars
		// can be more than PasteBurstCharInterval apart even though the burst
		// never ended. Rust keeps extending burst_window_until on every plain
		// char while the burst is active; slide our window the same way while
		// it is still open.
		if m.composerPasteEnterUntil != nil && !now.After(*m.composerPasteEnterUntil) {
			m.extendComposerPasteWindow(now)
		}
		return
	}
	m.composerPasteBurst.ClearAfterExplicitPaste()
	m.extendComposerPasteWindow(now)
}

func (m *Model) extendComposerPasteWindow(now time.Time) {
	if m == nil || m.disablePasteBurst {
		return
	}
	until := now.Add(bottompane.PasteEnterSuppressWindow)
	m.composerPasteEnterUntil = &until
}

func (m *Model) clearComposerPasteWindow() {
	if m == nil {
		return
	}
	m.composerPasteEnterUntil = nil
}

func (m *Model) shouldPasteBurstEnterInsertNewline(now time.Time) bool {
	if m == nil || m.disablePasteBurst || m.composerPasteEnterUntil == nil || m.composerStartsSlashContext() {
		return false
	}
	return !now.After(*m.composerPasteEnterUntil)
}

// shouldPasteBurstTabInsertInsteadOfShortcut mirrors Rust #45454's
// handle_paste_tab: an unmodified Tab that arrives inside a paste burst keeps
// its indentation instead of dispatching completion, submission, or queueing.
// An expired burst does not capture the Tab, so manual Tab shortcuts keep
// working. Like Rust, the capture is independent of a slash context, so a Tab
// that belongs to a burst is inserted instead of accepting a completion.
func (m *Model) shouldPasteBurstTabInsertInsteadOfShortcut(now time.Time) bool {
	if m == nil || m.disablePasteBurst {
		return false
	}
	if m.composerPasteEnterUntil != nil && !now.After(*m.composerPasteEnterUntil) {
		return true
	}
	// Short non-ASCII prefixes are inserted directly, without a held first
	// character, so a character arriving within the burst interval still counts.
	return m.composerLastCharAt != nil && now.Sub(*m.composerLastCharAt) <= bottompane.PasteBurstCharInterval
}

func (m *Model) composerStartsSlashContext() bool {
	if m == nil {
		return false
	}
	input := m.composerText()
	if newline := strings.IndexByte(input, '\n'); newline >= 0 {
		input = input[:newline]
	}
	return strings.HasPrefix(input, "/")
}

func (m *Model) Size() (int, int) {
	if m == nil {
		return 0, 0
	}
	return m.width, m.height
}

func (m *Model) TerminalFocused() bool {
	if m == nil {
		return false
	}
	return m.terminalFocused
}

func (m *Model) submitComposer() bubbletea.Cmd {
	return m.submitComposerWithSource(SubmitSourcePrompt)
}

// submitComposerWithSource submits composer input and records why it was sent so
// the Cloud path can pick its admission (Rust #60462).
func (m *Model) submitComposerWithSource(source SubmitSource) bubbletea.Cmd {
	if m != nil && m.readOnlyThread {
		// Rust #43253: a conversation owned by another app accepts no input.
		return nil
	}
	m.clearPromptSuggestion()
	rawInput := m.composerText()
	input := strings.TrimSpace(rawInput)
	// Rust #58412: capture the draft's shell mode before the composer resets so a
	// leading `!` that a deletion exposed stays literal.
	shellMode := m.composerPrefix == composerPrefixShell
	if m.appServerDisconnected && !disconnectedSlashCommand(rawInput) {
		command := ""
		if fields := strings.Fields(input); len(fields) > 0 {
			command = fields[0]
		}
		m.noteOfflineConnectionRequirement(command)
		return nil
	}
	if m.threadUnavailable && !unavailableThreadCommand(rawInput) {
		m.notice = "This conversation is unavailable. Use /new, /resume, /clear, /status, /warnings, /config, /copy, or /quit."
		m.refreshTranscript()
		return nil
	}
	textElements := m.composerTextElementsForPromptValue(m.composer.Value(), input)
	// Rust submits the expanded paste text, not the placeholder: pending_pastes
	// are spliced back in and the surviving element ranges move with them.
	input, textElements = m.expandPendingPastesForSubmission(input, textElements)
	if invocation, ok := codextui.ParseCommand(input); ok && slashInvocationDispatchable(invocation) &&
		(invocation.Command == codextui.CommandUnknown || !m.slashInvocationEnabled(invocation)) {
		// Rust validates unknown slash names before consuming the draft. The
		// information cell is committed, but the original composer contents,
		// attachments, mentions, pending pastes, cursor, and recall history stay
		// untouched so the user can correct the command in place.
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		m.addInfoHistoryMessage(codextui.UnrecognizedSlashCommandMessage(invocation.Name))
		m.notice = ""
		m.refreshTranscript()
		return nil
	}
	if invocation, ok := codextui.ParseCommand(input); ok && slashInvocationDispatchable(invocation) &&
		m.slashCommandBlockedBeforeDraftConsumption(invocation) {
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		m.showSlashCommandBusyError(invocation.Name)
		return nil
	}
	m.resetComposer()
	m.composerElements = nil
	m.resetVimEditHistory()
	m.enterVimInsertAfterSubmission()
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	if input == "" && len(m.attachments) == 0 {
		m.composerMentionBindings = nil
		return nil
	}
	if tier, ok := m.serviceTierCommandForInput(input); ok {
		m.composerMentionBindings = nil
		return m.applyServiceTierCommand(*tier)
	}
	if invocation, ok := codextui.ParseCommand(input); ok && slashInvocationDispatchable(invocation) {
		m.composerMentionBindings = nil
		if invocation.Command == codextui.CommandGoal && len(m.attachments) > 0 {
			if draft := m.collectGoalDraft(invocation.Args); draft != nil {
				m.pendingGoalDraft = draft
			}
		}
		return m.applyCommand(invocation)
	}
	request := SubmitRequest{
		Prompt:          input,
		Attachments:     cloneComposerAttachments(m.attachments),
		MentionBindings: m.activeComposerMentionBindings(input),
		MentionCatalog:  m.submissionMentionCatalog(),
		TextElements:    textElements,
		Source:          source,
	}
	request.LiteralInput = literalBangInput(input, shellMode)
	m.attachments = nil
	m.composerMentionBindings = nil
	// Rust #44328: a new prompt clears the previous prompt's pending questions.
	m.clearAsyncQuestionsForNewPrompt()
	// Rust's dismiss_backend_banner_for_new_turn: a shown, dismissible banner
	// hides once the user starts a new turn.
	m.dismissBackendBannerForNewTurn()
	m.markFreshAstraSparkle()
	return m.submitRequest(request, false)
}

func (m *Model) submitRunningSlashCommand() (bubbletea.Cmd, bool) {
	if m == nil {
		return nil, false
	}
	input := strings.TrimSpace(m.composerText())
	if input == "" {
		return nil, false
	}
	if tier, ok := m.serviceTierCommandForInput(input); ok {
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		return m.applyServiceTierCommand(*tier), true
	}
	invocation, ok := codextui.ParseCommand(input)
	if !ok || !slashInvocationDispatchable(invocation) {
		return nil, false
	}
	if invocation.Command == codextui.CommandUnknown || !m.slashInvocationEnabled(invocation) {
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		m.addInfoHistoryMessage(codextui.UnrecognizedSlashCommandMessage(invocation.Name))
		m.notice = ""
		m.refreshTranscript()
		return nil, true
	}
	// Rust #58767: /fork and /review validate the thread state before the
	// composer draft is consumed, so a rejection keeps the draft and its
	// attachments.
	if m.slashCommandBlockedBeforeDraftConsumption(invocation) {
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		m.showSlashCommandBusyError(invocation.Name)
		return nil, true
	}
	attachments := cloneComposerAttachments(m.attachments)
	commandText := strings.TrimSpace(m.composerText())
	if commandText == "" {
		commandText = "/" + strings.TrimSpace(strings.TrimPrefix(invocation.Name, "/"))
		if strings.TrimSpace(invocation.Args) != "" && invocation.Command.SupportsInlineArgs() {
			commandText += " " + strings.TrimSpace(invocation.Args)
		}
	}
	if len(attachments) > 0 && invocation.Command == codextui.CommandGoal {
		m.attachments = attachments
		if draft := m.collectGoalDraft(invocation.Args); draft != nil {
			m.pendingGoalDraft = draft
		}
		attachments = nil
	}
	if !commandAvailableDuringTask(invocation.Command) {
		// Unavailable commands drain the pending draft, matching Rust's error
		// branch after the active-task guard rejects dispatch.
		m.resetComposer()
		m.resetVimEditHistory()
		m.enterVimInsertAfterSubmission()
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		m.attachments = nil
		m.composerMentionBindings = nil
		message := "'" + strings.TrimSpace(invocation.Name) + "' is disabled while a task is in progress."
		m.State.AddHistoryLines([]string{message}, []string{message})
		m.notice = message
		m.refreshTranscript()
		return nil, true
	}
	if invocation.Command.QueuesDuringTask() {
		// Keep composer images for the next draft; queue just the slash command
		// text (Rust #70205 InputResult::Queued: images belong to the next draft).
		// /plan arguments are preserved with the command so the next turn can
		// apply them and recover the full literal draft when Plan mode refuses.
		cmd := m.planQueueComposer(invocation, commandText)
		m.refreshTranscript()
		return cmd, true
	}
	m.resetComposer()
	m.resetVimEditHistory()
	m.enterVimInsertAfterSubmission()
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	m.composerMentionBindings = nil
	if len(attachments) > 0 {
		m.attachments = attachments
	} else {
		m.attachments = nil
	}
	return m.applyCommand(invocation), true
}

// planQueueComposer queues one running-turn slash command without disturbing
// the composer elements of /plan arguments (those ranges are re-anchored by
// queueComposer after the canonical prompt is rebuilt).
func (m *Model) planQueueComposer(invocation *codextui.CommandInvocation, commandText string) bubbletea.Cmd {
	if m == nil || invocation == nil {
		return nil
	}
	if invocation.Command != codextui.CommandPlan {
		saved := cloneComposerAttachments(m.attachments)
		m.attachments = nil
		cmd := m.queueComposer(true)
		m.attachments = saved
		m.slashPopup = slashCommandPopup{}
		m.skillPopup = skillPopupState{}
		return cmd
	}
	commandText = strings.TrimSpace(commandText)
	if commandText == "" {
		commandText = "/plan"
	}
	m.composerPrefix = composerPrefixNone
	m.composer.SetValue(commandText)
	m.composerElements = nil
	m.composerMentionBindings = nil
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	m.refreshComposerPrompt()
	// queueComposer uses the canonical prompt and resets the composer itself.
	saved := cloneComposerAttachments(m.attachments)
	m.attachments = nil
	cmd := m.queueComposer(true)
	m.attachments = saved
	return cmd
}

// collectGoalDraft converts the composer attachments into a goal draft,
// assigning sequential [Image #N] placeholders to local images so they match
// either the user-typed placeholder in the objective or the appended
// "Referenced image files:" section (mirrors Rust's GoalDraft construction).
// The attachments are consumed.
func (m *Model) collectGoalDraft(args string) *codextui.GoalDraft {
	draft := codextui.GoalDraft{Objective: args}
	imageIndex := 0
	for _, attachment := range m.attachments {
		switch attachment.Kind {
		case bottompane.AttachmentImage:
			imageIndex++
			draft.LocalImages = append(draft.LocalImages, codextui.GoalLocalImage{
				Placeholder: "[Image #" + strconv.Itoa(imageIndex) + "]",
				Path:        attachment.Path,
			})
		case bottompane.AttachmentRemoteImage:
			draft.RemoteImageURLs = append(draft.RemoteImageURLs, attachment.URL)
		}
	}
	m.attachments = nil
	if len(draft.LocalImages) == 0 && len(draft.RemoteImageURLs) == 0 {
		return nil
	}
	return &draft
}

func (m *Model) submitRequest(request SubmitRequest, parseCommand bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.misalignmentPolicyStopped {
		m.notice = "Chat stopped as a precaution. Start or resume another chat to continue."
		return nil
	}
	request = cloneSubmitRequest(request)
	m.pinPersistentTurnForSubmission(request)
	if request.CollaborationMode == nil {
		request.CollaborationMode = m.effectiveSubmissionCollaborationMode()
	}
	if request.ServiceTier == "" && m.State != nil {
		request.ServiceTier = strings.TrimSpace(m.State.ServiceTier)
	}
	// Rust #65816 carries a staged Cloud selection into the next ordinary user
	// turn. The accepted session settings stay untouched until turn.started.
	if cloudSelectionAppliesToSubmission(request) {
		if staged, ok := m.currentCloudStagedModel(); ok && strings.TrimSpace(request.Model) == "" {
			request.Model = staged.Model
			request.ReasoningEffort = staged.Effort
			if m.State != nil {
				m.noteCloudStagedModelSubmitted(strings.TrimSpace(m.State.ThreadID))
			}
		}
	}
	servingModel := strings.TrimSpace(request.Model)
	if servingModel == "" && m.State != nil {
		servingModel = strings.TrimSpace(m.State.Model)
	}
	if paused := m.pausedDaybreakModel(); paused != "" && paused == servingModel {
		request.DaybreakPaused = true
	}
	request.Prompt = strings.TrimSpace(request.Prompt)
	if request.Prompt == "" && len(request.Attachments) == 0 {
		return nil
	}
	// Rust #42451: every TUI submission owns a client message id that reaches
	// turn/start (or turn/steer) and comes back on the committed user message.
	if strings.TrimSpace(request.ClientID) == "" {
		request.ClientID = uuid.NewString()
	}
	// Rust #60969: a lost Cloud reply stream holds submissions in the composer
	// queue instead of rejecting them, and the quiet reopen drains the queue.
	if m.cloudStreamDisconnectedThreadID != "" && m.cloudStreamDisconnectedThreadID == m.currentThreadID() {
		m.queued = append(m.queued, m.newQueuedSubmission(request, parseCommand))
		m.notice = "Reconnecting to the Cloud conversation\u2026"
		m.refreshTranscript()
		return nil
	}
	// Rust holds a user turn while the session waits for the Reserve switch, so
	// the queued prompt is not sent on the blocked model.
	if m.rateLimitRecoveryPending {
		m.queued = append(m.queued, m.newQueuedSubmission(request, parseCommand))
		m.notice = "Waiting for the usage-limit model switch\u2026"
		m.refreshTranscript()
		return nil
	}
	// Rust #57363 queues submitted input while a safety explanation is pending,
	// so the blocked turn is never extended with a new prompt.
	if m.pendingSafetyRecourse != nil {
		m.queued = append(m.queued, m.newQueuedSubmission(request, parseCommand))
		m.refreshTranscript()
		return nil
	}
	if parseCommand && len(request.Attachments) == 0 {
		if invocation, ok := codextui.ParseCommand(request.Prompt); ok && slashInvocationDispatchable(invocation) {
			if !m.slashInvocationEnabled(invocation) {
				m.addInfoHistoryMessage(codextui.UnrecognizedSlashCommandMessage(invocation.Name))
				m.notice = ""
				m.refreshTranscript()
				return nil
			}
			return m.applyCommand(invocation)
		}
	}
	// Rust input_submission.rs: a leading `!` in shell mode runs a local shell
	// command instead of starting a model turn. Literal `!` text (a deleted
	// prefix or a pasted leading space) keeps the ordinary prompt path.
	if m.userShellCommandRequest(request) {
		return m.submitUserShellCommand(request)
	}
	if strings.TrimSpace(request.CyberAccessProgram) == "" {
		programModel := strings.TrimSpace(request.Model)
		if programModel == "" {
			programModel = strings.TrimSpace(m.State.Model)
		}
		program, err := m.cyberAccessProgramForModelWithSide(programModel, m.isDaybreakSideChatThread(m.currentThreadID()))
		if err != nil {
			m.notice = err.Error()
			m.refreshTranscript()
			return nil
		}
		request.CyberAccessProgram = program
	}
	m.captureIDEContext(&request)
	// Rust app/user_turn_submission.rs records the visit's first primary-thread
	// prompt before the turn reaches the app server.
	m.recordStatuslineFirstPrompt()
	displayPrompt := m.promptWithRequestAttachments(request)
	m.notice = ""
	// Rust #43055: a new user message returns /copy to response copying.
	m.statusCopyTargets = nil
	m.Transcript.lastTurnError = ""
	m.Transcript.needsFinalMessageSeparator = false
	m.Transcript.activeAssistantDeltaItemID = ""
	promptText, localImages, remoteImages, promptElements := userPromptMessageState(request)
	m.State.AddUserPromptMessage(displayPrompt, promptText, localImages, remoteImages, promptElements)
	if m.onSubmit == nil && m.onSubmitRequest == nil {
		m.setStatus("pending")
	} else {
		m.setStatus("running")
	}
	m.submitted = append(m.submitted, displayPrompt)
	if strings.TrimSpace(request.Prompt) != "" {
		m.inputHistory = append(m.inputHistory, request.Prompt)
		m.inputHistoryElements = append(m.inputHistoryElements, cloneComposerTextElements(request.TextElements))
		m.inputHistoryBash = append(m.inputHistoryBash, strings.HasPrefix(strings.TrimSpace(request.Prompt), "!") && !request.LiteralInput)
	}
	m.resetInputHistoryNavigation()
	m.submitRequests = append(m.submitRequests, cloneSubmitRequest(request))
	m.refreshTranscript()
	if m.onSubmitRequest != nil {
		cmd := m.onSubmitRequest(request)
		// Rust input_submission.rs:552-555 marks the submission pending start
		// until the turn/started receipt arrives. A nil-returning hook can still
		// have accepted the submission, so the receipt owns the transition.
		m.userTurnPendingStart = true
		return cmd
	}
	if m.onSubmit != nil {
		m.userTurnPendingStart = true
		return m.onSubmit(displayPrompt)
	}
	return nil
}

func slashInvocationDispatchable(invocation *codextui.CommandInvocation) bool {
	if invocation == nil {
		return false
	}
	// Rust answers an unknown slash name with an info line even when it carries
	// arguments (chatwidget/slash_dispatch.rs: find_slash_command fails before
	// the inline-argument check). Names that are empty or contain '/' are not
	// slash names at all (bottom_pane/prompt_args.rs parse_slash_name) and are
	// submitted as ordinary prompts instead.
	if invocation.Command == codextui.CommandUnknown {
		name := strings.TrimPrefix(strings.TrimSpace(invocation.Name), "/")
		return name != "" && !strings.Contains(name, "/")
	}
	if strings.TrimSpace(invocation.Args) == "" {
		return true
	}
	return chatwidget.CommandSupportsInlineArgs(invocation.Command)
}

func (m *Model) slashInvocationEnabled(invocation *codextui.CommandInvocation) bool {
	return invocation == nil || invocation.Command != codextui.CommandPets || m.petsEnabled()
}

// userShellCommandRequest reports whether request is a `!` shell command the
// host can run, as opposed to literal text that only starts with `!`.
func (m *Model) userShellCommandRequest(request SubmitRequest) bool {
	return m != nil && m.onUserShellCommand != nil && !request.LiteralInput &&
		strings.HasPrefix(strings.TrimSpace(request.Prompt), "!")
}

// submitUserShellCommand mirrors Rust's submit_shell_command_with_history: an
// empty command shows the help hint, a real command owns the pending turn
// receipt until turn/started, and the full text joins prompt history.
func (m *Model) submitUserShellCommand(request SubmitRequest) bubbletea.Cmd {
	if m == nil || m.State == nil || m.onUserShellCommand == nil {
		return nil
	}
	text := strings.TrimSpace(request.Prompt)
	command := strings.TrimSpace(strings.TrimPrefix(text, "!"))
	if command == "" {
		m.applyHistoryCell(historycell.NewInfoEvent(chatwidget.UserShellCommandHelpTitle, chatwidget.UserShellCommandHelpHint))
		return nil
	}
	threadID := strings.TrimSpace(m.State.ThreadID)
	if threadID == "" {
		m.addErrorHistoryMessage("'!' is unavailable before the session starts.")
		return nil
	}
	// Rust prepare_local_op_submission: the shell command owns the next turn
	// receipt, so queued input waits for it and /copy stops targeting the last
	// assistant response.
	m.statusCopyTargets = nil
	m.persistentTurn = false
	m.sleepItemID = ""
	m.userTurnPendingStart = true
	m.Transcript.lastTurnError = ""
	m.setStatus("running")
	m.notice = ""
	m.inputHistory = append(m.inputHistory, text)
	m.inputHistoryElements = append(m.inputHistoryElements, cloneComposerTextElements(request.TextElements))
	m.inputHistoryBash = append(m.inputHistoryBash, true)
	m.resetInputHistoryNavigation()
	return m.onUserShellCommand(threadID, command)
}

// applyUserShellCommandResult handles the host's answer for a `!` command. A
// rejection (for example a Cloud conversation) clears the pending start so the
// next prompt can run, shows the error, and drains the queue like Rust's
// reject_user_shell_command.
func (m *Model) applyUserShellCommandResult(msg UserShellCommandResultMsg) bubbletea.Cmd {
	if m == nil || m.State == nil || msg.Err == nil {
		return nil
	}
	if threadID := strings.TrimSpace(msg.ThreadID); threadID != "" && threadID != strings.TrimSpace(m.State.ThreadID) {
		return nil
	}
	message := strings.TrimSpace(msg.Err.Error())
	if message == "" {
		message = "Shell command failed."
	}
	m.userTurnPendingStart = false
	m.persistentTurn = false
	m.sleepItemID = ""
	m.setStatus("idle")
	m.addErrorHistoryMessage(message)
	m.notice = ""
	m.refreshTranscript()
	return m.submitNextQueued()
}

// queueDeferredResume keeps an interactive resume on the source thread until
// its active turn ends. The explicit id prevents a later target rename from
// changing the retry. The source draft and approvals are left untouched.
func (m *Model) queueDeferredResume(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if m == nil || threadID == "" || m.readOnlyThread {
		return
	}
	request := SubmitRequest{
		Prompt:     "/resume " + threadID,
		ClientID:   uuid.NewString(),
		Source:     SubmitSourcePrompt,
		DuringTurn: true,
	}
	m.queued = append(m.queued, m.newQueuedSubmission(request, true))
	m.notice = "Resuming session after the turn ends."
	m.refreshTranscript()
}

func (m *Model) queueComposer(parseCommand bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.readOnlyThread {
		return nil
	}
	input := strings.TrimSpace(m.composerText())
	shellMode := m.composerPrefix == composerPrefixShell
	textElements := m.composerTextElementsForPromptValue(m.composer.Value(), input)
	// Rust submits the expanded paste text, not the placeholder: pending_pastes
	// are spliced back in and the surviving element ranges move with them.
	input, textElements = m.expandPendingPastesForSubmission(input, textElements)
	m.resetComposer()
	m.composerElements = nil
	m.resetVimEditHistory()
	m.enterVimInsertAfterSubmission()
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	if input == "" && len(m.attachments) == 0 {
		return nil
	}
	request := SubmitRequest{
		Prompt:          input,
		Attachments:     cloneComposerAttachments(m.attachments),
		MentionBindings: m.activeComposerMentionBindings(input),
		MentionCatalog:  m.submissionMentionCatalog(),
		TextElements:    textElements,
	}
	request.ClientID = uuid.NewString()
	request.LiteralInput = literalBangInput(input, shellMode)
	m.attachments = nil
	m.composerMentionBindings = nil
	// Rust #44328: queueing a new prompt clears the previous prompt's pending
	// questions, while local commands preserve them.
	if _, ok := codextui.ParseCommand(input); !ok {
		m.clearAsyncQuestionsForNewPrompt()
	}
	m.queued = append(m.queued, m.newQueuedSubmission(request, parseCommand))
	m.notice = ""
	m.refreshTranscript()
	return nil
}

func (m *Model) steerComposer() bubbletea.Cmd {
	return m.steerComposerWithSource(SubmitSourcePrompt)
}

// steerComposerWithSource steers the running turn and records why the input was
// sent (Rust #60462).
func (m *Model) steerComposerWithSource(source SubmitSource) bubbletea.Cmd {
	if m != nil && m.composerPrefix == composerPrefixShell && m.onUserShellCommand != nil {
		// Rust input_submission.rs runs `!` commands as a user shell submission
		// regardless of the key that would otherwise steer the running turn.
		return m.submitComposerWithSource(source)
	}
	if m == nil || m.onSteerRequest == nil {
		return m.queueComposer(true)
	}
	if m.readOnlyThread {
		return nil
	}
	input := strings.TrimSpace(m.composerText())
	shellMode := m.composerPrefix == composerPrefixShell
	textElements := m.composerTextElementsForPromptValue(m.composer.Value(), input)
	// Rust submits the expanded paste text, not the placeholder: pending_pastes
	// are spliced back in and the surviving element ranges move with them.
	input, textElements = m.expandPendingPastesForSubmission(input, textElements)
	m.resetComposer()
	m.composerElements = nil
	m.resetVimEditHistory()
	m.enterVimInsertAfterSubmission()
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	if input == "" && len(m.attachments) == 0 {
		return nil
	}
	request := SubmitRequest{
		Prompt:          input,
		Attachments:     cloneComposerAttachments(m.attachments),
		MentionBindings: m.activeComposerMentionBindings(input),
		MentionCatalog:  m.submissionMentionCatalog(),
		TextElements:    textElements,
		Source:          source,
		DuringTurn:      true,
	}
	request.LiteralInput = literalBangInput(input, shellMode)
	m.attachments = nil
	m.composerMentionBindings = nil
	m.captureIDEContext(&request)
	clientID := uuid.NewString()
	request.ClientID = clientID
	m.setPendingSteerThread(m.currentThreadID())
	m.pendingSteers = append(m.pendingSteers, pendingSteerSubmission{ID: clientID, Request: cloneSubmitRequest(request), TurnID: strings.TrimSpace(m.currentTurnID)})
	if strings.TrimSpace(request.Prompt) != "" {
		m.inputHistory = append(m.inputHistory, request.Prompt)
		m.inputHistoryElements = append(m.inputHistoryElements, cloneComposerTextElements(request.TextElements))
		m.inputHistoryBash = append(m.inputHistoryBash, strings.HasPrefix(strings.TrimSpace(request.Prompt), "!") && !request.LiteralInput)
	}
	m.resetInputHistoryNavigation()
	m.notice = ""
	m.refreshTranscript()
	return func() bubbletea.Msg {
		return SteerResultMsg{ClientID: clientID, Err: m.onSteerRequest(request, clientID)}
	}
}

func (m *Model) applySteerResult(message SteerResultMsg) {
	if m == nil || message.Err == nil {
		return
	}
	for index := range m.pendingSteers {
		if m.pendingSteers[index].ID != message.ClientID {
			continue
		}
		pending := m.pendingSteers[index]
		m.pendingSteers = append(m.pendingSteers[:index], m.pendingSteers[index+1:]...)
		m.rejectedSteers = append(m.rejectedSteers, queuedSubmission{Request: cloneSubmitRequest(pending.Request), ParseCommand: true})
		m.notice = ""
		m.refreshTranscript()
		return
	}
}

func (m *Model) commitPendingSteers(count int) {
	if m == nil || len(m.pendingSteers) == 0 {
		return
	}
	if count <= 0 || count > len(m.pendingSteers) {
		count = min(max(count, 1), len(m.pendingSteers))
	}
	for _, pending := range m.pendingSteers[:count] {
		display := m.promptWithRequestAttachments(pending.Request)
		promptText, localImages, remoteImages, promptElements := userPromptMessageState(pending.Request)
		m.State.AddUserPromptMessage(display, promptText, localImages, remoteImages, promptElements)
	}
	m.pendingSteers = append([]pendingSteerSubmission(nil), m.pendingSteers[count:]...)
	if len(m.pendingSteers) == 0 {
		// The last receipt releases the queue hold. Submit only after this
		// update finishes, using the same thread and eligibility checks as resume.
		m.resumedQueueThreadID = m.currentThreadID()
	}
	m.refreshTranscript()
}

// setPendingSteerThread materializes the pending steers owned by threadID.
// Rust #42451 preserves each thread's pending steer ids in its ThreadInputState
// snapshot, so switching away must park the current list instead of dropping
// it and switching back must restore it.
func (m *Model) setPendingSteerThread(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if m.pendingSteersThreadID == threadID {
		return
	}
	m.stashPendingSteers()
	if threadID != "" {
		if saved := m.threadPendingSteers[threadID]; len(saved) > 0 {
			m.pendingSteers = saved
			delete(m.threadPendingSteers, threadID)
		}
	}
	m.pendingSteersThreadID = threadID
}

// lateSideTurnCompleted reports an app-server completion for a retained side
// thread while the parent conversation is frontmost. The completion message
// still owns finalizing that side snapshot; applying the event to the visible
// parent would mutate its turn state and footer.
func (m *Model) lateSideTurnCompleted(event protocol.ThreadEvent) bool {
	if m == nil || m.State == nil || m.activeSide == nil || m.activeSide.ShowingSide {
		return false
	}
	if event.Type != "turn.completed" && event.Type != "turn.failed" && event.Type != "error" {
		return false
	}
	sideThreadID := strings.TrimSpace(m.activeSide.SideThreadID)
	if sideThreadID == "" || strings.TrimSpace(event.ThreadID) != sideThreadID {
		return false
	}
	return strings.TrimSpace(m.State.ThreadID) != sideThreadID
}

// switchThreadID changes the displayed thread and swaps its pending steer
// snapshot, so a steer submitted before switching away is restored (with its
// submission id) when the user returns.
func (m *Model) switchThreadID(threadID string) {
	if m == nil || m.State == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	previousThreadID := strings.TrimSpace(m.State.ThreadID)
	m.stashQueuedThreadInput()
	if previousThreadID != "" && previousThreadID != threadID {
		m.stashQuestionStateForCurrentThread()
	}
	m.State.SetThreadID(threadID)
	// Rust #65785: binding updates the view's backend-qualified key without
	// replacing the widget, draft, or history it already holds.
	m.bindThreadView(threadID)
	// Rust StatuslineMetrics::begin_visit: attaching a different thread is a new
	// visit, so the once-per-visit first-prompt counter is re-armed.
	if threadID != "" && threadID != previousThreadID {
		m.statuslineMetrics.BeginVisit()
	}
	m.restoreQueuedThreadInput(threadID)
	m.restoreQuestionStateForThread(threadID)
	m.syncGoalForCurrentThread()
	m.setPendingSteerThread(threadID)
	m.noteThreadBackend(threadID, m.backendID)
	// Rust #58720: selecting a waiting thread replays the approval request that
	// arrived while it was inactive.
	m.openPendingApprovalForThread(threadID)
	// Rust #61486 preserves the archived state across thread selection: a
	// cached archived conversation reopens frozen instead of attaching live.
	if m.agentThreadArchived(threadID) {
		m.setArchivedThread(true)
	} else if m.archivedView() {
		m.setArchivedThread(false)
	}
}

// noteThreadHandoff records the conversation a resume, fork, or agent switch
// left so its late notifications stop painting the replacement. Rust #61216
// drains outgoing thread events before installing the next session; a message
// that was already queued still has to be dropped here, or a stale
// thread/started would switch the view back to the conversation being left.
func (m *Model) noteThreadHandoff(previous string, next string) {
	if m == nil {
		return
	}
	previous = strings.TrimSpace(previous)
	next = strings.TrimSpace(next)
	if previous != "" && previous != next {
		m.outgoingThreadID = previous
		return
	}
	if next != "" && next == m.outgoingThreadID {
		// Refreshing the previously replaced thread in place makes it live
		// again, so events it delivers are no longer late.
		m.outgoingThreadID = ""
	}
}

// dropLateOutgoingEvent reports whether event belongs to the conversation a
// handoff just left. That thread's state is rebuilt from its server snapshot
// when it is attached again, so late notifications are discarded instead of
// being applied to the conversation that replaced it.
func (m *Model) dropLateOutgoingEvent(event protocol.ThreadEvent) bool {
	if m == nil || m.outgoingThreadID == "" {
		return false
	}
	return strings.TrimSpace(event.ThreadID) == m.outgoingThreadID
}

// stashPendingSteers parks the materialized pending steers under the thread
// that owns them without resubmitting them.
func (m *Model) stashPendingSteers() {
	if m == nil {
		return
	}
	threadID := strings.TrimSpace(m.pendingSteersThreadID)
	if threadID == "" {
		threadID = m.currentThreadID()
	}
	if len(m.pendingSteers) > 0 && threadID != "" {
		if m.threadPendingSteers == nil {
			m.threadPendingSteers = map[string][]pendingSteerSubmission{}
		}
		m.threadPendingSteers[threadID] = append(m.threadPendingSteers[threadID], m.pendingSteers...)
	}
	m.pendingSteers = nil
	m.pendingSteersThreadID = ""
}

// dropPendingSteersForThread discards a thread's parked pending steers when the
// thread is archived or removed from the dashboard.
func (m *Model) dropPendingSteersForThread(threadID string) {
	if m == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	delete(m.threadPendingSteers, threadID)
	if strings.TrimSpace(m.pendingSteersThreadID) == threadID {
		m.pendingSteers = nil
		m.pendingSteersThreadID = ""
	}
}

// acknowledgePendingSteerForThread mirrors Rust #42451: a receipt for a thread
// that is not displayed confirms its front pending steer before routing can
// discard the notification. ID-less receipts cannot safely distinguish equal
// pending submissions, so they are left alone.
func (m *Model) acknowledgePendingSteerForThread(threadID string, event protocol.ThreadEvent) {
	if m == nil || event.Type != "item.completed" || event.Item == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || !isUserMessageThreadItem(event.Item) {
		return
	}
	clientID := strings.TrimSpace(event.Item.ClientID)
	if clientID == "" {
		return
	}
	pending := m.threadPendingSteers[threadID]
	if len(pending) == 0 || pending[0].ID != clientID {
		return
	}
	if len(pending) == 1 {
		delete(m.threadPendingSteers, threadID)
		return
	}
	m.threadPendingSteers[threadID] = pending[1:]
}

func isUserMessageThreadItem(item *protocol.ThreadItem) bool {
	return item != nil && (item.Type == "user_message" || item.Type == "userMessage")
}

// pendingSteerMatchesReceipt mirrors Rust #42451's completion matching. A
// receipt that echoes a submission id must match that id; only ID-less receipts
// from older app servers fall back to the wire item id and then to the content
// compare key.
func pendingSteerMatchesReceipt(pending pendingSteerSubmission, item *protocol.ThreadItem) bool {
	if item == nil {
		return false
	}
	if clientID := strings.TrimSpace(item.ClientID); clientID != "" {
		return strings.TrimSpace(pending.ID) == clientID
	}
	if itemID := strings.TrimSpace(item.ID); itemID != "" && strings.TrimSpace(pending.ID) == itemID {
		return true
	}
	return pendingSteerRequestCompareKey(pending.Request) == pendingSteerReceiptCompareKey(item)
}

func pendingSteerRequestCompareKey(request SubmitRequest) chatwidget.PendingSteerCompareKey {
	key := chatwidget.PendingSteerCompareKey{Message: strings.TrimSpace(request.Prompt)}
	for _, attachment := range request.Attachments {
		switch attachment.Kind {
		case bottompane.AttachmentImage, bottompane.AttachmentRemoteImage:
			key.ImageCount++
		}
	}
	return key
}

func pendingSteerReceiptCompareKey(item *protocol.ThreadItem) chatwidget.PendingSteerCompareKey {
	if item == nil {
		return chatwidget.PendingSteerCompareKey{}
	}
	return chatwidget.PendingSteerCompareKey{
		Message:    strings.TrimSpace(item.Text),
		ImageCount: item.ImageCount,
	}
}

func (m *Model) deferPendingSteers() {
	m.deferPendingSteersForTurn("")
}

// deferPendingSteersForTurn returns only the steers admitted to the turn that
// just ended to the retry queue. Steers for another turn, or recovered steers
// waiting for a receipt, stay pending (Rust #68767).
func (m *Model) deferPendingSteersForTurn(turnID string) {
	if m == nil || len(m.pendingSteers) == 0 {
		return
	}
	turnID = strings.TrimSpace(turnID)
	kept := make([]pendingSteerSubmission, 0, len(m.pendingSteers))
	deferred := make([]queuedSubmission, 0, len(m.pendingSteers))
	for _, pending := range m.pendingSteers {
		owner := strings.TrimSpace(pending.TurnID)
		if pending.NeedsConfirmation || (turnID != "" && owner != "" && owner != turnID) {
			kept = append(kept, pending)
			continue
		}
		submission := queuedSubmission{Request: cloneSubmitRequest(pending.Request), ParseCommand: true}
		if owner != "" {
			submission.OwnerTurnID = owner
		}
		deferred = append(deferred, submission)
	}
	m.pendingSteers = kept
	m.rejectedSteers = append(m.rejectedSteers, deferred...)
}

// applyCloudStreamDisconnected holds submissions for the displayed
// conversation while its reply stream is being reopened.
func (m *Model) applyCloudStreamDisconnected(msg CloudStreamDisconnectedMsg) {
	if m == nil {
		return
	}
	threadID := strings.TrimSpace(msg.ThreadID)
	if threadID == "" || threadID != m.currentThreadID() {
		return
	}
	m.cloudStreamDisconnectedThreadID = threadID
	m.notice = "Reconnecting to the Cloud conversation\u2026"
	m.refreshTranscript()
}

// applyCloudStreamReconnected releases the hold and drains one queued prompt
// when the conversation is idle again.
func (m *Model) applyCloudStreamReconnected(msg CloudStreamReconnectedMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	threadID := strings.TrimSpace(msg.ThreadID)
	if threadID == "" || threadID != m.cloudStreamDisconnectedThreadID {
		return nil
	}
	// Rust #63211: reattach the displayed conversation in the background so
	// replies saved while the stream was down appear in the transcript.
	if resync := m.beginCloudConversationResync(threadID); resync != nil {
		return resync
	}
	m.cloudStreamDisconnectedThreadID = ""
	if m.notice == "Reconnecting to the Cloud conversation\u2026" {
		m.notice = ""
	}
	m.refreshTranscript()
	return m.submitNextQueued()
}

// newQueuedSubmission records the turn that owned the input when it was
// queued. Input from an interrupted restored turn stays protected for review.
func (m *Model) newQueuedSubmission(request SubmitRequest, parseCommand bool) queuedSubmission {
	submission := queuedSubmission{
		Request:      cloneSubmitRequest(request),
		ParseCommand: parseCommand,
		Literal:      request.LiteralInput,
	}
	if m != nil {
		submission.OwnerTurnID = strings.TrimSpace(m.currentTurnID)
	}
	return submission
}

// queuedSubmissionNeedsReview reports whether recovered input must wait for the
// user instead of being submitted automatically.
func queuedSubmissionNeedsReview(submission queuedSubmission) bool {
	return submission.ProtectDraftOnRecall
}

// maybeReleasePickerQueue releases a picker queue hold only after the last
// covering modal is gone and no delayed session handoff owns the next view.
func (m *Model) maybeReleasePickerQueue() bubbletea.Cmd {
	if m == nil || !m.pickerQueueHold || m.modal != nil || len(m.modalParents) > 0 ||
		m.pendingBackendSwitch != nil {
		return nil
	}
	m.pickerQueueHold = false
	return m.submitNextQueued()
}

func (m *Model) submitNextQueued() bubbletea.Cmd {
	if m == nil || !m.isIdle() {
		return nil
	}
	// Submitted steers remain uncertain until a matching receipt arrives (#61216).
	if m.readOnlyThread || m.userTurnPendingStart || len(m.pendingSteers) > 0 {
		return nil
	}
	// Rust #68767: input owned by an interrupted restored turn stays in the
	// queue for the user to review before anything else is sent.
	for _, submission := range m.rejectedSteers {
		if queuedSubmissionNeedsReview(submission) {
			return nil
		}
	}
	for _, submission := range m.queued {
		if queuedSubmissionNeedsReview(submission) {
			return nil
		}
	}
	// Rust #55682: a permissions selection holds queued prompts until the
	// settings settle; the turn-completion path must not bypass that hold.
	if m.queueAutoSendSuppressed || m.pickerQueueHold || m.recoveredQueueHold {
		return nil
	}
	var cmd bubbletea.Cmd
	for !m.isUserTurnPendingOrRunning() && !m.pickerQueueHold && !m.recoveredQueueHold && !m.queueAutoSendSuppressed {
		var next queuedSubmission
		if len(m.rejectedSteers) > 0 {
			next = m.rejectedSteers[0]
			m.rejectedSteers = append([]queuedSubmission(nil), m.rejectedSteers[1:]...)
		} else if len(m.queued) > 0 {
			next = m.queued[0]
			copy(m.queued, m.queued[1:])
			m.queued = m.queued[:len(m.queued)-1]
		} else {
			break
		}
		step, stop := m.submitQueuedRequestWithDrain(next)
		if step != nil {
			cmd = bubbletea.Batch(cmd, step)
		}
		if stop {
			break
		}
	}
	return cmd
}

func (m *Model) submitQueuedRequest(next queuedSubmission) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	request := cloneSubmitRequest(next.Request)
	if next.Literal {
		request.LiteralInput = true
	}
	return m.submitRequest(request, next.ParseCommand)
}

// submitQueuedRequestWithDrain dispatches one queued item and mirrors Rust
// #70205's drain rules: commands that start a turn or open a picker stop the
// drain, while lightweight commands reveal the next queued item (for example a
// bare /plan then a follow-up prompt).
func (m *Model) submitQueuedRequestWithDrain(next queuedSubmission) (bubbletea.Cmd, bool) {
	if m == nil {
		return nil, true
	}
	request := cloneSubmitRequest(next.Request)
	if next.Literal {
		request.LiteralInput = true
	}
	invocation, parsed := codextui.ParseCommand(strings.TrimSpace(request.Prompt))
	command := codextui.CommandUnknown
	if parsed && next.ParseCommand && len(request.Attachments) == 0 && slashInvocationDispatchable(invocation) {
		command = invocation.Command
	}
	prompt := strings.TrimSpace(request.Prompt)
	// Per Rust #70205 queued_command_drain_result, a session switch must hand off
	// rather than let the next queued input run on the source chat. The caller
	// holds the remaining queue; the switch does not start a new turn.
	sessionSwitch := command.SwitchesSession()
	if sessionSwitch && (len(m.queued) > 0 || len(m.rejectedSteers) > 0) {
		m.pickerQueueHold = true
	}
	cmd := m.submitRequest(request, next.ParseCommand)
	if !parsed || !next.ParseCommand || len(request.Attachments) > 0 || command == codextui.CommandUnknown || strings.TrimSpace(request.Prompt) == "" {
		return cmd, m.isUserTurnPendingOrRunning() || m.modal != nil || m.pickerQueueHold
	}

	if command == codextui.CommandPlan {
		planAvailable := m.State != nil && features.Enabled(m.featureSettings, "collaboration_modes") && m.planModeAvailable()
		if !planAvailable {
			// Rust #70205: a rejected /plan is restored verbatim, and the later
			// queued prompt stays paused until the user resubmits the draft.
			m.restorePlanCommandToComposer(prompt)
			if len(m.queued) > 0 || len(m.rejectedSteers) > 0 {
				m.recoveredQueueHold = true
			}
		}
	}
	if command == codextui.CommandReview && m.modal != nil {
		m.holdQueueForPicker()
		return cmd, true
	}
	if command == codextui.CommandReview || sessionSwitch {
		return cmd, true
	}
	if m.isUserTurnPendingOrRunning() || m.modal != nil {
		return cmd, true
	}
	if m.queueDrainContinueExact(command) {
		return cmd, false
	}
	return cmd, true
}

// queueDrainContinueExact mirrors the Continue arms of Rust
// queued_command_drain_result (#70205). Commands not listed stop the drain.
func (m *Model) queueDrainContinueExact(command codextui.Command) bool {
	switch command {
	case codextui.CommandIde,
		codextui.CommandStatus,
		codextui.CommandDaemon,
		codextui.CommandPwd,
		codextui.CommandUsage,
		codextui.CommandDebugConfig,
		codextui.CommandPs,
		codextui.CommandStop,
		codextui.CommandMemoryDrop,
		codextui.CommandMemoryUpdate,
		codextui.CommandMcp,
		codextui.CommandApps,
		codextui.CommandPlugins,
		codextui.CommandRollout,
		codextui.CommandCopy,
		codextui.CommandRaw,
		codextui.CommandVim,
		codextui.CommandDiff,
		codextui.CommandApp,
		codextui.CommandRename,
		codextui.CommandVoice,
		codextui.CommandRecap,
		codextui.CommandTestApproval:
		if m.isUserTurnPendingOrRunning() || m.modal != nil {
			return false
		}
		return true
	case codextui.CommandCd:
		// Go currently keeps /cd disabled during task and has no interactive
		// thread working-directory change here; when it runs without a modal it
		// behaves like Rust's Continue for an unbound thread.
		return !m.isUserTurnPendingOrRunning() && m.modal == nil && strings.TrimSpace(m.currentThreadID()) == ""
	case codextui.CommandWorktree:
		return !m.isUserTurnPendingOrRunning() && m.modal == nil
	case codextui.CommandPlan:
		// Rust #70205: once /plan has switched the active mode to Plan, later
		// queued follow-ups continue (for example bare /plan then the prompt).
		return m.State != nil && m.State.PlanMode && !m.isUserTurnPendingOrRunning() && m.modal == nil
	}
	return false
}

func (m *Model) applyMCPStartupUpdate(message MCPStartupUpdateMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	status := message.Status
	if status.Kind == chatwidget.McpStartupFailed && status.Error == "" {
		status.Error = "MCP client for `" + message.Name + "` failed to start"
	}
	if status.Kind == chatwidget.McpStartupReady {
		// Rust ChatWidget::server_ready wakes a statusline provider lookup that
		// started before its MCP server finished connecting.
		m.statuslineProviderServerReady(message.Name)
	}
	result := m.mcpStartup.Update(message.Name, status)
	if result.StandaloneDiagnostic {
		m.applyMCPStartupStandaloneDiagnostic(message.Name, status, result)
		m.refreshTranscript()
		return nil
	}
	m.applyMCPStartupWarnings(message.Name, status, result)
	if result.Finished {
		m.mcpStartupActive = false
		m.mcpStartupHeader = ""
	} else if result.Active {
		m.mcpStartupActive = true
		if strings.TrimSpace(result.Header) != "" {
			m.mcpStartupHeader = result.Header
		}
	}
	m.syncTaskRunningTimer()
	m.refreshTranscript()
	if result.Finished {
		return m.submitNextQueued()
	}
	return nil
}

func (m *Model) finishMCPStartupAfterLag() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	result := m.mcpStartup.FinishAfterLag()
	m.applyMCPStartupWarnings("", chatwidget.McpStartupStatus{}, result)
	if result.Finished {
		m.mcpStartupActive = false
		m.mcpStartupHeader = ""
	}
	m.syncTaskRunningTimer()
	m.refreshTranscript()
	if result.Finished {
		return m.submitNextQueued()
	}
	return nil
}

// startupSkillsCmd mirrors Rust's App::refresh_startup_skills: the initial
// skills refresh runs without delaying the first frame and its result feeds the
// inventory and the invalid SKILL.md warnings.
func (m *Model) startupSkillsCmd() bubbletea.Cmd {
	if m == nil || m.onReadSkills == nil {
		return nil
	}
	reader := m.onReadSkills
	cwd := strings.TrimSpace(m.sessionCWD)
	scope := m.skillsCatalogScope()
	generation := m.skillsInventoryGeneration
	return func() bubbletea.Msg {
		response, err := reader(cwd, false)
		return StartupSkillsListMsg{CWD: cwd, Scope: scope, Generation: generation, Response: response, Err: err}
	}
}

// applyStartupSkillsList mirrors Rust's handle_skills_list_result for the
// startup refresh: the inventory is updated, the newly active invalid
// SKILL.md diagnostics coalesce into the startup warnings entry (without the
// summary line, since the per-file diagnostics already name every skill) while
// the startup window is open, and the window closes afterwards.
func (m *Model) applyStartupSkillsList(message StartupSkillsListMsg) {
	if m == nil {
		return
	}
	if !m.skillsResultMatchesScope(message.Scope, message.Generation) {
		return
	}
	if m.skillLoadWarningsComplete {
		// Rust #65599: a newer refresh can finish before the single background
		// startup request, and that refresh already populated the list.
		return
	}
	cwd := strings.TrimSpace(message.CWD)
	if sessionCWD := strings.TrimSpace(m.sessionCWD); cwd != "" && sessionCWD != "" && cwd != sessionCWD {
		// Rust: a startup result for a different cwd only closes the window.
		m.skillLoadWarningsComplete = true
		return
	}
	if message.Err != nil {
		m.applyHistoryCell(historycell.NewErrorEvent("failed to load skills on startup: " + strings.TrimSpace(message.Err.Error())))
		m.skillLoadWarningsComplete = true
		return
	}
	response := message.Response
	scope := strings.TrimSpace(message.Scope)
	if scope == "" {
		scope = m.skillsCatalogScope()
	}
	m.installSkillsCatalog(scope, cwd, response)
	m.skillsInventoryErr = ""
	m.skillsInventoryLoading = false
	m.applySkillLoadWarnings(cwd, response)
	m.skillLoadWarningsComplete = true
}

// applySkillLoadWarnings mirrors Rust's handle_skills_list_response: the newly
// active invalid SKILL.md diagnostics coalesce into the startup warnings entry
// (without the summary line, since the per-file diagnostics already name every
// affected skill) while the startup window is open, and otherwise take the
// ordinary warning path.
func (m *Model) applySkillLoadWarnings(cwd string, response appserver.SkillsListResponse) {
	if m == nil {
		return
	}
	if m.skillLoadWarnings == nil {
		m.skillLoadWarnings = chatwidget.NewSkillLoadWarningState()
	}
	active := m.skillLoadWarnings.NewlyActiveErrors(chatwidget.SkillErrorsForCWD(response, cwd))
	warnings := chatwidget.SkillLoadWarningMessages(active)
	if m.skillLoadWarningsComplete {
		for _, warning := range warnings {
			m.applyWarningMessage(warning)
		}
		return
	}
	m.skillLoadWarningsComplete = true
	if len(warnings) > 1 {
		m.mergeStartupWarnings(historycell.NewStartupWarnings(warnings[1:]))
	}
}

// applyStartupConfigWarning mirrors Rust's chatwidget handling of
// ServerNotification::ConfigWarning: before the startup window closes the
// warning joins the coalesced startup entry and is remembered so a later
// duplicate stays suppressed; afterwards it uses the normal warning path.
func (m *Model) applyStartupConfigWarning(message string) {
	if m == nil {
		return
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	if m.startupWarningsComplete {
		m.applyWarningMessage(message)
		return
	}
	if !m.warningDisplay.ShouldDisplay(message) {
		return
	}
	m.warningDisplay.MarkStartupConfigWarning(message)
	m.mergeStartupWarnings(historycell.NewStartupWarnings([]string{message}))
}

// applyMCPStartupStandaloneDiagnostic renders a terminal outcome that arrived
// while no startup round was active (Rust #60280): the failure or cancellation
// is surfaced with its round summary, and the composer state is left alone.
func (m *Model) applyMCPStartupStandaloneDiagnostic(name string, status chatwidget.McpStartupStatus, result chatwidget.McpStartupUpdateResult) {
	if m == nil || len(result.Warnings) == 0 {
		return
	}
	if status.Kind == chatwidget.McpStartupFailed {
		m.mergeStartupWarnings(historycell.NewMCPStartupWarnings([]string{status.Error}, []string{name}, status.FailureReason))
	}
	m.applyMCPStartupWarnings("", chatwidget.McpStartupStatus{}, chatwidget.McpStartupUpdateResult{
		Finished:  true,
		Warnings:  result.Warnings,
		Failed:    result.Failed,
		Cancelled: result.Cancelled,
	})
}

// applyMCPStartupWarnings mirrors Rust's ChatWidget::add_mcp_startup_warning
// (#46751): MCP diagnostics always join the retained startup-warnings entry (with
// the failed servers and their sign-in subset) instead of adding warning rows to
// the live conversation, including the ones that arrive after the startup window
// closed. The startup window still governs the ordinary warning and
// config-warning paths.
func (m *Model) applyMCPStartupWarnings(name string, status chatwidget.McpStartupStatus, result chatwidget.McpStartupUpdateResult) {
	if m == nil || len(result.Warnings) == 0 {
		return
	}
	if result.Finished {
		if len(result.Cancelled) > 0 {
			m.mergeStartupWarnings(historycell.NewMCPStartupWarnings(
				[]string{chatwidget.MCPStartupInterruptedMessage(result.Cancelled)},
				result.Cancelled,
				"",
			))
		}
		if len(result.Failed) > 0 {
			m.mergeStartupWarnings(historycell.NewMCPStartupWarnings(
				[]string{chatwidget.MCPStartupIncompleteMessage(result.Failed)},
				result.Failed,
				"",
			))
		}
		return
	}
	if status.Kind == chatwidget.McpStartupFailed {
		// A promoted buffered round can surface several failures at once; keep
		// one entry per failed server and merge them into the same cell.
		m.mergeStartupWarnings(historycell.NewMCPStartupWarnings(result.Warnings, []string{name}, status.FailureReason))
	}
}

func (m *Model) isTaskRunning() bool {
	return m != nil && ((m.State != nil && strings.EqualFold(strings.TrimSpace(m.State.Status), "running")) || m.mcpStartupActive)
}

// isAgentTurnRunning reports a turn whose start receipt has arrived. A queued
// submission and MCP startup are task activity but cannot own a running turn.
func (m *Model) isAgentTurnRunning() bool {
	return m != nil && m.State != nil &&
		strings.EqualFold(strings.TrimSpace(m.State.Status), "running") &&
		!m.userTurnPendingStart
}

// embeddedRunner reports whether turns run in-process, where a failure also
// arrives as TurnCompletedMsg.Err. Local-daemon and remote sessions only emit
// app-server thread events.
func (m *Model) embeddedRunner() bool {
	return m != nil && m.localSession && !m.localDaemonSession && !m.remoteAppServer
}

func (m *Model) isUserTurnPendingOrRunning() bool {
	if m == nil || m.State == nil {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(m.State.Status))
	if status == "running" || m.reviewState.IsReviewMode || m.userTurnPendingStart {
		return true
	}
	if status != "pending" {
		return false
	}
	// Rust considers a pending start active while the composer/receipt path
	// owns it; a locally pending turn with no submit hook has already left to
	// the host, so input history and navigation behave as idle.
	return m.onSubmit != nil || m.onSubmitRequest != nil
}

func (m *Model) isIdle() bool {
	return m != nil && m.State != nil && strings.EqualFold(strings.TrimSpace(m.State.Status), "idle") && !m.reviewState.IsReviewMode
}

func (m *Model) setStatus(status string) {
	if m == nil || m.State == nil {
		return
	}
	if strings.EqualFold(strings.TrimSpace(status), "running") {
		m.clearPromptSuggestion()
	}
	m.State.SetStatus(status)
	m.syncTaskRunningTimer()
}

// resetTaskTimerFromReplayedStart mirrors Rust ChatWidget::on_replayed_task_started
// (#54047, chatwidget/turn_runtime.rs:114-124): a replayed in-progress turn
// keeps the time it has already spent, so the status timer is moved back to the
// turn's `started_at`. A missing timestamp keeps the zero-time fallback and a
// future timestamp clamps to zero elapsed time (Rust's saturating_sub).
func (m *Model) resetTaskTimerFromReplayedStart(startedAtMS *int64) {
	if m == nil || startedAtMS == nil || *startedAtMS <= 0 {
		return
	}
	now := m.currentTime()
	started := time.UnixMilli(*startedAtMS)
	if started.After(now) {
		started = now
	}
	m.taskStartedAt = started
	m.statusTimer.ResetAt(now.Sub(started), now)
}

func (m *Model) syncTaskRunningTimer() {
	if m == nil {
		return
	}
	if m.isTaskRunning() {
		if m.taskStartedAt.IsZero() {
			now := m.currentTime()
			m.taskStartedAt = now
			// A fresh turn starts with the working row visible (Rust
			// set_task_running(true) creates the indicator).
			m.statusIndicatorHidden = false
			// A new turn resets elapsed time but keeps an outstanding modal's
			// pause state (Rust #41913).
			m.statusTimer.ResetAt(0, now)
		}
		// Rust #43921: a fresh StatusIndicatorWidget starts the shimmer phase
		// when the turn begins.
		if m.workingHeaderStartedAt.IsZero() {
			m.workingHeaderStartedAt = m.currentTime()
		}
		return
	}
	m.taskStartedAt = time.Time{}
	m.workingHeaderStartedAt = time.Time{}
	m.statusIndicatorHidden = false
}

// syncStatusTimerPause keeps modal wait time out of the status clock. Called
// when a modal opens/closes and on every draw so direct modal transitions are
// covered.
func (m *Model) syncStatusTimerPause(now time.Time) {
	if m == nil {
		return
	}
	if m.modal != nil {
		m.statusTimer.PauseAt(now)
		return
	}
	m.statusTimer.ResumeAt(now)
}

// ensureStatusIndicator mirrors Rust BottomPane::ensure_status_indicator: a
// running tool or command re-shows the inline working row that a streamed
// assistant message hid.
func (m *Model) ensureStatusIndicator() {
	if m == nil || !m.isTaskRunning() {
		return
	}
	m.statusIndicatorHidden = false
}

// hideStatusIndicator mirrors Rust BottomPane::hide_status_indicator: the
// streamed assistant tail replaces the working row while it owns the surface.
func (m *Model) hideStatusIndicator() {
	if m == nil {
		return
	}
	m.statusIndicatorHidden = true
}

// unifiedExecStatusInlineMessage mirrors Rust's unified_exec_footer summary
// text (bottom_pane/unified_exec_footer.rs): the single-line status row reuses
// the same copy as the dedicated footer.
func (m *Model) unifiedExecStatusInlineMessage() string {
	if m == nil {
		return ""
	}
	count := len(m.commandLifecycle.UnifiedExecProcesses)
	if count == 0 {
		return ""
	}
	plural := ""
	if count != 1 {
		plural = "s"
	}
	return fmt.Sprintf("%d background terminal%s running \u00b7 /ps to view \u00b7 /stop to close", count, plural)
}

func (m *Model) renderWorkingIndicator() string {
	if m == nil || !m.statusRowVisible() {
		return ""
	}
	now := m.currentTime()
	if m.taskStartedAt.IsZero() {
		m.taskStartedAt = now
	}
	if m.workingHeaderStartedAt.IsZero() {
		m.workingHeaderStartedAt = m.taskStartedAt
	}
	// Keep the independent clock aligned when a caller seeds taskStartedAt
	// directly (replay and tests) without going through syncTaskRunningTimer.
	if m.statusTimer.LastResumeAt.IsZero() ||
		(m.statusTimer.ElapsedRunning == 0 && !m.statusTimer.Paused &&
			m.statusTimer.LastResumeAt.After(m.taskStartedAt)) {
		m.statusTimer.ResetAt(0, m.taskStartedAt)
	}
	// Rust StatusIndicatorWidget::lines keeps every owner on one line: the
	// activity marker, the header, the elapsed/interrupt segment, optional
	// inline context, and hook activity. statusIndicatorState applies the owner
	// precedence (compaction, guardian review, safety recourse, unified-exec
	// wait, MCP startup, then the streaming reasoning summary).
	state := m.statusIndicatorState()
	indicator := codextui.NewStatusIndicator(now)
	indicator.Header = state.Header
	indicator.Details = state.Details
	if state.DetailsMaxLines > 0 {
		indicator.DetailsMaxLines = state.DetailsMaxLines
	}
	indicator.PausedElapsed = m.statusTimer.ElapsedAt(now)
	indicator.Paused = true
	indicator.InterruptHint = m.interruptHintBinding()
	indicator.SetInterruptHintVisible(indicator.InterruptHint != "")
	// Rust BottomPane::sync_status_inline_message feeds the shared
	// UnifiedExecFooter::summary_text into the status row, so background
	// terminals stay visible while the command runs.
	indicator.InlineMessage = m.unifiedExecStatusInlineMessage()
	width := m.width
	if width > 2 {
		width -= 2
	}
	lines := indicator.Render(width, now)
	lines = m.appendHookStatusToRow(lines, width, now)
	// Rust #48352: a random tip appears beneath the working status once the turn
	// has run for the working delay; exposure is counted only once it rendered.
	if m.turnTipsAllowed() {
		if tip, ok := m.turnTips.workingTip(width, now, m.keymapConfig, m.activeTUITheme(), m.sessionCWD); ok {
			lines = append(lines, "  \u2514 "+tip)
			m.turnTips.acknowledge(turnTipSurfaceWorking)
		}
	}
	header := strings.TrimSpace(indicator.Header)
	// Rust status_indicator_widget.rs prefixes the row with activity_indicator:
	// the progress effect blinks/shimmer the bullet and reduced motion shows no
	// marker at all (ReducedMotionIndicator::Hidden).
	prefix := ""
	if glyph, ok := m.activityIndicatorGlyph(now, m.statusIndicatorStartTime()); ok {
		prefix = glyph + " "
	}
	lines[0] = prefix + lines[0]
	lines[0] = fitTerminalLine(lines[0], m.width)
	if !m.mcpStartupActive {
		plainPrefix := prefix + header
		if strings.HasPrefix(lines[0], plainPrefix) {
			lines[0] = prefix + m.renderWorkingHeader(header) + strings.TrimPrefix(lines[0], plainPrefix)
		}
	}
	return strings.Join(lines, "\n")
}

// progressEffectsEnabled mirrors Rust's progress-animation gate
// (`animations && effects.progress`, e.g. chatwidget/tool_lifecycle.rs and
// command_lifecycle.rs) for the activity and exec-cell spinners.
func (m *Model) progressEffectsEnabled() bool {
	if m == nil {
		return false
	}
	return m.animationsEnabled && m.effects.Progress
}

// statusIndicatorStartTime mirrors Rust StatusIndicator::lines passing
// `Some(self.timer.last_resume_at)` to the activity indicator so a resume
// restarts the blink phase.
func (m *Model) statusIndicatorStartTime() *time.Time {
	if m == nil {
		return nil
	}
	started := m.statusTimer.LastResumeAt
	if started.IsZero() {
		return nil
	}
	return &started
}

// activityIndicatorGlyph mirrors Rust motion::activity_indicator with the
// caller's reduced-motion fallback. The status row hides the marker entirely in
// reduced motion; exec cells keep the static bullet.
func (m *Model) activityIndicatorGlyph(now time.Time, startTime *time.Time) (string, bool) {
	if m == nil {
		return "", false
	}
	mode := codextui.MotionModeFromAnimationsEnabled(m.progressEffectsEnabled())
	trueColor := codextui.DetectStdoutColorLevel() == codextui.ColorTrue
	return codextui.ActivityIndicatorStyled(startTime, mode, codextui.ReducedMotionHidden, trueColor, now)
}

func (m *Model) renderWorkingHeader(header string) string {
	if m == nil || strings.TrimSpace(header) == "" {
		return ""
	}
	// Rust's status shimmer is `animations && effects.shimmer`
	// (owned_transcript.rs); progress and shimmer obey the master switch
	// independently.
	motion := codextui.MotionModeFromAnimationsEnabled(m.animationsEnabled && m.effects.Shimmer)
	var elapsed time.Duration
	if !m.workingHeaderStartedAt.IsZero() {
		elapsed = m.currentTime().Sub(m.workingHeaderStartedAt)
	}
	spans := codextui.SummaryShimmer(header, elapsed, motion)
	reset := "\x1b[0m"
	dim := "\x1b[2m"
	if m.Styles.ExecCell.Reset != "" {
		reset = m.Styles.ExecCell.Reset
	}
	if m.Styles.Chat.DimText != "" {
		dim = m.Styles.Chat.DimText
	}
	var out strings.Builder
	for _, span := range spans {
		switch span.Style {
		case codextui.SummaryShimmerDim:
			out.WriteString(dim)
			out.WriteString(span.Text)
			out.WriteString(reset)
		case codextui.SummaryShimmerColor:
			out.WriteString(summaryShimmerForeground(span.Foreground))
			out.WriteString(span.Text)
			out.WriteString(reset)
		default:
			out.WriteString(span.Text)
		}
	}
	return out.String()
}

// summaryShimmerForeground emits a truecolor foreground escape for a shimmer
// band grapheme.
func summaryShimmerForeground(color codextui.RGB) string {
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", color.R, color.G, color.B)
}

func (m *Model) interruptHintBinding() string {
	if m == nil {
		return ""
	}
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, "chat", "interrupt_turn")
	if len(bindings) == 0 {
		return ""
	}
	return strings.TrimSpace(bindings[0])
}

func (m *Model) markThreadStarted(threadID string) {
	if m == nil {
		return
	}
	delete(m.agentsOverviewRemoved, strings.TrimSpace(threadID))
	m.Transcript.markThreadStarted(threadID)
}

func (m *Model) markThreadCompleted(threadID string) {
	if m == nil {
		return
	}
	m.Transcript.markThreadCompleted(threadID)
}

func (m *Model) clearCurrentThreadAfterFailure(message string) {
	if m == nil || m.State == nil {
		return
	}
	before := strings.TrimSpace(m.State.ThreadID)
	m.Transcript.clearCurrentThreadAfterFailure(m.State, message)
	if before != "" && strings.TrimSpace(m.State.ThreadID) == "" {
		m.bindThreadView("")
	}
}

func (m *Model) addErrorHistoryMessage(message string) {
	if m == nil || m.State == nil {
		return
	}
	m.dismissWelcomeBlossom()
	m.Transcript.addErrorHistoryMessage(m.State, message, m.width)
}

func (m *Model) addTurnErrorHistoryMessage(message string) {
	if m == nil || m.State == nil {
		return
	}
	m.Transcript.addTurnErrorHistoryMessage(m.State, message, m.width)
}

// jumpTranscriptToLatest returns the transcript to follow mode so freshly
// appended guidance is visible (Rust #63419 transcript_view.jump_to_latest).
func (m *Model) jumpTranscriptToLatest() {
	if m == nil {
		return
	}
	m.ThreadViews.jumpToLatest()
}

func (m *Model) addInfoHistoryMessage(message string) {
	if m == nil || m.State == nil {
		return
	}
	m.Transcript.addInfoHistoryMessage(m.State, message, m.width)
}

// addCommandFeedbackError mirrors Rust ChatWidget::add_command_feedback(Err):
// during a turn, feedback must not commit a history cell into the live stream,
// so it surfaces as a footer notice without interrupting the stream. Idle
// errors keep the normal history insertion.
func (m *Model) addCommandFeedbackError(message string) {
	if m == nil || m.State == nil {
		return
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	if m.isUserTurnPendingOrRunning() {
		m.notice = message
		m.refreshTranscript()
		return
	}
	m.addErrorHistoryMessage(message)
	m.refreshTranscript()
}

func (m *Model) applyAuthRecoveryMessage(msg AuthRecoveryMsg) {
	if m == nil || m.State == nil || strings.TrimSpace(msg.Message) == "" {
		return
	}
	if msg.Completed {
		m.addHistoryCell(historycell.NewPlainHistoryCell([]string{"✓ " + strings.TrimSpace(msg.Message)}))
		return
	}
	m.addInfoHistoryMessage(msg.Message)
}

func (m *Model) shouldSubmitOnTab() bool {
	if m == nil {
		return false
	}
	input := strings.TrimSpace(m.composerText())
	if input == "" && len(m.attachments) == 0 {
		return false
	}
	// Rust #58412 gates Tab submission on shell mode, not on the visible text, so
	// an ordinary message starting with an exposed `!` still submits.
	return !m.isBangShellCommand()
}

// captureTurnElapsed records the pause-aware turn clock before the completion
// notification marks the turn idle and clears taskStartedAt. TurnCompletedMsg
// arrives afterwards; Rust's footer still reports "Worked for …" because its
// completion handler owns both steps.
func (m *Model) captureTurnElapsed() {
	if m == nil || m.taskStartedAt.IsZero() {
		return
	}
	elapsed := m.statusTimer.ElapsedAt(m.currentTime())
	if elapsed <= 0 {
		return
	}
	value := int64(elapsed.Seconds())
	m.lastTurnElapsedSeconds = &value
}

func (m *Model) applyTurnCompleted(message TurnCompletedMsg) bubbletea.Cmd {
	// Rust #67313 on_task_complete: the finished turn no longer owns persistent
	// status or a sleeping item. Clear both before any error/failure return so
	// terminal outcomes cannot leave the footer stuck in a running state.
	m.persistentTurn = false
	m.sleepItemID = ""
	m.Transcript.finishAssistantStream()
	if message.Err != nil || message.Failed {
		m.flushGeneratedImages(m.currentTurnID)
	}
	questionDrafts := m.takeQuestionDrafts()
	m.clearSafetyBuffering()
	// Rust on_task_complete clears the pending start flag (turn_runtime.rs:199).
	m.userTurnPendingStart = false
	m.flushComputerActivityGroup()
	m.flushActiveExecCell()
	m.deferPendingSteersForTurn(m.currentTurnID)
	if message.Err != nil {
		// Rust #54114: a live failure is a terminal result, not idle.
		m.programStatusAfterTurn = codextui.ProgramStatus{State: codextui.ProgramStatusError}
		m.setStatus("error")
		m.finishUnifiedExecWaitStreak()
		m.resetReasoningSummaryHeader()
		errorMessage := message.Err.Error()
		if chatwidget.IsMisalignmentPolicyViolationMessage(errorMessage) {
			return m.applyMisalignmentPolicyViolation(errorMessage)
		}
		// Rust #57363: a pending safety block owns its terminal error and renders
		// the turn-scoped explanation with safer rewrites instead.
		if m.renderSafetyRecourseFailure(errorMessage, "") {
			m.flushDeferredSubAgentActivity()
			m.appendQuestionDrafts(questionDrafts)
			return m.refreshThreadUsageAfterTurn()
		}
		m.clearSafetyRecourse()
		m.markActiveToolCallsFailed(errorMessage)
		// Rust safety_recourse::render_failure -> handle_non_retry_error: a bio
		// block without an explanation still renders the access block cell.
		if chatwidget.IsBioPolicyError(errorMessage) {
			m.applyHistoryCell(historycell.NewSafetyAccessBlockEvent())
			m.flushDeferredSubAgentActivity()
			m.refreshTranscript()
			m.appendQuestionDrafts(questionDrafts)
			return m.refreshThreadUsageAfterTurn()
		}
		m.clearCurrentThreadAfterFailure(errorMessage)
		m.addTurnErrorHistoryMessage(errorMessage)
		// Rust retains terminal turn failures in transcript history only. The
		// composer footer must not repeat the same error as a transient notice.
		m.notice = ""
		m.flushDeferredSubAgentActivity()
		m.refreshTranscript()
		m.appendQuestionDrafts(questionDrafts)
		return m.refreshThreadUsageAfterTurn()
	}
	if message.Failed {
		// Rust TurnStatus::Failed: the error notification already rendered the
		// cell and set the status; finalize without a completion footer.
		if m.State != nil {
			if strings.TrimSpace(message.ThreadID) != "" {
				m.switchThreadID(message.ThreadID)
			}
			m.markThreadCompleted(m.State.ThreadID)
		}
		m.flushDeferredSubAgentActivity()
		m.setStatus("error")
		m.refreshTranscript()
		m.appendQuestionDrafts(questionDrafts)
		return m.refreshThreadUsageAfterTurn()
	}
	if strings.TrimSpace(message.ThreadID) != "" {
		m.switchThreadID(message.ThreadID)
		m.markThreadCompleted(message.ThreadID)
	} else if m.State != nil {
		m.markThreadCompleted(m.State.ThreadID)
	}
	if strings.TrimSpace(message.AssistantMessage) != "" {
		m.mergeAssistantFinal(message.AssistantMessage)
	}
	m.flushGeneratedImages(m.currentTurnID)
	m.flushDeferredSubAgentActivity()
	// The turn ended without the deferred policy error, so no recourse applies.
	m.clearSafetyRecourse()
	// Rust #43558: a successful turn shows its completion metadata after the
	// final answer, including plain conversational answers.
	var elapsedSeconds *int64
	if message.DurationMS != nil && *message.DurationMS >= 0 {
		value := *message.DurationMS / 1000
		elapsedSeconds = &value
	} else if m.lastTurnElapsedSeconds != nil {
		value := *m.lastTurnElapsedSeconds
		elapsedSeconds = &value
	} else if !m.taskStartedAt.IsZero() {
		// Rust #41913: a completion without a protocol duration falls back to
		// the independent, pause-aware status clock.
		elapsed := m.statusTimer.ElapsedAt(m.currentTime())
		if elapsed > 0 {
			value := int64(elapsed.Seconds())
			elapsedSeconds = &value
		}
	}
	m.flushDeferredRecapFeedback()
	turnID := strings.TrimSpace(firstNonEmpty(message.TurnID, m.currentTurnID))
	m.turnCompletedBoundary(turnID, elapsedSeconds, m.currentTime())
	// Rust #54114: a live completion is reported as done until acknowledged.
	m.programStatusAfterTurn = codextui.ProgramStatus{State: codextui.ProgramStatusDone}
	m.setStatus("idle")
	m.Transcript.lastTurnError = ""
	m.notice = ""
	m.refreshTranscript()
	m.appendQuestionDrafts(questionDrafts)
	planPrompt := m.maybeOpenPlanImplementationPrompt()
	m.sawProposedPlanThisTurn = false
	if len(m.queued) > 0 || len(m.rejectedSteers) > 0 {
		return nil
	}
	// Rust's goal runtime continues an active goal whenever the thread is
	// idle. Refresh the persisted goal first so the model's update_goal
	// completion/block decisions during the turn are honored instead of
	// looping on a stale in-memory status.
	if m.goalBelongsToCurrentThread(m.currentGoal) && m.currentGoal.Status == appserver.GoalActive &&
		m.onGoalContinuation != nil && m.onReadGoal != nil {
		return m.readGoalForAction(goalActionRefresh, m.goalThreadID(), "")
	}
	response := message.AssistantMessage
	if strings.TrimSpace(response) == "" {
		response = m.lastAssistantNotificationResponse()
	}
	return bubbletea.Batch(planPrompt, m.queueNotification(chatwidget.AgentTurnCompleteNotification(response)), m.refreshThreadUsageAfterTurn())
}

func (m *Model) applyTurnInterrupted(message TurnInterruptedMsg) {
	if m != nil {
		m.flushGeneratedImages(m.currentTurnID)
	}
	if m == nil {
		return
	}
	m.Transcript.finishAssistantStream()
	questionDrafts := m.takeQuestionDrafts()
	m.clearSafetyBuffering()
	// Rust #67313 finish clears the persistent marker and sleeping item before
	// the interrupted turn yields back to idle, including when no task is active.
	m.persistentTurn = false
	m.sleepItemID = ""
	// Rust finalizes the pending start alongside the interrupted turn
	// (turn_runtime.rs:372).
	m.userTurnPendingStart = false
	if !m.isTaskRunning() {
		m.flushDeferredSubAgentActivity()
		return
	}
	m.flushComputerActivityGroup()
	m.markActiveExecCellDeclined()
	m.rerenderActiveExecCell()
	m.flushActiveExecCell()
	retryRequested := m.steerInterruptThreadID != "" && m.steerInterruptThreadID == m.currentThreadID() &&
		m.steerInterruptTurnID == firstNonEmpty(message.TurnID, m.currentTurnID)
	m.steerInterruptThreadID, m.steerInterruptTurnID = "", ""
	previousRejected := len(m.rejectedSteers)
	m.deferPendingSteersForTurn(m.currentTurnID)
	// Rust #54114: cancellation is idle, not a failed task.
	m.programStatusAfterTurn = codextui.ProgramStatus{}
	m.setStatus("idle")
	m.flushDeferredRecapFeedback()
	text := "Interrupted current turn."
	if message.Err != nil {
		text = "Interrupted current turn: " + message.Err.Error()
	}
	// The transcript history cell is the user-visible interruption result.
	// Keep the diagnostic text for unfinished tool/activity state, but do not
	// duplicate it as a transient footer notice after the composer is restored.
	m.notice = ""
	m.markActiveToolCallsFailed(text)
	m.clearCurrentThreadAfterFailure(text)
	// Rust #48830 (1cc7e23612) input_restore.rs::on_interrupted_turn: the
	// interrupted turn is recorded as a short, neutral notice - a plain
	// history line whose "■" marker is part of the literal text, ending in
	// the feedback command. Upstream dropped both the removed
	// "tell the model what to do differently" wording and the
	// `interrupted_turn_message` helper. Mirrors the Rust assertion in
	// chatwidget/tests/review_mode.rs::interrupted_turn_error_message_snapshot.
	interruptNotice := chatwidget.ConversationInterruptedNotice
	if retryRequested && !m.readOnlyThread && m.cloudStreamDisconnectedThreadID != m.currentThreadID() {
		if len(m.rejectedSteers) > previousRejected {
			interruptNotice = chatwidget.SteerRetryInterruptNotice
		} else {
			interruptNotice = chatwidget.AcknowledgedSteerInterruptNotice(len(m.pendingSteers)+len(m.rejectedSteers)+len(m.queued) > 0)
		}
	}
	m.applyHistoryCell(historycell.NewPlainHistoryCell([]string{"\x1b[2m" + interruptNotice + "\x1b[0m"}))
	m.flushDeferredSubAgentActivity()
	m.refreshTranscript()
	m.appendQuestionDrafts(questionDrafts)
}

// applyApprovalDecision replaces the exact pending command activity with the
// decision cell Rust renders from ReviewDecision. Marking the matched display
// state complete also prevents the later turn interruption from rewriting the
// cancelled request as a failed command.
func (m *Model) applyApprovalDecision(message ApprovalDecisionMsg) {
	if m == nil || m.State == nil {
		return
	}
	// The message arrives on the requesting turn's private stream. Do not gate
	// it on the stamped thread ID: a fresh local session replaces its provisional
	// ID when the first turn starts, while the in-flight approval keeps the ID
	// captured before that handoff.
	if !isDeniedApprovalDecision(message.Decision) {
		m.applyHistoryCell(historycell.NewApprovalDecisionCell(
			historycell.NewCommandApprovalSubject(message.Command),
			message.Decision,
			historycell.ApprovalActorUser,
		))
		return
	}
	// Rust #70397: an initial command approval with a tracked command row
	// completes that row as Declined, without adding a second cancellation cell.
	// A sandbox retry instead keeps the original attempt and appends the cancel
	// message; its exit code and output remain owned by the canonical completion.
	declineOnCommand := message.HasCommandRow ||
		(!message.SandboxDenialRetry && m.hasRunningApprovalCommandRow(message.CallID))
	if declineOnCommand && !message.SandboxDenialRetry {
		resolvedCallID := firstNonEmpty(strings.TrimSpace(message.CallID), strings.TrimSpace(message.CommandDisplay))
		if m.normalizePendingApprovalCommandRow(resolvedCallID, message) {
			m.pendingApprovalDecisions = append(m.pendingApprovalDecisions, message)
			return
		}
	}
	// Older in-process approval messages may predate CallID. Only use the
	// unambiguous legacy command-row owner then; never let an outer tool state
	// stand in for a nested command row.
	if message.CallID == "" && !message.SandboxDenialRetry && message.CommandDisplay != "" &&
		m.legacyRunningApprovalCommandRow(message.CommandDisplay) != nil && m.normalizePendingApprovalCommandRow(message.CommandDisplay, message) {
		m.pendingApprovalDecisions = append(m.pendingApprovalDecisions, message)
		return
	}
	// The persisted pendingApprovalDecisions list lets late diagnostics that
	// predate the structured approval metadata normalize without swallowing
	// canonical command completions.
	m.pendingApprovalDecisions = append(m.pendingApprovalDecisions, message)
	m.applyHistoryCell(historycell.NewApprovalDecisionCell(
		historycell.NewCommandApprovalSubject(message.Command),
		message.Decision,
		historycell.ApprovalActorUser,
	))
}

func isDeniedApprovalDecision(decision historycell.ReviewDecision) bool {
	return decision == historycell.ReviewDenied || decision == historycell.ReviewAbort
}

// hasRunningApprovalCommandRow mirrors Rust's has_command_row requirement that
// the TUI owns a pending command row for this exact call id. Approval ids do
// not establish ownership of the parent command item.
func (m *Model) hasRunningApprovalCommandRow(callID string) bool {
	if m == nil {
		return false
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return false
	}
	state := m.toolCalls[callID]
	return state != nil && !state.Completed && state.MessageIndex >= 0 && isShellToolName(state.ToolName)
}

func (m *Model) legacyRunningApprovalCommandRow(command string) *toolCallDisplayState {
	if m == nil {
		return nil
	}
	command = strings.TrimSpace(command)
	if command == "" {
		return nil
	}
	var match *toolCallDisplayState
	for _, state := range m.toolCalls {
		if state == nil || state.Completed || state.MessageIndex < 0 || !isShellToolName(state.ToolName) {
			continue
		}
		if !approvalCommandsMatch(state.Input, command) {
			continue
		}
		if match != nil && match != state {
			return nil
		}
		match = state
	}
	return match
}

func (m *Model) normalizePendingApprovalCommandRow(callID string, message ApprovalDecisionMsg) bool {
	callID = strings.TrimSpace(callID)
	if m == nil || callID == "" {
		return false
	}
	state := m.toolCalls[callID]
	if state == nil && callID == message.CommandDisplay {
		state = m.legacyRunningApprovalCommandRow(message.CommandDisplay)
	}
	if state == nil || (!state.Completed && !isShellToolName(state.ToolName)) {
		return false
	}
	if state == nil {
		return false
	}
	state.DeclinedApproval = true
	if state.Completed {
		m.normalizeDeniedApprovalActivity(state, message)
		return true
	}
	state.Completed = true
	// Rust leaves the running row in place until the canonical declined item
	// arrives. Re-render it immediately with a neutral Declined outcome so an
	// interrupted turn cannot make the pending spinner look like a failure.
	m.renderToolCallState(state, &protocol.ThreadItem{Type: "command_execution", Command: message.CommandDisplay, Status: "declined"})
	return true
}

func (m *Model) normalizeDeniedApprovalActivity(state *toolCallDisplayState, message ApprovalDecisionMsg) {
	if m == nil || m.State == nil || state == nil || state.MessageIndex < 0 || state.MessageIndex >= len(m.State.Messages) {
		return
	}
	call := execcell.ExecCall{
		CallID:   firstNonEmpty(state.CallID, state.ID),
		Command:  append([]string(nil), message.Command...),
		Output:   ptrCommandOutput(execcell.CommandOutputFromExecution("declined", nil, execcell.ExecSourceAgent, "")),
		Source:   execcell.ExecSourceAgent,
		Declined: true,
	}
	cell := execcell.NewExecCell(call, m.progressEffectsEnabled())
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		if view.replaceHistoryEntryAt(m.State, state.MessageIndex, historyMessageFromCell(cell, m.transcriptWidth())) {
			output.overlayRefresh = true
		}
	})
	state.Completed = true
	m.refreshTranscript()
}

func approvalCommandsMatch(actual string, approved string) bool {
	actual = strings.TrimSpace(actual)
	approved = strings.TrimSpace(approved)
	if actual == "" || approved == "" {
		return false
	}
	if actual == approved || !strings.HasSuffix(actual, approved) {
		return actual == approved
	}
	prefix := strings.TrimSuffix(actual, approved)
	if prefix == "" {
		return true
	}
	last, _ := utf8.DecodeLastRuneInString(prefix)
	return unicode.IsSpace(last)
}

func (m *Model) interruptRunningTask() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.clearComposerPasteWindow()
	if m.mcpStartupActive && (m.State == nil || !strings.EqualFold(strings.TrimSpace(m.State.Status), "running")) {
		if m.onInterruptMCPStartup != nil {
			return m.onInterruptMCPStartup()
		}
		return func() bubbletea.Msg { return MCPStartupFinishAfterLagMsg{} }
	}
	if m.onInterrupt != nil {
		if cmd := m.onInterrupt(); cmd != nil {
			return cmd
		}
	}
	return func() bubbletea.Msg {
		return TurnInterruptedMsg{}
	}
}

func (m *Model) applyThreadEvent(event protocol.ThreadEvent) bubbletea.Cmd {
	var cmd bubbletea.Cmd
	var questionDrafts []string
	// Rust #61216: the conversation left by a resume, fork, or agent switch no
	// longer owns the view. Its already-queued notifications are drained instead
	// of repainting the replacement (a stale thread/started must not switch back).
	if m.dropLateOutgoingEvent(event) {
		return nil
	}
	// Rust #42455: delivered events feed the command center's bounded live
	// previews while the dashboard is open.
	if m != nil && m.agentsOverview != nil {
		m.trackAgentsOverviewActivity(event)
	}
	switch event.Type {
	case "thread.started":
		if m.State != nil && m.State.StartupThreadPending && strings.TrimSpace(m.unusedStartupThreadID) == "" {
			m.unusedStartupThreadID = strings.TrimSpace(event.ThreadID)
		}
		if current := strings.TrimSpace(m.State.ThreadID); current != "" && current != strings.TrimSpace(event.ThreadID) {
			// Rust #43994: drop the previous thread's transcript state before
			// the replacement thread's history can be repopulated.
			cmd = bubbletea.Batch(cmd, m.closeTranscriptOverlay())
			m.resetThreadScopedState()
		}
		m.switchThreadID(event.ThreadID)
		if metadata, ok := event.Metadata.(ThreadLineageMetadata); ok {
			m.insertThreadLineageFor(event.ThreadID, metadata.ForkedFromID, "")
		}
		// The startup warnings entry was waiting for a thread id (Rust
		// pending_header).
		m.renderStartupWarnings()
		m.markThreadStarted(event.ThreadID)
		m.persistPendingThreadName()
		if objective := strings.TrimSpace(m.pendingGoalObjective); objective != "" {
			m.pendingGoalObjective = ""
			cmd = bubbletea.Batch(cmd, m.prepareGoalSet(objective))
		}
	case "turn.started":
		m.retireYearRecap()
		m.markUnusedStartupUsed(firstNonEmpty(event.ThreadID, m.currentThreadID()))
		m.pendingApprovalDecisions = nil
		// Rust sidebar_agent_status::observe marks the acting thread Running; the
		// app server's turn notifications omit the thread id, so the displayed
		// thread supplies it.
		m.observeSidebarAgentTurn(firstNonEmpty(event.ThreadID, m.currentThreadID()), sidebarAgentRunning, false)
		// Rust #57363: a new turn clears any recourse left by the previous one.
		m.clearSafetyRecourse()
		// Rust #45255: the first turn materializes the thread's rollout, so it no
		// longer needs the retained blank-session snapshot.
		if m.State != nil {
			m.clearAgentsOverviewBlankSession(m.State.ThreadID)
		}
		// Rust #48352: the working tip's clock starts with the turn, and the
		// frame that paints it must be requested up front (Rust's
		// `frame_requester.schedule_frame_in(remaining)`).
		m.resetPendingGeneratedImages()
		m.currentTurnID = strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID))
		m.currentTurnThreadID = strings.TrimSpace(firstNonEmpty(event.ThreadID, m.currentThreadID()))
		m.recordTurnSubmission(m.currentTurnID)
		// Rust on_task_started clears user_turn_pending_start (turn_runtime.rs:93);
		// the server now has an active turn, so later input can steer it.
		userTurnPendingStart := m.userTurnPendingStart
		m.userTurnPendingStart = false
		// Rust #65816 consumes the staged Cloud selection once the admitted turn
		// starts; a replayed/automatic turn, rejected submission, or unconfirmed
		// submission leaves it staged.
		if userTurnPendingStart && m.stagesCloudModelSelections() {
			m.acceptStagedCloudModelSelection(firstNonEmpty(event.ThreadID, m.State.ThreadID))
		}
		// Rust #67313 on_task_started: a replayed or automatic turn derives the
		// persistent pin from accepted settings, while a user submission keeps
		// the selection captured before its turn/started receipt.
		if !userTurnPendingStart {
			m.persistentTurn = m.acceptedReasoningEffortIsPersistent()
		}
		// Rust #67313 turn_lifecycle.start: a fresh turn never inherits the
		// previous turn's sleeping item.
		m.sleepItemID = ""
		m.turnFinalAnswerSeen = false
		m.clearMisalignmentForNewTurn(event.TurnID)
		// Rust #54114: a new turn clears the retained result before any work.
		m.programStatusAfterTurn = codextui.ProgramStatus{}
		m.turnTips.observeTurnStarted(firstNonEmpty(event.ThreadID, m.State.ThreadID), strings.TrimSpace(event.TurnID), m.currentTime())
		m.observeTerminalSizeTurnStarted(event)
		if m.showTooltips {
			cmd = bubbletea.Batch(cmd, turnTipDelayCmd(turnTipWorkingDelay))
		}
		m.lastTurnElapsedSeconds = nil
		m.setStatus("running")
		// Rust #54047: a replayed in-progress turn restores its elapsed time, so
		// the timer starts at the turn's `started_at` instead of zero. A live
		// turn/started carries no timestamp and keeps the zero-time fallback.
		m.resetTaskTimerFromReplayedStart(event.StartedAtMS)
		// Rust warning_display_state.startup_complete: after the first turn the
		// startup window is over, so later diagnostics use the warning path.
		m.startupWarningsComplete = true
		m.renderStartupWarnings()
		m.resetReasoningSummaryHeader()
		m.Transcript.lastTurnError = ""
		m.Transcript.retryMessageIndex = -1
		m.retryActivityActive = false
		m.clearCompactionActivity()
	case "turn.reconnecting":
		if event.Item != nil {
			message := event.Item.Message
			if event.Item.Output != "" {
				message += "\n└ " + event.Item.Output
			}
			m.retryActivityMessage = message
			m.retryActivityActive = true
			m.renderRetryActivity()
		}
	case "turn.reconnected":
		m.clearRetryActivity()
	case "deprecation.notice":
		// Rust #47065: a deprecation notice delivery enters history through the
		// deduplicating insertion path.
		m.insertDeprecationNotice(event.Summary, event.Details)
	case "turn.compacting":
		message := "Compacting context..."
		if event.Item != nil && strings.TrimSpace(event.Item.Message) != "" {
			message = strings.TrimSpace(event.Item.Message)
		}
		m.startCompactionActivity("", 0, message)
	case "turn.compacted":
		m.finishCompactionActivity("", true)
	case "item.started":
		startedAtMS := int64(0)
		if event.StartedAtMS != nil {
			startedAtMS = *event.StartedAtMS
		}
		m.observeSidebarAgentItem(event.ThreadID, event.Item)
		m.applyItemStarted(event.Item, startedAtMS)
	case "item.completed":
		if event.Item != nil && strings.EqualFold(strings.TrimSpace(event.Item.Phase), messagePhaseFinalAnswer) &&
			strings.TrimSpace(firstNonEmpty(event.Item.Text, event.Item.Message)) != "" {
			// The item event carries no turn id; the boundary observation below
			// pairs the flag with the turn that completes.
			m.turnFinalAnswerSeen = true
		}
		m.observeSidebarAgentItem(event.ThreadID, event.Item)
		cmd = m.applyItemCompleted(event.Item)
	case "item.delta":
		// Rust drops the streamed agent text of a delegated turn's private
		// items; the spoken answer arrives through the voice caption instead.
		if event.Delta != nil && event.Delta.Text != "" && m.suppressRealtimeDelta(event.Delta.ItemID) {
			break
		}
		m.applyDelta(event.Delta)
	case "item.reasoning.delta":
		if event.Delta != nil && m.suppressRealtimeDelta(event.Delta.ItemID) {
			break
		}
		m.applyReasoningSummaryDelta(event.Delta)
	case "item.plan.delta":
		m.applyProposedPlanDelta(event.Delta)
	case "turn.completed":
		// Rust #67313 finish: terminal completion clears the persistent turn
		// marker and sleeping item regardless of deferred-error or failed paths.
		m.persistentTurn = false
		m.sleepItemID = ""
		m.Transcript.finishAssistantStream()
		m.flushGeneratedImages(firstNonEmpty(event.TurnID, m.currentTurnID))
		// Rust sidebar_agent_status::observe keeps explicit outcomes visible in
		// the chooser when a watched subagent's turn finishes.
		completedPhase := sidebarAgentCompleted
		if event.TurnFailed {
			completedPhase = sidebarAgentFailed
		}
		m.observeSidebarAgentTurn(firstNonEmpty(event.ThreadID, m.currentThreadID()), completedPhase, false)
		questionDrafts = m.takeQuestionDrafts()
		m.clearSafetyBuffering()
		// Rust #57363: the completion notification is where a deferred policy
		// error renders with its explanation and safer rewrites.
		if m.renderDeferredSafetyRecourse() {
			m.finishUnifiedExecWaitStreak()
			m.resetReasoningSummaryHeader()
			m.markThreadCompleted(m.State.ThreadID)
			m.Transcript.lastTurnError = ""
			m.clearRetryActivity()
			m.clearCompactionActivity()
			m.appendQuestionDrafts(questionDrafts)
			m.refreshTranscript()
			return cmd
		}
		// Rust safety_recourse::render_failure declines when the explanation or
		// turn scope no longer matches; the deferred policy error then keeps its
		// normal handling (handle_non_retry_error) instead of disappearing.
		deferredError, deferredKind := m.takeDeferredSafetyRecourseError()
		m.clearSafetyRecourse()
		m.finishUnifiedExecWaitStreak()
		m.resetReasoningSummaryHeader()
		m.markThreadCompleted(m.State.ThreadID)
		m.Transcript.lastTurnError = ""
		m.clearRetryActivity()
		m.clearCompactionActivity()
		m.VoiceConversation.ClearVoiceDelegatedTurn()
		m.VoiceConversation.MarkPendingSpeechTurnCompleted()
		if deferredError != "" {
			m.applyNonRetrySafetyError(deferredError, deferredKind)
			m.appendQuestionDrafts(questionDrafts)
			m.refreshTranscript()
			return cmd
		}
		// Rust TurnStatus::Failed: a failed turn is never reported as a
		// successful completion, and its error cell was added by `error`.
		if event.TurnFailed {
			m.setStatus("error")
			m.appendQuestionDrafts(questionDrafts)
			m.refreshTranscript()
			return cmd
		}
		m.captureTurnElapsed()
		completedTurnID := strings.TrimSpace(firstNonEmpty(event.TurnID, event.InternalTurnID, m.currentTurnID))
		m.setStatus("idle")
		m.flushDeferredRecapFeedback()
		if m.currentTurnThreadID == "" || m.currentTurnThreadID == strings.TrimSpace(m.currentThreadID()) {
			// The completion event records the settled-turn boundary without
			// metadata. The explicit TurnCompletedMsg following it owns the
			// timed footer, matching Rust's untimed completion_cell replay path.
			m.turnCompletedBoundary(completedTurnID, nil, time.Time{})
		}
		m.turnTips.observeTurnCompleted(firstNonEmpty(event.ThreadID, m.State.ThreadID), completedTurnID, true, m.turnFinalAnswerSeen)
		// Rust ChatWidget::on_task_complete -> finalize_turn ->
		// maybe_send_next_queued_input releases locally queued prompts when a
		// turn ends. The in-process TurnCompletedMsg path batches the same call;
		// without it an app-server client parks every prompt queued during a
		// turn until the user touches the composer again.
		cmd = bubbletea.Batch(cmd, m.submitNextQueued())
	case "turn.failed", "error":
		// Rust #67313 finish: failed turns cannot keep persistent footer state or
		// a sleeping item alive after the task stops running.
		m.persistentTurn = false
		m.sleepItemID = ""
		if event.Type == "turn.failed" {
			m.Transcript.finishAssistantStream()
			m.flushGeneratedImages(firstNonEmpty(event.TurnID, m.currentTurnID))
		}
		questionDrafts = m.takeQuestionDrafts()
		m.clearSafetyBuffering()
		message := "Unknown error"
		if event.Error != nil && strings.TrimSpace(event.Error.Message) != "" {
			message = strings.TrimSpace(event.Error.Message)
		}
		// Rust #57363 safety_recourse::defer_error: the terminal policy error of
		// a pending block is rendered by the completion path with its
		// explanation instead of the generic error cell.
		kind := ""
		if event.Error != nil {
			kind = strings.TrimSpace(event.Error.Kind)
		}
		if m.deferSafetyRecourseError(message, kind) {
			m.appendQuestionDrafts(questionDrafts)
			return cmd
		}
		// Rust on_cyber_policy_error owns cyber refusals: the app sends a
		// CyberPolicyErrorMsg that renders the Daybreak-aware cell, so the
		// generic error cell must not be added here.
		if event.Error != nil && strings.EqualFold(strings.TrimSpace(event.Error.Kind), "cyberPolicy") {
			m.Transcript.finishAssistantStream()
			m.setStatus("error")
			m.clearRetryActivity()
			m.clearCompactionActivity()
			m.markActiveToolCallsFailed(message)
			m.notice = ""
			m.appendQuestionDrafts(questionDrafts)
			m.refreshTranscript()
			return cmd
		}
		// Rust handle_non_retry_error: a biological policy block keeps the
		// access-block cell. The embedded runner reports the same failure again
		// through TurnCompletedMsg.Err, so only app-server transports render it
		// here.
		if !m.embeddedRunner() && chatwidget.IsBioPolicyError(message) {
			m.Transcript.finishAssistantStream()
			m.setStatus("error")
			m.clearRetryActivity()
			m.clearCompactionActivity()
			m.markActiveToolCallsFailed(message)
			m.clearSafetyRecourse()
			m.applyHistoryCell(historycell.NewSafetyAccessBlockEvent())
			m.notice = message
			m.appendQuestionDrafts(questionDrafts)
			m.refreshTranscript()
			return cmd
		}
		m.Transcript.finishAssistantStream()
		m.setStatus("error")
		m.clearRetryActivity()
		m.clearCompactionActivity()
		m.markActiveToolCallsFailed(message)
		m.clearCurrentThreadAfterFailure(message)
		m.addTurnErrorHistoryMessage(message)
		// A terminal error already owns a transcript cell; keeping it as the
		// footer notice duplicates the failure below the restored composer.
		m.notice = ""
	case "turn.moderation_metadata":
		if event.Metadata != nil {
			cmd = bubbletea.Batch(cmd, m.applyTurnModerationMetadata(TurnModerationMetadataMsg{
				ThreadID: event.ThreadID,
				TurnID:   event.TurnID,
				Metadata: event.Metadata,
			}))
		}
	case "response.rate_limits":
		if event.RateLimit != nil {
			cmd = m.applyRateLimitSnapshot(rateLimitSnapshotFromProtocol(event.RateLimit))
		}
	case "thread.token_usage.updated":
		m.applyTokenUsage(event.TokenUsage)
	}
	m.appendQuestionDrafts(questionDrafts)
	m.refreshTranscript()
	return cmd
}

func (m *Model) applyTokenUsage(info *protocol.ThreadTokenUsage) {
	if m == nil || m.State == nil || info == nil {
		return
	}
	m.State.TotalTokenUsage = tokenUsageFromProtocol(info.Total)
	m.State.LastTokenUsage = tokenUsageFromProtocol(info.Last)
	if info.ModelContextWindow == nil {
		m.State.ModelContextWindow = nil
	} else {
		value := *info.ModelContextWindow
		m.State.ModelContextWindow = &value
	}
}

func tokenUsageFromProtocol(usage protocol.Usage) codextui.TokenUsage {
	return codextui.TokenUsage{InputTokens: usage.InputTokens, CachedInputTokens: usage.CachedInputTokens, OutputTokens: usage.OutputTokens, ReasoningOutputTokens: usage.ReasoningOutputTokens, TotalTokens: usage.TotalTokens}
}

func (m *Model) applyItemStarted(item *protocol.ThreadItem, startedAtMS int64) {
	if item == nil {
		return
	}
	// Rust realtime.rs handle_item_started_notification: a delegation prompt
	// opens the turn, and a delegated turn never starts a live reasoning
	// heading for its private items.
	m.observeRealtimeItem(item)
	if m.suppressPrivateRealtimeItem(item) {
		return
	}
	// Rust #67313 protocol item/started Sleep: remember the exact sleep item so
	// the persistent footer reports Sleeping until that item completes. Sleep
	// is not rendered in the transcript and has no activity side effects.
	if strings.EqualFold(strings.TrimSpace(item.Type), "sleep") {
		m.sleepItemID = strings.TrimSpace(item.ID)
		return
	}
	// Rust #43576: any item other than a CUA call ends the computer-activity
	// group. Intervening transcript-only reasoning shares the cell (Rust #46565).
	if !isComputerActivityItem(item) && !isTranscriptOnlyReasoningItem(item) {
		m.flushComputerActivityGroup()
	}
	// Any non-command item ends the exploring group; command executions manage
	// it themselves, and transcript-only reasoning attaches to it (Rust #46565).
	if !isCommandExecutionItem(item) && !isTranscriptOnlyReasoningItem(item) {
		m.flushActiveExecCell()
	}
	if item.FileEnvironment != nil && strings.TrimSpace(item.ID) != "" {
		if m.assistantFileEnvironments == nil {
			m.assistantFileEnvironments = map[string]*protocol.MessageFileEnvironment{}
		}
		m.assistantFileEnvironments[strings.TrimSpace(item.ID)] = cloneFileEnvironment(item.FileEnvironment)
	}
	switch item.Type {
	case "command_execution":
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
		m.noteUnifiedExecCommandStarted(item)
		m.renderCommandExecutionItem(item)
	case "mcp_tool_call":
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
		m.renderMCPToolCallItem(item, false)
	case "web_search", "webSearch":
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
		m.renderWebSearchItem(item, false)
	case "tool_call":
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
		if isViewImageThreadItem(item) {
			// Rust projects view_image calls into an ImageView cell once the
			// tool completes; do not paint a generic in-progress tool row.
			break
		}
		m.startOrUpdateToolCall(item)
	case "file_change":
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
		m.renderFileChangeItem(item, false)
	case "agent_message":
		// Some streams carry their first text on item/started. A tool can
		// interrupt the item and cause a second start, so the same item is
		// accepted only once until its authoritative completion arrives
		// (Rust #59700).
		text := firstNonEmpty(item.Text, item.Message)
		questions := bottompane.ParseAsyncUserInputQuestions(item.Metadata["questions"])
		if strings.TrimSpace(text) != "" && len(questions) == 0 &&
			m.Transcript.activeAssistantDeltaItemID != item.ID &&
			m.Transcript.lastFlushedAssistantItemID != item.ID {
			m.Transcript.activeAssistantDeltaTurnID = m.currentTurnID
			m.appendAssistantDelta(item.ID, text)
		}
	case "plan":
		m.proposedPlanState(item.ID)
	case "reasoning":
		// Rust #43921: only the active reasoning item may move the heading, and a
		// resumed item's start closes the previous snapshot. The item may carry
		// complete parts even on its first event (#59698).
		if m.reasoningItemID != strings.TrimSpace(item.ID) {
			m.applyReasoningItemStarted(item.ID)
		}
		m.replaceReasoningParts(item.ID, reasoningSummaryParts(item), reasoningContentParts(item))
	case "imageGeneration":
		// The completed event carries the saved path.
	case "imageView", "image_view":
		// The completed event carries the local artifact path.
	case "contextCompaction", "context_compaction":
		m.startCompactionActivity(strings.TrimSpace(item.ID), startedAtMS, "Compacting context...")
	case "enteredReviewMode", "entered_review_mode":
		m.enterReviewMode(firstNonEmpty(strings.TrimSpace(item.Text), strings.TrimSpace(item.Message)))
	case "collab_tool_call", "collabAgentToolCall", "collab_agent_tool_call":
		m.renderCollabAgentToolCall(item, false)
	case "sub_agent_activity", "subAgentActivity":
		m.renderSubAgentActivity(item)
	case "dynamic_tool_call", "dynamicToolCall":
		m.applyDynamicToolItem(item, false)
	}
}

// Assistant message phases the app server reports on a completed agent message
// (Rust codex_protocol::models::MessagePhase, #51241). The live TUI keys its
// per-phase handling off the wire id.
const (
	messagePhaseCommentary    = "commentary"
	messagePhasePartialAnswer = "partial_answer"
	messagePhaseFinalAnswer   = "final_answer"
)

func (m *Model) applyItemCompleted(item *protocol.ThreadItem) bubbletea.Cmd {
	if item == nil {
		return nil
	}
	// Rust handle_item_completed_notification drops a delegated turn's private
	// reasoning/commentary unless the item started as typed work. The marker
	// itself is recorded first so the delegation prompt takes effect.
	m.observeRealtimeItem(item)
	if m.suppressPrivateRealtimeItem(item) {
		return nil
	}
	// Rust #67313 protocol item/completed Sleep: only the matching item clears
	// the sleeping marker. Sleep has no transcript or activity side effects.
	if strings.EqualFold(strings.TrimSpace(item.Type), "sleep") {
		if m.sleepItemID != "" && m.sleepItemID == strings.TrimSpace(item.ID) {
			m.sleepItemID = ""
		}
		return nil
	}
	var countdownCmd bubbletea.Cmd
	// Rust #43576: any item other than a CUA call ends the computer-activity
	// group. Intervening transcript-only reasoning shares the cell (Rust #46565).
	if !isComputerActivityItem(item) && !isTranscriptOnlyReasoningItem(item) {
		m.flushComputerActivityGroup()
	}
	if !isCommandExecutionItem(item) && !isTranscriptOnlyReasoningItem(item) {
		m.flushActiveExecCell()
	}
	switch item.Type {
	case "user_message", "userMessage":
		// Rust #46486: a reply envelope committed by another client resolves the
		// questions it answers, even when questions of identical titles are
		// still pending locally.
		m.resolveAsyncQuestionsFromReplyText(firstNonEmpty(item.Text, item.Message))
		// A realtime delegation prompt marks the active turn as speakable, so
		// its final answer is voiced into the conversation instead of only
		// rendered.
		if _, ok := chatwidget.RealtimeDelegationInput(firstNonEmpty(item.Text, item.Message)); ok {
			if m.VoiceConversation.CloudCall {
				// Rust #67747: Cloud answers remain in the transcript and Core
				// forwards them over the realtime call sideband.
				m.VoiceConversation.ClearVoiceDelegatedTurn()
			} else {
				m.VoiceConversation.MarkVoiceDelegatedTurn()
			}
		}
		// Rust #42451: completion receipts acknowledge the front pending steer
		// by submission id, falling back to the content compare key only for
		// older app servers that do not echo ids.
		if len(m.pendingSteers) > 0 && pendingSteerMatchesReceipt(m.pendingSteers[0], item) {
			m.commitPendingSteers(1)
		}
		// Rust #40492: an unnamed thread gets a provisional title from the first
		// user message and starts one background title request.
		userText, _ := idecontext.ExtractPromptRequestWithOffset(firstNonEmpty(item.Text, item.Message))
		// Rust keeps the desktop question-reply envelope out of title
		// generation; otherwise the JSON envelope becomes the thread name.
		if len(codextui.ParseAsyncQuestionReplies(userText)) == 0 {
			if m.activeSide != nil && m.activeSide.ShowingSide && m.activeSide.Storage.Attached() {
				countdownCmd = bubbletea.Batch(countdownCmd, m.startSideChatAutomaticThreadTitle(userText))
			} else {
				countdownCmd = bubbletea.Batch(countdownCmd, m.startAutomaticThreadTitle(userText))
			}
		}
	case "agent_message":
		// Rust #43055: an assistant response returns /copy to response copying.
		m.statusCopyTargets = nil
		if strings.EqualFold(strings.TrimSpace(item.Delivery), "async") {
			// Rust #39312: an async agent message is user-visible but does not
			// end the turn, so it renders as a standalone assistant message
			// without becoming the turn's final answer.
			m.Transcript.finishAssistantPreambleBeforeTool(m.State)
			// Rust #42891: structured async questions become pending local
			// questions the composer can answer inline.
			questions := bottompane.ParseAsyncUserInputQuestions(item.Metadata["questions"])
			if len(questions) > 0 {
				// Rust #57292 keeps the agent message markdown and decorates the
				// question titles from the same structured metadata. Loaded
				// transcripts carry the identical fields, so both surfaces share
				// this rendering path.
				m.State.AddHistoryMessage(codextui.Message{
					Role:            codextui.RoleAssistant,
					Text:            item.Text,
					RawText:         item.Text,
					AsyncQuestions:  messageAsyncQuestions(questions),
					FileEnvironment: item.FileEnvironment,
				})
				m.refreshTranscript()
				previousCount := m.asyncQuestions.UnansweredCount()
				if m.asyncQuestions.AppendAt(item.ID, questions, m.currentTime()) {
					// Rust #42903: start the collapsed countdown refresh.
					countdownCmd = m.asyncQuestionCountdownCmd()
				}
				// Rust #46574: notify on newly unanswered questions; replayed
				// history and duplicate deliveries add nothing and stay silent.
				if addedCount := m.asyncQuestions.UnansweredCount() - previousCount; addedCount > 0 {
					notificationCmd := m.queueNotification(chatwidget.AsyncQuestionNotification(
						asyncQuestionNotificationTitle(questions, addedCount),
					))
					switch {
					case notificationCmd == nil:
					case countdownCmd == nil:
						countdownCmd = notificationCmd
					default:
						countdownCmd = bubbletea.Batch(countdownCmd, notificationCmd)
					}
				}
			} else {
				m.applyHistoryCell(historycell.NewAgentMessageCell([]string{item.Text}, true))
			}
		} else if strings.EqualFold(strings.TrimSpace(item.Phase), messagePhaseCommentary) {
			m.Transcript.completeAssistantCommentary(m.State, item.ID, item.Text, m.width)
			// Rust streaming.rs restores the status row once a commentary
			// stream is committed while the turn continues.
			m.ensureStatusIndicator()
		} else if strings.EqualFold(strings.TrimSpace(item.Phase), messagePhasePartialAnswer) {
			// Rust #51241 ("Add a partial answer message phase"): a partial
			// answer is stable answer text that more output or tools may follow,
			// so it is not the turn's terminal answer. Rust commits it with
			// commentary (chatwidget/streaming.rs keeps the Working indicator
			// for `Commentary | PartialAnswer`, thread-store/thread_history.rs
			// keeps it out of the final-answer summary), and routes it to the
			// speakable channel in realtime V3 BEM-tag mode. Go therefore closes
			// the streamed answer identity at the item boundary — leaving the
			// turn running, which is what keeps the Working indicator visible —
			// and still delivers it to the speakable channel.
			if speech, ok := m.VoiceConversation.TakeVoiceSpeech(item.ID, item.Text); ok {
				m.Transcript.completeAssistantCommentary(m.State, item.ID, item.Text, m.width)
				return m.deliverVoiceSpeech(item.ID, speech)
			}
			m.Transcript.completeAssistantCommentary(m.State, item.ID, item.Text, m.width)
			// Partial answers keep the turn alive, so Rust restores the row.
			m.ensureStatusIndicator()
		} else {
			if speech, ok := m.VoiceConversation.TakeVoiceSpeech(item.ID, item.Text); ok {
				// The spoken answer arrives as a voice caption, so it is not
				// rendered inline; a failed delivery restores it.
				return m.deliverVoiceSpeech(item.ID, speech)
			}
			m.mergeAssistantFinalForItem(item.ID, item.Text)
			// Legacy/unphased messages may finish before their turn. Go commits
			// stream deltas immediately, so item completion is the drained-queue
			// boundary where Rust #64018 restores the working row. A declared final
			// answer continues to own the surface until turn completion.
			if strings.TrimSpace(item.Phase) == "" && m.isTaskRunning() && !m.appServerDisconnected {
				m.ensureStatusIndicator()
			}
		}
		environment := item.FileEnvironment
		if environment == nil {
			environment = m.assistantFileEnvironments[strings.TrimSpace(item.ID)]
		}
		m.setAssistantMessageFileEnvironment(item.ID, environment)
		if strings.TrimSpace(item.ID) != "" {
			delete(m.assistantFileEnvironments, strings.TrimSpace(item.ID))
		}
	case "plan":
		m.completeProposedPlan(item)
	case "dynamic_tool_call", "dynamicToolCall":
		m.applyDynamicToolItem(item, true)
	case "reasoning":
		// Rust #43921: keep the last useful summary through later activity, and
		// reconcile a refreshed stream with the completed item.
		m.completeReasoningItem(item)
	case "command_execution":
		m.noteUnifiedExecCommandCompleted(item)
		m.renderCommandExecutionItem(item)
	case "mcp_tool_call":
		m.renderMCPToolCallItem(item, true)
	case "web_search", "webSearch":
		m.renderWebSearchItem(item, true)
	case "tool_call":
		if isViewImageThreadItem(item) {
			if path := viewImagePathFromThreadItem(item); path != "" {
				m.applyImageViewItem(&protocol.ThreadItem{ID: item.ID, Type: "imageView", Path: path})
			} else {
				m.startOrUpdateToolCall(item)
			}
			break
		}
		m.startOrUpdateToolCall(item)
	case "tool_output":
		if request, ok := approvalRequestFromToolOutput(item); ok {
			m.notice = "Approval required: " + displayValue(item.ToolName, item.ID)
			return m.openApprovalModal(request)
		}
		m.completeToolOutput(item)
	case "todo_list":
		m.applyPlanUpdateItem(item)
	case "file_change":
		m.renderFileChangeItem(item, true)
	case "imageGeneration":
		m.applyImageGenerationItem(item)
	case "imageView", "image_view":
		m.applyImageViewItem(item)
	case "exitedReviewMode", "exited_review_mode":
		m.exitReviewMode()
	case "enteredReviewMode", "entered_review_mode":
		// The started lifecycle event owns the live banner.
	case "contextCompaction", "context_compaction":
		message, live := m.finishCompactionActivity(strings.TrimSpace(item.ID), false)
		if !live || strings.TrimSpace(message) == "" {
			message = "Context compacted"
		}
		m.applyHistoryCell(historycell.NewPlainHistoryCell([]string{message}))
	case "collab_tool_call", "collabAgentToolCall", "collab_agent_tool_call":
		m.renderCollabAgentToolCall(item, true)
	case "sub_agent_activity", "subAgentActivity":
		m.renderSubAgentActivity(item)
	}
	return countdownCmd
}

// applyMisalignmentPolicyViolation stops the affected chat: the active turn
// is finalized, queued and draft input are cleared, the composer is disabled,
// and a non-dismissible precaution view directs the user to start or resume
// another chat (Rust #39261 misalignment_policy.rs).
func (m *Model) applyMisalignmentPolicyViolation(message string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.onMisalignmentError(message)
	// Rust #43581: a misalignment failure stops the voice session before the
	// chat is cleared, so no microphone audio keeps feeding a stopped turn.
	// Retiring the helper also restores answers that never reached the
	// conversation.
	if m.VoiceConversation.Running() {
		m.stopVoiceConversation()
	}
	notice := "Chat stopped as a precaution"
	m.clearCurrentThreadAfterFailure(notice)
	m.Transcript.clearCurrentThreadAfterFailure(m.State, notice)
	m.addTurnErrorHistoryMessage(notice)
	m.notice = notice
	m.deferPendingSteers()
	m.queued = nil
	m.rejectedSteers = nil
	m.resetComposer()
	m.composer.Blur()
	m.misalignmentPolicyStopped = true
	m.refreshTranscript()
	return m.showMisalignmentPrecaution()
}

func (m *Model) renderCollabAgentToolCall(item *protocol.ThreadItem, completed bool) {
	if m == nil || item == nil {
		return
	}
	cell, ok := historycell.NewCollabAgentToolCallWithResolver(item, completed, m.collabAgentNickname)
	if !ok {
		return
	}
	m.Transcript.finishAssistantPreambleBeforeTool(m.State)
	m.recordCollabTranscriptRow(item, completed, cell)
	m.applyHistoryCell(cell)
}

// recordCollabTranscriptRow keeps the collab item behind its painted row so a
// late nickname lookup can relabel it (Rust #63444 refreshes tool-call rows as
// metadata arrives). The registry is bounded: an old row keeps the label it
// was painted with.
func (m *Model) recordCollabTranscriptRow(item *protocol.ThreadItem, completed bool, cell historycell.HistoryCell) {
	if m == nil || item == nil || cell == nil {
		return
	}
	missing := m.collabTranscriptRowMissing(item)
	if len(missing) == 0 {
		return
	}
	m.pushCollabTranscriptRow(collabTranscriptRow{
		item:      *item,
		completed: completed,
		raw:       strings.Join(cell.RawLines(), "\n"),
		missing:   missing,
	})
}

// collabTranscriptRowMissing lists the row's receivers whose nickname is still
// unknown. A receiver the item already reports as not found can never gain a
// nickname, so it does not keep the row waiting (Rust #63444
// CollabHistoryCell::Unresolved).
func (m *Model) collabTranscriptRowMissing(item *protocol.ThreadItem) []string {
	if m == nil || item == nil || item.ReceiverThreadIDs == nil {
		return nil
	}
	var missing []string
	for _, receiver := range *item.ReceiverThreadIDs {
		threadID := strings.TrimSpace(receiver)
		if threadID == "" {
			continue
		}
		if strings.TrimSpace(m.collabAgentNickname(threadID)) != "" {
			continue
		}
		if item.AgentsStates != nil {
			if state, ok := (*item.AgentsStates)[threadID]; ok && strings.EqualFold(strings.TrimSpace(state.Status), "not_found") {
				continue
			}
		}
		missing = append(missing, threadID)
	}
	return missing
}

// registerCollabTranscriptRows indexes the collab rows a resume projection
// restored, so a replayed spawn/wait row is relabelled by the same refresh as a
// live one (Rust #63444 refreshes replayed rows too).
func (m *Model) registerCollabTranscriptRows(messages []codextui.Message) {
	if m == nil || len(messages) == 0 {
		return
	}
	for index := range messages {
		call := messages[index].CollabToolCall
		if call == nil {
			continue
		}
		missing := m.collabTranscriptRowMissing(&call.Item)
		if len(missing) == 0 {
			continue
		}
		m.pushCollabTranscriptRow(collabTranscriptRow{
			item:      call.Item,
			completed: call.Completed,
			raw:       messages[index].RawText,
			missing:   missing,
		})
	}
}

// pushCollabTranscriptRow appends one row to the bounded refresh registry.
func (m *Model) pushCollabTranscriptRow(row collabTranscriptRow) {
	const maxCollabTranscriptRows = 128
	if len(m.collabTranscriptRows) >= maxCollabTranscriptRows {
		m.collabTranscriptRows = m.collabTranscriptRows[1:]
	}
	m.collabTranscriptRows = append(m.collabTranscriptRows, row)
}

// collabTranscriptTargets lists the transcripts a collab refresh may rewrite:
// the visible one plus the parent and side snapshots retained for parked panes.
// Rust #63444 refreshes parked panes as well, so a row that was captured before
// the metadata landed still gains its label.
func (m *Model) collabTranscriptTargets() [][]codextui.Message {
	if m == nil {
		return nil
	}
	targets := make([][]codextui.Message, 0, 1+2*len(m.sideConversations))
	if m.State != nil && len(m.State.Messages) > 0 {
		targets = append(targets, m.State.Messages)
	}
	for _, side := range m.sideConversations {
		if side == nil {
			continue
		}
		if len(side.ParentMessages) > 0 {
			targets = append(targets, side.ParentMessages)
		}
		if len(side.SideMessages) > 0 {
			targets = append(targets, side.SideMessages)
		}
	}
	return targets
}

// collabTranscriptRowGainedNickname reports that at least one receiver the row
// is waiting on has a nickname now. A row is never repainted merely because the
// metadata changed, so a resolved label cannot fall back to the thread id
// (Rust #63444 CollabHistoryCell::refreshed).
func (m *Model) collabTranscriptRowGainedNickname(row *collabTranscriptRow) bool {
	if m == nil || row == nil {
		return false
	}
	for _, threadID := range row.missing {
		if strings.TrimSpace(m.collabAgentNickname(threadID)) != "" {
			return true
		}
	}
	return false
}

// refreshCollabTranscriptRows repaints the registered collab rows after agent
// metadata arrives. A row whose label did not change is left untouched, and a
// row that is no longer in the transcript is skipped.
func (m *Model) refreshCollabTranscriptRows() {
	if m == nil || m.State == nil || len(m.collabTranscriptRows) == 0 {
		return
	}
	changed := false
	for index := range m.collabTranscriptRows {
		row := &m.collabTranscriptRows[index]
		if !m.collabTranscriptRowGainedNickname(row) {
			continue
		}
		cell, ok := historycell.NewCollabAgentToolCallWithResolver(&row.item, row.completed, m.collabAgentNickname)
		if !ok {
			continue
		}
		width := m.width
		if width < 20 {
			width = 20
		}
		text := strings.Join(cell.DisplayLines(width), "\n")
		raw := strings.Join(cell.RawLines(), "\n")
		if raw == row.raw {
			continue
		}
		replaced := false
		for _, messages := range m.collabTranscriptTargets() {
			for messageIndex := range messages {
				message := &messages[messageIndex]
				if message.RawText != row.raw {
					continue
				}
				message.Text = text
				message.RawText = raw
				replaced = true
			}
		}
		if !replaced {
			continue
		}
		row.raw = raw
		row.missing = m.collabTranscriptRowMissing(&row.item)
		changed = true
	}
	if changed {
		m.State.BumpMessagesRevision()
		m.refreshTranscript()
	}
}

func (m *Model) renderSubAgentActivity(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	cell, ok := historycell.NewSubAgentActivity(item.ActivityKind, item.AgentPath)
	if !ok {
		return
	}
	cell = linkSubAgentActivityCell(cell, item.AgentThreadID)
	if strings.TrimSpace(m.Transcript.activeAssistantDeltaItemID) != "" {
		m.deferredSubAgentActivity = append(m.deferredSubAgentActivity, *item)
		return
	}
	m.applyHistoryCell(cell)
}

// linkSubAgentActivityCell wraps the activity label in a saved-conversation
// link to the subagent's thread and underlines it (Rust #62159 paints activity
// labels as links when the transcript is available). Go activates such links
// with Ctrl-click and opens the agent through the same switch path as any other
// saved-conversation link.
func linkSubAgentActivityCell(cell historycell.PlainHistoryCell, threadID string) historycell.PlainHistoryCell {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return cell
	}
	destination := codextui.ThreadLinkDestination(threadID)
	if _, ok := codextui.ThreadIDFromLink(destination); !ok {
		return cell
	}
	for index, line := range cell.Lines {
		open := strings.IndexByte(line, '`')
		if open < 0 {
			continue
		}
		closing := strings.IndexByte(line[open+1:], '`')
		if closing <= 0 {
			continue
		}
		label := line[open+1 : open+1+closing]
		linked := "\x1b]8;;" + destination + "\x07\x1b[4m" + label + "\x1b[24m\x1b]8;;\x07"
		cell.Lines[index] = line[:open+1] + linked + line[open+1+closing:]
	}
	return cell
}

// flushDeferredSubAgentActivity renders activity that arrived during an
// assistant stream once the authoritative answer has settled.
func (m *Model) flushDeferredSubAgentActivity() {
	if m == nil || len(m.deferredSubAgentActivity) == 0 {
		return
	}
	items := m.deferredSubAgentActivity
	m.deferredSubAgentActivity = nil
	m.Transcript.activeAssistantDeltaItemID = ""
	for index := range items {
		m.renderSubAgentActivity(&items[index])
	}
}

func (m *Model) renderFileChangeItem(item *protocol.ThreadItem, completed bool) {
	if m == nil || item == nil {
		return
	}
	changes := make(map[string]codextui.FileChange, len(item.Changes))
	for _, change := range item.Changes {
		switch change.Kind {
		case "add":
			changes[change.Path] = codextui.NewAddFileChange(change.Diff)
		case "delete":
			changes[change.Path] = codextui.NewDeleteFileChange(change.Diff)
		case "update":
			changes[change.Path] = codextui.NewUpdateFileChange(change.Diff, change.MovePath)
		}
	}
	if completed && strings.EqualFold(item.Status, "failed") {
		message := firstNonEmpty(strings.TrimSpace(item.Stderr), strings.TrimSpace(item.Stdout), "Patch application failed.")
		m.applyHistoryCell(historycell.NewPatchApplyFailure(message))
		m.Transcript.needsFinalMessageSeparator = true
		return
	}
	if len(changes) > 0 {
		id := strings.TrimSpace(item.ID)
		if completed && id != "" && m.renderedFileChanges[id] {
			m.Transcript.needsFinalMessageSeparator = true
			return
		}
		cell := historycell.NewPatchEventWithTheme(changes, m.State.CWD, m.activeTUITheme())
		if id != "" {
			cell = cell.WithActivityID(id)
		}
		m.applyHistoryCell(cell)
		if id != "" {
			if m.renderedFileChanges == nil {
				m.renderedFileChanges = map[string]bool{}
			}
			m.renderedFileChanges[id] = true
		}
		if completed {
			m.Transcript.needsFinalMessageSeparator = true
		}
	}
}

func (m *Model) applyImageGenerationItem(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	status := firstNonEmpty(strings.TrimSpace(item.Status), metadataString(item.Metadata, "status"))
	revisedPrompt := firstNonEmpty(strings.TrimSpace(item.RevisedPrompt), metadataString(item.Metadata, "revisedPrompt"), metadataString(item.Metadata, "revised_prompt"))
	savedPath := firstNonEmpty(strings.TrimSpace(item.SavedPath), metadataString(item.Metadata, "savedPath"), metadataString(item.Metadata, "saved_path"))
	m.recordGeneratedImage(item.ID, historycell.NewImageGenerationCall(item.ID, status, revisedPrompt, savedPath))
}

// applyImageViewItem mirrors Rust's ThreadItem::ImageView cell: the local
// artifact stays a disclosure entry, and its preview appears when expanded.
func (m *Model) applyImageViewItem(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	path := firstNonEmpty(
		strings.TrimSpace(item.Path),
		strings.TrimSpace(item.Text),
		metadataString(item.Metadata, "path"),
	)
	cell := historycell.NewViewImageToolCallWithID(item.ID, path, m.sessionCWD)
	if m.viewedImageLinksEnabled() {
		cell = cell.LinkLocalImage()
	}
	m.applyHistoryCell(cell)
}

// viewedImageLinksEnabled mirrors Rust link_viewed_image (#58446): an OSC-8 file
// link is useful only when this terminal can open the local path, so a remote
// workspace or an SSH session keeps the viewed-image row as plain text.
func (m *Model) viewedImageLinksEnabled() bool {
	if m == nil {
		return false
	}
	if m.remoteAppServer && !m.localDaemonSession {
		return false
	}
	return !m.clipboardEnvironmentValue().SSHSession
}

// isViewImageThreadItem recognizes the built-in view_image tool call that Rust
// projects into ThreadItem::ImageView instead of a generic tool row.
func isViewImageThreadItem(item *protocol.ThreadItem) bool {
	if item == nil || item.Type != "tool_call" {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(item.ToolName))
	if index := strings.LastIndexAny(name, "./:"); index >= 0 {
		name = name[index+1:]
	}
	return name == "view_image" || name == "viewimage"
}

// viewImagePathFromThreadItem reads the local artifact from a view_image
// invocation, which carries JSON arguments rather than the ImageView path field.
func viewImagePathFromThreadItem(item *protocol.ThreadItem) string {
	if item == nil {
		return ""
	}
	if path := strings.TrimSpace(item.Path); path != "" {
		return path
	}
	if strings.TrimSpace(item.Input) != "" {
		var arguments map[string]any
		if err := json.Unmarshal([]byte(item.Input), &arguments); err == nil {
			if path, ok := arguments["path"].(string); ok && strings.TrimSpace(path) != "" {
				return strings.TrimSpace(path)
			}
		}
	}
	return metadataString(item.Metadata, "path")
}

func (m *Model) applyDelta(delta *protocol.Delta) {
	if delta == nil {
		return
	}
	if delta.Text != "" {
		m.appendAssistantDelta(delta.ItemID, delta.Text)
		return
	}
	if strings.TrimSpace(delta.Input) != "" {
		m.appendToolCallInputDelta(delta)
	}
}

func (m *Model) proposedPlanState(itemID string) *proposedPlanDisplayState {
	if m == nil {
		return nil
	}
	if m.activeProposedPlans == nil {
		m.activeProposedPlans = map[string]*proposedPlanDisplayState{}
	}
	itemID = strings.TrimSpace(itemID)
	if state := m.activeProposedPlans[itemID]; state != nil {
		return state
	}
	state := &proposedPlanDisplayState{MessageIndex: -1}
	m.activeProposedPlans[itemID] = state
	return state
}

func (m *Model) applyProposedPlanDelta(delta *protocol.Delta) {
	if m == nil || delta == nil || delta.Text == "" {
		return
	}
	state := m.proposedPlanState(delta.ItemID)
	if state == nil {
		return
	}
	state.Text.WriteString(delta.Text)
	m.renderProposedPlanState(state)
}

func (m *Model) completeProposedPlan(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	state := m.proposedPlanState(item.ID)
	if state == nil {
		return
	}
	if item.Text != "" {
		state.Text.Reset()
		state.Text.WriteString(item.Text)
	}
	if plan := strings.TrimSpace(state.Text.String()); plan != "" {
		m.latestProposedPlan = plan
		m.sawProposedPlanThisTurn = true
	}
	m.renderProposedPlanState(state)
	delete(m.activeProposedPlans, strings.TrimSpace(item.ID))
}

func (m *Model) renderProposedPlanState(state *proposedPlanDisplayState) {
	if m == nil || state == nil {
		return
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	cell := historycell.NewProposedPlanWithTheme(state.Text.String(), m.activeTUITheme(), m.sessionCWD)
	// Rust #65808 ConsolidateProposedPlan replaces the streamed plan cells in
	// the ThreadView and regroups the overlay at the same position.
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		state.MessageIndex = view.upsertHistoryCell(m.State, state.MessageIndex, cell, width)
		output.overlayRefresh = true
	})
}

func (m *Model) startOrUpdateToolCall(item *protocol.ThreadItem) {
	state := m.toolCallStateForItem(item, true)
	if state == nil {
		return
	}
	if strings.TrimSpace(item.ToolName) != "" {
		state.ToolName = strings.TrimSpace(item.ToolName)
	}
	if strings.TrimSpace(item.CallID) != "" {
		state.CallID = strings.TrimSpace(item.CallID)
	}
	if item.Input != "" {
		state.Input = item.Input
	}
	if state.StartedAt.IsZero() {
		state.StartedAt = m.currentTime()
	}
	m.registerToolCallState(state, toolCallAliasesFromItem(item)...)
	if state.PlanUpdate || isPlanUpdateToolName(state.ToolName) {
		state.PlanUpdate = true
		if m.renderPlanUpdateToolCall(state) {
			return
		}
		return
	}
	if !toolCallStateReadyForDisplay(state, nil) {
		return
	}
	m.renderToolCallState(state, nil)
}

func (m *Model) appendToolCallInputDelta(delta *protocol.Delta) {
	if m == nil || delta == nil || delta.Input == "" {
		return
	}
	state := m.toolCallStateForDelta(delta, true)
	if state == nil {
		return
	}
	state.Input += delta.Input
	if strings.TrimSpace(delta.CallID) != "" {
		state.CallID = strings.TrimSpace(delta.CallID)
	}
	if state.StartedAt.IsZero() {
		state.StartedAt = m.currentTime()
	}
	m.registerToolCallState(state, toolCallAliasesFromDelta(delta)...)
	if state.PlanUpdate || isPlanUpdateToolName(state.ToolName) {
		state.PlanUpdate = true
		if m.renderPlanUpdateToolCall(state) {
			return
		}
		return
	}
	if !toolCallStateReadyForDisplay(state, nil) {
		return
	}
	m.renderToolCallState(state, nil)
}

func (m *Model) completeToolOutput(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	state := m.toolCallStateForItem(item, false)
	if state == nil {
		state = m.findToolCallByToolName(item.ToolName)
	}
	if state == nil {
		state = &toolCallDisplayState{
			ID:           strings.TrimSpace(item.ID),
			CallID:       firstNonEmpty(strings.TrimSpace(item.CallID), metadataString(item.Metadata, "call_id")),
			ToolName:     strings.TrimSpace(item.ToolName),
			MessageIndex: -1,
			StartedAt:    m.currentTime(),
		}
	}
	if strings.TrimSpace(item.ToolName) != "" {
		state.ToolName = strings.TrimSpace(item.ToolName)
	}
	if strings.TrimSpace(item.CallID) != "" {
		state.CallID = strings.TrimSpace(item.CallID)
	} else if callID := metadataString(item.Metadata, "call_id"); callID != "" {
		state.CallID = callID
	}
	m.registerToolCallState(state, toolCallAliasesFromItem(item)...)
	if decision, ok := m.deniedApprovalDecisionForToolOutput(state, item); ok {
		state.Input = `{"cmd":` + strconv.Quote(decision.CommandDisplay) + `}`
		item = cloneDeniedApprovalToolOutput(item)
	}
	if state.PlanUpdate || isPlanUpdateToolName(state.ToolName) || metadataBool(item.Metadata, "planUpdate") {
		state.PlanUpdate = true
		if !m.renderPlanUpdateToolCall(state) {
			state.Completed = true
		}
		return
	}
	if !toolCallStateReadyForDisplay(state, item) {
		state.Completed = true
		return
	}
	m.renderToolCallState(state, item)
}

func (m *Model) deniedApprovalDecisionForToolOutput(state *toolCallDisplayState, item *protocol.ThreadItem) (ApprovalDecisionMsg, bool) {
	if m == nil || state == nil || item == nil || strings.TrimSpace(commandOutputText(item)) != "Approval denied before running command." {
		return ApprovalDecisionMsg{}, false
	}
	for index := len(m.pendingApprovalDecisions) - 1; index >= 0; index-- {
		decision := m.pendingApprovalDecisions[index]
		if decision.SandboxDenialRetry || !isDeniedApprovalDecision(decision.Decision) || strings.TrimSpace(decision.CommandDisplay) == "" {
			continue
		}
		if callID := strings.TrimSpace(decision.CallID); callID != "" &&
			callID != strings.TrimSpace(state.CallID) && callID != strings.TrimSpace(state.ID) &&
			len(m.pendingApprovalDecisions) != 1 {
			continue
		}
		return decision, true
	}
	return ApprovalDecisionMsg{}, false
}

func cloneDeniedApprovalToolOutput(item *protocol.ThreadItem) *protocol.ThreadItem {
	clone := *item
	clone.Output = ""
	clone.Metadata = make(map[string]any, len(item.Metadata)+1)
	for key, value := range item.Metadata {
		clone.Metadata[key] = value
	}
	delete(clone.Metadata, "stdout")
	delete(clone.Metadata, "stderr")
	delete(clone.Metadata, "hook_response")
	delete(clone.Metadata, "command")
	delete(clone.Metadata, "hook_command")
	delete(clone.Metadata, "exit_code")
	clone.Status = "declined"
	clone.ExitCode = nil
	clone.Metadata["approval_decision"] = "decline"
	return &clone
}

func commandOutputText(item *protocol.ThreadItem) string {
	if item == nil {
		return ""
	}
	return firstNonEmpty(
		metadataString(item.Metadata, "hook_response"),
		combinedShellOutput(metadataString(item.Metadata, "stdout"), metadataString(item.Metadata, "stderr")),
		shellOutputFromBody(item.Output),
		strings.TrimRight(item.Output, "\r\n"),
	)
}

func (m *Model) renderCommandExecutionItem(item *protocol.ThreadItem) {
	if m == nil || item == nil || strings.TrimSpace(item.Command) == "" {
		return
	}
	item, deniedApproval := m.normalizeDeniedApprovalItem(item)
	state := m.toolCallStateForItem(item, true)
	if state == nil {
		return
	}
	state.ToolName = "exec_command"
	state.ExecSource = execCommandSourceForItem(item)
	if deniedApproval {
		state.DeclinedApproval = true
	}
	state.Input = strings.TrimSpace(item.Command)
	state.CallID = firstNonEmpty(strings.TrimSpace(item.CallID), strings.TrimSpace(item.ID))
	if state.StartedAt.IsZero() {
		state.StartedAt = m.currentTime()
	}
	m.registerToolCallState(state, toolCallAliasesFromItem(item)...)
	canonicalDeclined := strings.EqualFold(strings.TrimSpace(item.Status), "declined") && state.DeclinedApproval
	if state.Completed && !deniedApproval && !canonicalDeclined {
		return
	}

	width := m.transcriptWidth()
	call := execcell.ExecCall{
		CallID:   firstNonEmpty(state.CallID, state.ID),
		Command:  shellScriptCommandForDisplay(item.Command),
		Parsed:   parsedCommandsForExecCellItem(item),
		Source:   execCommandSourceForItem(item),
		Declined: deniedApproval || state.DeclinedApproval || strings.EqualFold(strings.TrimSpace(item.Status), "declined"),
	}
	state.ExecSource = call.Source
	inProgress := commandExecutionInProgress(item.Status)
	if inProgress {
		// Rust command_lifecycle.rs ensures the status indicator while a
		// command runs, even after a streamed answer hid it.
		m.ensureStatusIndicator()
		// A startup command can outlive its turn, so Rust #64015 commits its
		// launch even when command parsing produced Unknown. A wait interaction
		// still belongs only to the status row unless it has a standard action.
		if call.Source == execcell.ExecSourceUnifiedExecInteraction && !execcell.IsStandardToolCall(call.Parsed) {
			return
		}
		started := state.StartedAt
		call.StartTime = &started
	} else {
		output := ""
		if item.AggregatedOutput != nil {
			output = *item.AggregatedOutput
		}
		call.Output = ptrCommandOutput(execcell.CommandOutputFromExecution(item.Status, item.ExitCode, call.Source, output))
		call.Duration = m.commandExecutionDurationForItem(state)
		state.Completed = true
	}

	// Rust command_lifecycle.rs: a completed call the active exploring cell
	// already tracks finishes in place; a started call either joins the open
	// exploring group or opens a new cell. Exploring cells stay open so adjacent
	// read/list/search commands render as one cell (Rust #46565).
	if !inProgress && m.completeActiveExecCall(call) {
		return
	}
	if !inProgress && m.completePendingBackgroundCommand(call, state) {
		return
	}
	if inProgress && m.addCallToActiveExecCell(call) {
		state.MessageIndex = m.activeExecCellMessageIndex
		return
	}

	cell := execcell.NewExecCell(call, m.progressEffectsEnabled())
	if m.activeExecCell != nil && m.activeExecCellMessageIndex >= 0 && cell.IsExploringCell() {
		if !m.activeExecCell.IsActive() && m.activeExecCell.IsExploringCell() {
			// A completion with no matching start (a replayed command) folds
			// into the open exploring group, keeping the group alive.
			merged := *m.activeExecCell
			merged.Calls = append(append([]execcell.ExecCall(nil), merged.Calls...), cell.Calls...)
			m.activeExecCell = &merged
			m.rerenderActiveExecCell()
			state.MessageIndex = m.activeExecCellMessageIndex
			if state.Completed {
				m.Transcript.needsFinalMessageSeparator = true
			}
			return
		}
		// The active group still has running calls: render this orphan as its
		// own history cell without disturbing the group (Rust
		// OrphanHistoryWhileActiveExec).
		state.MessageIndex = m.upsertHistoryCellWithActivity(
			state.MessageIndex,
			cell,
			m.execCellDisplayLines(cell, width),
			cell.RawLines(),
			nil,
			cell.ActivityDisclosure(width),
			cell.ActivityIDs(),
		)
		if state.Completed {
			m.Transcript.needsFinalMessageSeparator = true
		}
		return
	}
	if cell.IsExploringCell() {
		m.activeExecCell = &cell
		m.activeExecCellMessageIndex = -1
		m.rerenderActiveExecCell()
		state.MessageIndex = m.activeExecCellMessageIndex
		if state.Completed {
			m.Transcript.needsFinalMessageSeparator = true
		}
		return
	}
	m.flushActiveExecCell()
	state.MessageIndex = m.upsertHistoryCellWithActivity(
		state.MessageIndex,
		cell,
		m.execCellDisplayLines(cell, width),
		cell.RawLines(),
		nil,
		cell.ActivityDisclosure(width),
		cell.ActivityIDs(),
	)
	if inProgress && call.Source == execcell.ExecSourceUnifiedExecStartup {
		m.rememberPendingBackgroundCommandCell(cell, state.MessageIndex)
	}
	if state.Completed {
		m.Transcript.needsFinalMessageSeparator = true
	}
}

func (m *Model) normalizeDeniedApprovalItem(item *protocol.ThreadItem) (*protocol.ThreadItem, bool) {
	if m == nil || item == nil || item.AggregatedOutput == nil ||
		strings.TrimSpace(*item.AggregatedOutput) != "Approval denied before running command." {
		return item, false
	}
	for index := len(m.pendingApprovalDecisions) - 1; index >= 0; index-- {
		decision := m.pendingApprovalDecisions[index]
		if decision.SandboxDenialRetry || !isDeniedApprovalDecision(decision.Decision) || strings.TrimSpace(decision.CommandDisplay) == "" {
			continue
		}
		callID := strings.TrimSpace(decision.CallID)
		exactCallID := callID != "" &&
			(callID == strings.TrimSpace(item.CallID) || callID == strings.TrimSpace(item.ID) ||
				callID == metadataString(item.Metadata, "call_id"))
		legacyUnscoped := callID == "" || (callID == strings.TrimSpace(decision.CommandDisplay) && len(m.pendingApprovalDecisions) == 1)
		if !exactCallID && !legacyUnscoped && !approvalCommandsMatch(item.Command, decision.CommandDisplay) {
			continue
		}
		if callID != "" && !exactCallID && !legacyUnscoped && len(m.pendingApprovalDecisions) != 1 {
			continue
		}
		clone := *item
		clone.Command = decision.CommandDisplay
		clone.Status = "declined"
		clone.ExitCode = nil
		clone.Metadata = make(map[string]any, len(item.Metadata)+1)
		for key, value := range item.Metadata {
			clone.Metadata[key] = value
		}
		delete(clone.Metadata, "stdout")
		delete(clone.Metadata, "stderr")
		delete(clone.Metadata, "hook_response")
		delete(clone.Metadata, "exit_code")
		clone.Metadata["approval_decision"] = "deny"
		if state := m.toolCalls[strings.TrimSpace(item.ID)]; state != nil {
			state.DeclinedApproval = true
		}
		if state := m.toolCalls[strings.TrimSpace(item.CallID)]; state != nil {
			state.DeclinedApproval = true
		}
		empty := ""
		clone.AggregatedOutput = &empty
		return &clone, true
	}
	return item, false
}

// addCallToActiveExecCell folds one started call into the open exploring group
// and re-renders its message (Rust ExecCell::add_call).
func (m *Model) addCallToActiveExecCell(call execcell.ExecCall) bool {
	if m == nil || m.activeExecCell == nil || m.activeExecCellMessageIndex < 0 {
		return false
	}
	next, ok := m.activeExecCell.WithAddedCall(call.CallID, call.Command, call.Parsed, call.Source, call.InteractionInput)
	if !ok {
		return false
	}
	m.activeExecCell = &next
	m.rerenderActiveExecCell()
	return true
}

// completeActiveExecCall completes a call the active exploring group tracks and
// re-renders the group (Rust handle_command_execution_completed_now).
func (m *Model) completeActiveExecCall(call execcell.ExecCall) bool {
	if m == nil || m.activeExecCell == nil || m.activeExecCellMessageIndex < 0 {
		return false
	}
	if call.Output == nil || call.Duration == nil || !execCellTracksCall(m.activeExecCell, call.CallID) {
		return false
	}
	if !m.activeExecCell.CompleteCall(call.CallID, *call.Output, *call.Duration) {
		return false
	}
	if m.activeExecCell.ShouldFlush() {
		m.flushActiveExecCell()
		return true
	}
	m.rerenderActiveExecCell()
	return true
}

func execCellTracksCall(cell *execcell.ExecCell, callID string) bool {
	if cell == nil || callID == "" {
		return false
	}
	for i := range cell.Calls {
		if cell.Calls[i].CallID == callID {
			return true
		}
	}
	return false
}

// rerenderActiveExecCell writes the active exploring group into its history
// message, creating it on the first render.
func (m *Model) rerenderActiveExecCell() {
	if m == nil || m.activeExecCell == nil {
		return
	}
	width := m.transcriptWidth()
	cell := *m.activeExecCell
	m.activeExecCellMessageIndex = m.upsertHistoryCellWithActivity(
		m.activeExecCellMessageIndex,
		cell,
		m.execCellDisplayLines(cell, width),
		cell.RawLines(),
		cell.TranscriptLinesWithReasoning(width, m.renderActivityReasoning),
		cell.ActivityDisclosure(width),
		cell.ActivityIDs(),
	)
}

// flushActiveExecCell closes the exploring group so a later command opens a new
// cell. The rendered message stays in place.
func (m *Model) flushActiveExecCell() {
	if m == nil {
		return
	}
	if m.activeExecCell != nil && m.activeExecCellMessageIndex >= 0 {
		m.rememberPendingBackgroundCommandCell(*m.activeExecCell, m.activeExecCellMessageIndex)
	}
	m.activeExecCell = nil
	m.activeExecCellMessageIndex = -1
}

func (m *Model) rememberPendingBackgroundCommandCell(cell execcell.ExecCell, messageIndex int) {
	if m == nil || messageIndex < 0 {
		return
	}
	record := &backgroundCommandDisplayState{Cell: cell, MessageIndex: messageIndex}
	for _, call := range cell.Calls {
		if call.Source != execcell.ExecSourceUnifiedExecStartup || call.Output != nil || strings.TrimSpace(call.CallID) == "" {
			continue
		}
		if m.pendingBackgroundCommands == nil {
			m.pendingBackgroundCommands = map[string]*backgroundCommandDisplayState{}
		}
		m.pendingBackgroundCommands[call.CallID] = record
	}
}

func (m *Model) completePendingBackgroundCommand(call execcell.ExecCall, state *toolCallDisplayState) bool {
	if m == nil || call.Output == nil || call.Duration == nil || strings.TrimSpace(call.CallID) == "" {
		return false
	}
	record := m.pendingBackgroundCommands[call.CallID]
	if record == nil || !record.Cell.CompleteCall(call.CallID, *call.Output, *call.Duration) {
		return false
	}
	index := historyMessageIndexWithActivity(m.State.Messages, call.CallID)
	width := m.transcriptWidth()
	record.MessageIndex = m.upsertHistoryCellWithActivity(
		index,
		record.Cell,
		m.execCellDisplayLines(record.Cell, width),
		record.Cell.RawLines(),
		record.Cell.TranscriptLinesWithReasoning(width, m.renderActivityReasoning),
		record.Cell.ActivityDisclosure(width),
		record.Cell.ActivityIDs(),
	)
	state.MessageIndex = record.MessageIndex
	delete(m.pendingBackgroundCommands, call.CallID)
	m.Transcript.needsFinalMessageSeparator = true
	return true
}

func historyMessageIndexWithActivity(messages []codextui.Message, activityID string) int {
	activityID = strings.TrimSpace(activityID)
	if activityID == "" {
		return -1
	}
	for index := len(messages) - 1; index >= 0; index-- {
		for _, id := range messages[index].ActivityIDs {
			if strings.TrimSpace(id) == activityID {
				return index
			}
		}
	}
	return -1
}

// flushComputerActivityGroup ends a computer-activity group (Rust #43576): the
// rendered cell stays in place while the live accumulation state resets, so
// later CUA calls start their own group. Groups with running calls are kept.
func (m *Model) flushComputerActivityGroup() {
	if m == nil || m.computerActivityGroup == nil || m.computerActivityGroup.IsActive() {
		return
	}
	m.computerActivityGroup = nil
	m.computerActivityMessageIndex = -1
	m.Transcript.needsFinalMessageSeparator = true
}

// isComputerActivityItem reports whether an item is a CUA MCP call, the only
// items that join a computer-activity group (Rust #43576).
// isTranscriptOnlyReasoningItem reports whether an item is a completed reasoning
// summary. It never renders as a visible history item on its own, so it does not
// end an activity group (Rust #46565: CUA calls and intervening reasoning share
// one computer-activity cell).
func isTranscriptOnlyReasoningItem(item *protocol.ThreadItem) bool {
	if item == nil {
		return false
	}
	return normalizeThreadItemProtocolType(item.Type) == "reasoning"
}

func isComputerActivityItem(item *protocol.ThreadItem) bool {
	if item == nil {
		return false
	}
	if normalizeThreadItemProtocolType(item.Type) != "mcp_tool_call" {
		return false
	}
	return historycell.IsComputerActivityServer(item.Server)
}

// isCommandExecutionItem reports whether an item is a command execution, the
// only items that participate in the active exploring group.
func isCommandExecutionItem(item *protocol.ThreadItem) bool {
	if item == nil {
		return false
	}
	return normalizeThreadItemProtocolType(item.Type) == "command_execution"
}

// appendComputerActivityCall folds one CUA call into the active group cell and
// re-renders its history message (Rust update_computer_activity).
func (m *Model) appendComputerActivityCall(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	id := firstNonEmpty(strings.TrimSpace(item.ID), strings.TrimSpace(item.CallID))
	if id == "" {
		return
	}
	if m.computerActivityGroup == nil {
		m.computerActivityGroup = &historycell.ComputerActivityCell{}
		m.computerActivityMessageIndex = -1
		m.Transcript.finishAssistantPreambleBeforeTool(m.State)
	}
	invocation := historycell.McpInvocation{Server: strings.TrimSpace(item.Server), Tool: strings.TrimSpace(item.Tool)}
	invocation.EnvironmentID = protocolServerEnvironmentID(item)
	if item.Arguments != nil {
		invocation.Arguments = compactMCPArguments(*item.Arguments)
	}
	call := historycell.McpToolCallCell{CallID: id, Invocation: invocation}
	if mcpToolCallInProgress(item.Status) {
		m.computerActivityGroup.Start(call)
		m.Transcript.needsFinalMessageSeparator = false
	} else {
		m.computerActivityGroup.Complete(call, mcpToolResultFromProtocolItem(item))
		m.Transcript.needsFinalMessageSeparator = true
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	m.computerActivityMessageIndex = m.upsertHistoryCellWithActivity(
		m.computerActivityMessageIndex,
		*m.computerActivityGroup,
		m.computerActivityGroup.DisplayLines(width),
		m.computerActivityGroup.RawLines(),
		m.computerActivityGroup.TranscriptLinesWithReasoning(width, m.renderActivityReasoning),
		m.computerActivityGroup.ActivityDisclosure(width),
		m.computerActivityGroup.ActivityIDs(),
	)
}

// normalizeThreadItemProtocolType maps a protocol item type to the
// app-server's camelCase item kind.
func normalizeThreadItemProtocolType(itemType string) string {
	switch strings.TrimSpace(itemType) {
	case "mcp_tool_call", "mcpToolCall":
		return "mcp_tool_call"
	default:
		return strings.TrimSpace(itemType)
	}
}

// execCommandSourceForItem reads the command execution source from item
// metadata (set by the app layer when translating app-server payloads) with a
// default of Agent, mirroring the wire default in Rust protocol.rs.
func execCommandSourceForItem(item *protocol.ThreadItem) execcell.ExecCommandSource {
	if item == nil {
		return execcell.ExecSourceAgent
	}
	switch appserver.CommandExecutionSource(strings.TrimSpace(metadataString(item.Metadata, "source"))) {
	case appserver.CommandExecutionSourceUserShell:
		return execcell.ExecSourceUserShell
	case appserver.CommandExecutionSourceUnifiedExecStartup:
		return execcell.ExecSourceUnifiedExecStartup
	case appserver.CommandExecutionSourceUnifiedExecInteraction:
		return execcell.ExecSourceUnifiedExecInteraction
	default:
		return execcell.ExecSourceAgent
	}
}

func (m *Model) commandExecutionDurationForItem(state *toolCallDisplayState) *time.Duration {
	if state == nil || state.StartedAt.IsZero() {
		return nil
	}
	elapsed := m.currentTime().Sub(state.StartedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	return &elapsed
}

func (m *Model) renderMCPToolCallItem(item *protocol.ThreadItem, completed bool) {
	if m == nil || item == nil {
		return
	}
	id := firstNonEmpty(strings.TrimSpace(item.ID), strings.TrimSpace(item.CallID))
	if id == "" {
		return
	}
	// Rust #43576: CUA calls group into one compact computer-activity cell
	// instead of rendering a call per row.
	if historycell.IsComputerActivityServer(item.Server) {
		m.appendComputerActivityCall(item)
		return
	}
	m.flushComputerActivityGroup()
	if m.mcpToolCalls == nil {
		m.mcpToolCalls = map[string]*mcpToolCallDisplayState{}
	}
	state := m.mcpToolCalls[id]
	if state == nil {
		state = &mcpToolCallDisplayState{ID: id, MessageIndex: -1}
		m.mcpToolCalls[id] = state
	}
	if server := strings.TrimSpace(item.Server); server != "" {
		state.Invocation.Server = server
	}
	if toolName := strings.TrimSpace(item.Tool); toolName != "" {
		state.Invocation.Tool = toolName
	}
	if environment := protocolServerEnvironmentID(item); environment != "" {
		state.Invocation.EnvironmentID = environment
	}
	if item.Arguments != nil {
		state.Invocation.Arguments = compactMCPArguments(*item.Arguments)
	}

	var cell historycell.McpToolCallCell
	if completed || !mcpToolCallInProgress(item.Status) {
		cell = historycell.NewMcpToolCall(id, state.Invocation, mcpToolResultFromProtocolItem(item))
		m.Transcript.needsFinalMessageSeparator = true
	} else {
		// Rust tool_lifecycle.rs keeps the working row visible for in-flight
		// MCP calls.
		m.ensureStatusIndicator()
		cell = historycell.NewActiveMcpToolCall(id, state.Invocation)
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	state.MessageIndex = m.upsertHistoryCell(state.MessageIndex, cell, width)
}

func mcpToolCallInProgress(status string) bool {
	status = strings.ToLower(strings.TrimSpace(status))
	return status == "" || status == "in_progress" || status == "inprogress" || status == "running"
}

// protocolServerEnvironmentID returns the MCP registration scope a tool-call
// item reached (Rust #61257); empty for local and thread-wide registrations.
func protocolServerEnvironmentID(item *protocol.ThreadItem) string {
	if item == nil || item.ServerEnvironmentID == nil {
		return ""
	}
	return strings.TrimSpace(*item.ServerEnvironmentID)
}

func (m *Model) renderWebSearchItem(item *protocol.ThreadItem, completed bool) {
	if m == nil || item == nil {
		return
	}
	id := firstNonEmpty(strings.TrimSpace(item.ID), strings.TrimSpace(item.CallID))
	if id == "" {
		return
	}
	if m.webSearches == nil {
		m.webSearches = map[string]*webSearchDisplayState{}
	}
	state := m.webSearches[id]
	if state == nil {
		state = &webSearchDisplayState{ID: id, MessageIndex: -1}
		m.webSearches[id] = state
	}

	var cell historycell.WebSearchCell
	if completed {
		cell = historycell.NewWebSearchCall(id, item.Query, webSearchActionFromProtocolItem(item))
		m.Transcript.needsFinalMessageSeparator = true
	} else {
		// Rust tool_lifecycle.rs keeps the working row visible for an active
		// web search.
		m.ensureStatusIndicator()
		cell = historycell.NewActiveWebSearchCall(id, item.Query)
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	state.MessageIndex = m.upsertHistoryCell(state.MessageIndex, cell, width)
}

func webSearchActionFromProtocolItem(item *protocol.ThreadItem) historycell.WebSearchAction {
	if item == nil {
		return historycell.WebSearchAction{Kind: historycell.WebSearchActionOther}
	}
	action := item.Action
	kind := historycell.WebSearchActionKind(metadataString(action, "type"))
	switch kind {
	case historycell.WebSearchActionSearch:
		return historycell.WebSearchAction{
			Kind:    kind,
			Query:   metadataString(action, "query"),
			Queries: metadataStringSlice(action, "queries"),
		}
	case historycell.WebSearchActionOpenPage, historycell.WebSearchActionKind("open_page"):
		return historycell.WebSearchAction{
			Kind: historycell.WebSearchActionOpenPage,
			URL:  metadataString(action, "url"),
		}
	case historycell.WebSearchActionFindInPage, historycell.WebSearchActionKind("find_in_page"):
		return historycell.WebSearchAction{
			Kind:    historycell.WebSearchActionFindInPage,
			URL:     metadataString(action, "url"),
			Pattern: metadataString(action, "pattern"),
		}
	}
	if query := strings.TrimSpace(item.Query); query != "" {
		return historycell.WebSearchAction{Kind: historycell.WebSearchActionSearch, Query: query}
	}
	return historycell.WebSearchAction{Kind: historycell.WebSearchActionOther}
}

func compactMCPArguments(arguments any) string {
	if arguments == nil {
		return ""
	}
	if raw, ok := arguments.(string); ok {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) == nil {
			arguments = decoded
		} else {
			return raw
		}
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return strings.TrimSpace(fmt.Sprint(arguments))
	}
	return string(data)
}

func mcpToolResultFromProtocolItem(item *protocol.ThreadItem) historycell.McpToolResult {
	if item == nil {
		return historycell.McpToolResult{Error: "MCP tool call completed without a result", IsError: true}
	}
	if item.CallError != nil && strings.TrimSpace(item.CallError.Message) != "" {
		return historycell.McpToolResult{Error: strings.TrimSpace(item.CallError.Message), IsError: true}
	}
	if strings.EqualFold(strings.TrimSpace(item.Status), "failed") {
		return historycell.McpToolResult{Error: "MCP tool call failed", IsError: true}
	}
	if item.Result == nil {
		return historycell.McpToolResult{}
	}
	content := make([]string, 0, len(item.Result.Content))
	hasImage := false
	for _, block := range item.Result.Content {
		if mcpContentBlockHasImage(block) {
			hasImage = true
		}
		if text := mcpContentBlockText(block); text != "" {
			content = append(content, text)
		}
	}
	return historycell.McpToolResult{Content: content, HasImage: hasImage}
}

// mcpContentBlockHasImage reports whether an MCP result block carries image
// content (Rust #43576: computer-activity previews prefer screenshots).
func mcpContentBlockHasImage(block any) bool {
	value, ok := block.(map[string]any)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(value["type"]))) {
	case "image", "image_url":
		return true
	default:
		return false
	}
}

func mcpContentBlockText(block any) string {
	switch value := block.(type) {
	case nil:
		return ""
	case string:
		return value
	case map[string]any:
		switch strings.ToLower(strings.TrimSpace(fmt.Sprint(value["type"]))) {
		case "text":
			return strings.TrimSpace(fmt.Sprint(value["text"]))
		case "image", "image_url":
			return "<image content>"
		case "audio":
			return "<audio content>"
		case "resource_link", "resourcelink":
			return "link: " + strings.TrimSpace(fmt.Sprint(value["uri"]))
		}
	}
	data, err := json.Marshal(block)
	if err != nil {
		return strings.TrimSpace(fmt.Sprint(block))
	}
	return string(data)
}

func commandExecutionInProgress(status string) bool {
	status = strings.ToLower(strings.TrimSpace(status))
	return status == "" || status == "in_progress" || status == "inprogress" || status == "running"
}

func (m *Model) applyPlanUpdateItem(item *protocol.ThreadItem) {
	if m == nil || item == nil {
		return
	}
	plan := make([]historycell.PlanItemArg, 0, len(item.Items))
	for _, protocolItem := range item.Items {
		step := strings.TrimSpace(protocolItem.Text)
		if step == "" {
			continue
		}
		status := historycell.StepPending
		if protocolItem.Completed {
			status = historycell.StepCompleted
		}
		plan = append(plan, historycell.PlanItemArg{Step: step, Status: status})
	}
	m.applyHistoryCell(historycell.NewPlanUpdate("", plan))
}

type planUpdateToolInput struct {
	Explanation string                    `json:"explanation,omitempty"`
	Plan        []planUpdateToolInputItem `json:"plan"`
}

type planUpdateToolInputItem struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

func (m *Model) renderPlanUpdateToolCall(state *toolCallDisplayState) bool {
	if m == nil || state == nil {
		return false
	}
	explanation, plan, ok := planUpdateFromToolInput(state.Input)
	if !ok {
		return false
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	cell := historycell.NewPlanUpdate(explanation, plan)
	state.MessageIndex = m.upsertHistoryCell(state.MessageIndex, cell, width)
	state.Completed = true
	return true
}

func planUpdateFromToolInput(input string) (string, []historycell.PlanItemArg, bool) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", nil, false
	}
	var args planUpdateToolInput
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return "", nil, false
	}
	if args.Plan == nil && strings.TrimSpace(args.Explanation) == "" {
		return "", nil, false
	}
	plan := make([]historycell.PlanItemArg, 0, len(args.Plan))
	for _, item := range args.Plan {
		step := strings.TrimSpace(item.Step)
		if step == "" {
			continue
		}
		plan = append(plan, historycell.PlanItemArg{
			Step:   step,
			Status: planStepStatusFromString(item.Status),
		})
	}
	return strings.TrimSpace(args.Explanation), plan, true
}

func planStepStatusFromString(status string) historycell.StepStatus {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "done":
		return historycell.StepCompleted
	case "in_progress", "in-progress", "active", "running":
		return historycell.StepInProgress
	default:
		return historycell.StepPending
	}
}

// execCellDisplayLines renders an exec cell for the active transcript surface.
// The owned alternate-screen transcript uses Rust's compact command preview
// (one clipped header row); inline scrollback keeps the wrapping renderer used
// by terminal-owned scrollback.
func (m *Model) execCellDisplayLines(cell execcell.ExecCell, width int) []string {
	themeID := m.activeTUITheme()
	if m != nil && !m.noAltScreen {
		return cell.CompactDisplayLinesWithTheme(width, themeID)
	}
	if m != nil && m.noAltScreen {
		return cell.ScrollbackDisplayLinesWithTheme(width, themeID)
	}
	return cell.DisplayLinesWithTheme(width, themeID)
}

func (m *Model) renderToolCallState(state *toolCallDisplayState, outputItem *protocol.ThreadItem) {
	if m == nil || state == nil {
		return
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	command := commandForToolDisplay(state.ToolName, state.Input, outputMetadata(outputItem))
	output, duration := commandOutputForToolOutput(outputItem)
	if state.DeclinedApproval {
		if output == nil || output.ExitCode != nil {
			return
		}
	}
	callID := firstNonEmpty(state.CallID, state.ID)
	source := state.ExecSource
	if source == execcell.ExecSourceUnifiedExecStartup && state.DeclinedApproval {
		source = execcell.ExecSourceAgent
	}
	call := execcell.ExecCall{
		CallID:   callID,
		Command:  command,
		Output:   output,
		Source:   source,
		Duration: duration,
		Declined: state.DeclinedApproval || (output != nil && output.ExitCode == nil),
	}
	if output == nil {
		// Rust tool_lifecycle.rs ensures the indicator for in-flight tools.
		m.ensureStatusIndicator()
	}
	if output == nil && !state.StartedAt.IsZero() {
		started := state.StartedAt
		call.StartTime = &started
	}
	cell := execcell.NewExecCell(call, m.progressEffectsEnabled())
	state.MessageIndex = m.upsertHistoryCellWithActivity(
		state.MessageIndex,
		cell,
		m.execCellDisplayLines(cell, width),
		cell.RawLines(),
		nil,
		cell.ActivityDisclosure(width),
		cell.ActivityIDs(),
	)
	if output != nil {
		state.Completed = true
	}
}

func (m *Model) markActiveExecCellDeclined() {
	if m == nil || m.activeExecCell == nil {
		return
	}
	for i := range m.activeExecCell.Calls {
		call := &m.activeExecCell.Calls[i]
		if state := m.toolCalls[call.CallID]; state != nil && state.DeclinedApproval {
			call.Declined = true
		}
	}
}

func (m *Model) markActiveToolCallsFailed(message string) {
	if m == nil {
		return
	}
	// Rust #43576: running computer calls fail and end their group with the
	// turn.
	if m.computerActivityGroup != nil && m.computerActivityGroup.IsActive() {
		m.computerActivityGroup.MarkFailed(message)
		if m.computerActivityMessageIndex >= 0 {
			width := m.width
			if width < 20 {
				width = 20
			}
			m.computerActivityMessageIndex = m.upsertHistoryCellWithActivity(
				m.computerActivityMessageIndex,
				*m.computerActivityGroup,
				m.computerActivityGroup.DisplayLines(width),
				m.computerActivityGroup.RawLines(),
				m.computerActivityGroup.TranscriptLinesWithReasoning(width, m.renderActivityReasoning),
				m.computerActivityGroup.ActivityDisclosure(width),
				m.computerActivityGroup.ActivityIDs(),
			)
		}
		m.flushComputerActivityGroup()
	}
	// Rust finalize_active_cell_as_failed: running exploring calls fail with the
	// turn and their group closes.
	if m.activeExecCell != nil && m.activeExecCell.IsActive() && m.activeExecCellMessageIndex >= 0 {
		m.markActiveExecCellDeclined()
		m.activeExecCell.MarkFailed()
		m.rerenderActiveExecCell()
		m.flushActiveExecCell()
	}
	if len(m.toolCalls) == 0 {
		return
	}
	seen := map[*toolCallDisplayState]bool{}
	for _, state := range m.toolCalls {
		if state == nil || seen[state] || state.Completed || state.PlanUpdate {
			continue
		}
		seen[state] = true
		// Unified-exec startup processes survive turn completion, failure, and
		// interruption. Their own item/completed event supplies the authoritative
		// output and exit status, potentially after this turn has gone idle.
		if state.ExecSource == execcell.ExecSourceUnifiedExecStartup || state.DeclinedApproval {
			continue
		}
		m.renderToolCallFailure(state, message)
	}
}

func (m *Model) renderToolCallFailure(state *toolCallDisplayState, message string) {
	if m == nil || state == nil || state.DeclinedApproval {
		return
	}
	if !toolCallStateReadyForDisplay(state, nil) {
		state.Completed = true
		return
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "tool call did not complete"
	}
	if !strings.HasPrefix(strings.ToLower(message), "error:") && !strings.HasPrefix(strings.ToLower(message), "interrupted") {
		message = "Error: " + message
	}
	var duration *time.Duration
	if !state.StartedAt.IsZero() {
		elapsed := m.currentTime().Sub(state.StartedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		duration = &elapsed
	}
	call := execcell.ExecCall{
		CallID:  firstNonEmpty(state.CallID, state.ID),
		Command: commandForToolDisplay(state.ToolName, state.Input, nil),
		Output: &execcell.CommandOutput{
			ExitCode:         intPtrForTea(1),
			AggregatedOutput: message,
			FormattedOutput:  message,
		},
		Source:   execcell.ExecSourceAgent,
		Duration: duration,
	}
	cell := execcell.NewExecCell(call, m.progressEffectsEnabled())
	state.MessageIndex = m.upsertHistoryCellWithActivity(
		state.MessageIndex,
		cell,
		m.execCellDisplayLines(cell, width),
		cell.RawLines(),
		nil,
		cell.ActivityDisclosure(width),
		cell.ActivityIDs(),
	)
	state.Completed = true
}

func normalizeActivityIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// openTranscriptHint reports the resolved `open_transcript` shortcut label for
// the hidden-output disclosure hints, or "" when the action is unbound
// (Rust #48761 `primary_hint(KeymapContext::Global, "open_transcript")`).
func (m *Model) openTranscriptHint() string {
	if m == nil {
		return ""
	}
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, "global", "open_transcript")
	if len(bindings) == 0 {
		return ""
	}
	return displayKeyBinding(bindings[0])
}

func (m *Model) toolCallStateForItem(item *protocol.ThreadItem, create bool) *toolCallDisplayState {
	if m == nil || item == nil {
		return nil
	}
	m.ensureToolCallState()
	aliases := toolCallAliasesFromItem(item)
	for _, alias := range aliases {
		if state := m.toolCalls[alias]; state != nil {
			m.registerToolCallState(state, aliases...)
			return state
		}
	}
	if !create {
		return nil
	}
	state := &toolCallDisplayState{
		ID:           strings.TrimSpace(item.ID),
		CallID:       firstNonEmpty(strings.TrimSpace(item.CallID), metadataString(item.Metadata, "call_id")),
		ToolName:     strings.TrimSpace(item.ToolName),
		Input:        item.Input,
		MessageIndex: -1,
		StartedAt:    m.currentTime(),
	}
	m.registerToolCallState(state, aliases...)
	return state
}

func (m *Model) toolCallStateForDelta(delta *protocol.Delta, create bool) *toolCallDisplayState {
	if m == nil || delta == nil {
		return nil
	}
	m.ensureToolCallState()
	aliases := toolCallAliasesFromDelta(delta)
	for _, alias := range aliases {
		if state := m.toolCalls[alias]; state != nil {
			m.registerToolCallState(state, aliases...)
			return state
		}
	}
	if !create {
		return nil
	}
	state := &toolCallDisplayState{
		ID:           strings.TrimSpace(delta.ItemID),
		CallID:       strings.TrimSpace(delta.CallID),
		MessageIndex: -1,
		StartedAt:    m.currentTime(),
	}
	m.registerToolCallState(state, aliases...)
	return state
}

func (m *Model) findToolCallByToolName(toolName string) *toolCallDisplayState {
	if m == nil || len(m.toolCalls) == 0 {
		return nil
	}
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return nil
	}
	for _, state := range m.toolCalls {
		if state != nil && strings.EqualFold(strings.TrimSpace(state.ToolName), toolName) {
			return state
		}
	}
	return nil
}

func (m *Model) ensureToolCallState() {
	if m != nil && m.toolCalls == nil {
		m.toolCalls = map[string]*toolCallDisplayState{}
	}
}

func (m *Model) registerToolCallState(state *toolCallDisplayState, aliases ...string) {
	if m == nil || state == nil {
		return
	}
	m.ensureToolCallState()
	if strings.TrimSpace(state.ID) != "" {
		aliases = append(aliases, state.ID)
	}
	if strings.TrimSpace(state.CallID) != "" {
		aliases = append(aliases, state.CallID)
	}
	for _, alias := range aliases {
		for _, variant := range toolCallAliasVariants(alias) {
			m.toolCalls[variant] = state
		}
	}
}

func toolCallAliasesFromItem(item *protocol.ThreadItem) []string {
	if item == nil {
		return nil
	}
	aliases := []string{item.ID, item.CallID}
	if callID := metadataString(item.Metadata, "call_id"); callID != "" {
		aliases = append(aliases, callID)
	}
	return aliases
}

func toolCallAliasesFromDelta(delta *protocol.Delta) []string {
	if delta == nil {
		return nil
	}
	return []string{delta.ItemID, delta.CallID}
}

func toolCallAliasVariants(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	variants := []string{value}
	for _, prefix := range []string{"tool-call-", "tool-output-"} {
		if strings.HasPrefix(value, prefix) {
			trimmed := strings.TrimSpace(strings.TrimPrefix(value, prefix))
			if trimmed != "" {
				variants = append(variants, trimmed)
			}
		}
	}
	return variants
}

func outputMetadata(item *protocol.ThreadItem) map[string]any {
	if item == nil {
		return nil
	}
	return item.Metadata
}

func toolCallStateReadyForDisplay(state *toolCallDisplayState, outputItem *protocol.ThreadItem) bool {
	if state == nil {
		return false
	}
	if !isShellToolName(state.ToolName) {
		return true
	}
	metadata := outputMetadata(outputItem)
	if command := metadataStringSlice(metadata, "command"); len(command) > 0 {
		return true
	}
	if command := metadataString(metadata, "hook_command"); command != "" {
		return true
	}
	input := strings.TrimSpace(state.Input)
	if execCommandInputCommand(input) != "" {
		return true
	}
	if input == "" || strings.HasPrefix(input, "{") {
		return false
	}
	return input != ""
}

func commandForToolDisplay(toolName string, input string, metadata map[string]any) []string {
	if command := metadataStringSlice(metadata, "command"); len(command) > 0 {
		return command
	}
	if command := metadataString(metadata, "hook_command"); command != "" {
		return []string{command}
	}
	if command := execCommandInputCommand(input); command != "" {
		return shellScriptCommandForDisplay(command)
	}
	toolName = strings.TrimSpace(toolName)
	input = strings.TrimSpace(input)
	switch {
	case toolName == "" && input == "":
		return []string{"tool call"}
	case input == "":
		return []string{toolName}
	case isShellToolName(toolName):
		return shellScriptCommandForDisplay(input)
	default:
		return []string{strings.TrimSpace(toolName + " " + input)}
	}
}

func shellScriptCommandForDisplay(command string) []string {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil
	}
	return []string{"bash", "-lc", command}
}

// parsedCommandsForExecCell mirrors Rust core's parse_command feeding the TUI
// ExecCell: the display-only actions (read/listFiles/search/unknown) derived
// from the command's argv. Rust computes these once in core and forwards them
// on the exec event; Go derives them at the display site from the same argv
// when the event does not carry them.

// parsedCommandsForExecCellItem prefers the app server's command actions, as
// Rust's chatwidget does (command_execution_command_and_parsed). Re-parsing the
// raw command would label a shell alias such as `ls` as a list action even
// when the executor parsed it as Unknown, which changes whether the TUI paints
// a live "Exploring" cell for a unified-exec command.
func parsedCommandsForExecCellItem(item *protocol.ThreadItem) []execcell.ParsedCommand {
	if item == nil {
		return nil
	}
	if item.CommandActions != nil {
		return parsedCommandsFromActions(*item.CommandActions, item.Command)
	}
	return parsedCommandsForExecCell(item.Command)
}

func parsedCommandsFromActions(actions []protocol.CommandAction, command string) []execcell.ParsedCommand {
	if len(actions) == 0 {
		return nil
	}
	parsed := make([]execcell.ParsedCommand, 0, len(actions))
	for _, action := range actions {
		kind := execcell.ParsedUnknown
		switch strings.ToLower(strings.TrimSpace(action.Type)) {
		case "read":
			kind = execcell.ParsedRead
		case "listfiles", "list_files":
			kind = execcell.ParsedListFiles
		case "search":
			kind = execcell.ParsedSearch
		}
		cmd := strings.TrimSpace(action.Command)
		if cmd == "" {
			cmd = command
		}
		parsed = append(parsed, execcell.ParsedCommand{
			Kind:  kind,
			Name:  action.Name,
			Cmd:   cmd,
			Path:  action.Path,
			Query: action.Query,
		})
	}
	return parsed
}

func parsedCommandsForExecCell(command string) []execcell.ParsedCommand {
	actions := shell.ParseDisplayCommands(shell.SplitCommandLine(command))
	if len(actions) == 0 {
		return nil
	}
	parsed := make([]execcell.ParsedCommand, 0, len(actions))
	for _, action := range actions {
		var kind execcell.ParsedCommandKind
		switch action.Kind {
		case shell.DisplayCommandRead:
			kind = execcell.ParsedRead
		case shell.DisplayCommandListFiles:
			kind = execcell.ParsedListFiles
		case shell.DisplayCommandSearch:
			kind = execcell.ParsedSearch
		default:
			kind = execcell.ParsedUnknown
		}
		parsed = append(parsed, execcell.ParsedCommand{
			Kind:  kind,
			Name:  action.Name,
			Cmd:   action.Cmd,
			Path:  action.Path,
			Query: action.Query,
		})
	}
	return parsed
}

func execCommandInputCommand(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(input), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"cmd", "command"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func isShellToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "exec_command", "shell":
		return true
	default:
		return false
	}
}

func isPlanUpdateToolName(toolName string) bool {
	return strings.EqualFold(strings.TrimSpace(toolName), "update_plan")
}

func commandOutputForToolOutput(item *protocol.ThreadItem) (*execcell.CommandOutput, *time.Duration) {
	if item == nil {
		return nil, nil
	}
	status := strings.ToLower(strings.TrimSpace(item.Status))
	if status == "" {
		if item.Success != nil && !*item.Success {
			status = "failed"
		} else {
			status = "completed"
		}
	}
	switch strings.ToLower(strings.TrimSpace(metadataString(item.Metadata, "approval_decision"))) {
	case "deny", "denied", "decline", "declined", "cancel", "cancelled", "canceled", "turntransition", "turn_transition":
		status = "declined"
	case "error", "failed", "failure":
		status = "failed"
	}
	var exitCode *int
	if status != "declined" {
		if code, ok := metadataInt(item.Metadata, "exit_code"); ok {
			codeCopy := code
			exitCode = &codeCopy
		} else if code, ok := shellExitCodeFromBody(item.Output); ok {
			codeCopy := code
			exitCode = &codeCopy
		}
	}
	text := commandOutputText(item)
	outputValue := execcell.CommandOutputFromExecution(status, exitCode, execcell.ExecSourceAgent, text)
	output := &outputValue
	var duration *time.Duration
	if durationMS, ok := metadataInt(item.Metadata, "duration_ms"); ok {
		value := time.Duration(durationMS) * time.Millisecond
		duration = &value
	}
	return output, duration
}

func combinedShellOutput(stdout string, stderr string) string {
	stdout = strings.TrimRight(stdout, "\r\n")
	stderr = strings.TrimRight(stderr, "\r\n")
	switch {
	case stdout == "":
		return stderr
	case stderr == "":
		return stdout
	default:
		return stdout + "\n\nstderr:\n" + stderr
	}
}

func shellOutputFromBody(body string) string {
	body = strings.TrimRight(body, "\r\n")
	if body == "" {
		return ""
	}
	for _, marker := range []string{"\nOutput:\n", "\r\nOutput:\r\n", "\r\nOutput:\n"} {
		if index := strings.Index(body, marker); index >= 0 {
			return strings.TrimRight(body[index+len(marker):], "\r\n")
		}
	}
	return ""
}

func shellExitCodeFromBody(body string) (int, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Process exited with code ") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "Process exited with code "))
		code, err := strconv.Atoi(value)
		return code, err == nil
	}
	return 0, false
}

func metadataInt(metadata map[string]any, key string) (int, bool) {
	if metadata == nil {
		return 0, false
	}
	switch value := metadata[key].(type) {
	case int:
		return value, true
	case int8:
		return int(value), true
	case int16:
		return int(value), true
	case int32:
		return int(value), true
	case int64:
		return int(value), true
	case uint:
		return int(value), true
	case uint8:
		return int(value), true
	case uint16:
		return int(value), true
	case uint32:
		return int(value), true
	case uint64:
		return int(value), true
	case float32:
		return int(value), true
	case float64:
		return int(value), true
	case json.Number:
		parsed, err := value.Int64()
		return int(parsed), err == nil
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		return parsed, err == nil
	default:
		return 0, false
	}
}

func (m *Model) applyHookRun(message HookRunMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if strings.TrimSpace(message.ThreadID) != "" {
		m.switchThreadID(message.ThreadID)
	}
	entries := make([]historycell.HookOutputEntry, 0, len(message.Entries))
	for _, entry := range message.Entries {
		if strings.TrimSpace(entry.Kind) == "" && strings.TrimSpace(entry.Text) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(entry.Kind), string(historycell.HookOutputContext)) {
			// Rust #42118: model-facing hook context is not shown in TUI history.
			continue
		}
		entries = append(entries, historycell.HookOutputEntry{
			Kind: historycell.HookOutputKind(strings.TrimSpace(entry.Kind)),
			Text: strings.TrimSpace(entry.Text),
		})
	}
	var cell historycell.HookRunCell
	if message.Running {
		cell = historycell.NewRunningHookRun(message.EventName, message.StatusMessage)
	} else {
		cell = historycell.NewHookRun(message.EventName, message.Status, message.StatusMessage, entries)
	}
	m.trackHookLifecycle(message, entries)
	width := m.width
	if width < 20 {
		width = 20
	}
	now := m.currentTime()
	if message.Running {
		if id := hookRunID(message); id != "" {
			m.markHookRunReveal(id, now)
		}
	} else {
		m.syncHookRunDeadlines()
		status := strings.ToLower(strings.TrimSpace(message.Status))
		quietSuccess := (status == "" || status == "completed" || status == "success") &&
			len(entries) == 0 &&
			strings.TrimSpace(message.StatusMessage) == ""
		if !quietSuccess {
			m.State.AddHistoryLines(cell.DisplayLines(width), cell.RawLines())
		}
	}
	m.refreshTranscript()
	return m.ensureHookStatusTick(now)
}

func (m *Model) trackHookLifecycle(message HookRunMsg, entries []historycell.HookOutputEntry) {
	if m == nil {
		return
	}
	id := hookRunID(message)
	if id == "" {
		return
	}
	output := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Text) != "" {
			output = append(output, strings.TrimSpace(entry.Text))
		}
	}
	run := chatwidget.HookRun{
		ID:      id,
		Name:    firstNonEmpty(strings.TrimSpace(message.EventName), id),
		Status:  hookStatusFromMessage(message.Status, message.Running),
		Output:  strings.Join(output, "\n"),
		Issue:   strings.TrimSpace(message.StatusMessage),
		Managed: false,
	}
	if message.Running {
		m.hookLifecycle.OnHookStarted(run)
		return
	}
	m.hookLifecycle.OnHookCompleted(run)
}

func hookRunID(message HookRunMsg) string {
	id := strings.TrimSpace(message.ID)
	if id == "" {
		id = strings.TrimSpace(message.EventName)
	}
	return id
}

func hookStatusFromMessage(status string, running bool) chatwidget.HookStatus {
	if running {
		return chatwidget.HookStatusStarted
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "started":
		return chatwidget.HookStatusStarted
	case "completed", "success", "succeeded":
		return chatwidget.HookStatusCompleted
	case "failed", "error":
		return chatwidget.HookStatusFailed
	case "blocked":
		return chatwidget.HookStatusBlocked
	case "stopped", "cancelled", "canceled":
		return chatwidget.HookStatusStopped
	default:
		return chatwidget.HookStatus(status)
	}
}

func (m *Model) addStartupSessionHeader(version string) {
	if m == nil || m.State == nil || len(m.State.Messages) > 0 {
		if m != nil {
			m.renderStartupWarnings()
		}
		return
	}
	m.sessionHeaderShown = true
	header := m.sessionHeaderCell(version)
	width := m.width
	if width < 20 {
		width = 20
	}
	// Rust #58127: a first event renders the startup help block instead of a
	// tip, and both honor `tui.show_tooltips`.
	firstEvent := m.startupSessionFirstEvent()
	cell := historycell.NewSessionInfoWithTooltipLines(header, firstEvent, m.showTooltips, nil)
	m.State.AddHistoryLines(cell.DisplayLines(width), cell.RawLines())
	if !firstEvent {
		tooltipLines := renderStartupTooltipLines(
			m.startupSessionTooltip(),
			width,
			m.keymapConfig,
			m.activeTUITheme(),
			m.sessionCWD,
		)
		if len(tooltipLines) > 0 {
			tip := historyMessageFromCell(historycell.NewPlainHistoryCell(tooltipLines), width)
			tip.StartupTip = true
			m.State.AddHistoryMessage(tip)
		}
	}
	// The startup warnings entry waits for the splash (Rust pending_header).
	m.renderStartupWarnings()
}

// startupSessionFirstEvent reports whether the startup header is the first
// event of a fresh session, which is when Rust renders the startup help block
// (#58127). Resumed, forked, and cleared sessions keep the tooltip path.
func (m *Model) startupSessionFirstEvent() bool {
	if m == nil || m.State == nil {
		return false
	}
	return strings.TrimSpace(m.State.ThreadID) == "" && len(m.State.Messages) == 0
}

// sessionHeaderCell builds the compact borderless session header shared by
// fresh, resumed, forked, and clear-screen flows (Rust #48562).
func (m *Model) sessionHeaderCell(version string) historycell.SessionHeaderHistoryCell {
	cwd := ""
	if m != nil && m.State != nil {
		cwd = strings.TrimSpace(m.State.CWD)
	}
	if cwd == "" && m != nil {
		cwd = strings.TrimSpace(m.sessionCWD)
	}
	if cwd == "" && m != nil {
		cwd = strings.TrimSpace(m.statusControlsRuntime().CWD)
	}
	model := ""
	effort := ""
	if m != nil && m.State != nil {
		model = m.modelDisplayName(m.State.Model)
		effort = m.State.EffectiveReasoningEffort()
	}
	return historycell.NewSessionHeader(
		model,
		effort,
		cwd,
		firstNonEmpty(strings.TrimSpace(version), strings.TrimSpace(m.sessionHeaderVersion), "dev"),
	).WithYoloMode(m.sessionYoloMode())
}

// sessionYoloMode mirrors Rust's `history_cell::is_yolo_mode`: approval never
// combined with the unrestricted full-access profile.
func (m *Model) sessionYoloMode() bool {
	if m == nil || m.State == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(m.State.ApprovalPolicy), string(chatwidget.ApprovalNever)) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(m.State.Sandbox)) {
	case chatwidget.DangerFullAccessProfile, "danger-full-access", "full-access":
		return true
	default:
		return false
	}
}

// insertSessionHeader puts the shared borderless header at the top of the
// transcript. The stored raw lines keep /clear headers correct after a raw
// output toggle, matching Rust's display_lines_for_mode path.
func (m *Model) insertSessionHeader() {
	if m == nil || m.State == nil || !m.sessionHeaderEnabled {
		return
	}
	header := m.sessionHeaderCell("")
	width := m.width
	if width < 20 {
		width = 20
	}
	m.insertHistoryMessageAt(0, header.DisplayLines(width), header.RawLines())
	m.sessionHeaderShown = true
}

// insertThreadLineage paints the fork event line for a resumed or forked
// conversation (Rust session_flow.rs, #61183). It reads this selection's own
// summary, so another thread's fork parent cannot leak across a switch.
func (m *Model) insertThreadLineage(summary *codextui.SessionSummary) {
	if summary == nil {
		return
	}
	m.insertThreadLineageFor(summary.ThreadID, summary.ForkedFromID, summary.ForkParentTitle)
}

// insertThreadLineageFor paints at most one fork line for the displayed
// thread. A resume summary and the thread/started notification that follows it
// both describe the same parent; the second one is skipped.
func (m *Model) insertThreadLineageFor(threadID string, forkedFromID string, parentTitle string) {
	if m == nil || m.State == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		threadID = strings.TrimSpace(m.State.ThreadID)
	}
	forked := strings.TrimSpace(forkedFromID)
	if forked == "" {
		return
	}
	if m.lineageThreadID == threadID && m.lineageForkedFrom == forked {
		return
	}
	line := chatwidget.ForkedThreadEventLine(forked, strings.TrimSpace(parentTitle))
	if strings.TrimSpace(line) == "" {
		return
	}
	m.insertHistoryMessageAt(0, []string{line}, []string{line})
	m.lineageThreadID = threadID
	m.lineageForkedFrom = forked
}

// startupSessionTooltip resolves the non-first-event session header tip (Rust's
// `tooltips::get_tooltip(auth_plan, keymap)` gated on
// `local_settings.tui.show_tooltips`, Rust #49093). An empty string leaves the
// header without a tip, matching a disabled preference or an unavailable tip.
func (m *Model) startupSessionTooltip() string {
	if m == nil || !m.showTooltips {
		return ""
	}
	var plan *auth.PlanType
	if raw := strings.TrimSpace(m.chatGPTPlanType); raw != "" {
		parsed := auth.PlanTypeFromString(raw)
		plan = &parsed
	}
	// Rust prewarms the announcement cache before the first frame, so the
	// transcript tip prefers it over the static catalog.
	if prewarmed := strings.TrimSpace(m.composerTips.announcement); prewarmed != "" {
		if tip, ok := codextui.SelectStartupTooltip(plan, &prewarmed, nil); ok {
			return tip
		}
	}
	if tip, ok := codextui.GetTooltipWithKeymap(plan, m.keymapConfig); ok {
		return tip
	}
	return ""
}

// historyMessageFromCell carries the optional transcript metadata a history
// cell exposes (activity disclosure identities and a local preview artifact).
func historyMessageFromCell(cell historycell.HistoryCell, width int) codextui.Message {
	message := codextui.Message{
		Role:    codextui.RoleHistory,
		Text:    strings.Join(cell.DisplayLines(width), "\n"),
		RawText: strings.Join(cell.RawLines(), "\n"),
	}
	if imageCell, ok := cell.(historycell.ImagePathCell); ok {
		message.ImagePath = strings.TrimSpace(imageCell.ImagePath())
	}
	if generated, ok := cell.(historycell.GeneratedImageCell); ok && generated.GeneratedImage() {
		message.ImageGenerated = true
	}
	if transcriptCell, ok := cell.(historycell.TranscriptLinesCell); ok {
		message.TranscriptText = strings.Join(transcriptCell.TranscriptLines(width), "\n")
	}
	if activityCell, ok := cell.(historycell.ActivityIDCell); ok {
		message.ActivityIDs = normalizeActivityIDs(activityCell.ActivityIDs())
	}
	if _, ok := cell.(historycell.ToolCallLabelCell); ok {
		message.ToolCallLabelsKnown = true
		message.ToolCallLabels = historycell.ToolCallLabelsFor(cell)
		if message.ToolCallLabels == nil {
			message.ToolCallLabels = []string{}
		}
	}
	message.ToolCallSummaryClass = historycell.ToolCallSummaryClassFor(cell)
	message.ToolCallDeclinedCount = historycell.ToolCallDeclinedCountFor(cell)
	if recapCell, ok := cell.(historycell.RecapCell); ok && recapCell.IsRecap() {
		message.Recap = true
	}
	switch cell.(type) {
	case historycell.ProposedPlanCell, *historycell.ProposedPlanCell:
		message.ProposedPlan = true
	}
	switch notice := cell.(type) {
	case historycell.DeprecationNoticeCell:
		message.DeprecationNotice = &codextui.DeprecationNoticeContent{Summary: notice.Summary, Details: notice.Details}
	case *historycell.DeprecationNoticeCell:
		if notice != nil {
			message.DeprecationNotice = &codextui.DeprecationNoticeContent{Summary: notice.Summary, Details: notice.Details}
		}
	}
	if _, ok := cell.(historycell.ActivityDisclosureCell); ok {
		disclosure := historycell.ActivityDisclosureFor(cell, width)
		message.ActivityHiddenLines = disclosure.HiddenLines
		message.ActivityGenericDetails = disclosure.Generic
		message.ActivityDisclosureKnown = true
	}
	return message
}

func (m *Model) applyWarningMessage(message string) {
	if m == nil {
		return
	}
	message = strings.TrimSpace(message)
	if message == "" || !m.warningDisplay.ShouldDisplay(message) {
		return
	}
	width := m.width
	if width < 20 {
		width = 20
	}
	cell := historycell.NewWarningEvent(message)
	m.warningCells = append(m.warningCells, cell)
	// Warning rows are ordinary history cells; inserting through the focused
	// view keeps an open transcript overlay in step (Rust #65808).
	m.insertHistoryCell(cell)
	m.notice = message
}

// reconnectActivityText appends the elapsed timer to a running reconnect
// attempt row (Rust #63599). Other retry rows keep their text.
func (m *Model) reconnectActivityText(message string) string {
	if m == nil || !m.retryActivityActive || m.reconnectAttemptStarted.IsZero() {
		return message
	}
	seconds := int(m.currentTime().Sub(m.reconnectAttemptStarted) / time.Second)
	if seconds <= 0 {
		return message
	}
	return fmt.Sprintf("%s (%ds)", message, seconds)
}

func (m *Model) renderRetryActivity() {
	if m == nil {
		return
	}
	message := strings.TrimSpace(m.retryActivityMessage)
	if message == "" {
		return
	}
	// Rust compaction.rs sets the status-row header ("Compacting context" plus
	// the "Making room to continue." detail), so a visible status row owns live
	// compaction and the transcript fallback would duplicate it.
	if m.compactionActive && strings.HasPrefix(message, CompactionStatusHeader) && m.statusRowVisible() {
		m.dropRetryActivityRow()
		return
	}
	if m.compactionActive && strings.HasPrefix(message, "Compacting context") {
		message = m.compactionActivityText(message)
	}
	frames := []string{"◐", "◓", "◑", "◒"}
	frame := frames[0]
	if m.animEngine != nil {
		frame = frames[m.animEngine.CurrentTick()%len(frames)]
	}
	message = m.reconnectActivityText(message)
	message = frame + " " + message
	width := m.width
	if width < 20 {
		width = 20
	}
	cell := historycell.NewInfoEvent(message, "")
	m.Transcript.retryMessageIndex = m.upsertHistoryMessage(m.Transcript.retryMessageIndex, cell.DisplayLines(width), cell.RawLines())
	m.refreshTranscript()
}

// dropRetryActivityRow removes the transcript fallback row without clearing the
// stored message, so a later render can rebuild it once the status row hides.
func (m *Model) dropRetryActivityRow() {
	if m == nil {
		return
	}
	if m.State == nil || m.Transcript.retryMessageIndex < 0 || m.Transcript.retryMessageIndex >= len(m.State.Messages) {
		m.Transcript.retryMessageIndex = -1
		return
	}
	m.removeHistoryEntryAt(m.Transcript.retryMessageIndex)
	m.Transcript.retryMessageIndex = -1
	m.refreshTranscript()
}

func (m *Model) clearRetryActivity() {
	if m == nil {
		return
	}
	m.retryActivityActive = false
	m.retryActivityMessage = ""
	if m.State != nil && m.Transcript.retryMessageIndex >= 0 && m.Transcript.retryMessageIndex < len(m.State.Messages) {
		m.removeHistoryEntryAt(m.Transcript.retryMessageIndex)
	}
	m.Transcript.retryMessageIndex = -1
	// A retry/reconnect status is transient and must not hide an in-flight
	// compaction: restore the compaction row once the transient status ends
	// (Rust #42319 status_controls precedence).
	if m.compactionActive {
		m.retryActivityMessage = "Compacting context..."
		m.retryActivityActive = true
		m.renderRetryActivity()
	}
}

// startCompactionActivity enters (or refreshes) the live context-compaction
// status. A matching in-flight compaction keeps its wall clock; a new id (or a
// first status update) restores the clock from the item's startedAtMS when the
// timestamp predates the current time (Rust #42319 compaction.rs).
func (m *Model) startCompactionActivity(id string, startedAtMS int64, message string) {
	if m == nil {
		return
	}
	if m.compactionActive {
		if id != "" && m.compactionID == id {
			m.retryActivityMessage = "Compacting context..."
			m.retryActivityActive = true
			m.renderRetryActivity()
			return
		}
		if id == "" && m.compactionID != "" {
			return
		}
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Compacting context..."
	}
	if !m.compactionActive {
		m.compactionID = id
		m.compactionStartedAt = m.currentTime()
		if startedAtMS > 0 {
			if restored := time.UnixMilli(startedAtMS); restored.Before(m.compactionStartedAt) {
				m.compactionStartedAt = restored
			}
		}
		m.compactionActive = true
	}
	m.retryActivityMessage = message
	m.retryActivityActive = true
	m.renderRetryActivity()
}

// finishCompactionActivity clears a matching live compaction and returns the
// completion marker with its measured duration. Non-matching completions are
// ignored so late or out-of-order notifications cannot clear a newer phase.
func (m *Model) finishCompactionActivity(id string, fromReplay bool) (string, bool) {
	if m == nil || !m.compactionActive {
		return "", false
	}
	if id != "" && m.compactionID != id {
		return "", false
	}
	live := !fromReplay && !m.compactionStartedAt.IsZero()
	message := "Context compacted"
	if live {
		elapsed := int64(m.currentTime().Sub(m.compactionStartedAt).Seconds())
		message += " \u00b7 " + codextui.FormatElapsedCompact(elapsed)
	}
	m.clearCompactionActivity()
	return message, live
}

// clearCompactionActivity drops live compaction state and removes the status
// row only when compaction still owns it (a retry/reconnect status takes
// precedence while compaction is active, mirroring Rust status_controls).
func (m *Model) clearCompactionActivity() {
	if m == nil {
		return
	}
	compactionOwnsRow := m.retryActivityActive && strings.HasPrefix(strings.TrimSpace(m.retryActivityMessage), "Compacting context")
	m.compactionActive = false
	m.compactionID = ""
	m.compactionStartedAt = time.Time{}
	if compactionOwnsRow {
		m.clearRetryActivity()
	}
}

// compactionActivityText appends the live elapsed time to a compaction status
// row so the timer ticks independently of the turn's running time (#42319).
func (m *Model) compactionActivityText(message string) string {
	if m == nil || !m.compactionActive || m.compactionStartedAt.IsZero() {
		return message
	}
	elapsed := m.currentTime().Sub(m.compactionStartedAt)
	return message + " (" + codextui.FormatElapsedCompact(int64(elapsed.Seconds())) + ")"
}

func warningMessageFromStatus(status string) (string, bool) {
	status = strings.TrimSpace(status)
	if len(status) < len("warning:") || !strings.EqualFold(status[:len("warning:")], "warning:") {
		return "", false
	}
	message := strings.TrimSpace(status[len("warning:"):])
	return message, message != ""
}

// applyRateLimitSnapshot records a rolling thread-event snapshot, the source
// Rust calls RateLimitSnapshotSource::RollingUpdate.
func (m *Model) applyRateLimitSnapshot(snapshot chatwidget.RateLimitSnapshot) bubbletea.Cmd {
	return m.applyRateLimitSnapshotFromSource(snapshot, rateLimitSnapshotRollingUpdate, false)
}

// applyRateLimitSnapshotFromSource mirrors Rust's apply_rate_limit_snapshot:
// rolling updates merge into the cached windows, a full account usage read
// replaces them, and a fresh read that finds every window below the switch
// threshold retires a pending or visible switch prompt (Rust #60435).
func (m *Model) applyRateLimitSnapshotFromSource(snapshot chatwidget.RateLimitSnapshot, source rateLimitSnapshotSource, staleRead bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if source == rateLimitSnapshotRollingUpdate {
		// Rust marks the newest account read as too old once a rolling update
		// lands, so a read that started earlier cannot confirm recovery.
		m.rateLimitStaleThrough = m.rateLimitReadSeq
	}
	incoming := snapshot
	limitID := strings.TrimSpace(snapshot.LimitID)
	if limitID == "" {
		limitID = "codex"
	}
	if m.rateLimitSnapshots == nil {
		m.rateLimitSnapshots = map[string]chatwidget.RateLimitSnapshot{}
	}
	if source == rateLimitSnapshotRollingUpdate {
		if previous, ok := m.rateLimitSnapshots[limitID]; ok {
			snapshot = mergeRollingRateLimitSnapshot(previous, true, snapshot)
		}
	}
	planCmd := bubbletea.Cmd(nil)
	if source != rateLimitSnapshotRollingUpdate {
		// Rust #61977/#61978: only a full Codex quota read may set the billing
		// plan. A rolling update can still carry the plan the thread started
		// under, so it must not reprice usage that the quota read corrected.
		planCmd = m.observeQuotaPlan(snapshot)
	}
	if m.chatGPTPlanType != "" {
		snapshot.PlanType = m.chatGPTPlanType
	}
	m.rateLimitSnapshots[limitID] = snapshot
	m.syncStateRateLimits()
	warnings := m.rateLimitWarnings.TakeWarnings(snapshot)
	if len(warnings) > 0 {
		width := m.width
		if width < 20 {
			width = 20
		}
		for _, warning := range warnings {
			cell := historycell.NewWarningEvent(warning)
			m.State.AddHistoryLines(cell.DisplayLines(width), cell.RawLines())
		}
		m.refreshTranscript()
	}
	isCodexLimit := strings.TrimSpace(incoming.LimitID) == "" || strings.EqualFold(strings.TrimSpace(incoming.LimitID), "codex")
	replenished := source == rateLimitSnapshotAccountUsage &&
		!staleRead &&
		isCodexLimit &&
		chatwidget.RateLimitUsageReplenished(incoming)
	recoveryCmd := bubbletea.Cmd(nil)
	switch m.rateLimitSwitchPrompt {
	case chatwidget.RateLimitSwitchPromptPending:
		if replenished {
			m.rateLimitSwitchPrompt = chatwidget.RateLimitSwitchPromptIdle
		}
	case chatwidget.RateLimitSwitchPromptShown:
		if replenished {
			m.startRateLimitRecoveryNotice()
			recoveryCmd = m.tickRateLimitRecoveryPrompt(m.currentTime())
		}
	}
	promptCmd := m.maybeOpenRateLimitSwitchPrompt(snapshot)
	return batchSideCommands(recoveryCmd, promptCmd, planCmd)
}

func (m *Model) syncStateRateLimits() {
	if m == nil || m.State == nil {
		return
	}
	m.State.RateLimits = nil
	snapshot, ok := m.rateLimitSnapshots["codex"]
	if !ok {
		snapshot, ok = m.rateLimitSnapshots[""]
	}
	if !ok {
		return
	}
	if snapshot.Primary != nil {
		m.State.RateLimits = append(m.State.RateLimits, codextui.RateLimitStatus{Label: rateLimitLabel(snapshot.Primary, "5h"), UsedPercent: snapshot.Primary.UsedPercent})
	}
	if snapshot.Secondary != nil {
		m.State.RateLimits = append(m.State.RateLimits, codextui.RateLimitStatus{Label: rateLimitLabel(snapshot.Secondary, "weekly"), UsedPercent: snapshot.Secondary.UsedPercent})
	}
}

func rateLimitLabel(window *chatwidget.RateLimitWindow, fallback string) string {
	if window == nil || window.WindowDurationMins == nil {
		return fallback
	}
	switch *window.WindowDurationMins {
	case 300:
		return "5h"
	case 10080:
		return "weekly"
	case 43200, 43800, 44640:
		return "monthly"
	default:
		return fallback
	}
}

func rateLimitSnapshotFromProtocol(snapshot *protocol.RateLimitSnapshot) chatwidget.RateLimitSnapshot {
	if snapshot == nil {
		return chatwidget.RateLimitSnapshot{}
	}
	return chatwidget.RateLimitSnapshot{
		LimitID:   snapshot.LimitID,
		Primary:   rateLimitWindowFromProtocol(snapshot.Primary),
		Secondary: rateLimitWindowFromProtocol(snapshot.Secondary),
		Credits:   rateLimitCreditsFromProtocol(snapshot.Credits),
		PlanType:  snapshot.PlanType,
	}
}

func rateLimitWindowFromProtocol(window *protocol.RateLimitWindow) *chatwidget.RateLimitWindow {
	if window == nil {
		return nil
	}
	return &chatwidget.RateLimitWindow{
		UsedPercent:        window.UsedPercent,
		WindowDurationMins: cloneInt64PtrTea(window.WindowDurationMins),
		ResetsAt:           cloneInt64PtrTea(window.ResetsAt),
	}
}

func rateLimitCreditsFromProtocol(credits *protocol.CreditsSnapshot) *chatwidget.RateLimitCredits {
	if credits == nil {
		return nil
	}
	return &chatwidget.RateLimitCredits{
		HasCredits: credits.HasCredits,
		Unlimited:  credits.Unlimited,
		Balance:    cloneStringPtrTea(credits.Balance),
	}
}

func cloneInt64PtrTea(value *int64) *int64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneStringPtrTea(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneBoolPtrTea(value *bool) *bool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func boolPtrValueTea(value *bool) bool {
	return value != nil && *value
}

func boolPtrValueTeaDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func cloneUnifiedExecProcessDetails(values []historycell.UnifiedExecProcessDetails) []historycell.UnifiedExecProcessDetails {
	if values == nil {
		return nil
	}
	out := make([]historycell.UnifiedExecProcessDetails, len(values))
	for i := range values {
		out[i] = historycell.UnifiedExecProcessDetails{
			CommandDisplay: values[i].CommandDisplay,
			RecentChunks:   append([]string(nil), values[i].RecentChunks...),
		}
	}
	return out
}

func (m *Model) applyStreamMessage(message bubbletea.Msg) bubbletea.Cmd {
	if message == nil {
		return nil
	}
	_, cmd := m.update(message)
	if replayCmd := m.reconcileApprovalThread(); replayCmd != nil {
		if cmd == nil {
			cmd = replayCmd
		} else {
			cmd = bubbletea.Batch(cmd, replayCmd)
		}
	}
	if delayCmd := m.syncApprovalPromptDelay(); delayCmd != nil {
		if cmd == nil {
			cmd = delayCmd
		} else {
			cmd = bubbletea.Batch(cmd, delayCmd)
		}
	}
	return cmd
}

func (m *Model) applyCommand(invocation *codextui.CommandInvocation) bubbletea.Cmd {
	if invocation == nil || !m.slashInvocationEnabled(invocation) {
		return nil
	}
	// Rust #43055: any command other than /copy returns /copy to the latest
	// assistant response.
	if invocation.Command != codextui.CommandCopy {
		m.statusCopyTargets = nil
	}
	attachedSideRename := invocation.Command == codextui.CommandRename && m.activeSide != nil && m.activeSide.Storage.Attached()
	if m.inSideConversation() && !sideSlashCommandAllowed(invocation.Command) && !attachedSideRename {
		message := sideSlashUnavailableMessage(invocation.Name)
		if invocation.Command == codextui.CommandRename {
			message = SideRenameBlockMessage
		}
		m.State.AddHistoryLines([]string{message}, []string{message})
		m.notice = message
		m.refreshTranscript()
		return nil
	}
	// Rust #65034 ranks later completions by recent dispatches. The canonical
	// command name aggregates aliases, so /quit counts toward /exit. Bare /cd
	// hands the composer to the inline argument dispatcher, and an unrecognized
	// slash input is not a dispatch, so neither is counted.
	if invocation.Command != codextui.CommandUnknown &&
		!(invocation.Command == codextui.CommandCd && strings.TrimSpace(invocation.Args) == "") {
		m.commandUsage.record(string(invocation.Command))
	}
	if settingsCommandHoldsQueue(invocation.Command) {
		m.holdQueueForPicker()
	}
	switch invocation.Command {
	case codextui.CommandExit:
		return m.quitCmd()
	case codextui.CommandKeymap:
		m.applyKeymapCommand(invocation.Args)
	case codextui.CommandStatus:
		return m.applyStatusCommand()
	case codextui.CommandWarnings:
		m.openWarningsView()
		return nil
	case codextui.CommandDaemon:
		m.openDaemonMenu()
		return nil
	case codextui.CommandRemoteControl:
		return m.openRemoteControlMenu()
	case codextui.CommandDaybreak:
		return m.applyDaybreakCommand()
	case codextui.CommandUsage:
		return m.applyUsageCommand(invocation.Args)
	case codextui.CommandGoal:
		return m.applyGoalCommand(invocation.Args)
	case codextui.CommandStatusline:
		return m.applyStatusLineCommand(invocation.Args)
	case codextui.CommandTitle:
		return m.applyTerminalTitleCommand(invocation.Args)
	case codextui.CommandConfig:
		m.openConfigPanel()
		return nil
	case codextui.CommandDebugConfig:
		return m.applyDebugConfigCommand()
	case codextui.CommandNew:
		return m.showSessionCheckoutPicker(managedWorktreeModeNew, invocation.Args)
	case codextui.CommandWorktree:
		return m.applyWorktreeCommand(invocation.Args)
	case codextui.CommandInit:
		return m.submitRequest(SubmitRequest{Prompt: initCommandPrompt()}, false)
	case codextui.CommandCompact:
		return m.startCompaction()
	case codextui.CommandClear:
		if m.pendingServerProfile != "" {
			m.addErrorHistoryMessage("Wait for permissions to update before switching tasks.")
			return nil
		}
		clearCmd := m.clearTerminalForCommand()
		m.startFreshNamedSession(invocation.Args, "Started a fresh session.")
		return clearCmd
	case codextui.CommandCopy:
		m.copyLastAgentResponse()
	case codextui.CommandExport:
		return m.applyExportCommand(invocation.Args)
	case codextui.CommandRecap:
		return m.applyRecapCommand()
	case codextui.CommandRaw:
		return m.applyRawOutputCommand(invocation.Args)
	case codextui.CommandTUI:
		m.openTUIModePicker()
		return nil
	case codextui.CommandDiff:
		return m.applyDiffCommand()
	case codextui.CommandPs:
		m.applyPsCommand()
	case codextui.CommandStop:
		return m.applyStopCommand()
	case codextui.CommandModel:
		return m.applyModelSetting(invocation.Args)
	case codextui.CommandPresets:
		return m.openQuickDialMenu()
	case codextui.CommandFast:
		return m.applyFastServiceTier()
	case codextui.CommandPlan:
		cmd, accepted := m.applyPlanCommand(invocation.Args)
		if !accepted {
			commandText := "/plan"
			if strings.TrimSpace(invocation.Args) != "" {
				commandText += " " + strings.TrimSpace(invocation.Args)
			}
			m.restorePlanCommandToComposer(commandText)
		}
		return cmd
	case codextui.CommandAgent:
		return m.applyAgentCommand()
	case codextui.CommandAgents:
		return m.applyAgentsCommand()
	case codextui.CommandSide:
		return m.applySideCommand(invocation.Name, invocation.Args)
	case codextui.CommandResume:
		return m.applyResumeCommand(invocation.Args)
	case codextui.CommandFork:
		return m.showSessionCheckoutPicker(managedWorktreeModeFork, invocation.Args)
	case codextui.CommandCd:
		return m.applyWorkingDirectoryChangeCommand(invocation.Args)
	case codextui.CommandPwd:
		// Rust slash_dispatch.rs:846-848: `/pwd` takes no arguments, and the
		// command only reaches this branch with args because
		// supports_inline_args(Pwd) is true (slash_command.rs:172-201).
		if strings.TrimSpace(invocation.Args) != "" {
			m.notice = "Usage: /pwd"
			break
		}
		m.applyWorkingDirectoryDisplayCommand()
	case codextui.CommandArchive:
		m.openCurrentSessionActionConfirmation(codextui.SessionSelectionArchive)
	case codextui.CommandDelete:
		m.openCurrentSessionActionConfirmation(codextui.SessionSelectionDelete)
	case codextui.CommandPermissions:
		// Rust #54383: `/permissions [profile-id] [--approval-policy=…]
		// [--reviewer=…]` selects a profile inline.
		return m.applyPermissionsCommand(invocation.Args)
	case codextui.CommandExperimental:
		return m.applyExperimentalCommand(invocation.Args)
	case codextui.CommandReview:
		return m.applyReviewCommand(invocation.Args)
	case codextui.CommandRename:
		return m.applyRenameCommand(invocation.Args)
	case codextui.CommandMention:
		m.composer.InsertString("@")
		m.notice = ""
		m.refreshTranscript()
		return m.refreshSkillPopup()
	case codextui.CommandSkills:
		m.openSkillsMenu()
	case codextui.CommandHooks:
		return m.applyHooksCommand()
	case codextui.CommandMcp:
		return m.applyMCPCommand(invocation.Args)
	case codextui.CommandApps:
		return m.applyAppsCommand()
	case codextui.CommandPlugins:
		return m.applyPluginsCommand()
	case codextui.CommandTheme:
		return m.applyThemeCommand(invocation.Args)
	case codextui.CommandPets:
		return m.applyPetsCommand(invocation.Args)
	case codextui.CommandIde:
		m.applyIDECommand(invocation.Args)
	case codextui.CommandVim:
		m.toggleVimMode()
	case codextui.CommandAutoReview:
		m.openAutoReviewDenials()
	case codextui.CommandMemories:
		m.openMemoriesSettings()
	case codextui.CommandFeedback:
		if m.appServerDisconnected {
			thread, guidance := m.offlineFeedbackMessage()
			// Rust #63419: reveal the thread id from older history before
			// explaining how to reconnect and retry.
			m.jumpTranscriptToLatest()
			m.addInfoHistoryMessage(thread + " " + guidance)
			break
		}
		m.openFeedbackFlow()
	case codextui.CommandApp:
		threadID := strings.TrimSpace(m.State.ThreadID)
		if threadID == "" {
			m.notice = "Session is still starting; try /app again in a moment."
			m.addErrorHistoryMessage(m.notice)
			break
		}
		if m.onOpenDesktopThread == nil {
			m.notice = "Failed to open this session in the Desktop app: Desktop handoff is unavailable in this runtime. Install or launch the Desktop app and try again."
			m.addErrorHistoryMessage(m.notice)
			break
		}
		if err := m.onOpenDesktopThread(threadID); err != nil {
			m.notice = "Failed to open this session in the Desktop app: " + err.Error() + ". Install or launch the Desktop app and try again."
			m.addErrorHistoryMessage(m.notice)
		} else {
			m.notice = "Opened this session in the Desktop app."
			m.addInfoHistoryMessage(m.notice)
		}
	case codextui.CommandImport:
		return m.applyExternalAgentImportCommand()
	case codextui.CommandElevateSandbox:
		return m.applyWindowsSandboxSetupCommand(chatwidget.WindowsSandboxModeElevated)
	case codextui.CommandRollout:
		path := ""
		if m.onReadRolloutPath != nil {
			var err error
			path, err = m.onReadRolloutPath(m.State.ThreadID)
			if err != nil {
				m.notice = "Failed to read rollout path: " + err.Error()
				m.addErrorHistoryMessage(m.notice)
				break
			}
		}
		if strings.TrimSpace(path) == "" {
			m.notice = "Rollout path is not available yet."
		} else {
			m.notice = "Current rollout path: " + path
		}
		m.addInfoHistoryMessage(m.notice)
	case codextui.CommandTestApproval:
		m.openApprovalModal(ApprovalRequestMsg{
			ID:    "1",
			Title: "Would you like to make the following edits?",
			Options: []ModalOption{
				{ID: "accept", Label: "Yes, proceed", Shortcut: "y"},
				{ID: "accept_session", Label: "Yes, and don't ask again for these files", Shortcut: "a"},
				{ID: "cancel", Label: "No, and tell Codex what to do differently", Shortcut: "esc"},
			},
		})
	case codextui.CommandMemoryDrop, codextui.CommandMemoryUpdate:
		m.applyHistoryCell(historycell.NewPlainHistoryCell([]string{invocation.Name, "", "Memory maintenance requires app-server support."}))
		m.notice = "Memory maintenance"
	case codextui.CommandVoice:
		return m.applyVoiceCommand(invocation.Args)
	case codextui.CommandLogout:
		if m.isUserTurnPendingOrRunning() {
			m.openCurrentSessionLogoutConfirmation()
			return nil
		}
		return m.applyLogoutCommand()
	default:
		// Rust answers an unknown slash input with an info line in the
		// transcript instead of a footer notice.
		m.addInfoHistoryMessage(codextui.UnrecognizedSlashCommandMessage(invocation.Name))
		m.notice = ""
	}
	m.refreshTranscript()
	return nil
}

// toggleVoiceConversationFromKey runs the voice-conversation toggle through the
// same handler as /voice, so the shortcut keeps the handler's start guards and
// leaves the composer draft untouched (Rust #46071).
func (m *Model) toggleVoiceConversationFromKey() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	return bubbletea.Batch(m.applyVoiceCommand(""), m.refreshStatusControlsCmd())
}

// applyVoiceCommand handles /voice for the model's local voice session. A
// session starts only when the runtime layer has wired a packaged helper; every
// other form reports a bounded result instead of silently doing nothing.
func (m *Model) applyVoiceCommand(args string) bubbletea.Cmd {
	decision := chatwidget.ParseVoiceCommand(args)
	switch decision.Kind {
	case chatwidget.VoiceCommandUsage:
		m.recordVoiceCommandResult(decision.Message)
		return nil
	case chatwidget.VoiceCommandMute:
		message := "Microphone unmuted."
		if m.VoiceConversation.ToggleVoiceMicrophone() {
			message = "Microphone muted."
		}
		// The remembered state also applies to the next session, so a failure
		// here is reported without discarding the user's choice.
		if err := m.applyVoiceMicrophoneMute(); err != nil {
			message = "Microphone state could not be applied: " + err.Error()
		}
		m.recordVoiceCommandResult(message)
		return nil
	case chatwidget.VoiceCommandSettings:
		return m.requestVoiceSettings()
	case chatwidget.VoiceCommandStop:
		if m.VoiceConversation.Inactive() {
			m.recordVoiceCommandResult("Voice conversations are not running.")
			return nil
		}
		m.stopVoiceConversation()
		return nil
	}

	if !m.VoiceConversation.Inactive() {
		m.stopVoiceConversation()
		return nil
	}
	// Rust #59330: an already locked session never opens audio.
	if m.voiceSessionInitiallyLocked() {
		m.recordVoiceCommandResult(voiceSessionLockedMessage)
		return nil
	}
	availability := chatwidget.CheckVoiceCommandAvailability(chatwidget.VoiceCommandContext{
		Phase:             m.VoiceConversation.Phase,
		FeatureEnabled:    true,
		PlatformSupported: voicePlatformSupported(),
		PlatformMessage:   voicePlatformMessage(),
		ThreadID:          m.State.ThreadID,
		SideConversation:  m.inSideConversation(),
	})
	if !availability.Allowed {
		m.recordVoiceCommandResult(availability.Message)
		return nil
	}
	if m.onVoiceConversationStart == nil {
		m.recordVoiceCommandResult("Voice conversations are unavailable in this build: no packaged voice helper is wired.")
		return nil
	}
	m.voiceAttemptCounter++
	if m.serverOwnedSettings {
		m.VoiceConversation.BeginCloudVoiceConversation(m.State.ThreadID, m.voiceAttemptCounter)
	} else {
		m.VoiceConversation.BeginVoiceConversation(m.State.ThreadID, m.voiceAttemptCounter)
	}
	m.recordVoiceCommandResult("Starting voice conversation.")
	return bubbletea.Batch(
		m.onVoiceConversationStart(m.VoiceConversation.ThreadID, m.VoiceConversation.AttemptID),
		m.waitVoiceNotificationCmd(),
		m.watchVoiceSessionLockCmd(m.VoiceConversation.AttemptID),
	)
}

// voicePlatformSupported and voicePlatformMessage let tests exercise the
// command path on hosts where the packaged helper is not installed.
var voicePlatformSupported = voicehost.IsSupported

var voicePlatformMessage = voicehost.SupportMessage

// waitVoiceNotificationCmd receives the next realtime voice notification. The
// caller re-issues it after each message so exactly one reader is outstanding.
func (m *Model) waitVoiceNotificationCmd() bubbletea.Cmd {
	if m == nil || m.onVoiceNotifications == nil {
		return nil
	}
	channel := m.onVoiceNotifications()
	if channel == nil {
		return nil
	}
	return func() bubbletea.Msg {
		message, ok := <-channel
		if !ok {
			return nil
		}
		return message
	}
}

// recordVoiceCommandResult surfaces a bounded /voice result to the user.
func (m *Model) recordVoiceCommandResult(message string) {
	m.notice = message
	m.applyHistoryCell(historycell.NewPlainHistoryCell([]string{"/voice", "", message}))
}

// requestVoiceSettings fetches the supported voices and the saved preference.
func (m *Model) requestVoiceSettings() bubbletea.Cmd {
	if m == nil || m.onVoiceSettings == nil {
		m.recordVoiceCommandResult("Voice settings are unavailable in this runtime.")
		return nil
	}
	return m.onVoiceSettings()
}

// applyVoiceSettings opens the voice settings hierarchy once the voices and the
// machine-local audio preferences are known (Rust #49437: /voice ->
// AppEvent::OpenRealtimeSettings -> ChatWidget::open_realtime_settings).
func (m *Model) applyVoiceSettings(msg VoiceSettingsMsg) {
	if m == nil {
		return
	}
	if msg.Err != nil {
		m.recordVoiceCommandResult("Failed to read voice settings: " + msg.Err.Error())
		return
	}
	m.voicePreference = strings.TrimSpace(msg.Current)
	m.voiceChoices = append([]string(nil), msg.Voices...)
	m.voiceNames = make(map[string]string, len(msg.Names))
	for voice, name := range msg.Names {
		m.voiceNames[voice] = name
	}
	m.voiceAudio = msg.Audio
	m.openVoiceSettingsView()
}

// applyVoicePickerOption persists the selected voice, or returns to the "Voice
// settings" root when the picker's Back row is chosen (Rust #49437
// ChatWidget::open_realtime_voices back_item / on_cancel).
func (m *Model) applyVoicePickerOption(optionID string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if optionID == chatwidget.VoiceSettingsBackOptionID {
		m.notice = ""
		m.openVoiceSettingsView()
		return nil
	}
	voice, ok := chatwidget.VoiceFromPickerOption(optionID)
	if !ok {
		m.notice = "Voice selection failed: unknown option"
		return nil
	}
	if m.onVoiceSaveVoice == nil {
		m.notice = "Voice settings are unavailable in this runtime."
		return nil
	}
	return m.onVoiceSaveVoice(voice)
}

// applyVoiceSaved records a persisted voice preference.
func (m *Model) applyVoiceSaved(msg VoiceSavedMsg) {
	if m == nil {
		return
	}
	if msg.EffectiveVoice != nil {
		m.voicePreference = *msg.EffectiveVoice
	}
	if msg.Err != nil {
		if msg.Saved {
			m.recordVoiceCommandResult("Voice preference was saved, but " + msg.Err.Error())
			return
		}
		m.recordVoiceCommandResult("Failed to save voice: " + msg.Err.Error())
		return
	}
	m.voicePreference = strings.TrimSpace(msg.Voice)
	m.recordVoiceCommandResult("Voice set to " + m.voicePreference + ". Applies to your next voice conversation.")
}

// handleVoiceNotification folds one realtime notification into the local voice
// session and applies the resulting action.
func (m *Model) handleVoiceNotification(notification chatwidget.VoiceNotification) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if !m.VoiceConversation.Running() {
		// Late transcript events can still arrive after the session ended.
		m.VoiceConversation.ApplyVoiceNotification(notification)
		return nil
	}
	effect := m.VoiceConversation.ApplyVoiceNotification(notification)
	if !effect.Handled {
		return nil
	}
	if effect.Message != "" {
		m.recordVoiceCommandResult(effect.Message)
	}
	var cmd bubbletea.Cmd
	if effect.PublishSDP != "" {
		cmd = m.publishVoiceAnswer(effect.PublishSDP)
	}
	if effect.CloseHelper {
		m.stopVoiceLockWatch()
		m.recordVoiceStopFailure(m.closeVoiceHelper())
	}
	// Rendering is deduplicated, so a completed caption appears exactly once
	// whether it arrived live or while the session was stopping.
	if tick := m.refreshVoiceTranscript(); tick != nil {
		cmd = bubbletea.Batch(cmd, tick)
	}
	return cmd
}

// publishVoiceAnswer hands the remote answer to the local helper. Without a
// wired helper the answer is recorded as unapplied rather than silently kept.
func (m *Model) publishVoiceAnswer(answer string) bubbletea.Cmd {
	if m.onVoiceApplyAnswer == nil {
		m.recordVoiceCommandResult("Voice answer received but no local helper is wired.")
		return nil
	}
	// Restore the remembered microphone state before audio can flow, matching
	// the Rust restore that precedes negotiation completion.
	_ = m.applyVoiceMicrophoneMute()
	return m.onVoiceApplyAnswer(m.VoiceConversation.ThreadID, m.VoiceConversation.AttemptID, answer)
}

// applyVoiceMicrophoneMute pushes the remembered microphone state to the
// running helper. Without a helper or a wired runtime it is a no-op.
func (m *Model) applyVoiceMicrophoneMute() error {
	if m.onVoiceSetMicrophoneMuted == nil || !m.VoiceConversation.Running() {
		return nil
	}
	return m.onVoiceSetMicrophoneMuted(m.VoiceConversation.MicrophoneMuted)
}

// toggleVoiceMicrophoneFromKey mirrors the Rust shortcut: it acts only on a
// running conversation and otherwise leaves the state untouched.
func (m *Model) toggleVoiceMicrophoneFromKey() {
	if m == nil || m.VoiceConversation.Inactive() {
		return
	}
	message := "Microphone unmuted."
	if m.VoiceConversation.ToggleVoiceMicrophone() {
		message = "Microphone muted."
	}
	if err := m.applyVoiceMicrophoneMute(); err != nil {
		message = "Microphone state could not be applied: " + err.Error()
	}
	m.notice = message
}

// handleVoiceAnswerResult records the outcome of applying a remote answer.
func (m *Model) handleVoiceAnswerResult(msg VoiceAnswerResultMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if !m.VoiceConversation.Running() || msg.AttemptID != m.VoiceConversation.AttemptID {
		// A reset while the helper was starting still leaves the helper owning
		// the microphone; Rust aborts that startup and closes it (#52756).
		if !m.VoiceConversation.Running() {
			_ = m.retireVoiceHelper(false)
		}
		return nil
	}
	if msg.Err != nil {
		if msg.Err == voicehost.ConnectionNegotiationTimedOut || msg.Cause == "negotiation_timed_out" {
			outcome := m.VoiceConversation.FailVoiceStartup(true, false)
			m.recordVoiceCommandResult(outcome.Message)
		} else {
			m.VoiceConversation.RecordVoiceFailureCause(msg.Cause)
			m.VoiceConversation.BeginVoiceStop()
			message := msg.Message
			if message == "" {
				message = "Voice connection failed: " + msg.Err.Error()
			}
			m.recordVoiceCommandResult(message)
		}
		// The failure above is more specific than a control-channel error, so a
		// failed stop request must not replace it (Rust #52756).
		_ = m.retireVoiceHelper(true)
		return nil
	}
	m.VoiceConversation.MarkVoiceWebRTCConnected()
	if m.VoiceConversation.Phase != chatwidget.VoicePhaseActive {
		return nil
	}
	// Levels are sampled only while the session is live.
	m.sampleVoicePeaks()
	return voiceMeterTickCmd()
}

// sampleVoicePeaks refreshes the rendered meters from the local helper.
func (m *Model) sampleVoicePeaks() {
	if m == nil || m.onVoicePeaks == nil {
		return
	}
	microphone, speaker := m.onVoicePeaks()
	m.VoiceConversation.SetVoiceAudioState(microphone, speaker)
	m.pushVoiceMeterSample(microphone, speaker)
}

// voiceMeterSample is one rendered meter frame.
type voiceMeterSample struct {
	microphone uint8
	speaker    uint8
}

// pushVoiceMeterSample records one intensity pair for the voice strip. Quiet
// samples scroll into the history like any other frame, so earlier activity
// stays visible until it ages out (Rust #44928) instead of being cleared by the
// first silent frame on that channel. Reduced motion keeps the history empty
// because the strip cannot render it and a meter-only sample must not repaint
// the footer (Rust #46835).
func (m *Model) pushVoiceMeterSample(microphonePeak uint16, speakerPeak uint16) {
	if m == nil {
		return
	}
	if m.VoiceConversation.MicrophoneMuted {
		microphonePeak = 0
	}
	microphone := chatwidget.VoiceMeterIntensity(microphonePeak)
	speaker := chatwidget.VoiceMeterIntensity(speakerPeak)
	if speaker > 0 {
		m.speakerActiveUntil = m.currentTime().Add(chatwidget.VoiceSpeakerActivityHold)
	}
	// Rust #46835 skips footer updates caused solely by audio-meter changes
	// while animations are disabled. The Go strip derives its meter row from
	// this history, so a reduced-motion sample has no rendered effect: keep
	// the peaks and the speaker hold current and stop mutating render state
	// on every tick.
	if !m.animationsEnabled {
		return
	}
	if len(m.audioMeterHistory) >= chatwidget.VoiceMeterHistoryCapacity {
		m.audioMeterHistory = m.audioMeterHistory[1:]
	}
	m.audioMeterHistory = append(m.audioMeterHistory, voiceMeterSample{microphone: microphone, speaker: speaker})
}

// stopVoiceConversation ends a running conversation on the user's request and
// classifies a failed stop request (Rust #52756).
func (m *Model) stopVoiceConversation() {
	m.stopVoiceLockWatch()
	m.VoiceConversation.BeginVoiceStop()
	m.recordVoiceCommandResult("Stopping voice conversation.")
	m.recordVoiceStopFailure(m.retireVoiceHelper(true))
}

// closeVoiceHelper retires the local helper and clears the streamed caption,
// reporting a failed app-server stop request.
func (m *Model) closeVoiceHelper() error {
	return m.retireVoiceHelper(true)
}

// retireVoiceHelper tears down the local helper and clears the streamed caption.
// notifyServer asks the app-server to end the session; the disconnect path
// passes false because the shared connection is already gone and the RPC cannot
// succeed (Rust retires local media without another request).
func (m *Model) retireVoiceHelper(notifyServer bool) error {
	m.stopVoiceLockWatch()
	m.VoiceConversation.FinishVoiceLiveTranscripts()
	m.refreshVoiceTranscript()
	m.realtimeHelperAttached = false
	// Answers that never reached the conversation must still be readable, so
	// they are rendered normally instead of being dropped.
	m.restoreUndeliveredVoiceSpeech()
	if m.onVoiceCloseHelper == nil {
		return nil
	}
	return m.onVoiceCloseHelper(notifyServer)
}

// recordVoiceStopFailure mirrors Rust's RealtimeConversationStop failure path:
// the stop request is an app-server request, so a failure records
// app_server_request, resets the session, and reports the error. The failure is
// recorded at most once and never overwrites an earlier, more specific cause.
func (m *Model) recordVoiceStopFailure(err error) {
	if err == nil || !m.VoiceConversation.Running() {
		return
	}
	m.VoiceConversation.RecordVoiceFailureCause(chatwidget.VoiceFailureCauseAppServerRequest)
	m.VoiceConversation.ResetVoiceConversation()
	m.recordVoiceCommandResult("Voice conversation failed: " + err.Error())
	m.refreshVoiceTranscript()
}

// handleAppServerDisconnect mirrors Rust App::begin_reconnect ->
// ChatWidget::pause_for_disconnect: the app-server transport can fail while the
// separate WebRTC helper still sends microphone audio, so the local media is
// retired before the TUI continues offline. The voice session keeps its own
// thread across navigation, so a parked (background) session is covered too.
func (m *Model) handleAppServerDisconnect() {
	if m == nil || !m.VoiceConversation.RecordVoiceDisconnectFailure() {
		return
	}
	_ = m.retireVoiceHelper(false)
	m.VoiceConversation.ResetVoiceConversation()
	m.refreshVoiceTranscript()
}

// deliverVoiceSpeech sends a delegated answer into the realtime conversation.
// Without a speech transport the answer is rendered normally, which keeps it
// visible rather than silently dropped.
func (m *Model) deliverVoiceSpeech(itemID string, text string) bubbletea.Cmd {
	if m.onVoiceAppendSpeech == nil {
		m.VoiceConversation.AcceptVoiceSpeech(itemID)
		m.mergeAssistantFinal(text)
		return nil
	}
	return m.onVoiceAppendSpeech(itemID, text)
}

// handleVoiceSpeechResult records the delivery outcome and restores an answer
// whose delivery failed.
func (m *Model) handleVoiceSpeechResult(msg VoiceSpeechResultMsg) {
	if m == nil {
		return
	}
	if msg.Err == nil {
		m.VoiceConversation.AcceptVoiceSpeech(msg.ItemID)
		return
	}
	text, ok := m.VoiceConversation.RestoreVoiceSpeech(msg.ItemID)
	if ok {
		m.mergeAssistantFinal(text)
	}
	// Rust ChatWidget::on_realtime_error(SpeechDelivery): the delivery failure
	// ends the conversation so the strip cannot stay live without a backend.
	if m.VoiceConversation.BeginVoiceFailure(chatwidget.VoiceFailureCauseSpeechDelivery) {
		_ = m.closeVoiceHelper()
		m.recordVoiceCommandResult("Failed to deliver the voice response.")
	}
	m.refreshTranscript()
}

// restoreUndeliveredVoiceSpeech renders every answer that was queued for speech
// but never delivered.
func (m *Model) restoreUndeliveredVoiceSpeech() {
	if m == nil {
		return
	}
	for _, pending := range m.VoiceConversation.TakeUndeliveredVoiceSpeech() {
		m.mergeAssistantFinal(pending.Text)
	}
}

// refreshVoiceTranscript renders every retained caption that has not been shown
// yet, so a stopped session still leaves its transcript behind, and refreshes
// the animated caption that is still streaming.
func (m *Model) refreshVoiceTranscript() bubbletea.Cmd {
	if m.renderedVoiceTranscripts == nil {
		m.renderedVoiceTranscripts = map[chatwidget.VoiceTranscriptRecord]bool{}
	}
	for _, record := range m.VoiceConversation.Accepted {
		if m.renderedVoiceTranscripts[record] {
			continue
		}
		m.renderedVoiceTranscripts[record] = true
		if record.Role == chatwidget.VoiceTranscriptUser {
			m.noteVoiceUserCaption()
		}
		position := len(m.State.Messages)
		m.applyHistoryCell(m.voiceTranscriptCell(record.Role, record.Text))
		m.retainVoiceCaption(record, position)
	}
	return m.syncLiveVoiceTranscript()
}

// voiceTranscriptCell builds the history cell for one real voice caption.
// Spoken user prompts render with the bold red chevron and assistant captions
// link workspace artifacts (Rust #43676 realtime_transcript_history_cell).
func (m *Model) voiceTranscriptCell(role chatwidget.VoiceTranscriptRole, text string) historycell.HistoryCell {
	if role == chatwidget.VoiceTranscriptUser {
		return historycell.NewSpokenUserPrompt(text)
	}
	return historycell.NewSpokenAssistantCell(text, m.voiceArtifactWorkspace())
}

// voiceArtifactWorkspace reports the local workspace that spoken artifact
// links may use. Rust TrustedWorkspaceFile only links files inside the local
// session workspace, so an SSH session never offers local file links.
func (m *Model) voiceArtifactWorkspace() string {
	if m == nil {
		return ""
	}
	if m.clipboardEnvironmentValue().SSHSession {
		return ""
	}
	return strings.TrimSpace(m.sessionCWD)
}

type retainedVoiceCaption struct {
	record   chatwidget.VoiceTranscriptRecord
	position int
}

func (m *Model) retainVoiceCaption(record chatwidget.VoiceTranscriptRecord, position int) {
	if m == nil || !record.Complete {
		return
	}
	m.retainVoiceCaptionForThread(strings.TrimSpace(m.VoiceConversation.ThreadID), record, position)
}

func (m *Model) retainVoiceCaptionForThread(threadID string, record chatwidget.VoiceTranscriptRecord, position int) {
	if m == nil || !record.Complete || strings.TrimSpace(threadID) == "" || strings.TrimSpace(record.Text) == "" {
		return
	}
	if m.retainedVoiceCaptions == nil {
		m.retainedVoiceCaptions = map[string][]retainedVoiceCaption{}
	}
	captions := append(m.retainedVoiceCaptions[threadID], retainedVoiceCaption{record: record, position: position})
	if len(captions) > chatwidget.VoiceMaxReplayTranscripts {
		captions = captions[len(captions)-chatwidget.VoiceMaxReplayTranscripts:]
	}
	m.retainedVoiceCaptions[threadID] = captions
}

// restoreRetainedVoiceCaptions inserts this thread's completed captions at
// their recorded positions and avoids duplicating a caption already present in
// the server replay.
func (m *Model) restoreRetainedVoiceCaptions(threadID string, messages []codextui.Message) []codextui.Message {
	if m == nil {
		return messages
	}
	captions := m.retainedVoiceCaptions[strings.TrimSpace(threadID)]
	inserted := 0
	for _, caption := range captions {
		text := strings.TrimSpace(caption.record.Text)
		if text == "" || messagesContainVoiceCaption(messages, text) {
			continue
		}
		position := caption.position + inserted
		if position < 0 {
			position = 0
		}
		if position > len(messages) {
			position = len(messages)
		}
		// Restore the caption through the same spoken cells the live path uses,
		// so a thread switch keeps the red chevron and artifact links.
		cell := m.voiceTranscriptCell(caption.record.Role, caption.record.Text)
		width := max(m.width, 20)
		messages = append(messages, codextui.Message{})
		copy(messages[position+1:], messages[position:])
		messages[position] = codextui.Message{
			Role:    codextui.RoleHistory,
			Text:    strings.Join(cell.DisplayLines(width), "\n"),
			RawText: strings.Join(cell.RawLines(), "\n"),
		}
		inserted++
	}
	return messages
}

func messagesContainVoiceCaption(messages []codextui.Message, text string) bool {
	for _, message := range messages {
		if message.Role != codextui.RoleHistory {
			continue
		}
		// Spoken captions carry the marker and, for the assistant, artifact
		// links, so compare the raw transcript and the visible text.
		if strings.TrimSpace(message.RawText) == text || strings.TrimSpace(utils.StripANSI(message.Text)) == text {
			return true
		}
	}
	return false
}

func (m *Model) applyModelSetting(args string) bubbletea.Cmd {
	if message := m.modelPickerUnavailable(); message != "" {
		// Rust #63553 resolve_model_command rejects both the picker and a
		// named model while the provider catalog is unsafe.
		m.notice = message
		m.refreshTranscript()
		return nil
	}
	value := strings.TrimSpace(args)
	if value != "" {
		// Rust #54378: `/model [model] --reasoning <level> --speed <tier>`
		// validates the request and applies it to this session only.
		return m.applyModelCommandArgs(value)
	}
	return m.openModelPicker()
}

func (m *Model) ensureSize() {
	if m.width <= 0 || m.height <= 0 {
		m.resize(firstPositive(m.width, defaultWidth), firstPositive(m.height, defaultHeight))
	}
}

func (m *Model) resize(width int, height int) {
	m.applyLayoutSize(firstPositive(width, defaultWidth), firstPositive(height, defaultHeight))
	defer m.observeTerminalSizeForTelemetry()
	// The startup warnings summary is width-sensitive (Rust reflows it on
	// resize).
	m.renderStartupWarnings()
	m.refreshTranscript()
}

// applyLayoutSize reflows the console-sized widgets without recording a
// terminal-size observation; an inset render resizes the conversation for one
// frame and restores the host's size afterwards (Rust #58718).
func (m *Model) applyLayoutSize(width int, height int) {
	m.width = width
	m.height = height
	// Rust #65216: the transcript and the prompt box narrow to
	// `tui.max_conversation_width` while the frame keeps the terminal's
	// width, so the retained layout already knows the content width.
	contentWidth := m.conversationWidth(width)
	m.transcript.Width = contentWidth
	m.transcript.Height = m.transcriptHeightForLayout()
	// Rust sizes the textarea to the composer width minus the right margin; the
	// prompt gutter is part of the widget's own width.
	composerWidth := max(contentWidth-1, 1)
	m.composer.SetWidth(composerWidth)
	m.composer.SetHeight(m.composerTargetRows())
}

// transcriptHeightForLayout returns the transcript viewport height for the
// current terminal size, modal, and popup state. Rows used by the modal or by
// the composer plus slash/skill popups are reserved so the full view never
// exceeds the terminal height; otherwise the renderer overflows the screen and
// the terminal auto-scrolls the frame.
func (m *Model) transcriptHeightForLayout() int {
	// An owned screen fills the terminal: the transcript takes whatever the
	// bottom pane leaves. A terminal-owned chat instead asks the terminal for
	// ChatWidget::desired_height, so its transcript grows only to the rendered
	// content height and leaves the remaining physical rows untouched.
	rows := max(m.height-m.bottomReservedRows(), 0)
	if m.sidebarRestoreAvailable() {
		rows = max(rows-1, 0)
	}
	if m.ownedScreen {
		return rows
	}
	// Inline mode has no alternate screen to repaint. Keep the frame one row
	// shorter than the terminal when content is tall; otherwise Bubble Tea can
	// wrap the cursor past the margin and duplicate finalized output.
	rows = max(rows-1, 0)
	return min(rows, len(m.transcript.lines))
}

// bottomReservedRows returns the rows the bottom sections occupy below the
// transcript. A modal replaces the composer, popups, and working indicator;
// otherwise those sections are reserved together.
func (m *Model) bottomReservedRows() int {
	return m.bottomReservedRowsExceptVoice() + m.voiceStripRows(m.width)
}

// bottomReservedRowsExceptVoice is bottomReservedRows without the rows the
// composer strip reserves, so the strip's fit check has a terminator.
func (m *Model) bottomReservedRowsExceptVoice() int {
	overlay := ""
	if m != nil && m.shortcutOverlay {
		overlay = m.renderShortcutOverlay()
	}
	overlayRows := 0
	if overlay != "" {
		overlayRows = sectionHeight(overlay)
	}
	return m.bottomReservedRowsExceptVoiceFor(overlay != "", overlayRows)
}

// bottomReservedRowsExceptVoiceFor is bottomReservedRowsExceptVoice with the
// shortcut guide supplied by the caller. The guide measures its sibling
// sections with this form so it can clip itself to the terminal without
// recursing through its own renderer.
func (m *Model) bottomReservedRowsExceptVoiceFor(shortcutOverlayVisible bool, shortcutOverlayRows int) int {
	if m == nil {
		return defaultComposerHeight
	}
	// Mirrors the section order in View(): banner sections, then either the
	// modal/notice surface or the composer stack (gap row, shaded block,
	// status line, footer hint).
	rows := 0
	if bottom := m.renderBottomPane(); bottom != "" {
		rows += sectionHeight(bottom)
	}
	rows++ // ChatWidget's one-row inset above the entire bottom pane.
	if modal := m.renderModal(); modal != "" {
		return rows + sectionHeight(modal)
	}
	if m.noticeRowReplacesComposer() {
		return rows + m.replacedComposerRows()
	}
	if working := m.renderWorkingIndicator(); working != "" {
		rows += sectionHeight(working)
	}
	if hook := m.renderHookStatus(m.currentTime()); hook != "" && !m.statusRowVisible() {
		rows += sectionHeight(hook)
	}
	rows += shortcutOverlayRows
	rows += m.popupRowCount()
	rows += m.composerSectionRowsExceptVoice() // shaded block: content + two pad rows
	rows += m.statusLineSectionRows()
	return rows + m.trailingBottomRowsExceptVoice()
}

// trailingBottomRows counts the optional rows View paints after the composer
// (or after the surface that replaced it) plus the passive footer hint.
func (m *Model) trailingBottomRows() int {
	return m.trailingBottomRowsExceptVoice() + m.voiceStripRows(m.width)
}

// trailingBottomRowsExceptVoice is trailingBottomRows without the composer
// strip, which now renders inside the composer block.
func (m *Model) trailingBottomRowsExceptVoice() int {
	footerLine, footerAlreadyStyled := "", false
	footerVisible := false
	if !m.composerSurfaceSuppressed() {
		footerLine, footerAlreadyStyled = m.footerHelpLine()
		footerVisible = m.shouldRenderFooterHintRow(m.statusLineContent(), footerLine)
	}
	sideOnFooter := footerVisible && m.footerRowCarriesSideLabel(footerLine, footerAlreadyStyled)
	sideLabel := strings.TrimSpace(m.visibleSideContextLabel())
	sideBase := strings.TrimSpace(m.sideContextLabel())
	notice := strings.TrimSpace(m.notice)
	rows := 0
	if notice != "" && !(sideOnFooter && notice == sideBase) {
		rows++
	}
	if sideLabel != "" && sideLabel != notice && !sideOnFooter {
		rows++
	}
	if agentLabel := strings.TrimSpace(m.activeAgentLabel); agentLabel != "" && agentLabel != strings.TrimSpace(m.notice) {
		rows++
	}
	if m.ideContext.Enabled && !(footerVisible && strings.Contains(m.footerIndicatorLineVisible(), "IDE context")) {
		rows++
	}
	if footerVisible {
		rows++
	}
	return rows
}

// composerSurfaceSuppressed reports whether a dialog or a notice replaced the
// composer; Rust renders no passive footer hint in that case.
func (m *Model) composerSurfaceSuppressed() bool {
	if m == nil {
		return false
	}
	return m.renderModal() != "" || m.noticeRowReplacesComposer()
}

// noticeRowReplacesComposer reports whether View() renders a notice in place of
// the composer (external editor, Windows sandbox setup, warnings viewer, or a
// read-only thread).
func (m *Model) noticeRowReplacesComposer() bool {
	if m == nil {
		return false
	}
	return m.editorActive || m.windowsSandboxSetupActive || m.warningsView != nil || m.readOnlyThread
}

// replacedComposerRows returns the row count of the notice that replaces the
// composer, plus the trailing footer rows.
func (m *Model) replacedComposerRows() int {
	rows := 0
	switch {
	case m.editorActive:
		rows = 1
	case m.windowsSandboxSetupActive:
		rows = sectionHeight(m.renderWindowsSandboxSetupStatus())
	case m.warningsView != nil:
		rows = sectionHeight(m.renderWarningsView(m.width))
	default:
		rows = sectionHeight(m.renderReadOnlyThreadNotice())
	}
	return rows + m.trailingBottomRows()
}

// popupRowCount returns the number of rows the slash and skill popups
// currently occupy in the rendered view.
func (m *Model) popupRowCount() int {
	return m.slashPopupRows() + m.skillPopupRows()
}

// syncTranscriptHeight recomputes the transcript height for the current popup
// state, which can change between window resizes.
func (m *Model) syncTranscriptHeight() {
	if m == nil {
		return
	}
	m.transcript.Height = m.transcriptHeightForLayout()
}

func (m *Model) transcriptExpandedCacheVariant(revealViewedImages bool) string {
	variant := fmt.Sprintf("expanded|%s|%t", m.transcriptImageProtocol(), revealViewedImages)
	if m != nil && m.cloudDocuments {
		variant = "cloud-documents:" + variant
	}
	return variant
}

func (m *Model) transcriptCacheVariant() string {
	variant := fmt.Sprintf("main|%s|%t", m.transcriptImageProtocol(), m.transcriptDisclosureLayoutEnabled())
	if m != nil && m.cloudDocuments {
		variant = "cloud-documents:" + variant
	}
	return variant
}

func (m *Model) transcriptRenderCached(state *codextui.State, width int) (string, [][2]int, []string) {
	if state == nil {
		return "No messages yet.", nil, []string{"No messages yet."}
	}
	cache := &m.transcriptMessages
	if m.collapseTurnDetails && m.ownedScreen && !m.rawOutput {
		if collapsed := CollapseTurnDetails(state.Messages, m.transcriptActivityExpanded); collapsed != nil {
			shadow := *state
			shadow.Messages = collapsed
			state = &shadow
			cache = nil
		}
	}
	content, ranges, plans, lines := renderTranscriptLayout(
		cache,
		state,
		m.rawOutput,
		width,
		m.activeTUITheme(),
		false,
		nil,
		m.sessionCWD,
		m.showRawReasoning,
		m.transcriptImageResolver(width, false),
		m.transcriptDisclosureLayoutEnabled(),
		m.ownedScreen && !m.rawOutput,
		m.transcriptCacheVariant(),
	)
	m.transcriptImagePlans = plans
	return content, ranges, lines
}

// transcriptRenderRowsCached is the per-frame streaming projection. It keeps
// the authoritative rows and skips joining them into one transcript string.
func (m *Model) transcriptRenderRowsCached(state *codextui.State, width int) ([][2]int, []string, uint64, bool) {
	if state == nil {
		return nil, []string{"No messages yet."}, 0, false
	}
	cache := &m.transcriptMessages
	if m.collapseTurnDetails && m.ownedScreen && !m.rawOutput {
		collapsed := CollapseTurnDetails(state.Messages, m.transcriptActivityExpanded)
		if collapsed != nil {
			shadow := *state
			shadow.Messages = collapsed
			state = &shadow
			cache = nil
		}
	}
	_, ranges, plans, lines, generation, reused := renderTranscriptLayoutRows(
		cache,
		state,
		m.rawOutput,
		width,
		m.activeTUITheme(),
		false,
		nil,
		m.sessionCWD,
		m.showRawReasoning,
		m.transcriptImageResolver(width, false),
		m.transcriptDisclosureLayoutEnabled(),
		m.ownedScreen && !m.rawOutput,
		m.transcriptCacheVariant(),
	)
	m.transcriptImagePlans = plans
	return ranges, lines, generation, reused
}

// renderTranscriptWithExpandedMessages renders the main transcript with the
// active disclosure expansion and publishes its image placements.
func (m *Model) renderTranscriptWithExpandedMessages(state *codextui.State, width int, expanded map[int]bool, revealViewedImages bool) (string, [][2]int, []string) {
	if m == nil || state == nil {
		return "No messages yet.", nil, []string{"No messages yet."}
	}
	cache := &m.transcriptMessages
	if m.collapseTurnDetails && m.ownedScreen && !m.rawOutput {
		expandedState := func(index int) bool {
			return m.transcriptActivityExpanded(index) || (expanded != nil && expanded[index])
		}
		collapsed := CollapseTurnDetails(state.Messages, expandedState)
		if collapsed != nil {
			shadow := *state
			shadow.Messages = collapsed
			state = &shadow
			cache = nil
		}
	}
	content, ranges, plans, lines := renderTranscriptLayout(
		cache,
		state,
		m.rawOutput,
		width,
		m.activeTUITheme(),
		false,
		expanded,
		m.sessionCWD,
		m.showRawReasoning,
		m.transcriptImageResolver(width, revealViewedImages),
		m.transcriptDisclosureLayoutEnabled(),
		m.ownedScreen && !m.rawOutput,
		m.transcriptExpandedCacheVariant(revealViewedImages),
	)
	m.transcriptImagePlans = plans
	return content, ranges, lines
}

func (m *Model) refreshTranscript() {
	if m == nil {
		return
	}
	m.retainCurrentInlineMarkdownImageRequests()
	// Rust cancels a hidden preview's PRIMARY claim on idle draws, before the
	// frame that stops painting it.
	m.cancelHiddenSidebarDocumentPrimary()
	if m.activityFollow {
		m.transcriptUnseenActivity = false
	}
	defer m.publishTranscriptImages()
	m.transcript.Height = m.transcriptHeightForLayout()
	if m.mainFind.active() {
		m.refreshMainTranscriptFindIfNeeded()
		content, line := m.renderMainTranscriptFindContent()
		m.lastTranscriptContent = content
		m.lastTranscriptContentDirty = false
		m.lastTranscriptLayoutGenerationSet = false
		m.transcript.SetContent(content)
		m.recordTranscriptDisclosureHitsFromContent(m.State, content, nil)
		if line >= 0 {
			m.scrollTranscriptToLine(line)
		}
		m.lastTranscriptHeight = m.transcript.Height
		return
	}
	if m.activityFocus.active {
		index := m.focusedTranscriptActivityIndex()
		if index < 0 {
			if len(m.activityFocus.focusedIDs) == 0 {
				index = m.nearestTranscriptActivityIndex()
				if index >= 0 {
					m.setFocusedTranscriptActivity(index)
				}
			} else {
				m.activityFocus.active = false
			}
		}
		if index < 0 {
			m.activityFocus.active = false
		} else {
			content, ranges, _ := m.renderTranscriptActivityContent()
			m.lastTranscriptContent = content
			m.lastTranscriptContentDirty = false
			m.lastTranscriptLayoutGenerationSet = false
			m.transcript.SetContent(content)
			m.recordTranscriptDisclosureHitsFromContent(m.State, content, ranges)
			m.lastTranscriptHeight = m.transcript.Height
			return
		}
	}
	// Capture the reader's anchor before rendering: streaming reuses the
	// layout's row slices in place, so the painted rows may be rewritten.
	wasAtBottom := m.activityFollow || m.transcript.AtBottom()
	var anchor transcriptScrollAnchor
	if !wasAtBottom {
		anchor = captureTranscriptScrollAnchorRows(m.transcript.lines, m.transcript.YOffset, m.transcript.Height)
	}
	ranges, rows, generation, layoutReused := m.transcriptRenderRowsCached(m.State, m.transcript.Width)
	extraKey := ""
	if expanded := m.expandedTranscriptActivityMessages(); len(expanded) > 0 {
		_, ranges, rows = m.renderTranscriptWithExpandedMessages(m.State, m.transcript.Width, expanded, true)
		generation = m.transcriptMessages.layoutGeneration
		layoutReused = false
	}
	// Rust #48352: once a turn finished with a final answer and the cadence
	// allows it, a completion tip renders in the transcript (four columns are
	// reserved for its "  └ " prefix) until the next turn replaces it.
	if m.completionTipAllowed() && len(rows) > 0 {
		if tip, ok := m.turnTips.completionTip(m.transcript.Width-4, m.keymapConfig, m.activeTUITheme(), m.sessionCWD); ok {
			// Trailing newlines can be reserved image rows; never trim them
			// into the completion tip's row.
			rows = append(rows, "  \u2514 "+tip)
			extraKey += "completion:" + tip + "\x00"
			m.turnTips.acknowledge(turnTipSurfaceCompletion)
		}
	}
	// Rust #43656 keeps the streaming caption below the settled transcript and
	// replaces it with an ordinary history cell once the caption is sealed.
	if live := m.liveVoiceTranscriptLines(m.transcript.Width); len(live) > 0 {
		if m.State == nil || len(m.State.Messages) == 0 {
			rows = append([]string(nil), live...)
		} else {
			rows = append(rows, live...)
		}
		extraKey += "live:" + strings.Join(live, "\n")
	} else if m.recapTailSpacingNeeded() {
		rows = append(rows, "")
		extraKey += "recap"
	}
	// Rust's owned TranscriptView follows the latest row with one empty tail
	// row while the plan implementation picker owns the bottom pane. Keeping
	// that row inside the transcript (in addition to the bottom-pane inset)
	// advances an overflowing viewport past the previous turn's completion
	// footer instead of leaving stale metadata above the picker.
	if m.ownedScreen && m.modal != nil && m.modal.inlinePicker && m.modal.id == chatwidget.PlanImplementationViewID {
		rows = append(rows, "")
		extraKey += "plan-picker-tail"
	}
	layoutChanged := !layoutReused || !m.lastTranscriptLayoutGenerationSet || generation != m.lastTranscriptLayoutGeneration
	extraChanged := !m.lastTranscriptExtraKeySet || extraKey != m.lastTranscriptExtraKey
	if !layoutChanged && !extraChanged {
		if m.activityFollow && m.transcript.Height != m.lastTranscriptHeight {
			m.transcript.GotoBottom()
		}
		m.lastTranscriptHeight = m.transcript.Height
		return
	}
	// Rust keeps disclosure controls inside the cached TextLayout, so an
	// unchanged transcript never re-scans its rows for hit regions.
	m.recordTranscriptDisclosureHits(m.State, rows, ranges)
	revision := uint64(0)
	if m.State != nil {
		revision = m.State.MessagesRevision
	}
	if !wasAtBottom && m.transcriptSeenRevisionSet && revision != m.transcriptSeenRevision {
		m.transcriptUnseenActivity = true
	}
	m.transcriptSeenRevision = revision
	m.transcriptSeenRevisionSet = true
	m.transcript.SetLines(rows)
	m.lastTranscriptContentDirty = true
	m.lastTranscriptLayoutGeneration = generation
	m.lastTranscriptLayoutGenerationSet = true
	m.lastTranscriptExtraKey = extraKey
	m.lastTranscriptExtraKeySet = true
	if wasAtBottom {
		m.transcript.GotoBottom()
	} else {
		maxOffset := max(len(rows)-m.transcript.Height, 0)
		m.transcript.SetYOffset(restoreTranscriptScrollAnchorRows(rows, anchor, maxOffset))
	}
	m.lastTranscriptHeight = m.transcript.Height
}

// transcriptContent materializes the painted rows only when a caller needs the
// contiguous transcript text (find, export, tests). Streaming follow frames
// deliberately leave it dirty instead of rebuilding megabytes per token.
func (m *Model) transcriptContent() string {
	if m == nil {
		return ""
	}
	if m.lastTranscriptContentDirty {
		m.lastTranscriptContent = strings.Join(m.transcript.lines, "\n")
		m.lastTranscriptContentDirty = false
	}
	return m.lastTranscriptContent
}

// reserveRecapTailSpacing keeps one blank layout row below a trailing recap.
// The row belongs to the owned transcript viewport rather than message
// content, so it is added after rendering and never enters selectable text.
// Rust #47355 omits it for inline output, tiny viewports, or a following live
// or completed message.
func (m *Model) reserveRecapTailSpacing(content string) string {
	if strings.TrimSpace(content) == "" || !m.recapTailSpacingNeeded() {
		return content
	}
	return content + "\n"
}

func (m *Model) recapTailSpacingNeeded() bool {
	if m == nil || m.State == nil || !m.ownedScreen || m.rawOutput || m.transcript.Height <= 1 {
		return false
	}
	if m.Transcript.activeAssistantDeltaItemID != "" || strings.EqualFold(strings.TrimSpace(m.State.Status), "running") {
		return false
	}
	index := m.lastVisibleTranscriptMessageIndex()
	if index < 0 || !m.State.Messages[index].Recap {
		return false
	}
	return true
}

// lastVisibleTranscriptMessageIndex skips entries the owned live transcript
// does not render: transcript-only reasoning and the retained startup tip.
func (m *Model) lastVisibleTranscriptMessageIndex() int {
	if m == nil || m.State == nil {
		return -1
	}
	for index := len(m.State.Messages) - 1; index >= 0; index-- {
		message := m.State.Messages[index]
		if message.TranscriptOnly || (message.StartupTip && strings.TrimSpace(message.Text) != "") {
			continue
		}
		if strings.TrimSpace(message.Text) != "" {
			return index
		}
	}
	return -1
}

func (m *Model) openTranscriptOverlay() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.transcriptSelection.clear()
	m.ensureSize()
	if m.overlay == nil {
		content, ranges := m.renderTranscriptOverlayRanged()
		m.overlay = chatwidget.NewTranscriptOverlay(m.width, m.height, content)
		m.overlay.SetMessageRanges(ranges)
		m.overlay.OnOpenLink = m.openTranscriptOverlayLink
		m.syncOverlayFindVim()
		m.seedOverlayMouseScrollSpeed()
		m.overlayTranscript = true
	} else {
		m.overlayTranscript = true
		m.syncTranscriptOverlay()
		m.syncOverlayFindVim()
	}
	m.overlayMouseCapture = mouseCaptureEnabled
	m.overlay.SetHints(
		"\u2191/\u2193 to scroll \u00b7 pgup/pgdn to page \u00b7 home/end to jump",
		m.pagerActionsHint(),
	)
	return m.openPagerTerminalMode()
}

// openTranscriptFind starts Find in the owned transcript. Rust #50045 searches
// the full sources while keeping the transcript compact and temporarily
// expanding only the selected message. The pager overlay keeps its own find bar
// when it is already open.
func (m *Model) openTranscriptFind() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.beginMainTranscriptFind()
	return nil
}
func (m *Model) closeTranscriptOverlay() bubbletea.Cmd {
	if m == nil || m.overlay == nil {
		return nil
	}
	wasBacktrack := m.backtrack.OverlayPreviewActive
	m.overlay = nil
	m.overlayTranscript = false
	m.overlayMouseCapture = mouseCaptureInherit
	m.sessionTranscriptThreadID = ""
	m.sessionTranscriptRevision = ""
	m.sessionTranscriptReady = false
	m.backtrack.OverlayPreviewActive = false
	if wasBacktrack {
		// Rust close_transcript_overlay: a closed preview clears all backtrack
		// state so a later Esc starts over instead of resuming a stale selection.
		m.resetBacktrackState()
	}
	m.overlayAltScreen = false
	// Restore the wheel-to-terminal policy once the overlay is gone. An owned
	// transcript keeps 1007 disabled; an inline pager returns to whatever mode
	// the terminal started with (Rust #61697).
	m.configureAlternateScrollForSurface()
	return nil
}

func (m *Model) openPagerTerminalMode() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	// Rust parity: temporary overlay surfaces render on the alternate screen.
	// When the overlay owns the mouse (transcript and usage pagers, #57284) the
	// wheel arrives as mouse events; static pagers leave gestures to the
	// terminal and use alternate scroll so the wheel still pages the overlay.
	// `--no-alt-screen` keeps the overlay inline.
	capture := m.overlayMouseCapture.captures(m.ownedScreen)
	if !m.noAltScreen {
		m.overlayAltScreen = true
	}
	m.configureAlternateScroll(!capture)
	return nil
}

// setAlternateScroll toggles the terminal's alternate-scroll mode (DEC private
// mode 1007). When enabled, the terminal translates the mouse wheel into
// up/down key presses instead of scrolling the scrollback, letting the overlay
// scroll without capturing the mouse. The write is serialized through the pet
// runtime output mutex so it never interleaves with frame text.
func (m *Model) setAlternateScroll(enabled bool) {
	_ = m.writeAlternateScrollMode(enabled)
}

func (m *Model) syncTranscriptOverlay() {
	if m == nil || m.overlay == nil {
		return
	}
	m.overlay.Resize(m.width, m.height)
	if !m.overlayTranscript {
		return
	}
	content, ranges := m.renderTranscriptOverlayRanged()
	if content != m.overlay.Content() {
		m.overlay.SetContent(content)
	}
	m.overlay.SetMessageRanges(ranges)
	// Rust transcript_view::prompt_header: keep the first visible answer's
	// prompt on the row above the content.
	m.syncOverlayPinnedHeader()
	if m.backtrack.OverlayPreviewActive {
		m.refreshBacktrackHighlight()
	}
}

// renderTranscriptOverlayCached renders the expanded transcript overlay
// content, reusing per-message display lines so a streaming tail does not
// re-render the whole history. It always recomputes the joined content so
// direct in-place message mutations are reflected even when the state revision
// was not bumped.
func (m *Model) renderTranscriptOverlayCached() string {
	if m == nil {
		return ""
	}
	content, _ := m.renderTranscriptOverlayRanged()
	return content
}

// renderTranscriptOverlayRanged renders the overlay content together with each
// message's content-row range, so the pager can bound Markdown blocks per
// message (#63047).
func (m *Model) renderTranscriptOverlayRanged() (string, [][2]int) {
	if m == nil {
		return "", nil
	}
	expandedHistory := true
	if m.backtrack.OverlayPreviewActive {
		expandedHistory = m.browsingDetails
	}
	view, cache := m.overlayTranscriptView()
	if m.cloudDocuments {
		var content string
		var ranges [][2]int
		markdown.WithDocumentLinks(markdown.DocumentLinksCloud, func() {
			content, ranges = renderTranscriptMessagesWithRanges(cache, view, m.rawOutput, m.width, m.activeTUITheme(), expandedHistory, m.sessionCWD, m.showRawReasoning)
		})
		return content, ranges
	}
	return renderTranscriptMessagesWithRanges(cache, view, m.rawOutput, m.width, m.activeTUITheme(), expandedHistory, m.sessionCWD, m.showRawReasoning)
}

// overlayTranscriptView returns the conversation the full-screen transcript
// renders together with its per-message cache. Rust #60554/#60556 folds each
// completed turn's consecutive tool activity into one disclosure row when
// `tui.collapse_turn_details` is enabled; the source state is never mutated and
// the folded presentation renders without the cache (which is keyed to the
// source conversation).
func (m *Model) overlayTranscriptView() (*codextui.State, *transcriptMessageCache) {
	if m == nil || m.State == nil || !m.collapseTurnDetails {
		if m == nil {
			return nil, nil
		}
		return m.State, &m.overlayMessages
	}
	collapsed := CollapseTurnDetails(m.State.Messages, m.transcriptActivityExpanded)
	if collapsed == nil {
		return m.State, &m.overlayMessages
	}
	shadow := *m.State
	shadow.Messages = collapsed
	return &shadow, nil
}

func (m *Model) activeTUITheme() string {
	if m == nil {
		return ""
	}
	if m.modal != nil && m.modal.themePicker != nil {
		if themeID := strings.TrimSpace(m.modal.themePicker.PreviewThemeID()); themeID != "" {
			return themeID
		}
	}
	return effectiveThemeIDTea(m.tuiTheme)
}

func (m *Model) updateTranscriptOverlayKey(msg keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.overlay == nil {
		return nil
	}
	keySpec := keySpecFromKeyMsg(msg)
	// Rust transcript_view::search owns the keyboard while the find bar is open;
	// the pager keymap only sees the keys the bar declines (paging while editing).
	if handled, cmd := m.overlay.HandleFindKey(msg); handled {
		return cmd
	}
	if m.overlay.SelectionActive() {
		// Rust transcript selection owns every key while active; fixed selection
		// controls take precedence over remapped pager shortcuts (#57224), except
		// an active-layout binding/chord claimed by #71421.
		return m.updateOverlaySelectionKey(msg)
	}
	if m.overlayTranscript {
		if handled, cmd := m.handleKeyChordKey(keySpec, m.currentTime()); handled {
			return cmd
		}
		if handled, cmd := m.handleLeaderChordKey(keySpec, selectTranscriptOnly); handled {
			return cmd
		}
		if m.keyMatches("global", "select_transcript", keySpec) {
			m.overlay.BeginSelection()
			return nil
		}
	}
	// Rust app_backtrack: with the *transcript* overlay open, Esc begins the
	// backtrack preview; once the preview is active, Esc/Left step to an older
	// prompt, Right steps to a newer one, and Enter confirms the highlighted
	// prompt. Other pagers (/diff, the resume picker's session transcript) keep
	// their own keymap instead.
	if !m.overlayTranscript {
		return m.updatePagerOverlayKey(msg)
	}
	if msg.Type == keymsg.KeyEsc {
		// Rust #47320 (app_backtrack/legacy_input.rs): a conversation locked by
		// another app closes the transcript overlay instead of starting a
		// backtrack preview, and the retained draft stays untouched.
		if m.externalWriterView() {
			return m.closeTranscriptOverlay()
		}
		if m.backtrack.OverlayPreviewActive {
			// Rust #46739: Escape leaves browsing and restores the original
			// reading position; prompt movement belongs to Left/Right.
			return m.cancelTranscriptBrowsing()
		}
		m.beginOverlayBacktrackPreview()
		return nil
	}
	if m.backtrack.OverlayPreviewActive {
		// Rust #46739: the configured open_transcript action toggles detailed
		// cells without cancelling browsing (it wins over pager.close_transcript).
		if m.keyMatches("global", "open_transcript", keySpec) {
			m.setBrowsingDetails(!m.browsingDetails)
			return nil
		}
		switch msg.Type {
		case keymsg.KeyLeft:
			m.stepBacktrackAndHighlight(false)
			return nil
		case keymsg.KeyRight:
			m.stepBacktrackAndHighlight(true)
			return nil
		case keymsg.KeyEnter:
			return m.confirmOverlayBacktrack()
		}
		if !m.keyClaimedByPager(keySpec) {
			switch keySpec {
			case "h":
				m.stepBacktrackAndHighlight(false)
				return nil
			case "l":
				m.stepBacktrackAndHighlight(true)
				return nil
			}
		}
	}
	return m.updatePagerOverlayKey(msg)
}

// markOverlayCloudHistoryPrefetch mirrors owned Rust transcript viewing:
// an upward pager action lifts the bounded Cloud viewport refill limit.
func (m *Model) markOverlayCloudHistoryPrefetch(action string) {
	if m == nil || m.overlay == nil || !m.overlayTranscript {
		return
	}
	switch action {
	case chatwidget.PagerScrollUp, chatwidget.PagerPageUp, chatwidget.PagerHalfPageUp, chatwidget.PagerJumpTop:
		m.markCloudHistoryPrefetch()
	}
}

// updatePagerOverlayKey applies the pager keymap to an open overlay.
func (m *Model) updatePagerOverlayKey(msg keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.overlay == nil {
		return nil
	}
	keySpec := keySpecFromKeyMsg(msg)
	// Rust app_backtrack/legacy_input.rs:34 (pager.find -> begin_search): the
	// transcript pager opens its find bar. Other pagers (diff, session
	// transcript) have no find bar in Go (§T13).
	if m.overlayTranscript && m.keyMatches("pager", chatwidget.PagerFind, keySpec) {
		m.overlay.BeginFind()
		return nil
	}
	if m.keyMatches("pager", "close", keySpec) || m.keyMatches("pager", "close_transcript", keySpec) {
		return m.closeTranscriptOverlay()
	}
	actions := []string{
		chatwidget.PagerScrollUp,
		chatwidget.PagerScrollDown,
		chatwidget.PagerPageUp,
		chatwidget.PagerPageDown,
		chatwidget.PagerHalfPageUp,
		chatwidget.PagerHalfPageDown,
		chatwidget.PagerJumpTop,
		chatwidget.PagerJumpBottom,
	}
	for _, action := range actions {
		if m.keyMatches("pager", action, keySpec) {
			m.overlay.ApplyPagerAction(action)
			m.markOverlayCloudHistoryPrefetch(action)
			return nil
		}
	}
	return nil
}

func (m *Model) updateTranscriptOverlayMouse(msg mousemsg.MouseMsg) bubbletea.Cmd {
	if m == nil || m.overlay == nil {
		return nil
	}
	if m.overlay.OnOpenLink == nil {
		m.overlay.OnOpenLink = m.openTranscriptOverlayLink
	}
	before := m.overlay.YOffset()
	cmd := m.overlay.Update(msg)
	if m.overlayTranscript && msg.Action == mousemsg.MouseActionPress && m.overlay.YOffset() < before {
		m.markCloudHistoryPrefetch()
	}
	return cmd
}

// overlayMessagesForEnvironment snapshots the message identities that own the
// rows rendered into the transcript overlay. Collapsed turn details are derived
// from the live state, so the first occurrence of an ItemID keeps its Message.
func (m *Model) overlayMessagesForEnvironment() []codextui.Message {
	if m == nil || m.State == nil {
		return nil
	}
	view, _ := m.overlayTranscriptView()
	if view == nil {
		return nil
	}
	return append([]codextui.Message(nil), view.Messages...)
}

func (m *Model) overlayMessageEnvironmentAt(contentRow int) *protocol.MessageFileEnvironment {
	if m == nil || m.State == nil || contentRow < 0 {
		return nil
	}
	_, ranges := m.renderTranscriptOverlayRanged()
	messages := m.overlayRenderedMessages
	if len(messages) == 0 {
		messages = m.overlayMessagesForEnvironment()
	}
	for index, span := range ranges {
		if contentRow >= span[0] && contentRow < span[1] && index < len(messages) {
			return cloneFileEnvironment(messages[index].FileEnvironment)
		}
	}
	return nil
}

func (m *Model) openTranscriptOverlayLinkAt(destination string, contentRow int) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if threadID, ok := codextui.ThreadIDFromLink(destination); ok {
		return m.openThreadLink(threadID)
	}
	var link markdown.SidebarFileLink
	var ok bool
	if m.cloudDocuments {
		markdown.WithDocumentLinks(markdown.DocumentLinksCloud, func() {
			link, ok = markdown.LocalTranscriptFileLink(destination)
		})
	} else {
		link, ok = markdown.LocalTranscriptFileLink(destination)
	}
	if ok {
		_, cmd := m.openDocumentLinkTarget(regionDocumentLink{
			Path:            link.Path,
			Location:        link.Location,
			FileEnvironment: m.overlayMessageEnvironmentAt(contentRow),
		})
		return cmd
	}
	if _, ok := codextui.WebDestination(destination); !ok || m.onOpenURL == nil {
		return nil
	}
	opener := m.onOpenURL
	return func() bubbletea.Msg {
		return OpenURLResultMsg{URL: destination, Err: opener(destination)}
	}
}

// openTranscriptOverlayLink preserves the destination-only callback for
// callers that do not have a painted content row.
func (m *Model) openTranscriptOverlayLink(destination string) bubbletea.Cmd {
	return m.openTranscriptOverlayLinkAt(destination, -1)
}

func (m *Model) copyLastAgentResponse() {
	if m == nil {
		return
	}
	// Rust #43055: /copy prefers the most recent /status output (whole status
	// plus its fields) until another command or turn supersedes it.
	if m.statusCopyTargets != nil {
		targets := m.statusCopyTargets.targets()
		if len(targets) == 0 {
			m.notice = "No status to copy"
			m.addErrorHistoryMessage(m.notice)
			m.refreshTranscript()
			return
		}
		m.openCopyTargetPicker(targets)
		return
	}
	text, ok := chatwidget.LastAssistantMarkdown(m.State.Messages)
	if !ok {
		m.notice = "No agent response to copy"
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return
	}
	// Rust #39997: /copy opens a picker with the whole response plus each fenced
	// code block and blockquote so the user can copy an individual target.
	targets := chatwidget.CopyTargetsFromMarkdown(text)
	if len(targets) == 0 {
		m.notice = "No agent response to copy"
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return
	}
	m.openCopyTargetPicker(targets)
}

// openCopyTargetPicker validates the clipboard and opens the /copy picker
// (Rust #39997/#43055).
func (m *Model) openCopyTargetPicker(targets []chatwidget.CopyTarget) {
	if m == nil || len(targets) == 0 {
		return
	}
	if m.clipboardWrite == nil {
		m.notice = "Copy failed: clipboard is unavailable"
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return
	}
	m.copyTargets = targets
	m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewCopyTargetPickerViewForTargets(targets))
}

func (m *Model) applyCopyTargetModalOption(optionID string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	target, ok := chatwidget.CopyTargetForID(m.copyTargets, optionID)
	if !ok {
		m.notice = "Copy failed: selected target not found"
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return nil
	}
	if m.clipboardWrite == nil {
		m.notice = "Copy failed: clipboard is unavailable"
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return nil
	}
	return m.clipboardWriteCmd(target.Label, target.Text, target.ID == chatwidget.CopyTargetWholeID, false)
}

func (m *Model) clipboardWriteCmd(label string, text string, rich bool, warnings bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.clipboardBusy || (m.clipboardWorker != nil && m.clipboardWorker.isBusy()) {
		return func() bubbletea.Msg {
			return ClipboardBusyMsg{Label: label}
		}
	}
	m.nextClipboardRequestID++
	if m.nextClipboardRequestID == 0 {
		m.nextClipboardRequestID = 1
	}
	requestID := m.nextClipboardRequestID
	m.clipboardBusy = true
	m.pendingClipboardRequest = requestID
	write := m.clipboardWrite
	writeRich := m.clipboardWriteRich
	forward := m.clipboardForward
	environment := m.clipboardEnvironmentValue()
	if m.clipboardWorker == nil {
		m.clipboardWorker = newClipboardWorker()
	}
	worker := m.clipboardWorker
	timeout := m.clipboardSetupTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	task := func() error {
		var err error
		switch {
		case rich && writeRich != nil:
			err = writeRich(markdown.RenderClipboardHTML(text), text)
		case write == nil:
			err = fmt.Errorf("clipboard is unavailable")
		default:
			err = write(text)
		}
		// Rust #52557: forward to attached terminal clients after a successful
		// native copy in tmux, Herdr, or SSH sessions. A failed native write
		// falls back to the terminal for any session, as Rust does.
		if err == nil {
			if codextui.ClipboardForwardingEnabled(environment) {
				_ = forwardClipboardToTerminal(forward, text, environment)
			}
		} else if terminalErr := forwardClipboardToTerminal(forward, text, environment); terminalErr == nil {
			err = nil
		} else {
			err = fmt.Errorf("%v; terminal clipboard: %v", err, terminalErr)
		}
		return err
	}
	result, submitErr := worker.submit(task)
	if submitErr != nil {
		m.clipboardBusy = false
		m.pendingClipboardRequest = 0
		return func() bubbletea.Msg {
			return ClipboardBusyMsg{Label: label}
		}
	}
	return func() bubbletea.Msg {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case err := <-result:
			return ClipboardWriteResultMsg{RequestID: requestID, Label: label, Err: err, Warnings: warnings}
		case <-timer.C:
			return ClipboardWriteResultMsg{
				RequestID: requestID,
				Label:     label,
				Err:       fmt.Errorf("clipboard setup timed out; copy abandoned"),
				Warnings:  warnings,
			}
		}
	}
}

func (m *Model) closeClipboardWorker() {
	if m == nil || m.clipboardWorker == nil {
		return
	}
	_ = m.clipboardWorker.close(time.Second)
	m.clipboardWorker = nil
}

func (m *Model) clipboardEnvironmentValue() codextui.ClipboardEnvironment {
	if m != nil && m.clipboardEnvironment != nil {
		return *m.clipboardEnvironment
	}
	keys := []string{"HERDR_ENV", "SSH_TTY", "SSH_CONNECTION", "TMUX", "TMUX_PANE", "STY"}
	env := make(map[string]string, len(keys))
	for _, key := range keys {
		// Preserve presence separately from value: Rust's var_os checks
		// treat an empty TMUX/STY as a detected multiplexer.
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	return codextui.ClipboardEnvironmentFromMap(env, codextui.IsProbablyWSL())
}

func forwardClipboardToTerminal(forward func(text string, tmux bool) error, text string, environment codextui.ClipboardEnvironment) error {
	if forward == nil {
		forward = func(value string, tmux bool) error {
			if tmux {
				return codextui.WriteTerminalClipboard(value, true)
			}
			return codextui.WriteTerminalClipboardForEnvironment(value, environment)
		}
	}
	tmuxCopy := func(value string) error { return forward(value, true) }
	osc52Copy := func(value string) error { return forward(value, false) }
	return codextui.TerminalClipboardCopyWith(text, environment.TmuxSession, tmuxCopy, osc52Copy)
}

func (m *Model) applyClipboardWriteResult(msg ClipboardWriteResultMsg) {
	if m == nil {
		return
	}
	if msg.RequestID != 0 && msg.RequestID != m.pendingClipboardRequest {
		return
	}
	m.clipboardBusy = false
	m.pendingClipboardRequest = 0
	if msg.Warnings {
		if msg.Err != nil {
			m.warningsFlash = "Copy failed"
		} else {
			m.warningsFlash = "Copied"
		}
		return
	}
	if msg.Label == "composer selection" && m.composerRightClickCopy {
		m.composerRightClickCopy = false
		if msg.Err == nil {
			// Rust #46895: a confirmed right-click copy collapses the editable
			// selection; a failed or unconfirmed copy keeps it highlighted.
			m.composerSelection.clear()
		}
	}
	if msg.Err != nil {
		m.notice = "Copy failed: " + msg.Err.Error()
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return
	}
	m.notice = "Copied " + msg.Label + " to clipboard"
	m.addInfoHistoryMessage(m.notice)
	m.refreshTranscript()
}

const rawOutputModeOnNotice = "Raw output mode on: transcript text is shown for clean terminal selection."
const rawOutputModeOffNotice = "Raw output mode off: rich transcript rendering restored."
const rawOutputUsage = "Usage: /raw [on|off]"

func (m *Model) applyRawOutputCommand(args string) bubbletea.Cmd {
	value := strings.ToLower(strings.TrimSpace(args))
	switch value {
	case "":
		return m.toggleRawOutputMode()
	case "on":
		return m.setRawOutputMode(true)
	case "off":
		return m.setRawOutputMode(false)
	default:
		m.notice = rawOutputUsage
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return nil
	}
}

func (m *Model) toggleRawOutputMode() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	return m.setRawOutputMode(!m.rawOutput)
}

func (m *Model) setRawOutputMode(enabled bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.rawOutput = enabled
	if enabled {
		m.notice = rawOutputModeOnNotice
	} else {
		m.notice = rawOutputModeOffNotice
	}
	m.addInfoHistoryMessage(m.notice)
	m.refreshTranscript()
	if m.overlay != nil {
		m.syncTranscriptOverlay()
	}
	return m.refreshStatusControlsCmd()
}

func (m *Model) applyDiffCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	reader := m.onReadGitDiff
	if reader == nil {
		reader = defaultGitDiffReader
	}
	requestID := m.nextDiffRequest()
	m.pendingDiffRequestID = requestID
	cwd := strings.TrimSpace(m.sessionCWD)
	threadID := m.currentThreadID()
	sidebar := m.openSidebarDiff(requestID, threadID, cwd)
	if !sidebar {
		m.notice = "Computing diff..."
		m.refreshTranscript()
	}
	profile := m.diffPermissionProfileID()
	return func() bubbletea.Msg {
		text, isGitRepo, err := reader(cwd, profile)
		return DiffResultMsg{
			RequestID: requestID,
			ThreadID:  threadID,
			CWD:       cwd,
			Text:      text,
			IsGitRepo: isGitRepo,
			Err:       err,
			Sidebar:   sidebar,
		}
	}
}

func (m *Model) nextDiffRequest() uint64 {
	if m == nil {
		return 0
	}
	m.nextDiffRequestID++
	if m.nextDiffRequestID == 0 {
		m.nextDiffRequestID = 1
	}
	return m.nextDiffRequestID
}

func (m *Model) applyDiffResult(msg DiffResultMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if msg.Sidebar {
		return m.applySidebarDiffResult(msg)
	}
	if m.pendingDiffRequestID != msg.RequestID {
		return nil
	}
	// Rust #63400: an asynchronous diff only opens when the thread and the
	// working directory still match the session that asked for it.
	if msg.ThreadID != "" && msg.ThreadID != m.currentThreadID() {
		return nil
	}
	if msg.CWD != "" && msg.CWD != strings.TrimSpace(m.sessionCWD) {
		return nil
	}
	m.pendingDiffRequestID = 0
	text := strings.TrimRight(msg.Text, "\r\n")
	switch {
	case msg.Err != nil:
		text = "Failed to compute diff: " + msg.Err.Error()
	case !msg.IsGitRepo:
		text = "`/diff` \u2014 _not inside a git repository_"
	case strings.TrimSpace(text) == "":
		text = "No changes detected."
	}
	m.ensureSize()
	// Rust opens `/diff` through Overlay::new_static_with_lines: a static pager
	// anchored at the top with the "/ D I F F" header and the close-only hint.
	m.overlay = chatwidget.NewStaticPagerOverlay(m.width, m.height, text, "D I F F")
	m.seedOverlayMouseScrollSpeed()
	m.overlayTranscript = false
	m.overlayMouseCapture = mouseCaptureDisabled
	return m.openPagerTerminalMode()
}

func defaultGitDiffReader(cwd string, permissionProfile string) (string, bool, error) {
	return codextui.ReadGitDiffWithProfile(context.Background(), codextui.LocalWorkspaceCommandRunner{}, strings.TrimSpace(cwd), permissionProfile)
}

func (m *Model) applyPsCommand() {
	if m == nil {
		return
	}
	m.applyHistoryCell(historycell.NewUnifiedExecProcessesOutput(m.backgroundTerminalDetails()))
	m.notice = ""
}

func (m *Model) applyStopCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.clearBackgroundTerminals()
	m.notice = "Stopping all background terminals."
	m.addInfoHistoryMessage(m.notice)
	m.refreshTranscript()
	if m.onStopBackgroundTerminals != nil {
		return m.onStopBackgroundTerminals()
	}
	return nil
}

// transcriptNavigationKeymapContexts lists the keymap contexts that can be
// active while the main (non-overlay) transcript handles input. Mirrors the
// Rust transcript-navigation gate (app/owned_transcript.rs, PR #50389), which
// consults every active context except the pager; overlay screens own their own
// dispatch and are therefore excluded here just as the pager is excluded there.
// The Vim contexts only become active when Vim composer mode is enabled.
var transcriptNavigationKeymapContexts = map[string]bool{
	"global":   true,
	"chat":     true,
	"composer": true,
	"editor":   true,
}

var transcriptNavigationKeymapVimContexts = map[string]bool{
	"vim_normal":      true,
	"vim_operator":    true,
	"vim_text_object": true,
}

// configuredBindingTakesNavKey reports whether an explicitly configured keymap
// binding on an active main-surface action claims keySpec, in which case the
// transcript must hand the key back to the app instead of scrolling.
//
// This mirrors Rust #50389: an explicitly configured shortcut for an active
// action (including the composer -> global submit/queue fallback) takes
// precedence over transcript navigation, so `composer.submit = page-up` (or
// `global.submit = page-up`) submits the draft. Default bindings never take a
// navigation key, which keeps plain PageUp/PageDown scrolling.
func (m *Model) configuredBindingTakesNavKey(keySpec string) bool {
	if m == nil || keySpec == "" {
		return false
	}
	for _, descriptor := range codextui.KeymapActions(codextui.KeymapActionFilter{FastModeEnabled: true}) {
		if !transcriptNavigationKeymapContexts[descriptor.Context] &&
			!(m.vimMode && transcriptNavigationKeymapVimContexts[descriptor.Context]) {
			continue
		}
		switch descriptor.Action {
		case "find_transcript", "select_transcript", "focus_activity":
			continue
		}
		if _, _, custom := codextui.ResolvedKeymapBindings(m.keymapConfig, descriptor.Context, descriptor.Action); !custom {
			continue
		}
		if m.keyMatches(descriptor.Context, descriptor.Action, keySpec) {
			return true
		}
	}
	return false
}

func (m *Model) applyTranscriptNavigationKey(msg keymsg.KeyMsg) bool {
	if m == nil {
		return false
	}
	switch msg.Type {
	case keymsg.KeyPgUp, keymsg.KeyPgDown, keymsg.KeyHome, keymsg.KeyCtrlHome, keymsg.KeyEnd, keymsg.KeyCtrlEnd:
	default:
		return false
	}
	// Rust #62209: while an expanded question owns the choice list, PageUp and
	// PageDown page the focused choice or move its list selection; the
	// transcript keeps its scroll position until the question view closes.
	if (msg.Type == keymsg.KeyPgUp || msg.Type == keymsg.KeyPgDown) &&
		m.asyncQuestions.Expanded() && m.asyncQuestions.HasOptions() {
		return false
	}
	// Rust #50389: a configured shortcut for an active action wins over
	// transcript navigation, so the key falls through to normal dispatch
	// (submit / queue / interrupt / editor) instead of scrolling.
	if m.configuredBindingTakesNavKey(keySpecFromKeyMsg(msg)) {
		return false
	}
	if msg.Type == keymsg.KeyPgUp || msg.Type == keymsg.KeyPgDown {
		m.applyTranscriptPagerPageKey(msg)
		return true
	}
	switch msg.Type {
	case keymsg.KeyHome, keymsg.KeyCtrlHome:
		m.transcript.GotoTop()
		m.markCloudHistoryPrefetch()
	case keymsg.KeyEnd, keymsg.KeyCtrlEnd:
		m.transcript.GotoBottom()
	}
	m.activityFollow = m.transcript.AtBottom()
	if m.activityFollow {
		m.transcriptUnseenActivity = false
	}
	return true
}

// applyTranscriptPagerPageKey resolves unmodified PageUp/PageDown through the
// pager's scroll bindings, preserving configured single-row/half-page/full-page
// movement and allowing the key to remain unbound (Rust #50396).
func (m *Model) applyTranscriptPagerPageKey(msg keymsg.KeyMsg) {
	if m == nil {
		return
	}
	keySpec := keySpecFromKeyMsg(msg)
	height := max(m.transcript.Height, 1)
	page := max(height-1, 1)
	half := (height + 1) / 2
	actions := []struct {
		name  string
		delta int
	}{
		{"scroll_up", -1},
		{"scroll_down", 1},
		{"page_up", -page},
		{"page_down", page},
		{"half_page_up", -half},
		{"half_page_down", half},
	}
	for _, action := range actions {
		if !m.keyMatches("pager", action.name, keySpec) {
			continue
		}
		if action.delta < 0 {
			m.transcript.ScrollUp(-action.delta)
			m.markCloudHistoryPrefetch()
		} else {
			m.transcript.ScrollDown(action.delta)
		}
		m.activityFollow = m.transcript.AtBottom()
		if m.activityFollow {
			m.transcriptUnseenActivity = false
		}
		return
	}
}

func (m *Model) applyInputHistoryKey(msg keymsg.KeyMsg) bool {
	if m == nil || len(m.inputHistory) == 0 || m.modal != nil || m.slashPopup.Active || m.skillPopup.Active {
		return false
	}
	switch msg.Type {
	case keymsg.KeyUp:
		if !m.inputHistoryActive {
			m.inputHistoryDraft = m.composerText()
			m.inputHistoryDraftElements = m.currentComposerTextElements()
			m.inputHistoryDraftBash = m.composerPrefix == composerPrefixShell
			m.inputHistoryIndex = len(m.inputHistory)
			m.inputHistoryActive = true
		}
		if m.inputHistoryIndex > 0 {
			m.inputHistoryIndex--
		}
		m.setComposerPromptWithMode(m.inputHistory[m.inputHistoryIndex], m.inputHistoryBashAt(m.inputHistoryIndex))
		m.restoreComposerTextElements(m.inputHistory[m.inputHistoryIndex], m.inputHistoryElementsAt(m.inputHistoryIndex))
		m.composer.SetCursorColumn(len(m.composer.Value()))
		return true
	case keymsg.KeyDown:
		if !m.inputHistoryActive {
			return false
		}
		if m.inputHistoryIndex < len(m.inputHistory)-1 {
			m.inputHistoryIndex++
			m.setComposerPromptWithMode(m.inputHistory[m.inputHistoryIndex], m.inputHistoryBashAt(m.inputHistoryIndex))
			m.restoreComposerTextElements(m.inputHistory[m.inputHistoryIndex], m.inputHistoryElementsAt(m.inputHistoryIndex))
		} else {
			m.setComposerPromptWithMode(m.inputHistoryDraft, m.inputHistoryDraftBash)
			m.restoreComposerTextElements(m.inputHistoryDraft, m.inputHistoryDraftElements)
			m.resetInputHistoryNavigation()
		}
		m.composer.SetCursorColumn(len(m.composer.Value()))
		return true
	default:
		if m.inputHistoryActive && msg.Type != keymsg.KeyShiftTab {
			m.resetInputHistoryNavigation()
		}
		return false
	}
}

// applyEditQueuedMessageKey restores the latest queued follow-up into the
// composer for editing, mirroring Rust 2bc43d516e (#38907 "Edit queued
// messages with Vim history-up"):
//
//   - the chat edit_queued_message binding (default shift-left / alt-up)
//     restores whenever queued follow-ups exist and no modal or popup is
//     active;
//   - in Vim normal mode, an empty composer's history-up binding (vim_normal
//     move_up, default k/up) triggers the same restore.
//
// The restored message is removed from the queue, so submitting the edited
// version replaces it instead of creating a duplicate (edit-and-requeue
// cycles keep a single queue entry). Normal history navigation is preserved
// when the composer has text (the empty-composer gate on the Vim path), and
// remapped bindings are honored through the resolved keymap.
func (m *Model) applyEditQueuedMessageKey(msg keymsg.KeyMsg, keySpec string) bool {
	if m == nil || len(m.queued) == 0 || m.modal != nil || m.slashPopup.Active || m.skillPopup.Active {
		return false
	}
	editQueued := m.keyMatches("chat", "edit_queued_message", keySpec)
	vimHistoryUp := m.vimMode && !m.vimInsert && m.composerIsEmpty() && m.keyMatches("vim_normal", "move_up", keySpec)
	if !editQueued && !vimHistoryUp {
		return false
	}
	last := m.queued[len(m.queued)-1]
	if last.ProtectDraftOnRecall && strings.TrimSpace(m.composer.Value()) != "" {
		// Recovered input must not overwrite a live draft (Rust #68767).
		m.notice = "Finish or clear the current draft before editing recovered input."
		m.refreshTranscript()
		return true
	}
	m.queued = m.queued[:len(m.queued)-1]
	// Rust #58412: a queued literal bang keeps its literal text when edited.
	m.setComposerPromptWithMode(last.Request.Prompt, strings.HasPrefix(strings.TrimSpace(last.Request.Prompt), "!") && !last.Request.LiteralInput)
	m.restoreComposerTextElements(last.Request.Prompt, last.Request.TextElements)
	m.composer.SetCursorColumn(len(m.composer.Value()))
	m.attachments = cloneComposerAttachments(last.Request.Attachments)
	m.composerMentionBindings = append([]string(nil), last.Request.MentionBindings...)
	m.slashPopup = slashCommandPopup{}
	m.skillPopup = skillPopupState{}
	m.refreshTranscript()
	return true
}

func (m *Model) resetInputHistoryNavigation() {
	if m == nil {
		return
	}
	m.inputHistoryActive = false
	m.inputHistoryIndex = len(m.inputHistory)
	m.inputHistoryDraft = ""
	m.inputHistoryDraftElements = nil
	m.inputHistoryDraftBash = false
}

func (m *Model) inputHistoryElementsAt(index int) []ComposerTextElement {
	if m == nil || index < 0 || index >= len(m.inputHistoryElements) {
		return nil
	}
	return m.inputHistoryElements[index]
}

// inputHistoryBashAt reports whether a recalled prompt was submitted from shell
// mode (Rust #58412 keeps is_bash_mode with the draft).
func (m *Model) inputHistoryBashAt(index int) bool {
	if m == nil || index < 0 || index >= len(m.inputHistoryBash) {
		return false
	}
	return m.inputHistoryBash[index]
}

func (m *Model) appendAssistantDelta(itemID string, delta string) {
	if m == nil || delta == "" {
		return
	}
	if strings.TrimSpace(itemID) != "" {
		m.Transcript.activeAssistantDeltaTurnID = m.currentTurnID
	}
	m.markSafetyBufferingAgentMessageStarted()
	// Leading whitespace is retained for Markdown indentation, but it has no
	// visible stream surface of its own and therefore must not hide Working
	// (Rust #64018 StreamCore::has_text).
	if strings.TrimSpace(delta) != "" {
		m.hideStatusIndicator()
	}
	m.Transcript.appendAssistantDelta(m.State, itemID, delta, m.width)
	if environment := m.assistantFileEnvironments[strings.TrimSpace(itemID)]; environment != nil {
		m.setAssistantMessageFileEnvironment(itemID, cloneFileEnvironment(environment))
	}
}

func (m *Model) mergeAssistantFinal(text string) {
	if m == nil {
		return
	}
	m.markSafetyBufferingAgentMessageStarted()
	// Rust streaming.rs keeps the row hidden after a final answer completes;
	// the next tool or commentary restores it.
	m.hideStatusIndicator()
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		view.mergeAssistantFinal(m.State, text, m.width)
		output.overlayRefresh = true
	})
	m.flushDeferredSubAgentActivity()
}

func (m *Model) setAssistantMessageFileEnvironment(itemID string, environment *protocol.MessageFileEnvironment) {
	if m == nil || m.State == nil || environment == nil {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return
	}
	changed := -1
	for index := range m.State.Messages {
		message := &m.State.Messages[index]
		if message.Role != codextui.RoleAssistant || strings.TrimSpace(message.ItemID) != itemID {
			continue
		}
		message.FileEnvironment = environment
		if changed < 0 {
			changed = index
		}
	}
	if changed >= 0 {
		m.State.BumpMessagesRevisionFrom(changed)
	}
}

func (m *Model) mergeAssistantFinalForItem(itemID string, text string) {
	if m == nil {
		return
	}
	m.markSafetyBufferingAgentMessageStarted()
	m.hideStatusIndicator()
	// Rust #65808 CorrectFlushedAgentMessage replaces the reply at its retained
	// position inside the ThreadView, keeping the overlay in step with the fix.
	m.updateHistory(func(view *ThreadView, output *historyOutput) {
		view.mergeAssistantFinalForItem(m.State, itemID, text, m.width)
		output.overlayRefresh = true
	})
	m.flushDeferredSubAgentActivity()
}

func (m *Model) insertFinalMessageSeparatorIfNeeded() {
	if m == nil || m.State == nil {
		return
	}
	m.Transcript.insertFinalMessageSeparatorIfNeeded(m.State, m.width, m.currentTurnID)
}

func (m *Model) addBottomLine(line string) {
	if m == nil {
		return
	}
	line = strings.TrimRight(strings.ReplaceAll(line, "\r", " "), " \t")
	if strings.TrimSpace(line) == "" {
		return
	}
	m.bottom = append(m.bottom, line)
	if len(m.bottom) > maxBottomLines {
		m.bottom = m.bottom[len(m.bottom)-maxBottomLines:]
	}
}

func (m *Model) addBottomLines(lines ...string) {
	if m == nil {
		return
	}
	for _, line := range lines {
		m.addBottomLine(line)
	}
}

func (m *Model) renderBottomPane() string {
	if m == nil {
		return ""
	}
	lines := []string{}
	if len(m.attachments) > 0 {
		lines = append(lines, m.renderAttachmentLine())
	}
	// Rust renders the inactive-thread approval notice directly above the
	// pending-input preview (bottom_pane view stack, #58720).
	if pending := m.pendingThreadApprovalLabels(); len(pending) > 0 {
		notice := bottompane.NewPendingThreadApprovals()
		notice.SetThreads(pending)
		lines = append(lines, notice.Rows(max(m.width-2, 4))...)
		if len(m.pendingSteers) > 0 || len(m.rejectedSteers) > 0 || len(m.queued) > 0 || m.asyncQuestionEditorActive() {
			lines = append(lines, "")
		}
	}
	hasAsyncQuestions := m.asyncQuestionEditorActive()
	if len(m.pendingSteers) > 0 || len(m.rejectedSteers) > 0 || len(m.queued) > 0 || hasAsyncQuestions {
		preview := bottompane.NewPendingInputPreview()
		preview.HasQuestions = hasAsyncQuestions
		// Rust #47618: the queued-message hint comes from the configured keymap's
		// primary shortcut and disappears when the action is unbound.
		preview.SetEditBinding(m.resolveAsyncQuestionBinding("chat", "edit_queued_message", "shift+←"))
		preview.PendingSteers = make([]string, 0, len(m.pendingSteers))
		for _, pending := range m.pendingSteers {
			preview.PendingSteers = append(preview.PendingSteers, queuedSubmissionSummary(pending.Request))
		}
		preview.RejectedSteers = make([]string, 0, len(m.rejectedSteers))
		for _, rejected := range m.rejectedSteers {
			preview.RejectedSteers = append(preview.RejectedSteers, queuedSubmissionSummary(rejected.Request))
		}
		preview.QueuedMessages = make([]string, 0, len(m.queued))
		for _, queued := range m.queued {
			preview.QueuedMessages = append(preview.QueuedMessages, queuedSubmissionSummary(queued.Request))
		}
		lines = append(lines, preview.RenderLines(max(m.width-2, 4))...)
	}
	lines = append(lines, m.bottom...)
	lines = append(lines, m.renderAsyncQuestions()...)
	return strings.Join(lines, "\n")
}

func waitForStream(messages <-chan bubbletea.Msg) bubbletea.Cmd {
	if messages == nil {
		return nil
	}
	return func() bubbletea.Msg {
		first, ok := <-messages
		if !ok {
			return streamEnvelopeMsg{Messages: messages, Done: true}
		}
		batch := []bubbletea.Msg{first}
		if !mergeableStreamDelta(first) {
			return streamEnvelopeMsg{Batch: batch, Messages: messages}
		}
		for len(batch) < maxCoalescedStreamDeltas {
			select {
			case next, ok := <-messages:
				if !ok {
					return streamEnvelopeMsg{Batch: batch, Messages: messages, Done: true}
				}
				if merged, ok := coalesceStreamDelta(batch[len(batch)-1], next); ok {
					batch[len(batch)-1] = merged
					continue
				}
				batch = append(batch, next)
				return streamEnvelopeMsg{Batch: batch, Messages: messages}
			default:
				return streamEnvelopeMsg{Batch: batch, Messages: messages}
			}
		}
		return streamEnvelopeMsg{Batch: batch, Messages: messages}
	}
}

const maxCoalescedStreamDeltas = 64

// mergeableStreamDelta reports the narrow case where combining two channel
// messages is semantically identical to applying them in order: assistant text
// for the same item. Tool input and reasoning/plan deltas have their own state
// transitions, so they stay one message per frame.
func mergeableStreamDelta(message bubbletea.Msg) bool {
	event, ok := message.(ThreadEventMsg)
	if !ok || event.Event.Type != "item.delta" || event.Event.Delta == nil {
		return false
	}
	delta := event.Event.Delta
	return delta.ItemID != "" && delta.Text != "" && delta.Input == "" && delta.CallID == ""
}

func coalesceStreamDelta(previous bubbletea.Msg, next bubbletea.Msg) (bubbletea.Msg, bool) {
	previousEvent, ok := previous.(ThreadEventMsg)
	if !ok || !mergeableStreamDelta(previousEvent) {
		return nil, false
	}
	nextEvent, ok := next.(ThreadEventMsg)
	if !ok || !mergeableStreamDelta(nextEvent) {
		return nil, false
	}
	previousDelta := previousEvent.Event.Delta
	nextDelta := nextEvent.Event.Delta
	if strings.TrimSpace(previousEvent.Event.ThreadID) != strings.TrimSpace(nextEvent.Event.ThreadID) ||
		previousEvent.Event.TurnID != nextEvent.Event.TurnID ||
		previousDelta.ItemID != nextDelta.ItemID {
		return nil, false
	}
	mergedEvent := previousEvent.Event
	mergedDelta := *previousDelta
	mergedDelta.Text += nextDelta.Text
	mergedEvent.Delta = &mergedDelta
	return ThreadEventMsg{Event: mergedEvent}, true
}

func renderTranscript(state *codextui.State, raw bool, width int, themeID string) string {
	return renderTranscriptWithHistoryMode(state, raw, width, themeID, false)
}

func renderTranscriptWithHistoryMode(state *codextui.State, raw bool, width int, themeID string, expandedHistory bool) string {
	return renderTranscriptWithCache(nil, state, raw, width, themeID, expandedHistory, "", false)
}

// renderTranscriptWithCache renders the transcript into display lines, reusing
// the per-message cache when a message's render inputs are unchanged. Passing a
// nil cache disables caching and renders the whole history from scratch.
func renderTranscriptWithCache(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, cwd string, showRawReasoning bool) string {
	content, _ := renderTranscriptMessagesWithRanges(cache, state, raw, width, themeID, expandedHistory, cwd, showRawReasoning)
	return content
}

func renderTranscriptWithExpandedMessages(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, expandedMessages map[int]bool, cwd string, showRawReasoning bool) (string, [][2]int) {
	return renderTranscriptMessagesWithRangesAndExpansion(cache, state, raw, width, themeID, expandedHistory, expandedMessages, cwd, showRawReasoning)
}

// renderTranscriptMessagesWithRanges renders the transcript into display lines
// (reusing the per-message cache) and reports each message's 0-based content
// line range. The ranges index the rendered content the transcript overlay
// shows, so a caller can highlight a message in place (Rust pager overlay
// cells).
func renderTranscriptMessagesWithRanges(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, cwd string, showRawReasoning bool) (string, [][2]int) {
	if cache != nil && state != nil {
		entry := cache.rangesOnly
		if entry.valid && entry.width == width && entry.themeID == themeID && entry.raw == raw &&
			entry.expandedHistory == expandedHistory && entry.cwd == cwd && entry.rawReasoning == showRawReasoning &&
			transcriptCacheRevisionCurrent(cache, state) {
			return entry.content, entry.ranges
		}
	}
	content, ranges := renderTranscriptMessagesWithRangesAndExpansion(cache, state, raw, width, themeID, expandedHistory, nil, cwd, showRawReasoning)
	if cache != nil && state != nil {
		cache.rangesOnly = rangesOnlyCacheEntry{
			valid:           true,
			width:           width,
			themeID:         themeID,
			raw:             raw,
			expandedHistory: expandedHistory,
			cwd:             cwd,
			rawReasoning:    showRawReasoning,
			content:         content,
			ranges:          ranges,
		}
	}
	return content, ranges
}

// transcriptCacheRevisionCurrent reports whether the cache was filled for this
// exact state revision. Rust's layout cache trusts the cell revision instead of
// re-fingerprinting every cell, so a streamed frame never scans the whole
// thread just to prove the cache is current.
func transcriptCacheRevisionCurrent(cache *transcriptMessageCache, state *codextui.State) bool {
	return cache != nil && state != nil && cache.revisionValid && cache.messagesState == state && cache.messagesRevision == state.MessagesRevision
}

func renderTranscriptMessagesWithRangesAndExpansion(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, expandedMessages map[int]bool, cwd string, showRawReasoning bool) (string, [][2]int) {
	content, ranges, _, _ := renderTranscriptLayout(cache, state, raw, width, themeID, expandedHistory, expandedMessages, cwd, showRawReasoning, nil, false, false, "plain")
	return content, ranges
}

// renderTranscriptLayout renders the transcript and, when resolveImage is set,
// reserves layout-only rows below entries whose local artifact can be
// previewed. Image rows join the message's range but carry no searchable text.
// appendTranscriptRows appends the painted rows while trimming trailing
// newline-only rows exactly like strings.TrimRight(strings.Join(lines, "\n"),
// "\r\n"). Rows are the authoritative layout; the full text is joined only by
// callers that still need a contiguous string.
func appendTranscriptRows(out *[]string, lines []string) {
	end := len(lines)
	for end > 0 && strings.TrimRight(lines[end-1], "\r\n") == "" {
		end--
	}
	if end == 0 {
		return
	}
	*out = append(*out, lines[:end-1]...)
	last := strings.TrimRight(lines[end-1], "\r\n")
	*out = append(*out, last)
}

// expandedMessagesKey fingerprints an expanded-message set so the layout cache
// can tell two disclosure states apart without re-rendering to find out.
func expandedMessagesKey(expanded map[int]bool) string {
	if len(expanded) == 0 {
		return ""
	}
	var fingerprint uint64
	count := 0
	for index, value := range expanded {
		if !value {
			continue
		}
		// Order-independent mix: map iteration order must not change the key.
		fingerprint ^= (uint64(index) + 1) * 1099511628211
		count++
	}
	if count == 0 {
		return ""
	}
	return strconv.FormatUint(fingerprint, 16) + "/" + strconv.Itoa(count)
}

func renderTranscriptLayout(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, expandedMessages map[int]bool, cwd string, showRawReasoning bool, resolveImage func(codextui.Message, bool) *transcript_image.TranscriptImage, disclosureControls bool, hideStartupTips bool, cacheVariant string) (string, [][2]int, []transcriptImagePlan, []string) {
	content, ranges, plans, lines, _, _ := renderTranscriptLayoutInternal(
		cache, state, raw, width, themeID, expandedHistory, expandedMessages, cwd, showRawReasoning,
		resolveImage, disclosureControls, hideStartupTips, cacheVariant, true,
	)
	return content, ranges, plans, lines
}

// renderTranscriptLayoutRows is the streaming entry point. It reports the
// layout generation and whether the cached rows were reused, but never joins
// the full transcript into one string.
func renderTranscriptLayoutRows(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, expandedMessages map[int]bool, cwd string, showRawReasoning bool, resolveImage func(codextui.Message, bool) *transcript_image.TranscriptImage, disclosureControls bool, hideStartupTips bool, cacheVariant string) (string, [][2]int, []transcriptImagePlan, []string, uint64, bool) {
	return renderTranscriptLayoutInternal(
		cache, state, raw, width, themeID, expandedHistory, expandedMessages, cwd, showRawReasoning,
		resolveImage, disclosureControls, hideStartupTips, cacheVariant, false,
	)
}

// transcriptSimpleLayoutHit reports whether cache already holds the layout for
// a transcript that has no per-message rows (empty list or raw output). Those
// paths bypass the message cache, so the state revision is their only input.
func transcriptSimpleLayoutHit(cache *transcriptMessageCache, variant string, width int, themeID string, raw bool, cwd string, showRawReasoning bool, state *codextui.State) (transcriptLayoutCacheEntry, bool) {
	if cache == nil || state == nil || !cache.revisionValid || cache.messagesState != state || cache.messagesRevision != state.MessagesRevision {
		return transcriptLayoutCacheEntry{}, false
	}
	entry := cache.layout
	if !entry.valid || entry.variant != variant || entry.width != width || entry.themeID != themeID || entry.raw != raw || entry.cwd != cwd || entry.rawReasoning != showRawReasoning {
		return transcriptLayoutCacheEntry{}, false
	}
	return entry, true
}

// storeTranscriptSimpleLayout memoizes a transcript that has no per-message
// rows so repeat frames report a stable generation and keep the viewport
// scroll position instead of rewriting identical rows.
func storeTranscriptSimpleLayout(cache *transcriptMessageCache, variant string, width int, themeID string, raw bool, cwd string, showRawReasoning bool, state *codextui.State, lines []string, content string, materializeContent bool) uint64 {
	cache.messages = cache.messages[:0]
	cache.rangesOnly = rangesOnlyCacheEntry{}
	cache.layoutGeneration++
	generation := cache.layoutGeneration
	cache.messagesRevision = state.MessagesRevision
	cache.messagesState = state
	cache.revisionValid = true
	cache.layout = transcriptLayoutCacheEntry{
		valid:        true,
		variant:      variant,
		width:        width,
		themeID:      themeID,
		raw:          raw,
		cwd:          cwd,
		rawReasoning: showRawReasoning,
		generation:   generation,
		content:      content,
		contentValid: materializeContent,
		lines:        lines,
	}
	return generation
}

func renderTranscriptLayoutInternal(cache *transcriptMessageCache, state *codextui.State, raw bool, width int, themeID string, expandedHistory bool, expandedMessages map[int]bool, cwd string, showRawReasoning bool, resolveImage func(codextui.Message, bool) *transcript_image.TranscriptImage, disclosureControls bool, hideStartupTips bool, cacheVariant string, materializeContent bool) (string, [][2]int, []transcriptImagePlan, []string, uint64, bool) {
	cloudDocumentMode := strings.HasPrefix(cacheVariant, "cloud-documents:")
	if state == nil || len(state.Messages) == 0 {
		lines := []string{"No messages yet."}
		if entry, ok := transcriptSimpleLayoutHit(cache, cacheVariant, width, themeID, raw, cwd, showRawReasoning, state); ok {
			content := ""
			if materializeContent {
				content = strings.Join(entry.lines, "\n")
			}
			return content, entry.ranges, entry.plans, entry.lines, entry.generation, true
		}
		content := "No messages yet."
		if !materializeContent {
			content = ""
		}
		if cache == nil || state == nil {
			return content, nil, nil, lines, 0, false
		}
		generation := storeTranscriptSimpleLayout(cache, cacheVariant, width, themeID, raw, cwd, showRawReasoning, state, lines, content, materializeContent)
		return content, nil, nil, lines, generation, false
	}
	if raw {
		content := renderRawTranscript(state)
		lines := strings.Split(content, "\n")
		if entry, ok := transcriptSimpleLayoutHit(cache, cacheVariant, width, themeID, true, cwd, showRawReasoning, state); ok {
			if materializeContent {
				if !entry.contentValid {
					entry.content = strings.Join(entry.lines, "\n")
				}
				content = entry.content
			} else {
				content = ""
			}
			return content, entry.ranges, entry.plans, entry.lines, entry.generation, true
		}
		materialized := content
		if !materializeContent {
			content = ""
		}
		generation := storeTranscriptSimpleLayout(cache, cacheVariant, width, themeID, true, cwd, showRawReasoning, state, lines, materialized, materializeContent)
		return content, nil, nil, lines, generation, false
	}
	if width < 20 {
		width = 20
	}
	expandedKey := expandedMessagesKey(expandedMessages)
	if cache != nil {
		entry := cache.layout
		if entry.valid &&
			entry.variant == cacheVariant &&
			entry.width == width && entry.themeID == themeID && entry.raw == raw &&
			entry.expandedHistory == expandedHistory && entry.expandedKey == expandedKey &&
			entry.cwd == cwd && entry.rawReasoning == showRawReasoning &&
			entry.cloudDocuments == cloudDocumentMode &&
			entry.disclosureControls == disclosureControls && entry.hideStartupTips == hideStartupTips &&
			(resolveImage == nil || cache.transcriptImageFilesCurrent()) &&
			transcriptCacheRevisionCurrent(cache, state) {
			content := ""
			if materializeContent {
				if !entry.contentValid {
					entry.content = strings.Join(entry.lines, "\n")
					entry.contentValid = true
					cache.layout.content = entry.content
					cache.layout.contentValid = true
				}
				content = entry.content
			}
			return content, entry.ranges, entry.plans, entry.lines, entry.generation, true
		}
	}
	// Streaming mutates only the tail of the conversation, so resume the join
	// at the first message whose render inputs changed instead of rebuilding
	// the whole history on every token.
	reuseFrom := 0
	if cache != nil && cache.layout.valid &&
		len(cache.messages) == len(state.Messages) &&
		len(cache.layout.rowStarts) == len(state.Messages) &&
		len(cache.layout.groupable) == len(state.Messages) &&
		cache.layout.variant == cacheVariant &&
		cache.layout.width == width && cache.layout.themeID == themeID && cache.layout.raw == raw &&
		cache.layout.expandedHistory == expandedHistory && cache.layout.expandedKey == expandedKey &&
		cache.layout.cwd == cwd && cache.layout.rawReasoning == showRawReasoning &&
		cache.layout.cloudDocuments == cloudDocumentMode &&
		cache.layout.disclosureControls == disclosureControls && cache.layout.hideStartupTips == hideStartupTips {
		// A streamed delta reports which cell it touched, so the prefix check
		// starts there instead of fingerprinting every message in the thread.
		scanFrom := 0
		if changedFrom := state.MessagesChangedFrom; changedFrom > 0 && changedFrom < len(state.Messages) {
			scanFrom = changedFrom
		}
		reuseFrom = len(state.Messages)
		for index := scanFrom; index < len(state.Messages); index++ {
			key := transcriptMessageRenderKey(&state.Messages[index], width, themeID, raw, expandedHistory || expandedMessages[index], showRawReasoning)
			if !cache.messages[index].valid || cache.messages[index].key != key {
				reuseFrom = index
				break
			}
		}
		if reuseFrom == len(state.Messages) {
			// The early return above owns the fully-cached case; anything else
			// means the cached layout metadata does not describe this render.
			reuseFrom = 0
		}
	}
	// Streaming only rebuilds the changed tail. Reuse the previous layout's
	// backing slices so the unchanged prefix is neither copied nor re-zeroed:
	// Rust keeps each cell's TextLayout and repaints only the visible rows.
	var outRows []string
	var ranges [][2]int
	var rowStarts []int
	var groupable []bool
	var plans []transcriptImagePlan
	line := 0
	first := true
	previousVisibleUserPrompt := false
	prefixRows := 0
	if cache != nil {
		entry := cache.layout
		if len(entry.ranges) == len(state.Messages) && len(entry.rowStarts) == len(state.Messages) && len(entry.groupable) == len(state.Messages) {
			ranges = entry.ranges
			rowStarts = entry.rowStarts
			groupable = entry.groupable
		}
		outRows = entry.lines[:0]
	}
	if ranges == nil {
		ranges = make([][2]int, len(state.Messages))
	}
	if rowStarts == nil {
		rowStarts = make([]int, len(state.Messages))
	}
	if groupable == nil {
		groupable = make([]bool, len(state.Messages))
	}
	if reuseFrom > 0 && reuseFrom < len(state.Messages) && cache != nil &&
		cache.layout.rowStarts[reuseFrom] <= len(cache.layout.lines) {
		prefixRows = cache.layout.rowStarts[reuseFrom]
		outRows = cache.layout.lines[:prefixRows]
		for _, plan := range cache.layout.plans {
			if plan.contentRow < prefixRows {
				plans = append(plans, plan)
			}
		}
		line = prefixRows
		first = prefixRows == 0
		previousVisibleUserPrompt = cache.layout.groupable[reuseFrom-1]
	}
	// Entries the loop skips (hidden startup tips, empty cells) must not keep
	// ranges from an earlier layout.
	clear(ranges[reuseFrom:])
	for i := reuseFrom; i < len(state.Messages); i++ {
		message := state.Messages[i]
		rowStarts[i] = len(outRows)
		groupable[i] = previousVisibleUserPrompt
		hiddenTip := hideStartupTips && message.StartupTip && strings.TrimSpace(message.Text) != ""
		expanded := expandedHistory || expandedMessages[i]
		key := transcriptMessageRenderKey(&state.Messages[i], width, themeID, raw, expanded, showRawReasoning)
		var lines []string
		if cache != nil && i < len(cache.messages) && cache.messages[i].valid && cache.messages[i].key == key {
			lines = cache.messages[i].lines
		} else {
			lines = transcriptMessageDisplayLinesWithDocumentMode(message, width, themeID, expanded, cwd, showRawReasoning, cloudDocumentMode)
			lines = flattenTranscriptDisplayLines(lines)
			if cache != nil {
				// Entries are addressed by message position, not append order:
				// a hidden startup tip skips its slot instead of shifting every
				// later message onto the wrong entry.
				for len(cache.messages) <= i {
					cache.messages = append(cache.messages, transcriptMessageCacheEntry{})
				}
				cache.messages[i] = transcriptMessageCacheEntry{valid: true, key: key, lines: lines}
			}
		}
		if hiddenTip || len(lines) == 0 {
			continue
		}
		writeLines := lines
		grouped := !first && previousVisibleUserPrompt && isGroupableUserPrompt(message)
		if grouped && len(writeLines) > 0 && isUserSurfaceBlankLine(writeLines[0]) {
			// The previous prompt already ends with the shared painted row.
			writeLines = writeLines[1:]
		}
		if disclosureControls {
			if rows, ok := transcriptDisclosureRows(message, writeLines, expanded, width); ok {
				writeLines = rows
			}
		}
		var inlinePlans []transcriptImagePlan
		if resolveImage != nil && message.Role == codextui.RoleAssistant {
			writeLines, inlinePlans = replaceInlineMarkdownImageLabels(message, i, writeLines, width, cwd, resolveImage)
		}
		if !first {
			if grouped {
				// Rust #56280: the previous prompt's trailing surface row is
				// the only separator, so the background block stays contiguous.
			} else {
				line++
				outRows = append(outRows, "")
			}
		}
		messageRow := line
		appendTranscriptRows(&outRows, writeLines)
		ranges[i] = [2]int{line, line + len(writeLines)}
		line += len(writeLines)
		for _, plan := range inlinePlans {
			plan.contentRow += messageRow
			plans = append(plans, plan)
		}
		previousVisibleUserPrompt = isGroupableUserPrompt(message)
		groupable[i] = previousVisibleUserPrompt
		if resolveImage != nil {
			if preview := resolveImage(message, expanded); preview != nil && preview.Rows > 0 {
				imageRows := int(preview.Rows)
				for range imageRows {
					outRows = append(outRows, "")
				}
				plans = append(plans, transcriptImagePlan{
					image:      preview,
					contentRow: line,
					columns:    int(preview.Columns),
					rows:       imageRows,
					// Generated previews sit on the body's first column; inspected
					// previews stay centered (Rust image_left_aligned).
					leftAligned: message.ImageGenerated,
				})
				line += imageRows
				ranges[i][1] = line
			}
		}
		first = false
	}
	if cache != nil && len(cache.messages) > len(state.Messages) {
		cache.messages = cache.messages[:len(state.Messages)]
	}
	if len(outRows) == 0 {
		if cache != nil {
			cache.revisionValid = false
			cache.layout = transcriptLayoutCacheEntry{}
		}
		state.MessagesChangedFrom = len(state.Messages)
		content := "No messages yet."
		if !materializeContent {
			content = ""
		}
		return content, nil, nil, []string{"No messages yet."}, 0, false
	}
	content := ""
	if materializeContent {
		content = strings.Join(outRows, "\n")
	}
	generation := uint64(0)
	if cache != nil {
		cache.layoutGeneration++
		generation = cache.layoutGeneration
		cache.messagesRevision = state.MessagesRevision
		cache.messagesState = state
		cache.revisionValid = true
		cache.imageFiles = transcriptImageFilesForMessages(state.Messages, cwd)
		cache.layout = transcriptLayoutCacheEntry{
			valid:              true,
			variant:            cacheVariant,
			width:              width,
			themeID:            themeID,
			raw:                raw,
			expandedHistory:    expandedHistory,
			expandedKey:        expandedKey,
			cwd:                cwd,
			rawReasoning:       showRawReasoning,
			cloudDocuments:     cloudDocumentMode,
			disclosureControls: disclosureControls,
			hideStartupTips:    hideStartupTips,
			generation:         generation,
			content:            content,
			contentValid:       materializeContent,
			ranges:             ranges,
			rowStarts:          rowStarts,
			groupable:          groupable,
			plans:              plans,
			lines:              outRows,
		}
		// The layout now covers this revision; the next mutation may narrow the
		// next prefix check again.
		state.MessagesChangedFrom = len(state.Messages)
	}
	return content, ranges, plans, outRows, generation, false
}

// replaceInlineMarkdownImageLabels substitutes successfully resolved local
// image labels with blank presentation rows. The original message text remains
// unchanged for raw/copy/search surfaces; only the rich transcript projection
// receives these rows and placement plans.
func replaceInlineMarkdownImageLabels(message codextui.Message, messageIndex int, lines []string, width int, cwd string, resolveImage func(codextui.Message, bool) *transcript_image.TranscriptImage) ([]string, []transcriptImagePlan) {
	images := markdown.LocalMarkdownImages(message.Text, cwd)
	if len(images) == 0 || len(lines) == 0 {
		return lines, nil
	}
	out := append([]string(nil), lines...)
	var plans []transcriptImagePlan
	searchFrom := 0
	for _, image := range images {
		previewMessage := message
		previewMessage.ImagePath = image.Path
		previewMessage.ImageGenerated = true
		previewMessage.InlineMarkdownImage = true
		previewMessage.InlineMarkdownMessage = messageIndex + 1
		preview := resolveImage(previewMessage, true)
		if preview == nil || preview.Rows == 0 || preview.Columns == 0 || int(preview.Columns)+2 > width {
			continue
		}
		for row := searchFrom; row < len(out); row++ {
			plain := utils.StripANSI(out[row])
			label := strings.Join(strings.Fields(image.Alt), " ")
			if label == "" {
				label = image.Destination
				if rendered := "/" + image.Destination; strings.Contains(plain, rendered) {
					label = rendered
				}
			} else if rendered := "Image: " + label; strings.Contains(plain, rendered) {
				label = rendered
			}
			start := strings.Index(plain, label)
			if start < 0 {
				continue
			}
			end := start + len(label)
			for _, target := range []string{" → /" + image.Destination, " → " + image.Destination} {
				if strings.HasPrefix(plain[end:], target) {
					end += len(target)
					break
				}
			}
			startColumn := codextui.DisplayWidth(plain[:start])
			endColumn := codextui.DisplayWidth(plain[:end])
			lineWidth := codextui.DisplayWidth(plain)
			before := strings.TrimRight(ansi.Cut(out[row], 0, startColumn), " ")
			after := strings.TrimSpace(ansi.Cut(out[row], endColumn, lineWidth))
			replacement := make([]string, 0, int(preview.Rows)+2)
			if strings.TrimSpace(utils.StripANSI(before)) != "" {
				replacement = append(replacement, before)
			}
			imageRow := len(replacement)
			for range int(preview.Rows) {
				replacement = append(replacement, "")
			}
			if after != "" {
				replacement = append(replacement, "  "+after)
			}
			out = append(out[:row], append(replacement, out[row+1:]...)...)
			plans = append(plans, transcriptImagePlan{
				image:       preview,
				contentRow:  row + imageRow,
				columns:     int(preview.Columns),
				rows:        int(preview.Rows),
				leftInset:   2,
				leftAligned: true,
			})
			searchFrom = row + imageRow + int(preview.Rows)
			break
		}
	}
	return out, plans
}

// isGroupableUserPrompt reports whether a message is an ordinary visible user
// prompt that can share a background block with an adjacent prompt. Async
// question replies use the user surface too, but stay separate cells.
func isGroupableUserPrompt(message codextui.Message) bool {
	return message.Role == codextui.RoleUser && len(message.AsyncQuestionReplies) == 0
}

// isUserSurfaceBlankLine reports whether a rendered row is an empty row painted
// with the user prompt surface.
func isUserSurfaceBlankLine(line string) bool {
	surface := userPromptSurfaceSGR()
	if surface == "" {
		// Without a detected color level the prompt cell paints no surface,
		// so an unpainted blank row is the same separator (Rust #56280 keeps
		// the adjacency rule regardless of palette).
		return strings.TrimSpace(utils.StripANSI(line)) == ""
	}
	if !strings.Contains(line, surface) {
		return false
	}
	return strings.TrimSpace(utils.StripANSI(line)) == ""
}

// userPromptSurfaceSGR is the submitted-prompt background currently painted by
// the history cells. Rust #59257 falls back to xterm grays (or terminal-owned
// colors on ANSI-16) when the palette probe fails, so grouping must compare the
// exact surface prefix rather than assume a blended 256-color fill.
func userPromptSurfaceSGR() string {
	return codextui.HistoryPromptSGR(codextui.DetectStdoutColorLevel())
}

// flattenTranscriptDisplayLines turns embedded newlines into separate display
// rows. Some rich cells intentionally return a multi-line string as one slice
// element; ranges and Find anchors must still count those visual rows.
func flattenTranscriptDisplayLines(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, strings.Split(line, "\n")...)
	}
	return out
}

func transcriptMessageDisplayLinesWithDocumentMode(message codextui.Message, width int, themeID string, expandedHistory bool, cwd string, showRawReasoning bool, cloud bool) []string {
	if cloud {
		var lines []string
		markdown.WithDocumentLinks(markdown.DocumentLinksCloud, func() {
			lines = transcriptMessageDisplayLines(message, width, themeID, expandedHistory, cwd, showRawReasoning)
		})
		return lines
	}
	return transcriptMessageDisplayLines(message, width, themeID, expandedHistory, cwd, showRawReasoning)
}

func transcriptMessageDisplayLines(message codextui.Message, width int, themeID string, expandedHistory bool, cwd string, showRawReasoning bool) []string {
	// A transcript-only entry (a completed reasoning block) belongs to the
	// expanded transcript overlay; the live scrollback never renders it
	// (Rust ReasoningSummaryCell::display_lines returns nothing when
	// transcript_only, while transcript_lines always renders the block).
	if message.TranscriptOnly {
		if !expandedHistory {
			return nil
		}
		return reasoningBlockTranscriptLines(message, width, themeID, cwd, showRawReasoning)
	}
	if expandedHistory && message.Role == codextui.RoleHistory {
		// A group entry carries an expanded-transcript variant with its reasoning
		// interleaved; RawText stays reasoning-free for the raw-output view.
		text := message.TranscriptText
		if strings.TrimSpace(text) == "" {
			text = message.RawText
		}
		text = strings.TrimRight(text, "\r\n")
		if strings.TrimSpace(text) == "" {
			text = strings.TrimRight(message.Text, "\r\n")
		}
		return codextui.ReflowTranscriptLines(rawLinesTrimmed(text), width)
	}
	return richMessageDisplayLines(message, width, themeID, cwd)
}

// reasoningBlockTranscriptLines renders a transcript-only reasoning block for
// the expanded transcript (Rust ReasoningSummaryCell::transcript_lines): the
// summary content is markdown-rendered relative to the session cwd active when
// the block was recorded and indented under the summary bullet.
// The raw chain-of-thought variant replaces the summary when the session
// enables raw reasoning (Rust RawReasoningVisibility::Visible).
func reasoningBlockTranscriptLines(message codextui.Message, width int, themeID string, cwd string, showRawReasoning bool) []string {
	return reasoningBlockLines(message.Text, message.ReasoningRawText, width, themeID, cwd, showRawReasoning)
}

// reasoningBlockLines renders a reasoning block's expanded-transcript lines from
// its summary and raw chain-of-thought variants. The same rendering serves a
// reasoning block attached to an activity group (Rust #46565), where the cell
// renders the block through its own `transcript_lines`.
func reasoningBlockLines(content string, rawContent string, width int, themeID string, cwd string, showRawReasoning bool) []string {
	content = strings.TrimSpace(content)
	if showRawReasoning {
		if raw := strings.TrimSpace(rawContent); raw != "" {
			content = raw
		}
	}
	if content == "" {
		return nil
	}
	contentWidth := width - 2
	if contentWidth < 1 {
		contentWidth = 1
	}
	var lines []string
	// Rust renders the block with the summary style patched over it (dim +
	// italic), so the overlay's reasoning text matches ReasoningSummaryCell.
	if rendered, err := markdown.RenderReasoningWithThemeCwd(content, contentWidth, themeID, cwd); err == nil && strings.TrimSpace(rendered) != "" {
		lines = trimBlankDisplayEdges(rawLinesTrimmed(rendered))
	}
	if len(lines) == 0 {
		lines = rawLinesTrimmed(content)
	}
	// Rust indents the block under a dimmed summary bullet
	// (ReasoningSummaryCell's initial ".dim()" indent).
	return prefixReasoningBlockLines(lines)
}

// prefixReasoningBlockLines wraps a reasoning block's rendered lines in Rust's
// summary bullet indent, dimmed like the cell's initial indent token.
func prefixReasoningBlockLines(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	const (
		dimOn  = "\x1b[2m"
		dimOff = "\x1b[0m"
	)
	out := make([]string, 0, len(lines))
	for index, line := range lines {
		if index == 0 {
			out = append(out, dimOn+"\u2022 "+dimOff+line)
			continue
		}
		out = append(out, dimOn+"  "+dimOff+line)
	}
	return out
}

func richMessageDisplayLines(message codextui.Message, width int, themeID string, cwd string) []string {
	text := strings.TrimRight(message.Text, "\r\n")
	if message.Role == codextui.RoleAssistant {
		text = eventmap.StripHiddenAssistantMarkup(text, false)
	}
	switch message.Role {
	case codextui.RoleHistory:
		return wrapHistoryDisplayLines(text, width)
	case codextui.RoleUser:
		// Rust #57292: a desktop reply renders as a shortened `↪ Re:` caption
		// plus the complete Markdown answer.
		if len(message.AsyncQuestionReplies) > 0 {
			cell := historycell.NewAsyncQuestionReplyCell(message.AsyncQuestionReplies, themeID, cwd)
			return trimBlankDisplayEdges(cell.DisplayLines(width))
		}
		// Rust #46486: a committed desktop reply renders as readable
		// question-and-answer text rather than the raw reply envelope.
		if display, ok := codextui.AsyncQuestionReplyDisplayText(text); ok {
			text = display
		}
		cell := historycell.NewUserPrompt(text, nil, nil, nil)
		return trimBlankDisplayEdges(cell.DisplayLines(width))
	case codextui.RoleAssistant:
		contentWidth := width - 2
		if contentWidth < 1 {
			contentWidth = 1
		}
		if len(message.AsyncQuestions) > 0 {
			if lines := historycell.RenderAsyncQuestionMarkdown(text, message.AsyncQuestions, width, themeID, cwd); len(lines) > 0 {
				return trimBlankDisplayEdges(lines)
			}
		}
		renderText, _ := codextui.RewriteInlineVisualizations(text, nil)
		// Rust #46899: completed transcript lists use uniform sibling spacing;
		// the streaming controller keeps its live tail compact.
		rendered, err := markdown.RenderUniformListsWithThemeCwd(renderText, contentWidth, themeID, cwd)
		if err == nil && strings.TrimSpace(rendered) != "" {
			lines := trimBlankDisplayEdges(rawLinesTrimmed(rendered))
			return prefixPrewrappedAgentLines(lines, true)
		}
		lines := rawLinesTrimmed(text)
		if len(lines) == 0 {
			return nil
		}
		cell := historycell.NewAgentMessageCell(lines, true)
		return trimBlankDisplayEdges(cell.DisplayLines(width))
	default:
		role := string(message.Role)
		if role == "" {
			role = string(codextui.RoleSystem)
		}
		return []string{roleTitle(role) + ":", indentLines(text, "  ")}
	}
}

func prefixPrewrappedAgentLines(lines []string, isFirstLine bool) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	for index, line := range lines {
		prefix := "  "
		if index == 0 && isFirstLine {
			prefix = "\u2022 "
		}
		out = append(out, prefix+line)
	}
	return out
}

func rawLinesTrimmed(text string) []string {
	text = strings.TrimRight(text, "\r\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// wrapHistoryDisplayLines reflows a prepared history cell to the frame width.
// Rust keeps history cells and asks each one for display_lines(width) on every
// draw, so a cell prepared for a wide frame still wraps inside a narrow side
// pane. Go stored the prepared lines verbatim, which let the split view clip a
// long provider error at the divider mid-word.
func wrapHistoryDisplayLines(text string, width int) []string {
	lines := rawLinesTrimmed(text)
	if width <= 0 {
		return lines
	}
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		if codextui.DisplayWidth(line) <= width {
			wrapped = append(wrapped, line)
			continue
		}
		wrapped = append(wrapped, strings.Split(ansi.Wrap(line, width, ""), "\n")...)
	}
	return wrapped
}

func trimBlankDisplayEdges(lines []string) []string {
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return append([]string(nil), lines[start:end]...)
}

func renderRawTranscript(state *codextui.State) string {
	if state == nil || len(state.Messages) == 0 {
		return "No messages yet."
	}
	var builder strings.Builder
	for _, message := range state.Messages {
		// Rust raw_lines for a transcript-only cell is empty, so the raw
		// transcript never carries a reasoning block either.
		if message.TranscriptOnly {
			continue
		}
		text := strings.TrimRight(message.RawText, "\r\n")
		if strings.TrimSpace(text) == "" {
			text = strings.TrimRight(message.Text, "\r\n")
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteString("\n\n")
		}
		builder.WriteString(text)
	}
	if builder.Len() == 0 {
		return "No messages yet."
	}
	return builder.String()
}

func indentLines(value string, prefix string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return prefix
	}
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		lines[i] = prefix + strings.TrimRight(line, " \t")
	}
	return strings.Join(lines, "\n")
}

func roleTitle(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return "System"
	}
	return strings.ToUpper(role[:1]) + role[1:]
}

func firstPositive(value int, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func displayValue(value string, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func intPtrForTea(value int) *int { return &value }

func ptrCommandOutput(output execcell.CommandOutput) *execcell.CommandOutput { return &output }
