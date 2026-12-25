package model

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/features"
	"codex_go/tool"
)

// BaseInstructions is Rust models-manager/prompt.md (BASE_INSTRUCTIONS): the
// fallback base instructions used when a model catalog provides no
// `model_messages.instructions_template` (Rust model_info_from_slug /
// BundledModelsResponse).
//
//go:embed prompt.md
var BaseInstructions string

// bundledModelsCatalogJSON is the catalog the binary ships: the bundled
// models-manager/models.json catalog in the serde shape Rust's ModelInfo
// prints, so `debug models` renders it without a second source of truth.
//
//go:embed bundled_models_catalog.json
var bundledModelsCatalogJSON []byte

const (
	TruncationModeBytes  = "bytes"
	TruncationModeTokens = "tokens"

	// ModelSpecialtyCyber identifies backend model-catalog specialties for
	// cybersecurity-focused models (Rust MODEL_SPECIALTY_CYBER, f141dc77f0).
	ModelSpecialtyCyber = "cyber"

	ServiceTierDefaultRequestValue = "default"
	// ServiceTierFlexRequestValue mirrors Rust ServiceTier::Flex (#46230).
	ServiceTierFlexRequestValue = "flex"

	ToolModeDirect       = "direct"
	ToolModeCodeMode     = "code_mode"
	ToolModeCodeModeOnly = "code_mode_only"

	VisibilityNone    = "none"
	VisibilityHide    = "hide"
	VisibilityList    = "list"
	VisibilityVisible = "visible"
)

const personalityPlaceholder = "{{ personality }}"

// personalitySectionHeader is the "# Personality" H1 heading whose section is
// removed when the `personality = "none"` opt-out is active (Rust #44946).
const personalitySectionHeader = "# Personality"

// stripPersonalitySection removes the "# Personality" section, from its heading
// up to the next H1 heading (or the end of the instructions).
func stripPersonalitySection(instructions string) string {
	sectionStart := -1
	sectionEnd := -1
	offset := 0
	for _, lineWithEnding := range splitInclusiveNewlines(instructions) {
		line := strings.TrimSuffix(lineWithEnding, "\n")
		line = strings.TrimSuffix(line, "\r")
		if sectionStart >= 0 {
			if isH1Heading(line) {
				sectionEnd = offset
				break
			}
		} else if line == personalitySectionHeader {
			sectionStart = offset
		}
		offset += len(lineWithEnding)
	}
	if sectionStart < 0 {
		return instructions
	}
	if sectionEnd < 0 {
		sectionEnd = len(instructions)
	}
	return instructions[:sectionStart] + instructions[sectionEnd:]
}

// splitInclusiveNewlines splits text like Rust's str::split_inclusive('\n').
func splitInclusiveNewlines(text string) []string {
	if text == "" {
		return nil
	}
	out := make([]string, 0, strings.Count(text, "\n")+1)
	for len(text) > 0 {
		if index := strings.IndexByte(text, '\n'); index >= 0 {
			out = append(out, text[:index+1])
			text = text[index+1:]
			continue
		}
		out = append(out, text)
		break
	}
	return out
}

func isH1Heading(line string) bool {
	rest, ok := strings.CutPrefix(line, "#")
	if !ok {
		return false
	}
	return rest == "" || strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t")
}

type ModelMessages struct {
	InstructionsTemplate string `json:"instructions_template,omitempty"`
	// Apps carries optional model-owned Apps wording; it is transported without
	// runtime interpretation.
	Apps               *AppsMessages              `json:"apps,omitempty"`
	CollaborationModes *CollaborationModeMessages `json:"collaboration_modes,omitempty"`
	MultiAgent         *MultiAgentMessages        `json:"multi_agent,omitempty"`
	TokenBudget        *ModelTokenBudgetConfig    `json:"token_budget,omitempty"`
	AutoReview         *AutoReviewMessages        `json:"auto_review,omitempty"`
	// Approvals is the catalog's `approvals` object (Rust
	// ModelMessages::approvals); missing or null uses the built-in texts.
	Approvals *ApprovalMessages `json:"approvals,omitempty"`
	// PersistentInstructions is the catalog's fixed persistent-mode developer
	// guidance (Rust ModelMessages::persistent_instructions); missing or null
	// uses the bundled default and an explicit empty string disables it.
	PersistentInstructions *string `json:"persistent_instructions,omitempty"`
	// ContentFilterGuidance is the catalog's developer guidance appended after a
	// response is blocked by the content filter (Rust #49119
	// ModelMessages::content_filter_guidance). Missing, null, blank, or values
	// over 512 UTF-8 bytes use the bundled guidance.
	ContentFilterGuidance *string `json:"content_filter_guidance,omitempty"`
	// IntelligentUIInstructions is the optional guide for models that can
	// produce interactive Desktop replies (Rust #69508
	// ModelMessages::intelligent_ui_instructions). Malformed values decode as
	// absent (Rust serde_with::DefaultOnError); blank or oversized guides are
	// rejected by the resolver.
	IntelligentUIInstructions *string               `json:"intelligent_ui_instructions,omitempty"`
	Permissions               *PermissionMessages   `json:"permissions,omitempty"`
	ConfirmationPolicies      *ConfirmationPolicies `json:"confirmation_policies,omitempty"`
	// GuardianV2 carries the catalog's Guardian v2 model defaults (Rust
	// ModelMessages::guardian_v2). Go consumes max_tool_call_lag; the remaining
	// classifier fields belong to Rust's async scorer, which Go does not have.
	GuardianV2 *GuardianV2ModelConfig `json:"guardian_v2,omitempty"`
	Tools      *ToolMessages          `json:"tools,omitempty"`
	// Plugins carries catalog overrides for plugin guidance (Rust #58894).
	Plugins *PluginMessages `json:"plugins,omitempty"`
}

// PluginMessages mirrors Rust protocol::openai_models::PluginMessages.
type PluginMessages struct {
	Generic         *GenericPluginMessages        `json:"generic,omitempty"`
	Selected        *SelectedPluginMessages       `json:"selected,omitempty"`
	Recommendations *PluginRecommendationMessages `json:"recommendations,omitempty"`
}

// GenericPluginMessages overrides the bundled generic plugin guidance.
type GenericPluginMessages struct {
	Intro             *string `json:"intro,omitempty"`
	UsageInstructions *string `json:"usage_instructions,omitempty"`
}

// SelectedPluginMessages overrides the wording around an explicitly selected
// plugin. Templates keep their required placeholder.
type SelectedPluginMessages struct {
	Intro          *string `json:"intro,omitempty"`
	SearchTools    *string `json:"search_tools,omitempty"`
	SkillNamespace *string `json:"skill_namespace,omitempty"`
	Apps           *string `json:"apps,omitempty"`
	MCPServers     *string `json:"mcp_servers,omitempty"`
	Closing        *string `json:"closing,omitempty"`
	Omitted        *string `json:"omitted,omitempty"`
}

// PluginRecommendationMessages overrides the recommended-plugins introduction.
type PluginRecommendationMessages struct {
	Intro *string `json:"intro,omitempty"`
}

type CollaborationModeMessages struct {
	// Initial is optional guidance for Default before the first Plan turn
	// (Rust #62896). It only applies when no caller-supplied instructions win.
	Initial *string `json:"initial,omitempty"`
	Default *string `json:"default"`
	Plan    *string `json:"plan"`
}

// AppsMessages mirrors Rust protocol::openai_models::AppsMessages.
type AppsMessages struct {
	UsageInstructions *string `json:"usage_instructions,omitempty"`
}

// ApprovalMessages mirrors Rust protocol::openai_models::ApprovalMessages:
// catalog-provided approval-policy texts that replace the built-in ones.
type ApprovalMessages struct {
	OnRequest           *string `json:"on_request,omitempty"`
	OnRequestAutoReview *string `json:"on_request_auto_review,omitempty"`
	Never               *string `json:"never,omitempty"`
	UnlessTrusted       *string `json:"unless_trusted,omitempty"`
	// RequestPermissions is an optional replacement heading for the
	// request_permissions tool instructions (Rust #57581).
	RequestPermissions *string `json:"request_permissions,omitempty"`
	// AutoReviewSuffix introduces harness-owned automatic review guidance
	// (Rust #57581).
	AutoReviewSuffix *string `json:"auto_review_suffix,omitempty"`
	// Granular carries optional catalog templates for harness-owned granular
	// approval facts (Rust #57325). The templates are preserved verbatim;
	// validation and rendering are consumer concerns.
	Granular *GranularApprovalMessages `json:"granular,omitempty"`
}

