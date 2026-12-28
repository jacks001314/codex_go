package tui

import (
	"fmt"
	"strings"
	"time"

	"codex_go/eventmap"
	"codex_go/protocol"

	"github.com/rivo/uniseg"
)

type MessageRole string

// ToolCallSummaryClass records how a history cell's invocation labels count
// toward the full-screen transcript's explored/ran summary (Rust
// ToolGroup::index_turn). Only completed, successful ExecCells contribute.
type ToolCallSummaryClass uint8

const (
	ToolCallSummaryNone ToolCallSummaryClass = iota
	ToolCallSummaryExplored
	ToolCallSummaryRan
)

const planModeDefaultReasoningEffort = "medium"

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	RoleHistory   MessageRole = "history"
)

// DeprecationNoticeContent is the summary/details pair of a deprecation notice
// retained in the transcript (Rust history_cell::DeprecationNoticeCell, whose
// derived equality drives #47065 deduplication).
type DeprecationNoticeContent struct {
	Summary string
	Details string
}

// MessageCollabToolCall is the persisted collab tool call a restored history
// row was rendered from. Rust #63444 relabels replayed spawn/wait rows when the
// subagent metadata arrives, so the row keeps its source item.
type MessageCollabToolCall struct {
	Item      protocol.ThreadItem
	Completed bool
}

type Message struct {
	Role    MessageRole
	Text    string
	RawText string
	// InlineMarkdownImage marks a transient copy used to resolve one local
	// Markdown image. It is never persisted in conversation state.
	InlineMarkdownImage bool
	// InlineMarkdownMessage is the one-based source message index for that
	// transient image request. Zero means the message is not an inline request.
	InlineMarkdownMessage int
	// Phase records the completed agent-message phase (for example
	// "commentary") when the transcript knows it. Title suggestions omit
	// commentary messages, matching Rust #40495.
	Phase string
	// FileEnvironment identifies the remote computer that wrote an assistant
	// message. It is used to resolve that message's file links.
	FileEnvironment *protocol.MessageFileEnvironment
	// UserPrompt carries the original submitted prompt for a user message so
	// backtracking can restore it exactly (Rust UserHistoryCell's
	// message/local_image_paths/remote_image_urls/text_elements). Text above is
	// the rendered transcript entry, which may append an attachment listing or
	// other display-only markup.
	UserPrompt string
	// UserPromptLocalImages / UserPromptRemoteImages are the attachments the
	// prompt was submitted with.
	UserPromptLocalImages  []string
	UserPromptRemoteImages []string
	// UserPromptTextElements are the composer's structured byte-range elements
	// relative to UserPrompt.
	UserPromptTextElements []MessageTextElement
	// ClientID is the submission identity the app server echoes on a user
	// message (Rust #59817 ThreadItem::client_id). Resuming a session
	// reconciles pending steers and queued input by this id, so two
	// submissions with identical text stay distinct.
	ClientID string
	// AsyncQuestionReplies marks a user message that carries one or more desktop
	// async-question replies. Rust #57292 renders these on a dedicated caption +
	// Markdown answer surface instead of as ordinary user prose.
	AsyncQuestionReplies []AsyncQuestionReply
	// AsyncQuestions carries the structured questions attached to an async agent
	// message. The transcript decorates their titles with the accent `?` prefix
	// while preserving the Markdown source around them (Rust #57292).
	AsyncQuestions []MessageAsyncQuestion
	// TranscriptOnly marks a history entry that only the expanded transcript
	// overlay renders, mirroring Rust's transcript-only history cells (a
	// completed reasoning block belongs to Ctrl+T, not to the live scrollback).
	TranscriptOnly bool
	// ProposedPlan marks a proposed-plan history cell, so /export's loaded-only
	// snapshot renders it under the Plan heading like Rust #70205.
	ProposedPlan bool
	// TurnDetailSummary marks the collapsed row that stands in for one
	// completed turn's consecutive tool activity. The full-screen transcript
	// renders only its summary line; expanding the group restores the original
	// cells (Rust #60554/#60556, turn_details::TurnRow::Tools).
	TurnDetailSummary bool
	// ToolCallLabels are the output-free invocation descriptions a producing
	// history cell reports in chronological order (Rust
	// HistoryCell::tool_call_labels). A nil slice means the entry predates this
	// metadata and the transcript falls back to its rendered first line. A
	// non-nil slice is authoritative even when its newest element is empty.
	ToolCallLabels []string
	// ToolCallLabelsKnown distinguishes an explicitly label-less cell (for
	// example a generated image that belongs to the turn output) from legacy
	// entries whose labels must be recovered from display text.
	ToolCallLabelsKnown bool
	// ToolCallSummaryClass identifies completed successful ExecCells whose
	// calls belong to Rust's explored/ran summary counters. Other tool cells
	// still contribute to the generic call count and latest label.
	ToolCallSummaryClass ToolCallSummaryClass
	// ToolCallDeclinedCount counts tool calls that were declined before
	// running (Rust ExecCell::declined_count). Turn detail summaries report
	// these separately from nonzero exits.
	ToolCallDeclinedCount int
	// ToolActivity marks a history entry that renders one tool invocation even
	// when the producing cell reports no activity ids (restored MCP, dynamic,
	// patch, image and agent cells). Rust #60555 summarizes those cells too:
	// the summary keeps only the invocation label and never the output.
	ToolActivity bool
	// InterruptionNotice marks the neutral interrupted-turn row an older
	// history page places at that turn's boundary (Rust #60554
	// history_pagination); side conversations drop these rows.
	InterruptionNotice bool
	// TurnID marks the turn whose boundary this history row reports: the
	// final-message separator, the completion footer and the restored
	// interruption notice. History pagination uses it to put a generated image
	// that was split onto an older page next to its own answer (Rust
	// history_pagination::split_image_insertion).
	TurnID string
	// CompletionFooter marks the retained final-message separator, so a second
	// local or app-server completion for the same turn can update that exact
	// row rather than appending another footer (Rust #70205).
	CompletionFooter bool
	// StartupTip marks the retained startup tooltip row. Fullscreen rendering
	// hides it while raw output and terminal scrollback keep the copy
	// (Rust #48513).
	StartupTip bool
	// Recap marks a generated conversation recap. The owned transcript
	// reserves a layout-only row below a trailing recap (Rust #47355).
	Recap bool
	// DeprecationNotice identifies a retained deprecation notice so a repeated
	// delivery can be compared against retained history (Rust #47065 scopes
	// DeprecationNoticeCell deduplication to transcript cells).
	DeprecationNotice *DeprecationNoticeContent
	// ItemID carries the thread item a transcript-only entry belongs to, so the
	// live reasoning lifecycle can replace the restored snapshot in place
	// (Rust ReasoningReplay restores the active item instead of committing it).
	ItemID string
	// InterruptedItem identifies an assistant reply flushed before a tool ran.
	// The authoritative item completion replaces it at this original position
	// (Rust #59700).
	InterruptedItem string
	// ReasoningRawText is the raw-chain-of-thought variant of a transcript-only
	// reasoning block. Rust gates that variant on `show_raw_agent_reasoning`
	// (RawReasoningVisibility::Visible) when projecting thread items, so both
	// variants travel with the entry and the renderer picks one.
	ReasoningRawText string
	// TranscriptText is the expanded-transcript variant of a history entry when
	// it differs from RawText. Raw output (Ctrl+T) renders RawText, which stays
	// free of transcript-only reasoning; an activity group's expanded transcript
	// interleaves its reasoning blocks in place (Rust #46565). Empty means the
	// entry renders RawText, which is the case for every non-group cell.
	TranscriptText string
	// ActivityIDs are the stable tool-call identities carried by an activity
	// group. Disclosure focus/expansion follows these IDs across cell
	// replacements and history regrouping (Rust #46734).
	ActivityIDs []string
	// ActivityHiddenLines is the retained-output line count a compact activity
	// preview hides (Rust ActivityDisclosure::OutputLines). Zero means the cell
	// cannot report a line count.
	ActivityHiddenLines int
	// ActivityGenericDetails marks activity details that expand without a
	// retained-output line count (Rust ActivityDisclosure::Generic).
	ActivityGenericDetails bool
	// ActivityDisclosureKnown reports that the producing cell supplied
	// disclosure metadata. A known empty disclosure means the cell has no
	// inline detail control, as opposed to a message built without a cell.
	ActivityDisclosureKnown bool
	// ImagePath is the local artifact a rich fullscreen transcript may preview
	// below this entry. Image rows are layout-only and never searchable text.
	ImagePath string
	// ImageGenerated marks a preview produced by image generation rather than an
	// inspected file. Generated previews span the transcript body and left-align
	// (Rust PreviewKind::Generated).
	ImageGenerated bool
	// CollabToolCall marks a history entry projected from a persisted collab
	// tool call, so a replayed spawn/wait row is relabelled once subagent
	// metadata arrives (Rust #63444).
	CollabToolCall *MessageCollabToolCall
}

