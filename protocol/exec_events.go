package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"codex_go/utils"
)

type ThreadEvent struct {
	Type string `json:"type"`

	ThreadID string `json:"thread_id,omitempty"`
	// TurnID is the server-assigned turn identity. The exec JSON stream omits it;
	// the TUI carries it so a real new turn is distinguishable from a repeated
	// turn/started notification (Rust's turn-id keyed turn-tip cadence).
	TurnID     string             `json:"turnId,omitempty"`
	Usage      *Usage             `json:"usage,omitempty"`
	Error      *ThreadError       `json:"error,omitempty"`
	Item       *ThreadItem        `json:"item,omitempty"`
	Delta      *Delta             `json:"delta,omitempty"`
	RateLimit  *RateLimitSnapshot `json:"rateLimit,omitempty"`
	TokenUsage *ThreadTokenUsage  `json:"tokenUsage,omitempty"`
	// StartedAtMS carries the item-started wall clock (Unix epoch
	// milliseconds) for events whose lifetime needs a live timer, such as a
	// context compaction item resumed from an app-server snapshot.
	StartedAtMS *int64 `json:"startedAtMs,omitempty"`
	// InternalTurnID carries the in-process turn identity when the public exec
	// JSON event intentionally omits it. The TUI needs the id to scope safety
	// recourse to the blocked turn.
	InternalTurnID string `json:"-"`
	// Metadata carries internal-only turn moderation metadata
	// (turn/moderationMetadata). The exec JSON stream never encodes it.
	Metadata any `json:"-"`
	// TurnFailed marks an internal turn/completed for a failed turn. The exec
	// JSON stream reports failures as `error`/`turn.failed` events instead, so
	// this flag never leaves the TUI.
	TurnFailed bool `json:"-"`
	// Summary and Details carry an app-server deprecation notice
	// (Rust #47065 deprecationNotice notification).
	Summary string `json:"summary,omitempty"`
	Details string `json:"details,omitempty"`
	// ContentFormat labels an assistant message delta with the renderer
	// format of its message (Rust #69525
	// AgentMessageContentDeltaEvent.content_format). It is in-process only:
	// the exec JSON event shape does not carry it.
	ContentFormat *AgentMessageFormat `json:"-"`
}

type ThreadTokenUsage struct {
	Total              Usage  `json:"total"`
	Last               Usage  `json:"last"`
	ModelContextWindow *int64 `json:"modelContextWindow,omitempty"`
}

type Usage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens,omitempty"`
}

func TokenUsageUpdated(usage ThreadTokenUsage) ThreadEvent {
	return ThreadEvent{Type: "thread.token_usage.updated", TokenUsage: &usage}
}

func Reconnecting(attempt, max uint64, message string) ThreadEvent {
	title := fmt.Sprintf("Reconnecting... %d/%d", attempt, max)
	return ThreadEvent{Type: "turn.reconnecting", Item: &ThreadItem{Type: "reconnecting", Message: title, Output: message}}
}

func Reconnected() ThreadEvent {
	return ThreadEvent{Type: "turn.reconnected", Item: &ThreadItem{Type: "reconnecting"}}
}

func Compacting() ThreadEvent {
	return ThreadEvent{Type: "turn.compacting", Item: &ThreadItem{Type: "compaction", Message: "Compacting context..."}}
}

func Compacted() ThreadEvent {
	return ThreadEvent{Type: "turn.compacted", Item: &ThreadItem{Type: "compaction"}}
}

// DeprecationNotice carries an app-server deprecation notice into the
// transcript (Rust #47065 TUI deprecationNotice notification).
func DeprecationNotice(summary, details string) ThreadEvent {
	return ThreadEvent{Type: "deprecation.notice", Summary: summary, Details: details}
}

type RateLimitSnapshot struct {
	LimitID              string           `json:"limitId,omitempty"`
	LimitName            string           `json:"limitName,omitempty"`
	Primary              *RateLimitWindow `json:"primary,omitempty"`
	Secondary            *RateLimitWindow `json:"secondary,omitempty"`
	Credits              *CreditsSnapshot `json:"credits,omitempty"`
	PlanType             string           `json:"planType,omitempty"`
	RateLimitReachedType string           `json:"rateLimitReachedType,omitempty"`
}

type RateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int64  `json:"windowDurationMins,omitempty"`
	ResetsAt           *int64  `json:"resetsAt,omitempty"`
}

type CreditsSnapshot struct {
	HasCredits bool    `json:"hasCredits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance,omitempty"`
}

type ThreadError struct {
	Message string `json:"message"`
	// Kind carries the app-server codex error classification for in-process
	// consumers (for example "cyberPolicy"); exec JSON never encodes it.
	Kind string `json:"-"`
}

// CommandAction is the command-execution display action supplied by the app
// server (Rust's `CommandAction`). The TUI renders these instead of re-parsing
// the raw command so a shell alias the executor cannot classify stays Unknown.
type CommandAction struct {
	Type    string `json:"type"`
	Command string `json:"command,omitempty"`
	Name    string `json:"name,omitempty"`
	Path    string `json:"path,omitempty"`
	Query   string `json:"query,omitempty"`
}

// MessageFileEnvironment identifies the environment from which an agent
// message was written. Paths use that computer's native syntax and grant no
// access to its files.
type MessageFileEnvironment struct {
	EnvironmentID  string   `json:"environmentId"`
	CWD            *string  `json:"cwd"`
	WorkspaceRoots []string `json:"workspaceRoots"`
}

type ThreadItem struct {
	execItem bool

	ID   string `json:"id"`
	Type string `json:"type"`

	// Summary and Content carry a reasoning item's summary lines and raw
	// reasoning content, mirroring Rust's ThreadItem::Reasoning { summary,
	// content }.
	Summary []string `json:"summary,omitempty"`
	Content []string `json:"content,omitempty"`

	Message  string `json:"message,omitempty"`
	Severity string `json:"severity,omitempty"`
	Name     string `json:"name,omitempty"`
	Text     string `json:"text,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Delivery string `json:"delivery,omitempty"`
	// FileEnvironment is captured on agent messages written in a remote
	// environment. Older history and local messages omit it.
	FileEnvironment *MessageFileEnvironment `json:"-"`
	// ContentFormat labels assistant text that needs renderer processing
	// before display (Rust #69525 AgentMessageItem.content_format). It is
	// in-process only: the exec JSON item shape does not carry it.
	ContentFormat *AgentMessageFormat `json:"-"`
	// Rendering holds renderer-provided display output stored alongside the
	// original assistant message (Rust #69525 AgentMessageItem.rendering).
	// It is in-process only.
	Rendering *RenderedAgentMessage `json:"-"`
	ToolName  string                `json:"tool_name,omitempty"`
	CallID    string                `json:"call_id,omitempty"`
	Input     string                `json:"input,omitempty"`
	Output    string                `json:"output,omitempty"`
	Query     string                `json:"query,omitempty"`
	Action    map[string]any        `json:"action,omitempty"`
	// Path carries the local artifact of an imageView item (Rust
	// ThreadItem::ImageView { id, path }).
	Path string `json:"path,omitempty"`
	// PathURI is the environment-qualified imageView location (Rust #69103
	// ThreadItem::ImageView.path_uri). It stays nil when no safe link exists.
	PathURI *utils.EnvironmentPathURI `json:"path_uri,omitempty"`
	// EnvironmentCwd is the registered working directory a file change ran
	// against (Rust #69076/#69499 FileChangeItem.environment_cwd). It stays
	// in-process: the exec JSON item shape does not carry it.
	EnvironmentCwd *utils.RegisteredPath `json:"-"`
	// Results carries the structured results a web search returned, mirroring
	// Rust's `WebSearchItem { results }`. The pointer keeps Rust's distinction
	// between an absent field and a present-but-empty array.
	Results *[]any       `json:"results,omitempty"`
	Changes []FileChange `json:"changes,omitempty"`
	Server  string       `json:"server,omitempty"`
	Tool    string       `json:"tool,omitempty"`
	// ServerEnvironmentID is the MCP registration scope a tool call reached
	// (Rust #61257). It stays nil for local and thread-wide registrations,
	// which also keeps older records readable.
	ServerEnvironmentID *string                      `json:"environmentId,omitempty"`
	SenderThreadID      string                       `json:"sender_thread_id,omitempty"`
	ReceiverThreadIDs   *[]string                    `json:"receiver_thread_ids,omitempty"`
	Prompt              *string                      `json:"prompt,omitempty"`
	AgentsStates        *map[string]CollabAgentState `json:"agents_states,omitempty"`
	ActivityKind        string                       `json:"kind,omitempty"`
	AgentThreadID       string                       `json:"agent_thread_id,omitempty"`
	AgentPath           string                       `json:"agent_path,omitempty"`
	// Model and ReasoningEffort are the resolved settings of a started sub-agent
	// activity (Rust #51463); older records and other activity kinds omit them.
	Model           *string        `json:"model,omitempty"`
	ReasoningEffort *string        `json:"reasoning_effort,omitempty"`
	Arguments       *any           `json:"arguments,omitempty"`
	Result          *MCPToolResult `json:"result,omitempty"`
	CallError       *MCPToolError  `json:"error,omitempty"`
	Command         string         `json:"command,omitempty"`
	// CommandActions preserves the app server's parsed display actions for a
	// commandExecution item. A nil pointer means the payload omitted them, so
	// the TUI keeps its local-parse fallback; a present-but-empty slice keeps
	// Rust's "no standard action" result instead of re-deriving one. It stays
	// in-process: the exec/SDK JSON shape does not carry command actions.
	CommandActions   *[]CommandAction `json:"-"`
	PluginID         string           `json:"plugin_id,omitempty"`
	ScriptPath       string           `json:"script_path,omitempty"`
	AggregatedOutput *string          `json:"aggregated_output,omitempty"`
	ExitCode         *int             `json:"exit_code,omitempty"`
	Status           string           `json:"status,omitempty"`
	Stdout           string           `json:"stdout,omitempty"`
	Stderr           string           `json:"stderr,omitempty"`
	AutoApproved     *bool            `json:"auto_approved,omitempty"`
	RevisedPrompt    string           `json:"revised_prompt,omitempty"`
	SavedPath        string           `json:"saved_path,omitempty"`
	// SavedPathURI is the environment-qualified generated image location
	// (Rust #69103 ImageGenerationItem.saved_path_uri).
	SavedPathURI *utils.EnvironmentPathURI `json:"saved_path_uri,omitempty"`
	// SavedPathDisplay keeps the original spelling for display only when the
	// producing machine is unknown and saved_path cannot represent it (Rust
	// #69103 ImageGenerationItem.saved_path_display).
	SavedPathDisplay      *string `json:"saved_path_display,omitempty"`
	TransparentBackground *bool   `json:"transparent_background,omitempty"`
	// GenerationID is the backend-provided image generation identifier
	// (Rust #57552). It is omitted for older records that predate the field.
	GenerationID *string `json:"generation_id,omitempty"`
	// ImageMetadata carries the per-image backend metadata exposed on
	// image-generation items (Rust #62871). Empty metadata stays out of the
	// serialized item.
	ImageMetadata map[string]any `json:"imageMetadata,omitempty"`
	Success       *bool          `json:"success,omitempty"`
	Items         []TodoItem     `json:"items,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	// ClientID is the app server's echoed clientUserMessageId on a completed
	// user message (Rust #42451). It lets the TUI acknowledge the exact pending
	// steer even when several submissions carry identical content. The value is
	// in-process only: the exec/SDK item shape does not carry it.
	ClientID string `json:"-"`
	// ImageCount counts the image parts of a completed user message. Together
	// with Text it forms the legacy compare key used for older app servers that
	// do not echo submission IDs.
	ImageCount int `json:"-"`
}

