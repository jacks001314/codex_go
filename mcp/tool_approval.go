package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"codex_go/apps"
	"codex_go/jsonschema"
	"codex_go/plugin"
	"codex_go/sandbox"
	"codex_go/tool"
)

// This file ports Rust's custom-MCP-server tool approval policy
// (core/src/mcp_tool_call.rs):
//
//   - custom_mcp_tool_approval_mode: the effective approval mode for a tool is
//     `mcp_servers.<server>.tools.<tool>.approval_mode`, else
//     `mcp_servers.<server>.default_tools_approval_mode`, else Auto;
//   - requires_mcp_tool_approval / requires_mcp_tool_approval_for_mode: whether
//     the mode and the tool's annotations require the user to approve a call;
//   - mcp_permission_prompt_is_auto_approved: Approve always auto-approves, and
//     the `never` policy auto-approves when the permission profile grants full
//     disk write access;
//   - the request-user-input question (and its option labels) that surfaces the
//     approval, plus the answer -> decision mapping.

// Rust mcp_tool_call.rs approval question constants.
const (
	MCPToolApprovalQuestionIDPrefix  = "mcp_tool_call_approval"
	MCPToolApprovalAccept            = "Allow"
	MCPToolApprovalAcceptForSession  = "Allow for this session"
	MCPToolApprovalAcceptAndRemember = "Allow and don't ask me again"
	MCPToolApprovalCancel            = "Cancel"

	// MCPToolApprovalHeader is Rust's fixed question header.
	MCPToolApprovalHeader = "Approve app tool call?"
)

// MCPToolApprovalDecision is Go's port of the ReviewDecision values an MCP tool
// approval can resolve to.
type MCPToolApprovalDecision int

const (
	// MCPToolApprovalDeny aborts the tool call (Rust ReviewDecision::Abort).
	MCPToolApprovalDeny MCPToolApprovalDecision = iota
	// MCPToolApprovalApprove runs the call once (Rust ReviewDecision::Approved).
	MCPToolApprovalApprove
	// MCPToolApprovalApproveForSession remembers the choice for this session
	// (Rust ReviewDecision::ApprovedForSession).
	MCPToolApprovalApproveForSession
	// MCPToolApprovalApproveAndRemember persists the choice as a config
	// amendment (Rust ReviewDecision::ApprovedMcpPolicyAmendment).
	MCPToolApprovalApproveAndRemember
	// MCPToolApprovalReject is a user *rejection* (Rust
	// ReviewDecision::Denied), which reports a different message than an
	// aborted prompt.
	MCPToolApprovalReject
)

// MCPToolApprovalDeniedMessage is the model-visible text for an aborted call
// (Rust notify_mcp_tool_call_skip with "user cancelled MCP tool call").
const MCPToolApprovalDeniedMessage = "user cancelled MCP tool call"

// MCPApprovalCancellationReasonKey is the MCP approval metadata key that
// records where a cancellation originated, before user actions and runtime
// failures are flattened into the same elicitation action (Rust #54679
// CANCELLATION_REASON_KEY). Absence means unknown.
const MCPApprovalCancellationReasonKey = "codex_approval_cancellation_reason"

// MCPApprovalCancellationReason is Go's port of Rust's
// McpApprovalCancellationReason. A client that omits the reason keeps the
// pre-existing cancellation behavior.
type MCPApprovalCancellationReason string

const (
	MCPApprovalCancellationUser           MCPApprovalCancellationReason = "user"
	MCPApprovalCancellationInterrupted    MCPApprovalCancellationReason = "interrupted"
	MCPApprovalCancellationNonInteractive MCPApprovalCancellationReason = "non_interactive"
)

// MCPToolApprovalCancelledBeforeApprovalMessage is Rust's message for a call
// whose approval request was interrupted before anyone answered it (#54679).
const MCPToolApprovalCancelledBeforeApprovalMessage = "MCP tool call cancelled before approval"

// MCPToolApprovalNonInteractiveMessage is Rust's message for a call cancelled
// because interactive approval is unavailable in exec mode (#54679).
const MCPToolApprovalNonInteractiveMessage = "MCP tool call cancelled: interactive approval is unavailable in exec mode"

// MCPToolApprovalRejectedMessage is the model-visible text when the user
// explicitly rejects an MCP tool call (Rust
// parse_mcp_tool_approval_elicitation_response's decline path).
const MCPToolApprovalRejectedMessage = "user rejected MCP tool call"

// MCPToolCallBlockedByAppConfigurationMessage is Rust's model-visible text for
// a Codex Apps tool the app configuration disables
// (notify_mcp_tool_call_skip "MCP tool call blocked by app configuration").
const MCPToolCallBlockedByAppConfigurationMessage = "MCP tool call blocked by app configuration"

// MCPConversationGrantKey is the approval-request metadata key Core sets on a
// privileged MCP tool approval that can save a conversation grant (Rust #65348
// CONVERSATION_GRANT_KEY). It is meaningful only beside the MCP tool-call
// approval kind.
const MCPConversationGrantKey = "codex_conversation_grant"