// UnmarshalJSON accepts Rust's `request_permissions_tool` alias for
// `request_permissions` (Rust #57581).
func (m *ApprovalMessages) UnmarshalJSON(data []byte) error {
	var raw struct {
		OnRequest              *string                   `json:"on_request"`
		OnRequestAutoReview    *string                   `json:"on_request_auto_review"`
		Never                  *string                   `json:"never"`
		UnlessTrusted          *string                   `json:"unless_trusted"`
		RequestPermissions     *string                   `json:"request_permissions"`
		RequestPermissionsTool *string                   `json:"request_permissions_tool"`
		AutoReviewSuffix       *string                   `json:"auto_review_suffix"`
		Granular               *GranularApprovalMessages `json:"granular"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	requestPermissions := raw.RequestPermissions
	if requestPermissions == nil {
		requestPermissions = raw.RequestPermissionsTool
	}
	*m = ApprovalMessages{
		OnRequest:           raw.OnRequest,
		OnRequestAutoReview: raw.OnRequestAutoReview,
		Never:               raw.Never,
		UnlessTrusted:       raw.UnlessTrusted,
		RequestPermissions:  requestPermissions,
		AutoReviewSuffix:    raw.AutoReviewSuffix,
		Granular:            raw.Granular,
	}
	return nil
}

// GranularApprovalMessages mirrors Rust protocol::openai_models::
// GranularApprovalMessages. The harness owns the policy and category lists, so
// the catalog only supplies presentation around them.
type GranularApprovalMessages struct {
	// Intro must be at most 500 UTF-8 bytes and contain exactly one
	// `{{ policy }}` marker; otherwise consumers use the bundled text.
	Intro *string `json:"intro,omitempty"`
	// PromptedCategories wraps `{{ categories }}`, including the fixed
	// prompted-bucket label. Same byte limit and fallback rules as Intro.
	PromptedCategories *string `json:"prompted_categories,omitempty"`
	// RejectedCategories wraps `{{ categories }}`, including the fixed
	// rejected-bucket label. Same byte limit and fallback rules as Intro.
	RejectedCategories *string `json:"rejected_categories,omitempty"`
}

// PermissionMessages mirrors Rust protocol::openai_models::PermissionMessages:
// catalog-provided sandbox-mode texts that replace the built-in templates.
type PermissionMessages struct {
	DangerFullAccess *string `json:"danger_full_access,omitempty"`
	WorkspaceWrite   *string `json:"workspace_write,omitempty"`
	ReadOnly         *string `json:"read_only,omitempty"`
	// ApprovedPrefixes supports `{{ approved_prefixes }}`. A missing value
	// keeps the bundled template; an empty value suppresses the section.
	ApprovedPrefixes *string `json:"approved_prefixes,omitempty"`
	// WritableRoot is the singular writable-root sentence with exactly one
	// `{{ roots }}` placeholder. An empty string suppresses the sentence;
	// missing, null, invalid, or oversized values use the bundled wording
	// (Rust #56309/#64837).
	WritableRoot *string `json:"writable_root,omitempty"`
	// WritableRoots is the plural writable-roots sentence with exactly one
	// `{{ roots }}` placeholder. An empty string suppresses the sentence;
	// missing, null, invalid, or oversized values use the bundled wording
	// (Rust #56309/#64837).
	WritableRoots *string `json:"writable_roots,omitempty"`
	// OmittedPaths is optional presentation before the harness-owned omitted
	// path warning (Rust #57263).
	OmittedPaths *string `json:"omitted_paths,omitempty"`
	// DeniedReads is presentation with exactly one `{{ denied_reads }}`
	// placeholder for the harness-owned denial explanation and path list
	// (Rust #57263).
	DeniedReads *string `json:"denied_reads,omitempty"`
	// ApprovedCommandPrefixSaved is a plain-text heading for the saved-prefix
	// notice (Rust #57599).
	ApprovedCommandPrefixSaved *string `json:"approved_command_prefix_saved,omitempty"`
}

// GuardianV2ModelConfig mirrors Rust
// protocol::openai_models::GuardianV2ModelConfig: the model catalog's Guardian
// v2 defaults, overlaid by `[features.guardianv2]` configuration.
type GuardianV2ModelConfig struct {
	ClassifierInstructions         *string         `json:"classifier_instructions,omitempty"`
	ReviewThresholdBasisPoints     *int            `json:"review_threshold_basis_points,omitempty"`
	MaxToolCallLag                 *int            `json:"max_tool_call_lag,omitempty"`
	ReasoningEffort                *string         `json:"reasoning_effort,omitempty"`
	MaxActionTokens                *int            `json:"max_action_tokens,omitempty"`
	MaxClassifierInstructionTokens *int            `json:"max_classifier_instruction_tokens,omitempty"`
	Transcript                     json.RawMessage `json:"transcript,omitempty"`
}

// MultiAgentMessages mirrors Rust MultiAgentMessages: model-catalog messages
// for multi-agent roles and delegation modes (#38619).
type MultiAgentMessages struct {
	Role *MultiAgentRoleMessages `json:"role,omitempty"`
	Mode *MultiAgentModeMessages `json:"mode,omitempty"`
}

type MultiAgentRoleMessages struct {
	Root     *string `json:"root,omitempty"`
	Subagent *string `json:"subagent,omitempty"`
}

type MultiAgentModeMessages struct {
	Explicit  *string `json:"explicit,omitempty"`
	Proactive *string `json:"proactive,omitempty"`
	HintText  *string `json:"hint_text,omitempty"`
}

// ModelTokenBudgetConfig contains model-owned defaults for the context-window
// token-budget feature.
type ModelTokenBudgetConfig struct {
	Enabled                         bool   `json:"enabled"`
	UseHistoryNotesExtension        bool   `json:"use_history_notes_extension"`
	ReminderThresholdTokens         int    `json:"reminder_threshold_tokens"`
	ReminderMessageTemplate         string `json:"reminder_message_template"`
	GuidanceMessage                 string `json:"guidance_message"`
	AutoCompactFallbackPrompt       string `json:"auto_compact_fallback_prompt"`
	AutoCompactFallbackBufferTokens int    `json:"auto_compact_fallback_buffer_tokens"`
	// HistoryNotesToolsInCodeMode exposes the hosted history and notes tools
	// only inside Code Mode (Rust #69018).
	HistoryNotesToolsInCodeMode bool `json:"history_notes_tools_in_code_mode"`
	// HistoryNotesAPIVersion selects the hosted history and notes contract;
	// omission keeps the original one (Rust #69032).
	HistoryNotesAPIVersion string `json:"history_notes_api_version,omitempty"`
}

// AutoReviewMessages mirrors Rust AutoReviewMessages (#39741): catalog-provided
// auto-review policy and outcome instructions. Pointer fields preserve explicit
// empty-string overrides.
type AutoReviewMessages struct {
	Policy         *string `json:"policy,omitempty"`
	PolicyTemplate *string `json:"policy_template,omitempty"`
	// NodeReplPolicy is the extra developer policy for `node_repl` and
	// `cua_repl` reviews (Rust AutoReviewMessages::node_repl_policy).
	NodeReplPolicy        *string `json:"node_repl_policy,omitempty"`
	RejectionInstructions *string `json:"rejection_instructions,omitempty"`
	TimeoutInstructions   *string `json:"timeout_instructions,omitempty"`
}

// ConfirmationPolicies mirrors Rust protocol::openai_models::ConfirmationPolicies
// (#41072): model-owned replacement Markdown for the Browser Use and native
// Computer Use confirmation-policy documents, forwarded unchanged to actor MCP
// tools. Pointer fields preserve explicit empty-string overrides.
type ConfirmationPolicies struct {
	BrowserUse  *string `json:"browser_use,omitempty"`
	ComputerUse *string `json:"computer_use,omitempty"`
}

// HistoryToolMessages mirrors Rust protocol::openai_models::HistoryToolMessages
// (#56313): model-owned history namespace and public tool definitions. Runtime
// data and tool identity remain with the consumers.
type HistoryToolMessages struct {
	NamespaceDescription *string      `json:"namespace_description,omitempty"`
	ListWindows          *ToolMessage `json:"list_windows,omitempty"`
	ListItems            *ToolMessage `json:"list_items,omitempty"`
	ReadItem             *ToolMessage `json:"read_item,omitempty"`
	SearchContents       *ToolMessage `json:"search_contents,omitempty"`
}

// NotesToolMessages mirrors Rust protocol::openai_models::NotesToolMessages
// (#56313).
type NotesToolMessages struct {
	NamespaceDescription *string      `json:"namespace_description,omitempty"`
	ListFilesByPrefix    *ToolMessage `json:"list_files_by_prefix,omitempty"`
	ReadFile             *ToolMessage `json:"read_file,omitempty"`
	SearchContents       *ToolMessage `json:"search_contents,omitempty"`
	AppendToFile         *ToolMessage `json:"append_to_file,omitempty"`
	WriteFile            *ToolMessage `json:"write_file,omitempty"`
}

// Tool returns the catalog message for one history tool name, or nil when the
// catalog does not override it.
func (h *HistoryToolMessages) Tool(toolName string) *ToolMessage {
	if h == nil {
		return nil
	}
	switch strings.TrimSpace(toolName) {
	case "list_windows":
		return h.ListWindows
	case "list_items":
		return h.ListItems
	case "read_item":
		return h.ReadItem
	case "search_contents":
		return h.SearchContents
	}
	return nil
}

// Tool returns the catalog message for one notes tool name, or nil when the
// catalog does not override it.
func (n *NotesToolMessages) Tool(toolName string) *ToolMessage {
	if n == nil {
		return nil
	}
	switch strings.TrimSpace(toolName) {
	case "list_files_by_prefix":
		return n.ListFilesByPrefix
	case "read_file":
		return n.ReadFile
	case "search_contents":
		return n.SearchContents
	case "append_to_file":
		return n.AppendToFile
	case "write_file":
		return n.WriteFile
	}
	return nil
}

// Tool returns the catalog message for one context-management tool, or nil.
func (c *ContextManagementToolMessages) Tool(toolName string) *ToolMessage {
	if c == nil {
		return nil
	}
	switch strings.TrimSpace(toolName) {
	case "new_context":
		return c.NewContext
	case "get_context_remaining":
		return c.GetContextRemaining
	}
	return nil
}

// ContextManagementToolMessages mirrors Rust protocol::openai_models::
// ContextManagementToolMessages (#56313).
type ContextManagementToolMessages struct {
	NewContext          *ToolMessage `json:"new_context,omitempty"`
	GetContextRemaining *ToolMessage `json:"get_context_remaining,omitempty"`
}

// ToolMessages mirrors Rust protocol::openai_models::ToolMessages (#41461):
// model-owned descriptions for built-in tools.
type ToolMessages struct {
	// History and Notes carry the Memento V2 history/notes definitions,
	// independent of runtime namespace aliases (Rust #56313).
	History *HistoryToolMessages `json:"history,omitempty"`
	Notes   *NotesToolMessages   `json:"notes,omitempty"`
	// ContextManagement carries new_context and get_context_remaining
	// (Rust #56313).
	ContextManagement    *ContextManagementToolMessages `json:"context_management,omitempty"`
	SendUserMessageAsync *ToolMessage                   `json:"send_user_message_async,omitempty"`
	// SendMessageToUserAsync carries the free-form async message tool description
	// and parameter schema override (Rust #65401).
	SendMessageToUserAsync *ToolMessage `json:"send_message_to_user_async,omitempty"`
	// IndirectDescriptionPrefixes adds model-owned guidance to namespace
	// documentation in Code Mode prompts, ALL_TOOLS, and tool search results
	// without altering direct tool specifications (Rust #47642).
	IndirectDescriptionPrefixes *IndirectDescriptionPrefixes `json:"indirect_description_prefixes,omitempty"`
	// IncrementalTools overrides harness-owned incremental catalog notices.
	IncrementalTools *IncrementalToolMessages `json:"incremental_tools,omitempty"`
	// FunctionsNamespaceFunctionsDescriptionPrefixes prepends model-owned
	// guidance to available default-namespace function descriptions. All
	// configured prefixes share DescriptionPrefixBudgetBytes with indirect
	// namespace guidance (Rust #62534).
	FunctionsNamespaceFunctionsDescriptionPrefixes map[string]string `json:"functions_namespace_functions_description_prefixes,omitempty"`
	// DescriptionPrefixBudgetBytes bounds the total UTF-8 bytes of every
	// trimmed prefix value configured in this catalog entry. Defaults to 512.
	// Each configured entry counts once, including selectors that never apply.
	DescriptionPrefixBudgetBytes *int `json:"description_prefix_budget_bytes,omitempty"`
	// MultiAgent carries the Multi-Agent V2 tools' catalog overrides (Rust
	// #46505).
	MultiAgent *MultiAgentToolMessages `json:"multi_agent,omitempty"`
	// McpResources carries the built-in MCP resource helpers' overrides
	// (Rust #47677).
	McpResources *McpResourceToolMessages `json:"mcp_resources,omitempty"`
	// CodeMode carries the exec/wait/deferred-guidance and shared MCP type
	// overrides for Code Mode (Rust #47118).
	CodeMode *CodeModeToolMessages `json:"code_mode,omitempty"`
}

// CodeModeToolMessages mirrors Rust protocol::openai_models::
// CodeModeToolMessages. Exec descriptions may use the literal
// {{ default_exec_yield_time_ms }} and {{ image_helper }} placeholders; wait
// descriptions and parameter schemas are selected independently; empty literal
// guidance suppresses the corresponding section. The concrete type lives in
// tool so the tool runtime can consume it without a model dependency cycle.
type CodeModeToolMessages = tool.CodeModeToolMessages
type CodeModeToolMessage = tool.CodeModeToolMessage

// IndirectDescriptionPrefixes mirrors Rust's model-owned indirect tool guidance.
// Namespace keys are exact rendered namespaces (including `functions` for plain
// tools); MCP server keys are configured server names before namespace
// normalization. Values are trimmed and empty values add no prefix.
type IndirectDescriptionPrefixes struct {
	// Namespaces carries exact rendered namespace selectors. Overlapping
	// selectors must agree after trimming.
	Namespaces map[string]string `json:"namespaces,omitempty"`
	// BuiltinToolNamespaces annotates namespace headers of registered
	// built-in tools, including headers shared with client tools. Flat
	// listings omit this selector; external-only namespaces are ignored.
	BuiltinToolNamespaces map[string]string `json:"builtin_tool_namespaces,omitempty"`
	MCPServers            map[string]string `json:"mcp_servers,omitempty"`
}

// DefaultDescriptionPrefixBudgetBytes is Rust's
// DEFAULT_DESCRIPTION_PREFIX_BUDGET_BYTES for catalog-configured tool
// description prefixes (Rust #62534).
const DefaultDescriptionPrefixBudgetBytes = 512

// ValidateDescriptionPrefixBudget counts each configured prefix value once in
// trimmed UTF-8 bytes across the functions and indirect namespace tables. Keys,
// paragraph separators, and rendered copies are excluded. A missing limit uses
// 512 bytes; a model may raise it.
func (t *ToolMessages) ValidateDescriptionPrefixBudget() error {
	if t == nil {
		return nil
	}
	bytes := 0
	addValues := func(values map[string]string) {
		for _, value := range values {
			bytes += len(strings.TrimSpace(value))
		}
	}
	addValues(t.FunctionsNamespaceFunctionsDescriptionPrefixes)
	if indirect := t.IndirectDescriptionPrefixes; indirect != nil {
		addValues(indirect.Namespaces)
		addValues(indirect.BuiltinToolNamespaces)
		addValues(indirect.MCPServers)
	}
	limit := DefaultDescriptionPrefixBudgetBytes
	if t.DescriptionPrefixBudgetBytes != nil {
		limit = *t.DescriptionPrefixBudgetBytes
	}
	if bytes > limit {
		return fmt.Errorf("Model catalog tool description prefixes total %d UTF-8 bytes, exceeding description_prefix_budget_bytes (%d)", bytes, limit)
	}
	return nil
}

// IncrementalToolMessages mirrors Rust's model-catalog overrides for
// incremental tool notices (#52736). Missing or values over 512 bytes fall back
// to bundled wording; empty values suppress the static text.
type IncrementalToolMessages struct {
	ToolUpdateHint                    *string `json:"tool_update_hint,omitempty"`
	RemovedToolsHeader                *string `json:"removed_tools_header,omitempty"`
	RemovedNamespacesHeader           *string `json:"removed_namespaces_header,omitempty"`
	AddedDirectToolNamespacesHeader   *string `json:"added_direct_tool_namespaces_header,omitempty"`
	RemovedDirectToolNamespacesHeader *string `json:"removed_direct_tool_namespaces_header,omitempty"`
	NamespaceInstructionsPrefix       *string `json:"namespace_instructions_prefix,omitempty"`
	NamespaceInstructionsCleared      *string `json:"namespace_instructions_cleared,omitempty"`
	ExecToolsUpdateHint               *string `json:"exec_tools_update_hint,omitempty"`
	ExecToolsRemovedHeader            *string `json:"exec_tools_removed_definitions_header,omitempty"`
}

// ToolMessage mirrors Rust protocol::openai_models::ToolMessage (#41461):
// a built-in tool's model-owned message metadata. A missing description uses the
// built-in description; an explicit empty string leaves the description empty.
type ToolMessage struct {
	Description *string `json:"description,omitempty"`
	// Parameters is a complete JSON Schema encoded as a string, consumed by the
	// Multi-Agent V2 tools (Rust #46505) and by request_user_input_async through
	// the send_user_message_async entry (Rust #47773). Missing, null, invalid or
	// unsupported structures, or a root without `type: "object"` retain the
	// harness parameters; Multi-Agent overrides must also declare
	// harness-encrypted properties so their annotations can be retained.
	Parameters *string `json:"parameters,omitempty"`
}

// MultiAgentToolMessages mirrors Rust protocol::openai_models::
// MultiAgentToolMessages: model-owned descriptions and parameters for the
// Multi-Agent V2 tools, independent of their namespace.
type MultiAgentToolMessages struct {
	SpawnAgent     *ToolMessage `json:"spawn_agent,omitempty"`
	SendMessage    *ToolMessage `json:"send_message,omitempty"`
	FollowupTask   *ToolMessage `json:"followup_task,omitempty"`
	WaitAgent      *ToolMessage `json:"wait_agent,omitempty"`
	InterruptAgent *ToolMessage `json:"interrupt_agent,omitempty"`
	StopAgent      *ToolMessage `json:"stop_agent,omitempty"`
	ListAgents     *ToolMessage `json:"list_agents,omitempty"`
	// Channel tools consume only the description; their parameter schemas are
	// fixed by the message-board extension (Rust #47670).
	CreateChannel *ToolMessage `json:"create_channel,omitempty"`
	GetChannels   *ToolMessage `json:"get_channels,omitempty"`
	ListThreads   *ToolMessage `json:"list_threads,omitempty"`
	SearchPosts   *ToolMessage `json:"search_posts,omitempty"`
	ReadThread    *ToolMessage `json:"read_thread,omitempty"`
	ReadPost      *ToolMessage `json:"read_post,omitempty"`
	Subscribe     *ToolMessage `json:"subscribe,omitempty"`
	Unsubscribe   *ToolMessage `json:"unsubscribe,omitempty"`
	Post          *ToolMessage `json:"post,omitempty"`
}

// McpResourceToolMessages mirrors Rust protocol::openai_models::
// McpResourceToolMessages (#47677): model-owned descriptions and parameters for
// the built-in MCP resource helpers.
type McpResourceToolMessages struct {
	ListMCPResources         *ToolMessage `json:"list_mcp_resources,omitempty"`
	ListMCPResourceTemplates *ToolMessage `json:"list_mcp_resource_templates,omitempty"`
	ReadMCPResource          *ToolMessage `json:"read_mcp_resource,omitempty"`
}

// MultiAgentToolMessage selects a V2 tool's catalog messages by tool name,
// independently of its runtime namespace (Rust ModelMessages::multi_agent_tool).
func (m *ModelMessages) MultiAgentToolMessage(toolName string) *ToolMessage {
	if m == nil || m.Tools == nil || m.Tools.MultiAgent == nil {
		return nil
	}
	tools := m.Tools.MultiAgent
	switch strings.TrimSpace(toolName) {
	case "spawn_agent":
		return tools.SpawnAgent
	case "send_message":
		return tools.SendMessage
	case "followup_task":
		return tools.FollowupTask
	case "wait_agent":
		return tools.WaitAgent
	case "interrupt_agent":
		return tools.InterruptAgent
	case "stop_agent":
		return tools.StopAgent
	case "list_agents":
		return tools.ListAgents
	case "create_channel":
		return tools.CreateChannel
	case "get_channels":
		return tools.GetChannels
	case "list_threads":
		return tools.ListThreads
	case "search_posts":
		return tools.SearchPosts
	case "read_thread":
		return tools.ReadThread
	case "read_post":
		return tools.ReadPost
	case "subscribe":
		return tools.Subscribe
	case "unsubscribe":
		return tools.Unsubscribe
	case "post":
		return tools.Post
	}
	return nil
}

// MultiAgentToolDescriptionOverride returns a V2 tool's catalog description
// override, or nil to keep the bundled description.
func (m *ModelMessages) MultiAgentToolDescriptionOverride(toolName string) *string {
	tool := m.MultiAgentToolMessage(toolName)
	if tool == nil {
		return nil
	}
	return tool.Description
}

// MCPResources returns the catalog entries for the built-in MCP resource
// helpers, or nil when the catalog has none (Rust #47677,
// ResolvedModelMessages::mcp_resources). Schema parsing belongs to the tool
// owner.
func (m *ModelMessages) MCPResources() *McpResourceToolMessages {
	if m == nil || m.Tools == nil {
		return nil
	}
	return m.Tools.McpResources
}

// HistoryTools returns the Memento V2 history tool overrides, or nil when the
// catalog does not define them (Rust #56313).
func (m *ModelMessages) HistoryTools() *HistoryToolMessages {
	if m == nil || m.Tools == nil {
		return nil
	}
	return m.Tools.History
}

// NotesTools returns the Memento V2 notes tool overrides, or nil when the
// catalog does not define them (Rust #56313).
func (m *ModelMessages) NotesTools() *NotesToolMessages {
	if m == nil || m.Tools == nil {
		return nil
	}
	return m.Tools.Notes
}

// ContextManagementTools returns the context-window control tool overrides, or
// nil when the catalog does not define them (Rust #56313).
func (m *ModelMessages) ContextManagementTools() *ContextManagementToolMessages {
	if m == nil || m.Tools == nil {
		return nil
	}
	return m.Tools.ContextManagement
}

// CodeMode returns the active model's Code Mode tool-message overrides.
func (m *ModelMessages) CodeMode() *CodeModeToolMessages {
	if m == nil || m.Tools == nil {
		return nil
	}
	return m.Tools.CodeMode
}

// MultiAgentToolParametersOverride returns a V2 tool's complete parameter schema
// (JSON encoded), or nil to keep the harness parameters. Parsing belongs to the
// tool consumer.
func (m *ModelMessages) MultiAgentToolParametersOverride(toolName string) *string {
	tool := m.MultiAgentToolMessage(toolName)
	if tool == nil {
		return nil
	}
	return tool.Parameters
}

// RequestUserInputAsyncDescription returns the catalog description for
// request_user_input_async. The tool shares the send_user_message_async catalog
// entry (Rust #47773, ResolvedModelMessages::request_user_input_async_description);
// nil keeps the bundled description.
func (m *ModelMessages) RequestUserInputAsyncDescription() *string {
	if m == nil || m.Tools == nil || m.Tools.SendUserMessageAsync == nil {
		return nil
	}
	return m.Tools.SendUserMessageAsync.Description
}

// RequestUserInputAsyncParametersOverride returns the catalog JSON Schema
// string for request_user_input_async, or nil to keep the bundled schema. The
// value comes from the send_user_message_async entry (Rust #47773); parsing
// belongs to the tool consumer.
func (m *ModelMessages) RequestUserInputAsyncParametersOverride() *string {
	if m == nil || m.Tools == nil || m.Tools.SendUserMessageAsync == nil {
		return nil
	}
	return m.Tools.SendUserMessageAsync.Parameters
}

// SendMessageToUserAsyncDescription returns the catalog description for the
// free-form send_message_to_user_async tool (Rust #65401). A non-nil value
// replaces the built-in description, including an empty string; nil keeps it.
func (m *ModelMessages) SendMessageToUserAsyncDescription() *string {
	if m == nil || m.Tools == nil || m.Tools.SendMessageToUserAsync == nil {
		return nil
	}
	return m.Tools.SendMessageToUserAsync.Description
}

// SendMessageToUserAsyncParametersOverride returns the catalog JSON Schema
// string for send_message_to_user_async, or nil to keep the bundled schema.
// Parsing belongs to the tool consumer (Rust #65401).
func (m *ModelMessages) SendMessageToUserAsyncParametersOverride() *string {
	if m == nil || m.Tools == nil || m.Tools.SendMessageToUserAsync == nil {
		return nil
	}
	return m.Tools.SendMessageToUserAsync.Parameters
}

func (m *ModelMessages) UnmarshalJSON(data []byte) error {
	var raw struct {
		InstructionsTemplate      string                     `json:"instructions_template"`
		Apps                      *AppsMessages              `json:"apps"`
		CollaborationModes        *CollaborationModeMessages `json:"collaboration_modes"`
		MultiAgent                *MultiAgentMessages        `json:"multi_agent"`
		TokenBudget               *ModelTokenBudgetConfig    `json:"token_budget"`
		AutoReview                *AutoReviewMessages        `json:"auto_review"`
		Approvals                 *ApprovalMessages          `json:"approvals"`
		PersistentInstructions    *string                    `json:"persistent_instructions"`
		ContentFilterGuidance     *string                    `json:"content_filter_guidance"`
		IntelligentUIInstructions json.RawMessage            `json:"intelligent_ui_instructions"`
		Permissions               *PermissionMessages        `json:"permissions"`
		ConfirmationPolicies      *ConfirmationPolicies      `json:"confirmation_policies"`
		GuardianV2                *GuardianV2ModelConfig     `json:"guardian_v2"`
		Tools                     *ToolMessages              `json:"tools"`
		Plugins                   *PluginMessages            `json:"plugins"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.InstructionsTemplate = raw.InstructionsTemplate
	m.Apps = raw.Apps
	m.CollaborationModes = raw.CollaborationModes
	m.MultiAgent = raw.MultiAgent
	m.TokenBudget = raw.TokenBudget
	m.AutoReview = raw.AutoReview
	m.Approvals = raw.Approvals
	m.PersistentInstructions = raw.PersistentInstructions
	m.ContentFilterGuidance = raw.ContentFilterGuidance
	var intelligentUIInstructions *string
	if len(raw.IntelligentUIInstructions) > 0 {
		if err := json.Unmarshal(raw.IntelligentUIInstructions, &intelligentUIInstructions); err != nil {
			intelligentUIInstructions = nil
		}
	}
	m.IntelligentUIInstructions = intelligentUIInstructions
	m.Permissions = raw.Permissions
	m.ConfirmationPolicies = raw.ConfirmationPolicies
	m.GuardianV2 = raw.GuardianV2
	m.Tools = raw.Tools
	m.Plugins = raw.Plugins
	return nil
}

func (m *ModelInfo) SupportsPersonality() bool {
	// Rust #44946 retires Friendly/Pragmatic personality selection: generated
	// model presets always report `supports_personality = false`.
	return false
}

func (m *ModelInfo) ModelInstructions(personality string) string {
	if m == nil {
		return BaseInstructions
	}
	if m.ModelMessages != nil && strings.TrimSpace(m.ModelMessages.InstructionsTemplate) != "" {
		// Rust #44946: the instruction template is literal text; legacy
		// personality variables are ignored, so a leftover `{{ personality }}`
		// placeholder is retained verbatim.
		return m.ModelMessages.InstructionsTemplate
	}
	return m.BaseInstructions
}

// resolvedContextWindow returns the model's effective context window, preferring
// the configured context_window over max_context_window (Rust
// ModelInfo::resolved_context_window).
func (m *ModelInfo) resolvedContextWindow() (int64, bool) {
	if m == nil {
		return 0, false
	}
	if m.ContextWindow > 0 {
		return m.ContextWindow, true
	}
	if m.MaxContextWindow > 0 {
		return m.MaxContextWindow, true
	}
	return 0, false
}

// usableContextWindow returns the context available to inference after reserving
// the model's configured headroom (Rust ModelInfo::usable_context_window,
// #41162). It distinguishes reserved-headroom capacity from the resolved context
// window and the auto-compaction limit.
func (m *ModelInfo) usableContextWindow() (int64, bool) {
	window, ok := m.resolvedContextWindow()
	if !ok {
		return 0, false
	}
	percent := m.EffectiveContextWindowPercent
	if percent <= 0 {
		percent = 95
	}
	return window * int64(percent) / 100, true
}

// UsableContextWindow is the exported form of usableContextWindow for callers
// outside the catalog (Rust ModelInfo::usable_context_window consumers such as
// the usage-tag diagnostics).
func (m *ModelInfo) UsableContextWindow() (int64, bool) {
	return m.usableContextWindow()
}

// ResolvedContextWindow is the exported form of resolvedContextWindow for
// callers outside the catalog (Rust ModelInfo::resolved_context_window, the
// skill catalog budget's window in #44202).
func (m *ModelInfo) ResolvedContextWindow() (int64, bool) {
	return m.resolvedContextWindow()
}

type TruncationPolicy struct {
	Mode  string `json:"mode"`
	Limit int64  `json:"limit"`
}

// CyberAccessProgram is a caller-specific explicit access program advertised by
// model discovery (Rust core `turn_input::CyberAccessProgram`, snake_case on the
// catalog wire).
type CyberAccessProgram string

const (
	CyberAccessProgramStandard     CyberAccessProgram = "standard"
	CyberAccessProgramDaybreakBlue CyberAccessProgram = "daybreak_blue"
	CyberAccessProgramDaybreakRed  CyberAccessProgram = "daybreak_red"
)

// ModelAccessPrograms mirrors Rust `ModelAccessPrograms` (#44893): discovery
// metadata that advertises which explicit access programs a caller may select.
// A non-nil value with an empty Cyber list is distinct from missing metadata.
type ModelAccessPrograms struct {
	Cyber []CyberAccessProgram `json:"cyber"`
	// DaybreakAvailability is the server-resolved status for this caller and
	// model (Rust #62499). Missing or unrecognized values decode as Default.
	DaybreakAvailability DaybreakAvailability `json:"daybreak_availability"`
}

// DaybreakAvailability is the server-resolved availability of Daybreak for a
// caller and model (Rust `DaybreakAvailability`, #62499). It distinguishes a
// caller who must enroll from a model that does not support Daybreak.
type DaybreakAvailability string

const (
	DaybreakAvailabilityAvailable           DaybreakAvailability = "available"
	DaybreakAvailabilityEnrollmentRequired  DaybreakAvailability = "enrollment_required"
	DaybreakAvailabilityUnavailableForModel DaybreakAvailability = "unavailable_for_model"
	DaybreakAvailabilityDefault             DaybreakAvailability = "default"
)

// MarshalJSON keeps Rust's wire spelling: a zero value serializes as "default".
func (d DaybreakAvailability) MarshalJSON() ([]byte, error) {
	if d == "" {
		return json.Marshal(string(DaybreakAvailabilityDefault))
	}
	return json.Marshal(string(d))
}

// daybreakAvailabilityFromCatalog maps a catalog status to Rust's enum, whose
// `#[serde(other)]` arm turns missing and unrecognized statuses into Default.
func daybreakAvailabilityFromCatalog(value string) DaybreakAvailability {
	switch DaybreakAvailability(strings.TrimSpace(value)) {
	case DaybreakAvailabilityAvailable:
		return DaybreakAvailabilityAvailable
	case DaybreakAvailabilityEnrollmentRequired:
		return DaybreakAvailabilityEnrollmentRequired
	case DaybreakAvailabilityUnavailableForModel:
		return DaybreakAvailabilityUnavailableForModel
	default:
		return DaybreakAvailabilityDefault
	}
}

// SavedDaybreakChoice is the user's saved Daybreak preference resolved against
// the selected model's advertised programs (Rust #59192).
type SavedDaybreakChoice int

const (
	SavedDaybreakChoiceUnset SavedDaybreakChoice = iota
	SavedDaybreakChoiceOn
	SavedDaybreakChoiceOff
)

// SavedDaybreakChoiceFrom converts a saved optional preference into the
// three-state choice Rust carries.
func SavedDaybreakChoiceFrom(enabled *bool) SavedDaybreakChoice {
	if enabled == nil {
		return SavedDaybreakChoiceUnset
	}
	if *enabled {
		return SavedDaybreakChoiceOn
	}
	return SavedDaybreakChoiceOff
}

// Daybreak selects the preferred advertised Daybreak program, blue before red.
func (m *ModelAccessPrograms) Daybreak() *CyberAccessProgram {
	if m == nil {
		return nil
	}
	for _, want := range []CyberAccessProgram{CyberAccessProgramDaybreakBlue, CyberAccessProgramDaybreakRed} {
		for i := range m.Cyber {
			if m.Cyber[i] == want {
				program := m.Cyber[i]
				return &program
			}
		}
	}
	return nil
}

// Standard selects the advertised standard program.
func (m *ModelAccessPrograms) Standard() *CyberAccessProgram {
	if m == nil {
		return nil
	}
	for i := range m.Cyber {
		if m.Cyber[i] == CyberAccessProgramStandard {
			program := m.Cyber[i]
			return &program
		}
	}
	return nil
}

// SelectSaved returns only an advertised program for explicit saved intent.
// Unset and unsupported choices stay omitted, including On without Daybreak.
func (m *ModelAccessPrograms) SelectSaved(choice SavedDaybreakChoice) *CyberAccessProgram {
	switch choice {
	case SavedDaybreakChoiceOn:
		return m.Daybreak()
	case SavedDaybreakChoiceOff:
		return m.Standard()
	default:
		return nil
	}
}

// RequiresDaybreak reports whether a model offers Daybreak but no Standard
// program. Automatic goal turns select Daybreak for such models without
// changing the thread's saved preference.
func (m *ModelAccessPrograms) RequiresDaybreak() bool {
	return m != nil && m.Standard() == nil && m.Daybreak() != nil
}

// UnmarshalJSON ignores unknown cyber program names so a newer server catalog
// does not prevent older clients from loading it (Rust #44893).
func (m *ModelAccessPrograms) UnmarshalJSON(data []byte) error {
	if m == nil {
		return nil
	}
	var raw struct {
		Cyber                []string `json:"cyber"`
		DaybreakAvailability string   `json:"daybreak_availability"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	programs := make([]CyberAccessProgram, 0, len(raw.Cyber))
	for _, name := range raw.Cyber {
		program := CyberAccessProgram(name)
		switch program {
		case CyberAccessProgramStandard, CyberAccessProgramDaybreakBlue, CyberAccessProgramDaybreakRed:
			programs = append(programs, program)
		}
	}
	m.Cyber = programs
	m.DaybreakAvailability = daybreakAvailabilityFromCatalog(raw.DaybreakAvailability)
	return nil
}

type ModelInfo struct {
	Slug                     string   `json:"slug"`
	DisplayName              string   `json:"display_name"`
	Description              string   `json:"description"`
	DefaultReasoningLevel    string   `json:"default_reasoning_level"`
	SupportedReasoningLevels []string `json:"supported_reasoning_levels"`
	Visibility               string   `json:"visibility"`
	SupportedInAPI           bool     `json:"supported_in_api"`
	Priority                 int      `json:"priority"`
	AdditionalSpeedTiers     []string `json:"additional_speed_tiers"`
	ServiceTiers             []string `json:"service_tiers"`
	// ServiceTierDefinitions keeps the catalog's tier display metadata. Rust's
	// ModelInfo.service_tiers is a Vec<ModelServiceTier>; ServiceTiers above is
	// the ordered ID list request support checks consume, while this field
	// carries the names and descriptions `model/list` and the TUI commands
	// report (#50472).
	ServiceTierDefinitions []ModelServiceTier `json:"-"`
	DefaultServiceTier     string             `json:"default_service_tier"`
	// AvailableAccessPrograms is nil when the catalog does not provide
	// access-program metadata (Rust #44893).
	AvailableAccessPrograms        *ModelAccessPrograms `json:"available_access_programs,omitempty"`
	BaseInstructions               string               `json:"base_instructions"`
	ModelMessages                  *ModelMessages       `json:"model_messages"`
	IncludeSkillsUsageInstructions bool                 `json:"include_skills_usage_instructions"`
	IncludePluginUsageInstructions bool                 `json:"include_plugin_usage_instructions"`
	IncludeAppsUsageInstructions   bool                 `json:"include_apps_usage_instructions"`
	ModelSpecialty                 string               `json:"model_specialty"`
	// SupportsReasoningSummaries mirrors Rust ModelInfo.supports_reasoning_summary_parameter
	// (serde default_true: absent means true). The legacy Go wire name
	// supports_reasoning_summaries is still accepted on parse.
	SupportsReasoningSummaries bool             `json:"supports_reasoning_summary_parameter"`
	DefaultReasoningSummary    string           `json:"default_reasoning_summary"`
	SupportVerbosity           bool             `json:"support_verbosity"`
	DefaultVerbosity           string           `json:"default_verbosity"`
	WebSearchToolType          string           `json:"web_search_tool_type"`
	TruncationPolicy           TruncationPolicy `json:"truncation_policy"`
	SupportsParallelToolCalls  bool             `json:"supports_parallel_tool_calls"`
	ToolMode                   string           `json:"tool_mode"`
	MultiAgentVersion          string           `json:"multi_agent_version"`
	// MultiAgentReasoningEffort mirrors Rust ModelInfo.multi_agent_reasoning_effort
	// (the reasoning effort used for multi-agent work when the user selects Ultra).
	MultiAgentReasoningEffort *string `json:"multi_agent_reasoning_effort,omitempty"`
	// MultiAgentToolsInCodeMode mirrors Rust ModelInfo.multi_agent_tools_in_code_mode:
	// whether native multi-agent tools follow the model's tool mode instead of
	// staying direct-only. Absent keeps the runtime's
	// `multi_agent_v2.non_code_mode_only` setting in charge.
	MultiAgentToolsInCodeMode     *bool    `json:"multi_agent_tools_in_code_mode,omitempty"`
	SupportsImageDetailOriginal   bool     `json:"supports_image_detail_original"`
	ContextWindow                 int64    `json:"context_window"`
	MaxContextWindow              int64    `json:"max_context_window"`
	AutoCompactTokenLimit         int64    `json:"auto_compact_token_limit"`
	EffectiveContextWindowPercent int      `json:"effective_context_window_percent"`
	InputModalities               []string `json:"input_modalities"`
	UsedFallbackModelMetadata     bool     `json:"-"`
	SupportsSearchTool            bool     `json:"supports_search_tool"`
	// DeferEnvironmentContext keeps environment IDs in the prompt and exposes
	// details through the environment_info tool (Rust #68048). The former
	// defer_environment_context feature no longer controls this behavior.
	DeferEnvironmentContext bool `json:"defer_environment_context"`
	// SupportsExperimentalContext mirrors Rust ModelInfo.supports_experimental_context
	// (serde default false): whether experimental context management may be
	// activated at session startup for this model.
	SupportsExperimentalContext bool `json:"supports_experimental_context"`
	UseResponsesLite            bool `json:"use_responses_lite"`
	// CodeModeAllToolsSchema overrides the runtime's
	// `code_mode_all_tools_schema` feature for this model (Rust #65564): true
	// selects structured ALL_TOOLS entries, false the legacy shape, and nil
	// defers to the runtime setting.
	CodeModeAllToolsSchema *bool `json:"code_mode_all_tools_schema,omitempty"`
	// CompressSkillPaths overrides the runtime `compress_skill_paths` feature
	// for this model (Rust #66369): an explicit value enables or disables host
	// skill path abbreviation, and nil defers to the runtime setting.
	CompressSkillPaths *bool `json:"compress_skill_paths,omitempty"`
	// DeferSkillTools defers native skill tools when the model supports tool
	// search or uses Code Mode (Rust #68032). Nil (or false) keeps the tools
	// directly available.
	DeferSkillTools *bool `json:"defer_skill_tools,omitempty"`
	// ShortSkillToolDescriptions selects concise skill tool descriptions
	// independently of catalog layout and exposure (Rust #68032).
	ShortSkillToolDescriptions *bool `json:"short_skill_tool_descriptions,omitempty"`
	// ModelETag is the opaque per-row refresh hint the provider catalog carries
	// (Rust #69310 ModelInfo.model_etag). Only the catalog ETag renews the cache.
	ModelETag string `json:"model_etag,omitempty"`
	// PathlessHostSkills overrides the runtime flag for host skill prompts and reads.
	PathlessHostSkills *bool `json:"pathless_host_skills,omitempty"`
	// SupportsReasoningEffortUpdates mirrors Rust
	// ModelInfo.supports_reasoning_effort_updates (serde default false): whether
	// the model accepts reasoning-effort `configuration_update` items. Missing
	// metadata keeps effort changes on the ordinary request parameter.
	SupportsReasoningEffortUpdates bool              `json:"supports_reasoning_effort_updates"`
	NodeReplAutoReviewRequired     bool              `json:"node_repl_auto_review_required"`
	NodeReplDisabled               bool              `json:"node_repl_disabled"`
	AutoReviewModelOverride        string            `json:"auto_review_model_override"`
	Upgrade                        *ModelInfoUpgrade `json:"upgrade"`
	// AvailabilityNux mirrors Rust ModelInfo.availability_nux (the NUX shown
	// when the model preset becomes accessible to the user).
	AvailabilityNux *ModelAvailabilityNux `json:"availability_nux"`
	// ShellType / ApplyPatchToolType / CompHash / ExperimentalSupportedTools
	// carry the Rust openai_models::ModelInfo wire fields so catalog metadata
	// round-trips identically (L0 model-metadata surface).
	ShellType                  string   `json:"shell_type"`
	ApplyPatchToolType         string   `json:"apply_patch_tool_type"`
	CompHash                   string   `json:"comp_hash"`
	ExperimentalSupportedTools []string `json:"experimental_supported_tools"`
	// Guardian carries the model-owned Guardian coverage policy, mirroring
	// Rust openai_models::ModelInfo.guardian. A nil policy preserves legacy
	// behavior; omitted scopes are disabled. The keys are computer_use, shell,
	// file_changes, mcp, network, and permissions.
	Guardian *GuardianModelPolicy `json:"guardian,omitempty"`
}

// GuardianReviewMode describes how Guardian handles an action when the user
// selects automatic approval, mirroring Rust openai_models::GuardianReviewMode.
type GuardianReviewMode string

const (
	GuardianReviewModeDisabled    GuardianReviewMode = "disabled"
	GuardianReviewModeSynchronous GuardianReviewMode = "synchronous"
	GuardianReviewModeAdaptive    GuardianReviewMode = "adaptive"
	GuardianReviewModeUnknown     GuardianReviewMode = "unknown"
)

// GuardianModelPolicy carries the model-owned Guardian coverage policy by
// scope. Omitted scopes are disabled; unknown modes retain synchronous review.
// Code Mode wrappers have no approval scope; their nested tools follow this
// policy (Rust #45915).
type GuardianModelPolicy struct {
	ComputerUse *GuardianReviewMode `json:"computer_use,omitempty"`
	Shell       *GuardianReviewMode `json:"shell,omitempty"`
	FileChanges *GuardianReviewMode `json:"file_changes,omitempty"`
	MCP         *GuardianReviewMode `json:"mcp,omitempty"`
	Network     *GuardianReviewMode `json:"network,omitempty"`
	Permissions *GuardianReviewMode `json:"permissions,omitempty"`
	// InitialCUACall overrides whether the first computer-use call may skip the
	// synchronous Guardian wait (Rust #41666). Omission keeps the allowance for
	// adaptive computer use.
	InitialCUACall *bool `json:"initial_cua_call,omitempty"`
}

// AllowsInitialCUACall mirrors Rust
// `GuardianModelPolicy::allows_initial_cua_call`: an explicit catalog value
// wins, and an omitted value retains the allowance only while computer use is
// adaptive.
func (p *GuardianModelPolicy) AllowsInitialCUACall() bool {
	if p == nil {
		return false
	}
	if p.InitialCUACall != nil {
		return *p.InitialCUACall
	}
	return p.ComputerUse != nil && *p.ComputerUse == GuardianReviewModeAdaptive
}

// GuardianScope identifies an approval category understood by the model-owned
// Guardian policy, mirroring Rust openai_models::GuardianScope.
type GuardianScope string

const (
	GuardianScopeComputerUse GuardianScope = "computer_use"
	GuardianScopeShell       GuardianScope = "shell"
	GuardianScopeFileChanges GuardianScope = "file_changes"
	GuardianScopeMCP         GuardianScope = "mcp"
	GuardianScopeNetwork     GuardianScope = "network"
	GuardianScopePermissions GuardianScope = "permissions"
	// GuardianScopeNativeTool covers opted-in function calls reviewed before
	// dispatch. It is always synchronous and has no catalog field (Rust #57433).
	GuardianScopeNativeTool GuardianScope = "native_tool"
)

// ReviewMode resolves the model-provided Guardian mode for a scope. An omitted
// scope is disabled, mirroring Rust GuardianModelPolicy::review_mode.
func (p *GuardianModelPolicy) ReviewMode(scope GuardianScope) GuardianReviewMode {
	if p == nil {
		return GuardianReviewModeDisabled
	}
	if scope == GuardianScopeNativeTool {
		// Rust GuardianModelPolicy::review_mode: native tool calls are always
		// reviewed synchronously, independent of the catalog's other scopes.
		return GuardianReviewModeSynchronous
	}
	var mode *GuardianReviewMode
	switch scope {
	case GuardianScopeComputerUse:
		mode = p.ComputerUse
	case GuardianScopeShell:
		mode = p.Shell
	case GuardianScopeFileChanges:
		mode = p.FileChanges
	case GuardianScopeMCP:
		mode = p.MCP
	case GuardianScopeNetwork:
		mode = p.Network
	case GuardianScopePermissions:
		mode = p.Permissions
	}
	if mode == nil {
		return GuardianReviewModeDisabled
	}
	return *mode
}

// GuardianReviewMode returns the model-provided Guardian mode for a scope, or
// nil when the model carries no Guardian policy (legacy behavior).
func (m *ModelInfo) GuardianReviewMode(scope GuardianScope) *GuardianReviewMode {
	if m == nil || m.Guardian == nil {
		return nil
	}
	mode := m.Guardian.ReviewMode(scope)
	return &mode
}

// ComputerUseReviewRequired reports whether computer-use actions require
// Guardian review. A model-owned policy takes precedence over the legacy
// node_repl_auto_review_required metadata bit, mirroring Rust
// ModelInfo::computer_use_review_required.
func (m *ModelInfo) ComputerUseReviewRequired() bool {
	if mode := m.GuardianReviewMode(GuardianScopeComputerUse); mode != nil {
		return *mode != GuardianReviewModeDisabled
	}
	return m != nil && m.NodeReplAutoReviewRequired
}

// AllowsInitialCUACall reports whether the first computer-use call may proceed
// without waiting for Guardian review (Rust ModelInfo's Guardian policy,
// #41666).
func (m *ModelInfo) AllowsInitialCUACall() bool {
	if m == nil {
		return false
	}
	return m.Guardian.AllowsInitialCUACall()
}

// ModelInfoUpgrade carries the replacement model and informational retirement
// time advertised by a model-catalog upgrade entry.
type ModelInfoUpgrade struct {
	Model             string `json:"model"`
	MigrationMarkdown string `json:"migration_markdown"`
	RetirementAt      *int64 `json:"retirement_at,omitempty"`
}

func (u *ModelInfoUpgrade) UnmarshalJSON(data []byte) error {
	var raw struct {
		Model             string          `json:"model"`
		MigrationMarkdown string          `json:"migration_markdown"`
		RetirementAt      json.RawMessage `json:"retirement_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*u = ModelInfoUpgrade{
		Model:             raw.Model,
		MigrationMarkdown: raw.MigrationMarkdown,
		RetirementAt:      optionalRFC3339UnixSeconds(raw.RetirementAt),
	}
	return nil
}

func optionalRFC3339UnixSeconds(raw json.RawMessage) *int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	unix := parsed.Unix()
	return &unix
}