// MessageAsyncQuestion is the transcript-facing projection of one structured
// async question (Rust codex_protocol::items::AsyncUserInputQuestion).
type MessageAsyncQuestion struct {
	Title   string
	Options []string
}

// MessageTextElement is a structured byte range inside a user prompt (a mention
// or attachment placeholder) preserved for prompt restoration.
type MessageTextElement struct {
	Start       int
	End         int
	Placeholder string
}

type Options struct {
	Model                   string
	ReasoningEffort         string
	PlanMode                bool
	PlanModeReasoningEffort string
	Personality             string
	Provider                string
	ApprovalPolicy          string
	ApprovalsReviewer       string
	Sandbox                 string
	ServiceTier             string
	CWD                     string
	Search                  bool
	NoAltScreen             bool
	CLIVersion              string
	AccountDisplay          string
	WorkspaceDisplay        string
	AgentsSummary           string
	HasChatGPTAccount       bool
	RequiresOpenAIAuth      *bool
}

type State struct {
	ThreadID   string
	ThreadName string
	// StartupThreadPending reports whether this process has not created or
	// attached to a thread yet, so the first thread/start uses the launch's
	// explicit permission choices (Rust StartupLaunchChoices).
	StartupThreadPending bool
	Model                string
	// ModelDisplayName is the catalog display label for Model. Only display
	// surfaces use it; selection, persistence, and /copy keep the model id
	// (Rust #46503/#61350 status_model_display_name).
	ModelDisplayName string
	ReasoningEffort  string
	// ReasoningSummary is the connected app server's effective
	// `model_reasoning_summary` for new chats (Rust #62904/#62905). An empty
	// value means the setting is unset; ReasoningSummaryAvailable separates
	// that from "the server never reported a value".
	ReasoningSummary          string
	ReasoningSummaryAvailable bool
	PlanMode                  bool
	PlanModeReasoningEffort   string
	Personality               string
	Provider                  string
	ApprovalPolicy            string
	// ApprovalsReviewer is the thread's reviewer ("user", "auto_review", ...).
	// turn/start carries it so a preset such as "Approve for me" survives the
	// next turn instead of falling back to the user reviewer.
	ApprovalsReviewer string
	Sandbox           string
	// ActivePermissionProfile is the named (or built-in) permission profile id
	// the server reported for this thread, e.g. "trusted" or ":workspace".
	// Rust keeps it separate from the legacy sandbox mode: a turn/start for such
	// a thread sends `permissions` and must not also send a legacy
	// `sandboxPolicy` (app_server_session.rs:1621-1628,
	// app/thread_routing.rs:938-941).
	ActivePermissionProfile string
	ServiceTier             string
	CWD                     string
	Search                  bool
	NoAltScreen             bool
	Status                  string
	Messages                []Message
	MessagesRevision        uint64
	// MessagesChangedFrom narrows a message mutation to the earliest index that
	// may have changed since a transcript layout last consumed the revision.
	// Zero means unknown, so every message must be compared; after a build the
	// renderer stores len(Messages), letting a streamed delta re-check only its
	// own tail cell (Rust caches layouts per HistoryCell identity, so only the
	// live cell re-renders).
	MessagesChangedFrom  int
	TotalTokenUsage      TokenUsage
	LastTokenUsage       TokenUsage
	ModelContextWindow   *int64
	RateLimits           []RateLimitStatus
	RateLimitsLoaded     bool
	RateLimitsRefreshing bool
	// StatusExtraFields carries preformatted /status rows owned by the caller
	// (the thread-usage block is rendered with tui/status formatters).
	StatusExtraFields []StatusExtraField
	// StatusLabelReserves widens the label column without emitting a row.
	// Rust reserves the billed-token label before the asynchronous thread
	// usage arrives so values do not shift horizontally.
	StatusLabelReserves []string
	CLIVersion          string
	AccountDisplay      string
	// WorkspaceDisplay is the selected ChatGPT workspace row, already gated by
	// the provider that owns the credentials (Rust #57366).
	WorkspaceDisplay  string
	AgentsSummary     string
	HasChatGPTAccount bool
	// RequiresOpenAIAuth is the connected server's provider capability. Nil
	// keeps the legacy provider-name heuristic for callers without an account
	// response.
	RequiresOpenAIAuth *bool
	// RemoteConnection reports that this TUI is attached to an app server,
	// either an explicit remote server or the local background daemon (Rust
	// `RemoteConnectionStatus`, #49145). The `tui` package cannot import
	// `tui/status` (that package imports `tui`), so the card records the
	// connection as a bool; the tea model seeds it from its LocalDaemonSession /
	// RemoteAppServer options.
	RemoteConnection bool
	// ServerConnection describes the app server that owns this TUI session.
	// Rust #46905 renders a local background daemon as "Local background
	// server" and keeps the sanitized address plus version for remote servers.
	ServerConnection *ServerConnectionStatus
}

// ServerConnectionStatus is the /status "Server" row. Version is already
// display-formatted (for example "v0.153.0", or "unknown").
type ServerConnectionStatus struct {
	Address     string
	Version     string
	LocalDaemon bool
}

type RateLimitStatus struct {
	Label       string
	UsedPercent float64
	ResetsAt    *time.Time
	CapturedAt  time.Time
	Details     string
	Text        string
	IsText      bool
}

// StatusExtraField is one additional /status value row. Labels keep the Rust
// formatting, including the two-space indent used by thread-usage breakdowns.
type StatusExtraField struct {
	Label           string
	Value           string
	SeparatorBefore bool
}

