package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"codex_go/jsonschema"
	"codex_go/tool"
)

const (
	MultiAgentV2DefaultWait = 30 * time.Second
	MultiAgentV2MinWait     = 10 * time.Second
	MultiAgentV2MaxWait     = time.Hour
)

// multiAgentV2SpawnInheritedModelGuidance mirrors the V2 half of Rust's
// SPAWN_AGENT_INHERITED_MODEL_GUIDANCE
// (codex-rs/core/src/tools/handlers/multi_agents_spec.rs:17): the spawn_agent
// description states that spawned agents inherit the current model by default
// whenever the model overrides are exposed and the spawn metadata is not
// hidden (Rust #26114, re-gated by #49786 for the model-catalog-in-context
// variant, which has no Go carrier because that feature is unwired here).
const multiAgentV2SpawnInheritedModelGuidance = "Spawned agents inherit your current model by default. Do not set the `model` field unless the user explicitly asks for a different model."

var multiAgentV2TaskNamePattern = regexp.MustCompile(`^[a-z0-9_]+$`)

type V2ToolController interface {
	ToolController
	SendMessage(context.Context, *SendMessageArgs) error
	FollowupTask(context.Context, *FollowupTaskArgs) error
	WaitForActivity(context.Context, *WaitForActivityArgs) (*WaitForActivityResult, error)
	InterruptAgent(context.Context, *InterruptAgentArgs) (*InterruptAgentResult, error)
	ListAgents(context.Context, *ListAgentsArgs) ([]LiveAgent, error)
}

type SendMessageArgs struct {
	Target    string `json:"target"`
	Message   string `json:"message"`
	Plaintext bool   `json:"-"`

	ResolvedThreadID string `json:"-"`
	ResolvedPath     string `json:"-"`
	// WakeWorker mirrors Rust #64750's MessageDeliveryMode::WakeWorker: a V3
	// send_message starts a turn in an idle non-root worker's existing
	// conversation while still rendering the delivery as ordinary mail.
	WakeWorker bool `json:"-"`
}

type FollowupTaskArgs struct {
	Target    string `json:"target"`
	Message   string `json:"message"`
	Plaintext bool   `json:"-"`

	ResolvedThreadID string `json:"-"`
	ResolvedPath     string `json:"-"`
}

type WaitForActivityArgs struct {
	TimeoutMS *int64 `json:"timeout_ms,omitempty"`
}

type WaitForActivityResult struct {
	Message  string `json:"message"`
	TimedOut bool   `json:"timed_out"`
}

type InterruptAgentArgs struct {
	Target string `json:"target"`

	ResolvedThreadID string `json:"-"`
	ResolvedPath     string `json:"-"`
	// Stop requests Rust #65061's `stop_agent` semantics: a V3 caller waits for
	// the interrupted turn to release its execution slot. It is never part of
	// the tool arguments.
	Stop bool `json:"-"`
}

type InterruptAgentResult struct {
	PreviousStatus any `json:"previous_status"`
}

type ListAgentsArgs struct {
	PathPrefix *string `json:"path_prefix,omitempty"`
}

type ListedAgent struct {
	AgentName   string `json:"agent_name"`
	AgentStatus any    `json:"agent_status"`
}

// LiveAgent mirrors Rust agent::types::LiveAgent (#46553): the control plane
// reports the live record (thread id, spawn metadata, and status) and the
// list_agents tool handler formats it for the model.
type LiveAgent struct {
	ThreadID string
	Metadata Metadata
	Status   AgentMessageStatus
}

type ListAgentsResult struct {
	Agents []ListedAgent `json:"agents"`
}

// multiAgentV3SendMessageDescription is Rust #64750's V3 send_message
// description: the tool resumes an idle worker instead of only queueing mail.
const multiAgentV3SendMessageDescription = "Send a message to an agent. An idle worker starts a new turn in its existing conversation. Messages to /root follow its wake policy."

// Rust #65076: V3 workers report results through messages and release their
// slot explicitly, so the V3 catalog describes those delivery rules instead of
// the V2 automatic-result promises.
const (
	multiAgentV3SpawnAgentDescription = "Spawn a worker to handle the specified task. Its canonical path is your path followed by its task name. Workers report results using send_message. Use fork_turns to choose how much history they inherit."
	multiAgentV3WaitAgentDescription  = "Wait for a message or a failure notification. The wait also ends on new user input or timeout. Reports which event ended the wait. Workers send their results with send_message."
)

type multiAgentV2ToolKind string