func (m *ModelInfo) UnmarshalJSON(data []byte) error {
	type rawTruncationPolicy struct {
		Mode  string `json:"mode"`
		Limit int64  `json:"limit"`
	}
	var raw struct {
		Slug                              string                `json:"slug"`
		DisplayName                       string                `json:"display_name"`
		Description                       any                   `json:"description"`
		DefaultReasoningLevel             any                   `json:"default_reasoning_level"`
		SupportedReasoningLevels          []json.RawMessage     `json:"supported_reasoning_levels"`
		Visibility                        string                `json:"visibility"`
		SupportedInAPI                    bool                  `json:"supported_in_api"`
		Priority                          int                   `json:"priority"`
		AdditionalSpeedTiers              []string              `json:"additional_speed_tiers"`
		ServiceTiers                      []json.RawMessage     `json:"service_tiers"`
		DefaultServiceTier                any                   `json:"default_service_tier"`
		AvailableAccessPrograms           *ModelAccessPrograms  `json:"available_access_programs"`
		BaseInstructions                  string                `json:"base_instructions"`
		ModelMessages                     *ModelMessages        `json:"model_messages"`
		IncludeSkillsUsageInstructions    bool                  `json:"include_skills_usage_instructions"`
		IncludePluginUsageInstructions    bool                  `json:"include_plugin_usage_instructions"`
		IncludeAppsUsageInstructions      *bool                 `json:"include_apps_usage_instructions"`
		ModelSpecialty                    any                   `json:"model_specialty"`
		SupportsReasoningSummaryParameter *bool                 `json:"supports_reasoning_summary_parameter"`
		SupportsReasoningSummariesLegacy  *bool                 `json:"supports_reasoning_summaries"`
		DefaultReasoningSummary           string                `json:"default_reasoning_summary"`
		SupportVerbosity                  bool                  `json:"support_verbosity"`
		DefaultVerbosity                  any                   `json:"default_verbosity"`
		WebSearchToolType                 string                `json:"web_search_tool_type"`
		TruncationPolicy                  rawTruncationPolicy   `json:"truncation_policy"`
		SupportsParallelToolCalls         bool                  `json:"supports_parallel_tool_calls"`
		ToolMode                          any                   `json:"tool_mode"`
		MultiAgentVersion                 any                   `json:"multi_agent_version"`
		MultiAgentReasoningEffort         *string               `json:"multi_agent_reasoning_effort"`
		MultiAgentToolsInCodeMode         *bool                 `json:"multi_agent_tools_in_code_mode"`
		SupportsImageDetailOriginal       bool                  `json:"supports_image_detail_original"`
		ContextWindow                     int64                 `json:"context_window"`
		MaxContextWindow                  int64                 `json:"max_context_window"`
		AutoCompactTokenLimit             int64                 `json:"auto_compact_token_limit"`
		EffectiveContextWindowPercent     int                   `json:"effective_context_window_percent"`
		InputModalities                   []string              `json:"input_modalities"`
		SupportsSearchTool                bool                  `json:"supports_search_tool"`
		DeferEnvironmentContext           bool                  `json:"defer_environment_context"`
		SupportsExperimentalContext       bool                  `json:"supports_experimental_context"`
		UseResponsesLite                  bool                  `json:"use_responses_lite"`
		CodeModeAllToolsSchema            *bool                 `json:"code_mode_all_tools_schema"`
		CompressSkillPaths                *bool                 `json:"compress_skill_paths"`
		DeferSkillTools                   *bool                 `json:"defer_skill_tools"`
		ShortSkillToolDescriptions        *bool                 `json:"short_skill_tool_descriptions"`
		PathlessHostSkills                *bool                 `json:"pathless_host_skills"`
		SupportsReasoningEffortUpdates    bool                  `json:"supports_reasoning_effort_updates"`
		NodeReplAutoReviewRequired        bool                  `json:"node_repl_auto_review_required"`
		NodeReplDisabled                  bool                  `json:"node_repl_disabled"`
		AutoReviewModelOverride           any                   `json:"auto_review_model_override"`
		Upgrade                           *ModelInfoUpgrade     `json:"upgrade"`
		AvailabilityNux                   *ModelAvailabilityNux `json:"availability_nux"`
		ShellType                         string                `json:"shell_type"`
		ApplyPatchToolType                string                `json:"apply_patch_tool_type"`
		CompHash                          string                `json:"comp_hash"`
		ExperimentalSupportedTools        []string              `json:"experimental_supported_tools"`
		Guardian                          *GuardianModelPolicy  `json:"guardian"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	serviceTierDefinitions := serviceTierDefinitionsFromJSON(raw.ServiceTiers)
	*m = ModelInfo{
		Slug:                           raw.Slug,
		DisplayName:                    raw.DisplayName,
		Description:                    stringFromJSONValue(raw.Description),
		DefaultReasoningLevel:          stringFromJSONValue(raw.DefaultReasoningLevel),
		SupportedReasoningLevels:       reasoningLevelsFromJSON(raw.SupportedReasoningLevels),
		Visibility:                     raw.Visibility,
		SupportedInAPI:                 raw.SupportedInAPI,
		Priority:                       raw.Priority,
		AdditionalSpeedTiers:           cloneStrings(raw.AdditionalSpeedTiers),
		ServiceTiers:                   serviceTierIDs(serviceTierDefinitions),
		ServiceTierDefinitions:         serviceTierDefinitions,
		DefaultServiceTier:             stringFromJSONValue(raw.DefaultServiceTier),
		AvailableAccessPrograms:        raw.AvailableAccessPrograms,
		BaseInstructions:               raw.BaseInstructions,
		ModelMessages:                  raw.ModelMessages,
		IncludeSkillsUsageInstructions: raw.IncludeSkillsUsageInstructions,
		IncludePluginUsageInstructions: raw.IncludePluginUsageInstructions,
		IncludeAppsUsageInstructions:   defaultTrueBool(raw.IncludeAppsUsageInstructions),
		ModelSpecialty:                 stringFromJSONValue(raw.ModelSpecialty),
		SupportsReasoningSummaries:     reasoningSummariesSupport(raw.SupportsReasoningSummaryParameter, raw.SupportsReasoningSummariesLegacy),
		DefaultReasoningSummary:        raw.DefaultReasoningSummary,
		SupportVerbosity:               raw.SupportVerbosity,
		DefaultVerbosity:               stringFromJSONValue(raw.DefaultVerbosity),
		WebSearchToolType:              raw.WebSearchToolType,
		TruncationPolicy:               TruncationPolicy(raw.TruncationPolicy),
		SupportsParallelToolCalls:      raw.SupportsParallelToolCalls,
		ToolMode:                       knownToolMode(stringFromJSONValue(raw.ToolMode)),
		MultiAgentVersion:              knownMultiAgentVersion(stringFromJSONValue(raw.MultiAgentVersion)),
		MultiAgentReasoningEffort:      raw.MultiAgentReasoningEffort,
		MultiAgentToolsInCodeMode:      raw.MultiAgentToolsInCodeMode,
		SupportsImageDetailOriginal:    raw.SupportsImageDetailOriginal,
		ContextWindow:                  raw.ContextWindow,
		MaxContextWindow:               raw.MaxContextWindow,
		AutoCompactTokenLimit:          raw.AutoCompactTokenLimit,
		EffectiveContextWindowPercent:  raw.EffectiveContextWindowPercent,
		InputModalities:                cloneStrings(raw.InputModalities),
		SupportsSearchTool:             raw.SupportsSearchTool,
		DeferEnvironmentContext:        raw.DeferEnvironmentContext,
		SupportsExperimentalContext:    raw.SupportsExperimentalContext,
		UseResponsesLite:               raw.UseResponsesLite,
		CodeModeAllToolsSchema:         raw.CodeModeAllToolsSchema,
		CompressSkillPaths:             raw.CompressSkillPaths,
		DeferSkillTools:                raw.DeferSkillTools,
		ShortSkillToolDescriptions:     raw.ShortSkillToolDescriptions,
		PathlessHostSkills:             raw.PathlessHostSkills,
		SupportsReasoningEffortUpdates: raw.SupportsReasoningEffortUpdates,
		NodeReplAutoReviewRequired:     raw.NodeReplAutoReviewRequired,
		NodeReplDisabled:               raw.NodeReplDisabled,
		AutoReviewModelOverride:        stringFromJSONValue(raw.AutoReviewModelOverride),
		Upgrade:                        raw.Upgrade,
		AvailabilityNux:                raw.AvailabilityNux,
		ShellType:                      raw.ShellType,
		ApplyPatchToolType:             raw.ApplyPatchToolType,
		CompHash:                       raw.CompHash,
		ExperimentalSupportedTools:     cloneStrings(raw.ExperimentalSupportedTools),
		Guardian:                       raw.Guardian,
	}
	if m.BaseInstructions == "" {
		m.BaseInstructions = BaseInstructions
	}
	if m.EffectiveContextWindowPercent == 0 {
		m.EffectiveContextWindowPercent = 95
	}
	if len(m.InputModalities) == 0 {
		m.InputModalities = []string{"text", "image"}
	}
	return nil
}

type ModelsResponse struct {
	Models []ModelInfo `json:"models"`
}

type ModelPreset struct {
	Model                    string
	Name                     string
	Description              string
	IsDefault                bool
	Priority                 int
	Visibility               string
	DefaultReasoningLevel    string
	SupportedReasoningLevels []string
	MultiAgentVersion        string
	ServiceTiers             []string
	// ServiceTierDefinitions carries the catalog's tier display metadata so the
	// TUI can name and describe each slash command from the catalog instead of
	// the raw ID (Rust #50472).
	ServiceTierDefinitions []ModelServiceTier
	// DefaultServiceTier is the catalog's implicit tier for the model (Rust
	// ModelPreset.default_service_tier).
	DefaultServiceTier string
	// AvailableAccessPrograms is the model's catalog-advertised cyber program
	// list (Rust ModelInfo.available_access_programs), used by the TUI to choose
	// standard vs Daybreak per turn.
	AvailableAccessPrograms *ModelAccessPrograms
}

type ModelsManagerConfig struct {
	ModelContextWindow         int64
	ModelAutoCompactTokenLimit int64
	ToolOutputTokenLimit       int64
	// BaseInstructions mirrors Rust's `Option<String>`: a present-but-empty
	// override is distinct from an absent one (Rust's
	// `explicit_empty_base_instructions_stay_empty_with_personality_none`).
	BaseInstructions *string
	// Personality is the resolved personality selection (if any). Rust #44946
	// only uses it to honor an explicit `personality = "none"` opt-out by
	// stripping the baked personality section.
	Personality                     string
	ModelSupportsReasoningSummaries *bool
	ModelCatalog                    *ModelsResponse
}

// ModelOrigin mirror's Rust codex_models_manager::ModelOrigin (#57770): where an
// effective catalog entry came from. A bundled entry does not establish that a
// custom gateway offers that model.
type ModelOrigin string

const (
	// ModelOriginBundled is a model that ships with the binary.
	ModelOriginBundled ModelOrigin = "bundled"
	// ModelOriginProvider is a model the provider's catalog advertised.
	ModelOriginProvider ModelOrigin = "provider"
	// ModelOriginExplicitConfig is a model the configuration supplied.
	ModelOriginExplicitConfig ModelOrigin = "explicit_config"
	// ModelOriginSynthetic is generic metadata synthesized because no catalog
	// entry matched the requested slug (Rust #58361 ModelOrigin::Synthetic).
	ModelOriginSynthetic ModelOrigin = "synthetic"
)

// CatalogModel pairs model metadata with the source of that metadata, captured
// from one catalog snapshot (Rust CatalogModel).
type CatalogModel struct {
	Model  ModelInfo
	Origin ModelOrigin
}

type RefreshStrategy string

const (
	// RefreshInMemory mirrors Rust RefreshStrategy::InMemory (#57789): use the
	// current in-memory catalog, loading no disk cache and never fetching.
	RefreshInMemory         RefreshStrategy = "in_memory"
	RefreshOnline           RefreshStrategy = "online"
	RefreshOffline          RefreshStrategy = "offline"
	RefreshOnlineIfUncached RefreshStrategy = "online_if_uncached"
)

type ModelsManager interface {
	// NeedsInitialization reports whether a catalog fetch must be scheduled,
	// without waiting on the catalog lock or credentials (Rust #62627
	// ModelsManager::needs_initialization). Static catalogs need no work.
	NeedsInitialization() bool
	ListModels(strategy RefreshStrategy) []ModelPreset
	RawModelCatalog(strategy RefreshStrategy) ModelsResponse
	// ModelCatalogWithOrigins mirrors Rust model_catalog_with_origins: the
	// effective catalog with each entry's source (#57770).
	ModelCatalogWithOrigins(strategy RefreshStrategy) []CatalogModel
	GetRemoteModels() []ModelInfo
	GetDefaultModel(model string, allowProviderModelFallback bool, strategy RefreshStrategy) string
	GetModelInfo(model string, config *ModelsManagerConfig) ModelInfo
	// GetCatalogModel resolves metadata together with its local catalog origin
	// (Rust #58361). Origin survives config overrides and runtime snapshots,
	// unlike the serialized model metadata it accompanies.
	GetCatalogModel(model string, config *ModelsManagerConfig) CatalogModel
	// RefreshIfNewETag mirrors Rust ModelsManager::refresh_if_new_etag (#69310):
	// a full catalog hint renews the cache TTL on a match, while a per-model
	// hint only refreshes the catalog when that exact provider row is missing
	// its ETag or advertises a different one.
	RefreshIfNewETag(hint ModelsETagHint)
	// RefreshAfterAuthChange is Rust ModelsManager::refresh_after_auth_change
	// (#46508): a best-effort catalog refresh when the in-memory catalog belongs
	// to different credentials. Static catalogs need no refresh.
	RefreshAfterAuthChange()
	// ModelListUpdates exposes the wake channel for model/list/changed
	// watchers (Rust #70606 ModelsManager::model_list_updates). A nil channel
	// means the catalog never signals list changes; watchers still react to
	// provider or configuration changes.
	ModelListUpdates() <-chan bool
	// CatalogIdentity is the opaque provider/auth identity the running catalog
	// belongs to (Rust's endpoint client identity, #46508); an empty identity
	// cannot be compared to credentials.
	CatalogIdentity() string
}

type StaticModelsManager struct {
	remoteModels []ModelInfo
	origin       ModelOrigin
}

// NewBundledModelsManager builds a models manager over the process-wide
// bundled catalog. The shared entries are never mutated: lookups copy the
// resolved model before applying request overrides (Rust #62525 borrows the
// shared catalog for fallback lookups).
func NewBundledModelsManager() *StaticModelsManager {
	if catalog, err := loadBundledModelsResponse(); err == nil && len(catalog.Models) > 0 {
		return NewStaticModelsManager(catalog)
	}
	if catalog, ok := sharedEmbeddedModelsCatalog(); ok {
		return &StaticModelsManager{remoteModels: catalog.Models, origin: ModelOriginBundled}
	}
	return NewStaticModelsManager(fallbackBundledModelsResponse())
}

// NewStaticModelsManager builds a catalog whose entries are bundled models.
func NewStaticModelsManager(modelCatalog ModelsResponse) *StaticModelsManager {
	return NewStaticModelsManagerWithOrigin(modelCatalog, ModelOriginBundled)
}

// NewStaticModelsManagerWithOrigin builds a catalog whose entries all carry the
// supplied source (Rust StaticModelsManager::new's `origin`).
func NewStaticModelsManagerWithOrigin(modelCatalog ModelsResponse, origin ModelOrigin) *StaticModelsManager {
	if origin == "" {
		origin = ModelOriginBundled
	}
	return &StaticModelsManager{remoteModels: cloneModelInfos(modelCatalog.Models), origin: origin}
}

func (m *StaticModelsManager) ModelCatalogWithOrigins(_ RefreshStrategy) []CatalogModel {
	models := m.GetRemoteModels()
	catalog := make([]CatalogModel, 0, len(models))
	for _, info := range models {
		catalog = append(catalog, CatalogModel{Model: info, Origin: m.origin})
	}
	return catalog
}

func (m *StaticModelsManager) NeedsInitialization() bool {
	return false
}

func (m *StaticModelsManager) ListModels(strategy RefreshStrategy) []ModelPreset {
	return BuildAvailableModels(m.RawModelCatalog(strategy).Models)
}

func (m *StaticModelsManager) RawModelCatalog(_ RefreshStrategy) ModelsResponse {
	return ModelsResponse{Models: m.GetRemoteModels()}
}

func (m *StaticModelsManager) GetRemoteModels() []ModelInfo {
	return cloneModelInfos(m.remoteModels)
}

func (m *StaticModelsManager) GetDefaultModel(model string, allowProviderModelFallback bool, strategy RefreshStrategy) string {
	availableModels := m.ListModels(strategy)
	if allowProviderModelFallback {
		if requestedModelIsAvailable(model, availableModels) {
			return model
		}
		return defaultModelFromAvailable(availableModels)
	}
	if model != "" {
		return model
	}
	return defaultModelFromAvailable(availableModels)
}

func (m *StaticModelsManager) GetModelInfo(model string, config *ModelsManagerConfig) ModelInfo {
	return m.GetCatalogModel(model, config).Model
}

func (m *StaticModelsManager) GetCatalogModel(model string, config *ModelsManagerConfig) CatalogModel {
	// ConstructCatalogModelFromCandidates copies only the model it resolves,
	// so the catalog can be read without cloning every entry (Rust #62525).
	return ConstructCatalogModelFromCandidates(model, m.remoteModels, m.origin, config)
}

func (m *StaticModelsManager) RefreshIfNewETag(_ ModelsETagHint) {}

// RefreshAfterAuthChange is a no-op: a static catalog belongs to no credentials.
func (m *StaticModelsManager) RefreshAfterAuthChange() {}

// CatalogIdentity is empty: a static catalog belongs to no credentials.
func (m *StaticModelsManager) CatalogIdentity() string { return "" }

// ModelListUpdates is nil: a static catalog has no refresh stream, so list
// watchers keep watching only for provider changes (Rust #70606).
func (m *StaticModelsManager) ModelListUpdates() <-chan bool { return nil }

func BundledModelsResponse() ModelsResponse {
	if catalog, err := loadBundledModelsResponse(); err == nil && len(catalog.Models) > 0 {
		return catalog
	}
	if catalog, ok := sharedEmbeddedModelsCatalog(); ok {
		// Callers own this snapshot and may apply request overrides to it, so
		// hand out a copy of the shared parse (Rust #62525).
		return cloneModelsResponse(catalog)
	}
	return fallbackBundledModelsResponse()
}

// BundledModelsCatalogJSON returns the raw bundled catalog, the bytes Rust's
// `debug models` prints for `bundled_models_response()`.
func BundledModelsCatalogJSON() []byte {
	return bundledModelsCatalogJSON
}

// embeddedModelsCatalog parses the catalog compiled into the binary exactly
// once. Its contents are fixed for the process lifetime (Rust #62525
// LazyLock BUNDLED_CATALOG).
var embeddedModelsCatalog = sync.OnceValues(loadEmbeddedModelsResponse)

// sharedEmbeddedModelsCatalog returns the process-wide bundled catalog. The
// result must be treated as read-only.
func sharedEmbeddedModelsCatalog() (ModelsResponse, bool) {
	catalog, err := embeddedModelsCatalog()
	if err != nil || len(catalog.Models) == 0 {
		return ModelsResponse{}, false
	}
	return catalog, true
}

// loadEmbeddedModelsResponse parses the catalog compiled into the binary.
func loadEmbeddedModelsResponse() (ModelsResponse, error) {
	var catalog ModelsResponse
	if err := json.Unmarshal(bundledModelsCatalogJSON, &catalog); err != nil {
		return ModelsResponse{}, err
	}
	return catalog, nil
}

// cloneModelsResponse copies a catalog so a caller can own and mutate it
// without touching the shared parse.
func cloneModelsResponse(in ModelsResponse) ModelsResponse {
	return ModelsResponse{Models: cloneModelInfos(in.Models)}
}

// LoadModelsResponseFromFile mirrors Rust's load_catalog_json for the
// model_catalog_json config: the file must parse as a ModelsResponse and
// contain at least one model.
func LoadModelsResponseFromFile(path string) (ModelsResponse, error) {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return ModelsResponse{}, err
	}
	var catalog ModelsResponse
	if err := json.Unmarshal(data, &catalog); err != nil {
		return ModelsResponse{}, fmt.Errorf("failed to parse model_catalog_json path %q as JSON: %w", strings.TrimSpace(path), err)
	}
	if len(catalog.Models) == 0 {
		return ModelsResponse{}, fmt.Errorf("model_catalog_json path %q must contain at least one model", strings.TrimSpace(path))
	}
	return catalog, nil
}

// ModelsCatalogFromConfigValues mirrors Rust's model_catalog_json config: an
// optional path to a JSON model catalog applied at config read time. Invalid
// or empty catalogs fall back to the bundled catalog (Rust surfaces a config
// load error instead; callers that prefer strictness can use
// LoadModelsResponseFromFile directly).
func ModelsCatalogFromConfigValues(values map[string]any) *ModelsResponse {
	if values == nil {
		return nil
	}
	raw, ok := values["model_catalog_json"]
	if !ok {
		return nil
	}
	path := strings.TrimSpace(fmt.Sprint(raw))
	if path == "" {
		return nil
	}
	catalog, err := LoadModelsResponseFromFile(path)
	if err != nil || len(catalog.Models) == 0 {
		return nil
	}
	return &catalog
}

func fallbackBundledModelsResponse() ModelsResponse {
	response := ModelsResponse{
		Models: []ModelInfo{
			{
				Slug: "gpt-6.3-astra", DisplayName: "GPT-6.3-Astra", Description: "Our most capable and intuitive model.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 1, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra", persistentReasoningEffort},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image", "audio"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6.2-sol", DisplayName: "GPT-6.2-Sol", Description: "Fast, go-to model for coding and everyday work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 2, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 500000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6.2-astra", DisplayName: "GPT-6.2-Astra", Description: "Previous generation model for complex coding and professional work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 3, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6-astra", DisplayName: "GPT-6-Astra", Description: "Previous generation model for complex coding and professional work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 6, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6.1-sol", DisplayName: "GPT-6.1-Sol", Description: "Previous generation model for coding and everyday work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 5, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 500000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", Description: "Efficient model that excels at visual understanding and computer use.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 4, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none", SupportsReasoningEffortUpdates: true,
				ContextWindow: 500000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6-sol", DisplayName: "GPT-6-Sol", Description: "Legacy model for coding and everyday work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 7, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "medium",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none",
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-6-luna", DisplayName: "GPT-6-Luna", Description: "Fast and affordable model for easier tasks.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 8, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "medium",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none",
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-5.6-sol", DisplayName: "GPT-5.6-Sol", Description: "Legacy model for coding and everyday work.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 9, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "low",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none",
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-5.6-terra", DisplayName: "GPT-5.6-Terra", Description: "Legacy balanced model for agentic coding.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 10, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v2", DefaultReasoningLevel: "medium",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none",
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug: "gpt-5.6-luna", DisplayName: "GPT-5.6-Luna", Description: "Legacy fast model for simpler tasks.",
				Visibility: VisibilityList, SupportedInAPI: true, Priority: 11, BaseInstructions: BaseInstructions,
				ToolMode: ToolModeCodeModeOnly, MultiAgentVersion: "v1", DefaultReasoningLevel: "medium",
				SupportedReasoningLevels: []string{"low", "medium", "high", "xhigh", "max"},
				ServiceTiers:             []string{"priority"},
				SupportVerbosity:         true, DefaultVerbosity: "low", WebSearchToolType: "text_and_image",
				TruncationPolicy: TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000}, SupportsImageDetailOriginal: true,
				UseResponsesLite: true, DefaultReasoningSummary: "none",
				ContextWindow: 272000, MaxContextWindow: 872000, EffectiveContextWindowPercent: 95,
				InputModalities: []string{"text", "image"}, SupportsParallelToolCalls: true,
			},
			{
				Slug:                           "gpt-5.5",
				DisplayName:                    "GPT-5.5",
				Description:                    "Legacy coding model.",
				Visibility:                     VisibilityList,
				SupportedInAPI:                 true,
				Priority:                       13,
				ServiceTiers:                   []string{"priority"},
				BaseInstructions:               BaseInstructions,
				IncludeSkillsUsageInstructions: true,
				DefaultReasoningLevel:          "medium",
				SupportedReasoningLevels:       []string{"low", "medium", "high", "xhigh"},
				TruncationPolicy:               TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000},
				ContextWindow:                  272000,
				MaxContextWindow:               272000,
				EffectiveContextWindowPercent:  95,
				InputModalities:                []string{"text", "image"},
				SupportsParallelToolCalls:      true,
			},
			{
				Slug:                          "codex-auto-review",
				DisplayName:                   "Codex Auto Review",
				Description:                   "Automatic approval review model for Codex.",
				Visibility:                    VisibilityHide,
				SupportedInAPI:                true,
				Priority:                      43,
				BaseInstructions:              BaseInstructions,
				DefaultReasoningLevel:         "medium",
				SupportedReasoningLevels:      []string{"low", "medium", "high", "xhigh"},
				TruncationPolicy:              TruncationPolicy{Mode: TruncationModeTokens, Limit: 10000},
				ToolMode:                      ToolModeCodeModeOnly,
				MultiAgentVersion:             "v1",
				UseResponsesLite:              true,
				ContextWindow:                 272000,
				MaxContextWindow:              872000,
				EffectiveContextWindowPercent: 95,
				InputModalities:               []string{"text", "image"},
				SupportsParallelToolCalls:     true,
			},
		},
	}
	// The fallback catalog below is the offline mirror of the bundled
	// models-manager/models.json catalog (Rust include_str!s that file into the
	// bundled models and parses it via serde), but the literals below bypass
	// ModelInfo.UnmarshalJSON, where Rust's two
	// `#[serde(default = "default_true")]` booleans are reproduced
	// (catalog.go:712/714). Stamp the catalog's values on so the same field
	// cannot read false here and true on the models.json path.
	applyBundledCatalogBooleans(&response)
	// Rust #47397 moves the bundled GPT-6, GPT-5.6, GPT-5.5 and auto-review
	// catalog entries from `unified_exec` to `shell_command`; the offline
	// fallback mirrors the bundled catalog so both paths report the same
	// shell type.
	for index := range response.Models {
		if bundledShellCommandSlugs[response.Models[index].Slug] {
			response.Models[index].ShellType = "shell_command"
		}
	}
	// Every bundled Codex model advertises the freeform apply_patch tool, as in
	// Rust models-manager/models.json. The fallback catalog is also used when
	// that JSON is not installed, so it must preserve the model-owned tool
	// surface (Rust #56284 catalog-dependent tool declarations).
	for index := range response.Models {
		if strings.TrimSpace(response.Models[index].ApplyPatchToolType) == "" {
			response.Models[index].ApplyPatchToolType = "freeform"
		}
	}
	return response
}

// bundledShellCommandSlugs are the bundled catalog entries Rust #47397 moved to
// the `shell_command` shell type.
var bundledShellCommandSlugs = map[string]bool{
	"gpt-6-astra":       true,
	"gpt-6-sol":         true,
	"gpt-6-luna":        true,
	"gpt-5.6-sol":       true,
	"gpt-5.6-terra":     true,
	"gpt-5.6-luna":      true,
	"gpt-5.5":           true,
	"codex-auto-review": true,
}

// applyBundledCatalogBooleans fills the two serde-default-true booleans
// (codex-rs/protocol/src/openai_models.rs:438/441) of the hand-written fallback
// catalog with the values codex-rs/models-manager/models.json @ b17c74cfd5
// carries: supports_reasoning_summary_parameter is true for every bundled
// entry, while include_apps_usage_instructions is on only for the 5.6 family
// and gpt-5.5. Slugs that catalog no longer lists (including retired saved
// selections such as gpt-5.2 or gpt-5.4-mini, Rust #44250) keep Rust's
// model_info_from_slug descriptor, i.e. reasoning summaries on and no apps
// guidance (openai_models.rs:1072-1075).
func applyBundledCatalogBooleans(response *ModelsResponse) {
	appsUsageInstructions := map[string]bool{
		"gpt-5.6-sol":   true,
		"gpt-5.6-terra": true,
		"gpt-5.6-luna":  true,
		"gpt-5.5":       true,
	}
	for i := range response.Models {
		model := &response.Models[i]
		model.SupportsReasoningSummaries = true
		model.IncludeAppsUsageInstructions = appsUsageInstructions[model.Slug]
	}
}

func AmazonBedrockModelCatalog() ModelsResponse {
	// Rust #42619: the Bedrock catalog preserves each bundled OpenAI model's
	// metadata while overriding the Bedrock slug, display name, priority, and
	// (for the GPT-5 generation) the context windows. GPT-5.6/Astra keep the
	// bundled long-context metadata.
	bundled := BundledModelsResponse()
	return normalizeBundledBedrockCatalog(ModelsResponse{
		Models: []ModelInfo{
			// Rust #67276: GPT-6.3 Astra leads the Bedrock Mantle catalog and is
			// the default (priority 0), demoting every earlier entry by one.
			// #62106 supplied GPT-6.2 Sol/Astra, #49339 GPT-6.1 Sol and #47347
			// the older GPT-6 Sol/Luna entries.
			bedrockModel(bundled, "gpt-6.3-astra", AmazonBedrockGPT63AstraModelID, "GPT-6.3 Astra", 0),
			bedrockModel(bundled, "gpt-6.2-sol", AmazonBedrockGPT62SolModelID, "GPT-6.2 Sol", 1),
			bedrockModel(bundled, "gpt-6.2-astra", AmazonBedrockGPT62AstraModelID, "GPT-6.2 Astra", 2),
			bedrockModel(bundled, "gpt-6.1-terra", AmazonBedrockGPT61TerraModelID, "GPT-6.1 Terra", 3),
			bedrockModel(bundled, "gpt-6.1-sol", AmazonBedrockGPT61SolModelID, "GPT-6.1 Sol", 4),
			bedrockModel(bundled, "gpt-6-astra", AmazonBedrockGPT6AstraModelID, "GPT-6-Astra", 5),
			bedrockModel(bundled, "gpt-6-sol", AmazonBedrockGPT6SolModelID, "GPT-6 Sol", 6),
			bedrockModel(bundled, "gpt-6-luna", AmazonBedrockGPT6LunaModelID, "GPT-6 Luna", 7),
			bedrockModel(bundled, "gpt-5.6-sol", AmazonBedrockGPT56SolModelID, "GPT-5.6 Sol", 8),
			bedrockModel(bundled, "gpt-5.6-terra", AmazonBedrockGPT56TerraModelID, "GPT-5.6 Terra", 9),
			bedrockModel(bundled, "gpt-5.6-luna", AmazonBedrockGPT56LunaModelID, "GPT-5.6 Luna", 10),
			gpt5BedrockModel(bundled, "gpt-5.5", AmazonBedrockGPT55ModelID, "GPT-5.5", 11),
		},
	}, bedrockEndpointMantle)
}

// AmazonBedrockRuntimeModelCatalog mirrors Rust #38470's
// amazon_bedrock/runtime_catalog.rs::static_runtime_model_catalog: the Bedrock
// Runtime endpoint owns a catalog of cross-region variants instead of the
// Mantle slugs. Every supported base model is repeated as a `global.` and a
// `us.` variant, all global variants lead the catalog (Rust #38617), and the
// variants disable the web search tool the Runtime endpoint cannot host.
func AmazonBedrockRuntimeModelCatalog() ModelsResponse {
	base := make([]ModelInfo, 0, len(bedrockRuntimeBaseSlugs))
	for _, model := range AmazonBedrockModelCatalog().Models {
		if bedrockRuntimeBaseSlugs[model.Slug] {
			base = append(base, model)
		}
	}
	models := make([]ModelInfo, 0, len(base)*len(bedrockRuntimeRoutingVariants))
	for routingPriority, routingVariant := range bedrockRuntimeRoutingVariants {
		for _, model := range base {
			variant := model
			variant.Slug = routingVariant.slugPrefix + model.Slug
			variant.DisplayName = fmt.Sprintf("%s (%s)", model.DisplayName, routingVariant.label)
			// Rust #38617 keeps the base-model order inside each routing group
			// and puts every global model before the US cross-region models.
			variant.Priority = routingPriority*len(base) + model.Priority
			// Rust static_runtime_model_catalog clears the search tool on every
			// Runtime variant and leaves the review-model override alone.
			variant.SupportsSearchTool = false
			models = append(models, variant)
		}
	}
	return normalizeBundledBedrockCatalog(ModelsResponse{Models: models}, bedrockEndpointRuntime)
}

// AmazonBedrockCatalogForProviderID resolves the static Bedrock catalog that
// belongs to a bundled Bedrock provider id, mirroring Rust
// AmazonBedrockModelProvider::default_model_catalog
// (codex-rs/model-provider/src/amazon_bedrock/mod.rs, #38470): the Mantle
// provider keeps the shared catalog while `amazon-bedrock-runtime` gets its own
// cross-region catalog. Any other id resolves to the Mantle catalog so a caller
// can pick a catalog with a single expression.
func AmazonBedrockCatalogForProviderID(providerID string) ModelsResponse {
	if strings.TrimSpace(providerID) == AmazonBedrockRuntimeProviderID {
		return AmazonBedrockRuntimeModelCatalog()
	}
	return AmazonBedrockModelCatalog()
}

// AmazonBedrockGovCloudModelCatalog mirrors Rust's `static_gov_model_catalog`
// (codex-rs/model-provider/src/amazon_bedrock/catalog.rs, #47657, later
// trimmed to two entries by #47932): a GovCloud Mantle front door publishes
// only the GPT-5.6 Terra and Luna entries, so Terra (priority 5) stays that
// endpoint's default. The retained entries keep the shared catalog's order and
// Mantle normalization.
func AmazonBedrockGovCloudModelCatalog() ModelsResponse {
	catalog := AmazonBedrockModelCatalog()
	models := make([]ModelInfo, 0, 2)
	for _, model := range catalog.Models {
		if model.Slug == AmazonBedrockGPT56TerraModelID || model.Slug == AmazonBedrockGPT56LunaModelID {
			models = append(models, model)
		}
	}
	catalog.Models = models
	return catalog
}

// bedrockRuntimeRoutingVariants mirrors Rust ROUTING_VARIANTS
// (amazon_bedrock/runtime_catalog.rs, #38470) in order: the `global.` variants
// come first and carry the routing label appended to each display name.
var bedrockRuntimeRoutingVariants = []struct {
	slugPrefix string
	label      string
}{
	{bedrockRuntimeGlobalSlugPrefix, "Global"},
	{bedrockRuntimeUSSlugPrefix, "US cross-region"},
}

const (
	// bedrockRuntimeGlobalSlugPrefix / bedrockRuntimeUSSlugPrefix are the
	// cross-region slug prefixes Rust applies in runtime_catalog.rs (#38470).
	bedrockRuntimeGlobalSlugPrefix = "global."
	bedrockRuntimeUSSlugPrefix     = "us."
)

// bedrockRuntimeBaseSlugs mirrors the slug filter in Rust
// static_runtime_model_catalog: every Bedrock catalog entry except GPT-5.5 has
// a Bedrock Runtime variant.
var bedrockRuntimeBaseSlugs = map[string]bool{
	AmazonBedrockGPT63AstraModelID: true,
	AmazonBedrockGPT62SolModelID:   true,
	AmazonBedrockGPT62AstraModelID: true,
	AmazonBedrockGPT61SolModelID:   true,
	AmazonBedrockGPT61TerraModelID: true,
	AmazonBedrockGPT6AstraModelID:  true,
	AmazonBedrockGPT6SolModelID:    true,
	AmazonBedrockGPT6LunaModelID:   true,
	AmazonBedrockGPT56SolModelID:   true,
	AmazonBedrockGPT56TerraModelID: true,
	AmazonBedrockGPT56LunaModelID:  true,
}

// bedrockUltrafastServiceTierID is the service tier Rust #50472 advertises for
// the Bedrock GPT-6 Astra entry.
const bedrockUltrafastServiceTierID = "ultrafast"

// removePersistentReasoningEffort ports Rust's `remove_persistent_effort`
// (#67276): Bedrock and Vertex lack the `disabled` reasoning effort Persistent
// relies on, so the level is dropped along with a Persistent default.
func removePersistentReasoningEffort(model *ModelInfo) {
	if model == nil {
		return
	}
	model.SupportedReasoningLevels = removeStringValue(model.SupportedReasoningLevels, persistentReasoningEffort)
	if model.DefaultReasoningLevel == persistentReasoningEffort {
		model.DefaultReasoningLevel = ""
	}
}

// persistentReasoningEffort is the catalog effort value Rust's
// ReasoningEffort::Persistent serializes to.
const persistentReasoningEffort = "persistent"

// bedrockGPT63AstraSlug reports whether slug names GPT-6.3 Astra, either by its
// bundled name or by one of the Bedrock spellings a configured catalog can use
// (Rust #67276 keeps all four in the audio-stripping match).
func bedrockGPT63AstraSlug(slug string) bool {
	switch slug {
	case "gpt-6.3-astra",
		AmazonBedrockGPT63AstraModelID,
		bedrockRuntimeGlobalSlugPrefix + AmazonBedrockGPT63AstraModelID,
		bedrockRuntimeUSSlugPrefix + AmazonBedrockGPT63AstraModelID:
		return true
	}
	return false
}

// removeStringValue returns values without every occurrence of target.
func removeStringValue(values []string, target string) []string {
	if len(values) == 0 {
		return values
	}
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if value != target {
			kept = append(kept, value)
		}
	}
	return kept
}