func NewState(options *Options) *State {
	state := &State{
		Status: "idle",
		// Rust StartupLaunchChoices: the first thread of this process uses the
		// launch's explicit choices, while later sessions use resolved
		// configuration.
		StartupThreadPending: true,
	}
	if options != nil {
		state.Model = strings.TrimSpace(options.Model)
		state.ReasoningEffort = strings.TrimSpace(options.ReasoningEffort)
		state.PlanMode = options.PlanMode
		state.PlanModeReasoningEffort = strings.TrimSpace(options.PlanModeReasoningEffort)
		state.Personality = strings.TrimSpace(options.Personality)
		state.Provider = strings.TrimSpace(options.Provider)
		state.ApprovalPolicy = strings.TrimSpace(options.ApprovalPolicy)
		state.ApprovalsReviewer = strings.TrimSpace(options.ApprovalsReviewer)
		state.Sandbox = strings.TrimSpace(options.Sandbox)
		state.ServiceTier = strings.TrimSpace(options.ServiceTier)
		state.CWD = strings.TrimSpace(options.CWD)
		state.Search = options.Search
		state.NoAltScreen = options.NoAltScreen
		state.CLIVersion = strings.TrimSpace(options.CLIVersion)
		state.AccountDisplay = strings.TrimSpace(options.AccountDisplay)
		state.WorkspaceDisplay = strings.TrimSpace(options.WorkspaceDisplay)
		state.AgentsSummary = strings.TrimSpace(options.AgentsSummary)
		state.HasChatGPTAccount = options.HasChatGPTAccount
		state.RequiresOpenAIAuth = cloneStatusBool(options.RequiresOpenAIAuth)
	}
	return state
}

func cloneStatusBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func (s *State) SetThreadID(threadID string) {
	if s != nil {
		s.ThreadID = strings.TrimSpace(threadID)
		s.StartupThreadPending = false
	}
}

func (s *State) SetThreadName(threadName string) {
	if s != nil {
		s.ThreadName = strings.TrimSpace(threadName)
	}
}

func (s *State) SetStatus(status string) {
	if s != nil {
		s.Status = firstNonEmpty(status, "idle")
	}
}

func (s *State) AddMessage(role MessageRole, text string) {
	if s == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.Messages = append(s.Messages, Message{Role: role, Text: text})
	s.BumpMessagesRevision()
}

// AddUserPromptMessage appends a user message that remembers the prompt it was
// submitted with, so backtracking can restore the prompt text, its attachments,
// and its text elements rather than the rendered transcript entry (Rust
// UserHistoryCell).
func (s *State) AddUserPromptMessage(displayText string, prompt string, localImages []string, remoteImages []string, textElements []MessageTextElement) {
	if s == nil {
		return
	}
	displayText = strings.TrimSpace(displayText)
	if displayText == "" {
		return
	}
	s.Messages = append(s.Messages, Message{
		Role:                   RoleUser,
		Text:                   displayText,
		UserPrompt:             prompt,
		UserPromptLocalImages:  append([]string(nil), localImages...),
		UserPromptRemoteImages: append([]string(nil), remoteImages...),
		UserPromptTextElements: append([]MessageTextElement(nil), textElements...),
	})
	s.BumpMessagesRevision()
}

// InsertMessages splices messages into the transcript at index and marks the
// slice changed from there, so prepended older history re-renders without
// invalidating the layout of the messages below it (Rust
// prepend_older_transcript_cells).
func (s *State) InsertMessages(index int, messages []Message) {
	if s == nil || len(messages) == 0 {
		return
	}
	if index < 0 {
		index = 0
	}
	if index > len(s.Messages) {
		index = len(s.Messages)
	}
	combined := make([]Message, 0, len(s.Messages)+len(messages))
	combined = append(combined, s.Messages[:index]...)
	combined = append(combined, messages...)
	combined = append(combined, s.Messages[index:]...)
	s.Messages = combined
	s.BumpMessagesRevisionFrom(index)
}

func (s *State) AddHistoryLines(displayLines []string, rawLines []string) {
	s.AddHistoryMessage(Message{
		Role:    RoleHistory,
		Text:    strings.TrimRight(strings.Join(displayLines, "\n"), "\r\n"),
		RawText: strings.TrimRight(strings.Join(rawLines, "\n"), "\r\n"),
	})
}

// AddHistoryMessage appends a prepared history entry, preserving optional
// transcript metadata such as activity identities and a preview image path.
func (s *State) AddHistoryMessage(message Message) {
	if s == nil {
		return
	}
	display := strings.TrimRight(message.Text, "\r\n")
	if strings.TrimSpace(display) == "" {
		return
	}
	message.Text = display
	message.RawText = strings.TrimRight(message.RawText, "\r\n")
	if message.Role == "" {
		message.Role = RoleHistory
	}
	s.Messages = append(s.Messages, message)
	s.BumpMessagesRevision()
}

func (s *State) ClearMessages() {
	if s != nil {
		s.Messages = nil
		s.BumpMessagesRevision()
	}
}

func (s *State) ResetThread() {
	if s != nil {
		s.ThreadID = ""
		s.ThreadName = ""
		s.Messages = nil
		s.Status = "idle"
		s.TotalTokenUsage = TokenUsage{}
		s.LastTokenUsage = TokenUsage{}
		s.ModelContextWindow = nil
		s.RateLimits = nil
		s.RateLimitsLoaded = false
		s.RateLimitsRefreshing = false
		s.BumpMessagesRevision()
	}
}

// BumpMessagesRevision marks the message slice as changed so transcript render
// caches can be invalidated without rescanning every message on each frame.
func (s *State) BumpMessagesRevision() {
	if s != nil {
		s.MessagesRevision++
		s.MessagesChangedFrom = 0
	}
}

// BumpMessagesRevisionFrom marks index as the earliest message that changed.
// Callers that know the mutated cell (the streaming tail) let the transcript
// skip re-fingerprinting the whole thread before it rebuilds.
func (s *State) BumpMessagesRevisionFrom(index int) {
	if s == nil {
		return
	}
	if index < 0 {
		index = 0
	}
	// Zero already means "unknown", which is the conservative full scan.
	if s.MessagesChangedFrom > index {
		s.MessagesChangedFrom = index
	}
	s.MessagesRevision++
}

func (s *State) RenderWelcome() string {
	var builder strings.Builder
	builder.WriteString("gcode (Go)\n")
	builder.WriteString(s.RenderStatusCard())
	builder.WriteString("\n")
	if cwd := strings.TrimSpace(s.CWD); cwd != "" {
		builder.WriteString("Directory: ")
		builder.WriteString(cwd)
		builder.WriteString("\n")
	}
	builder.WriteString("Type / for commands or /exit to quit.\n")
	return builder.String()
}

// statusCardIndent mirrors Rust `FieldFormatter::INDENT` ("  ") for the status
// card title and usage block (Rust #48754 status/format.rs).
const statusCardIndent = "  "

// RenderStatusCard mirrors the information density of the Rust CLI's /status
// panel while keeping RenderStatusLine compact for the footer.
func (s *State) RenderStatusCard() string {
	return s.RenderStatusCardWidth(80)
}