type TodoItem struct {
	Text      string `json:"text"`
	Completed bool   `json:"completed"`
}

type FileChange struct {
	Path string `json:"path"`
	// PathURI is the environment-qualified file link (Rust #69076). Older
	// servers omit it and it stays nil when the path cannot be resolved.
	PathURI *utils.EnvironmentPathURI `json:"path_uri,omitempty"`
	Kind    string                    `json:"kind"`
	// MovePathURI is the environment-qualified rename destination (Rust #69076).
	MovePathURI *utils.EnvironmentPathURI `json:"move_path_uri,omitempty"`
	// Diff and MovePath are retained for in-process consumers such as the TUI,
	// but the public exec/SDK event shape intentionally matches Rust and only
	// serializes path, kind and the optional URIs.
	Diff     string `json:"-"`
	MovePath string `json:"-"`
}

type MCPToolResult struct {
	Content           []any `json:"content"`
	Meta              any   `json:"_meta,omitempty"`
	StructuredContent any   `json:"structured_content"`
}

type MCPToolError struct {
	Message string `json:"message"`
}

type CollabAgentState struct {
	Status  string  `json:"status"`
	Message *string `json:"message"`
}

type Delta struct {
	ItemID string `json:"item_id"`
	Text   string `json:"text,omitempty"`
	Input  string `json:"input,omitempty"`
	CallID string `json:"call_id,omitempty"`
}