// MCPConversationGrantQuestionIDPrefix is the question-id prefix Rust uses for a
// prompt that can store a conversation grant. It replaces the call-scoped
// approval id so a resumed conversation cannot replay an old answer.
const MCPConversationGrantQuestionIDPrefix = "codex-mcp-conversation-grant"

// MCPToolApprovalGrantInvalidMessage is the failure Rust reports when the grant
// no longer covers the call (McpToolApprovalApplication::validate_grant).
const MCPToolApprovalGrantInvalidMessage = "conversation MCP approval is no longer valid"

// MCPToolApprovalGrantScopeChangedMessage is the failure Rust reports when the
// pinned store is no longer the thread's current store.
const MCPToolApprovalGrantScopeChangedMessage = "conversation MCP approval scope changed"

// MCPToolApprovalGrantSaveFailedMessage is the failure Rust reports when saving a
// new conversation grant does not succeed; the call stops before handoff.
const MCPToolApprovalGrantSaveFailedMessage = "failed to save conversation MCP approval"

// MCPToolApprovalUserInputRootThreadMessage is Rust #46877's recovery guidance
// for the legacy request_user_input approval path, which stays restricted to
// the root thread even though MCP elicitations may now be surfaced by
// subagents.
const MCPToolApprovalUserInputRootThreadMessage = "MCP tool approval via request_user_input requires the root thread. " +
	"Ask the parent agent to handle this request. " +
	"Do not retry the blocked action until the parent confirms the blocker is resolved."

// MCPToolApprovalOutcome is a handler's decision plus the optional model-visible
// message Rust's `ReviewDecision::denied(message)` carries. An empty message
// keeps the decision's default text.
type MCPToolApprovalOutcome struct {
	Decision MCPToolApprovalDecision
	Message  string
	// CancellationReason is the provenance of an aborted approval (#54679). It
	// only applies to an abort (MCPToolApprovalDeny); an empty reason keeps the
	// pre-existing cancellation message.
	CancellationReason MCPApprovalCancellationReason
}

// ParseMCPApprovalCancellationReason reads the reason a client recorded on an
// approval response (#54679). An absent or unknown value means the client sent
// no provenance, which preserves the pre-existing cancellation message.
func ParseMCPApprovalCancellationReason(meta any) (MCPApprovalCancellationReason, bool) {
	values, ok := meta.(map[string]any)
	if !ok || values == nil {
		return "", false
	}
	raw, ok := values[MCPApprovalCancellationReasonKey]
	if !ok {
		return "", false
	}
	text, _ := raw.(string)
	switch MCPApprovalCancellationReason(strings.TrimSpace(text)) {
	case MCPApprovalCancellationUser:
		return MCPApprovalCancellationUser, true
	case MCPApprovalCancellationInterrupted:
		return MCPApprovalCancellationInterrupted, true
	case MCPApprovalCancellationNonInteractive:
		return MCPApprovalCancellationNonInteractive, true
	default:
		return "", false
	}
}

// MCPToolApprovalCancellationMessage ports Rust's abort-path message choice
// (#54679): a user action or missing provenance keeps "user cancelled MCP tool
// call", an interruption reports the pre-approval cancellation, and a
// non-interactive runtime reports why interactive approval was unavailable.
func MCPToolApprovalCancellationMessage(reason MCPApprovalCancellationReason) string {
	switch reason {
	case MCPApprovalCancellationInterrupted:
		return MCPToolApprovalCancelledBeforeApprovalMessage
	case MCPApprovalCancellationNonInteractive:
		return MCPToolApprovalNonInteractiveMessage
	default:
		return MCPToolApprovalDeniedMessage
	}
}

// MCPToolApprovalResponseCancels reports whether a user-input answer selected
// the cancel option (#54679), which is what makes a cancellation a user action.
func MCPToolApprovalResponseCancels(response *tool.UserInputResponse, questionID string) bool {
	if response == nil {
		return false
	}
	questionID = strings.TrimSpace(questionID)
	if questionID == "" {
		return false
	}
	if strings.TrimSpace(response.Answers[questionID]) == MCPToolApprovalCancel {
		return true
	}
	for _, answer := range response.StructuredAnswers[questionID] {
		if strings.TrimSpace(answer) == MCPToolApprovalCancel {
			return true
		}
	}
	return false
}

// MCPToolApprovalKey identifies a remembered approval. Rust keys on the server,
// the connector, the account link, and the tool.
type MCPToolApprovalKey struct {
	Server string
	Tool   string
	// ConnectorID scopes a remembered approval to the app connector that served
	// the call (Rust McpToolApprovalKey::connector_id).
	ConnectorID string
	// LinkID scopes a remembered approval to the app account link that was
	// approved (Rust #42133). Empty means the call used no link selector.
	LinkID string
}