// bedrockEndpoint mirrors Rust BedrockEndpoint
// (codex-rs/model-provider/src/amazon_bedrock/mod.rs, #38470): the Mantle
// endpoint and the regional Bedrock Runtime endpoint share one provider
// implementation but own distinct static catalogs and tier metadata.
type bedrockEndpoint int

const (
	bedrockEndpointMantle bedrockEndpoint = iota
	bedrockEndpointRuntime
)

// normalizeBundledBedrockCatalog mirrors Rust #50472's
// normalize_bundled_bedrock_catalog for the bundled catalog: the bundled
// defaults must not inherit OpenAI-only speed/service tiers or opt into a
// premium default, except that the GPT-6 Astra and GPT-6.1 Sol entries advertise
// the `ultrafast` tier. Rust advertises it for the Mantle slugs and for the
// Runtime endpoint's `global.` / `us.` Astra and Sol 6.1 variants (#50472,
// #51794).
func normalizeBundledBedrockCatalog(catalog ModelsResponse, endpoint bedrockEndpoint) ModelsResponse {
	for i := range catalog.Models {
		model := &catalog.Models[i]
		model.AdditionalSpeedTiers = nil
		model.ServiceTiers = nil
		model.ServiceTierDefinitions = nil
		model.DefaultServiceTier = ""
		advertisesUltrafast := (endpoint == bedrockEndpointMantle &&
			(model.Slug == AmazonBedrockGPT62AstraModelID || model.Slug == AmazonBedrockGPT6AstraModelID || model.Slug == AmazonBedrockGPT61SolModelID)) ||
			(endpoint == bedrockEndpointRuntime &&
				(model.Slug == bedrockRuntimeGlobalSlugPrefix+AmazonBedrockGPT62AstraModelID ||
					model.Slug == bedrockRuntimeUSSlugPrefix+AmazonBedrockGPT62AstraModelID ||
					model.Slug == bedrockRuntimeGlobalSlugPrefix+AmazonBedrockGPT6AstraModelID ||
					model.Slug == bedrockRuntimeUSSlugPrefix+AmazonBedrockGPT6AstraModelID ||
					model.Slug == bedrockRuntimeGlobalSlugPrefix+AmazonBedrockGPT61SolModelID ||
					model.Slug == bedrockRuntimeUSSlugPrefix+AmazonBedrockGPT61SolModelID))
		if advertisesUltrafast {
			model.ServiceTiers = []string{bedrockUltrafastServiceTierID}
			model.ServiceTierDefinitions = []ModelServiceTier{bedrockUltrafastServiceTierDefinition}
		}
	}
	return normalizeBedrockCatalog(catalog)
}