func (s *State) RenderStatusCardWidth(width int) string {
	if width < 1 {
		return ""
	}
	if s == nil {
		s = NewState(nil)
	}
	availableWidth := width
	// Rust #48754: keep a two-column title mark while there is room for it and
	// fall back to the outer indent in tiny terminals.
	indent := statusCardIndent
	if availableWidth < DisplayWidth(statusCardIndent)+2 {
		indent = ""
	}
	// Rust #43359: the status card shows the server-reported model provider id
	// only once a thread is attached, and shows it verbatim (including the
	// built-in providers).
	provider := statusModelProvider(s.Provider, s.ThreadID)
	// Rust status/card.rs falls back to "none" when no reasoning override or
	// config effort is set, so an unset effort prints "reasoning none".
	reasoning := displayValue(s.EffectiveReasoningEffort(), "none")
	// Rust #49145: the reasoning summaries setting is client-owned, so the card
	// keeps it only while no server connection owns the model settings.
	modelDetails := "reasoning " + reasoning
	if !s.RemoteConnection {
		modelDetails += ", summaries auto"
	}
	// Rust #61350: the card shows the catalog display label (status_model_display_name) and falls back to the model id when the catalog has no label.
	modelName := displayValue(s.ModelDisplayName, displayValue(s.Model, "default"))
	model := modelName + " (" + modelDetails + ")"
	header := ">_ OpenAI Codex"
	if version := strings.TrimSpace(s.CLIVersion); version != "" {
		header += " (v" + version + ")"
	}

	type statusFieldData struct {
		label            string
		value            string
		percentRemaining float64
		resets           string
		details          string
		window           bool
		separator        bool
		blankAfter       bool
	}
	fields := make([]statusFieldData, 0, 12)
	if server := s.ServerConnection; server != nil {
		serverValue := "Local background server"
		if !server.LocalDaemon {
			serverValue = displayValue(server.Address, "-")
			if version := strings.TrimSpace(server.Version); version != "" {
				serverValue += " (" + version + ")"
			}
		}
		fields = append(fields, statusFieldData{label: "Server", value: serverValue, blankAfter: true})
	}
	fields = append(fields, statusFieldData{label: "Model", value: model})
	if provider != "" {
		fields = append(fields, statusFieldData{label: "Model provider", value: provider})
	}
	fields = append(fields,
		statusFieldData{label: "Directory", value: displayValue(s.CWD, "-")},
		statusFieldData{label: "Permissions", value: statusPermissions(s.Sandbox, s.ApprovalPolicy)},
		statusFieldData{label: "Agents.md", value: displayValue(s.AgentsSummary, "<none>")},
	)
	if account := strings.TrimSpace(s.AccountDisplay); account != "" {
		fields = append(fields, statusFieldData{label: "Account", value: account})
	}
	// Rust #57366: the workspace is only meaningful when the credentials belong
	// to the built-in provider. A connected server owns its provider
	// definitions, so only the built-in id is certain there.
	workspace := strings.TrimSpace(s.WorkspaceDisplay)
	if s.RemoteConnection && !strings.EqualFold(strings.TrimSpace(s.Provider), "openai") &&
		strings.TrimSpace(s.Provider) != "" {
		workspace = ""
	}
	if workspace != "" {
		fields = append(fields, statusFieldData{label: "ChatGPT workspace", value: workspace})
	}
	if threadName := strings.TrimSpace(s.ThreadName); threadName != "" {
		fields = append(fields, statusFieldData{label: "Thread name", value: threadName})
	}
	collaborationMode := "Default"
	if s.PlanMode {
		collaborationMode = "Plan"
	}
	fields = append(fields, statusFieldData{label: "Collaboration mode", value: collaborationMode})
	if threadID := strings.TrimSpace(s.ThreadID); threadID != "" {
		fields = append(fields, statusFieldData{label: "Session", value: threadID})
	}

	usageFields := make([]statusFieldData, 0, 2+len(s.RateLimits))
	if !s.HasChatGPTAccount {
		usageFields = append(usageFields, statusFieldData{label: "Token usage", value: s.statusTokenUsage()})
	}
	if contextWindow := s.statusContextWindow(); contextWindow != "" {
		usageFields = append(usageFields, statusFieldData{label: "Context window", value: contextWindow})
	}
	if len(s.RateLimits) == 0 {
		limitsText := "data not available yet"
		if s.RateLimitsRefreshing {
			limitsText = "refresh requested; run /status again shortly."
		} else if s.RateLimitsLoaded {
			limitsText = "not available for this account"
		}
		usageFields = append(usageFields, statusFieldData{label: "Limits", value: limitsText})
	} else {
		stale := false
		for _, limit := range s.RateLimits {
			label := statusRateLimitLabel(limit.Label)
			if text := strings.TrimSpace(limit.Text); limit.IsText || text != "" {
				usageFields = append(usageFields, statusFieldData{label: label, value: text})
				continue
			}
			remaining := clampStatusPercent(100 - limit.UsedPercent)
			resets := ""
			if limit.ResetsAt != nil {
				resets = formatStatusReset(*limit.ResetsAt, limit.CapturedAt)
			}
			usageFields = append(usageFields, statusFieldData{
				label: label, value: statusRateLimitSummary(remaining), percentRemaining: remaining,
				resets: resets, details: strings.TrimSpace(limit.Details), window: true,
			})
			if !limit.CapturedAt.IsZero() && time.Since(limit.CapturedAt) > 15*time.Minute {
				stale = true
			}
		}
		if stale {
			warning := "limits may be stale - start new turn to refresh."
			if s.RateLimitsRefreshing {
				warning = "limits may be stale - run /status again shortly."
			}
			usageFields = append(usageFields, statusFieldData{label: "Warning", value: warning})
		}
	}
	for _, field := range s.StatusExtraFields {
		if field.SeparatorBefore {
			usageFields = append(usageFields, statusFieldData{separator: true})
		}
		usageFields = append(usageFields, statusFieldData{label: field.Label, value: field.Value})
	}

	labelWidth := DisplayWidth("Token usage")
	for _, item := range fields {
		if candidate := DisplayWidth(item.label); candidate > labelWidth {
			labelWidth = candidate
		}
	}
	for _, item := range usageFields {
		if candidate := DisplayWidth(item.label); candidate > labelWidth {
			labelWidth = candidate
		}
	}
	for _, label := range s.StatusLabelReserves {
		if candidate := DisplayWidth(label); candidate > labelWidth {
			labelWidth = candidate
		}
	}
	valueOffset := DisplayWidth(statusCardIndent) + labelWidth + 1 + 2
	valueWidth := max(0, availableWidth-valueOffset)
	// Rust #48754: the directory (and every other value) is never truncated;
	// long values wrap with continuation lines aligned under the value column.
	continuation := strings.Repeat(" ", valueOffset)
	if valueWidth == 0 {
		continuation = indent
	}

	type statusCardRow struct {
		text         string
		continuation string
	}
	rows := []statusCardRow{{text: indent + header, continuation: indent}, {}}
	showUsageLink := false
	if s.RequiresOpenAIAuth != nil {
		showUsageLink = *s.RequiresOpenAIAuth
	} else {
		providerLower := strings.ToLower(strings.TrimSpace(s.Provider))
		showUsageLink = providerLower == "" || strings.Contains(providerLower, "openai") || strings.Contains(providerLower, "codex")
	}
	if showUsageLink {
		rows = append(rows,
			statusCardRow{text: indent + AnnotateCompleteWebURLsInLine("Visit https://chatgpt.com/settings/usage for up-to-date"), continuation: indent},
			statusCardRow{text: indent + "information on rate limits and credits", continuation: indent},
			statusCardRow{},
		)
	}
	for _, item := range fields {
		rows = append(rows, statusCardRow{text: renderStatusField(item.label, item.value, labelWidth), continuation: continuation})
		if item.blankAfter {
			rows = append(rows, statusCardRow{})
		}
	}
	rows = append(rows, statusCardRow{})
	for _, item := range usageFields {
		if item.separator {
			rows = append(rows, statusCardRow{})
			continue
		}
		value := item.value
		if item.window {
			full := renderStatusLimitProgressBar(item.percentRemaining) + " " + item.value
			if DisplayWidth(full) <= valueWidth {
				value = full
			}
		}
		line := renderStatusField(item.label, value, labelWidth)
		if item.resets != "" {
			reset := "(resets " + item.resets + ")"
			if DisplayWidth(line)+1+DisplayWidth(reset) <= availableWidth {
				line += " " + reset
			} else {
				rows = append(rows, statusCardRow{text: line, continuation: continuation})
				line = strings.Repeat(" ", valueOffset) + reset
			}
		}
		rows = append(rows, statusCardRow{text: line, continuation: continuation})
		if item.details != "" {
			for _, detail := range wrapStatusText(item.details, max(1, valueWidth)) {
				rows = append(rows, statusCardRow{text: strings.Repeat(" ", valueOffset) + detail, continuation: continuation})
			}
		}
	}

	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, wrapStatusRowLines(row.text, availableWidth, row.continuation)...)
	}
	return strings.Join(out, "\n")
}