// MCPToolApprovalPromptOptions mirrors Rust's McpToolApprovalPromptOptions after
// the elicitation gate has been folded in.
type MCPToolApprovalPromptOptions struct {
	AllowSessionRemember    bool
	AllowPersistentApproval bool
	// AllowConversationGrant marks a prompt whose session-scoped approval also
	// becomes a conversation grant (Rust #65348).
	AllowConversationGrant bool
}

// MCPToolApprovalStore persists conversation-scoped MCP tool approvals for one
// host-owned thread (Rust #65348 McpToolApprovalStore). A host opts in by
// attaching an implementation to the thread; each instance is bound to one
// authenticated workspace member and must check that member plus the exact key
// on every lookup and save, including after a cold resume.
type MCPToolApprovalStore interface {
	// Contains reports whether the current principal and key hold a grant. It
	// must not block, including at handoff time.
	Contains(threadID string, key MCPToolApprovalKey) bool
	// Save atomically adds one grant and returns only once it is durable.
	Save(ctx context.Context, threadID string, key MCPToolApprovalKey) error
}

// MCPConversationGrantEligibility carries Rust #65348's eligibility inputs for a
// conversation-scoped MCP tool approval grant.
type MCPConversationGrantEligibility struct {
	// Store is the host store attached to the thread; nil disables grants.
	Store MCPToolApprovalStore
	// Key is Rust's session_mcp_tool_approval_key, present only in Auto mode.
	Key *MCPToolApprovalKey
	// Server is the MCP server name; only a host-owned app tools server grants.
	Server string
	// Mode is the effective app-tool approval mode.
	Mode apps.AppToolApproval
	// ConnectorID and LinkID must both be resolved: a grant is bound to the exact
	// connector and account link the user approved.
	ConnectorID string
	LinkID      string
	// ElicitationAllowed mirrors Rust's ToolCallMcpElicitation feature gate.
	ElicitationAllowed bool
	// StrictAutoReview mirrors Rust's turn_context.strict_auto_review_enabled():
	// a turn that must be auto-reviewed can neither reuse nor save a
	// conversation grant (Rust #66269).
	StrictAutoReview bool
	// ApprovalPolicy and PolicyAllowsMCPElicitations mirror Rust's permits_prompt.
	ApprovalPolicy              sandbox.AskForApproval
	PolicyAllowsMCPElicitations bool
}

// MCPConversationGrantEligible ports the eligibility half of Rust #65348's
// mcp_tool_approval_policy. Go's gate only runs for a live loaded turn, which is
// Rust's `live_thread().is_some()` requirement.
func MCPConversationGrantEligible(input MCPConversationGrantEligibility) bool {
	return input.Store != nil &&
		input.Key != nil &&
		!input.StrictAutoReview &&
		input.ElicitationAllowed &&
		NormalizeAppToolApprovalMode(input.Mode) == apps.AppToolApprovalAuto &&
		MCPToolApprovalPermitsPrompt(input.ApprovalPolicy, input.PolicyAllowsMCPElicitations) &&
		IsCodexAppsMCPServerName(input.Server) &&
		strings.TrimSpace(input.ConnectorID) != "" &&
		strings.TrimSpace(input.LinkID) != ""
}

// MCPToolApprovalPermitsPrompt ports the permits_prompt half of Rust
// mcp_tool_approval_policy: `never` never prompts, a granular policy prompts only
// when it grants MCP elicitations, and the remaining policies may prompt.
func MCPToolApprovalPermitsPrompt(policy sandbox.AskForApproval, allowsMCPElicitations bool) bool {
	switch policy {
	case sandbox.ApprovalNever:
		return false
	case sandbox.ApprovalGranular:
		return allowsMCPElicitations
	default:
		return true
	}
}

// MCPToolApprovalRequest is the turn-scoped context an approval handler needs to
// surface and record a decision.
type MCPToolApprovalRequest struct {
	Server      string
	Tool        string
	Arguments   any
	Annotations *RuntimeToolAnnotations
	// EnvironmentID is the environment that owns the MCP server (Rust
	// ApprovalAction::McpToolCall's environment_id), used to scope the
	// PermissionRequest hook to that environment's managed hooks.
	EnvironmentID string
	// PreparedPermissionSource is the immutable permission authority captured
	// when this MCP call was prepared. Guardian reviews use it instead of the
	// live server owner, whose permissions may have changed since the model step
	// started (Rust #59028). It is never serialized into the approval action.
	PreparedPermissionSource *MCPServerPermissionSource
	ConnectorID              string
	ConnectorName            string
	// ConnectorDescription is the connector's own description from the tool
	// metadata (Rust McpToolApprovalMetadata::connector_description).
	ConnectorDescription string
	ToolTitle            string
	ToolDescription      string
	ApprovalMode         apps.AppToolApproval
	ThreadID             string
	TurnID               string
	CallID               string
	// HookToolName is the canonical hook identity for this tool, used by the
	// PermissionRequest payload (Rust ApprovalAction::McpToolCall's
	// hook_tool_name).
	HookToolName *tool.HookToolName
	// SessionKey is Rust's session_mcp_tool_approval_key: present only in Auto
	// mode, and the key both for session-remembered approvals and (when the
	// elicitation feature is on) for the persistent policy amendment.
	SessionKey *MCPToolApprovalKey
	// LinkID is the resolved app account link for a Codex Apps call (Rust
	// #42056/#42134). It selects link-specific approval settings and scopes the
	// approval key.
	LinkID string
	// AllowSessionRemember / AllowPersistentApproval mirror Rust's
	// session_mcp_tool_approval_key / persistent_mcp_tool_approval_key (nil for
	// non-Auto modes).
	AllowSessionRemember    bool
	AllowPersistentApproval bool
	// ConversationGrant is Rust's McpToolApproval::grant: the exact key a
	// conversation-scoped approval may reuse or save (#65348). Nil when this call
	// is not eligible.
	ConversationGrant *MCPToolApprovalKey
	// ConversationStore is the store the grant was resolved from, pinned for the
	// prompt and the MCP handoff.
	ConversationStore MCPToolApprovalStore
}