func ThreadStarted(threadID string) ThreadEvent {
	return ThreadEvent{
		Type:     "thread.started",
		ThreadID: threadID,
	}
}

func CommandExecutionItemWithAttribution(id string, command string, aggregatedOutput string, exitCode *int, status string, pluginID string, scriptPath string) ThreadItem {
	item := CommandExecutionItem(id, command, aggregatedOutput, exitCode, status)
	item.PluginID = pluginID
	item.ScriptPath = scriptPath
	return item
}

func TurnStarted() ThreadEvent {
	return ThreadEvent{Type: "turn.started"}
}

// TurnStartedWithID carries the server's turn id (see ThreadEvent.TurnID).
func TurnStartedWithID(turnID string) ThreadEvent {
	return ThreadEvent{Type: "turn.started", TurnID: strings.TrimSpace(turnID)}
}

func AgentMessageItem(id, text string) ThreadItem {
	return AgentMessageItemWithPhase(id, text, "")
}

func AgentMessageItemWithPhase(id, text, phase string) ThreadItem {
	return ThreadItem{
		ID:    id,
		Type:  "agent_message",
		Text:  text,
		Phase: phase,
	}
}

// AsyncAgentMessageItem mirrors Rust AgentMessageItem with
// delivery: AgentMessageDelivery::Async (#39312): a user-visible agent
// message sent without ending the current turn.
func AsyncAgentMessageItem(id, text string) ThreadItem {
	return ThreadItem{
		ID:       id,
		Type:     "agent_message",
		Text:     text,
		Phase:    "final_answer",
		Delivery: "async",
	}
}

func PlanItem(id, text string) ThreadItem {
	return ThreadItem{ID: id, Type: "plan", Text: text}
}

func PlanDelta(itemID, text string) ThreadEvent {
	return ThreadEvent{Type: "item.plan.delta", Delta: &Delta{ItemID: itemID, Text: text}}
}

// ImageGenerationFailure mirrors the Rust ImageGenerationFailure enum
// (Rust #38024): the wire shape is a tagged object with type "usageLimitExceeded".
type ImageGenerationFailure struct {
	Type     string `json:"type"`
	LimitID  string `json:"limitId"`
	ResetsAt *int64 `json:"resetsAt"`
}

func UsageLimitExceededFailure(limitID string, resetsAt *int64) ImageGenerationFailure {
	return ImageGenerationFailure{Type: "usageLimitExceeded", LimitID: limitID, ResetsAt: resetsAt}
}

func ImageGenerationItem(id string, status string, revisedPrompt string, savedPath string, transparentBackground ...*bool) ThreadItem {
	var transparent *bool
	if len(transparentBackground) > 0 {
		transparent = transparentBackground[0]
	}
	return ImageGenerationItemWithID(id, status, revisedPrompt, savedPath, transparent, nil)
}

// ImageGenerationItemWithID builds an image-generation item that also carries
// the backend-provided generation id (Rust #57552).
func ImageGenerationItemWithID(id string, status string, revisedPrompt string, savedPath string, transparentBackground *bool, generationID *string) ThreadItem {
	return ImageGenerationItemWithMetadata(id, status, revisedPrompt, savedPath, transparentBackground, generationID, nil)
}