func (s *State) statusTokenUsage() string {
	usage := s.TotalTokenUsage
	return fmt.Sprintf("%s total  (%s input + %s output)", formatStatusTokensCompact(usage.BlendedTotal()), formatStatusTokensCompact(usage.NonCachedInput()), formatStatusTokensCompact(usage.OutputTokens))
}

func (s *State) statusContextWindow() string {
	if s.ModelContextWindow == nil || *s.ModelContextWindow <= 0 {
		return ""
	}
	used := s.LastTokenUsage.TokensInContextWindow()
	return fmt.Sprintf("%d%% left (%s used / %s)", s.LastTokenUsage.PercentOfContextWindowRemaining(*s.ModelContextWindow), formatStatusTokensCompact(used), formatStatusTokensCompact(*s.ModelContextWindow))
}

// renderStatusField mirrors the live Rust FieldFormatter::line layout
// (status/format.rs): a two-space indent, `label:`, then 2 + slack padding so
// every value starts at the same column as the continuation indent.
func renderStatusField(label string, value string, labelWidth int) string {
	return statusCardIndent + label + ":" + strings.Repeat(" ", 2+max(0, labelWidth-DisplayWidth(label))) + value
}

// statusRowVisibleWidth measures a status row in terminal columns, ignoring
// OSC-8 hyperlink annotations so they do not consume card columns.
func statusRowVisibleWidth(row string) int {
	return DisplayWidth(StripOSC8(row))
}

// wrapStatusRowLines wraps one status row to availableWidth, aligning
// continuation lines under the value column (Rust #48754 status/card.rs). Rows
// that still overflow after the continuation indent (a wide grapheme cannot fit
// underneath the value column) fall back to wrapping without it.
func wrapStatusRowLines(row string, availableWidth int, continuation string) []string {
	if availableWidth <= 0 {
		return []string{""}
	}
	if statusRowVisibleWidth(row) <= availableWidth {
		return []string{row}
	}
	// An OSC-8 annotation cannot survive a line split, so a row that has to wrap
	// is wrapped as plain text; the visible text stays complete.
	plain := StripOSC8(row)
	wrapped := wrapStatusRow(plain, availableWidth, StripOSC8(continuation))
	for _, line := range wrapped {
		if statusRowVisibleWidth(line) > availableWidth {
			return wrapStatusRow(plain, availableWidth, "")
		}
	}
	return wrapped
}