// MCPToolApprovalHandler surfaces an MCP tool approval to the user. The app
// server implements it; the executor only decides whether one is needed.
type MCPToolApprovalHandler interface {
	ApproveMCPToolCall(ctx context.Context, request *MCPToolApprovalRequest) (MCPToolApprovalOutcome, error)
}

// MCPToolApprovalHandlerFunc adapts a function to MCPToolApprovalHandler.
type MCPToolApprovalHandlerFunc func(ctx context.Context, request *MCPToolApprovalRequest) (MCPToolApprovalOutcome, error)

// ApproveMCPToolCall implements MCPToolApprovalHandler.
func (f MCPToolApprovalHandlerFunc) ApproveMCPToolCall(ctx context.Context, request *MCPToolApprovalRequest) (MCPToolApprovalOutcome, error) {
	if f == nil {
		return MCPToolApprovalOutcome{Decision: MCPToolApprovalDeny}, nil
	}
	return f(ctx, request)
}

// ToolApprovalOptions carries the turn-scoped inputs the executor needs to gate
// a custom MCP tool call. Nil disables the gate (embedded/legacy paths).
type ToolApprovalOptions struct {
	Handler        MCPToolApprovalHandler
	ApprovalPolicy sandbox.AskForApproval
	// PermissionProfileForServer resolves the authority published for a server
	// (Rust PreparedMcpCall::permission_profile); nil leaves the profile unknown.
	PermissionProfileForServer func(server string) *sandbox.PermissionProfile
	// AppPolicy resolves the Codex Apps tool policy (Rust
	// connectors::AppToolPolicyEvaluator). Nil leaves codex_apps approvals
	// server-driven, which is how Go behaved before this port.
	AppPolicy *apps.AppToolPolicyEvaluator
	// ConversationStore is the host's conversation-scoped approval store for this
	// thread (Rust #65348). Nil leaves the feature off.
	ConversationStore MCPToolApprovalStore
	// ToolCallMCPElicitationAllowed mirrors Rust's ToolCallMcpElicitation feature,
	// which also gates whether a call may carry a conversation grant.
	ToolCallMCPElicitationAllowed bool
	// ApprovalPolicyAllowsMCPElicitations carries Rust's
	// AskForApproval::Granular::allows_mcp_elicitations.
	ApprovalPolicyAllowsMCPElicitations bool
	// StrictAutoReview mirrors Rust's turn-level strict auto review: the turn
	// cannot fall back to the user, so a conversation grant is neither reused
	// nor saved (Rust #66269).
	StrictAutoReview bool
	// PluginsConfig is the effective [plugins] policy (Rust #66308). It decides
	// whether a connector is cleared to send an encrypted tool call to Guardian;
	// nil blocks every encrypted call.
	PluginsConfig *plugin.PluginsConfigToml
}

// NormalizeAppToolApprovalMode maps the unset value to Rust's Default
// (AppToolApproval::Auto).
func NormalizeAppToolApprovalMode(mode apps.AppToolApproval) apps.AppToolApproval {
	switch strings.TrimSpace(string(mode)) {
	case "":
		return apps.AppToolApprovalAuto
	default:
		return mode
	}
}

// ToolApprovalMode ports Rust custom_mcp_tool_approval_mode's user-configured
// half: the per-tool override wins over the server default, and an unset mode is
// Auto. The MCP service already carries the effective (plugin-filtered) config,
// so plugin-contributed servers resolve through the same lookup.
func (s *MCPService) ToolApprovalMode(serverName string, toolName string) apps.AppToolApproval {
	serverName = strings.TrimSpace(serverName)
	toolName = strings.TrimSpace(toolName)
	if s == nil || serverName == "" {
		return apps.AppToolApprovalAuto
	}
	config, ok := s.ServerConfigForServer(serverName)
	if !ok {
		return apps.AppToolApprovalAuto
	}
	if toolName != "" {
		if toolConfig, ok := config.Tools[toolName]; ok && toolConfig.ApprovalMode != nil {
			return NormalizeAppToolApprovalMode(*toolConfig.ApprovalMode)
		}
	}
	if config.DefaultToolsApprovalMode != nil {
		return NormalizeAppToolApprovalMode(*config.DefaultToolsApprovalMode)
	}
	return apps.AppToolApprovalAuto
}