// normalizeBedrockCatalog mirrors Rust #50472's normalize_bedrock_catalog: a
// caller-supplied (custom) catalog owns its speed-tier, service-tier,
// default-tier and multi-agent definitions, so only the wire compatibility
// fields are normalized here (Amazon Bedrock rejects the multimodal search
// content types). Rust #49345 (8ffd91e42a) stopped forcing multi-agent V1 in
// this normalizer: the catalog's own `multi_agent_version` is preserved so a
// model that declares V2 (or Disabled, or nothing) keeps it.
func normalizeBedrockCatalog(catalog ModelsResponse) ModelsResponse {
	for i := range catalog.Models {
		model := &catalog.Models[i]
		// Rust #67276: Bedrock has no `disabled` reasoning effort, so Persistent
		// is not offered, and GPT-6.3 Astra launches with text and image only.
		removePersistentReasoningEffort(model)
		if bedrockGPT63AstraSlug(model.Slug) {
			model.InputModalities = removeStringValue(model.InputModalities, "audio")
		}
		model.WebSearchToolType = "text"
	}
	return catalog
}

// bedrockModel builds a GPT-5.6/Astra Bedrock entry from its bundled OpenAI
// model, keeping the bundled context windows and clearing tool-selection
// metadata Bedrock does not use (Rust bedrock_model).
func bedrockModel(bundled ModelsResponse, openAISlug string, bedrockSlug string, displayName string, priority int) ModelInfo {
	model := bundledModelBySlug(bundled, openAISlug)
	model.Slug = bedrockSlug
	model.DisplayName = displayName
	model.Priority = priority
	model.Visibility = VisibilityList
	model.AvailabilityNux = nil
	model.Upgrade = nil
	model.UseResponsesLite = false
	model.ToolMode = ""
	// Rust #39102: the GPT-5.6/Astra Bedrock variants allow context-window
	// overrides up to 872,000 tokens.
	model.MaxContextWindow = 872000
	// Rust #49345 (8ffd91e42a) stopped stripping the Ultra reasoning level
	// here, so the Astra advanced-reasoning picker offers Ultra on Bedrock.
	return model
}

