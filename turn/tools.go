package turn

import (
	"context"
	"fmt"
	"strings"
	"time"

	"codex_go/agent"
	"codex_go/agentboard"
	"codex_go/apps"
	"codex_go/codemode"
	"codex_go/compact"
	"codex_go/execserver"
	featureflags "codex_go/features"
	"codex_go/jsonschema"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/plugin"
	"codex_go/sandbox"
	"codex_go/skillprovider"
	"codex_go/tool"
)

type ToolRegistryOptions struct {
	PlanStore                      *tool.PlanStore
	ContextStatus                  func() compact.TokenStatus
	UserInputResponder             tool.UserInputResponder
	RequestUserInputAvailableModes []string
	// UserInputCallIDResponder takes precedence over UserInputResponder and
	// receives the calling tool's ID (Rust #57207).
	UserInputCallIDResponder tool.UserInputCallIDResponder
	// VerifiedAnswerRecorder receives the accepted request_user_input answers
	// (Rust request_user_input.rs's retained verified-answer capture).
	VerifiedAnswerRecorder tool.VerifiedAnswerRecorder
	DynamicToolCaller      DynamicToolCaller
	ClockProvider          tool.ClockProvider
	EnvironmentWaiter      tool.EnvironmentWaiter
	SelectedEnvironmentIDs []string
	// ReadyEnvironmentIDs is the exact usable subset of SelectedEnvironmentIDs.
	// A non-nil empty slice means the host resolved readiness and nothing is
	// usable; nil keeps the legacy count-only behavior.
	ReadyEnvironmentIDs          []string
	TruthfulEnvironmentStatus    bool
	EnvironmentFailures          map[string]string
	WaitForEnvironmentToolConfig *tool.WaitForEnvironmentToolConfig
	// EnvironmentFileSystems resolves the selected environment's filesystem for
	// the environment-backed handlers (apply_patch / view_image /
	// request_permissions, Rust #20647 `78421face0`). Nil keeps every handler on
	// the host process filesystem.
	EnvironmentFileSystems tool.EnvironmentFileSystemProvider

	Shell        *tool.ShellExecutorOptions
	ApplyPatch   *tool.ApplyPatchExecutorOptions
	UnifiedExec  *tool.UnifiedExecManager
	CodexVersion string

	MCPService    *mcp.MCPService
	MCPTools      []mcp.RuntimeToolInfo
	MCPConnectors []mcp.RuntimeConnector
	MCPExposure   tool.Exposure
	// SafeImageDecoder mirrors the safe_image_decoder feature: MCP image content
	// is validated through the reviewed sanitizer.
	SafeImageDecoder bool
	// AppsConfigValues is the effective `[apps]` config section, used for the
	// per-connector tool-exposure omissions Rust reads from the config layer
	// stack in its tool spec plan (#46035). Nil disables connector omissions.
	AppsConfigValues map[string]any
	// PluginsConfigValues is the effective `[plugins]` config section. Rust #66308
	// gates an encrypted MCP tool on an allowlisted connector whose plugin is
	// enabled, so the exposure policy needs the same policy snapshot the plugin
	// activation checks use. Nil means no plugin is explicitly enabled.
	PluginsConfigValues map[string]any
	// MCPTurnMetadata supplies the turn-metadata document every MCP tool call
	// reports in `_meta` (Rust build_mcp_tool_call_request_meta). Nil omits the
	// entry; the callback runs per call so live turn state is current.
	MCPTurnMetadata func() map[string]any
	// MCPAppsProductSKU is the turn's configured `apps_mcp_product_sku`; only
	// REPL-backed MCP calls report it (Rust #60697).
	MCPAppsProductSKU string
	// MCPTurnRootTurnID supplies the issuing turn's root turn id for host-owned
	// Apps calls (Rust #51421). Nil omits the field.
	MCPTurnRootTurnID func() string
	// MCPAgentMetadataRecipient is the host-selected plugin registration that
	// receives private agent attribution in MCP `_meta` (Rust #58378). Nil omits
	// both keys.
	MCPAgentMetadataRecipient *mcp.AgentMCPMetadataRecipient
	// MCPToolRequestMetaHook is the host-scoped private metadata hook for one
	// server/tool registration. Nil disables the hook.
	MCPToolRequestMetaHook *mcp.MCPToolRequestMetaHook
	// MCPSearch carries the issuing step's Search MCP admission and metadata
	// policy. Nil preserves the ordinary MCP path.
	MCPSearch *mcp.SearchMCPOptions
	// MCPWorkBudgetCheck rechecks the shared rollout budget immediately before
	// the MCP request is handed to the server (Rust #61578). A denial is
	// reported to the model as an aborted call; nil disables the check.
	MCPWorkBudgetCheck func() error
	// MCPDirectAppsToolStartObserver reports a direct, host-owned Apps call that
	// passed admission for the turn's pending milestone watch (Rust #65560).
	// Nil disables the report.
	MCPDirectAppsToolStartObserver func(callID string, resourceURI string)
	// MCPCyberAccessProgram supplies the issuing turn's explicit Cyber program
	// for a matching agent registration (Rust turn_context.cyber_access_program).
	MCPCyberAccessProgram func() string
	// MCPToolApproval enables Rust's custom-MCP-server tool approval policy
	// (mcp_tool_call.rs maybe_request_mcp_tool_approval). Nil leaves the gate
	// off, which mirrors a runtime without a client to ask.
	MCPToolApproval *mcp.ToolApprovalOptions
	// MCPAuthElicitation enables the Codex Apps connector URL elicitation flow
	// for this turn (Rust maybe_request_codex_apps_auth_elicitation); the caller
	// gates it on the auth_elicitation feature and the approval policy.
	MCPAuthElicitation *mcp.AuthElicitationOptions
	// AnalyticsEnabled is the thread's effective analytics collection state
	// (Rust `analytics_events_client.is_enabled()`); the result-metadata capture
	// (Rust #46010 `result_metadata_capture_allowed`) needs it and treats an
	// absent state (nil) as a disabled client. Whether the exposed snapshot is
	// recorded is decided by the dispatch sites' own recorder state.
	AnalyticsEnabled *bool
	// SessionID and WindowID are the turn identity the MCP executors report as
	// `_meta.sessionId` and `_meta.windowId` (Rust with_mcp_tool_call_ids_meta,
	// #45409). WindowID is the same `{thread_id}:{window_number}` string the
	// turn's Responses client metadata reports as `x-codex-window-id`.
	WindowID string
	// MCPResultBodyCapture permits direct Apps calls to retain their connector
	// result body for this turn (Rust connector_tool_result_passthrough,
	// #62392). Nil leaves every call without a captured body.
	MCPResultBodyCapture *McpResultBodyCapture
	// MCPConnectorAuthFailureObserver reports a host-owned apps call whose raw
	// result is a trusted connector authentication failure, so the caller can
	// classify the call for analytics (Rust #45716). Nil leaves the report off.
	MCPConnectorAuthFailureObserver func(callID string)
	OrchestratorSkillsEnabled       *bool
	SkillProviders                  *skillprovider.Registry
	// CloudSkillProvider replaces MCP resource discovery for the cloud
	// (orchestrator) catalog when the host supplies a frozen snapshot
	// (Rust #55631). Nil keeps the MCP-backed path.
	CloudSkillProvider skillprovider.Provider
	// DiscoveryV2Skills exposes skills.installations. It is set only when the
	// step's executor capability inventory came from discovery V2 (Rust #55330).
	DiscoveryV2Skills bool
	// HostSkillsRead enables host authority in skills.list/read.
	HostSkillsRead bool
	// PathlessHostSkills hides native host paths from the model catalog.
	PathlessHostSkills bool
	// SkillMetrics receives the bounded skill tool outcome counters
	// (Rust #59295 codex.skills.read.result / codex.skills.installations.result).
	// Nil disables the counters.
	SkillMetrics SkillToolMetrics
	// SkillInvocationSink receives the skill invocations the skills tool
	// detects, attributed to the turn that built this step's tools (Rust
	// #70558). Nil leaves invocation reporting to the host's post-tool hook.
	SkillInvocationSink SkillInvocationSink
	OpenAIFileRewriter  *mcp.OpenAIFileRewriter
	Model               string
	// ModelConfirmationPolicies carries the issuing model's Browser Use /
	// Computer Use confirmation-policy Markdown (#41072), forwarded to actor MCP
	// calls. Nil results in an empty openai/confirmation_policies object for
	// eligible node_repl/cua_repl calls.
	ModelConfirmationPolicies *model.ConfirmationPolicies
	// FunctionDescriptionPrefixes carries the active model's
	// functions-namespace per-tool guidance (Rust #51930).
	FunctionDescriptionPrefixes map[string]string
	// ModelToolMessages carries the selected model's tool catalog entry. Its
	// four prefix tables share description_prefix_budget_bytes, validated
	// before any tool availability is resolved (Rust #62534). Nil skips the
	// catalog-level check while still preparing the explicit prefix maps.
	ModelToolMessages *model.ToolMessages
	// IndirectDescriptionPrefixes carries the active model's guidance for
	// Code Mode, ALL_TOOLS, and tool search renderings (Rust #47642).
	IndirectDescriptionPrefixes *tool.IndirectDescriptionPrefixes
	// SuppressActorConfirmationPolicies omits the confirmation-policies request
	// metadata (Guardian review sessions).
	SuppressActorConfirmationPolicies bool

	AgentController agent.ToolController
	AgentExposure   tool.Exposure
	AgentVersion    agent.MultiAgentVersion
	// AgentCatalogVersion is the multi-agent version the active model catalog
	// declares; V3 selects its own tool descriptions unless the catalog
	// declares V3 (Rust #65076).
	AgentCatalogVersion agent.MultiAgentVersion
	// AgentDisableDelegation omits spawn_agent for a V3 worker whose model does
	// not allow delegation. Its send_message/stop_agent tools stay required.
	AgentDisableDelegation bool
	// AgentNativeToolsDisabled reports that multi_agent_v2.disable_native_tools
	// removed the native collaboration surface, so a V3 worker has no reporting
	// tools to require (Rust #65076 checks only when they are enabled).
	AgentNativeToolsDisabled       bool
	AgentNamespace                 string
	AgentUsageHintText             *string
	AgentWaitDefault               time.Duration
	AgentWaitMin                   time.Duration
	AgentWaitMax                   time.Duration
	AgentWaitConfigured            bool
	AgentHideSpawnMetadata         bool
	AgentExposeSpawnModelOverrides bool
	// AgentModelListing supplies the `list_agent_models` output when the
	// model-catalog lookup feature is enabled (Rust #66478).
	AgentModelListing func() string
	// AgentExposeSpawnServiceTier exposes the optional `service_tier` spawn
	// argument (Rust #63376).
	AgentExposeSpawnServiceTier bool
	// AgentToolOverrides carries the model catalog's per-tool Multi-Agent V2
	// overrides (Rust ModelMessages::multi_agent_tool_*, #46505).
	AgentToolOverrides map[string]agent.MultiAgentToolOverride
	// AgentToolOverrideStore carries the same overrides through a store the
	// turn can replace when a mid-turn model change selects a different catalog.
	AgentToolOverrideStore *agent.MultiAgentToolOverrideStore
	AgentRoles             map[string]agent.RoleConfig
	AgentDefaults          agent.SpawnDefaults
	// AgentWakeOnAgentMessages tells the V2 send_message description that the
	// wake_on_agent_messages feature is enabled (Rust #67139).
	AgentWakeOnAgentMessages bool
	// AgentGuardianNativeMultiAgentReview opts state-changing MAv2 calls into
	// synchronous Guardian review (Rust #57451).
	AgentGuardianNativeMultiAgentReview bool

	PluginInstallCandidates            []plugin.DiscoverableInfo
	PluginInstallRecommendationContext bool
	PluginInstallRuntime               tool.PluginInstallRuntime
	PluginInstallAppServerClientName   string
	// NonRootAgent marks a delegated subagent's turn, so root-only tools (plugin
	// install requests) reject the call like Rust #45806.
	NonRootAgent    bool
	WebSearch       *WebSearchOptions
	ImageGeneration *ImageGenerationOptions
	ViewImage       *tool.ViewImageOptions

	EnableCore                   bool
	EnableShell                  bool
	EnableUnifiedExec            bool
	EnableCodeMode               bool
	CodeModeProvider             tool.CodeModeRemoteProvider
	CodeModeRuntime              *tool.CodeModeRuntime
	CodeModeDefaultExecYieldTime time.Duration
	// CodeModeMessages carries the active model catalog's exec/wait/deferred
	// guidance and MCP TypeScript overrides (Rust #47118).
	CodeModeMessages *model.CodeModeToolMessages
	// AllowedTools, when non-nil, restricts the finalized registry to these
	// names. An empty list disables every tool (Rust #45711).
	AllowedTools *[]string
	// CodeModeShowCellOverhead mirrors features.code_mode.experimental_show_cell_overhead
	// (#46288): code-mode cell responses report the host duration and overhead.
	CodeModeShowCellOverhead bool
	// DirectOnlyToolNamespaces mirrors Rust
	// features.code_mode.direct_only_tool_namespaces: exact namespaces exposed
	// only as direct model tools, bypassing deferral and the nested Code Mode
	// surface.
	DirectOnlyToolNamespaces []string
	// ExcludedToolNamespaces mirrors Rust
	// features.code_mode.excluded_tool_namespaces: matching namespaces stay
	// registered for direct model access but are omitted from the nested Code
	// Mode surface.
	ExcludedToolNamespaces []string
	// CodeModeOnlyStrictThirdPartyTools defers eligible MCP/app and dynamic
	// tools in Code Mode Only (Rust #50687).
	CodeModeOnlyStrictThirdPartyTools bool
	// CodeModeToolInputSchemaMaxBytes enlarges the rendered Code Mode input
	// type budget when set (Rust #47936).
	CodeModeToolInputSchemaMaxBytes int
	// CodeModeSchemaComposition selects Rust #65597's composed JSON Schema
	// rendering for Code Mode signatures (`code_mode_schema_composition`).
	CodeModeSchemaComposition bool
	// CodeModeAllToolsSchema selects Rust #64939's structured ALL_TOOLS entries
	// (`code_mode_all_tools_schema`), either from the feature or a model override.
	CodeModeAllToolsSchema  bool
	DisableCodeModeFallback bool
	// ToolMode is the turn's resolved tool mode (Rust `effective_tool_mode`).
	// CodeModeOnly keeps the MCP resource helpers registered even without
	// configured servers (Rust #50546).
	ToolMode string
	// DeferSkillTools and ShortSkillToolDescriptions carry the active model's
	// skill tool options (Rust ModelInfo.defer_skill_tools /
	// short_skill_tool_descriptions, #68032). Deferral applies only when the
	// model also supports tool search or runs Code Mode.
	DeferSkillTools            *bool
	ShortSkillToolDescriptions *bool
	SupportsSearchTool         bool
	// DeferEnvironmentContext registers environment_info when the active model
	// defers environment context (Rust #68048).
	DeferEnvironmentContext bool
	// EnvironmentInfo returns the model-visible facts for one selected
	// environment. Nil disables the environment_info tool.
	EnvironmentInfo  func(environmentID string) (map[string]any, bool)
	EnableApplyPatch bool
	EnableMCP        bool
	// EnableMultiEnvCopyFile mirrors the default-off `multi_env_copy_file`
	// feature (Rust #54741 `6d8b4c7479`): the host installs the file-copy
	// extension, and the tool stays advertised whether or not the turn selected
	// an environment.
	EnableMultiEnvCopyFile   bool
	EnableRequestPermissions bool
	// PerEnvironmentContext mirrors the `per_environment_context` feature
	// (Rust #65434): request_permissions describes its selector as required as
	// soon as a second environment is attached.
	PerEnvironmentContext      bool
	RequestPermissionsReviewer tool.RequestPermissionsReviewer
	// EnvironmentIDDescription is Rust #65434's
	// `executor_environment_id_description` for the turn: the exact
	// `environment_id` schema description the shell family and view_image
	// declare. Nil keeps Go's derivation from the resolved environment list.
	EnvironmentIDDescription *string
	EnableAgents             bool
	EnableToolSearch         bool
	OmitToolSearchSources    bool
	// DisableRequestUserInput hides request_user_input when
	// tools.experimental_request_user_input.enabled is false (Rust #51908).
	DisableRequestUserInput bool
	EnableCurrentTimeTool   bool
	// CurrentTimeToolExposure defers the clock tool when the host selects the
	// `defer_current_time_tool` feature and Code Mode can discover it (Rust #66580).
	CurrentTimeToolExposure tool.Exposure
	EnableSleepTool         bool
	// NonfatalClockReadErrors mirrors the feature of the same name (#46006).
	NonfatalClockReadErrors  bool
	EnableWaitForEnvironment bool
	DisableUpdatePlan        bool
	// DisableGetContextRemaining keeps the token-budget status tool off the
	// model-visible surface unless the `token_budget` feature is enabled
	// (Rust core/src/tools/spec_plan.rs).
	DisableGetContextRemaining bool
	NewContextWindow           func() error
	// SendUserMessageAsync, when set, emits an asynchronous user-visible
	// agent message for the send_user_message_async tool (#39319).
	SendUserMessageAsync func(message string)
	// SendMessageToUserAsyncDescription/Parameters carry the model catalog
	// send_message_to_user_async entry into the free-form async message tool
	// (Rust #65401). A non-nil description - including an empty string -
	// replaces the built-in one; a missing or invalid schema keeps the bundled
	// parameters.
	SendMessageToUserAsyncDescription *string
	SendMessageToUserAsyncParameters  *string
	// RequestUserInputAsyncDescription/Parameters carry the model catalog's
	// `send_user_message_async` entry into the request_user_input_async schema
	// (Rust #47773).
	RequestUserInputAsyncDescription *string
	RequestUserInputAsyncParameters  *string
	// MCPResourceMessages carries the model catalog's `mcp_resources` entries
	// for the built-in resource helpers (Rust #47677).
	MCPResourceMessages *model.McpResourceToolMessages
	// MCPResourceOriginCallID mirrors Rust #70172: the feature
	// apps_resource_links is enabled and codex_apps is configured, so
	// read_mcp_resource exposes origin_call_id.
	MCPResourceOriginCallID bool
	// MCPAppsResourceLinks mirrors features.apps_resource_links for the MCP
	// executors' provenance recording and link annotation.
	MCPAppsResourceLinks bool
	// ContextManagementMessages carries the model catalog entries for
	// new_context and get_context_remaining (Rust #56313).
	ContextManagementMessages *model.ContextManagementToolMessages
	DisableWaitAgent          bool
	DisableDirectMessage      bool
	// MessageBoard, when set, registers the shared discussion board's ten
	// collaboration tools for this turn's caller (Rust
	// `install_agent_message_board`). The host owns board selection, the tool
	// namespace and its description.
	MessageBoard             *MessageBoardOptions
	DynamicTools             []DynamicToolSpec
	ThreadID                 string
	TurnID                   string
	SessionID                string
	PluginMetricsResolver    func(command []string, cwd string) *plugin.ResolvedPluginMetricsOperation
	PluginMeasurementTracker func(context.Context, plugin.PluginMeasurementBatch)
	ExtraTools               []tool.Executor
	// ExperimentalSupportedTools mirrors Rust model_info.experimental_supported_tools:
	// tools the selected model declares as supported are registered
	// conditionally (e.g. test_sync_tool for testing models).
	ExperimentalSupportedTools []string
}