// RequiresMCPToolApproval ports Rust requires_mcp_tool_approval: a read-only
// hint takes precedence over destructive and open-world hints, and otherwise
// the call requires approval unless both hints explicitly say it is safe.
func RequiresMCPToolApproval(annotations *RuntimeToolAnnotations) bool {
	if annotations == nil {
		return true
	}
	if annotations.ReadOnlyHint != nil && *annotations.ReadOnlyHint {
		return false
	}
	destructive := annotations.DestructiveHint == nil || *annotations.DestructiveHint
	openWorld := annotations.OpenWorldHint == nil || *annotations.OpenWorldHint
	return destructive || openWorld
}

// RequiresMCPToolApprovalForMode ports Rust
// requires_mcp_tool_approval_for_mode.
func RequiresMCPToolApprovalForMode(annotations *RuntimeToolAnnotations, mode apps.AppToolApproval) bool {
	switch NormalizeAppToolApprovalMode(mode) {
	case apps.AppToolApprovalAuto:
		return RequiresMCPToolApproval(annotations)
	case apps.AppToolApprovalPrompt:
		return true
	case apps.AppToolApprovalWrites:
		return annotations == nil || annotations.ReadOnlyHint == nil || !*annotations.ReadOnlyHint
	case apps.AppToolApprovalApprove:
		return false
	default:
		return RequiresMCPToolApproval(annotations)
	}
}

// MCPPermissionPromptAutoApproved ports Rust
// mcp_permission_prompt_is_auto_approved: Approve never prompts, and the `never`
// policy skips the prompt when the profile has full disk write access (or the
// sandbox is disabled).
func MCPPermissionPromptAutoApproved(
	policy sandbox.AskForApproval,
	profile *sandbox.PermissionProfile,
	mode apps.AppToolApproval,
) bool {
	if NormalizeAppToolApprovalMode(mode) == apps.AppToolApprovalApprove {
		return true
	}
	if policy != sandbox.ApprovalNever {
		return false
	}
	return MCPPermissionProfileGrantsFullDiskWrite(profile)
}

// MCPPermissionProfileGrantsFullDiskWrite mirrors the permission-profile half of
// Rust mcp_permission_prompt_is_auto_approved (Disabled/External/full-disk
// managed profiles).
func MCPPermissionProfileGrantsFullDiskWrite(profile *sandbox.PermissionProfile) bool {
	if profile == nil {
		return false
	}
	return profile.Disabled || profile.LegacySandboxPolicy().HasFullDiskWriteAccess()
}

// MCPSessionToolApprovalKey ports Rust session_mcp_tool_approval_key: only Auto
// mode offers a session-remembered approval.
func MCPSessionToolApprovalKey(mode apps.AppToolApproval, serverName string, toolName string, connectorID string, linkID string) (MCPToolApprovalKey, bool) {
	if NormalizeAppToolApprovalMode(mode) != apps.AppToolApprovalAuto {
		return MCPToolApprovalKey{}, false
	}
	serverName = strings.TrimSpace(serverName)
	toolName = strings.TrimSpace(toolName)
	if serverName == "" || toolName == "" {
		return MCPToolApprovalKey{}, false
	}
	return MCPToolApprovalKey{
		Server:      serverName,
		Tool:        toolName,
		ConnectorID: strings.TrimSpace(connectorID),
		LinkID:      strings.TrimSpace(linkID),
	}, true
}

// MCPToolApprovalPromptOptionsFor ports Rust mcp_tool_approval_prompt_options:
// the persistent option additionally requires the tool-call MCP elicitation
// feature.
func MCPToolApprovalPromptOptionsFor(
	allowSessionRemember bool,
	allowPersistentApproval bool,
	toolCallMCPElicitationEnabled bool,
) MCPToolApprovalPromptOptions {
	return MCPToolApprovalPromptOptions{
		AllowSessionRemember:    allowSessionRemember,
		AllowPersistentApproval: toolCallMCPElicitationEnabled && allowPersistentApproval,
	}
}

// MCPToolApprovalFallbackMessage ports Rust
// build_mcp_tool_approval_fallback_message.
func MCPToolApprovalFallbackMessage(server string, toolName string, connectorName string) string {
	server = strings.TrimSpace(server)
	actor := strings.TrimSpace(connectorName)
	if actor == "" {
		if IsCodexAppsMCPServerName(server) {
			actor = "this app"
		} else {
			actor = "the " + server + " MCP server"
		}
	}
	return `Allow ` + actor + ` to run tool "` + strings.TrimSpace(toolName) + `"?`
}