const (
	multiAgentV2Spawn     multiAgentV2ToolKind = "spawn_agent"
	multiAgentV2Send      multiAgentV2ToolKind = "send_message"
	multiAgentV2Followup  multiAgentV2ToolKind = "followup_task"
	multiAgentV2Wait      multiAgentV2ToolKind = "wait_agent"
	multiAgentV2Interrupt multiAgentV2ToolKind = "interrupt_agent"
	multiAgentV2Stop      multiAgentV2ToolKind = "stop_agent"
	multiAgentV2List      multiAgentV2ToolKind = "list_agents"
)

type multiAgentV2ToolExecutor struct {
	kind                      multiAgentV2ToolKind
	version                   MultiAgentVersion
	controller                V2ToolController
	exposure                  tool.Exposure
	namespace                 string
	usageHintText             *string
	waitMin                   time.Duration
	waitMax                   time.Duration
	waitDefault               time.Duration
	hideSpawnMetadata         bool
	exposeSpawnModelOverrides bool
	exposeSpawnServiceTier    bool
	// guardianNativeMultiAgentReview opts state-changing MAv2 calls into
	// synchronous Guardian review (Rust #57451).
	guardianNativeMultiAgentReview bool
	// toolOverrides carries the catalog's per-tool overrides (Rust #46505).
	toolOverrides map[string]MultiAgentToolOverride
	// overrideStore carries the turn's live catalog overrides when a mid-turn
	// model change may replace them (Rust #46505).
	overrideStore *MultiAgentToolOverrideStore
	// catalogVersion is the multi-agent version the active model catalog
	// declares; V3 keeps its own descriptions unless the catalog declares V3
	// and supplies an override (Rust #65076).
	catalogVersion MultiAgentVersion
	// wakeOnAgentMessages selects the V2 send_message description that names the
	// configured wake behavior (Rust #67139).
	wakeOnAgentMessages bool
}

// descriptionFor selects one tool's description. V3 replaces the catalog text
// for its own delivery rules unless the catalog declares V3 and overrides it
// (Rust #65076's `description` closure in add_collaboration_tools).
func (e *multiAgentV2ToolExecutor) descriptionFor(toolName string, bundled string, v3 string) string {
	override, ok := e.overrideFor(toolName)
	if ok && override.Description != nil && (e.version != VersionV3 || e.catalogVersion == VersionV3) {
		return *override.Description
	}
	if e.version == VersionV3 && v3 != "" {
		return v3
	}
	return bundled
}

// overrideFor returns the catalog override for a tool, preferring the live
// store so a mid-turn model change reaches the next step's schema.
func (e *multiAgentV2ToolExecutor) overrideFor(toolName string) (MultiAgentToolOverride, bool) {
	if e != nil && e.overrideStore != nil {
		return e.overrideStore.Get(toolName)
	}
	if e == nil {
		return MultiAgentToolOverride{}, false
	}
	override, ok := e.toolOverrides[toolName]
	return override, ok
}

// NativeReviewRequired mirrors Rust #58040: with native MAv2 history enabled,
// state-changing calls in the configured namespace are reviewed before
// dispatch, and the registry captures that policy when the tool is registered.
func (e *multiAgentV2ToolExecutor) NativeReviewRequired() bool {
	if e == nil || !e.guardianNativeMultiAgentReview {
		return false
	}
	namespace := e.namespace
	if namespace == "" {
		namespace = MultiAgentV2Namespace
	}
	return tool.IsStateChangingMultiAgentTool(tool.NamespacedName(namespace, string(e.kind)), &namespace)
}

// ObservesSendFailure mirrors Rust #65025's trusted `send_message` check: a
// failed native send must reach the V3 worker's self-stop signal.
func (e *multiAgentV2ToolExecutor) ObservesSendFailure() bool {
	return e != nil && e.kind == multiAgentV2Send
}

// RequiresGuardianReview mirrors Rust MultiAgentV2ToolOverrides for callers
// that still query the executor directly.
func (e *multiAgentV2ToolExecutor) RequiresGuardianReview(*tool.Invocation) bool {
	return e.NativeReviewRequired()
}