// gpt5BedrockModel builds a GPT-5/5.4 Bedrock entry from its bundled OpenAI
// model, pinning the shared 272,000-token Bedrock context window (Rust
// gpt_5_bedrock_model).
func gpt5BedrockModel(bundled ModelsResponse, openAISlug string, bedrockSlug string, displayName string, priority int) ModelInfo {
	model := bundledModelBySlug(bundled, openAISlug)
	model.Slug = bedrockSlug
	model.DisplayName = displayName
	model.Priority = priority
	model.ContextWindow = 272000
	model.MaxContextWindow = 272000
	model.Visibility = VisibilityList
	model.AvailabilityNux = nil
	model.Upgrade = nil
	return model
}

func bundledModelBySlug(bundled ModelsResponse, slug string) ModelInfo {
	for _, model := range bundled.Models {
		if model.Slug == slug {
			return cloneModelInfo(model)
		}
	}
	// The code fallback catalog may predate a bundled slug; keep the Bedrock
	// catalog usable with the shared Bedrock window.
	return ModelInfo{
		Slug:                          slug,
		DisplayName:                   slug,
		SupportedInAPI:                true,
		Visibility:                    VisibilityList,
		ContextWindow:                 272000,
		MaxContextWindow:              272000,
		EffectiveContextWindowPercent: 95,
		InputModalities:               []string{"text"},
	}
}