// BuildMCPToolApprovalQuestion ports Rust build_mcp_tool_approval_question.
func BuildMCPToolApprovalQuestion(
	questionID string,
	server string,
	toolName string,
	connectorName string,
	options MCPToolApprovalPromptOptions,
	questionOverride string,
) tool.UserInputQuestion {
	question := strings.TrimSpace(questionOverride)
	if question == "" {
		question = MCPToolApprovalFallbackMessage(server, toolName, connectorName)
	}
	question = strings.TrimRight(question, "?") + "?"

	choices := []tool.UserInputChoice{{
		Label:       MCPToolApprovalAccept,
		Description: "Run the tool and continue.",
	}}
	if options.AllowSessionRemember {
		choices = append(choices, tool.UserInputChoice{
			Label:       MCPToolApprovalAcceptForSession,
			Description: "Run the tool and remember this choice for this session.",
		})
	}
	if options.AllowPersistentApproval {
		choices = append(choices, tool.UserInputChoice{
			Label:       MCPToolApprovalAcceptAndRemember,
			Description: "Run the tool and remember this choice for future tool calls.",
		})
	}
	choices = append(choices, tool.UserInputChoice{
		Label:       MCPToolApprovalCancel,
		Description: "Cancel this tool call.",
	})

	return tool.UserInputQuestion{
		ID:       strings.TrimSpace(questionID),
		Header:   MCPToolApprovalHeader,
		Question: question,
		IsOther:  false,
		IsSecret: false,
		Options:  choices,
	}
}

// ParseMCPToolApprovalElicitationResponse ports Rust
// parse_mcp_tool_approval_elicitation_response: an accepted elicitation uses the
// requested persist mode when present, otherwise its content is read as a
// user-input answer and an unanswered accept counts as approved; a declined
// elicitation is a rejection and anything else aborts.
func ParseMCPToolApprovalElicitationResponse(
	action string,
	meta any,
	content any,
	questionID string,
) MCPToolApprovalDecision {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "accept":
		if values, ok := meta.(map[string]any); ok {
			if persist, ok := values["persist"].(string); ok {
				switch strings.ToLower(strings.TrimSpace(persist)) {
				case "session":
					return MCPToolApprovalApproveForSession
				case "always":
					return MCPToolApprovalApproveAndRemember
				}
			}
		}
		if decision := ParseMCPToolApprovalResponse(mcpToolApprovalElicitationContent(content), questionID); decision != MCPToolApprovalDeny {
			return decision
		}
		return MCPToolApprovalApprove
	case "decline":
		return MCPToolApprovalReject
	default:
		return MCPToolApprovalDeny
	}
}

// mcpToolApprovalElicitationContent ports Rust
// request_user_input_response_from_elicitation_content: an elicitation content
// object maps question ids to string or string-list answers.
func mcpToolApprovalElicitationContent(content any) *tool.UserInputResponse {
	values, ok := content.(map[string]any)
	if !ok {
		return &tool.UserInputResponse{Answers: map[string]string{}}
	}
	response := &tool.UserInputResponse{Answers: map[string]string{}}
	for key, raw := range values {
		switch typed := raw.(type) {
		case string:
			response.Answers[key] = typed
		case []string:
			if response.StructuredAnswers == nil {
				response.StructuredAnswers = map[string][]string{}
			}
			response.StructuredAnswers[key] = append([]string(nil), typed...)
		case []any:
			for _, item := range typed {
				text, ok := item.(string)
				if !ok {
					continue
				}
				if response.StructuredAnswers == nil {
					response.StructuredAnswers = map[string][]string{}
				}
				response.StructuredAnswers[key] = append(response.StructuredAnswers[key], text)
			}
		}
	}
	return response
}

// ParseMCPToolApprovalResponse ports Rust parse_mcp_tool_approval_response: an
// unanswered question aborts the call, session/persistent choices win over the
// plain accept, and any other answer cancels.
func ParseMCPToolApprovalResponse(response *tool.UserInputResponse, questionID string) MCPToolApprovalDecision {
	if response == nil {
		return MCPToolApprovalDeny
	}
	answers := []string{}
	if answer := strings.TrimSpace(response.Answers[strings.TrimSpace(questionID)]); answer != "" {
		answers = append(answers, answer)
	}
	answers = append(answers, response.StructuredAnswers[strings.TrimSpace(questionID)]...)
	if len(answers) == 0 {
		return MCPToolApprovalDeny
	}
	for _, answer := range answers {
		if strings.TrimSpace(answer) == MCPToolApprovalAcceptForSession {
			return MCPToolApprovalApproveForSession
		}
	}
	for _, answer := range answers {
		if strings.TrimSpace(answer) == MCPToolApprovalAcceptAndRemember {
			return MCPToolApprovalApproveAndRemember
		}
	}
	for _, answer := range answers {
		if strings.TrimSpace(answer) == MCPToolApprovalAccept {
			return MCPToolApprovalApprove
		}
	}
	return MCPToolApprovalDeny
}