// ImageGenerationItemWithMetadata also carries the per-image backend metadata
// (Rust #62871); empty metadata is omitted from the item and its metadata map.
func ImageGenerationItemWithMetadata(id string, status string, revisedPrompt string, savedPath string, transparentBackground *bool, generationID *string, imageMetadata map[string]any) ThreadItem {
	metadata := map[string]any{
		"status":         status,
		"revisedPrompt":  revisedPrompt,
		"revised_prompt": revisedPrompt,
		"savedPath":      savedPath,
		"saved_path":     savedPath,
	}
	if generationID != nil && *generationID != "" {
		metadata["generationId"] = *generationID
		metadata["generation_id"] = *generationID
	}
	if len(imageMetadata) > 0 {
		metadata["imageMetadata"] = imageMetadata
		metadata["image_metadata"] = imageMetadata
	}
	return ThreadItem{
		ID:                    id,
		Type:                  "imageGeneration",
		Status:                status,
		RevisedPrompt:         revisedPrompt,
		SavedPath:             savedPath,
		TransparentBackground: transparentBackground,
		GenerationID:          generationID,
		ImageMetadata:         imageMetadata,
		Metadata:              metadata,
	}
}

func ToolCallItem(id string, toolName string, input string) ThreadItem {
	return ThreadItem{
		ID:       id,
		Type:     "tool_call",
		ToolName: toolName,
		Input:    input,
	}
}

func ToolCallItemWithCallID(id string, callID string, toolName string, input string) ThreadItem {
	item := ToolCallItem(id, toolName, input)
	item.CallID = callID
	return item
}

func ToolOutputItem(id string, toolName string, output string, success bool) ThreadItem {
	return ToolOutputItemWithMetadata(id, toolName, output, success, nil)
}

func ToolOutputItemWithMetadata(id string, toolName string, output string, success bool, metadata map[string]any) ThreadItem {
	return ThreadItem{
		ID:       id,
		Type:     "tool_output",
		ToolName: toolName,
		Output:   output,
		Success:  &success,
		Metadata: metadata,
	}
}

func ToolOutputItemWithCallID(id string, callID string, toolName string, output string, success bool, metadata map[string]any) ThreadItem {
	item := ToolOutputItemWithMetadata(id, toolName, output, success, metadata)
	item.CallID = callID
	return item
}

func TodoListItem(id string, items []TodoItem) ThreadItem {
	copied := append([]TodoItem(nil), items...)
	return ThreadItem{
		ID:    id,
		Type:  "todo_list",
		Items: copied,
	}
}

func MCPToolCallItem(id string, server string, tool string, arguments any, result *MCPToolResult, callErr *MCPToolError, status string) ThreadItem {
	return ThreadItem{
		ID:        id,
		Type:      "mcp_tool_call",
		Server:    server,
		Tool:      tool,
		Arguments: anyValue(arguments),
		Result:    result,
		CallError: callErr,
		Status:    status,
	}
}

func CollabToolCallItem(id string, collabTool string, senderThreadID string, receiverThreadIDs []string, prompt *string, agentsStates map[string]CollabAgentState, status string) ThreadItem {
	receivers := append([]string(nil), receiverThreadIDs...)
	if receivers == nil {
		receivers = []string{}
	}
	states := cloneCollabAgentStates(agentsStates)
	if states == nil {
		states = map[string]CollabAgentState{}
	}
	return ThreadItem{
		ID:                id,
		Type:              "collab_tool_call",
		Tool:              collabTool,
		SenderThreadID:    senderThreadID,
		ReceiverThreadIDs: &receivers,
		Prompt:            cloneStringPointer(prompt),
		AgentsStates:      &states,
		Status:            status,
	}
}

// CollabWaitCallPolicy reshapes the collected states of a completed wait_agent
// call like Rust #65287: the call fails when a target errored or is missing, and
// only the targets the wait actually observed stay in the item, so a rejected
// target is never listed as a completed agent. The receiver IDs are the sorted
// keys that remain, which Rust derives from its own retained status map.
func CollabWaitCallPolicy(status string, states map[string]CollabAgentState) (string, []string) {
	if !collabStatusKindIs(status, "failed") {
		for _, state := range states {
			if collabAgentStatusFailsWait(state.Status) {
				status = "failed"
				break
			}
		}
	}
	receivers := make([]string, 0, len(states))
	for id, state := range states {
		if CollabAgentStatusMissing(state.Status) {
			continue
		}
		receivers = append(receivers, id)
	}
	sort.Strings(receivers)
	return status, receivers
}

// CollabAgentStatusMissing reports whether a collab agent status names a target
// the wait never observed (Rust `CollabAgentStatus::NotFound`), so a wait row
// keeps it out of the completed agent list.
func CollabAgentStatusMissing(status string) bool {
	return collabStatusKindIs(status, "notfound")
}