func WithDefaultOnlyServiceTier(catalog ModelsResponse) ModelsResponse {
	models := cloneModelInfos(catalog.Models)
	for i := range models {
		models[i].AdditionalSpeedTiers = nil
		models[i].ServiceTiers = nil
		models[i].ServiceTierDefinitions = nil
		models[i].DefaultServiceTier = ""
	}
	return ModelsResponse{Models: models}
}

func BuildAvailableModels(remoteModels []ModelInfo) []ModelPreset {
	models := cloneModelInfos(remoteModels)
	sort.SliceStable(models, func(i, j int) bool {
		return models[i].Priority < models[j].Priority
	})
	presets := make([]ModelPreset, 0, len(models))
	for _, model := range models {
		if !modelVisibleInCatalog(model.Visibility) || !model.SupportedInAPI {
			continue
		}
		presets = append(presets, ModelPreset{
			Model:                    model.Slug,
			Name:                     model.DisplayName,
			Description:              model.Description,
			Priority:                 model.Priority,
			Visibility:               model.Visibility,
			DefaultReasoningLevel:    model.DefaultReasoningLevel,
			SupportedReasoningLevels: cloneStrings(model.SupportedReasoningLevels),
			MultiAgentVersion:        model.MultiAgentVersion,
			ServiceTiers:             cloneStrings(model.ServiceTiers),
			ServiceTierDefinitions:   ServiceTierDefinitionsFor(&model),
			DefaultServiceTier:       model.DefaultServiceTier,
			AvailableAccessPrograms:  cloneModelAccessPrograms(model.AvailableAccessPrograms),
		})
	}
	if len(presets) > 0 {
		markDefaultPresetByVisibility(presets)
	}
	return presets
}

func loadBundledModelsResponse() (ModelsResponse, error) {
	for _, path := range bundledModelCatalogPaths() {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var catalog ModelsResponse
		if err := json.Unmarshal(data, &catalog); err != nil {
			return ModelsResponse{}, err
		}
		if len(catalog.Models) > 0 {
			return catalog, nil
		}
	}
	return ModelsResponse{}, os.ErrNotExist
}

func bundledModelCatalogPaths() []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		clean := filepath.Clean(path)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	add(os.Getenv("CODEX_GO_MODELS_JSON"))
	add(filepath.Join("models-manager", "models.json"))
	// Development checkout layout: keep the Go TUI in sync with the sibling
	// Rust catalog when both repositories are present.
	add(filepath.Join("..", "git", "codex", "codex-rs", "models-manager", "models.json"))
	add(filepath.Join("..", "codex-main", "codex-rs", "models-manager", "models.json"))
	if _, file, _, ok := runtime.Caller(0); ok {
		dir := filepath.Dir(file)
		for current := dir; current != ""; current = filepath.Dir(current) {
			add(filepath.Join(current, "models-manager", "models.json"))
			add(filepath.Join(current, "..", "codex-main", "codex-rs", "models-manager", "models.json"))
			next := filepath.Dir(current)
			if next == current {
				break
			}
		}
	}
	return out
}

func stringFromJSONValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

// defaultTrueBool returns the explicit value or true when absent, mirroring
// Rust's `#[serde(default = "default_true")]` for include_apps_usage_instructions.
func defaultTrueBool(value *bool) bool {
	if value == nil {
		return true
	}
	return *value
}

// reasoningSummariesSupport resolves the model's reasoning-summary support,
// mirroring Rust ModelInfo.supports_reasoning_summary_parameter with
// #[serde(default = "default_true")]: the Rust wire name wins, the legacy Go
// name is a parse-time alias, and an absent field defaults to true.
func reasoningSummariesSupport(primary, legacy *bool) bool {
	if primary != nil {
		return *primary
	}
	if legacy != nil {
		return *legacy
	}
	return true
}

func knownMultiAgentVersion(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "disabled", "v1", "v2", "v3":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}

func knownToolMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case ToolModeDirect, ToolModeCodeMode, ToolModeCodeModeOnly:
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}

// ResolveToolMode mirrors Rust's requested_tool_mode in
// codex-rs/core/src/tools/mod.rs: an explicit model tool_mode wins; an unset
// tool_mode falls back to the code_mode_only/code_mode feature flags, and
// defaults to direct mode when neither is enabled. Custom providers (for
// example DeepSeek) that reject the code-mode exec freeform tool therefore get
// a direct tool surface unless code mode is explicitly requested.
func ResolveToolMode(modelToolMode string, featureSettings map[string]bool) string {
	if mode := knownToolMode(modelToolMode); mode != "" {
		return mode
	}
	switch {
	case features.Enabled(featureSettings, "code_mode_only"):
		return ToolModeCodeModeOnly
	case features.Enabled(featureSettings, "code_mode"):
		return ToolModeCodeMode
	default:
		return ToolModeDirect
	}
}

func reasoningLevelsFromJSON(values []json.RawMessage) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		var level string
		if err := json.Unmarshal(value, &level); err == nil {
			level = strings.TrimSpace(level)
		}
		if level == "" {
			var object map[string]any
			if err := json.Unmarshal(value, &object); err == nil {
				level = stringFromJSONValue(object["effort"])
			}
		}
		if level != "" {
			out = append(out, level)
		}
	}
	return out
}

// serviceTierDefinitionsFromJSON parses Rust's service_tiers array, which
// accepts either bare IDs (legacy catalogs) or {id,name,description} objects
// (#50472 keeps a custom catalog's tier metadata). Entries without an ID are
// dropped, matching Rust's ModelServiceTier deserialization.
func serviceTierDefinitionsFromJSON(values []json.RawMessage) []ModelServiceTier {
	out := make([]ModelServiceTier, 0, len(values))
	for _, value := range values {
		var tier ModelServiceTier
		var id string
		if err := json.Unmarshal(value, &id); err == nil {
			tier.ID = strings.TrimSpace(id)
		}
		if tier.ID == "" {
			var object struct {
				ID          any `json:"id"`
				Name        any `json:"name"`
				Description any `json:"description"`
			}
			if err := json.Unmarshal(value, &object); err == nil {
				tier = ModelServiceTier{
					ID:          stringFromJSONValue(object.ID),
					Name:        stringFromJSONValue(object.Name),
					Description: stringFromJSONValue(object.Description),
				}
			}
		}
		if strings.TrimSpace(tier.ID) == "" {
			continue
		}
		out = append(out, tier)
	}
	return out
}