// NormalizeMCPToolApprovalDecision ports Rust
// normalize_approval_decision_for_mode: Prompt and Writes modes never remember a
// choice.
func NormalizeMCPToolApprovalDecision(decision MCPToolApprovalDecision, mode apps.AppToolApproval) MCPToolApprovalDecision {
	switch NormalizeAppToolApprovalMode(mode) {
	case apps.AppToolApprovalPrompt, apps.AppToolApprovalWrites:
		if decision == MCPToolApprovalApproveForSession || decision == MCPToolApprovalApproveAndRemember {
			return MCPToolApprovalApprove
		}
	}
	return decision
}

// runtimeToolAnnotations decodes the raw MCP tool annotations Go keeps on the
// runtime tool info into Rust's ToolAnnotations shape.
func runtimeToolAnnotations(annotations any) *RuntimeToolAnnotations {
	if annotations == nil {
		return nil
	}
	data, err := json.Marshal(annotations)
	if err != nil {
		return nil
	}
	var out RuntimeToolAnnotations
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return &out
}

// preparedPermissionSource returns the permission authority captured when this
// call was prepared. A thread-owned server has no environment owner, so it
// resolves to nil (Rust #59028/#59489 McpPermissionSource::Thread).
func (e *ToolExecutor) preparedPermissionSource(server string) *MCPServerPermissionSource {
	if e == nil || e.binding == nil {
		return nil
	}
	source, ok := e.binding.PermissionSourceForServer(server)
	if !ok {
		return nil
	}
	return &source
}