// collabAgentStatusFailsWait mirrors Rust's `wait_tool_call_status`, which fails
// the call when any collected target errored or was missing.
func collabAgentStatusFailsWait(status string) bool {
	return collabStatusKindIs(status, "errored") || CollabAgentStatusMissing(status)
}

// collabStatusKindIs compares collab statuses ignoring case and separators, so
// the app server's camelCase vocabulary and the exec/SDK shape agree.
func collabStatusKindIs(status string, kind string) bool {
	normalized := strings.ToLower(strings.TrimSpace(status))
	normalized = strings.NewReplacer("_", "", "-", "").Replace(normalized)
	return normalized == kind
}

func SubAgentActivityItem(id string, kind string, agentThreadID string, agentPath string) ThreadItem {
	return SubAgentActivityItemWithSettings(id, kind, agentThreadID, agentPath, nil, nil)
}

// SubAgentActivityItemWithSettings carries the resolved model and reasoning
// effort of a started sub-agent activity (Rust #51463).
func SubAgentActivityItemWithSettings(id string, kind string, agentThreadID string, agentPath string, model *string, reasoningEffort *string) ThreadItem {
	return ThreadItem{
		ID:              id,
		Type:            "sub_agent_activity",
		ActivityKind:    kind,
		AgentThreadID:   agentThreadID,
		AgentPath:       agentPath,
		Model:           model,
		ReasoningEffort: reasoningEffort,
	}
}

func CommandExecutionItem(id string, command string, aggregatedOutput string, exitCode *int, status string) ThreadItem {
	return ThreadItem{
		ID:               id,
		Type:             "command_execution",
		Command:          command,
		AggregatedOutput: stringValue(aggregatedOutput),
		ExitCode:         cloneIntPointer(exitCode),
		Status:           status,
	}
}

func ErrorItem(id string, message string) ThreadItem {
	return ThreadItem{
		ID:      id,
		Type:    "error",
		Message: message,
	}
}

func WarningItem(id string, message string) ThreadItem {
	item := ErrorItem(id, message)
	item.Severity = "warning"
	return item
}

// ExecToolName follows the Responses wire namespace, which includes any
// separator it needs. Top-level tools may carry the default namespace.
func ExecToolName(namespace, name string) string {
	if namespace == "functions" {
		return name
	}
	return namespace + name
}

// ExecToolCallItem is the public JSONL record for a tool attempt that has no
// dedicated item. Its wire representation contains only the tool name.
func ExecToolCallItem(id, name string) ThreadItem {
	return ThreadItem{ID: id, Type: "tool_call", Tool: name, execItem: true}
}

func ExecFunctionCallOutputItem(id, name string) ThreadItem {
	return ThreadItem{ID: id, Type: "function_call_output", Name: name}
}

func ExecHookPromptItem(id string) ThreadItem {
	return ThreadItem{ID: id, Type: "hook_prompt"}
}

func ExecSubAgentActivityItem(id, kind string) ThreadItem {
	return ThreadItem{ID: id, Type: "sub_agent_activity", ActivityKind: kind, execItem: true}
}

func FileChangeItem(id string, changes []FileChange, status string) ThreadItem {
	copied := append([]FileChange(nil), changes...)
	return ThreadItem{
		ID:      id,
		Type:    "file_change",
		Changes: copied,
		Status:  status,
	}
}

func FileChangeItemWithOutput(id string, changes []FileChange, status string, stdout string, stderr string) ThreadItem {
	item := FileChangeItem(id, changes, status)
	item.Stdout = stdout
	item.Stderr = stderr
	return item
}

func WebSearchItem(id string, query string, action map[string]any) ThreadItem {
	return WebSearchItemWithResults(id, query, action, nil)
}

// WebSearchItemWithResults mirrors Rust's `WebSearchItem { id, query, action,
// results }` constructor (exec/src/exec_events.rs): `results` is omitted when
// the search produced none, while an empty array is preserved on the wire.
func WebSearchItemWithResults(id string, query string, action map[string]any, results *[]any) ThreadItem {
	if action == nil {
		action = map[string]any{"type": "other"}
	}
	return ThreadItem{
		ID: id,
		// Rust #66216: the exec item id and the provider's search call id are
		// distinct fields on the wire. The JSON sink numbers the item
		// (`item_N`) and keeps this value as `call_id`; a provider that omits
		// the call id falls back to the raw id.
		CallID:  id,
		Type:    "web_search",
		Query:   query,
		Action:  cloneAnyMap(action),
		Results: results,
	}
}

