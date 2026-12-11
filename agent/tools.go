package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"codex_go/tool"
)

const (
	// MultiAgentV1Namespace matches Rust's MULTI_AGENT_V1_NAMESPACE
	// (codex-rs/core/src/tools/handlers/multi_agents_spec.rs).
	MultiAgentV1Namespace = "multi_agent_v1"
	// MultiAgentV1NamespaceDescription matches Rust's
	// MULTI_AGENT_V1_NAMESPACE_DESCRIPTION: the V1 family is published to the
	// model as one namespace tool carrying this description.
	MultiAgentV1NamespaceDescription = "Tools for spawning and managing sub-agents."
	MultiAgentV2Namespace            = "collaboration"
	// MultiAgentV2NamespaceDescription matches Rust's
	// MULTI_AGENT_V2_NAMESPACE_DESCRIPTION
	// (codex-rs/core/src/tools/multi_agent_tool.rs). The host supplies it to
	// every tool published inside the V2 namespace, including the message-board
	// collaboration tools.
	MultiAgentV2NamespaceDescription = "Tools for spawning and managing sub-agents."

	// MultiAgentV1 wait timeouts mirror Rust's WaitAgentTimeoutOptions: the V1
	// surface reuses the V2 default/min/max values
	// (DEFAULT_WAIT_TIMEOUT_MS / MIN_WAIT_TIMEOUT_MS / MAX_WAIT_TIMEOUT_MS).
	MultiAgentV1DefaultWait = 30 * time.Second
	MultiAgentV1MinWait     = 10 * time.Second
	MultiAgentV1MaxWait     = time.Hour
)

// multiAgentV1SpawnInheritedModelGuidance mirrors Rust's
// SPAWN_AGENT_INHERITED_MODEL_GUIDANCE
// (codex-rs/core/src/tools/handlers/multi_agents_spec.rs:17) for the V1
// spawn_agent description. Rust shares that one constant between the V1 and V2
// spawn specs; Go keeps this V1-local copy beside the V1 executor so the change
// stands alone (the V2 copy lives in agent/tools_v2.go).
const multiAgentV1SpawnInheritedModelGuidance = "Spawned agents inherit your current model by default. Omit `model` to use that preferred default; set `model` only when an explicit override is needed."

type ToolController interface {
	SpawnAgent(ctx context.Context, args *SpawnAgentArgs) (*SpawnAgentResult, error)
	SendInput(ctx context.Context, args *SendInputArgs) (*SendInputResult, error)
	WaitAgent(ctx context.Context, args *WaitAgentArgs) (*WaitAgentResult, error)
	ResumeAgent(ctx context.Context, args *ResumeAgentArgs) (*ResumeAgentResult, error)
	CloseAgent(ctx context.Context, args *CloseAgentArgs) (*CloseAgentResult, error)
}

type MemoryToolController struct {
	mu       sync.Mutex
	nextID   int
	statuses map[string]AgentMessageStatus
	inputs   map[string][]string
}

func NewMemoryToolController() *MemoryToolController {
	return &MemoryToolController{
		statuses: map[string]AgentMessageStatus{},
		inputs:   map[string][]string{},
	}
}