// MultiAgentToolOverridesFromCatalog mirrors Rust's per-tool catalog override
// resolution (ModelMessages::multi_agent_tool_description_override and
// multi_agent_tool_parameters_override, #46505): only the tools whose catalog
// entry declares a description or parameters appear in the result.
func MultiAgentToolOverridesFromCatalog(messages *model.ModelMessages) map[string]agent.MultiAgentToolOverride {
	if messages == nil {
		return nil
	}
	out := map[string]agent.MultiAgentToolOverride{}
	for _, name := range agent.MultiAgentV2ToolNames {
		description := messages.MultiAgentToolDescriptionOverride(name)
		parameters := messages.MultiAgentToolParametersOverride(name)
		if description == nil && parameters == nil {
			continue
		}
		out[name] = agent.MultiAgentToolOverride{Description: description, Parameters: parameters}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MultiAgentToolsInCodeMode mirrors Rust #61854: model metadata can decide
// whether native multi-agent tools follow the model's tool mode. When the
// catalog omits the flag, the runtime's `multi_agent_v2.non_code_mode_only`
// setting keeps its historical meaning.
func MultiAgentToolsInCodeMode(info *model.ModelInfo, nonCodeModeOnly bool) bool {
	if info != nil && info.MultiAgentToolsInCodeMode != nil {
		return *info.MultiAgentToolsInCodeMode
	}
	return !nonCodeModeOnly
}

// MessageBoardOptions supplies the caller-bound board and the host-owned
// namespace for the shared-discussion tools of one turn.
type MessageBoardOptions struct {
	// Board is the caller-bound board handle the host selected (in-memory or
	// SQLite).
	Board agentboard.Board
	// Caller is the calling thread; CallerPath is its authoritative tree path.
	Caller     string
	CallerPath agent.AgentPath
	// Namespace is the host-configured Multi-Agent V2 namespace; an empty
	// namespace publishes plain function tools. NamespaceDescription decorates
	// the merged namespace.
	Namespace            string
	NamespaceDescription string
	// ToolOverrides carries the active model catalog's live per-tool
	// descriptions keyed by tool name (Rust `MultiAgentToolMessages::by_name`,
	// which the board tools look up by their own names). A mid-turn model
	// change replaces the store contents so the next step follows the new
	// model.
	ToolOverrides *agentboard.MessageBoardToolOverrides
}

// registerMessageBoardTools mirrors Rust's
// message_board_tools_with_descriptions registration: the board already exists,
// so the nine tools are contributed for this caller.
func registerMessageBoardTools(registry *tool.Registry, options *MessageBoardOptions) error {
	if options == nil || options.Board == nil {
		return nil
	}
	for _, executor := range agentboard.NewMessageBoardToolsWithOverrideStore(
		options.Board,
		options.Caller,
		options.CallerPath,
		options.Namespace,
		options.NamespaceDescription,
		options.ToolOverrides,
	) {
		if err := registry.Register(executor); err != nil {
			return err
		}
	}
	return nil
}

// ShellSnapshotTelemetryMode reports the configured shell snapshot mode for the
// exec_command telemetry tag (Rust #57235): v2 takes precedence over v1, and
// neither feature enabled means "disabled".
func ShellSnapshotTelemetryMode(settings map[string]bool) string {
	if featureflags.Enabled(settings, "shell_snapshot_v2") {
		return "v2"
	}
	if featureflags.Enabled(settings, "shell_snapshot") {
		return "v1"
	}
	return "disabled"
}

func DefaultToolRegistryOptions(cwd string) *ToolRegistryOptions {
	return &ToolRegistryOptions{
		Shell: &tool.ShellExecutorOptions{
			Validation: tool.ShellValidationOptions{
				// Rust exposes with_additional_permissions only when the
				// exec_permission_approvals feature is enabled for this turn.
				AdditionalPermissionsAllowed: false,
				ApprovalPolicy:               sandbox.ApprovalOnRequest,
				// Rust defaults allow_login_shell to true (per-environment
				// since b258c028fe); the turn runtime overrides this from the
				// effective config when available.
				AllowLoginShell: true,
				// Rust #49467: `Feature::LoginShellPackagePath` stays off unless
				// the effective config opts in; the app-server and exec lanes
				// override this from the turn's feature settings.
				LoginShellPackagePath: featureflags.Enabled(nil, "login_shell_package_path"),
				CWD:                   cwd,
			},
			ShellSnapshotMode: ShellSnapshotTelemetryMode(nil),
		},
		ApplyPatch:                   &tool.ApplyPatchExecutorOptions{CWD: cwd},
		UnifiedExec:                  tool.NewUnifiedExecManager(),
		CodeModeDefaultExecYieldTime: tool.CodeModeDefaultExecYieldTime,
		AgentController:              agent.NewMemoryToolController(),
		AgentExposure:                tool.ExposureDiscoverable,
		EnableCore:                   true,
		EnableShell:                  true,
		EnableUnifiedExec:            featureflags.Enabled(nil, "unified_exec"),
		// Rust registers the code-mode exec/wait executors from the effective
		// tool mode, not the code_mode feature flag (finalize_tool_router in
		// codex-rs/core/src/tools/spec_plan.rs). Register them unconditionally
		// here; Runtime.Run filters the model-visible surface per turn based on
		// the effective tool mode, so direct-mode turns still see shell tools.
		EnableCodeMode:   true,
		EnableApplyPatch: true,
		EnableMCP:        true,
		EnableAgents:     true,
		EnableToolSearch: true,
	}
}

// TurnEnvironmentPlan mirrors the environment half of Rust's tool spec plan
// (Rust #50741/#50962): whether environment-backed tools are advertised, which
// selector mode the exec_command schema uses, and the readiness facts the
// executors report when they cannot resolve an environment.
type TurnEnvironmentPlan struct {
	// Advertise is Rust's `advertise_environment_tools`. Rust #54098 keeps the
	// environment-backed tools (the shell family, apply_patch, view_image,
	// request_permissions) advertised while an executor starts, so a turn always
	// advertises them and a call against an unready environment reports that
	// environment instead of the tool disappearing.
	Advertise bool
	// EnvironmentIDDescription is Rust #65434's
	// `executor_environment_id_description` supplied by the host. Nil keeps Go's
	// derivation from the resolved environment list.
	EnvironmentIDDescription *string
	// Check carries the readiness facts to the executors. Nil means the host
	// resolved no readiness, so the executors keep their pre-#50962 behavior.
	Check *tool.UnifiedExecEnvironmentCheck
}

// resolveTurnEnvironmentPlan computes the plan from the host-supplied
// selections, resolved executors and readiness waiter.
func resolveTurnEnvironmentPlan(options *ToolRegistryOptions) TurnEnvironmentPlan {
	ready, known := readyEnvironmentCount(options)
	plan := TurnEnvironmentPlan{Advertise: true}
	if !known {
		return plan
	}
	check := &tool.UnifiedExecEnvironmentCheck{
		SelectedEnvironmentIDs: append([]string(nil), options.SelectedEnvironmentIDs...),
		ReadyEnvironmentCount:  ready,
	}
	if options != nil && options.ReadyEnvironmentIDs != nil {
		check.ReadyEnvironmentIDs = append([]string{}, options.ReadyEnvironmentIDs...)
	}
	if options != nil {
		check.TruthfulStatus = options.TruthfulEnvironmentStatus
		if len(options.EnvironmentFailures) > 0 {
			check.EnvironmentFailures = make(map[string]string, len(options.EnvironmentFailures))
			for id, reason := range options.EnvironmentFailures {
				check.EnvironmentFailures[id] = reason
			}
		}
	}
	plan.Check = check
	// Rust `tool_environment_mode` counts the turn's selections, so the
	// selector stays stable while executors come online. The host supplies the
	// description when the turn's feature set changes the wording
	// (per_environment_context); otherwise several selections keep the legacy
	// text and a single selection supplies the default and omits the selector.
	description := ""
	switch {
	case options != nil && options.EnvironmentIDDescription != nil:
		description = *options.EnvironmentIDDescription
	case len(options.SelectedEnvironmentIDs) > 1:
		description = tool.EnvironmentIDLegacyDescription
	}
	plan.EnvironmentIDDescription = &description
	return plan
}

// readyEnvironmentCount returns how many of the turn's selections have a usable
// executor (Rust `TurnEnvironmentSnapshot::turn_environments().count()`), and
// whether the host resolved readiness at all.
//
// Evidence for each input:
//   - Shell.UnifiedExecEnvironments is the host-resolved usable set: the
//     app-server drops selections whose configuration is pending or failed
//     (Rust #38684) and ids with no executor record, and adds the provider's
//     default environment.
//   - EnvironmentWaiter is the host's readiness source; when the host has none
//     and resolved no executors it also resolved no readiness, so the plan keeps
//     the pre-#50962 advertisement decision.
//   - Rust's environment manager always selects the implicit local environment,
//     whose executor is ready; Go leaves that selection implicit, so a turn with
//     no selections counts as one.
func readyEnvironmentCount(options *ToolRegistryOptions) (int, bool) {
	if options == nil {
		return 1, false
	}
	if options.ReadyEnvironmentIDs != nil {
		return len(options.ReadyEnvironmentIDs), true
	}
	resolved := 0
	if options.Shell != nil {
		for i := range options.Shell.UnifiedExecEnvironments {
			if strings.TrimSpace(options.Shell.UnifiedExecEnvironments[i].ID) != "" {
				resolved++
			}
		}
	}
	if len(options.SelectedEnvironmentIDs) == 0 {
		if resolved > 0 {
			return resolved, true
		}
		return 1, true
	}
	ready := resolved
	for _, id := range options.SelectedEnvironmentIDs {
		if isImplicitLocalEnvironmentID(id) {
			ready++
		}
	}
	if resolved > 0 || options.EnvironmentWaiter != nil {
		return ready, true
	}
	return len(options.SelectedEnvironmentIDs), false
}

// isImplicitLocalEnvironmentID reports whether a selection names this process's
// own environment — Rust's implicit local executor, which is always usable. The
// host-reported selection ids are trimmed here; the executors compare the ids a
// model passes exactly (Rust compares `TurnEnvironmentSelection::environment_id`
// without normalizing).
func isImplicitLocalEnvironmentID(environmentID string) bool {
	return strings.TrimSpace(environmentID) == execserver.LocalEnvironmentID
}

// execCommandShellParameter mirrors Rust #50962's `include_shell_parameter`.
// Rust #54098 keeps the argument on the schema regardless of readiness, so a
// model never has to re-read the declaration as an executor starts.
func execCommandShellParameter(_ *ToolRegistryOptions) bool {
	return true
}

// execCommandLoginParameter mirrors Rust #50962's `include_login_parameter`.
// Rust #54098 keeps the argument on the schema; the launch-time policy still
// decides whether a login shell is honoured.
func execCommandLoginParameter(_ *ToolRegistryOptions) bool {
	return true
}

// contextManagementCatalogOverride converts one context-management catalog
// entry into the tool package override shape (Rust #56313).
func contextManagementCatalogOverride(messages *model.ContextManagementToolMessages, toolName string) *tool.CatalogToolOverride {
	message := messages.Tool(toolName)
	if message == nil {
		return nil
	}
	return &tool.CatalogToolOverride{Description: message.Description, Parameters: message.Parameters}
}

// codeModeCatalogFormat maps the structured-ALL_TOOLS setting onto the Rust
// #64939 catalog format.
func codeModeCatalogFormat(structured bool) tool.CodeModeToolCatalogFormat {
	if structured {
		return tool.CodeModeToolCatalogStructured
	}
	return tool.CodeModeToolCatalogLegacy
}

func BuildToolRegistry(options *ToolRegistryOptions) (*tool.Registry, error) {
	if options == nil {
		options = DefaultToolRegistryOptions("")
	}
	if err := options.ModelToolMessages.ValidateDescriptionPrefixBudget(); err != nil {
		return nil, err
	}
	registry := tool.NewRegistry()
	registry.SetDefaultInputSchemaMaxBytes(maxIntTurn(tool.DefaultCodeModeInputSchemaMaxBytes, options.CodeModeToolInputSchemaMaxBytes))
	registry.SetDefaultCodeModeSchemaComposition(options.CodeModeSchemaComposition)
	// Rust #50741/#50962: the environment-backed tools are advertised by the
	// same readiness decision, so it is resolved once per registry.
	environmentPlan := resolveTurnEnvironmentPlan(options)
	var codeModeCommandTool tool.ToolName
	if options.EnableCore {
		if err := tool.RegisterCoreHandlersWithOptions(registry, &tool.CoreHandlerOptions{
			PlanStore:                      options.PlanStore,
			ContextStatus:                  options.ContextStatus,
			UserInputResponder:             options.UserInputResponder,
			RequestUserInputAvailableModes: options.RequestUserInputAvailableModes,
			UserInputCallIDResponder:       options.UserInputCallIDResponder,
			DisableRequestUserInput:        options.DisableRequestUserInput,
			VerifiedAnswerRecorder:         options.VerifiedAnswerRecorder,
			ClockProvider:                  options.ClockProvider,
			ThreadID:                       options.ThreadID,
			CurrentTimeExposure:            options.CurrentTimeToolExposure,
			EnableCurrentTime:              options.EnableCurrentTimeTool,
			EnableClockSleep:               options.EnableSleepTool,
			DisableUpdatePlan:              options.DisableUpdatePlan,
			DisableGetContextRemaining:     options.DisableGetContextRemaining,
			NonfatalClockReadErrors:        options.NonfatalClockReadErrors,
			NewContextWindow:               options.NewContextWindow,
			NewContextCatalog:              contextManagementCatalogOverride(options.ContextManagementMessages, "new_context"),
			GetContextRemainingCatalog:     contextManagementCatalogOverride(options.ContextManagementMessages, "get_context_remaining"),
		}); err != nil {
			return nil, err
		}
		for _, supported := range options.ExperimentalSupportedTools {
			if supported == "test_sync_tool" {
				if err := registry.Register(&tool.TestSyncHandler{}); err != nil {
					return nil, err
				}
			}
			if supported == tool.DefaultSendMessageToUserAsyncToolName {
				handler := tool.NewSendMessageToUserAsyncHandler(options.SendUserMessageAsync)
				handler.Description = options.SendMessageToUserAsyncDescription
				handler.Parameters = options.SendMessageToUserAsyncParameters
				if err := registry.Register(handler); err != nil {
					return nil, err
				}
			}
			if supported == tool.DefaultRequestUserInputAsyncToolName || supported == tool.DefaultSendUserMessageAsyncToolName {
				if err := registry.Register(&tool.RequestUserInputAsyncHandler{
					Description: options.RequestUserInputAsyncDescription,
					Parameters:  options.RequestUserInputAsyncParameters,
				}); err != nil {
					return nil, err
				}
			}
		}
	}
	if options.MessageBoard != nil {
		if err := registerMessageBoardTools(registry, options.MessageBoard); err != nil {
			return nil, err
		}
	}
	if options.EnableShell && environmentPlan.Advertise {
		supportsShellCommand := SupportsLegacyShellCommand(options.SelectedEnvironmentIDs)
		shellOptions := options.Shell
		if shellOptions == nil {
			shellOptions = &tool.ShellExecutorOptions{}
		}
		shellOptions.ToolName = tool.PlainName(tool.DefaultShellCommandToolName)
		shellOptions.UnifiedExecThreadID = options.ThreadID
		shellOptions.UnifiedExecTurnID = options.TurnID
		shellOptions.SessionID = options.SessionID
		shellOptions.CodexVersion = options.CodexVersion
		shellOptions.PluginMetricsResolver = options.PluginMetricsResolver
		shellOptions.PluginMeasurementTracker = options.PluginMeasurementTracker
		shellOptions.EnvironmentCheck = environmentPlan.Check
		shellOptions.EnvironmentIDDescription = environmentPlan.EnvironmentIDDescription
		shellParameter := execCommandShellParameter(options)
		loginParameter := execCommandLoginParameter(options)
		shellOptions.IncludeShellParameter = &shellParameter
		shellOptions.IncludeLoginParameter = &loginParameter
		shellOptions.UnifiedExec = nil
		if options.EnableUnifiedExec {
			shellOptions.ToolName = tool.PlainName(tool.DefaultExecCommandToolName)
			shellOptions.UnifiedExec = options.UnifiedExec
		}
		if options.EnableUnifiedExec || supportsShellCommand {
			shellExecutor := tool.NewShellExecutor(shellOptions)
			if options.EnableCodeMode {
				shellSpec := shellExecutor.Spec()
				shellSpec.Exposure = tool.ExposureHidden
				if err := registry.Register(tool.NewExecutorFunc(shellSpec, shellExecutor.Execute)); err != nil {
					return nil, err
				}
				codeModeCommandTool = shellOptions.ToolName
			} else if err := registry.Register(shellExecutor); err != nil {
				return nil, err
			}
		}
		// Rust #41393: when resumable unified execution is disabled, keep
		// `exec_command` available in a completion-only (one-shot) mode instead
		// of dropping it. The one-shot executor runs to completion via the local
		// shell runner with a `timeout_ms` bound and no session/write_stdin.
		if !options.EnableUnifiedExec && supportsShellCommand {
			oneShotOptions := *shellOptions
			oneShotOptions.ToolName = tool.PlainName(tool.DefaultExecCommandToolName)
			oneShotOptions.UnifiedExec = nil
			oneShotOptions.OneShot = true
			oneShotExecutor := tool.NewShellExecutor(&oneShotOptions)
			if err := registry.Register(oneShotExecutor); err != nil {
				return nil, err
			}
		}
		if options.EnableUnifiedExec && supportsShellCommand {
			legacyOptions := *shellOptions
			legacyOptions.ToolName = tool.PlainName(tool.DefaultShellCommandToolName)
			legacyOptions.UnifiedExec = nil
			legacyExecutor := tool.NewShellExecutor(&legacyOptions)
			legacySpec := legacyExecutor.Spec()
			legacySpec.Exposure = tool.ExposureHidden
			if err := registry.Register(tool.NewExecutorFunc(legacySpec, legacyExecutor.Execute)); err != nil {
				return nil, err
			}
		}
		maxOutputTokens := (*int)(nil)
		if shellOptions != nil {
			maxOutputTokens = shellOptions.MaxOutputTokens
		}
		if options.EnableUnifiedExec {
			if err := tool.RegisterWriteStdinHandlerWithOptions(registry, &tool.WriteStdinOptions{
				Manager:          options.UnifiedExec,
				MaxOutputTokens:  maxOutputTokens,
				EnvironmentCheck: environmentPlan.Check,
			}); err != nil {
				return nil, err
			}
		}
	}
	if options.EnableApplyPatch && environmentPlan.Advertise {
		// Rust #50962: the readiness facts reach the handler so a patch-level
		// environment id is resolved before verification.
		applyPatchOptions := options.ApplyPatch
		if applyPatchOptions != nil {
			clone := *applyPatchOptions
			clone.EnvironmentCheck = environmentPlan.Check
			clone.EnvironmentFileSystems = options.EnvironmentFileSystems
			applyPatchOptions = &clone
		}
		if err := tool.RegisterApplyPatchHandler(registry, applyPatchOptions); err != nil {
			return nil, err
		}
	}
	if err := registerSkillsTools(registry, options); err != nil {
		return nil, err
	}
	if err := registerEnvironmentInfoTool(registry, options); err != nil {
		return nil, err
	}
	if options.EnableAgents {
		if err := agent.RegisterMultiAgentHandlersWithOptions(registry, &agent.MultiAgentHandlerOptions{
			Controller:                     options.AgentController,
			Exposure:                       options.AgentExposure,
			Version:                        options.AgentVersion,
			Namespace:                      options.AgentNamespace,
			UsageHintText:                  options.AgentUsageHintText,
			WaitDefault:                    options.AgentWaitDefault,
			WaitMin:                        options.AgentWaitMin,
			WaitMax:                        options.AgentWaitMax,
			WaitConfigured:                 options.AgentWaitConfigured,
			HideSpawnMetadata:              options.AgentHideSpawnMetadata,
			ExposeSpawnModelOverrides:      options.AgentExposeSpawnModelOverrides,
			ListAgentModels:                options.AgentModelListing,
			ExposeSpawnServiceTier:         options.AgentExposeSpawnServiceTier,
			Roles:                          options.AgentRoles,
			Defaults:                       options.AgentDefaults,
			DisableWaitAgent:               options.DisableWaitAgent,
			DisableDirectMessage:           options.DisableDirectMessage,
			DisableDelegation:              options.AgentDisableDelegation,
			CatalogMultiAgentVersion:       options.AgentCatalogVersion,
			ToolOverrides:                  options.AgentToolOverrides,
			ToolOverrideStore:              options.AgentToolOverrideStore,
			GuardianNativeMultiAgentReview: options.AgentGuardianNativeMultiAgentReview,
			WakeOnAgentMessages:            options.AgentWakeOnAgentMessages,
		}); err != nil {
			return nil, err
		}
	}
	if len(options.PluginInstallCandidates) > 0 {
		if err := tool.RegisterPluginInstallSuggestionHandlers(registry, &tool.PluginInstallSuggestionOptions{
			Candidates:            options.PluginInstallCandidates,
			RecommendationContext: options.PluginInstallRecommendationContext,
			Runtime:               options.PluginInstallRuntime,
			AppServerClientName:   options.PluginInstallAppServerClientName,
			NonRootAgent:          options.NonRootAgent,
		}); err != nil {
			return nil, err
		}
	}
	for _, executor := range options.ExtraTools {
		if executor == nil {
			continue
		}
		if err := registry.Register(executor); err != nil {
			return nil, err
		}
	}
	if options.ViewImage != nil && environmentPlan.Advertise {
		// Rust #65434: same readiness facts and selector description as the
		// shell family, so an explicit environment_id resolves instead of being
		// silently ignored.
		viewImageOptions := *options.ViewImage
		viewImageOptions.EnvironmentCheck = environmentPlan.Check
		viewImageOptions.EnvironmentFileSystems = options.EnvironmentFileSystems
		if description := environmentPlan.EnvironmentIDDescription; description != nil {
			viewImageOptions.EnvironmentIDDescription = *description
		}
		if err := registry.Register(tool.NewViewImageHandler(viewImageOptions)); err != nil {
			return nil, err
		}
	}
	// Rust #54741: the host installs the file-copy extension when the
	// `multi_env_copy_file` feature is on. The tool is advertised independently
	// of the turn's environments, so a call against an unavailable endpoint
	// reports it instead of the tool being hidden.
	if options.EnableMultiEnvCopyFile {
		if err := registry.Register(tool.NewMultiEnvCopyFileHandler(tool.MultiEnvCopyFileOptions{EnvironmentFileSystems: options.EnvironmentFileSystems})); err != nil {
			return nil, err
		}
	}
	if options.EnableWaitForEnvironment {
		if err := registry.Register(tool.NewWaitForEnvironmentHandlerWithMode(options.EnvironmentWaiter, options.SelectedEnvironmentIDs, options.WaitForEnvironmentToolConfig, options.TruthfulEnvironmentStatus)); err != nil {
			return nil, err
		}
	}

	// Runtime-provided tools are external input. Keep the first registered
	// runtime for a name so they cannot replace host-owned tools or abort a turn.
	if options.EnableMCP {
		if err := registerMCPTools(registry, options); err != nil {
			return nil, err
		}
	}
	// Rust add_mcp_resource_tools registers the MCP resource helpers whenever
	// MCP servers are configured, and - since #50546 - always in CodeModeOnly so
	// their definitions stay stable as the first server is added or the last is
	// removed. They are independent of tool search, so models can list or read
	// resources even when the servers' other tools are deferred.
	if options.MCPService.HasServers() || options.ToolMode == model.ToolModeCodeModeOnly {
		// Rust #67955: an opted-in model gets the helpers grouped under mcp_utils so
		// tool search and Code Mode discover them; every other model keeps the direct
		// functions, including one whose MCP server already claims that namespace.
		if err := registerMCPResourceHandlersWithOptions(registry, options.MCPService, options.MCPResourceMessages, mcpResourceToolNamespaceFor(options), options.MCPResourceOriginCallID, options.ThreadID); err != nil {
			return nil, err
		}
	}
	if options.WebSearch != nil {
		if _, err := registry.RegisterExternal(NewWebSearchHandler(options.WebSearch)); err != nil {
			return nil, err
		}
	}
	if options.EnableRequestPermissions && options.RequestPermissionsReviewer != nil && environmentPlan.Advertise {
		if err := tool.RegisterRequestPermissionsToolWithPerEnvironmentContext(registry, &tool.RequestPermissionsToolOptions{
			Reviewer:               options.RequestPermissionsReviewer,
			EnvironmentCheck:       environmentPlan.Check,
			EnvironmentFileSystems: options.EnvironmentFileSystems,
			PerEnvironmentContext:  options.PerEnvironmentContext,
		}); err != nil {
			return nil, err
		}
	}
	if options.ImageGeneration != nil {
		// Rust #65589: with per_environment_context each edit reference names the
		// environment whose filesystem reads it, so the handler needs the same
		// readiness facts and filesystem provider the other environment-backed
		// handlers get.
		imageGenerationOptions := *options.ImageGeneration
		imageGenerationOptions.PerEnvironmentContext = options.PerEnvironmentContext
		imageGenerationOptions.EnvironmentCheck = environmentPlan.Check
		imageGenerationOptions.EnvironmentFileSystems = options.EnvironmentFileSystems
		if options.Shell != nil {
			imageGenerationOptions.LocalCWD = options.Shell.Validation.CWD
		}
		if _, err := registry.RegisterExternal(NewImageGenerationHandler(&imageGenerationOptions)); err != nil {
			return nil, err
		}
	}
	if err := RegisterDynamicToolHandlers(registry, &DynamicToolRegistryOptions{
		Caller:    options.DynamicToolCaller,
		ThreadID:  options.ThreadID,
		TurnID:    options.TurnID,
		Tools:     options.DynamicTools,
		Now:       nil,
		EnableAll: true,
	}); err != nil {
		return nil, err
	}
	var indirectPrefixes *tool.IndirectNamespacePrefixes
	if options.IndirectDescriptionPrefixes != nil {
		resolved, resolveErr := tool.NewIndirectNamespacePrefixes(options.IndirectDescriptionPrefixes, registry.MCPServerNamespaces(), registry.BuiltinToolNamespaces())
		if resolveErr != nil {
			return nil, resolveErr
		}
		indirectPrefixes = resolved
	}
	applyDirectOnlyToolNamespaceOverrides(registry, options.DirectOnlyToolNamespaces)
	if options.CodeModeOnlyStrictThirdPartyTools && options.ToolMode == model.ToolModeCodeModeOnly {
		registry.EnforceStrictThirdPartyTools()
	}
	// Rust prepares function guidance before the search index and the Code
	// Mode exec/wait wrappers capture their specifications (#62534).
	registry.ApplyFunctionsNamespaceFunctionDescriptionPrefixes(options.FunctionDescriptionPrefixes)
	if options.EnableToolSearch && !dynamicToolsDefineToolSearch(options.DynamicTools) {
		// Rust only adds tool_search when at least one deferred executor is
		// searchable. Advertising an empty search tool causes models to emit a
		// useless tool_search_call/output pair which is then persisted into
		// resumed Responses history.
		if registryHasSearchableDeferredTool(registry) {
			registry.Remove(tool.PlainName(tool.ToolSearchName))
			specs := registry.DiscoverableSpecs()
			specs = tool.OrderCodeModeToolDescriptions(specs)
			if indirectPrefixes != nil {
				specs = indirectPrefixes.ApplyToSpecs(specs)
			}
			if err := tool.RegisterToolSearchHandlerWithOptions(registry, specs, options.OmitToolSearchSources); err != nil {
				return nil, err
			}
		}
	}
	if options.EnableCodeMode {
		registry.Remove(tool.PlainName(tool.CodeModeExecToolName))
		registry.Remove(tool.PlainName("wait"))
		var execExecutor, waitExecutor tool.Executor
		if options.CodeModeRuntime != nil {
			options.CodeModeRuntime.SetDefaultExecYieldTime(options.CodeModeDefaultExecYieldTime)
			options.CodeModeRuntime.SetCodeModeMessages(options.CodeModeMessages)
			options.CodeModeRuntime.SetShowCellOverhead(options.CodeModeShowCellOverhead)
			options.CodeModeRuntime.SetExcludedToolNamespaces(options.ExcludedToolNamespaces)
			options.CodeModeRuntime.SetIndirectDescriptionPrefixes(indirectPrefixes)
			// Rust #45409: a Code Mode cell retains the window it started in, so
			// the nested MCP calls it issues keep reporting that window.
			options.CodeModeRuntime.SetTurnWindowID(options.WindowID)
			// Rust #64939: the structured ALL_TOOLS shape renders each nested
			// tool's signature with the Code Mode description renderer.
			options.CodeModeRuntime.SetCodeModeToolCatalogFormat(codeModeCatalogFormat(options.CodeModeAllToolsSchema))
			options.CodeModeRuntime.SetCodeModeSignatureRenderer(codemode.RenderSignatureForSpec)
			options.CodeModeRuntime.SetCodeModeDescriptionAugmenter(codemode.AugmentDescriptionForSpec)
			execExecutor, waitExecutor = options.CodeModeRuntime.Executors(registry, codeModeCommandTool)
		} else {
			runtime := tool.NewCodeModeRuntime(options.CodeModeProvider, options.DisableCodeModeFallback)
			runtime.SetDefaultExecYieldTime(options.CodeModeDefaultExecYieldTime)
			runtime.SetCodeModeMessages(options.CodeModeMessages)
			runtime.SetShowCellOverhead(options.CodeModeShowCellOverhead)
			runtime.SetExcludedToolNamespaces(options.ExcludedToolNamespaces)
			runtime.SetIndirectDescriptionPrefixes(indirectPrefixes)
			runtime.SetCodeModeToolCatalogFormat(codeModeCatalogFormat(options.CodeModeAllToolsSchema))
			runtime.SetCodeModeSignatureRenderer(codemode.RenderSignatureForSpec)
			runtime.SetCodeModeDescriptionAugmenter(codemode.AugmentDescriptionForSpec)
			execExecutor, waitExecutor = runtime.Executors(registry, codeModeCommandTool)
		}
		if err := registry.Prepend(waitExecutor); err != nil {
			return nil, err
		}
		if err := registry.Prepend(execExecutor); err != nil {
			return nil, err
		}
	}
	if options.AllowedTools != nil {
		registry.RestrictToTools(*options.AllowedTools)
	}
	return registry, nil
}

// applyDirectOnlyToolNamespaceOverrides mirrors Rust
// apply_direct_model_only_namespace_overrides (spec_plan.rs): every code-mode
// available tool in an exact configured namespace becomes a direct model tool,
// so it bypasses deferral and is omitted from the nested Code Mode surface.
// Hidden tools stay hidden, and the later strict third-party pass may defer
// eligible third-party tools again, exactly as upstream orders the two passes.
func applyDirectOnlyToolNamespaceOverrides(registry *tool.Registry, namespaces []string) {
	if registry == nil || len(namespaces) == 0 {
		return
	}
	directOnly := make(map[string]bool, len(namespaces))
	for _, namespace := range namespaces {
		if namespace = strings.TrimSpace(namespace); namespace != "" {
			directOnly[namespace] = true
		}
	}
	if len(directOnly) == 0 {
		return
	}
	for _, name := range registry.Names() {
		spec, ok := registry.Spec(name)
		if !ok || !tool.IsCodeModeAvailable(spec.Exposure) {
			continue
		}
		// Rust's with_default_namespace gives plain built-in tools the
		// "functions" namespace.
		namespace := strings.TrimSpace(name.Namespace)
		if namespace == "" {
			namespace = "functions"
		}
		if directOnly[namespace] {
			registry.SetExposure(name, tool.ExposureDirectModelOnly)
		}
	}
}

// SupportsLegacyShellCommand matches Rust's single-local-environment gate.
// An omitted selection denotes the implicit local environment.
func SupportsLegacyShellCommand(environmentIDs []string) bool {
	if len(environmentIDs) == 0 {
		return true
	}
	return len(environmentIDs) == 1 && strings.EqualFold(strings.TrimSpace(environmentIDs[0]), "local")
}

// canDeferTools mirrors Rust `can_defer_tools` (#68087): the model supports
// native tool search and the client did not define its own `tool_search`, so
// the built-in search tool may stand in for direct exposure of deferrable
// tools. A client search function is never replaced just to defer tools that
// could be exposed directly.
func (o *ToolRegistryOptions) canDeferTools() bool {
	return o != nil && o.SupportsSearchTool && !dynamicToolsDefineToolSearch(o.DynamicTools)
}

// dynamicToolsDefineToolSearch reports whether a client dynamic tool already
// claims the `tool_search` name, matching Rust's DynamicToolSpec check.
func dynamicToolsDefineToolSearch(tools []DynamicToolSpec) bool {
	for i := range tools {
		spec := &tools[i]
		switch {
		case spec.Namespace != nil:
			if strings.TrimSpace(spec.Namespace.Name) == tool.ToolSearchName {
				return true
			}
		case spec.Function != nil:
			if strings.TrimSpace(spec.Function.Name) == tool.ToolSearchName {
				return true
			}
		default:
			if strings.TrimSpace(spec.Name) == tool.ToolSearchName {
				return true
			}
		}
	}
	return false
}

func registryHasSearchableDeferredTool(registry *tool.Registry) bool {
	if registry == nil {
		return false
	}
	for _, spec := range registry.DiscoverableSpecs() {
		if spec.Name.Key() != tool.ToolSearchName && spec.Search != nil {
			return true
		}
	}
	return false
}

func BuildToolRouter(options *ToolRegistryOptions) (*tool.Router, error) {
	registry, err := BuildToolRegistry(options)
	if err != nil {
		return nil, err
	}
	if err := requireV3WorkerReportingTools(registry, options); err != nil {
		return nil, err
	}
	router := tool.NewRouter(registry)
	router.SetToolPlan(
		options.ToolMode,
		router.CodeModeToolNames(),
		tool.CollectToolNamespacesInfo(registry, router.CodeModeToolNames(), router.ModelVisibleSpecs()),
	)
	return router, nil
}

// requireV3WorkerReportingTools mirrors Rust #65076's post-routing check: a V3
// worker reports through send_message and releases its slot with stop_agent,
// so neither may be filtered away by the model's tool policy, including on
// resume. A worker cannot fall back to a final answer, and it does not need to
// manage children. Native collaboration tools that are disabled by config are
// not required because the V3 surface never reaches policy filtering.
func requireV3WorkerReportingTools(registry *tool.Registry, options *ToolRegistryOptions) error {
	if options == nil || !options.NonRootAgent || options.AgentVersion != agent.VersionV3 || options.AgentNativeToolsDisabled {
		return nil
	}
	namespace := strings.TrimSpace(options.AgentNamespace)
	if namespace == "" {
		namespace = agent.MultiAgentV2Namespace
	}
	for _, name := range []string{"send_message", "stop_agent"} {
		toolName := tool.NamespacedName(namespace, name)
		spec, ok := registry.Spec(toolName)
		if !ok || spec.ThirdParty {
			return fmt.Errorf("V3 worker needs %s. Check the model and tool policy.", toolName.Key())
		}
	}
	return nil
}

func registerMCPTools(registry *tool.Registry, options *ToolRegistryOptions) error {
	if len(options.MCPTools) == 0 {
		return nil
	}
	if options.MCPExposure != "" {
		return registerMCPToolSet(registry, options, options.MCPTools, options.MCPExposure)
	}
	exposure := mcp.BuildRuntimeExposure(options.MCPTools, options.MCPConnectors, options.EnableToolSearch)
	// BuildRuntimeExposure returns either the direct or the deferred tool set
	// depending on tool search, never both. Union them and apply Rust's
	// per-server omit_tools_from policy (51c9ed6d4f) to each tool individually
	// so a server can opt out of any model-facing surface without disabling its
	// tools everywhere.
	allTools := append([]mcp.RuntimeToolInfo(nil), exposure.DirectTools...)
	allTools = append(allTools, exposure.DeferredTools...)
	for i := range allTools {
		info := allTools[i]
		// Rust #46035: a Codex Apps connector's own omissions are combined with
		// the server's so app settings never drop a server restriction.
		omit := mcpOmitToolsFromForTool(options.MCPService, options.AppsConfigValues, info)
		if jsonschema.HasEncryptedArguments(info.Tool.InputSchema) {
			// Rust forces direct exposure for an eligible encrypted tool: Responses
			// needs the native declaration to decrypt its arguments.
			omit = append(omit, "code_mode", "deferred")
		}
		strictThirdParty := options.CodeModeOnlyStrictThirdPartyTools && options.ToolMode == model.ToolModeCodeModeOnly
		exposure := mcpToolExposureForSurfaces(omit, options.EnableToolSearch, strictThirdParty)
		if err := registerMCPToolSet(registry, options, []mcp.RuntimeToolInfo{info}, exposure); err != nil {
			return err
		}
	}
	return nil
}

// mcpToolExposureForSurfaces maps a server's omit_tools_from surfaces to the
// final tool exposure using Rust's apply_mcp_tool_exposure_policy table:
// (direct, deferred, code_mode) -> ToolExposure. Go has no
// direct_only_tool_namespaces configuration, so that restriction is skipped.
func mcpToolExposureForSurfaces(omit []string, searchToolEnabled bool, strictThirdParty bool) tool.Exposure {
	if strictThirdParty {
		// Rust #50687 ignores MCP/app omit_tools_from for eligible third-party
		// tools. Hidden tools filtered before this point remain absent.
		omit = nil
	}
	allowed := map[string]bool{"direct": true, "deferred": true, "code_mode": true}
	for _, surface := range omit {
		switch strings.ToLower(strings.TrimSpace(surface)) {
		case "direct", "deferred", "code_mode":
			allowed[strings.ToLower(strings.TrimSpace(surface))] = false
		}
	}
	if searchToolEnabled && allowed["deferred"] {
		allowed["direct"] = false
	} else {
		allowed["deferred"] = false
	}
	direct, deferred, codeMode := allowed["direct"], allowed["deferred"], allowed["code_mode"]
	switch {
	case !direct && !deferred && !codeMode:
		return tool.ExposureHidden
	case !direct && !deferred && codeMode:
		return tool.ExposureCodeModeOnly
	case direct && !deferred && !codeMode:
		return tool.ExposureDirectModelOnly
	case direct && !deferred && codeMode:
		return tool.ExposureModelVisible
	case !direct && deferred && !codeMode:
		return tool.ExposureDeferredModelOnly
	default:
		return tool.ExposureDiscoverable
	}
}

// mcpOmitToolsFromForTool mirrors Rust's apply_mcp_tool_exposure_policy (#46035):
// a tool's omitted surfaces are its server's omissions plus, for Codex Apps
// tools, the omissions configured for the invoking connector.
func mcpOmitToolsFromForTool(service *mcp.MCPService, appsConfigValues map[string]any, info mcp.RuntimeToolInfo) []string {
	serverName := strings.TrimSpace(info.ServerName)
	omitted := []string{}
	if service != nil && serverName != "" {
		if config, ok := service.ServerConfigForServer(serverName); ok {
			omitted = append(omitted, config.OmitToolsFrom...)
		}
	}
	omitted = append(omitted, mcpConnectorOmitToolsFrom(appsConfigValues, info)...)
	return omitted
}

func mcpServerToolInputSchemaMaxBytes(service *mcp.MCPService, serverName string) int {
	if service == nil {
		return jsonschema.DefaultCompactToolSchemaBytes
	}
	config, ok := service.ServerConfigForServer(serverName)
	if !ok {
		return jsonschema.DefaultCompactToolSchemaBytes
	}
	return config.ToolInputSchemaCompactionBytes()
}

func maxIntTurn(left int, right int) int {
	if right > left {
		return right
	}
	return left
}

// mcpConnectorOmitToolsFrom returns the connector-level omissions configured for
// a Codex Apps tool (`apps.<connector_id>.omit_tools_from`). Non-apps tools and
// tools without a connector id have no connector-level omissions.
func mcpConnectorOmitToolsFrom(appsConfigValues map[string]any, info mcp.RuntimeToolInfo) []string {
	if len(appsConfigValues) == 0 || !mcp.IsCodexAppsMCPServerName(strings.TrimSpace(info.ServerName)) {
		return nil
	}
	connectorID := strings.TrimSpace(info.ConnectorID)
	if connectorID == "" {
		return nil
	}
	config := apps.AppsConfigFromValues(appsConfigValues)
	if config == nil {
		return nil
	}
	app, ok := config.Apps[connectorID]
	if !ok || app.OmitToolsFrom == nil {
		return nil
	}
	return append([]string(nil), (*app.OmitToolsFrom)...)
}

func mcpOmitToolsFromByServer(service *mcp.MCPService, tools []mcp.RuntimeToolInfo) map[string][]string {
	omitByServer := map[string][]string{}
	if service == nil {
		return omitByServer
	}
	for i := range tools {
		serverName := strings.TrimSpace(tools[i].ServerName)
		if serverName == "" {
			continue
		}
		if _, seen := omitByServer[serverName]; seen {
			continue
		}
		config, ok := service.ServerConfigForServer(serverName)
		if !ok {
			omitByServer[serverName] = nil
			continue
		}
		omitByServer[serverName] = append([]string(nil), config.OmitToolsFrom...)
	}
	return omitByServer
}

// mcpServerParallelToolCalls resolves each server's parallel-tool-call opt-in
// from the effective runtime configuration (Rust
// McpServerMetadata::supports_parallel_tool_calls).
func mcpServerParallelToolCalls(service *mcp.MCPService, tools []mcp.RuntimeToolInfo) map[string]bool {
	parallelByServer := map[string]bool{}
	if service == nil {
		return parallelByServer
	}
	for i := range tools {
		serverName := strings.TrimSpace(tools[i].ServerName)
		if serverName == "" {
			continue
		}
		if _, seen := parallelByServer[serverName]; seen {
			continue
		}
		config, ok := service.ServerConfigForServer(serverName)
		parallelByServer[serverName] = ok && config.SupportsParallelToolCalls
	}
	return parallelByServer
}

// mcpResultMetadataCaptureAllowed mirrors Rust #46010's
// `result_metadata_capture_allowed`: the raw MCP result `_meta` is exposed for
// the internal executed-tool-call record only when the session's analytics
// client is enabled and the call belongs to the host-owned apps server. An
// absent analytics state (nil) is Rust's disabled client and does not enable
// the capture. Whether the exposed snapshot is actually recorded is a separate
// check at the dispatch sites, exactly like Rust's recorder-state check.
func mcpResultMetadataCaptureAllowed(options *ToolRegistryOptions, serverName string) bool {
	return options != nil &&
		options.AnalyticsEnabled != nil && *options.AnalyticsEnabled &&
		mcp.IsCodexAppsMCPServerName(serverName)
}

// mcpResultBodyCaptureAllowed reports whether one server's calls may retain
// their connector result body (Rust PreparedMcpCall::permits_result_body,
// #62392): the passthrough feature must be on, the caller must have allowed the
// result-metadata capture this call rides with, and the server's transport and
// auth must present only the runtime ChatGPT credential.
func mcpResultBodyCaptureAllowed(options *ToolRegistryOptions, serverName string) bool {
	capture := options.MCPResultBodyCapture
	if capture == nil || !capture.Enabled || options.MCPService == nil {
		return false
	}
	config, ok := options.MCPService.ServerConfigForServer(serverName)
	if !ok {
		return false
	}
	return config.PermitsResultBody(
		mcp.SessionAuthMode(capture.SessionAuthMode),
		resultBodyRuntimeAuth(capture.RuntimeAuth),
	)
}

// resultBodyRuntimeAuth maps the turn's runtime credential binding onto the MCP
// layer's view. A turn without one cannot supply result bodies.
func resultBodyRuntimeAuth(binding *RuntimeAuthBinding) *mcp.RuntimeAuth {
	if binding == nil {
		return nil
	}
	return &mcp.RuntimeAuth{UsesCodexBackend: binding.UsesCodexBackend}
}

func registerMCPToolSet(registry *tool.Registry, options *ToolRegistryOptions, tools []mcp.RuntimeToolInfo, exposure tool.Exposure) error {
	tools = mcp.NormalizeRuntimeToolsForModel(tools)
	// Rust's per-server opt-in marks every tool from the server as safe for
	// parallel tool calls (McpServerMetadata::supports_parallel_tool_calls ->
	// ToolInfo::supports_parallel_tool_calls).
	parallelByServer := mcpServerParallelToolCalls(options.MCPService, tools)
	for i := range tools {
		info := tools[i]
		// Rust #66308 keeps an encrypted MCP tool only for an allowlisted
		// host-owned Apps connector; every other encrypted tool leaves the
		// model toolset instead of being declared with plaintext parameters.
		if !mcpEncryptedToolAllowed(options, info) {
			continue
		}
		// Rust #46010: the raw result metadata is captured only when analytics is
		// enabled and the call belongs to the host-owned apps server.
		captureResultMetadata := mcpResultMetadataCaptureAllowed(options, info.ServerName)
		// Rust #62392: a direct Apps call also retains its raw result for the
		// turn's connector result-body store when the passthrough feature is on.
		captureResultBody := captureResultMetadata && mcpResultBodyCaptureAllowed(options, info.ServerName)
		var resolvedServer *mcp.ResolvedServer
		if options.MCPService != nil {
			if registration, ok := options.MCPService.ResolvedServerForServer(info.ServerName); ok {
				resolvedServer = &registration
			}
		}
		var admission func(serverName string, toolName string, callID string) error
		if options.MCPWorkBudgetCheck != nil {
			admission = func(serverName string, toolName string, callID string) error {
				if err := options.MCPWorkBudgetCheck(); err != nil {
					return tool.RespondToModel("aborted before MCP handoff: rollout budget exhausted")
				}
				return nil
			}
		}
		var directAppsToolStart func(callID string, resourceURI string)
		if info.HostOwnedApps {
			directAppsToolStart = options.MCPDirectAppsToolStartObserver
		}
		executor := mcp.NewToolExecutor(&mcp.ToolExecutorOptions{
			Service:      options.MCPService,
			ServerName:   info.ServerName,
			ServerOrigin: info.ServerOrigin,
			ToolInfo: &mcp.MCPToolInfo{
				Name:        info.Tool.Name,
				Title:       info.Tool.Title,
				Description: info.Tool.Description,
				InputSchema: info.Tool.InputSchema,
				Annotations: info.Tool.Annotations,
				Meta:        info.Meta,
			},
			Parallel:                          parallelByServer[strings.TrimSpace(info.ServerName)],
			ToolName:                          tool.NamespacedName(info.CallableNamespace, info.CallableName),
			ToolInputSchemaMaxBytes:           mcpServerToolInputSchemaMaxBytes(options.MCPService, info.ServerName),
			CodeModeInputSchemaMaxBytes:       maxIntTurn(maxIntTurn(tool.DefaultCodeModeInputSchemaMaxBytes, options.CodeModeToolInputSchemaMaxBytes), mcpServerToolInputSchemaMaxBytes(options.MCPService, info.ServerName)),
			ThreadID:                          options.ThreadID,
			TurnID:                            options.TurnID,
			RequestMeta:                       mcpRuntimeToolRequestMeta(&info),
			OpenAIFileRewriter:                options.OpenAIFileRewriter,
			OpenAIFileInputOptionalFields:     info.OpenAIFileInputOptionalFields,
			AgentPlugin:                       info.AgentPlugin,
			ConnectorID:                       info.ConnectorID,
			ConnectorName:                     info.ConnectorName,
			PluginID:                          info.PluginID,
			SafeImageDecoder:                  options.SafeImageDecoder,
			Model:                             options.Model,
			TurnMetadata:                      options.MCPTurnMetadata,
			AppsMCPProductSKU:                 options.MCPAppsProductSKU,
			TurnRootTurnID:                    options.MCPTurnRootTurnID,
			AgentMetadataRecipient:            options.MCPAgentMetadataRecipient,
			ToolRequestMetaHook:               options.MCPToolRequestMetaHook,
			SearchMCP:                         options.MCPSearch,
			ToolAdmission:                     admission,
			DirectAppsToolStartObserver:       directAppsToolStart,
			ResolvedServer:                    resolvedServer,
			TurnCyberAccessProgram:            options.MCPCyberAccessProgram,
			HostOwnedApps:                     info.HostOwnedApps,
			AuthElicitation:                   options.MCPAuthElicitation,
			ToolApproval:                      options.MCPToolApproval,
			ConfirmationPolicies:              mcpActorConfirmationPolicies(options.ModelConfirmationPolicies),
			SuppressActorConfirmationPolicies: options.SuppressActorConfirmationPolicies,
			CaptureResultMetadata:             captureResultMetadata,
			CaptureResultBody:                 captureResultBody,
			SessionID:                         options.SessionID,
			WindowID:                          options.WindowID,
			ConnectorAuthFailureObserver:      options.MCPConnectorAuthFailureObserver,
			AppsResourceLinks:                 options.MCPAppsResourceLinks,
		})
		// Rust drops a tool whose declaration cannot be built: an encrypted schema
		// that would lose its markers or exceed its budget is refused rather than
		// declared without them.
		if err := executor.DefinitionError(); err != nil {
			continue
		}
		spec := executor.Spec()
		spec.ThirdParty = true
		spec.NamespaceDescription = mcp.EffectiveMCPNamespaceDescription(info.NamespaceDescription, info.AgentPlugin)
		if spec.Search != nil && spec.Search.Source != nil {
			spec.Search.Source.Description = spec.NamespaceDescription
		}
		if exposure != "" && exposure != tool.ExposureModelVisible {
			spec.Exposure = exposure
		}
		if _, err := registry.RegisterExternal(&specOverrideExecutor{Executor: executor, spec: spec}); err != nil {
			return err
		}
	}
	return nil
}

func mcpRuntimeToolRequestMeta(info *mcp.RuntimeToolInfo) map[string]any {
	if info == nil || !mcp.IsCodexAppsMCPServerName(info.ServerName) {
		return nil
	}
	apps := map[string]any{}
	if connectorID := strings.TrimSpace(info.ConnectorID); connectorID != "" {
		apps["connector_id"] = connectorID
	}
	if invocationContext, ok := mcp.AppsInvocationContext(info); ok {
		apps["invocation_context"] = invocationContext
	}
	return map[string]any{"_codex_apps": apps}
}

// mcpActorConfirmationPolicies converts the model catalog's confirmation-policy
// documents into the MCP executor's actor metadata form (#41072). A nil input
// remains nil so the executor attaches an empty object for eligible calls.
func mcpActorConfirmationPolicies(cp *model.ConfirmationPolicies) *mcp.ActorConfirmationPolicies {
	if cp == nil {
		return nil
	}
	out := &mcp.ActorConfirmationPolicies{}
	if cp.BrowserUse != nil {
		out.BrowserUse = *cp.BrowserUse
	}
	if cp.ComputerUse != nil {
		out.ComputerUse = *cp.ComputerUse
	}
	return out
}

type specOverrideExecutor struct {
	tool.Executor
	spec tool.Spec
}

// EncryptedInputSchema forwards the wrapped MCP executor's schema so the router
// still retains the native call for an encrypted tool (Rust #66308).
func (e *specOverrideExecutor) EncryptedInputSchema() (map[string]any, bool) {
	if e == nil {
		return nil, false
	}
	provider, ok := e.Executor.(tool.EncryptedInputSchemaProvider)
	if !ok {
		return nil, false
	}
	return provider.EncryptedInputSchema()
}
func (e *specOverrideExecutor) Spec() tool.Spec {
	if e == nil {
		return tool.Spec{}
	}
	return e.spec
}

func (e *specOverrideExecutor) WaitUntilReady(ctx context.Context, invocation *tool.Invocation) error {
	if e == nil {
		return nil
	}
	waiter, ok := e.Executor.(tool.ReadinessWaiter)
	if !ok {
		return nil
	}
	return waiter.WaitUntilReady(ctx, invocation)
}

func (e *specOverrideExecutor) PreToolUsePayload(invocation *tool.Invocation) (*tool.PreToolUsePayload, bool) {
	if e == nil {
		return nil, false
	}
	provider, ok := e.Executor.(tool.PreToolUsePayloadProvider)
	if !ok {
		return nil, false
	}
	return provider.PreToolUsePayload(invocation)
}

func (e *specOverrideExecutor) PostToolUsePayload(invocation *tool.Invocation, output *tool.Output) (*tool.PostToolUsePayload, bool) {
	if e == nil {
		return nil, false
	}
	provider, ok := e.Executor.(tool.PostToolUsePayloadProvider)
	if !ok {
		return nil, false
	}
	return provider.PostToolUsePayload(invocation, output)
}

func (e *specOverrideExecutor) WithUpdatedHookInput(invocation *tool.Invocation, updatedInput any) (*tool.Invocation, error) {
	if e == nil {
		return nil, tool.RespondToModel("hook input rewrite received unsupported payload")
	}
	updater, ok := e.Executor.(tool.HookInputUpdater)
	if !ok {
		return nil, tool.RespondToModel("hook input rewrite received unsupported payload")
	}
	return updater.WithUpdatedHookInput(invocation, updatedInput)
}

func EnsureRegistry(options *ToolRegistryOptions) (*tool.Registry, error) {
	registry, err := BuildToolRegistry(options)
	if err != nil {
		return nil, fmt.Errorf("build tool registry: %w", err)
	}
	return registry, nil
}

// mcpEncryptedToolAllowed mirrors the encrypted-tool gate in Rust
// apply_mcp_tool_exposure_policy: a schema asking for encryption is declared
// only for the host-owned Apps server of an allowlisted connector, outside
// Code Mode Only strict third-party tool deferral.
func mcpEncryptedToolAllowed(options *ToolRegistryOptions, info mcp.RuntimeToolInfo) bool {
	if !jsonschema.HasEncryptedArguments(info.Tool.InputSchema) {
		return true
	}
	if options == nil || !info.HostOwnedApps {
		return false
	}
	if options.CodeModeOnlyStrictThirdPartyTools && options.ToolMode == model.ToolModeCodeModeOnly {
		return false
	}
	plugins := plugin.PluginsConfigTomlFromValues(options.PluginsConfigValues)
	return plugins.ConnectorSupportsEncryptedArguments(info.ConnectorID)
}