func serviceTierIDs(definitions []ModelServiceTier) []string {
	out := make([]string, 0, len(definitions))
	for _, tier := range definitions {
		if id := strings.TrimSpace(tier.ID); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// bundledServiceTierDefinitions carries the display metadata the bundled
// models-manager/models.json catalog gives each tier it advertises. The offline
// fallback catalog builds its entries as literals, so it has to stamp these on
// (Rust #50472 exposes them through model/list and the TUI slash commands).
var bundledServiceTierDefinitions = map[string]ModelServiceTier{
	"priority": {
		ID:          "priority",
		Name:        "Fast",
		Description: "2x speed, increased usage",
	},
}

// bedrockUltrafastServiceTierDefinition mirrors Rust
// amazon_bedrock/catalog.rs normalize_bundled_bedrock_catalog (#50472).
var bedrockUltrafastServiceTierDefinition = ModelServiceTier{
	ID:          bedrockUltrafastServiceTierID,
	Name:        "Ultrafast",
	Description: "The fastest available responses for latency-sensitive work.",
}

// ServiceTierDefinitionsFor returns the display metadata for a model's
// advertised service tiers in catalog order. Definitions the catalog supplied
// win; IDs without one fall back to the bundled metadata, then to the ID itself
// (Rust ModelInfo.service_tiers).
func ServiceTierDefinitionsFor(info *ModelInfo) []ModelServiceTier {
	if info == nil {
		return nil
	}
	known := make(map[string]ModelServiceTier, len(info.ServiceTierDefinitions))
	for _, tier := range info.ServiceTierDefinitions {
		if id := strings.TrimSpace(tier.ID); id != "" {
			known[id] = tier
		}
	}
	if len(info.ServiceTiers) == 0 {
		return cloneModelServiceTiers(info.ServiceTierDefinitions)
	}
	out := make([]ModelServiceTier, 0, len(info.ServiceTiers))
	for _, id := range info.ServiceTiers {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if tier, ok := known[id]; ok {
			out = append(out, tier)
			continue
		}
		if tier, ok := bundledServiceTierDefinitions[id]; ok {
			out = append(out, tier)
			continue
		}
		out = append(out, ModelServiceTier{ID: id, Name: id, Description: id})
	}
	return out
}

func cloneModelServiceTiers(tiers []ModelServiceTier) []ModelServiceTier {
	if tiers == nil {
		return nil
	}
	return append([]ModelServiceTier(nil), tiers...)
}

func modelVisibleInCatalog(visibility string) bool {
	visibility = strings.TrimSpace(strings.ToLower(visibility))
	return visibility == VisibilityVisible || visibility == VisibilityList || visibility == VisibilityHide
}

func modelVisibleInPicker(visibility string) bool {
	visibility = strings.TrimSpace(strings.ToLower(visibility))
	return visibility == VisibilityVisible || visibility == VisibilityList
}

func markDefaultPresetByVisibility(presets []ModelPreset) {
	for i := range presets {
		presets[i].IsDefault = false
	}
	for i := range presets {
		if modelVisibleInPicker(presets[i].Visibility) {
			presets[i].IsDefault = true
			return
		}
	}
	if len(presets) > 0 {
		presets[0].IsDefault = true
	}
}

func modelHiddenFromPicker(visibility string) bool {
	return !modelVisibleInPicker(visibility)
}

func ModelInfoFromSlug(slug string) ModelInfo {
	return ModelInfo{
		Slug:        slug,
		DisplayName: slug,
		// Rust model_info_from_slug: unified exec, no skills usage
		// instructions, reasoning summaries supported by default.
		ShellType:                      "unified_exec",
		Visibility:                     VisibilityNone,
		SupportedInAPI:                 true,
		Priority:                       99,
		BaseInstructions:               BaseInstructions,
		ModelMessages:                  localModelMessages(),
		IncludeSkillsUsageInstructions: false,
		IncludeAppsUsageInstructions:   false,
		SupportsReasoningSummaries:     true,
		DefaultReasoningSummary:        "auto",
		WebSearchToolType:              "text",
		TruncationPolicy:               TruncationPolicy{Mode: TruncationModeBytes, Limit: 10000},
		ContextWindow:                  272000,
		MaxContextWindow:               272000,
		EffectiveContextWindowPercent:  95,
		InputModalities:                []string{"text", "image"},
		UsedFallbackModelMetadata:      true,
	}
}

func SupportsServiceTier(info *ModelInfo, serviceTier string) bool {
	if info == nil {
		return false
	}
	serviceTier = strings.TrimSpace(serviceTier)
	if serviceTier == "" {
		return false
	}
	for _, tier := range info.ServiceTiers {
		if tier == serviceTier {
			return true
		}
	}
	return false
}

func ServiceTierForRequest(info *ModelInfo, serviceTier string) string {
	serviceTier = normalizeServiceTierRequestValue(serviceTier)
	if serviceTier == "" || serviceTier == ServiceTierDefaultRequestValue {
		return ""
	}
	if !SupportsServiceTier(info, serviceTier) {
		return ""
	}
	return serviceTier
}

// ServiceTierForSelectedRequest resolves a selected thread service tier the way
// Rust get_service_tier does (#55923): flex is always preserved, while other
// tiers require catalog support. Provider-specific request filtering still
// happens later in the model client.
func ServiceTierForSelectedRequest(info *ModelInfo, serviceTier string) string {
	serviceTier = normalizeServiceTierRequestValue(serviceTier)
	if serviceTier == "" || serviceTier == ServiceTierDefaultRequestValue {
		return ""
	}
	if serviceTier == ServiceTierFlexRequestValue {
		return serviceTier
	}
	if !SupportsServiceTier(info, serviceTier) {
		return ""
	}
	return serviceTier
}

// ServiceTierForConfiguredRequest mirrors Rust `get_service_tier`
// (#46230/#51253): a configured `flex` tier is preserved even when its policy is
// disabled or the model catalog does not list it, while every other tier
// requires the policy that owns it (Fast mode for ordinary tiers, Ultra Fast
// mode for `ultrafast`) and catalog support.
func ServiceTierForConfiguredRequest(info *ModelInfo, serviceTier string, featureSettings map[string]bool) string {
	value := normalizeServiceTierRequestValue(serviceTier)
	if value == "" {
		return ""
	}
	if value == ServiceTierFlexRequestValue {
		return value
	}
	if !features.ServiceTierEnabled(featureSettings, value) {
		return ""
	}
	return ServiceTierForRequest(info, value)
}

// IsFlexServiceTier reports whether a configured tier resolves to flex, which
// Rust #46230 preserves without fast mode or catalog support.
func IsFlexServiceTier(serviceTier string) bool {
	return normalizeServiceTierRequestValue(serviceTier) == ServiceTierFlexRequestValue
}

// NormalizeServiceTierRequestValue applies the wire-level aliases Rust uses
// when it stores a selected tier (for example "fast" becomes "priority").
func NormalizeServiceTierRequestValue(serviceTier string) string {
	return normalizeServiceTierRequestValue(serviceTier)
}

func normalizeServiceTierRequestValue(serviceTier string) string {
	serviceTier = strings.TrimSpace(serviceTier)
	if serviceTier == "fast" {
		return "priority"
	}
	return serviceTier
}

func WithConfigOverrides(model ModelInfo, config *ModelsManagerConfig) ModelInfo {
	if config == nil {
		return model
	}
	if config.ModelSupportsReasoningSummaries != nil && *config.ModelSupportsReasoningSummaries {
		model.SupportsReasoningSummaries = true
	}
	if config.ModelContextWindow > 0 {
		if model.MaxContextWindow > 0 && config.ModelContextWindow > model.MaxContextWindow {
			model.ContextWindow = model.MaxContextWindow
		} else {
			model.ContextWindow = config.ModelContextWindow
		}
	}
	if config.ModelAutoCompactTokenLimit > 0 {
		model.AutoCompactTokenLimit = config.ModelAutoCompactTokenLimit
	}
	if config.ToolOutputTokenLimit > 0 {
		if model.TruncationPolicy.Mode == TruncationModeTokens {
			model.TruncationPolicy.Limit = config.ToolOutputTokenLimit
		} else {
			model.TruncationPolicy.Mode = TruncationModeBytes
			model.TruncationPolicy.Limit = approxBytesForTokens(config.ToolOutputTokenLimit)
		}
	}
	if config.BaseInstructions != nil {
		model.BaseInstructions = *config.BaseInstructions
		setInstructionsTemplate(&model, *config.BaseInstructions)
	} else if strings.TrimSpace(config.Personality) == "none" &&
		model.ModelMessages != nil && strings.TrimSpace(model.ModelMessages.InstructionsTemplate) != "" {
		// Rust #44946/#45809: an explicit `personality = "none"` opt-out strips
		// the baked personality section from the model's literal template, and
		// the behavior is no longer gated by the retired personality feature
		// flag.
		model.ModelMessages.InstructionsTemplate = stripPersonalitySection(model.ModelMessages.InstructionsTemplate)
	}
	return model
}

// setInstructionsTemplate mirrors Rust's model_messages.instructions_template
// override: the template becomes the sole instruction source while the
// remaining message fields (approvals, collaboration modes, token budget, ...)
// are preserved (Rust df72fdb415; legacy personality variables no longer exist,
// Rust #51223).
func setInstructionsTemplate(model *ModelInfo, template string) {
	if model == nil || model.ModelMessages == nil {
		if model == nil {
			return
		}
		model.ModelMessages = &ModelMessages{}
	}
	messages := model.ModelMessages
	messages.InstructionsTemplate = template
	// Rust #38619: a base-instructions override replaces the message set, so
	// catalog-provided multi-agent role/mode messages are cleared too.
	messages.MultiAgent = nil
	// Rust #41072: the override also drops the catalog-provided confirmation-
	// policy documents (with_config_overrides sets confirmation_policies: None).
	messages.ConfirmationPolicies = nil
}

func ConstructModelInfoFromCandidates(model string, candidates []ModelInfo, config *ModelsManagerConfig) ModelInfo {
	return ConstructCatalogModelFromCandidates(model, candidates, ModelOriginBundled, config).Model
}

// ConstructCatalogModelFromCandidates resolves metadata and keeps the catalog
// origin it was found in (Rust #58361 construct_model_info_from_candidates).
// A slug with no catalog entry resolves to synthetic metadata.
func ConstructCatalogModelFromCandidates(model string, candidates []ModelInfo, origin ModelOrigin, config *ModelsManagerConfig) CatalogModel {
	remote, ok := findModelByLongestPrefix(model, candidates)
	if !ok {
		remote, ok = findModelByNamespacedSuffix(model, candidates)
	}
	var info ModelInfo
	if origin == "" {
		origin = ModelOriginBundled
	}
	if ok {
		// The candidate may belong to a shared catalog, so copy it before the
		// slug and request overrides rewrite it (Rust #62525).
		info = cloneModelInfo(remote)
		info.Slug = model
		info.UsedFallbackModelMetadata = false
	} else {
		info = ModelInfoFromSlug(model)
		origin = ModelOriginSynthetic
	}
	return CatalogModel{Model: WithConfigOverrides(info, config), Origin: origin}
}

// ConstructModelInfoFromExactCandidate resolves metadata only for an exact
// catalog slug. Explicit provider catalogs are authoritative (Rust #49135), so
// prefix and namespaced-suffix fallback would invent metadata from an
// unrelated model.
func ConstructModelInfoFromExactCandidate(model string, candidates []ModelInfo, config *ModelsManagerConfig) ModelInfo {
	return ConstructCatalogModelFromExactCandidate(model, candidates, ModelOriginBundled, config).Model
}

// ConstructCatalogModelFromExactCandidate is ConstructCatalogModelFromCandidates
// restricted to an exact catalog slug (Rust #49135), preserving the catalog
// origin together with the resolved metadata.
func ConstructCatalogModelFromExactCandidate(model string, candidates []ModelInfo, origin ModelOrigin, config *ModelsManagerConfig) CatalogModel {
	var info ModelInfo
	found := false
	if origin == "" {
		origin = ModelOriginBundled
	}
	for _, candidate := range candidates {
		if candidate.Slug == model {
			info = candidate
			found = true
			break
		}
	}
	if found {
		info.UsedFallbackModelMetadata = false
	} else {
		info = ModelInfoFromSlug(model)
		origin = ModelOriginSynthetic
	}
	return CatalogModel{Model: WithConfigOverrides(info, config), Origin: origin}
}

func mergeModelInfos(base []ModelInfo, updates []ModelInfo) []ModelInfo {
	out := cloneModelInfos(base)
	for _, update := range updates {
		replaced := false
		for i := range out {
			if out[i].Slug == update.Slug {
				out[i] = cloneModelInfo(update)
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, cloneModelInfo(update))
		}
	}
	return out
}

func defaultModelFromAvailable(available []ModelPreset) string {
	for _, model := range available {
		if model.IsDefault {
			return model.Model
		}
	}
	if len(available) == 0 {
		return ""
	}
	return available[0].Model
}

func requestedModelIsAvailable(requestedModel string, availableModels []ModelPreset) bool {
	if requestedModel == "" {
		return false
	}
	for _, model := range availableModels {
		if model.Model == requestedModel {
			return true
		}
	}
	return false
}

func findModelByLongestPrefix(model string, candidates []ModelInfo) (ModelInfo, bool) {
	var best ModelInfo
	found := false
	for _, candidate := range candidates {
		if !strings.HasPrefix(model, candidate.Slug) {
			continue
		}
		if !found || len(candidate.Slug) > len(best.Slug) {
			best = candidate
			found = true
		}
	}
	return best, found
}

func findModelByNamespacedSuffix(model string, candidates []ModelInfo) (ModelInfo, bool) {
	namespace, suffix, ok := strings.Cut(model, "/")
	if !ok || namespace == "" || strings.Contains(suffix, "/") {
		return ModelInfo{}, false
	}
	for _, r := range namespace {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '_' && r != '-' {
			return ModelInfo{}, false
		}
	}
	return findModelByLongestPrefix(suffix, candidates)
}

// localModelMessages mirrors Rust #44946: fallback model metadata uses the
// standard literal prompt with no personality template.
func localModelMessages() *ModelMessages {
	return &ModelMessages{InstructionsTemplate: BaseInstructions}
}

func cloneModelInfos(in []ModelInfo) []ModelInfo {
	out := make([]ModelInfo, len(in))
	copy(out, in)
	for i := range out {
		out[i] = cloneModelInfo(out[i])
	}
	return out
}

func cloneModelInfo(in ModelInfo) ModelInfo {
	out := in
	out.SupportedReasoningLevels = cloneStrings(out.SupportedReasoningLevels)
	out.AdditionalSpeedTiers = cloneStrings(out.AdditionalSpeedTiers)
	out.ServiceTiers = cloneStrings(out.ServiceTiers)
	out.ServiceTierDefinitions = cloneModelServiceTiers(out.ServiceTierDefinitions)
	out.InputModalities = cloneStrings(out.InputModalities)
	if out.ModelMessages != nil {
		messages := *out.ModelMessages
		if messages.CollaborationModes != nil {
			collaborationModes := *messages.CollaborationModes
			collaborationModes.Default = cloneStringPointer(collaborationModes.Default)
			collaborationModes.Plan = cloneStringPointer(collaborationModes.Plan)
			messages.CollaborationModes = &collaborationModes
		}
		if messages.TokenBudget != nil {
			tokenBudget := *messages.TokenBudget
			messages.TokenBudget = &tokenBudget
		}
		if messages.AutoReview != nil {
			autoReview := *messages.AutoReview
			autoReview.Policy = cloneStringPointer(autoReview.Policy)
			autoReview.PolicyTemplate = cloneStringPointer(autoReview.PolicyTemplate)
			autoReview.NodeReplPolicy = cloneStringPointer(autoReview.NodeReplPolicy)
			autoReview.RejectionInstructions = cloneStringPointer(autoReview.RejectionInstructions)
			autoReview.TimeoutInstructions = cloneStringPointer(autoReview.TimeoutInstructions)
			messages.AutoReview = &autoReview
		}
		if messages.Tools != nil {
			tools := *messages.Tools
			tools.SendUserMessageAsync = cloneToolMessage(tools.SendUserMessageAsync)
			tools.SendMessageToUserAsync = cloneToolMessage(tools.SendMessageToUserAsync)
			tools.IndirectDescriptionPrefixes = cloneIndirectDescriptionPrefixes(tools.IndirectDescriptionPrefixes)
			if tools.IncrementalTools != nil {
				incremental := *tools.IncrementalTools
				incremental.ToolUpdateHint = cloneStringPointer(incremental.ToolUpdateHint)
				incremental.RemovedToolsHeader = cloneStringPointer(incremental.RemovedToolsHeader)
				incremental.RemovedNamespacesHeader = cloneStringPointer(incremental.RemovedNamespacesHeader)
				incremental.AddedDirectToolNamespacesHeader = cloneStringPointer(incremental.AddedDirectToolNamespacesHeader)
				incremental.RemovedDirectToolNamespacesHeader = cloneStringPointer(incremental.RemovedDirectToolNamespacesHeader)
				incremental.NamespaceInstructionsPrefix = cloneStringPointer(incremental.NamespaceInstructionsPrefix)
				incremental.NamespaceInstructionsCleared = cloneStringPointer(incremental.NamespaceInstructionsCleared)
				incremental.ExecToolsUpdateHint = cloneStringPointer(incremental.ExecToolsUpdateHint)
				incremental.ExecToolsRemovedHeader = cloneStringPointer(incremental.ExecToolsRemovedHeader)
				tools.IncrementalTools = &incremental
			}
			tools.FunctionsNamespaceFunctionsDescriptionPrefixes = cloneStringMap(tools.FunctionsNamespaceFunctionsDescriptionPrefixes)
			tools.MultiAgent = cloneMultiAgentToolMessages(tools.MultiAgent)
			tools.McpResources = cloneMcpResourceToolMessages(tools.McpResources)
			tools.CodeMode = cloneCodeModeToolMessages(tools.CodeMode)
			tools.History = cloneHistoryToolMessages(tools.History)
			tools.Notes = cloneNotesToolMessages(tools.Notes)
			tools.ContextManagement = cloneContextManagementToolMessages(tools.ContextManagement)
			messages.Tools = &tools
		}
		out.ModelMessages = &messages
	}
	out.Upgrade = cloneModelInfoUpgrade(out.Upgrade)
	return out
}

func cloneToolMessage(in *ToolMessage) *ToolMessage {
	if in == nil {
		return nil
	}
	out := *in
	out.Description = cloneStringPointer(in.Description)
	out.Parameters = cloneStringPointer(in.Parameters)
	return &out
}

func cloneHistoryToolMessages(in *HistoryToolMessages) *HistoryToolMessages {
	if in == nil {
		return nil
	}
	return &HistoryToolMessages{
		NamespaceDescription: cloneStringPointer(in.NamespaceDescription),
		ListWindows:          cloneToolMessage(in.ListWindows),
		ListItems:            cloneToolMessage(in.ListItems),
		ReadItem:             cloneToolMessage(in.ReadItem),
		SearchContents:       cloneToolMessage(in.SearchContents),
	}
}

func cloneNotesToolMessages(in *NotesToolMessages) *NotesToolMessages {
	if in == nil {
		return nil
	}
	return &NotesToolMessages{
		NamespaceDescription: cloneStringPointer(in.NamespaceDescription),
		ListFilesByPrefix:    cloneToolMessage(in.ListFilesByPrefix),
		ReadFile:             cloneToolMessage(in.ReadFile),
		SearchContents:       cloneToolMessage(in.SearchContents),
		AppendToFile:         cloneToolMessage(in.AppendToFile),
		WriteFile:            cloneToolMessage(in.WriteFile),
	}
}

func cloneContextManagementToolMessages(in *ContextManagementToolMessages) *ContextManagementToolMessages {
	if in == nil {
		return nil
	}
	return &ContextManagementToolMessages{
		NewContext:          cloneToolMessage(in.NewContext),
		GetContextRemaining: cloneToolMessage(in.GetContextRemaining),
	}
}

func cloneCodeModeToolMessages(in *CodeModeToolMessages) *CodeModeToolMessages {
	if in == nil {
		return nil
	}
	return &CodeModeToolMessages{
		Exec:                        cloneCodeModeToolMessage(in.Exec),
		Wait:                        cloneCodeModeToolMessage(in.Wait),
		DeferredNestedToolsGuidance: cloneStringPointer(in.DeferredNestedToolsGuidance),
		McpTypescriptPreamble:       cloneStringPointer(in.McpTypescriptPreamble),
	}
}

func cloneCodeModeToolMessage(in *tool.CodeModeToolMessage) *tool.CodeModeToolMessage {
	if in == nil {
		return nil
	}
	out := *in
	out.Description = cloneStringPointer(in.Description)
	out.Parameters = cloneStringPointer(in.Parameters)
	return &out
}

func cloneIndirectDescriptionPrefixes(in *IndirectDescriptionPrefixes) *IndirectDescriptionPrefixes {
	if in == nil {
		return nil
	}
	return &IndirectDescriptionPrefixes{
		Namespaces:            cloneStringMap(in.Namespaces),
		BuiltinToolNamespaces: cloneStringMap(in.BuiltinToolNamespaces),
		MCPServers:            cloneStringMap(in.MCPServers),
	}
}

func cloneMultiAgentToolMessages(in *MultiAgentToolMessages) *MultiAgentToolMessages {
	if in == nil {
		return nil
	}
	return &MultiAgentToolMessages{
		SpawnAgent:     cloneToolMessage(in.SpawnAgent),
		SendMessage:    cloneToolMessage(in.SendMessage),
		FollowupTask:   cloneToolMessage(in.FollowupTask),
		WaitAgent:      cloneToolMessage(in.WaitAgent),
		InterruptAgent: cloneToolMessage(in.InterruptAgent),
		ListAgents:     cloneToolMessage(in.ListAgents),
		CreateChannel:  cloneToolMessage(in.CreateChannel),
		GetChannels:    cloneToolMessage(in.GetChannels),
		ListThreads:    cloneToolMessage(in.ListThreads),
		SearchPosts:    cloneToolMessage(in.SearchPosts),
		ReadThread:     cloneToolMessage(in.ReadThread),
		ReadPost:       cloneToolMessage(in.ReadPost),
		Subscribe:      cloneToolMessage(in.Subscribe),
		Unsubscribe:    cloneToolMessage(in.Unsubscribe),
		Post:           cloneToolMessage(in.Post),
	}
}

func cloneMcpResourceToolMessages(in *McpResourceToolMessages) *McpResourceToolMessages {
	if in == nil {
		return nil
	}
	return &McpResourceToolMessages{
		ListMCPResources:         cloneToolMessage(in.ListMCPResources),
		ListMCPResourceTemplates: cloneToolMessage(in.ListMCPResourceTemplates),
		ReadMCPResource:          cloneToolMessage(in.ReadMCPResource),
	}
}

func cloneModelInfoUpgrade(in *ModelInfoUpgrade) *ModelInfoUpgrade {
	if in == nil {
		return nil
	}
	out := *in
	if in.RetirementAt != nil {
		value := *in.RetirementAt
		out.RetirementAt = &value
	}
	return &out
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func approxBytesForTokens(tokens int64) int64 {
	if tokens <= 0 {
		return 0
	}
	return tokens * 4
}