// wrapStatusRow greedily fills lines with the row's own words, splitting a word
// that cannot fit at grapheme boundaries so no characters are dropped. The
// separator whitespace at a wrap point is dropped, matching textwrap, so
// trimming and concatenating the lines reproduces the original text.
func wrapStatusRow(row string, availableWidth int, continuation string) []string {
	lines := []string{}
	indent := ""
	current := ""
	for _, token := range splitStatusRowTokens(row) {
		space := token.space
		if current == "" && indent != "" {
			space = ""
		}
		if DisplayWidth(indent)+DisplayWidth(current+space+token.word) <= availableWidth {
			current += space + token.word
			continue
		}
		remaining := token.word
		if current != "" {
			// textwrap moves a word that has a legal boundary before it to the
			// next line before hard-splitting it. This matters for Windows drive
			// paths: Unicode line breaking separates `D:` from the leading slash.
			lines = append(lines, indent+current)
			indent = continuation
			current = ""
		}
		for {
			limit := availableWidth - DisplayWidth(indent)
			if limit < 1 {
				limit = availableWidth
			}
			if limit < 1 || DisplayWidth(remaining) <= limit {
				break
			}
			piece, rest := splitStatusTextPrefix(remaining, limit)
			if piece == "" || rest == "" {
				break
			}
			lines = append(lines, indent+piece)
			remaining = rest
		}
		current = remaining
	}
	if current != "" {
		lines = append(lines, indent+current)
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return lines
}

type statusRowToken struct {
	space string
	word  string
}

// splitStatusRowTokens uses Unicode line-break opportunities, matching
// textwrap's default WordSeparator::UnicodeBreakProperties. Whitespace is kept
// with the following token so it can be discarded at a wrap point. Boundaries
// after hyphens are joined again to mirror WordSplitter::NoHyphenation.
func splitStatusRowTokens(row string) []statusRowToken {
	out := []statusRowToken{}
	pendingSpace := ""
	pendingWord := ""
	rest := row
	state := -1
	for rest != "" {
		segment, remainder, _, nextState := uniseg.FirstLineSegmentInString(rest, state)
		rest = remainder
		state = nextState
		pendingWord += segment
		if rest != "" && (strings.HasSuffix(pendingWord, "-") || strings.HasSuffix(pendingWord, "\u00ad")) {
			continue
		}
		word := strings.TrimRight(pendingWord, " ")
		trailingSpace := pendingWord[len(word):]
		if word == "" {
			pendingSpace += trailingSpace
		} else {
			out = append(out, statusRowToken{space: pendingSpace, word: word})
			pendingSpace = trailingSpace
		}
		pendingWord = ""
	}
	return out
}

// splitStatusTextPrefix splits text into a prefix no wider than limit and the
// remainder, always making progress even when one grapheme is wider than limit.
func splitStatusTextPrefix(text string, limit int) (string, string) {
	if text == "" {
		return "", ""
	}
	used := 0
	for index, r := range text {
		if index > 0 && used+DisplayWidth(string(r)) > limit {
			return text[:index], text[index:]
		}
		used += DisplayWidth(string(r))
	}
	return text, ""
}

func statusModelProvider(provider string, threadID string) string {
	if strings.TrimSpace(threadID) == "" {
		return ""
	}
	return strings.TrimSpace(provider)
}

func statusPermissions(sandbox string, approval string) string {
	sandbox = strings.TrimSpace(sandbox)
	approval = strings.TrimSpace(approval)
	if sandbox == "" {
		sandbox = "read-only"
	}
	if approval == "" {
		approval = "on-request"
	}
	approvalLabel := displayValue(approval, "default")
	if strings.EqualFold(approval, "on-request") {
		approvalLabel = "Ask for approval"
	}
	switch strings.ToLower(sandbox) {
	case "read-only", ":read-only":
		return "Read Only (" + approvalLabel + ")"
	case "workspace", "workspace-write", ":workspace", "auto":
		return "Workspace (" + approvalLabel + ")"
	case "danger-full-access", "full-access", ":danger-full-access":
		if strings.EqualFold(approval, "never") {
			return "Full Access"
		}
		return "No Sandbox (" + approvalLabel + ")"
	default:
		return "Custom (" + displayValue(sandbox, "default") + ", " + approvalLabel + ")"
	}
}

func formatStatusTokensCompact(value int64) string {
	if value <= 0 {
		return "0"
	}
	if value < 1000 {
		return fmt.Sprintf("%d", value)
	}
	scaled := float64(value) / 1_000
	suffix := "K"
	if value >= 999_500_000_000 {
		scaled, suffix = float64(value)/1_000_000_000_000, "T"
	} else if value >= 999_500_000 {
		scaled, suffix = float64(value)/1_000_000_000, "B"
	} else if value >= 999_500 {
		scaled, suffix = float64(value)/1_000_000, "M"
	}
	decimals := 0
	if scaled < 10 {
		decimals = 2
	} else if scaled < 100 {
		decimals = 1
	}
	formatted := fmt.Sprintf("%.*f", decimals, scaled)
	if strings.Contains(formatted, ".") {
		formatted = strings.TrimRight(strings.TrimRight(formatted, "0"), ".")
	}
	return formatted + suffix
}

func statusRateLimitLabel(label string) string {
	label = displayValue(strings.TrimSpace(label), "usage")
	lower := strings.ToLower(label)
	if strings.HasSuffix(lower, "limit") || lower == "limits" || lower == "credits" || lower == "warning" {
		return label
	}
	runes := []rune(label)
	if len(runes) > 0 {
		runes[0] = []rune(strings.ToUpper(string(runes[0])))[0]
	}
	return string(runes) + " limit"
}

func clampStatusPercent(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

func statusRateLimitSummary(percentRemaining float64) string {
	return fmt.Sprintf("%.0f%% left", percentRemaining)
}

func renderStatusLimitProgressBar(percentRemaining float64) string {
	filled := int(clampStatusPercent(percentRemaining)/100*20 + 0.5)
	return "[" + strings.Repeat("■", filled) + strings.Repeat("□", 20-filled) + "]"
}

func formatStatusReset(value time.Time, capturedAt time.Time) string {
	value = value.Local()
	if capturedAt.IsZero() {
		capturedAt = time.Now()
	}
	capturedAt = capturedAt.Local()
	format := SystemClockFormat()
	if value.Year() == capturedAt.Year() && value.YearDay() == capturedAt.YearDay() {
		return format.FormatTime(value)
	}
	return format.FormatTime(value) + " on " + value.Format("2 Jan")
}

func wrapStatusText(value string, width int) []string {
	words := strings.Fields(value)
	if len(words) == 0 {
		return nil
	}
	lines := []string{words[0]}
	for _, word := range words[1:] {
		last := len(lines) - 1
		if DisplayWidth(lines[last])+1+DisplayWidth(word) <= width {
			lines[last] += " " + word
		} else {
			lines = append(lines, word)
		}
	}
	return lines
}

func (s *State) RenderPrompt() string {
	return "> "
}

func (s *State) RenderStatusLine() string {
	if s == nil {
		return "Thread: new | Status: idle | Model: default | Approval: default | Sandbox: default"
	}
	return s.RenderStatusLineWithModelName("")
}

// RenderStatusLineWithModelName renders the legacy status line with the given
// model label. Rust's `StatusLineItem::ModelName` shows the model's catalog
// display name (chatwidget/status_surfaces.rs), so a caller with the model
// catalog passes the resolved name here; an empty label keeps the state's model.
func (s *State) RenderStatusLineWithModelName(modelName string) string {
	if s == nil {
		return "Thread: new | Status: idle | Model: default | Approval: default | Sandbox: default"
	}
	model := strings.TrimSpace(modelName)
	if model == "" {
		model = s.Model
	}
	parts := []string{
		"Thread: " + displayValue(s.ThreadID, "new"),
		"Status: " + displayValue(s.Status, "idle"),
		"Model: " + displayValue(model, "default"),
		"Approval: " + displayValue(s.ApprovalPolicy, "default"),
		"Sandbox: " + displayValue(s.Sandbox, "default"),
	}
	if s.PlanMode {
		parts = append(parts, "Mode: Plan")
	}
	if strings.TrimSpace(s.ReasoningEffort) != "" {
		parts = append(parts, "Reasoning: "+strings.TrimSpace(s.ReasoningEffort))
	}
	if strings.TrimSpace(s.PlanModeReasoningEffort) != "" {
		parts = append(parts, "Plan Reasoning: "+strings.TrimSpace(s.PlanModeReasoningEffort))
	}
	if strings.TrimSpace(s.Personality) != "" {
		parts = append(parts, "Personality: "+strings.TrimSpace(s.Personality))
	}
	if strings.TrimSpace(s.Provider) != "" {
		parts = append(parts, "Provider: "+strings.TrimSpace(s.Provider))
	}
	if s.Search {
		parts = append(parts, "Search: on")
	}
	if s.NoAltScreen {
		parts = append(parts, "Alt screen: off")
	}
	return strings.Join(parts, " | ")
}

func (s *State) EffectiveReasoningEffort() string {
	if s == nil {
		return ""
	}
	if s.PlanMode {
		if effort := strings.TrimSpace(s.PlanModeReasoningEffort); effort != "" {
			return effort
		}
		return planModeDefaultReasoningEffort
	}
	return strings.TrimSpace(s.ReasoningEffort)
}

func (s *State) ShouldPromptPlanReasoningScope(selectedModel string, selectedEffort string) bool {
	if s == nil || !s.PlanMode {
		return false
	}
	if strings.TrimSpace(selectedModel) == "" || strings.TrimSpace(selectedModel) != strings.TrimSpace(s.Model) {
		return false
	}
	selectedEffort = strings.TrimSpace(selectedEffort)
	if selectedEffort != s.EffectiveReasoningEffort() {
		return true
	}
	if strings.TrimSpace(s.PlanModeReasoningEffort) != "" && selectedEffort != strings.TrimSpace(s.ReasoningEffort) {
		return true
	}
	return false
}

func (s *State) RenderFrame() string {
	var builder strings.Builder
	builder.WriteString(s.RenderStatusLine())
	builder.WriteString("\n")
	builder.WriteString("----------------------------------------\n")
	if s == nil || len(s.Messages) == 0 {
		builder.WriteString("No messages yet.\n")
	} else {
		for _, message := range s.Messages {
			if message.Role == RoleHistory {
				builder.WriteString(strings.TrimRight(message.Text, "\r\n"))
				builder.WriteString("\n")
				continue
			}
			role := string(message.Role)
			if role == "" {
				role = string(RoleSystem)
			}
			text := message.Text
			if message.Role == RoleAssistant {
				text = eventmap.StripHiddenAssistantMarkup(text, false)
			}
			builder.WriteString(roleTitle(role))
			builder.WriteString(":\n")
			builder.WriteString(indentLines(text, "  "))
			builder.WriteString("\n")
		}
	}
	builder.WriteString("----------------------------------------\n")
	builder.WriteString("Commands: /help /keymap /status /usage /goal /statusline /title /config /debug-config /new /clear /copy /raw /diff /ps /stop /model /permissions /approval /sandbox /experimental /mcp /skills /plugins /apps /review /rename /theme /pets /plan /side /btw /agent /subagents /ide /vim /import /hooks /memories /feedback /resume /fork /archive /unarchive /delete /attach /image /url-image /clear-attachments /editor /logout /quit /exit\n")
	return builder.String()
}

func (s *State) RenderHelp() string {
	return strings.Join([]string{
		"Codex TUI commands:",
		"  /help                 show this command list",
		"  /keymap [CMD]         show or edit Rust TUI key bindings",
		"  /status               show current thread, model, approval and sandbox state",
		"  /usage [VIEW]         show account usage or token activity: daily, weekly, cumulative",
		"  /goal [ACTION]        show or manage the current thread goal",
		"  /statusline [ITEMS]   configure which items appear in the status line",
		"  /title [ITEMS]        configure which items appear in the terminal title",
		"  /config               open the settings panel",
		"  /debug-config         show config layers and requirement sources for debugging",
		"  /new                  start a fresh local thread",
		"  /clear                clear the terminal and start a new chat",
		"  /copy                 copy the last response or part of it",
		"  /raw [on|off]         toggle raw scrollback mode for clean terminal selection",
		"  /diff                 show git diff, including untracked files",
		"  /ps                   list background terminals",
		"  /stop                 stop all background terminals",
		"  /model [MODEL]        show or set the model for following turns",
		"  /permissions          open Rust-style model permissions menu",
		"  /approval [POLICY]    show or set approval policy: untrusted, on-request, never",
		"  /sandbox [PROFILE]    show or set sandbox profile",
		"  /experimental         toggle experimental features",
		"  /mcp [verbose]        list MCP tools; use /mcp verbose or /mcp login <name>",
		"  /skills               list or manage skills",
		"  /plugins              browse plugins",
		"  /apps                 manage apps",
		"  /review [PROMPT]      review current changes or custom instructions",
		"  /rename [NAME]        rename the current thread",
		"  /theme                choose a syntax highlighting theme",
		"  /pets                 choose or hide the terminal pet",
		"  /plan [PROMPT]        switch to Plan mode",
		"  /side [PROMPT]        start a side conversation",
		"  /agent                switch the active agent thread",
		"  /ide                  inspect IDE context",
		"  /vim                  toggle Vim mode for the composer",
		"  /import               import setup and recent chats from Claude Code",
		"  /hooks                view and manage lifecycle hooks",
		"  /memories             configure memory use and generation",
		"  /feedback             send logs to maintainers",
		"  /setup-default-sandbox set up elevated agent sandbox",
		"  /resume               resume a saved chat",
		"  /fork                 fork the current chat",
		"  /archive              archive this session",
		"  /unarchive            unarchive a previous session",
		"  /delete               permanently delete this session",
		"  /attach PATH          attach a file path to the next prompt",
		"  /image PATH           attach a local image path to the next prompt",
		"  /url-image URL        attach a remote image URL to the next prompt",
		"  /clear-attachments    remove pending prompt attachments",
		"  /editor               edit current draft in $VISUAL or $EDITOR",
		"  /logout               log out of Codex",
		"  /exit                 quit",
	}, "\n") + "\n"
}

func (s *State) RenderSetting(name string, value string) string {
	return fmt.Sprintf("%s: %s\n", name, displayValue(value, "default"))
}

type Command string

const (
	CommandHelp             Command = "help"
	CommandKeymap           Command = "keymap"
	CommandStatus           Command = "status"
	CommandDaemon           Command = "daemon"
	CommandRemoteControl    Command = "rc"
	CommandDaybreak         Command = "daybreak"
	CommandWarnings         Command = "warnings"
	CommandUsage            Command = "usage"
	CommandGoal             Command = "goal"
	CommandStatusline       Command = "statusline"
	CommandTitle            Command = "title"
	CommandConfig           Command = "config"
	CommandDebugConfig      Command = "debug-config"
	CommandNew              Command = "new"
	CommandWorktree         Command = "worktree"
	CommandInit             Command = "init"
	CommandCompact          Command = "compact"
	CommandRecap            Command = "recap"
	CommandClear            Command = "clear"
	CommandCopy             Command = "copy"
	CommandExport           Command = "export"
	CommandRaw              Command = "raw"
	CommandTUI              Command = "tui"
	CommandDiff             Command = "diff"
	CommandPs               Command = "ps"
	CommandStop             Command = "stop"
	CommandModel            Command = "model"
	CommandPresets          Command = "presets"
	CommandFast             Command = "fast"
	CommandPlan             Command = "plan"
	CommandAgent            Command = "agent"
	CommandAgents           Command = "agents"
	CommandSide             Command = "side"
	CommandPermissions      Command = "permissions"
	CommandApproval         Command = "approval"
	CommandSandbox          Command = "sandbox"
	CommandExperimental     Command = "experimental"
	CommandReview           Command = "review"
	CommandRename           Command = "rename"
	CommandMention          Command = "mention"
	CommandSkills           Command = "skills"
	CommandHooks            Command = "hooks"
	CommandMcp              Command = "mcp"
	CommandApps             Command = "apps"
	CommandPlugins          Command = "plugins"
	CommandTheme            Command = "theme"
	CommandPets             Command = "pets"
	CommandIde              Command = "ide"
	CommandVim              Command = "vim"
	CommandAutoReview       Command = "approve"
	CommandMemories         Command = "memories"
	CommandFeedback         Command = "feedback"
	CommandApp              Command = "app"
	CommandImport           Command = "import"
	CommandElevateSandbox   Command = "setup-default-sandbox"
	CommandRollout          Command = "rollout"
	CommandVoice            Command = "voice"
	CommandTestApproval     Command = "test-approval"
	CommandMemoryDrop       Command = "debug-m-drop"
	CommandMemoryUpdate     Command = "debug-m-update"
	CommandResume           Command = "resume"
	CommandFork             Command = "fork"
	CommandCd               Command = "cd"
	CommandPwd              Command = "pwd"
	CommandArchive          Command = "archive"
	CommandUnarchive        Command = "unarchive"
	CommandDelete           Command = "delete"
	CommandAttach           Command = "attach"
	CommandImage            Command = "image"
	CommandURLImage         Command = "url-image"
	CommandClearAttachments Command = "clear-attachments"
	CommandEditor           Command = "editor"
	CommandLogout           Command = "logout"
	CommandExit             Command = "exit"
	CommandUnknown          Command = "unknown"
)

type CommandInvocation struct {
	Command Command
	Args    string
	Name    string
}

func ParseCommand(input string) (*CommandInvocation, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return nil, false
	}
	name := strings.ToLower(fields[0])
	if name == "exit" || name == "quit" {
		return &CommandInvocation{Command: CommandExit, Name: name}, true
	}
	if !strings.HasPrefix(name, "/") {
		return nil, false
	}
	args := ""
	if len(fields) > 1 {
		args = strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
	}
	switch name {
	case "/keymap", "/keys":
		return &CommandInvocation{Command: CommandKeymap, Args: args, Name: name}, true
	case "/status":
		return &CommandInvocation{Command: CommandStatus, Args: args, Name: name}, true
	case "/daemon":
		return &CommandInvocation{Command: CommandDaemon, Args: args, Name: name}, true
	case "/rc", "/remote":
		return &CommandInvocation{Command: CommandRemoteControl, Args: args, Name: name}, true
	case "/daybreak":
		return &CommandInvocation{Command: CommandDaybreak, Args: args, Name: name}, true
	case "/warnings":
		return &CommandInvocation{Command: CommandWarnings, Args: args, Name: name}, true
	case "/usage":
		return &CommandInvocation{Command: CommandUsage, Args: args, Name: name}, true
	case "/goal":
		return &CommandInvocation{Command: CommandGoal, Args: args, Name: name}, true
	case "/statusline":
		return &CommandInvocation{Command: CommandStatusline, Args: args, Name: name}, true
	case "/title":
		return &CommandInvocation{Command: CommandTitle, Args: args, Name: name}, true
	case "/config":
		return &CommandInvocation{Command: CommandConfig, Args: args, Name: name}, true
	case "/debug-config":
		return &CommandInvocation{Command: CommandDebugConfig, Args: args, Name: name}, true
	case "/new":
		return &CommandInvocation{Command: CommandNew, Args: args, Name: name}, true
	case "/worktree":
		return &CommandInvocation{Command: CommandWorktree, Args: args, Name: name}, true
	case "/init":
		return &CommandInvocation{Command: CommandInit, Args: args, Name: name}, true
	case "/compact":
		return &CommandInvocation{Command: CommandCompact, Args: args, Name: name}, true
	case "/recap":
		return &CommandInvocation{Command: CommandRecap, Args: args, Name: name}, true
	case "/clear":
		return &CommandInvocation{Command: CommandClear, Args: args, Name: name}, true
	case "/copy":
		return &CommandInvocation{Command: CommandCopy, Args: args, Name: name}, true
	case "/export":
		return &CommandInvocation{Command: CommandExport, Args: args, Name: name}, true
	case "/raw":
		return &CommandInvocation{Command: CommandRaw, Args: args, Name: name}, true
	case "/tui":
		return &CommandInvocation{Command: CommandTUI, Args: args, Name: name}, true
	case "/diff":
		return &CommandInvocation{Command: CommandDiff, Args: args, Name: name}, true
	case "/ps":
		return &CommandInvocation{Command: CommandPs, Args: args, Name: name}, true
	case "/stop", "/clean":
		return &CommandInvocation{Command: CommandStop, Args: args, Name: name}, true
	case "/model":
		return &CommandInvocation{Command: CommandModel, Args: args, Name: name}, true
	case "/presets":
		return &CommandInvocation{Command: CommandPresets, Args: args, Name: name}, true
	case "/fast":
		return &CommandInvocation{Command: CommandFast, Args: args, Name: name}, true
	case "/plan":
		return &CommandInvocation{Command: CommandPlan, Args: args, Name: name}, true
	case "/agent", "/subagents":
		return &CommandInvocation{Command: CommandAgent, Args: args, Name: name}, true
	case "/agents":
		return &CommandInvocation{Command: CommandAgents, Args: args, Name: name}, true
	case "/side", "/btw":
		return &CommandInvocation{Command: CommandSide, Args: args, Name: name}, true
	case "/permissions":
		return &CommandInvocation{Command: CommandPermissions, Args: args, Name: name}, true
	case "/experimental":
		return &CommandInvocation{Command: CommandExperimental, Args: args, Name: name}, true
	case "/review":
		return &CommandInvocation{Command: CommandReview, Args: args, Name: name}, true
	case "/rename":
		return &CommandInvocation{Command: CommandRename, Args: args, Name: name}, true
	case "/mention":
		return &CommandInvocation{Command: CommandMention, Args: args, Name: name}, true
	case "/skills":
		return &CommandInvocation{Command: CommandSkills, Args: args, Name: name}, true
	case "/hooks":
		return &CommandInvocation{Command: CommandHooks, Args: args, Name: name}, true
	case "/mcp":
		return &CommandInvocation{Command: CommandMcp, Args: args, Name: name}, true
	case "/apps":
		return &CommandInvocation{Command: CommandApps, Args: args, Name: name}, true
	case "/plugins":
		return &CommandInvocation{Command: CommandPlugins, Args: args, Name: name}, true
	case "/theme":
		return &CommandInvocation{Command: CommandTheme, Args: args, Name: name}, true
	case "/pets", "/pet":
		return &CommandInvocation{Command: CommandPets, Args: args, Name: name}, true
	case "/ide":
		return &CommandInvocation{Command: CommandIde, Args: args, Name: name}, true
	case "/vim":
		return &CommandInvocation{Command: CommandVim, Args: args, Name: name}, true
	case "/approve":
		return &CommandInvocation{Command: CommandAutoReview, Args: args, Name: name}, true
	case "/memories":
		return &CommandInvocation{Command: CommandMemories, Args: args, Name: name}, true
	case "/feedback":
		return &CommandInvocation{Command: CommandFeedback, Args: args, Name: name}, true
	case "/app":
		return &CommandInvocation{Command: CommandApp, Args: args, Name: name}, true
	case "/import":
		return &CommandInvocation{Command: CommandImport, Args: args, Name: name}, true
	case "/setup-default-sandbox":
		return &CommandInvocation{Command: CommandElevateSandbox, Args: args, Name: name}, true
	case "/rollout":
		return &CommandInvocation{Command: CommandRollout, Args: args, Name: name}, true
	case "/voice":
		return &CommandInvocation{Command: CommandVoice, Args: args, Name: name}, true
	case "/test-approval":
		return &CommandInvocation{Command: CommandTestApproval, Args: args, Name: name}, true
	case "/debug-m-drop":
		return &CommandInvocation{Command: CommandMemoryDrop, Args: args, Name: name}, true
	case "/debug-m-update":
		return &CommandInvocation{Command: CommandMemoryUpdate, Args: args, Name: name}, true
	case "/resume":
		return &CommandInvocation{Command: CommandResume, Args: args, Name: name}, true
	case "/fork":
		return &CommandInvocation{Command: CommandFork, Args: args, Name: name}, true
	case "/cd":
		return &CommandInvocation{Command: CommandCd, Args: args, Name: name}, true
	case "/pwd", "/cwd":
		return &CommandInvocation{Command: CommandPwd, Args: args, Name: name}, true
	case "/archive":
		return &CommandInvocation{Command: CommandArchive, Args: args, Name: name}, true
	case "/delete":
		return &CommandInvocation{Command: CommandDelete, Args: args, Name: name}, true
	case "/logout":
		return &CommandInvocation{Command: CommandLogout, Args: args, Name: name}, true
	case "/exit", "/quit":
		return &CommandInvocation{Command: CommandExit, Args: args, Name: name}, true
	default:
		return &CommandInvocation{Command: CommandUnknown, Args: args, Name: name}, true
	}
}

// UnrecognizedSlashCommandMessage mirrors Rust's slash dispatch notice
// (`chatwidget::slash_dispatch`): an unknown slash input is answered with an
// info line rather than a command list.
func UnrecognizedSlashCommandMessage(name string) string {
	name = strings.TrimPrefix(strings.TrimSpace(name), "/")
	return "Unrecognized command '/" + name + "'. Type \"/\" for a list of supported commands."
}

func ValidApprovalPolicy(value string) bool {
	switch strings.TrimSpace(value) {
	case "untrusted", "on-request", "never":
		return true
	default:
		return false
	}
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

func displayValue(value string, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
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

func roleTitle(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return "System"
	}
	return strings.ToUpper(role[:1]) + role[1:]
}