func (i ThreadItem) MarshalJSON() ([]byte, error) {
	switch i.Type {
	case "tool_call":
		if !i.execItem {
			break
		}
		return marshalThreadItemJSON(struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Tool string `json:"tool"`
		}{i.ID, i.Type, i.Tool})
	case "function_call_output":
		return marshalThreadItemJSON(struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Name string `json:"name"`
		}{i.ID, i.Type, i.Name})
	case "sub_agent_activity":
		if !i.execItem {
			break
		}
		return marshalThreadItemJSON(struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Kind string `json:"kind"`
		}{i.ID, i.Type, i.ActivityKind})
	case "mcp_tool_call":
		var arguments any
		if i.Arguments != nil {
			arguments = *i.Arguments
		}
		return marshalThreadItemJSON(struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Server string `json:"server"`
			Tool   string `json:"tool"`
			// EnvironmentID identifies the registration scope of the call
			// (Rust #61257); omitempty keeps local registrations unchanged.
			EnvironmentID *string        `json:"environmentId,omitempty"`
			Arguments     any            `json:"arguments"`
			Result        *MCPToolResult `json:"result"`
			Error         *MCPToolError  `json:"error"`
			Status        string         `json:"status"`
		}{
			ID:            i.ID,
			Type:          i.Type,
			Server:        i.Server,
			Tool:          i.Tool,
			EnvironmentID: i.ServerEnvironmentID,
			Arguments:     arguments,
			Result:        i.Result,
			Error:         i.CallError,
			Status:        i.Status,
		})
	case "collab_tool_call":
		receivers := []string{}
		if i.ReceiverThreadIDs != nil {
			receivers = append([]string(nil), (*i.ReceiverThreadIDs)...)
		}
		if receivers == nil {
			receivers = []string{}
		}
		states := map[string]CollabAgentState{}
		if i.AgentsStates != nil {
			states = cloneCollabAgentStates(*i.AgentsStates)
		}
		return marshalThreadItemJSON(struct {
			ID                string                      `json:"id"`
			Type              string                      `json:"type"`
			Tool              string                      `json:"tool"`
			SenderThreadID    string                      `json:"sender_thread_id"`
			ReceiverThreadIDs []string                    `json:"receiver_thread_ids"`
			Prompt            *string                     `json:"prompt"`
			AgentsStates      map[string]CollabAgentState `json:"agents_states"`
			Status            string                      `json:"status"`
		}{
			ID:                i.ID,
			Type:              i.Type,
			Tool:              i.Tool,
			SenderThreadID:    i.SenderThreadID,
			ReceiverThreadIDs: receivers,
			Prompt:            cloneStringPointer(i.Prompt),
			AgentsStates:      states,
			Status:            i.Status,
		})
	case "web_search":
		// Rust #66216: `id` is the exec item id and `call_id` is the provider's
		// search call id. Keeping them apart stops the JSON encoder from
		// emitting duplicate `id` keys for started and completed events.
		var results any
		if i.Results != nil {
			results = *i.Results
		}
		callID := i.CallID
		if callID == "" {
			callID = i.ID
		}
		return marshalThreadItemJSON(struct {
			ID      string         `json:"id"`
			Type    string         `json:"type"`
			CallID  string         `json:"call_id"`
			Query   string         `json:"query"`
			Action  map[string]any `json:"action"`
			Results any            `json:"results,omitempty"`
		}{
			ID:      i.ID,
			Type:    i.Type,
			CallID:  callID,
			Query:   i.Query,
			Action:  cloneAnyMap(i.Action),
			Results: results,
		})
	}
	type threadItemAlias ThreadItem
	return marshalThreadItemJSON(threadItemAlias(i))
}

func marshalThreadItemJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