// approveToolCallIfNeeded ports the decision half of Rust
// maybe_request_mcp_tool_approval: it returns a denied tool output when the call
// must not run, and nil when the call may proceed.
func (e *ToolExecutor) approveToolCallIfNeeded(ctx context.Context, callID string, arguments any, linkID string) (*tool.Output, error) {
	// Rust #66308: a text-only approval exposes only ciphertext to the reviewer,
	// so an encrypted call is refused unless a host-owned Apps connector is
	// cleared to send it to Guardian.
	if jsonschema.HasEncryptedArguments(e.toolInfo.InputSchema) && !e.encryptedToolCallSupported() {
		return blockedMCPToolOutput(e.resolvedServerName(), e.resolvedRemoteToolName()), nil
	}
	options := e.toolApproval
	if options == nil || options.Handler == nil {
		return nil, nil
	}
	server := e.resolvedServerName()
	toolName := e.resolvedRemoteToolName()
	annotations := runtimeToolAnnotations(e.toolInfo.Annotations)
	var destructiveHint, openWorldHint *bool
	if annotations != nil {
		destructiveHint = annotations.DestructiveHint
		openWorldHint = annotations.OpenWorldHint
	}
	mode := NormalizeAppToolApprovalMode(e.mcpService().ToolApprovalMode(server, toolName))
	if IsCodexAppsMCPServerName(server) {
		if options.AppPolicy == nil {
			// The hosted server raises its own approval elicitations.
			return nil, nil
		}
		// Rust mcp_tool_call.rs: Codex Apps tools resolve their enablement and
		// approval mode from the app configuration, and a disabled tool never
		// runs.
		policy := options.AppPolicy.Policy(apps.AppToolPolicyInput{
			ConnectorID:     e.connectorID,
			LinkID:          strings.TrimSpace(linkID),
			ToolName:        toolName,
			ToolTitle:       e.toolInfo.Title,
			DestructiveHint: destructiveHint,
			OpenWorldHint:   openWorldHint,
		})
		if !policy.Enabled {
			return blockedMCPToolOutput(server, toolName), nil
		}

		mode = NormalizeAppToolApprovalMode(policy.Approval)
	}
	var profile *sandbox.PermissionProfile
	preparedPermissionSource := e.preparedPermissionSource(server)
	if preparedPermissionSource != nil {
		profile = preparedPermissionSource.Profile
	}
	if profile == nil && options.PermissionProfileForServer != nil {
		profile = options.PermissionProfileForServer(server)
	}
	if MCPPermissionPromptAutoApproved(options.ApprovalPolicy, profile, mode) {
		return nil, nil
	}
	if !RequiresMCPToolApprovalForMode(annotations, mode) {
		return nil, nil
	}
	sessionKey, allowSessionRemember := MCPSessionToolApprovalKey(mode, server, toolName, e.connectorID, linkID)
	var sessionKeyPtr *MCPToolApprovalKey
	if allowSessionRemember {
		key := sessionKey
		sessionKeyPtr = &key
	}
	environmentID := e.mcpService().serverEnvironmentID(server)
	if preparedPermissionSource != nil && strings.TrimSpace(preparedPermissionSource.EnvironmentID) != "" {
		environmentID = strings.TrimSpace(preparedPermissionSource.EnvironmentID)
	}
	// Rust #65348: only a host-owned app tool auto-approved by policy on a live
	// thread whose prompt may run, and only with both a connector and an account
	// link, can reuse or save a conversation grant.
	var conversationGrant *MCPToolApprovalKey
	var conversationStore MCPToolApprovalStore
	if MCPConversationGrantEligible(MCPConversationGrantEligibility{
		Store:                       options.ConversationStore,
		Key:                         sessionKeyPtr,
		Server:                      server,
		Mode:                        mode,
		ConnectorID:                 e.connectorID,
		LinkID:                      linkID,
		ElicitationAllowed:          options.ToolCallMCPElicitationAllowed,
		StrictAutoReview:            options.StrictAutoReview,
		ApprovalPolicy:              options.ApprovalPolicy,
		PolicyAllowsMCPElicitations: options.ApprovalPolicyAllowsMCPElicitations,
	}) {
		key := new(MCPToolApprovalKey)
		*key = *sessionKeyPtr
		conversationGrant = key
		conversationStore = options.ConversationStore
	}
	outcome, err := options.Handler.ApproveMCPToolCall(ctx, &MCPToolApprovalRequest{
		Server:                   server,
		Tool:                     toolName,
		Arguments:                arguments,
		Annotations:              annotations,
		EnvironmentID:            environmentID,
		PreparedPermissionSource: preparedPermissionSource,
		ConnectorID:              e.connectorID,
		ConnectorName:            e.connectorName,
		ConnectorDescription:     e.connectorDescription,
		ToolTitle:                e.toolInfo.Title,
		ToolDescription:          e.toolInfo.Description,
		ApprovalMode:             mode,
		ThreadID:                 e.threadID,
		TurnID:                   e.turnID,
		CallID:                   callID,
		HookToolName:             e.hookToolName(),
		SessionKey:               sessionKeyPtr,
		LinkID:                   strings.TrimSpace(linkID),
		AllowSessionRemember:     allowSessionRemember,
		AllowPersistentApproval:  allowSessionRemember,
		ConversationGrant:        conversationGrant,
		ConversationStore:        conversationStore,
	})
	if err != nil {
		return nil, err
	}
	decision := outcome.Decision
	switch decision {
	case MCPToolApprovalApprove, MCPToolApprovalApproveForSession, MCPToolApprovalApproveAndRemember:
		// Rust #65348: revalidate a conversation grant right before the MCP
		// handoff, because argument preparation can change who holds the grant.
		if conversationGrant != nil && !conversationStore.Contains(e.threadID, *conversationGrant) {
			return &tool.Output{
				Success:    false,
				Body:       MCPToolApprovalGrantInvalidMessage,
				Error:      MCPToolApprovalGrantInvalidMessage,
				Data:       map[string]any{"server": server, "tool": toolName, "rejected": true},
				LogPreview: MCPToolApprovalGrantInvalidMessage,
			}, nil
		}
		// The handler records the session/persistent choice; the call proceeds.
		return nil, nil
	default:
		body := MCPToolApprovalDeniedMessage
		if decision == MCPToolApprovalReject {
			body = MCPToolApprovalRejectedMessage
		} else if outcome.CancellationReason != "" {
			// Rust #54679: an aborted approval reports where the cancellation
			// came from instead of claiming a user action for every abort.
			body = MCPToolApprovalCancellationMessage(outcome.CancellationReason)
		}
		// Rust's ReviewDecision::denied carries the handler's own message, which
		// a non-root agent's handoff guidance relies on (#46066).
		if strings.TrimSpace(outcome.Message) != "" {
			body = strings.TrimSpace(outcome.Message)
		}
		return &tool.Output{
			Success:    false,
			Body:       body,
			Error:      body,
			Data:       map[string]any{"server": server, "tool": toolName, "rejected": true},
			LogPreview: body,
		}, nil
	}
}

// blockedMCPToolOutput is the denied output for a call the configuration blocks
// (Rust notify_mcp_tool_call_skip "MCP tool call blocked by app configuration").
func blockedMCPToolOutput(server string, toolName string) *tool.Output {
	body := MCPToolCallBlockedByAppConfigurationMessage
	return &tool.Output{
		Success:    false,
		Body:       body,
		Error:      body,
		Data:       map[string]any{"server": server, "tool": toolName, "blocked": true},
		LogPreview: body,
	}
}

// encryptedToolCallSupported mirrors the encrypted-call conjunct of Rust's
// mcp_tool_approval_policy: only a host-owned Apps tool whose connector is on
// the encrypted-arguments allowlist may proceed to review.
func (e *ToolExecutor) encryptedToolCallSupported() bool {
	if e == nil || !e.hostOwnedApps || e.toolApproval == nil || e.toolApproval.PluginsConfig == nil {
		return false
	}
	return e.toolApproval.PluginsConfig.ConnectorSupportsEncryptedArguments(e.connectorID)
}