func registerMultiAgentV2Handlers(registry *tool.Registry, options *MultiAgentHandlerOptions) error {
	controller := options.Controller
	if len(options.Roles) > 0 || options.Defaults != (SpawnDefaults{}) {
		controller = NewRoleAwareToolController(controller, options.Roles, options.Defaults)
	}
	v2, ok := controller.(V2ToolController)
	if !ok {
		return fmt.Errorf("%w: multi-agent v2 controller is unavailable", tool.ErrToolInvalidCall)
	}
	namespace := strings.TrimSpace(options.Namespace)
	if namespace == "" {
		namespace = MultiAgentV2Namespace
	}
	waitMin, waitMax, waitDefault := options.WaitMin, options.WaitMax, options.WaitDefault
	if !options.WaitConfigured && waitMin <= 0 {
		waitMin = MultiAgentV2MinWait
	}
	if !options.WaitConfigured && waitMax <= 0 {
		waitMax = MultiAgentV2MaxWait
	}
	if !options.WaitConfigured && waitDefault <= 0 {
		waitDefault = MultiAgentV2DefaultWait
	}
	kinds := make([]multiAgentV2ToolKind, 0, 7)
	// Rust #65076: a V3 worker whose model does not allow delegation still
	// reports results and stops itself, so only spawn_agent disappears.
	if !options.DisableDelegation {
		kinds = append(kinds, multiAgentV2Spawn)
	}
	// Rust #47540: disable_direct_message omits send_message and followup_task
	// while preserving spawning, automatic child results and management tools.
	// Rust #65076: a V3 worker reports results with send_message, so V3 keeps it
	// even when direct messages are disabled. Rust #64750: followup_task
	// disappears with the V3 tree.
	if !options.DisableDirectMessage || options.Version == VersionV3 {
		kinds = append(kinds, multiAgentV2Send)
		if options.Version != VersionV3 {
			kinds = append(kinds, multiAgentV2Followup)
		}
	}
	if !options.DisableWaitAgent {
		kinds = append(kinds, multiAgentV2Wait)
	}
	// Rust #65061: V3 exposes `stop_agent` instead of `interrupt_agent`, so the
	// caller can wait for the stopped worker's slot release.
	if options.Version == VersionV3 {
		kinds = append(kinds, multiAgentV2Stop)
	} else {
		kinds = append(kinds, multiAgentV2Interrupt)
	}
	kinds = append(kinds, multiAgentV2List)
	for _, kind := range kinds {
		if err := registry.Register(&multiAgentV2ToolExecutor{
			kind: kind, version: options.Version, controller: v2, exposure: options.Exposure, namespace: namespace,
			usageHintText: options.UsageHintText,
			waitMin:       waitMin, waitMax: waitMax, waitDefault: waitDefault, hideSpawnMetadata: options.HideSpawnMetadata,
			exposeSpawnModelOverrides:      options.ExposeSpawnModelOverrides,
			exposeSpawnServiceTier:         options.ExposeSpawnServiceTier,
			guardianNativeMultiAgentReview: options.GuardianNativeMultiAgentReview,
			wakeOnAgentMessages:            options.WakeOnAgentMessages,
			toolOverrides:                  options.ToolOverrides,
			overrideStore:                  options.ToolOverrideStore,
			catalogVersion:                 options.CatalogMultiAgentVersion,
		}); err != nil {
			return err
		}
	}
	// Rust #66478: on-demand catalog lookup replaces embedding the choices in
	// the spawn_agent schema, but only when the spawn overrides are exposed.
	if options.ListAgentModels != nil && options.ExposeSpawnModelOverrides {
		if err := registry.Register(&listAgentModelsExecutor{
			exposure: options.Exposure,
			listing:  options.ListAgentModels,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *multiAgentV2ToolExecutor) Spec() tool.Spec {
	namespace := e.namespace
	if namespace == "" {
		namespace = MultiAgentV2Namespace
	}
	spec := tool.Spec{
		Name:                 tool.NamespacedName(namespace, string(e.kind)),
		Exposure:             e.exposure,
		NamespaceDescription: MultiAgentV2NamespaceDescription,
	}
	if spec.Exposure == "" {
		spec.Exposure = tool.ExposureModelVisible
	}
	switch e.kind {
	case multiAgentV2Spawn:
		// Rust's spawn_agent handler replaces the bundled static text with the
		// catalog description while keeping runtime guidance (Rust #46297):
		// missing/null keeps the bundled text, an empty string suppresses the
		// static text, and the usage hint is appended either way. V3 selects
		// its own delivery guidance unless the catalog declares V3 (#65076).
		spec.Description = e.descriptionFor(
			string(e.kind),
			"Spawns an agent to work on the specified task. The new agent's canonical task name will be provided to it along with the message.",
			multiAgentV3SpawnAgentDescription,
		)
		// Rust #26114: state the inherited-model default whenever the model
		// overrides are exposed and the spawn metadata is not hidden. Rust
		// composes this into the description before the usage hint, so the
		// hint stays last (multi_agents_spec.rs:117-124).
		if e.exposeSpawnModelOverrides && !e.hideSpawnMetadata {
			spec.Description += "\n\n" + multiAgentV2SpawnInheritedModelGuidance
		}
		if e.usageHintText != nil && strings.TrimSpace(*e.usageHintText) != "" {
			// Rust appends the configured multi_agent_v2.usage_hint_text to the
			// spawn_agent tool description.
			spec.Description += "\n\n" + strings.TrimSpace(*e.usageHintText)
		}
		// Rust #51329: only `none` and `all` are described for `fork_turns`, and the
		// agent type applies regardless of how much history is inherited, so the old
		// "set fork_turns to a positive integer" guidance is gone.
		properties := map[string]any{
			"task_name":        map[string]any{"type": "string", "description": "Task name for the new agent. Use lowercase letters, digits, and underscores."},
			"message":          map[string]any{"type": "string", "description": "Initial plain-text task for the new agent.", "encrypted": true},
			"agent_type":       map[string]any{"type": "string", "description": "Agent type override for the new agent. Omit unless explicitly asked. The selected role applies regardless of how much parent history is inherited."},
			"model":            map[string]any{"type": "string", "description": "Model override for the new agent. Omit to inherit the parent model."},
			"reasoning_effort": map[string]any{"type": "string", "description": "Reasoning effort override for the new agent. Omit to inherit the parent effort."},
			"fork_turns":       map[string]any{"type": "string", "description": "Parent history to inherit. Defaults to `all`; use `none` to start without parent history. Only `all` and `none` are supported."},
		}
		// Rust #63376: `service_tier` is opt-in and rides beside the model
		// selection; hidden spawn metadata still removes it.
		if e.exposeSpawnServiceTier && !e.hideSpawnMetadata {
			properties["service_tier"] = spawnServiceTierSchema()
		}
		if !e.exposeSpawnModelOverrides {
			delete(properties, "model")
			delete(properties, "reasoning_effort")
		}
		spec.InputSchema = multiAgentObjectSchema(properties, []string{"task_name", "message"})
		outputProperties := map[string]any{"task_name": map[string]any{"type": "string", "description": "Canonical task name for the spawned agent."}}
		required := []string{"task_name"}
		if !e.hideSpawnMetadata {
			outputProperties["nickname"] = map[string]any{"type": []any{"string", "null"}, "description": "User-facing nickname for the spawned agent when available."}
			required = append(required, "nickname")
		}
		spec.OutputSchema = multiAgentObjectSchema(outputProperties, required)
		// Rust's multi-agent v2 handlers do not override
		// `supports_parallel_tool_calls`, so spawning stays serial.
		spec.Parallel = false
	case multiAgentV2Send:
		// Rust #64750 replaces the catalog description for V3: an idle worker
		// resumes its conversation, while /root keeps its own wake policy.
		bundled := "Send a message to an existing agent. The message will be delivered promptly. Does not trigger a new turn."
		if e.wakeOnAgentMessages {
			// Rust #67139: with wake_on_agent_messages enabled, mail can wake an
			// idle root that is configured for it, and an idle worker still needs
			// followup_task to start a turn.
			bundled = "Send a message to an existing agent. The message is delivered promptly and can wake an idle root if configured. Use followup_task to start a turn on an idle worker."
		}
		spec.Description = e.descriptionFor(
			string(e.kind),
			bundled,
			multiAgentV3SendMessageDescription,
		)
		spec.InputSchema = targetMessageSchema("Relative or canonical task name to message (from spawn_agent).", "Message text to queue on the target agent.")
	case multiAgentV2Followup:
		spec.Description = "Send a follow-up task to an existing non-root target agent and trigger a turn if it is idle. If the target is already running, deliver the task promptly at message boundaries while sampling, or after the pending tool call completes."
		spec.InputSchema = targetMessageSchema("Agent id or canonical task name to send a follow-up task to (from spawn_agent).", "Message text to send to the target agent.")
	case multiAgentV2Wait:
		spec.Description = e.descriptionFor(
			string(e.kind),
			"Wait for a mailbox update from any live agent, including queued messages and final-status notifications. The wait also ends early when new user input is steered into the active turn. Does not return the content; returns either a summary of which agents have updates (if any), an interruption summary for steered input, or a timeout summary if no activity arrives before the deadline.",
			multiAgentV3WaitAgentDescription,
		)
		spec.InputSchema = multiAgentObjectSchema(map[string]any{
			// Rust 92b83e226d (#37189): wait_agent polling guidance moved from
			// the tool schema into the overridable developer instructions, so
			// it stays in sync with config changes and is only present when
			// the tool is enabled.
			"timeout_ms": map[string]any{"type": "number", "description": fmt.Sprintf("Timeout in milliseconds. Defaults to %d, min %d, max %d.", e.waitDefault.Milliseconds(), e.waitMin.Milliseconds(), e.waitMax.Milliseconds())},
		}, nil)
		spec.OutputSchema = multiAgentObjectSchema(map[string]any{
			"message":   map[string]any{"type": "string", "description": "Brief wait summary without the agent's final content, including any timeout adjustment."},
			"timed_out": map[string]any{"type": "boolean", "description": "Whether the wait call returned because no mailbox update arrived before the timeout."},
		}, []string{"message", "timed_out"})
	case multiAgentV2Interrupt:
		spec.Description = "Interrupt an agent's current turn, if any, and return its previous status. The agent remains available for messages and follow-up tasks."
		spec.InputSchema = targetSchema("Agent id or canonical task name to interrupt (from spawn_agent).")
		spec.OutputSchema = previousStatusSchema("The agent status observed before the interrupt request was handled.")
	case multiAgentV2Stop:
		// Rust #65061's `create_stop_agent_tool`: the stop tool reports no
		// structured output; success is an empty body.
		spec.Description = "Stop a worker's current turn and release its slot. A message resumes the worker. If one is already queued, the worker can reclaim the slot immediately. Target your own path to finish after this batch unless new input is waiting or a send failed."
		spec.InputSchema = targetSchema("Relative or canonical task name of the worker to stop.")
	case multiAgentV2List:
		// Rust #52245: listing agents is read-only and parallel-safe.
		spec.Parallel = true
		spec.Description = "List live agents in the current root thread tree. Optionally filter by task-path prefix."
		spec.InputSchema = multiAgentObjectSchema(map[string]any{"path_prefix": map[string]any{"type": "string", "description": "Task-path prefix filter without a trailing slash. Omit to list all live agents."}}, nil)
		spec.OutputSchema = multiAgentObjectSchema(map[string]any{"agents": map[string]any{
			"description": "Live agents visible in the current root thread tree.",
			"type":        "array", "items": multiAgentObjectSchema(map[string]any{
				"agent_name":   map[string]any{"type": "string", "description": "Canonical task name for the agent when available, otherwise the agent id."},
				"agent_status": map[string]any{"description": "Last known status of the agent.", "allOf": []any{agentStatusSchema()}},
			}, []string{"agent_name", "agent_status"}),
		}}, []string{"agents"})
	}
	if override, ok := e.overrideFor(string(e.kind)); ok {
		applyMultiAgentToolOverride(&spec, e.kind, override)
	}
	return spec
}

// applyMultiAgentToolOverride mirrors Rust's multi_agent_v2_handler override
// application (#46505): the catalog description replaces the bundled text for
// every V2 tool except `spawn_agent` (whose Spec applies the description before
// appending runtime guidance, mirroring Rust's `description_override: None` on
// the wrapper), and the parameter override is used only when it validates.
func applyMultiAgentToolOverride(spec *tool.Spec, kind multiAgentV2ToolKind, override MultiAgentToolOverride) {
	if spec == nil {
		return
	}
	if kind != multiAgentV2Spawn && override.Description != nil {
		spec.Description = *override.Description
	}
	if parameters, ok := resolveMultiAgentParametersOverride(spec.InputSchema, override.Parameters); ok {
		if kind == multiAgentV2Spawn {
			parameters = spawnServiceTierInCatalogParameters(parameters, spec.InputSchema)
		}
		spec.InputSchema = parameters
	}
}

// spawnServiceTierInCatalogParameters mirrors Rust #63376's spawn_agent
// parameter-override rule: `service_tier` belongs beside `model`, so a catalog
// schema that keeps `model` inherits the bundled tier property, and one that
// drops model also drops the tier property (and any required entry for it).
func spawnServiceTierInCatalogParameters(parameters, bundled map[string]any) map[string]any {
	tier, ok := bundledProperties(bundled)["service_tier"]
	if !ok {
		return parameters
	}
	properties, ok := parameters["properties"].(map[string]any)
	if !ok {
		return parameters
	}
	if _, keepsModel := properties["model"]; keepsModel {
		if _, present := properties["service_tier"]; !present {
			properties["service_tier"] = tier
		}
		return parameters
	}
	delete(properties, "service_tier")
	if required, ok := parameters["required"].([]any); ok {
		kept := make([]any, 0, len(required))
		for _, name := range required {
			if stringValue, _ := name.(string); stringValue == "service_tier" {
				continue
			}
			kept = append(kept, name)
		}
		parameters["required"] = kept
	}
	return parameters
}

func bundledProperties(schema map[string]any) map[string]any {
	properties, _ := schema["properties"].(map[string]any)
	return properties
}

// resolveMultiAgentParametersOverride mirrors Rust's parameter-override
// validation: the override must decode as JSON, declare an object root, and use
// only the supported schema subset; it must also still declare every bundled
// encrypted property, whose encryption marker the harness restores. Anything
// else retains the bundled parameters.
func resolveMultiAgentParametersOverride(bundled map[string]any, raw *string) (map[string]any, bool) {
	if raw == nil {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal([]byte(*raw), &decoded); err != nil {
		return nil, false
	}
	object, ok := decoded.(map[string]any)
	if !ok {
		return nil, false
	}
	if kind, _ := object["type"].(string); kind != "object" {
		return nil, false
	}
	parameters, ok := jsonschema.SubsetSchema(object)
	if !ok {
		return nil, false
	}
	if !multiAgentParametersKeepEncryptedProperties(bundled, parameters) {
		return nil, false
	}
	return parameters, true
}

// multiAgentParametersKeepEncryptedProperties mirrors Rust's encrypted-property
// rule: argument transport requires the harness's encryption markers even
// without server encryption configuration, so an override that omits a bundled
// encrypted property is rejected and the marker is restored on the ones it keeps.
func multiAgentParametersKeepEncryptedProperties(bundled map[string]any, override map[string]any) bool {
	properties, _ := bundled["properties"].(map[string]any)
	if len(properties) == 0 {
		return true
	}
	overrideProperties, _ := override["properties"].(map[string]any)
	for name, raw := range properties {
		schema, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if encrypted, _ := schema["encrypted"].(bool); !encrypted {
			continue
		}
		entry, ok := overrideProperties[name].(map[string]any)
		if !ok {
			return false
		}
		entry["encrypted"] = true
	}
	return true
}

func (e *multiAgentV2ToolExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("multi-agent v2 handler received unsupported payload")
	}
	var result any
	var bodyOverride string
	var activity map[string]any
	var err error
	switch e.kind {
	case multiAgentV2Spawn:
		var args SpawnAgentArgs
		if err = invocation.DecodeArguments(&args); err == nil {
			if !multiAgentV2TaskNamePattern.MatchString(args.TaskName) {
				return nil, tool.RespondToModel("task_name must match ^[a-z0-9_]+$")
			}
			if strings.TrimSpace(execString(args.Message)) == "" {
				return nil, tool.RespondToModel("message is required")
			}
			if args.ForkContext {
				return nil, tool.RespondToModel("fork_context is not supported in MultiAgentV2; use fork_turns instead")
			}
			if args.ForkTurns == nil {
				value := "all"
				args.ForkTurns = &value
			}
			if err = validateForkTurns(args.ForkTurns); err != nil {
				return nil, tool.RespondToModel(err.Error())
			}
			args.Plaintext = plaintextCollaborationInvocation(invocation)
			result, err = e.controller.SpawnAgent(ctx, &args)
			if spawned, ok := result.(*SpawnAgentResult); ok && spawned != nil && err == nil {
				activity = map[string]any{
					"kind":            "started",
					"agent_thread_id": spawned.AgentID,
					"agent_path":      firstNonEmptyAgentString(spawned.TaskName, args.TaskName),
				}
				// Rust #51463: the started activity records the resolved model and
				// reasoning effort the child actually runs with.
				if value := strings.TrimSpace(spawned.Model); value != "" {
					activity["model"] = value
				}
				if value := strings.TrimSpace(spawned.ReasoningEffort); value != "" {
					activity["reasoning_effort"] = value
				}
				output := map[string]any{"task_name": firstNonEmptyAgentString(spawned.TaskName, args.TaskName)}
				if !e.hideSpawnMetadata {
					output["nickname"] = spawned.Nickname
				}
				result = output
			}
		}
	case multiAgentV2Send:
		var args SendMessageArgs
		if err = invocation.DecodeArguments(&args); err == nil {
			err = validateTargetMessage(args.Target, args.Message)
		}
		if err == nil {
			args.Plaintext = plaintextCollaborationInvocation(invocation)
			// Rust #64750: a V3 send_message wakes an idle worker.
			args.WakeWorker = e.version == VersionV3
			err = e.controller.SendMessage(ctx, &args)
			activity = map[string]any{
				"kind":            "interacted",
				"agent_thread_id": firstNonEmptyAgentString(args.ResolvedThreadID, args.Target),
				"agent_path":      firstNonEmptyAgentString(args.ResolvedPath, args.Target),
			}
			result = nil
		}
	case multiAgentV2Followup:
		var args FollowupTaskArgs
		if err = invocation.DecodeArguments(&args); err == nil {
			err = validateTargetMessage(args.Target, args.Message)
		}
		if err == nil {
			args.Plaintext = plaintextCollaborationInvocation(invocation)
			err = e.controller.FollowupTask(ctx, &args)
			activity = map[string]any{
				"kind":            "interacted",
				"agent_thread_id": firstNonEmptyAgentString(args.ResolvedThreadID, args.Target),
				"agent_path":      firstNonEmptyAgentString(args.ResolvedPath, args.Target),
			}
			result = nil
		}
	case multiAgentV2Wait:
		var args WaitForActivityArgs
		var requestedTimeoutMS *int64
		if err = invocation.DecodeArguments(&args); err == nil {
			requestedTimeoutMS = args.TimeoutMS
			if args.TimeoutMS != nil && *args.TimeoutMS > e.waitMax.Milliseconds() {
				return nil, tool.RespondToModel(fmt.Sprintf("timeout_ms must be at most %d", e.waitMax.Milliseconds()))
			}
			if args.TimeoutMS != nil && *args.TimeoutMS < e.waitMin.Milliseconds() {
				clamped := e.waitMin.Milliseconds()
				args.TimeoutMS = &clamped
			}
			// Rust wait.rs:57-65 `None => default_timeout_ms`: an omitted timeout_ms
			// runs for the configured features.multi_agent_v2.default_wait_timeout_ms.
			// The executor owns the configured min/max/default trio, so resolve the
			// default here rather than letting the controller fall back to its own
			// hard-coded 30s constant.
			if args.TimeoutMS == nil {
				fallback := e.waitDefault.Milliseconds()
				args.TimeoutMS = &fallback
			}
			result, err = e.controller.WaitForActivity(ctx, &args)
			if waitResult, ok := result.(*WaitForActivityResult); ok && waitResult != nil && requestedTimeoutMS != nil && args.TimeoutMS != nil && *requestedTimeoutMS < *args.TimeoutMS {
				waitResult.Message = fmt.Sprintf("%s\n\nRequested timeout of %dms was clamped to the minimum of %dms.", waitResult.Message, *requestedTimeoutMS, *args.TimeoutMS)
			}
		}
	case multiAgentV2Interrupt:
		var args InterruptAgentArgs
		if err = invocation.DecodeArguments(&args); err == nil && strings.TrimSpace(args.Target) == "" {
			err = fmt.Errorf("target is required")
		}
		if err == nil {
			result, err = e.controller.InterruptAgent(ctx, &args)
			activity = map[string]any{
				"kind":            "interrupted",
				"agent_thread_id": firstNonEmptyAgentString(args.ResolvedThreadID, args.Target),
				"agent_path":      firstNonEmptyAgentString(args.ResolvedPath, args.Target),
			}
		}
	case multiAgentV2Stop:
		var args InterruptAgentArgs
		if err = invocation.DecodeArguments(&args); err == nil && strings.TrimSpace(args.Target) == "" {
			err = fmt.Errorf("target is required")
		}
		if err == nil {
			args.Stop = true
			_, err = e.controller.InterruptAgent(ctx, &args)
			activity = map[string]any{
				"kind":            "interrupted",
				"agent_thread_id": firstNonEmptyAgentString(args.ResolvedThreadID, args.Target),
				"agent_path":      firstNonEmptyAgentString(args.ResolvedPath, args.Target),
			}
			// Rust #65061 returns FunctionToolOutput::from_text(""), so a stop
			// reports success without a structured result.
			result = nil
		}
	case multiAgentV2List:
		var args ListAgentsArgs
		if err = invocation.DecodeArguments(&args); err == nil {
			var live []LiveAgent
			if live, err = e.controller.ListAgents(ctx, &args); err == nil {
				result = &ListAgentsResult{Agents: ListedAgentsFromLive(live)}
			}
		}
	default:
		err = fmt.Errorf("unknown multi-agent v2 tool %q", e.kind)
	}
	if err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	body := bodyOverride
	if body == "" && result != nil {
		data, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return nil, marshalErr
		}
		body = string(data)
	}
	data := map[string]any{"result": result}
	if activity != nil {
		data["subAgentActivity"] = activity
	}
	return &tool.Output{Success: true, Body: body, Data: data, LogPreview: body}, nil
}

func targetSchema(description string) map[string]any {
	return multiAgentObjectSchema(map[string]any{"target": map[string]any{"type": "string", "description": description}}, []string{"target"})
}

func targetMessageSchema(targetDescription, messageDescription string) map[string]any {
	return multiAgentObjectSchema(map[string]any{
		"target":  map[string]any{"type": "string", "description": targetDescription},
		"message": map[string]any{"type": "string", "description": messageDescription, "encrypted": true},
	}, []string{"target", "message"})
}

func agentStatusSchema() map[string]any {
	return map[string]any{"oneOf": []any{
		map[string]any{"type": "string", "enum": []any{"pending_init", "running", "interrupted", "shutdown", "not_found"}},
		multiAgentObjectSchema(map[string]any{"completed": map[string]any{"type": []any{"string", "null"}}}, []string{"completed"}),
		multiAgentObjectSchema(map[string]any{"errored": map[string]any{"type": "string"}}, []string{"errored"}),
	}}
}

func previousStatusSchema(description string) map[string]any {
	return multiAgentObjectSchema(map[string]any{
		"previous_status": map[string]any{"description": description, "allOf": []any{agentStatusSchema()}},
	}, []string{"previous_status"})
}

func V2AgentStatusValue(status AgentMessageStatus) any {
	switch status.Kind {
	case AgentMessageStatusCompleted:
		if status.Message == "" {
			return map[string]any{"completed": nil}
		}
		return map[string]any{"completed": status.Message}
	case AgentMessageStatusErrored:
		return map[string]any{"errored": status.Message}
	default:
		return string(status.Kind)
	}
}

// ListedAgentsFromLive mirrors Rust #46553's list_agents handler: the control
// plane returns LiveAgent records and the handler formats them, keeping the
// agent path as agent_name and falling back to the thread id when the live
// record has no path.
func ListedAgentsFromLive(live []LiveAgent) []ListedAgent {
	agents := make([]ListedAgent, 0, len(live))
	for _, entry := range live {
		name := strings.TrimSpace(string(entry.Metadata.Path))
		if name == "" {
			name = entry.ThreadID
		}
		agents = append(agents, ListedAgent{AgentName: name, AgentStatus: V2AgentStatusValue(entry.Status)})
	}
	sort.SliceStable(agents, func(i int, j int) bool { return agents[i].AgentName < agents[j].AgentName })
	return agents
}

func validateTargetMessage(target, message string) error {
	if strings.TrimSpace(target) == "" {
		return fmt.Errorf("target is required")
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("message is required")
	}
	return nil
}

// validateForkTurns mirrors Rust #51329's `parse_fork_turns`
// (core/src/tools/handlers/multi_agents_v2/spawn.rs): `none` starts the child
// without parent history, `all` inherits it, and a legacy positive integer
// string is accepted but inherits the full history instead of truncating it, so
// only `none` and `all` are described to the model. Zero and non-numeric values
// are still rejected.
func validateForkTurns(value *string) error {
	if value == nil {
		return nil
	}
	normalized := strings.TrimSpace(*value)
	if strings.EqualFold(normalized, "none") || strings.EqualFold(normalized, "all") {
		return nil
	}
	if count, err := strconv.ParseUint(normalized, 10, 64); err == nil && count > 0 {
		return nil
	}
	return fmt.Errorf("fork_turns must be `none` or `all`")
}

func execString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

var _ tool.Executor = (*multiAgentV2ToolExecutor)(nil)

func (c *MemoryToolController) SendMessage(ctx context.Context, args *SendMessageArgs) error {
	_ = ctx
	if args == nil || validateTargetMessage(args.Target, args.Message) != nil {
		return fmt.Errorf("target and message are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	target := normalizeAgentTarget(args.Target)
	if _, ok := c.statuses[target]; !ok {
		return fmt.Errorf("agent %s not found", args.Target)
	}
	c.inputs[target] = append(c.inputs[target], args.Message)
	return nil
}

func (c *MemoryToolController) FollowupTask(ctx context.Context, args *FollowupTaskArgs) error {
	if args == nil {
		return fmt.Errorf("target and message are required")
	}
	if err := c.SendMessage(ctx, &SendMessageArgs{Target: args.Target, Message: args.Message}); err != nil {
		return err
	}
	c.SetStatus(args.Target, AgentMessageStatus{Kind: AgentMessageStatusRunning})
	return nil
}

func (c *MemoryToolController) WaitForActivity(ctx context.Context, args *WaitForActivityArgs) (*WaitForActivityResult, error) {
	timeout := MultiAgentV2DefaultWait
	if args != nil && args.TimeoutMS != nil {
		timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return &WaitForActivityResult{Message: "Wait timed out.", TimedOut: true}, nil
	}
}

func (c *MemoryToolController) InterruptAgent(_ context.Context, args *InterruptAgentArgs) (*InterruptAgentResult, error) {
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	target := normalizeAgentTarget(args.Target)
	previous, ok := c.statuses[target]
	if !ok {
		previous = AgentMessageStatus{Kind: AgentMessageStatusNotFound}
	} else {
		c.statuses[target] = AgentMessageStatus{Kind: AgentMessageStatusInterrupted}
	}
	return &InterruptAgentResult{PreviousStatus: V2AgentStatusValue(previous)}, nil
}

func (c *MemoryToolController) ListAgents(_ context.Context, args *ListAgentsArgs) ([]LiveAgent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	prefix := ""
	if args != nil && args.PathPrefix != nil {
		prefix = strings.TrimSpace(*args.PathPrefix)
	}
	live := []LiveAgent{{
		ThreadID: "root",
		Metadata: Metadata{ThreadID: "root", Path: "/root"},
		Status:   AgentMessageStatus{Kind: AgentMessageStatusRunning},
	}}
	for id, status := range c.statuses {
		name := "/root/" + id
		if prefix == "" || strings.HasPrefix(name, prefix) {
			live = append(live, LiveAgent{ThreadID: id, Metadata: Metadata{ThreadID: id, Path: AgentPath(name)}, Status: status})
		}
	}
	return live, nil
}

var _ V2ToolController = (*MemoryToolController)(nil)