func stringValue(value string) *string {
	return &value
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneIntPointer(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func anyValue(value any) *any {
	return &value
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

func cloneCollabAgentStates(values map[string]CollabAgentState) map[string]CollabAgentState {
	if values == nil {
		return nil
	}
	out := make(map[string]CollabAgentState, len(values))
	for key, value := range values {
		out[key] = CollabAgentState{
			Status:  value.Status,
			Message: cloneStringPointer(value.Message),
		}
	}
	return out
}

func ItemStarted(item ThreadItem) ThreadEvent {
	return ThreadEvent{
		Type: "item.started",
		Item: &item,
	}
}

// ItemStartedAt returns an item.started event tagged with the item's observed
// start time so live statuses (for example context compaction) can restore an
// in-progress timer instead of restarting it.
func ItemStartedAt(item ThreadItem, startedAtMS int64) ThreadEvent {
	event := ItemStarted(item)
	event.StartedAtMS = &startedAtMS
	return event
}

func ItemUpdated(item ThreadItem) ThreadEvent {
	return ThreadEvent{
		Type: "item.updated",
		Item: &item,
	}
}

func ItemCompleted(item ThreadItem) ThreadEvent {
	return ThreadEvent{
		Type: "item.completed",
		Item: &item,
	}
}

func AgentMessageDelta(itemID string, text string) ThreadEvent {
	return ThreadEvent{
		Type:  "item.delta",
		Delta: &Delta{ItemID: itemID, Text: text},
	}
}

// ReasoningSummaryDelta carries a streaming reasoning summary fragment for the
// working status row (Rust #43921). It is emitted on the internal stream only,
// so the exec JSON contract is unchanged.
func ReasoningSummaryDelta(itemID string, text string) ThreadEvent {
	return ThreadEvent{
		Type:  "item.reasoning.delta",
		Delta: &Delta{ItemID: itemID, Text: text},
	}
}

func ToolCallInputDelta(itemID string, callID string, input string) ThreadEvent {
	return ThreadEvent{
		Type:  "item.delta",
		Delta: &Delta{ItemID: itemID, CallID: callID, Input: input},
	}
}

func TurnCompleted(usage Usage) ThreadEvent {
	return ThreadEvent{
		Type:  "turn.completed",
		Usage: &usage,
	}
}

// TurnCompletedWithID carries the server's turn id (see ThreadEvent.TurnID).
func TurnCompletedWithID(usage Usage, turnID string) ThreadEvent {
	return ThreadEvent{
		Type:   "turn.completed",
		Usage:  &usage,
		TurnID: strings.TrimSpace(turnID),
	}
}

// TurnCompletedWithStatus carries the server's turn id and whether the turn
// failed, so the TUI does not report a successful completion for a failed turn.
func TurnCompletedWithStatus(usage Usage, turnID string, failed bool) ThreadEvent {
	event := TurnCompletedWithID(usage, turnID)
	event.TurnFailed = failed
	return event
}

func TurnFailed(message string) ThreadEvent {
	return ThreadEvent{
		Type:  "turn.failed",
		Error: &ThreadError{Message: message},
	}
}

func ErrorEvent(message string) ThreadEvent {
	return ThreadEvent{
		Type:  "error",
		Error: &ThreadError{Message: message},
	}
}

// ErrorEventWithKind is ErrorEvent with the in-process classification the TUI
// uses to route policy refusals (Rust's codex_error_info).
func ErrorEventWithKind(message, kind string) ThreadEvent {
	return ThreadEvent{
		Type:  "error",
		Error: &ThreadError{Message: message, Kind: kind},
	}
}

// TurnFailedWithKind is TurnFailed with the in-process classification.
func TurnFailedWithKind(message, kind string) ThreadEvent {
	return ThreadEvent{
		Type:  "turn.failed",
		Error: &ThreadError{Message: message, Kind: kind},
	}
}

// TurnModerationMetadata emits the internal-only turn moderation metadata that
// feeds the TUI's safety recourse (Rust #57363).
func TurnModerationMetadata(threadID, turnID string, metadata any) ThreadEvent {
	return ThreadEvent{
		Type:     "turn.moderation_metadata",
		ThreadID: strings.TrimSpace(threadID),
		TurnID:   strings.TrimSpace(turnID),
		Metadata: metadata,
	}
}

func RateLimitSnapshotEvent(snapshot RateLimitSnapshot) ThreadEvent {
	return ThreadEvent{
		Type:      "response.rate_limits",
		RateLimit: &snapshot,
	}
}