type SpawnAgentArgs struct {
	TaskName        string  `json:"task_name,omitempty"`
	Message         *string `json:"message,omitempty"`
	Items           []any   `json:"items,omitempty"`
	AgentType       *string `json:"agent_type,omitempty"`
	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`
	// ServiceTier selects the child's tier for this spawn only (Rust #63376).
	// It is honored only when the exposing config enables the argument.
	ServiceTier *string `json:"service_tier,omitempty"`
	ForkContext bool    `json:"fork_context,omitempty"`
	ForkTurns   *string `json:"fork_turns,omitempty"`

	ResolvedRole          string   `json:"-"`
	NicknameCandidates    []string `json:"-"`
	DeveloperInstructions *string  `json:"-"`
	Plaintext             bool     `json:"-"`
	// DisabledPluginIDs is the spawning turn's explicit plugin selection.
	// Omission inherits that turn's current choices; an empty list overrides.
	DisabledPluginIDs *[]string `json:"-"`
}

type SpawnAgentResult struct {
	AgentID  string  `json:"agent_id"`
	TaskName string  `json:"task_name,omitempty"`
	Nickname *string `json:"nickname,omitempty"`
	// Model and ReasoningEffort are the child's resolved startup settings
	// (Rust #51463). They are internal: the started sub-agent activity reports
	// them but they are not part of the model-visible spawn result.
	Model           string `json:"-"`
	ReasoningEffort string `json:"-"`
}

type SendInputArgs struct {
	Target    string  `json:"target"`
	Message   *string `json:"message,omitempty"`
	Items     []any   `json:"items,omitempty"`
	Interrupt bool    `json:"interrupt,omitempty"`
}

type SendInputResult struct {
	SubmissionID string `json:"submission_id"`
}

type WaitAgentArgs struct {
	Targets   []string `json:"targets,omitempty"`
	TimeoutMS *int64   `json:"timeout_ms,omitempty"`
}

type WaitAgentResult struct {
	Status   map[string]AgentMessageStatus `json:"status"`
	TimedOut bool                          `json:"timed_out"`
}

type ResumeAgentArgs struct {
	ID string `json:"id"`
}

type ResumeAgentResult struct {
	Status AgentMessageStatus `json:"status"`
}

type CloseAgentArgs struct {
	Target string `json:"target"`
}

type CloseAgentResult struct {
	PreviousStatus AgentMessageStatus `json:"previous_status"`
	// ShutdownReport carries the cleanup failures observed while shutting down
	// the target's agent tree (Rust #51515 AgentTreeShutdownReport). It is
	// omitted when the tree shut down cleanly.
	ShutdownReport *AgentTreeShutdownReport `json:"shutdown_report,omitempty"`
}

func (c *MemoryToolController) SpawnAgent(ctx context.Context, args *SpawnAgentArgs) (*SpawnAgentResult, error) {
	_ = ctx
	if c == nil {
		c = NewMemoryToolController()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	c.nextID++
	id := fmt.Sprintf("agent-%d", c.nextID)
	nickname := fmt.Sprintf("Agent %d", c.nextID)
	c.statuses[id] = AgentMessageStatus{Kind: AgentMessageStatusRunning}
	if args != nil && args.Message != nil {
		c.inputs[id] = append(c.inputs[id], *args.Message)
	}
	taskName := ""
	if args != nil && strings.TrimSpace(args.TaskName) != "" {
		taskName = "/root/" + strings.TrimSpace(args.TaskName)
	}
	return &SpawnAgentResult{AgentID: id, TaskName: taskName, Nickname: &nickname}, nil
}

func (c *MemoryToolController) SendInput(ctx context.Context, args *SendInputArgs) (*SendInputResult, error) {
	_ = ctx
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	if c == nil {
		c = NewMemoryToolController()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	target := normalizeAgentTarget(args.Target)
	if _, ok := c.statuses[target]; !ok {
		c.statuses[target] = AgentMessageStatus{Kind: AgentMessageStatusNotFound}
	}
	if args.Message != nil {
		c.inputs[target] = append(c.inputs[target], *args.Message)
	}
	return &SendInputResult{SubmissionID: "submission-" + target}, nil
}

func (c *MemoryToolController) WaitAgent(ctx context.Context, args *WaitAgentArgs) (*WaitAgentResult, error) {
	if args == nil {
		args = &WaitAgentArgs{}
	}
	if args.TimeoutMS != nil && *args.TimeoutMS > 0 {
		timer := time.NewTimer(time.Duration(*args.TimeoutMS) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if c == nil {
		c = NewMemoryToolController()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	status := map[string]AgentMessageStatus{}
	targets := args.Targets
	if len(targets) == 0 {
		for id := range c.statuses {
			targets = append(targets, id)
		}
	}
	for _, target := range targets {
		id := normalizeAgentTarget(target)
		value, ok := c.statuses[id]
		if !ok {
			value = AgentMessageStatus{Kind: AgentMessageStatusNotFound}
		}
		status[id] = value
	}
	return &WaitAgentResult{Status: status, TimedOut: false}, nil
}

func (c *MemoryToolController) ResumeAgent(ctx context.Context, args *ResumeAgentArgs) (*ResumeAgentResult, error) {
	_ = ctx
	if args == nil || strings.TrimSpace(args.ID) == "" {
		return nil, fmt.Errorf("id is required")
	}
	if c == nil {
		c = NewMemoryToolController()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	id := normalizeAgentTarget(args.ID)
	status, ok := c.statuses[id]
	if !ok {
		status = AgentMessageStatus{Kind: AgentMessageStatusNotFound}
	} else if status.IsFinal() {
		status = AgentMessageStatus{Kind: AgentMessageStatusRunning}
		c.statuses[id] = status
	}
	return &ResumeAgentResult{Status: status}, nil
}

func (c *MemoryToolController) CloseAgent(ctx context.Context, args *CloseAgentArgs) (*CloseAgentResult, error) {
	_ = ctx
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	if c == nil {
		c = NewMemoryToolController()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	id := normalizeAgentTarget(args.Target)
	previous, ok := c.statuses[id]
	if !ok {
		previous = AgentMessageStatus{Kind: AgentMessageStatusNotFound}
	} else {
		c.statuses[id] = AgentMessageStatus{Kind: AgentMessageStatusShutdown}
	}
	return &CloseAgentResult{PreviousStatus: previous}, nil
}

func (c *MemoryToolController) SetStatus(agentID string, status AgentMessageStatus) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	c.statuses[normalizeAgentTarget(agentID)] = status
}

func (c *MemoryToolController) ensure() {
	if c.statuses == nil {
		c.statuses = map[string]AgentMessageStatus{}
	}
	if c.inputs == nil {
		c.inputs = map[string][]string{}
	}
}

type MultiAgentToolKind string

const (
	MultiAgentToolSpawn  MultiAgentToolKind = "spawn_agent"
	MultiAgentToolSend   MultiAgentToolKind = "send_input"
	MultiAgentToolWait   MultiAgentToolKind = "wait_agent"
	MultiAgentToolResume MultiAgentToolKind = "resume_agent"
	MultiAgentToolClose  MultiAgentToolKind = "close_agent"
)

type MultiAgentToolExecutor struct {
	kind             MultiAgentToolKind
	controller       ToolController
	exposure         tool.Exposure
	spawnDescription string
	// exposeServiceTier adds the optional `service_tier` spawn argument
	// (Rust #63376). Off unless `multi_agent_v2.expose_spawn_agent_service_tier`
	// is enabled.
	exposeServiceTier bool
}

func NewMultiAgentToolExecutor(kind MultiAgentToolKind, controller ToolController) *MultiAgentToolExecutor {
	if controller == nil {
		controller = NewMemoryToolController()
	}
	return &MultiAgentToolExecutor{kind: kind, controller: controller}
}

func RegisterMultiAgentHandlers(registry *tool.Registry, controller ToolController, exposure tool.Exposure) error {
	return RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{Controller: controller, Exposure: exposure})
}

type MultiAgentHandlerOptions struct {
	Controller       ToolController
	Exposure         tool.Exposure
	Version          MultiAgentVersion
	Namespace        string
	UsageHintText    *string
	Roles            map[string]RoleConfig
	Defaults         SpawnDefaults
	DisableWaitAgent bool
	// DisableDirectMessage omits the V2 send_message/followup_task tools
	// (Rust #47540 `features.multi_agent_v2.disable_direct_message`).
	DisableDirectMessage bool
	// DisableDelegation omits spawn_agent from a V3 tree whose model does not
	// allow delegation. The worker still reports results with send_message and
	// releases its slot with stop_agent (Rust #65076 model_allows_delegation).
	DisableDelegation bool
	// CatalogMultiAgentVersion is the multi-agent version the active model
	// catalog declares. V3 selects its own tool descriptions unless the catalog
	// declares V3 and supplies an override (Rust #65076).
	CatalogMultiAgentVersion  MultiAgentVersion
	WaitDefault               time.Duration
	WaitMin                   time.Duration
	WaitMax                   time.Duration
	WaitConfigured            bool
	HideSpawnMetadata         bool
	ExposeSpawnModelOverrides bool
	// ExposeSpawnServiceTier exposes the optional `service_tier` spawn argument
	// (Rust #63376 `multi_agent_v2.expose_spawn_agent_service_tier`).
	ExposeSpawnServiceTier bool
	// ToolOverrides carries the catalog's per-tool Multi-Agent V2 overrides
	// (Rust ModelMessages::multi_agent_tool_*, #46505), keyed by the tool's
	// stable name (`spawn_agent`, `send_message`, `followup_task`, `wait_agent`,
	// `interrupt_agent`, `list_agents`).
	ToolOverrides map[string]MultiAgentToolOverride
	// ToolOverrideStore, when set, supplies the overrides instead of
	// ToolOverrides and can be replaced when a mid-turn model change selects a
	// different catalog (Rust #46505 step settings).
	ToolOverrideStore *MultiAgentToolOverrideStore
	// GuardianNativeMultiAgentReview opts state-changing MAv2 calls into
	// synchronous Guardian review (Rust #57451).
	GuardianNativeMultiAgentReview bool
	// WakeOnAgentMessages describes the V2 send_message wake behavior when the
	// wake_on_agent_messages feature is enabled (Rust #67139).
	WakeOnAgentMessages bool
	// ListAgentModels, when set, supplies the `list_agent_models` output
	// (Rust #66478). The caller provides it only when the model-catalog lookup
	// feature is enabled, because the catalog lives outside this package.
	ListAgentModels func() string
}

// MultiAgentToolOverride carries one Multi-Agent V2 tool's catalog overrides:
// a replacement description and a JSON-encoded replacement parameter schema.
type MultiAgentToolOverride struct {
	Description *string
	Parameters  *string
}

// MultiAgentToolOverrideStore holds a turn's per-tool Multi-Agent V2 catalog
// overrides. The tool specifications read it on every Spec call, so replacing
// the catalog after a mid-turn model change refreshes their schemas on the next
// sampling step (Rust #46505).
type MultiAgentToolOverrideStore struct {
	mu        sync.RWMutex
	overrides map[string]MultiAgentToolOverride
}

// NewMultiAgentToolOverrideStore returns a store holding overrides.
func NewMultiAgentToolOverrideStore(overrides map[string]MultiAgentToolOverride) *MultiAgentToolOverrideStore {
	return &MultiAgentToolOverrideStore{overrides: overrides}
}

// Replace swaps the stored catalog overrides.
func (s *MultiAgentToolOverrideStore) Replace(overrides map[string]MultiAgentToolOverride) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrides = overrides
}

// Get returns the override for a tool name.
func (s *MultiAgentToolOverrideStore) Get(toolName string) (MultiAgentToolOverride, bool) {
	if s == nil {
		return MultiAgentToolOverride{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	override, ok := s.overrides[toolName]
	return override, ok
}

// MultiAgentV2ToolNames lists the Multi-Agent V2 tools whose catalog overrides
// apply, in Rust's spec_plan registration order.
var MultiAgentV2ToolNames = []string{
	"spawn_agent",
	"send_message",
	"followup_task",
	"wait_agent",
	"interrupt_agent",
	"stop_agent",
	"list_agents",
}

type SpawnDefaults struct {
	Model                 string
	ReasoningEffort       string
	DeveloperInstructions *string
}

func RegisterMultiAgentHandlersWithOptions(registry *tool.Registry, options *MultiAgentHandlerOptions) error {
	if registry == nil {
		return fmt.Errorf("%w: registry is nil", tool.ErrToolInvalidCall)
	}
	if options == nil {
		options = &MultiAgentHandlerOptions{}
	}
	if options.Version.UsesV2Runtime() {
		return registerMultiAgentV2Handlers(registry, options)
	}
	controller := options.Controller
	if len(options.Roles) > 0 || options.Defaults != (SpawnDefaults{}) {
		controller = NewRoleAwareToolController(controller, options.Roles, options.Defaults)
	}
	// Rust #66478 registers the plain `list_agent_models` tool for a V1 tree
	// whenever the catalog lookup feature is enabled.
	if options.ListAgentModels != nil {
		if err := registry.Register(&listAgentModelsExecutor{listing: options.ListAgentModels}); err != nil {
			return err
		}
	}
	for _, kind := range []MultiAgentToolKind{MultiAgentToolSpawn, MultiAgentToolSend, MultiAgentToolWait, MultiAgentToolResume, MultiAgentToolClose} {
		if kind == MultiAgentToolWait && options.DisableWaitAgent {
			continue
		}
		executor := NewMultiAgentToolExecutor(kind, controller)
		executor.exposure = options.Exposure
		executor.exposeServiceTier = options.ExposeSpawnServiceTier
		if kind == MultiAgentToolSpawn && len(options.Roles) > 0 {
			executor.spawnDescription = NewRoleResolver(map[string]RoleConfig{}).SpawnToolDescription(options.Roles)
		}
		if err := registry.Register(executor); err != nil {
			return err
		}
	}
	return nil
}

func (e *MultiAgentToolExecutor) Spec() tool.Spec {
	spec := multiAgentToolSpec(e.kind)
	if e.kind == MultiAgentToolSpawn && e.exposeServiceTier {
		if properties, ok := spec.InputSchema["properties"].(map[string]any); ok {
			properties["service_tier"] = spawnServiceTierSchema()
		}
	}
	if e.kind == MultiAgentToolSpawn && strings.TrimSpace(e.spawnDescription) != "" {
		spec.Description += "\n\n" + e.spawnDescription
	}
	if e.kind == MultiAgentToolSpawn {
		// Rust #26114 gates the V1 guidance only on
		// hide_agent_type_model_reasoning (multi_agents_spec.rs:76-77), and the
		// Go V1 registry never hides the spawn metadata
		// (MultiAgentHandlerOptions.HideSpawnMetadata is consumed by the V2
		// executors alone), so the inherited-model guidance always applies here
		// and matches Rust's hide=false rendering.
		spec.Description += "\n\n" + multiAgentV1SpawnInheritedModelGuidance
	}
	spec.Exposure = e.exposure
	if spec.Exposure == tool.ExposureDiscoverable {
		spec.Search = &tool.SearchInfo{
			Text:   multiAgentSearchText(e.kind),
			Source: &tool.SearchSourceInfo{Name: "Multi-agent tools", Description: "Spawn and manage sub-agents."},
		}
	}
	return spec
}

func (e *MultiAgentToolExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	if e == nil || e.controller == nil {
		return nil, fmt.Errorf("%w: multi-agent controller is nil", tool.ErrToolInvalidCall)
	}
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("multi-agent handler received unsupported payload")
	}
	var result any
	var err error
	switch e.kind {
	case MultiAgentToolSpawn:
		var args SpawnAgentArgs
		if err := invocation.DecodeArguments(&args); err != nil {
			return nil, err
		}
		args.Plaintext = plaintextCollaborationInvocation(invocation)
		result, err = e.controller.SpawnAgent(ctx, &args)
	case MultiAgentToolSend:
		var args SendInputArgs
		if err := invocation.DecodeArguments(&args); err != nil {
			return nil, err
		}
		result, err = e.controller.SendInput(ctx, &args)
	case MultiAgentToolWait:
		var args WaitAgentArgs
		if err := invocation.DecodeArguments(&args); err != nil {
			return nil, err
		}
		result, err = e.controller.WaitAgent(ctx, &args)
	case MultiAgentToolResume:
		var args ResumeAgentArgs
		if err := invocation.DecodeArguments(&args); err != nil {
			return nil, err
		}
		result, err = e.controller.ResumeAgent(ctx, &args)
	case MultiAgentToolClose:
		var args CloseAgentArgs
		if err := invocation.DecodeArguments(&args); err != nil {
			return nil, err
		}
		result, err = e.controller.CloseAgent(ctx, &args)
	default:
		err = fmt.Errorf("unknown multi-agent tool %q", e.kind)
	}
	if err != nil {
		var callErr *tool.FunctionCallError
		if tool.AsFunctionCallError(err, &callErr) {
			return nil, callErr
		}
		return nil, tool.RespondToModel(err.Error())
	}
	body, err := json.Marshal(result)
	if err != nil {
		return nil, tool.RespondToModel(fmt.Sprintf("failed to serialize multi-agent result: %v", err))
	}
	return &tool.Output{Success: true, Body: string(body), Data: map[string]any{"result": result}, LogPreview: string(body)}, nil
}

func plaintextCollaborationInvocation(invocation *tool.Invocation) bool {
	if invocation == nil {
		return false
	}
	// Rust #55633: a Code Mode collaboration call is classified as plaintext
	// so its message receives the same plaintext context wrapper as a direct
	// plaintext delivery, with sender and recipient attribution.
	switch invocation.Source {
	case "direct_plaintext_message", tool.InvocationSourceCodeMode:
		return true
	default:
		return false
	}
}

func (e *MultiAgentToolExecutor) PreToolUsePayload(invocation *tool.Invocation) (*tool.PreToolUsePayload, bool) {
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, false
	}
	return &tool.PreToolUsePayload{
		ToolName:  multiAgentHookToolName(e.kind),
		ToolInput: multiAgentHookInput(invocation.Payload.Arguments),
	}, true
}

func (e *MultiAgentToolExecutor) PostToolUsePayload(invocation *tool.Invocation, output *tool.Output) (*tool.PostToolUsePayload, bool) {
	if invocation == nil || output == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, false
	}
	return &tool.PostToolUsePayload{
		ToolName:     multiAgentHookToolName(e.kind),
		ToolUseID:    firstNonEmptyAgentString(output.CallID, invocation.CallID),
		ToolInput:    multiAgentHookInput(invocation.Payload.Arguments),
		ToolResponse: outputHookResponse(output),
	}, true
}

func (e *MultiAgentToolExecutor) WithUpdatedHookInput(invocation *tool.Invocation, updatedInput any) (*tool.Invocation, error) {
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("multi-agent hook input rewrite received unsupported payload")
	}
	data, err := json.Marshal(updatedInput)
	if err != nil {
		return nil, tool.RespondToModel(fmt.Sprintf("failed to serialize rewritten multi-agent arguments: %v", err))
	}
	updated := *invocation
	updated.Payload.Arguments = string(data)
	return &updated, nil
}

func multiAgentToolSpec(kind MultiAgentToolKind) tool.Spec {
	name := tool.NamespacedName(MultiAgentV1Namespace, string(kind))
	// Rust publishes the V1 family as a single namespace tool
	// (multi_agents_spec.rs `ToolSpec::Namespace`), so every member spec
	// carries the namespace description that decorates the merged namespace.
	spec := tool.Spec{Name: name, NamespaceDescription: MultiAgentV1NamespaceDescription}
	switch kind {
	case MultiAgentToolSpawn:
		spec.Description = "Spawns a sub-agent to work on a task."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			"message":          map[string]any{"type": "string", "description": "Initial task message."},
			"items":            map[string]any{"type": "array", "description": "Optional structured input items.", "items": map[string]any{}},
			"agent_type":       map[string]any{"type": "string", "description": "Optional configured agent role."},
			"model":            map[string]any{"type": "string", "description": "Optional model override."},
			"reasoning_effort": map[string]any{"type": "string", "description": "Optional reasoning effort override."},
			"fork_context":     map[string]any{"type": "boolean", "description": "Whether to include the parent context."},
			// Rust's multi-agent handlers do not override
			// `supports_parallel_tool_calls`, so spawning stays serial.
		}, nil)
		spec.Parallel = false
	case MultiAgentToolSend:
		spec.Description = "Sends input to an existing sub-agent."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			"target":    map[string]any{"type": "string", "description": "Agent id."},
			"message":   map[string]any{"type": "string", "description": "Message to send."},
			"items":     map[string]any{"type": "array", "description": "Optional structured input items.", "items": map[string]any{}},
			"interrupt": map[string]any{"type": "boolean", "description": "Interrupt the target first."},
		}, []string{"target"})
	case MultiAgentToolWait:
		spec.Description = "Waits for one or more sub-agents and reports status."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			"targets":    map[string]any{"type": "array", "description": "Agent ids to wait on. Pass multiple ids to wait for whichever finishes first.", "items": map[string]any{"type": "string"}},
			"timeout_ms": map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("Timeout in milliseconds. Defaults to %d, min %d, max %d. Prefer longer waits (minutes) to avoid busy polling.", MultiAgentV1DefaultWait.Milliseconds(), MultiAgentV1MinWait.Milliseconds(), MultiAgentV1MaxWait.Milliseconds())},
		}, []string{"targets"})
	case MultiAgentToolResume:
		spec.Description = "Resumes a closed sub-agent."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			"id": map[string]any{"type": "string", "description": "Agent id."},
		}, []string{"id"})
	case MultiAgentToolClose:
		spec.Description = "Closes a sub-agent."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			"target": map[string]any{"type": "string", "description": "Agent id."},
		}, []string{"target"})
	default:
		return spec
	}
	return spec
}

// spawnServiceTierSchema mirrors Rust #63376 `spawn_service_tier_schema`.
func spawnServiceTierSchema() map[string]any {
	return map[string]any{
		"type":        "string",
		"description": "Service tier override for this agent. Use `default` or a tier supported by its model. Omit unless explicitly requested.",
	}
}

func multiAgentObjectSchema(properties map[string]any, required []string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if required != nil {
		requiredValues := make([]any, len(required))
		for i := range required {
			requiredValues[i] = required[i]
		}
		schema["required"] = requiredValues
	}
	return schema
}

func multiAgentHookToolName(kind MultiAgentToolKind) *tool.HookToolName {
	if kind == MultiAgentToolSpawn {
		return &tool.HookToolName{Name: string(kind), MatcherAliases: []string{"Agent"}}
	}
	return &tool.HookToolName{Name: MultiAgentV1Namespace + "." + string(kind)}
}

func multiAgentSearchText(kind MultiAgentToolKind) string {
	switch kind {
	case MultiAgentToolSpawn:
		return "spawn_agent spawn agent subagent sub-agent delegate delegation parallel work worker explorer fork model reasoning"
	case MultiAgentToolSend:
		return "send_input send message existing agent subagent follow up interrupt redirect queue target"
	case MultiAgentToolWait:
		return "wait_agent wait agent subagent status final result complete timeout targets"
	case MultiAgentToolResume:
		return "resume_agent resume reopen closed agent subagent thread id target"
	case MultiAgentToolClose:
		return "close_agent close shutdown stop agent subagent thread status target"
	default:
		return string(kind)
	}
}

func multiAgentHookInput(arguments string) any {
	if strings.TrimSpace(arguments) == "" {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal([]byte(arguments), &value); err != nil {
		return arguments
	}
	return value
}

func outputHookResponse(output *tool.Output) any {
	if output == nil {
		return nil
	}
	if output.Data != nil {
		if value, ok := output.Data["result"]; ok {
			return value
		}
		return output.Data
	}
	return output.Body
}

func normalizeAgentTarget(target string) string {
	return strings.TrimPrefix(strings.TrimSpace(target), "/")
}

func firstNonEmptyAgentString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

var _ tool.Executor = (*MultiAgentToolExecutor)(nil)
var _ tool.PreToolUsePayloadProvider = (*MultiAgentToolExecutor)(nil)
var _ tool.PostToolUsePayloadProvider = (*MultiAgentToolExecutor)(nil)
var _ tool.HookInputUpdater = (*MultiAgentToolExecutor)(nil)
