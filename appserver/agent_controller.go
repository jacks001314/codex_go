package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"codex_go/agent"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
)

type runtimeAgentController struct {
	router       *RuntimeRouter
	parentID     string
	parentTurnID string
	rootTurnID   string
	// turnTrigger attributes delegated usage to the turn that initiated it
	// (Rust #44659).
	turnTrigger string
	// cyberAccessProgram is the initiating turn's resolved core program, which a
	// spawned or continued child turn inherits (Rust SpawnAgentOptions /
	// SendInputOptions, #44893).
	cyberAccessProgram string
	rootID             string
	scopePath          string
	cwd                string
	maxThreads         int
	depth              int
	maxDepth           int
	version            agent.MultiAgentVersion
	// treeID correlates the whole loaded agent tree. It is generated when the
	// tree is first seen and shared by its children, and it is deliberately
	// distinct from any thread id (Rust #60190).
	preparedServiceTier *string
	treeID              string
	environments        []map[string]any
	disabledPluginIDs   []string
	registry            *agent.Registry
}

func newRuntimeAgentController(router *RuntimeRouter, parentID string, cwd string, maxThreads int) agent.ToolController {
	return newRuntimeAgentControllerWithVersion(router, parentID, cwd, maxThreads, agent.VersionV1)
}

func newRuntimeAgentControllerWithVersion(router *RuntimeRouter, parentID string, cwd string, maxThreads int, version agent.MultiAgentVersion) agent.ToolController {
	return newRuntimeAgentControllerWithEnvironmentSelections(router, parentID, cwd, maxThreads, version, nil)
}

func newRuntimeAgentControllerWithEnvironmentSelections(router *RuntimeRouter, parentID string, cwd string, maxThreads int, version agent.MultiAgentVersion, environments []map[string]any) agent.ToolController {
	return newRuntimeAgentControllerForTurn(router, parentID, "", "", "", "", cwd, maxThreads, version, environments)
}

func newRuntimeAgentControllerForTurn(router *RuntimeRouter, parentID string, parentTurnID string, rootTurnID string, turnTrigger string, cyberAccessProgram string, cwd string, maxThreads int, version agent.MultiAgentVersion, environments []map[string]any) agent.ToolController {
	registry := (*agent.Registry)(nil)
	rootID := strings.TrimSpace(parentID)
	scopePath := "/root"
	depth := 0
	if router != nil {
		rootID, scopePath = router.runtimeAgentIdentity(parentID)
		registry = router.runtimeAgentRegistry(rootID)
		if record, recordErr := router.threadRecord(session.ThreadID(strings.TrimSpace(parentID)), true, false); recordErr == nil && record != nil {
			depth = record.Metadata.AgentDepth
		}
	}
	return &runtimeAgentController{
		router:             router,
		parentID:           strings.TrimSpace(parentID),
		parentTurnID:       strings.TrimSpace(parentTurnID),
		rootTurnID:         strings.TrimSpace(rootTurnID),
		turnTrigger:        strings.TrimSpace(turnTrigger),
		cyberAccessProgram: strings.TrimSpace(cyberAccessProgram),
		rootID:             rootID,
		treeID:             runtimeAgentTreeIDFor(router, rootID),
		scopePath:          scopePath,
		cwd:                strings.TrimSpace(cwd),
		maxThreads:         maxThreads,
		depth:              depth,
		maxDepth:           config.DefaultAgentMaxDepth,
		version:            version,
		environments:       cloneMapSlice(environments),
		registry:           registry,
	}
}

func (c *runtimeAgentController) SpawnAgent(ctx context.Context, args *agent.SpawnAgentArgs) (*agent.SpawnAgentResult, error) {
	return c.spawnAgentWithReservedID(ctx, args, "")
}

// SpawnReservedAgent creates a child under a host-reserved thread ID. Core still
// derives the parent, session and path; the host commits membership and
// deduplicates retries (Rust #57586 HostThreadSpawnReservation).
func (c *runtimeAgentController) SpawnReservedAgent(ctx context.Context, args *agent.SpawnAgentArgs, reservedThreadID session.ThreadID) (*agent.SpawnAgentResult, error) {
	reservedThreadID = session.ThreadID(strings.TrimSpace(string(reservedThreadID)))
	if reservedThreadID == "" {
		return nil, fmt.Errorf("reserved child startup requires a reserved thread ID")
	}
	if c != nil && reservedThreadID == session.ThreadID(strings.TrimSpace(c.parentID)) {
		return nil, fmt.Errorf("reservation does not match prepared child")
	}
	return c.spawnAgentWithReservedID(ctx, args, reservedThreadID)
}

// applyInheritedClientMetadata replaces the child's initial-turn client metadata
// with the snapshot captured at spawn time (Rust #62072). The map replaces the
// document rather than merging into it, so the child keeps its own thread and
// turn identifiers and later parent steers never reach the running child.
func applyInheritedClientMetadata(params *turn.TurnStartParams, inherited map[string]string) {
	if params == nil || len(inherited) == 0 {
		return
	}
	params.ResponsesAPIMetadata = inherited
}

// inheritedClientMetadata snapshots the client attribution of the turn that
// requested this spawn (Rust SpawnAgentOptions.inherited_client_metadata,
// #62072). The requesting turn is preferred over the thread's current turn, so a
// yielded Code Mode cell still attributes its child to the turn that ran it.
func (c *runtimeAgentController) inheritedClientMetadata() map[string]string {
	if c == nil || c.router == nil {
		return nil
	}
	parentID := strings.TrimSpace(c.parentID)
	if parentID == "" {
		return nil
	}
	if turnID := strings.TrimSpace(c.parentTurnID); turnID != "" {
		if metadata := c.router.turnClientMetadataForChild(parentID, turnID); len(metadata) > 0 {
			return metadata
		}
	}
	return c.router.turnClientMetadataForChild(parentID, "")
}

func (c *runtimeAgentController) spawnAgentWithReservedID(ctx context.Context, args *agent.SpawnAgentArgs, reservedThreadID session.ThreadID) (*agent.SpawnAgentResult, error) {
	if args == nil {
		args = &agent.SpawnAgentArgs{}
	}
	spawnStartedAt := time.Now()
	// Rust's record_collab_spawn_failure labels every spawn failure with the fork
	// mode the spawn would have used, so the label is resolved before the first
	// failure can be reported.
	forkMode := telemetry.AgentSpawnFailureForkModeNone
	if c != nil {
		forkMode = spawnFailureForkMode(c.version, args.ForkContext, runtimeForkTurns(args.ForkTurns))
	}
	if c == nil || c.router == nil || c.router.services.ThreadRouter == nil || c.router.services.ThreadRouter.store == nil {
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, errAgentRuntimeUnavailable, tool.AgentErrorContextManagerUnavailable, forkMode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inheritedTier := c.rootServiceTierForSpawn()
	if c.preparedServiceTier != nil {
		inheritedTier = *c.preparedServiceTier
	} else if c.router.services.ServiceTier != nil {
		var err error
		inheritedTier, err = c.router.readHostServiceTier(ctx)
		if err != nil {
			return nil, err
		}
	}
	if c.version == agent.VersionV1 && c.maxDepth >= 0 && c.depth+1 > c.maxDepth {
		return nil, agent.ErrAgentDepthLimitReached
	}
	// Rust `prepare_agent_spawn_config`: resolve the requested model/effort (or
	// the configured subagent defaults) before the child thread is created.
	if err := c.resolveSpawnModelOverrides(args); err != nil {
		return nil, err
	}
	registry := c.registry
	if registry == nil {
		registry = c.router.runtimeAgentRegistry(c.rootID)
	}
	residencyReservationStartedAt := time.Now()
	reservation, err := registry.ReserveSpawnSlot(c.maxThreads)
	if err != nil {
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextRegistryCapacity, forkMode)
	}
	residencyReservation := time.Since(residencyReservationStartedAt)
	committed := false
	defer func() {
		if !committed {
			reservation.Cancel()
		}
	}()
	nickname, err := reservation.ReserveAgentNickname(args.NicknameCandidates, "")
	if err != nil && len(args.NicknameCandidates) > 0 {
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextNicknameUnavailable, forkMode)
	}
	agentPath := ""
	if c.version.UsesV2Runtime() {
		taskName := strings.TrimSpace(args.TaskName)
		if taskName == "" {
			taskName = "agent_" + strings.ToLower(safeIdentifier(string(newThreadID())))
		}
		agentPath = runtimeCanonicalAgentPath(c.scopePath, taskName)
		if err := reservation.ReserveAgentPath(agent.AgentPath(agentPath)); err != nil {
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextDuplicatePath, forkMode)
		}
	}
	threadID := reservedThreadID
	if threadID == "" {
		// Rust #65359: a host can allocate the child ID from its parent before the
		// spawn edge is saved; otherwise the regular generator runs.
		threadID = c.router.generatedChildThreadID(c.parentID)
	}
	// Rust #65359: a parent-aware generator can return an ID that is already
	// running. Reject it so the existing thread and its spawn graph are kept.
	if c.router.runtimeThreadIsLive(threadID) {
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, fmt.Errorf("thread %s is already running", threadID), tool.AgentErrorContextChildStartup, forkMode)
	}
	now := time.Now().UTC()
	// Rust #46075: build the child from the invoking step's captured settings.
	// A settings update during the active turn changes the turn's live model,
	// effort and summary, and spawned agents must inherit those rather than the
	// thread record's older values.
	capturedModel, capturedEffort, capturedSummary := c.capturedSpawnSettings()
	modelID := agentStringValue(args.Model)
	if modelID == "" {
		modelID = capturedModel
	}
	providerID := ""
	developerInstructions := ""
	var parentDynamicTools []json.RawMessage
	// Rust #63219: a subagent inherits its parent's usage-attribution policy, so
	// a raw-event subscriber keeps per-item attribution on the child's requests.
	parentKeepsUsageAttribution := false
	if parent, readErr := c.router.threadRecord(session.ThreadID(c.parentID), false, false); readErr == nil && parent != nil {
		if modelID == "" {
			modelID = parent.Metadata.Model
		}
		providerID = parent.Metadata.ModelProvider
		developerInstructions = parent.Metadata.Instructions
		parentDynamicTools = parent.Metadata.DynamicTools
		parentKeepsUsageAttribution = threadRecordExperimentalRawEvents(parent)
	}
	if args.DeveloperInstructions != nil {
		developerInstructions = *args.DeveloperInstructions
	}
	// Rust #63376: the spawn's explicit tier applies to this child only. Its
	// snapshot keeps the tier it would otherwise inherit so a later reload and
	// the child's own spawns can fall back to the ordinary selection.
	spawnServiceTier := ""
	if args.ServiceTier != nil && c.spawnServiceTierExposed() {
		spawnServiceTier = strings.TrimSpace(*args.ServiceTier)
	}
	// Rust #49075 `TurnEnvironmentSnapshot::inheritable_selections`: the child
	// keeps the spawning step's ready and still-starting attachments and drops a
	// failed one instead of inheriting it verbatim.
	// Rust #55331: a spawned agent inherits the invoking step's environment
	// snapshot; the pre-#55331 configured-only mode and its feature flag are gone.
	// Capture the spawning step's executor generations before exporting the
	// child snapshot. A failed remote keeps its original executor and the full
	// target list; a failed local attachment is still dropped by the legacy
	// inheritance path.
	c.environments = c.router.captureEnvironmentExecutorInstances(c.environments)
	inheritedEnvironments := c.router.prepareNativeWorkerSelections(c.environments, false)
	extra := map[string]any{}
	if parentKeepsUsageAttribution {
		extra[experimentalRawEventsExtraKey] = true
	}
	if len(inheritedEnvironments) > 0 {
		extra[runtimeEnvironmentSelectionsExtraKey] = cloneMapSlice(inheritedEnvironments)
	}
	disabledPluginIDs, inheritDisabledPluginIDs := c.spawnDisabledPluginIDs(args)
	if inheritDisabledPluginIDs {
		// Rust #52241: plugin choices belong to the spawning turn and are
		// independent of whether forked history was copied.
		extra["disabled_plugin_ids"] = append([]string{}, disabledPluginIDs...)
	}
	var record *session.Record
	forkTurns := runtimeForkTurns(args.ForkTurns)
	forkedHistory := false
	copiedHistory := false
	var forkContext time.Duration
	var childCreateStartedAt time.Time
	var durabilityWait time.Duration
	// Rust #58129: publish the deletion relationship before any child storage so
	// a fork that copies history cannot leave an undiscoverable child behind.
	if c.router.services.SpawnGraph != nil {
		durabilityStartedAt := time.Now()
		if err := c.router.services.SpawnGraph.UpsertThreadSpawnEdge(c.parentID, string(threadID), agent.ThreadSpawnEdgeOpen); err != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
		}
		durabilityWait = time.Since(durabilityStartedAt)
	}
	if c.version.UsesV2Runtime() && forkTurns != "none" {
		// Rust #51329: partial-history forks are gone. `all` and the legacy
		// positive-integer spellings both inherit the parent's full history, so the
		// child keeps the cached prompt prefix and inherits the scrub below.
		if forkTurns != "all" {
			count, parseErr := strconv.ParseUint(forkTurns, 10, 64)
			if parseErr != nil || count == 0 {
				c.cleanupProvisionalSpawn(string(threadID))
				return nil, recordRuntimeAgentSpawnFailure(c, ctx, fmt.Errorf("fork_turns must be `none` or `all`"), tool.AgentErrorContextForkHistory, forkMode)
			}
		}
		forkContextStartedAt := time.Now()
		parent, readErr := c.router.threadRecord(session.ThreadID(c.parentID), true, true)
		if readErr != nil || parent == nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, firstNonNilError(readErr, fmt.Errorf("parent thread %s is unavailable", c.parentID)), tool.AgentErrorContextForkHistory, forkMode)
		}
		// Rust thread_manager.rs sets ForkPersistence::CopiedDeferred for every
		// forked child spawn: a paginated child persists its inherited model
		// context as its own rollout prefix instead of referencing the parent
		// (Rust #61833). Legacy children already copy their items.
		copiedHistory = threadUsesPaginatedHistory(parent)
		forkOptions := session.ForkOptions{NewID: threadID, ParentThreadID: session.ThreadID(c.parentID), Now: now, Mode: session.ForkAll, CopyHistory: copiedHistory}
		forked, forkErr := c.router.services.ThreadRouter.store.ForkRecord(parent, forkOptions)
		if forkErr != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, forkErr, tool.AgentErrorContextForkHistory, forkMode)
		}
		record = forked
		forkedHistory = true
		record.Items = excludeChildExcludedItems(filterInheritedCurrentTimeReminders(record.Items, c.router.inheritedMultiAgentRoleBodies(c.parentID)))
		// Rust spawn.rs's forked-item provenance: persist the scope of every copied
		// conversational message, so a resume cannot recapture the parent's
		// authorization as the child's own.
		markInheritedUserMessages(record.Items)
		forkContext = time.Since(forkContextStartedAt)
		childCreateStartedAt = time.Now()
	} else {
		childCreateStartedAt = time.Now()
		record = &session.Record{ID: threadID, SessionID: string(threadID), ParentThreadID: session.ThreadID(c.parentID), CreatedAt: now, UpdatedAt: now, RecencyAt: now}
		if err := c.router.services.ThreadRouter.store.Create(record); err != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
		}
		// Rust #61344 `retained_items_for_fresh_child`: a new child keeps the
		// parent's explicitly retained items even without a full-history fork.
		if parent, readErr := c.router.threadRecord(session.ThreadID(c.parentID), true, true); readErr == nil && parent != nil {
			if inherited := retainedItemsForFreshChild(parent, now); len(inherited) > 0 {
				if updated, appendErr := c.router.services.ThreadRouter.store.AppendItems(session.ThreadID(threadID), inherited); appendErr == nil && updated != nil {
					record = updated
				}
			}
		}
	}
	record.Metadata.CWD = c.cwd
	record.Metadata.Model = modelID
	record.Metadata.ModelProvider = providerID
	record.Metadata.Source = string(SessionSourceAppServer)
	record.Metadata.ThreadSource = "subAgentThreadSpawn"
	record.Metadata.Originator = "subagent"
	record.Metadata.AgentNickname = nickname
	record.Metadata.AgentRole = args.ResolvedRole
	record.Metadata.AgentPath = agentPath
	record.Metadata.AgentDepth = c.depth + 1
	record.Metadata.Instructions = developerInstructions
	record.Metadata.MultiAgentVersion = string(c.version)
	if spawnServiceTier != "" {
		record.Metadata.ServiceTier = spawnServiceTier
		extra[spawnServiceTierOverrideExtraKey] = spawnServiceTier
		if inherited := inheritedTier; inherited != "" {
			extra[spawnServiceTierInheritedExtraKey] = inherited
		}
	} else if c.router.services.ServiceTier != nil || c.preparedServiceTier != nil {
		record.Metadata.ServiceTier = inheritedTier
	}
	// Rust #50082: a fresh V2 subagent inherits the parent's client-defined
	// dynamic tools when the disabled-by-default feature is enabled.
	if c.version.UsesV2Runtime() && forkTurns == "none" && len(parentDynamicTools) > 0 && c.multiAgentV2DynamicToolsEnabled() {
		record.Metadata.DynamicTools = cloneRawMessages(parentDynamicTools)
	}
	record.Metadata.SessionPrefix = session.PrefixForSessionID(string(threadID))
	if forkedHistory {
		extra[session.HistoryInitializationExtraKey] = string(session.HistoryInitializationWarmFork)
	} else {
		extra[session.HistoryInitializationExtraKey] = string(session.HistoryInitializationNew)
	}
	record.Metadata.Extra = extra
	if c.helperDaybreakPropagationEnabled() {
		// Rust #62879 spawn.rs: a native helper enrolls only when its parent
		// already joined the propagation experiment.
		enrolled := true
		record.DaybreakProgramPropagationEnrolled = &enrolled
	}
	if c.router.services.ThreadRouter != nil {
		// Keep the enrollment with the router: Rust keeps it on the child's
		// loaded thread, so the child's own helpers can inherit it.
		c.router.services.ThreadRouter.setDaybreakProgramPropagationEnrollment(threadID, record.DaybreakProgramPropagationEnrolled)
	}
	if c.router.services.ThreadRouter != nil {
		c.router.services.ThreadRouter.setHistoryInitialization(threadID, session.HistoryInitializationFromExtra(extra))
	}
	// Rust #42065 spawn.rs: inherited parent review evidence must not become the
	// child's authorization. Keep an empty independent history so later child
	// items are recorded while the fallback cannot re-read the forked parent.
	c.router.captureGuardianReviewHistory(string(threadID), nil)
	// Rust #61535: a spawned agent inherits the issuing step's captured trusted
	// host country as its thread default.
	if country := c.router.capturedRequestCountryForThread(c.parentID); !country.IsOmitted() {
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra[requestCountryExtraKey] = requestCountryExtraValue(country)
	}
	if forkedHistory {
		if cfg, configErr := c.router.effectiveConfigForThreadRecord(string(threadID), record); configErr == nil && cfg != nil {
			c.router.resetForkConversationWindows(record, cfg)
		}
	}
	if err := c.router.runtimeSaveThreadRecord(record); err != nil {
		c.cleanupProvisionalSpawn(string(threadID))
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
	}
	if copiedHistory {
		boundary, seedErr := c.router.services.ThreadRouter.seedCopiedSubagentHistory(record)
		if seedErr != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, seedErr, tool.AgentErrorContextChildStartup, forkMode)
		}
		if boundary > 0 {
			// Rust LiveThread::create_with_inherited_model_context records the
			// first child-owned ordinal in session metadata before the copied
			// prefix becomes observable.
			record.Metadata.SubagentHistoryStartOrdinal = &boundary
			if err := c.router.runtimeSaveThreadRecord(record); err != nil {
				c.cleanupProvisionalSpawn(string(threadID))
				return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
			}
		}
	}
	childCreate := time.Since(childCreateStartedAt)
	if err := ctx.Err(); err != nil {
		c.cleanupProvisionalSpawn(string(threadID))
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
	}
	if err := c.recordSpawnHelperDaybreakIntent(string(threadID)); err != nil {
		c.cleanupProvisionalSpawn(string(threadID))
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
	}
	helperProgram, err := c.resolveHelperDaybreakProgram(string(threadID), record)
	if err != nil {
		c.cleanupProvisionalSpawn(string(threadID))
		return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextChildStartup, forkMode)
	}
	prompt := agentStringValue(args.Message)
	inputAdmissionStartedAt := time.Now()
	if prompt != "" || len(args.Items) > 0 {
		if err := ctx.Err(); err != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextInputAdmission, forkMode)
		}
		params := &turn.TurnStartParams{ThreadID: string(threadID), CWD: c.cwd, Model: modelID, Environments: cloneMapSlice(inheritedEnvironments), ParentTurnID: c.parentTurnID, RootTurnID: c.rootTurnID, TurnTrigger: c.turnTrigger, CoreCyberAccessProgram: helperProgram}
		// Rust #62072: the child's initial turn starts from the client
		// attribution captured when this spawn was requested.
		applyInheritedClientMetadata(params, c.inheritedClientMetadata())
		if inheritDisabledPluginIDs {
			values := append([]string{}, disabledPluginIDs...)
			params.DisabledPluginIDs = &values
		}
		if c.version.UsesV2Runtime() {
			// Rust #51402 `tasks/mod.rs`: a turn triggered by an inter-agent
			// communication records that communication's author as its
			// initiating agent path.
			params.InitiatingAgentPath = c.scopePath
			params.AdditionalInputItems = append(params.AdditionalInputItems, runtimeAgentCommunicationInputItem(c.scopePath, agentPath, prompt, true, args.Plaintext))
			params.AgentCommunicationTriggerTurns = append(params.AgentCommunicationTriggerTurns, true)
			params.AdditionalInputItems = append(params.AdditionalInputItems, args.Items...)
			params.AgentCommunicationTriggerTurns = append(params.AgentCommunicationTriggerTurns, make([]bool, len(args.Items))...)
		} else {
			params.Prompt = prompt
			params.AdditionalInputItems = append(params.AdditionalInputItems, args.Items...)
		}
		if args.DeveloperInstructions != nil {
			value := *args.DeveloperInstructions
			params.DeveloperInstructions = &value
		}
		if args.ReasoningEffort != nil {
			effort := strings.TrimSpace(*args.ReasoningEffort)
			params.Effort = &effort
		} else if capturedEffort != "" {
			effort := capturedEffort
			params.Effort = &effort
		}
		if capturedSummary != "" {
			summary := capturedSummary
			params.Summary = &summary
		}
		// Rust #41308/#63376: a per-spawn override wins for this child's own
		// turns; otherwise subagents follow the root thread's service tier.
		// appServiceTierForTurn drops the tier if the child model does not
		// support it and is gated on fast_mode, mirroring Rust.
		if spawnServiceTier != "" {
			params.ServiceTier = stringPtrIfNotEmpty(spawnServiceTier)
			params.ServiceTierSet = true
		} else if rootTier := inheritedTier; rootTier != "" {
			params.ServiceTier = stringPtrIfNotEmpty(rootTier)
			params.ServiceTierSet = true
		}
		if _, err := c.router.handleTurnStart(requestWithInternalParams(MethodTurnStart, params)); err != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextInputAdmission, forkMode)
		}
		if err := ctx.Err(); err != nil {
			c.cleanupProvisionalSpawn(string(threadID))
			return nil, recordRuntimeAgentSpawnFailure(c, ctx, err, tool.AgentErrorContextInputAdmission, forkMode)
		}
	}
	inputAdmission := time.Since(inputAdmissionStartedAt)
	reservation.Commit(agent.Metadata{ThreadID: string(threadID), Path: agent.AgentPath(agentPath), Nickname: nickname, Role: args.ResolvedRole})
	if c.router.agentRegistry != registry {
		c.router.agentRegistry.RegisterSpawnedThread(agent.Metadata{ThreadID: string(threadID), Path: agent.AgentPath(agentPath), Nickname: nickname, Role: args.ResolvedRole})
	}
	committed = true
	c.router.emitSubagentThreadInitializedAnalytics(ctx, record, threadInitializationModeNew)
	c.router.notify(NotificationThreadStarted, &ThreadStartedNotification{Thread: threadStartedNotificationThread(BuildThread(record, "", true))})
	phases := map[string]time.Duration{
		telemetry.AgentSpawnPhaseChildCreate:    childCreate,
		telemetry.AgentSpawnPhaseDurabilityWait: durabilityWait,
		telemetry.AgentSpawnPhaseInputAdmission: inputAdmission,
		telemetry.AgentSpawnPhaseTotal:          time.Since(spawnStartedAt),
	}
	if c.version.UsesV2Runtime() {
		phases[telemetry.AgentSpawnPhaseResidencyReservation] = residencyReservation
	}
	if forkContext > 0 {
		phases[telemetry.AgentSpawnPhaseForkContext] = forkContext
	}
	telemetry.EmitMultiAgentSpawnPhases(c.router.services.TurnMetrics, telemetry.AgentSpawnPhaseTags{
		ForkMode:          forkMode,
		MultiAgentVersion: string(c.version),
		HistoryMode:       c.router.agentSpawnHistoryMode(string(threadID)),
		ProductSKU:        c.router.spawnFailureProductSKU(),
	}, phases)
	// Rust #62567: a successful spawn counts and links the parent turn to the
	// child thread for later turn-attempt correlation.
	c.router.recordSubagentSpawn(ctx, c.rootID, c.parentTurnID, string(threadID))
	return &agent.SpawnAgentResult{
		AgentID:         string(threadID),
		TaskName:        agentPath,
		Nickname:        stringPtrIfNotEmpty(nickname),
		Model:           modelID,
		ReasoningEffort: c.resolvedSpawnReasoningEffort(modelID, args, capturedEffort),
	}, nil
}

// cleanupProvisionalSpawn removes a child that never completed initial turn
// admission. The spawn edge closes before the record disappears, and any turn
// started by the admission race is cancelled before deletion.
func (c *runtimeAgentController) cleanupProvisionalSpawn(threadID string) {
	if c == nil || c.router == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
		c.router.cancelActiveRuntimeTurn(threadID, active.ID)
	}
	if c.router.services.SpawnGraph != nil {
		_ = c.router.services.SpawnGraph.SetThreadSpawnEdgeStatus(threadID, agent.ThreadSpawnEdgeClosed)
	}
	if c.registry != nil {
		c.registry.ReleaseSpawnedThread(threadID)
	}
	if c.router.agentRegistry != nil && c.router.agentRegistry != c.registry {
		c.router.agentRegistry.ReleaseSpawnedThread(threadID)
	}
	if c.router.services.ThreadRouter != nil && c.router.services.ThreadRouter.store != nil {
		c.router.services.ThreadRouter.deleteThreadRollouts(session.ThreadID(threadID))
		_ = c.router.services.ThreadRouter.store.Delete(session.ThreadID(threadID))
	}
}

func (r *RuntimeRouter) agentSpawnHistoryMode(threadID string) string {
	if r == nil || r.services.ThreadRouter == nil {
		return string(ThreadHistoryLegacy)
	}
	mode, found, err := r.services.ThreadRouter.threadHistoryModeWithRepair(session.ThreadID(strings.TrimSpace(threadID)))
	if err != nil || !found || !strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
		return string(ThreadHistoryLegacy)
	}
	return string(ThreadHistoryPaginated)
}

func (c *runtimeAgentController) spawnDisabledPluginIDs(args *agent.SpawnAgentArgs) ([]string, bool) {
	if args != nil && args.DisabledPluginIDs != nil {
		return append([]string{}, (*args.DisabledPluginIDs)...), true
	}
	if c == nil || c.disabledPluginIDs == nil {
		return nil, false
	}
	return append([]string{}, c.disabledPluginIDs...), true
}

// resolvedSpawnReasoningEffort mirrors Rust #51463: the child's resolved startup
// effort, falling back to the model's default reasoning level when neither a
// requested nor an inherited effort applies.
func (c *runtimeAgentController) resolvedSpawnReasoningEffort(modelID string, args *agent.SpawnAgentArgs, capturedEffort string) string {
	if args != nil && args.ReasoningEffort != nil {
		if value := strings.TrimSpace(*args.ReasoningEffort); value != "" {
			return value
		}
	}
	if value := strings.TrimSpace(capturedEffort); value != "" {
		return value
	}
	if strings.TrimSpace(modelID) == "" {
		return ""
	}
	manager := c.modelsManagerForSpawn()
	if manager == nil {
		return ""
	}
	return strings.TrimSpace(manager.GetModelInfo(modelID, nil).DefaultReasoningLevel)
}

// modelsManagerForSpawn mirrors the exec lane's accessor: the running agent's
// catalog when it exposes one, otherwise the bundled static catalog.
func (c *runtimeAgentController) modelsManagerForSpawn() model.ModelsManager {
	if c == nil || c.router == nil {
		return nil
	}
	if runner, ok := c.router.services.Agent.(*model.ResponsesAgentRunner); ok && runner != nil && runner.ModelsManager != nil {
		return runner.ModelsManager
	}
	return model.NewBundledModelsManager()
}

// spawnAgentDefaults returns the invoking turn's configured subagent defaults
// (Rust `config.agent_default_subagent_model` and
// `agent_default_subagent_reasoning_effort`, parsed from the `[agents]` table).
func (c *runtimeAgentController) spawnAgentDefaults() (string, string) {
	if c == nil || c.router == nil {
		return "", ""
	}
	params := c.router.activeTurnParams(c.parentID)
	if params == nil {
		return "", ""
	}
	cfg, err := c.router.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return "", ""
	}
	agentsConfig, err := cfg.AgentsConfig(c.router.configBaseDirForAgents())
	if err != nil || agentsConfig == nil {
		return "", ""
	}
	return strings.TrimSpace(agentsConfig.DefaultSubagentModel), strings.TrimSpace(agentsConfig.DefaultSubagentReasoningEffort)
}

// resolveSpawnModelOverrides mirrors Rust's
// `apply_requested_spawn_agent_model_overrides`: a requested model - or the
// configured `agents.default_subagent_model` - must exist for the active
// multi-agent backend, and a requested effort - or
// `agents.default_subagent_reasoning_effort` - must be supported by the resolved
// model. When only a model is requested its default reasoning level applies.
// Explicit tool arguments win over the configured defaults, and both win over
// the invoking step's captured settings.
func (c *runtimeAgentController) resolveSpawnModelOverrides(args *agent.SpawnAgentArgs) error {
	if c == nil || args == nil {
		return nil
	}
	manager := c.modelsManagerForSpawn()
	if manager == nil {
		return nil
	}
	requestedModel := ""
	if args.Model != nil {
		requestedModel = strings.TrimSpace(*args.Model)
	}
	requestedEffort := ""
	if args.ReasoningEffort != nil {
		requestedEffort = strings.TrimSpace(*args.ReasoningEffort)
	}
	defaultModel, defaultEffort := c.spawnAgentDefaults()
	if requestedModel == "" {
		requestedModel = defaultModel
	}
	if requestedEffort == "" {
		requestedEffort = defaultEffort
	}
	if requestedModel == "" && requestedEffort == "" {
		return nil
	}

	capturedModel, _, _ := c.capturedSpawnSettings()
	selectedModel := capturedModel
	var selectedPreset *model.ModelPreset
	if requestedModel != "" {
		// Rust #60049: a child reads the catalog its selector already loaded.
		// Reading offline would let an older on-disk cache replace the parent's
		// in-memory snapshot, dropping capabilities such as tool_search.
		presets := manager.ListModels(model.RefreshInMemory)
		name, err := model.SpawnAgentModelName(presets, requestedModel, string(c.version))
		if err != nil {
			return err
		}
		selectedModel = name
		for i := range presets {
			if presets[i].Model == name {
				selectedPreset = &presets[i]
				break
			}
		}
		value := selectedModel
		args.Model = &value
	}
	if requestedEffort != "" {
		info := manager.GetModelInfo(selectedModel, nil)
		if err := model.ValidateSpawnAgentReasoningEffort(selectedModel, info.SupportedReasoningLevels, requestedEffort); err != nil {
			return err
		}
		value := requestedEffort
		args.ReasoningEffort = &value
	} else if selectedPreset != nil && strings.TrimSpace(selectedPreset.DefaultReasoningLevel) != "" {
		value := strings.TrimSpace(selectedPreset.DefaultReasoningLevel)
		args.ReasoningEffort = &value
	}
	// Rust #63376: a per-spawn tier is honored only when the exposing setting is
	// on, and an explicit tier must be available for the child's model.
	if args.ServiceTier != nil && c.spawnServiceTierExposed() {
		tier := strings.TrimSpace(*args.ServiceTier)
		if tier == "" {
			args.ServiceTier = nil
		} else {
			info := manager.GetModelInfo(selectedModel, nil)
			if err := validateAgentSpawnServiceTier(selectedModel, &info, tier, c.spawnFeatureSettings()); err != nil {
				return err
			}
			value := model.NormalizeServiceTierRequestValue(tier)
			args.ServiceTier = &value
		}
	} else {
		args.ServiceTier = nil
	}
	return nil
}

// spawnServiceTierExposed reports whether the invoking turn enables
// `multi_agent_v2.expose_spawn_agent_service_tier` (Rust #63376).
func (c *runtimeAgentController) spawnServiceTierExposed() bool {
	if c == nil || c.router == nil {
		return false
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return false
	}
	cfg, err := c.router.effectiveConfigForTurn(active.Params)
	if err != nil || cfg == nil {
		return false
	}
	v2, err := cfg.MultiAgentV2Config(0)
	return err == nil && v2 != nil && v2.ExposeSpawnAgentServiceTier
}

// spawnFeatureSettings returns the invoking turn's feature enablement so an
// explicit tier obeys the same policy as a configured one.
func (c *runtimeAgentController) spawnFeatureSettings() map[string]bool {
	if c == nil || c.router == nil {
		return nil
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return nil
	}
	cfg, err := c.router.effectiveConfigForTurn(active.Params)
	if err != nil || cfg == nil {
		return nil
	}
	return cfg.FeatureSettings()
}

// validateAgentSpawnServiceTier mirrors Rust #63376's explicit-tier rejection:
// `default` is always accepted, and every other tier needs model support and
// the policy feature that owns it.
func validateAgentSpawnServiceTier(modelID string, info *model.ModelInfo, tier string, settings map[string]bool) error {
	tier = model.NormalizeServiceTierRequestValue(tier)
	if tier == model.ServiceTierDefaultRequestValue {
		return nil
	}
	if !model.SupportsServiceTier(info, tier) || !features.ServiceTierEnabled(settings, tier) {
		return fmt.Errorf("Service tier `%s` is unavailable for model `%s`. Omit service_tier to inherit the usual tier.", tier, modelID)
	}
	return nil
}

// capturedSpawnSettings returns the invoking turn's captured model, effective
// reasoning effort and reasoning summary (Rust #46075's `step_context.settings`).
// A settings update during the active turn rewrites those live values, so a
// spawn must read them instead of the thread record's older snapshot. Empty
// strings mean the invoking turn is not live and callers should fall back.
func (c *runtimeAgentController) capturedSpawnSettings() (string, string, string) {
	if c == nil || c.router == nil || strings.TrimSpace(c.parentID) == "" {
		return "", "", ""
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return "", "", ""
	}
	// Only the turn that owns this controller carries its captured settings.
	if expected := strings.TrimSpace(c.parentTurnID); expected != "" && strings.TrimSpace(active.TurnID) != expected {
		return "", "", ""
	}
	params := active.Params
	effort := ""
	if cfg, err := c.router.effectiveConfigForTurn(params); err == nil {
		effort = appReasoningEffortForTurn(cfg, params)
	}
	return strings.TrimSpace(params.Model), effort, stringPtrValue(params.Summary)
}

// multiAgentV2DynamicToolsEnabled reports whether the disabled-by-default
// `multi_agent_v2_dynamic_tools` feature is enabled for the active parent turn
// (Rust #50082).
func (c *runtimeAgentController) multiAgentV2DynamicToolsEnabled() bool {
	if c == nil || c.router == nil {
		return false
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return false
	}
	cfg, err := c.router.effectiveConfigForTurn(active.Params)
	if err != nil || cfg == nil {
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), "multi_agent_v2_dynamic_tools")
}

// agentSessionRoot returns the session root of a thread. Rust records a session id
// as its root thread id, so the session a V1 tool handle is scoped to is the top
// of the target's parent lineage (Rust #65287). It reuses the identity walk the
// controller itself was built with, so an agent of this session always matches.
func (c *runtimeAgentController) agentSessionRoot(threadID string) string {
	if c == nil || c.router == nil {
		return strings.TrimSpace(threadID)
	}
	root, _ := c.router.runtimeAgentIdentity(threadID)
	return root
}

// ownsAgent reports whether a target belongs to the controller's session. Rust
// #65287 checks ownership before V1 tools may send input, interrupt, wait on,
// close or resume an agent, so a thread id cannot reach another session.
func (c *runtimeAgentController) ownsAgent(threadID string) bool {
	if c == nil || c.router == nil {
		return false
	}
	scope := strings.TrimSpace(c.rootID)
	if scope == "" {
		scope = c.agentSessionRoot(c.parentID)
	}
	if scope == "" {
		return true
	}
	return c.agentSessionRoot(threadID) == scope
}

func (c *runtimeAgentController) SendInput(ctx context.Context, args *agent.SendInputArgs) (*agent.SendInputResult, error) {
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	target, _, err := c.resolveTarget(args.Target)
	if err != nil {
		return &agent.SendInputResult{SubmissionID: ""}, nil
	}
	targetRecord, err := c.router.threadRecord(session.ThreadID(target), true, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return &agent.SendInputResult{SubmissionID: ""}, nil
		}
		return nil, err
	}
	// Rust #65287: a thread id must not reach an agent owned by another session.
	if !c.ownsAgent(target) {
		return &agent.SendInputResult{SubmissionID: ""}, nil
	}
	helperProgram, err := c.resolveHelperDaybreakProgram(target, targetRecord)
	if err != nil {
		return nil, err
	}
	c.router.waitSamplingTerminal(target)
	if active := c.router.activeRuntimeTurnSnapshot(target); active != nil {
		if !args.Interrupt {
			return nil, fmt.Errorf("agent %s already has an active turn", target)
		}
		if _, err := c.router.handleTurnInterrupt(requestWithInternalParams(MethodTurnInterrupt, turn.TurnInterruptParams{ThreadID: target, TurnID: active.ID})); err != nil {
			return nil, err
		}
	}
	prompt := agentStringValue(args.Message)
	if prompt == "" && len(args.Items) == 0 {
		return nil, fmt.Errorf("message or items is required")
	}
	response, err := c.router.handleTurnStart(requestWithInternalParams(MethodTurnStart, turn.TurnStartParams{ThreadID: target, Prompt: prompt, AdditionalInputItems: append([]any(nil), args.Items...), ParentTurnID: c.parentTurnID, CoreCyberAccessProgram: helperProgram}))
	if err != nil {
		return nil, err
	}
	return &agent.SendInputResult{SubmissionID: response.Turn.ID}, nil
}
func (c *runtimeAgentController) WaitAgent(ctx context.Context, args *agent.WaitAgentArgs) (*agent.WaitAgentResult, error) {
	// Rust requires explicit targets for V1 wait_agent
	// (parse_agent_id_targets rejects empty lists) and returns only final
	// statuses; an empty result with timed_out=true means no target finished
	// before the deadline.
	if args == nil || len(args.Targets) == 0 {
		return nil, fmt.Errorf("agent ids must be non-empty")
	}
	timeout := agent.MultiAgentV1DefaultWait
	if args.TimeoutMS != nil {
		timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
		if timeout <= 0 {
			return nil, fmt.Errorf("timeout_ms must be greater than zero")
		}
		if timeout < agent.MultiAgentV1MinWait {
			timeout = agent.MultiAgentV1MinWait
		}
		if timeout > agent.MultiAgentV1MaxWait {
			timeout = agent.MultiAgentV1MaxWait
		}
	}
	collectFinal := func(final map[string]agent.AgentMessageStatus) *agent.WaitAgentResult {
		if len(final) == 0 {
			return nil
		}
		return &agent.WaitAgentResult{Status: final, TimedOut: false}
	}
	// Rust #65287: an agent owned by another session is reported as not found
	// instead of exposing its status, and it is never listed as a receiver.
	waitStatus := func(target string) agent.AgentMessageStatus {
		if !c.ownsAgent(target) {
			return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusNotFound}
		}
		return c.status(target)
	}
	final := map[string]agent.AgentMessageStatus{}
	for _, target := range args.Targets {
		target = strings.TrimSpace(target)
		status := waitStatus(target)
		if status.IsFinal() {
			final[target] = status
		}
	}
	if result := collectFinal(final); result != nil {
		return result, nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		delay := time.Until(deadline)
		if delay > 200*time.Millisecond {
			delay = 200 * time.Millisecond
		}
		if delay <= 0 {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		for _, target := range args.Targets {
			target = strings.TrimSpace(target)
			status := waitStatus(target)
			if status.IsFinal() {
				final[target] = status
			}
		}
		if result := collectFinal(final); result != nil {
			return result, nil
		}
	}
	return &agent.WaitAgentResult{Status: map[string]agent.AgentMessageStatus{}, TimedOut: true}, nil
}
func (c *runtimeAgentController) ResumeAgent(ctx context.Context, args *agent.ResumeAgentArgs) (*agent.ResumeAgentResult, error) {
	if args == nil || strings.TrimSpace(args.ID) == "" {
		return nil, fmt.Errorf("id is required")
	}
	if c.version == agent.VersionV1 && c.maxDepth >= 0 && c.depth+1 > c.maxDepth {
		return nil, agent.ErrAgentDepthLimitReached
	}
	id := strings.TrimSpace(args.ID)
	// Rust #47244: resume_agent reuses the loaded thread or restores it from
	// its rollout on ThreadNotFound. threadRecord owns that fallback and
	// persists the recovered record before metadata/status are returned.
	record, err := c.router.threadRecord(session.ThreadID(id), true, false)
	if errors.Is(err, session.ErrThreadNotFound) {
		return &agent.ResumeAgentResult{Status: agent.AgentMessageStatus{Kind: agent.AgentMessageStatusNotFound}}, nil
	}
	if err != nil {
		return nil, err
	}
	// Rust #65287: resuming another session's agent reports it as not found.
	if !c.ownsAgent(id) {
		return &agent.ResumeAgentResult{Status: agent.AgentMessageStatus{Kind: agent.AgentMessageStatusNotFound}}, nil
	}
	if record.Archived {
		if _, err := c.router.services.ThreadRouter.store.Unarchive(record.ID); err != nil {
			return nil, err
		}
	}
	registry := c.registry
	if registry == nil {
		registry = c.router.runtimeAgentRegistry(c.rootID)
	}
	registry.RegisterSpawnedThread(agent.Metadata{ThreadID: id, Path: agent.AgentPath(record.Metadata.AgentPath), Nickname: record.Metadata.AgentNickname, Role: record.Metadata.AgentRole})
	if c.router.agentRegistry != registry {
		c.router.agentRegistry.RegisterSpawnedThread(agent.Metadata{ThreadID: id, Path: agent.AgentPath(record.Metadata.AgentPath), Nickname: record.Metadata.AgentNickname, Role: record.Metadata.AgentRole})
	}
	if c.router.services.SpawnGraph != nil {
		_ = c.router.services.SpawnGraph.UpsertThreadSpawnEdge(string(record.ParentThreadID), id, agent.ThreadSpawnEdgeOpen)
	}
	c.router.emitSubagentThreadInitializedAnalytics(ctx, record, threadInitializationModeResumed)
	// Rust #62567: the child's next turn attempt is a resumed one.
	c.router.noteSubagentResume(id)
	return &agent.ResumeAgentResult{Status: c.status(id)}, nil
}
func (c *runtimeAgentController) CloseAgent(ctx context.Context, args *agent.CloseAgentArgs) (*agent.CloseAgentResult, error) {
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	target, err := c.closeAgentTarget(args.Target)
	if err != nil {
		return nil, err
	}
	previous := c.status(target)
	// Rust's close_agent shuts down the target and any open descendants
	// reachable from the spawn tree (shutdown_agent_tree). Rust #51515: the
	// teardown records a bounded, payload-free failure report instead of
	// dropping cleanup errors; the report travels back in the result.
	state := agent.NewAgentTreeShutdownState(c.agentTreeID())
	closeIDs := []string{target}
	if c.router.services.SpawnGraph != nil {
		openStatus := agent.ThreadSpawnEdgeOpen
		if descendants, listErr := c.router.services.SpawnGraph.ListThreadSpawnDescendants(target, &openStatus); listErr == nil {
			closeIDs = append(closeIDs, descendants...)
		} else {
			state.RecordFailure(agent.AgentTreeShutdownOperationFailed("list_descendants", "list_open_descendants", target, agentShutdownErrorKind(listErr)))
		}
	}
	for _, id := range closeIDs {
		c.closeAgentThread(state, id)
	}
	result := &agent.CloseAgentResult{PreviousStatus: previous}
	if report := state.Report(); !report.Empty() {
		result.ShutdownReport = &report
	}
	// Rust #62567: an accepted stop counts even when the target was already
	// idle or unloaded.
	c.router.recordSubagentStopAccepted(ctx, c.rootID, c.parentID, target, telemetry.SubagentStopActionClose, previous)
	return result, nil
}

// closeAgentTarget resolves a close target through the live registry and then
// the persisted agent graph, so a known agent that is no longer loaded still
// closes (Rust #47252 returns an Unloaded snapshot for it). Unexpected lookup
// failures propagate before any shutdown begins instead of being reported as a
// missing agent.
func (c *runtimeAgentController) closeAgentTarget(target string) (string, error) {
	threadID, _, err := c.resolveTarget(target)
	if err == nil && c.ownsAgent(threadID) {
		return threadID, nil
	}
	record, recordErr := c.router.threadRecord(session.ThreadID(strings.TrimSpace(target)), true, false)
	if recordErr == nil && record != nil && persistedAgentRecord(record) && c.ownsAgent(string(record.ID)) {
		return string(record.ID), nil
	}
	if recordErr != nil && !errors.Is(recordErr, session.ErrThreadNotFound) {
		return "", recordErr
	}
	return "", err
}

// SuspendedAgentTree reports the turns one agent-tree suspension interrupted.
// Rust #61198 returns the root turn and each named V2 child turn so a
// replacement host resumes exactly the work that was running.
type SuspendedAgentTree struct {
	RootTurnID string
	ChildTurns map[string]string
}

// SuspendAgentTree stops the target's open tree without closing it: active
// turns of the target and its open descendants are cancelled and awaited, while
// thread records, environments and queued agent mail stay intact so the tree
// can be loaded again without starting model turns (Rust #61198
// suspend_agent_tree).
func (c *runtimeAgentController) SuspendAgentTree(ctx context.Context, target string) (*SuspendedAgentTree, error) {
	if c == nil || c.router == nil || c.router.threads == nil {
		return nil, fmt.Errorf("agent runtime is unavailable")
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, fmt.Errorf("target is required")
	}
	rootID, err := c.closeAgentTarget(target)
	if err != nil {
		return nil, err
	}
	threadIDs := []string{rootID}
	if c.router.services.SpawnGraph != nil {
		open := agent.ThreadSpawnEdgeOpen
		descendants, listErr := c.router.services.SpawnGraph.ListThreadSpawnDescendants(rootID, &open)
		if listErr != nil {
			return nil, listErr
		}
		threadIDs = append(threadIDs, descendants...)
	}
	suspended := &SuspendedAgentTree{}
	type stoppedTurn struct {
		threadID string
		turnID   string
		cancel   context.CancelFunc
	}
	stopped := make([]stoppedTurn, 0, len(threadIDs))
	// Serialize with automatic root wake reservation before cancelling a turn.
	// Late mail stays queued while the tree is suspended.
	c.router.agentWakeMu.Lock()
	for _, threadID := range threadIDs {
		c.router.markRuntimeAgentWakesStopped(threadID)
	}
	for _, threadID := range threadIDs {
		active := c.router.threads.ActiveTurn(threadID)
		if active == nil || strings.TrimSpace(active.TurnID) == "" {
			continue
		}
		if threadID == rootID {
			suspended.RootTurnID = active.TurnID
		} else {
			if suspended.ChildTurns == nil {
				suspended.ChildTurns = map[string]string{}
			}
			suspended.ChildTurns[threadID] = active.TurnID
		}
		stopped = append(stopped, stoppedTurn{threadID: threadID, turnID: active.TurnID, cancel: active.Cancel})
	}
	c.router.agentWakeMu.Unlock()
	for _, turn := range stopped {
		if turn.cancel != nil {
			turn.cancel()
		}
	}
	for _, turn := range stopped {
		if err := c.router.threads.WaitTurnEnd(ctx, turn.threadID, turn.turnID); err != nil {
			return suspended, err
		}
	}
	// Rust #61198: suspension persists terminal child results that are still
	// queued for their parent, so the replacement host replays them from the
	// recorded conversation instead of losing this process's mailbox.
	if err := c.router.persistSuspendedAgentResults(time.Now().UTC()); err != nil {
		return suspended, err
	}
	return suspended, nil
}

// LoadSuspendedAgent restores one suspended agent's identity under the current
// root without starting a model turn (Rust #61198 load_suspended_agent). The
// stored record supplies the recorded ancestors and agent path; mail the
// suspension preserved is left queued for the next turn.
func (c *runtimeAgentController) LoadSuspendedAgent(ctx context.Context, target string) (*session.Record, error) {
	if c == nil || c.router == nil {
		return nil, fmt.Errorf("agent runtime is unavailable")
	}
	id := strings.TrimSpace(target)
	if id == "" {
		return nil, fmt.Errorf("id is required")
	}
	record, err := c.router.threadRecord(session.ThreadID(id), true, false)
	if errors.Is(err, session.ErrThreadNotFound) {
		return nil, fmt.Errorf("agent %s is not available", id)
	}
	if err != nil {
		return nil, err
	}
	metadata := agent.Metadata{
		ThreadID: id,
		Path:     agent.AgentPath(record.Metadata.AgentPath),
		Nickname: record.Metadata.AgentNickname,
		Role:     record.Metadata.AgentRole,
	}
	registry := c.registry
	if registry == nil {
		registry = c.router.runtimeAgentRegistry(c.rootID)
	}
	if registry != nil {
		registry.RegisterSpawnedThread(metadata)
	}
	if c.router.agentRegistry != nil && c.router.agentRegistry != registry {
		c.router.agentRegistry.RegisterSpawnedThread(metadata)
	}
	return record, nil
}

// persistedAgentRecord reports whether a thread record belongs to a spawned
// agent, which close_agent can still shut down after the runtime was unloaded.
func persistedAgentRecord(record *session.Record) bool {
	if record == nil {
		return false
	}
	source := strings.ToLower(strings.TrimSpace(record.Metadata.ThreadSource))
	return source == "subagentthreadspawn" || (strings.HasPrefix(source, "subagent") && strings.TrimSpace(record.Metadata.AgentPath) != "")
}

// agentShutdownErrorKind maps an error to a stable, payload-free category for the
// shutdown report (Rust #51515's thread_store_error_kind uses the same idea over
// ThreadStoreError variants).
func agentShutdownErrorKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, session.ErrThreadNotFound):
		return "thread_store_not_found"
	case errors.Is(err, session.ErrThreadArchived):
		return "thread_store_archived"
	case errors.Is(err, session.ErrThreadSectionMissing):
		return "thread_store_section_missing"
	case errors.Is(err, session.ErrConflict):
		return "thread_store_conflict"
	// Rust #54664 classifies the two storage categories added there as their own
	// payload-free kinds, so shutdown diagnostics can tell a retryable failure
	// apart from a write whose outcome is unknown.
	case errors.Is(err, session.ErrRetryable):
		return "thread_store_retryable"
	case errors.Is(err, session.ErrOutcomeUnknown):
		return "thread_store_outcome_unknown"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "operation_error"
	}
}

func (c *runtimeAgentController) closeAgentThread(state *agent.AgentTreeShutdownState, threadID string) {
	if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
		if _, err := c.router.handleTurnInterrupt(requestWithInternalParams(MethodTurnInterrupt, turn.TurnInterruptParams{ThreadID: threadID, TurnID: active.ID})); err != nil {
			state.RecordFailure(agent.AgentTreeShutdownOperationFailed("turn_interrupt", "stop_active_turn", threadID, agentShutdownErrorKind(err)))
		}
	}
	previous := c.status(threadID)
	if previous.Kind != agent.AgentMessageStatusNotFound {
		c.registry.ReleaseSpawnedThread(threadID)
		if c.router.agentRegistry != c.registry {
			c.router.agentRegistry.ReleaseSpawnedThread(threadID)
		}
		if c.router.services.SpawnGraph != nil {
			if err := c.router.services.SpawnGraph.SetThreadSpawnEdgeStatus(threadID, agent.ThreadSpawnEdgeClosed); err != nil {
				state.RecordFailure(agent.AgentTreeShutdownOperationFailed("close_spawn_edge", "set_spawn_edge_closed", threadID, agentShutdownErrorKind(err)))
			}
		}
	}
	c.router.discardRuntimeAgentMessages(threadID)
}

func (c *runtimeAgentController) status(threadID string) agent.AgentMessageStatus {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusNotFound}
	}
	if c.router.activeRuntimeTurnSnapshot(threadID) != nil {
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning}
	}
	record, err := c.router.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusNotFound}
	}
	message := lastAgentMessage(record.Items)
	if len(record.Metadata.RolloutTurns) == 0 {
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusPendingInit, Message: message}
	}
	last := record.Metadata.RolloutTurns[len(record.Metadata.RolloutTurns)-1]
	switch strings.ToLower(strings.TrimSpace(last.Status)) {
	case "failed", "errored":
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusErrored, Message: firstNonEmpty(last.ErrorMessage, message)}
	case "interrupted", "aborted":
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusInterrupted, Message: message}
	case "inprogress", "in_progress", "running":
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning, Message: message}
	default:
		return agent.AgentMessageStatus{Kind: agent.AgentMessageStatusCompleted, Message: message}
	}
}

func (c *runtimeAgentController) SendMessage(ctx context.Context, args *agent.SendMessageArgs) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if args == nil || strings.TrimSpace(args.Target) == "" || strings.TrimSpace(args.Message) == "" {
		return fmt.Errorf("target and message are required")
	}
	threadID, path, err := c.resolveTarget(args.Target)
	if err != nil {
		return err
	}
	args.ResolvedThreadID, args.ResolvedPath = threadID, path
	item := runtimeAgentCommunicationInputItem(c.scopePath, path, args.Message, false, args.Plaintext)
	if active := c.router.threads.ActiveTurn(threadID); active != nil && active.SamplingInterrupt.Requested() {
		c.router.enqueueRuntimeAgentMessage(threadID, item)
		return nil
	}
	if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
		if err := c.router.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: threadID, TurnID: active.ID, InputItems: []any{item}}); err != nil {
			return err
		}
		return nil
	}
	// Rust #64750 MessageDeliveryMode::WakeWorker: a V3 message wakes an idle
	// non-root worker, so the delivery starts a turn in its existing
	// conversation. The recorded delivery boundary carries trigger_turn=true
	// while the model still sees ordinary MESSAGE mail, and a message to /root
	// keeps the root's own wake policy. A waking delivery rides along with the
	// mail already queued for the worker, so it is appended once by the wake.
	if args.WakeWorker && path != "/root" {
		c.startAgentWorkerWake(threadID, item)
		return nil
	}
	c.router.enqueueRuntimeAgentMessage(threadID, item)
	return nil
}

// startAgentWorkerWake starts the wake turn a V3 send_message owes an idle
// worker (Rust #64750). Mail already queued for the worker rides along, the way
// the follow-up task path delivers it, and this delivery's boundary is the
// triggering one.
func (c *runtimeAgentController) startAgentWorkerWake(threadID string, item map[string]any) {
	if c == nil || c.router == nil {
		return
	}
	if c.router.agentWakeShutdown.Load() || c.router.runtimeAgentWakesStopped(threadID) {
		c.router.enqueueRuntimeAgentMessage(threadID, item)
		return
	}
	queued := c.router.drainRuntimeAgentMessages(threadID)
	params := turn.TurnStartParams{
		ThreadID: threadID, CWD: c.cwd, ParentTurnID: c.parentTurnID, RootTurnID: c.rootTurnID,
		TurnTrigger: c.turnTrigger, CoreCyberAccessProgram: c.cyberAccessProgram,
		InitiatingAgentPath: c.scopePath, AdditionalInputItems: append(queued, item),
	}
	params.AgentCommunicationTriggerTurns = make([]bool, len(queued)+1)
	params.AgentCommunicationTriggerTurns[len(queued)] = true
	if _, err := c.router.handleTurnStart(requestWithInternalParams(MethodTurnStart, params)); err != nil {
		c.router.enqueueRuntimeAgentMessage(threadID, item)
		c.router.recordPendingAdmissionWake(threadID, err)
		c.router.notifyRuntimeAgentActivity(c.rootID, fmt.Sprintf("Message to %s failed: %v", threadID, err))
	}
}

func (c *runtimeAgentController) FollowupTask(ctx context.Context, args *agent.FollowupTaskArgs) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if args == nil || strings.TrimSpace(args.Target) == "" || strings.TrimSpace(args.Message) == "" {
		return fmt.Errorf("target and message are required")
	}
	threadID, path, err := c.resolveTarget(args.Target)
	if err != nil {
		return err
	}
	if path == "/root" {
		return fmt.Errorf("follow-up tasks can't target the root agent")
	}
	args.ResolvedThreadID, args.ResolvedPath = threadID, path
	if active := c.router.threads.ActiveTurn(threadID); active != nil && active.SamplingInterrupt.Requested() {
		copyArgs := *args
		active.SamplingInterrupt.EnqueueFollowup(func() {
			if err := c.FollowupTask(context.Background(), &copyArgs); err != nil {
				c.router.notifyRuntimeAgentActivity(c.rootID, fmt.Sprintf("Follow-up to %s failed: %v", path, err))
				return
			}
			if next := c.router.threads.ActiveTurn(threadID); next != nil && next.SamplingInterrupt != nil {
				<-next.SamplingInterrupt.Finished()
			}
		})
		return nil
	}
	item := runtimeAgentCommunicationInputItem(c.scopePath, path, args.Message, true, args.Plaintext)
	if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
		return c.router.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: threadID, TurnID: active.ID, InputItems: []any{item}})
	}
	queued := c.router.drainRuntimeAgentMessages(threadID)
	// Rust #51402 `tasks/mod.rs`: the triggered inter-agent communication's
	// author is this turn's initiating agent path.
	params := turn.TurnStartParams{ThreadID: threadID, CWD: c.cwd, ParentTurnID: c.parentTurnID, RootTurnID: c.rootTurnID, TurnTrigger: c.turnTrigger, CoreCyberAccessProgram: c.cyberAccessProgram, InitiatingAgentPath: c.scopePath, AdditionalInputItems: append(queued, item)}
	// Queued mail was accepted without triggering a turn; the follow-up task
	// itself did, matching Rust's per-communication trigger_turn.
	params.AgentCommunicationTriggerTurns = make([]bool, len(queued)+1)
	params.AgentCommunicationTriggerTurns[len(queued)] = true
	_, err = c.router.handleTurnStart(requestWithInternalParams(MethodTurnStart, params))
	return err
}

func (c *runtimeAgentController) WaitForActivity(ctx context.Context, args *agent.WaitForActivityArgs) (*agent.WaitForActivityResult, error) {
	timeout := agent.MultiAgentV2DefaultWait
	if args != nil && args.TimeoutMS != nil {
		timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
	}
	mailbox := c.router.runtimeAgentActivityMailbox(c.rootID)
	// Rust #55644: queued steering input interrupts the wait, including a
	// notifying injection that arrived before it began. Inter-agent mail keeps
	// its own notification channel below, and passive context leaves the wait
	// asleep.
	var steerSignal *tool.YieldSignal
	if steer := c.router.requireSteerMailbox(); steer != nil {
		threadID := firstNonEmpty(c.parentID, c.rootID)
		turnID := c.parentTurnID
		if turnID == "" {
			if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
				turnID = active.ID
			}
		}
		if turnID != "" {
			steerSignal = tool.NewYieldSignal()
			stopSteer := steer.WatchSteer(threadID, turnID, steerSignal)
			defer stopSteer()
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	// Rust's wait_agent V2 handler records the elapsed wait with the outcome it
	// observed; a wait that was dropped (cancelled) has no outcome and is left
	// out (Rust #51332, core/src/tools/handlers/multi_agents_v2/wait.rs).
	started := time.Now()
	recordWait := func(outcome string) {
		if c == nil || c.router == nil || c.router.services.TurnMetrics == nil {
			return
		}
		c.router.services.TurnMetrics.RecordDuration(
			telemetry.MultiAgentWaitDurationMetric,
			time.Since(started),
			map[string]string{"outcome": outcome},
		)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case message := <-mailbox:
		recordWait(telemetry.MultiAgentWaitOutcomeMailbox)
		return &agent.WaitForActivityResult{Message: firstNonEmpty(message, "Wait completed.")}, nil
	case <-steerSignal.Done():
		recordWait(telemetry.MultiAgentWaitOutcomeSteered)
		return &agent.WaitForActivityResult{Message: "Wait interrupted by new input."}, nil
	case <-timer.C:
		recordWait(telemetry.MultiAgentWaitOutcomeTimedOut)
		return &agent.WaitForActivityResult{Message: "Wait timed out.", TimedOut: true}, nil
	}
}

func (c *runtimeAgentController) InterruptAgent(ctx context.Context, args *agent.InterruptAgentArgs) (*agent.InterruptAgentResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if args == nil || strings.TrimSpace(args.Target) == "" {
		return nil, fmt.Errorf("target is required")
	}
	threadID, path, err := c.resolveTarget(args.Target)
	if err != nil {
		return nil, err
	}
	if path == "/root" {
		return nil, fmt.Errorf("root is not a spawned agent")
	}
	if threadID == c.parentID {
		// Rust #65025: a V3 worker may target itself to stop after its tool
		// batch. The stop belongs to this sampling attempt, so a send_message
		// failure in the same batch still reaches the worker.
		// Rust #65061 restricts the self target to `stop_agent`; the V2
		// interrupt_agent tool keeps rejecting a self target.
		if signal := tool.WorkerSelfStopFromContext(ctx); signal != nil && args.Stop {
			if err := c.ensureStoppableWorker(); err != nil {
				return nil, err
			}
			signal.RequestStop()
			c.router.recordSubagentStopAccepted(ctx, c.rootID, c.parentID, threadID, telemetry.SubagentStopActionStop, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning})
			return &agent.InterruptAgentResult{PreviousStatus: agent.V2AgentStatusValue(agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning})}, nil
		}
		return nil, fmt.Errorf("an agent cannot interrupt itself; return your result and let the parent interrupt you if needed")
	}
	args.ResolvedThreadID, args.ResolvedPath = threadID, path
	previous := c.status(threadID)
	interruptedTurnID := ""
	if active := c.router.activeRuntimeTurnSnapshot(threadID); active != nil {
		interruptedTurnID = active.ID
		graceful := c.router.requestAgentSamplingInterrupt(threadID, active.ID)
		if !graceful {
			if _, err := c.router.handleTurnInterrupt(requestWithInternalParams(MethodTurnInterrupt, turn.TurnInterruptParams{ThreadID: threadID, TurnID: active.ID})); err != nil {
				return nil, err
			}
		}
	}
	action := telemetry.SubagentStopActionInterrupt
	if args.Stop {
		// Rust #65061: a stop waits for the interrupted turn to release its
		// execution slot before the caller proceeds (Rust `stop_worker`), while
		// queued input may immediately reclaim it. The slot clears during the
		// turn's own teardown, so this only observes the handoff.
		action = telemetry.SubagentStopActionStop
		if interruptedTurnID != "" {
			if err := c.router.threads.WaitTurnEnd(ctx, threadID, interruptedTurnID); err != nil {
				return nil, err
			}
		}
	}
	c.router.notifyRuntimeAgentActivity(c.rootID, "Wait completed.")
	c.router.recordSubagentStopAccepted(ctx, c.rootID, c.parentID, threadID, action, previous)
	return &agent.InterruptAgentResult{PreviousStatus: agent.V2AgentStatusValue(previous)}, nil
}

// ensureStoppableWorker mirrors Rust #65025's `ensure_stoppable_worker`: only a
// V3 worker may stop itself through `stop_agent`.
func (c *runtimeAgentController) ensureStoppableWorker() error {
	if c == nil || c.version != agent.VersionV3 {
		return fmt.Errorf("stop_agent requires a V3 worker")
	}
	if c.parentID == "" || c.rootID == "" || c.parentID == c.rootID {
		return fmt.Errorf("stop_agent requires a V3 worker")
	}
	return nil
}

func (c *runtimeAgentController) ListAgents(ctx context.Context, args *agent.ListAgentsArgs) ([]agent.LiveAgent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefix := ""
	if args != nil && args.PathPrefix != nil {
		prefix = runtimeCanonicalAgentPath(c.scopePath, *args.PathPrefix)
	}
	live := []agent.LiveAgent{}
	if prefix == "" || strings.HasPrefix("/root", prefix) {
		live = append(live, agent.LiveAgent{
			ThreadID: c.rootID,
			Metadata: agent.Metadata{ThreadID: c.rootID, Path: "/root"},
			Status:   agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning},
		})
	}
	for _, metadata := range c.registry.LiveAgents() {
		path := string(metadata.Path)
		if prefix != "" && !agent.AgentPath(path).MatchesPrefix(agent.AgentPath(prefix)) {
			continue
		}
		live = append(live, agent.LiveAgent{ThreadID: metadata.ThreadID, Metadata: metadata, Status: c.status(metadata.ThreadID)})
	}
	return live, nil
}

func (r *RuntimeRouter) enqueueRuntimeAgentMessage(threadID string, item any) {
	if r == nil || strings.TrimSpace(threadID) == "" || item == nil {
		return
	}
	r.agentMessagesMu.Lock()
	r.agentMessages[threadID] = append(r.agentMessages[threadID], item)
	r.agentMessagesMu.Unlock()
	r.publishAgentActivity(threadID)
	r.maybeWakeRootForPendingAgentMessages(threadID)
}

func (r *RuntimeRouter) drainRuntimeAgentMessages(threadID string) []any {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	r.agentMessagesMu.Lock()
	defer r.agentMessagesMu.Unlock()
	items := append([]any(nil), r.agentMessages[threadID]...)
	delete(r.agentMessages, threadID)
	return items
}

// runtimeAgentMessageIsTerminalResult reports whether queued mail is a child's
// terminal result, Rust's `PendingAgentMessage::is_terminal_result`: only a
// result delivery awaits a confirmed write to the recipient's history, so a
// handoff must persist it instead of leaving it in this process's queue.
func runtimeAgentMessageIsTerminalResult(item any) bool {
	payload, ok := configurationUpdatePayload(item)
	if !ok || strings.TrimSpace(stringFromMap(payload, "type")) != "agent_message" {
		return false
	}
	blocks, _ := payload["content"].([]any)
	for _, block := range blocks {
		object, ok := block.(map[string]any)
		if !ok || strings.TrimSpace(stringFromMap(object, "type")) != "input_text" {
			continue
		}
		return strings.HasPrefix(stringFromMap(object, "text"), "Message Type: FINAL_ANSWER\n")
	}
	return false
}

// runtimeAgentMessageTriggersTurn reports whether queued mail is an explicit
// follow-up: an inter-agent communication with Rust's trigger_turn flag set,
// which Go records as a NEW_TASK envelope instead of a plain MESSAGE.
func runtimeAgentMessageTriggersTurn(item any) bool {
	payload, ok := configurationUpdatePayload(item)
	if !ok || strings.TrimSpace(stringFromMap(payload, "type")) != "agent_message" {
		return false
	}
	blocks, _ := payload["content"].([]any)
	for _, block := range blocks {
		object, ok := block.(map[string]any)
		if !ok || strings.TrimSpace(stringFromMap(object, "type")) != "input_text" {
			continue
		}
		return strings.HasPrefix(stringFromMap(object, "text"), "Message Type: NEW_TASK\n")
	}
	return false
}

// runtimeAgentMessageIsAgentMessage reports whether queued input is inter-agent
// mail. Rust #62348 records every accepted AgentMessage item before an
// interrupted turn's teardown discards pending input.
func runtimeAgentMessageIsAgentMessage(item any) bool {
	payload, ok := configurationUpdatePayload(item)
	return ok && strings.TrimSpace(stringFromMap(payload, "type")) == "agent_message"
}

// takeRuntimeAgentTerminalResults removes and returns the queued terminal
// results for one thread. Other mail keeps its order, so a handoff only takes
// the deliveries that Rust would flush before shutdown.
func (r *RuntimeRouter) takeRuntimeAgentTerminalResults(threadID string) []any {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	r.agentMessagesMu.Lock()
	defer r.agentMessagesMu.Unlock()
	queued := r.agentMessages[threadID]
	if len(queued) == 0 {
		return nil
	}
	kept := make([]any, 0, len(queued))
	var results []any
	for _, item := range queued {
		if runtimeAgentMessageIsTerminalResult(item) {
			results = append(results, item)
			continue
		}
		kept = append(kept, item)
	}
	if len(results) == 0 {
		return nil
	}
	if len(kept) == 0 {
		delete(r.agentMessages, threadID)
	} else {
		r.agentMessages[threadID] = kept
	}
	return results
}

// persistSuspendedAgentResults writes every queued terminal child result into
// its recipient's history and rollout before a tree handoff (Rust #61198
// `save_evicted_parent_results`). A replacement host therefore replays the
// result from the recorded conversation instead of depending on this process's
// mailbox. The mail is consumed only after the append is visible in the
// recipient's record, so an interrupted handoff surfaces an error instead of
// silently dropping the result.
func (r *RuntimeRouter) persistSuspendedAgentResults(now time.Time) error {
	if r == nil || !r.hasRuntimeThreadStore() {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	r.agentMessagesMu.Lock()
	threadIDs := make([]string, 0, len(r.agentMessages))
	for threadID := range r.agentMessages {
		threadIDs = append(threadIDs, threadID)
	}
	r.agentMessagesMu.Unlock()
	sort.Strings(threadIDs)
	var firstErr error
	for index, threadID := range threadIDs {
		results := r.takeRuntimeAgentTerminalResults(threadID)
		if len(results) == 0 {
			continue
		}
		// Queued results did not start a turn, so their boundary carries
		// trigger_turn=false exactly like mail drained by the next turn.
		idPrefix := fmt.Sprintf("agent-result-%s-%d-%d", safeIdentifier(threadID), now.UTC().UnixNano(), index)
		r.persistRuntimeAgentCommunicationItems(threadID, "", results, nil, idPrefix, now)
		recorded, _ := r.recordedAgentCommunications(threadID)
		for _, item := range results {
			payload, _ := configurationUpdatePayload(item)
			id := strings.TrimSpace(stringFromMap(payload, "id"))
			if id == "" || recorded[id] {
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("persist suspended agent result for %s: append was not recorded", threadID)
			}
		}
	}
	return firstErr
}

// preserveQueuedAgentMessagesOnInterrupt records inter-agent mail that the
// interrupted turn already acknowledged but never sampled (Rust #62348). The
// next model request must carry it exactly once from history rather than losing
// it when the turn clears its pending input.
func (r *RuntimeRouter) preserveQueuedAgentMessagesOnInterrupt(threadID string, turnID string, now time.Time) {
	if r == nil {
		return
	}
	mailbox := r.requireSteerMailbox()
	if mailbox == nil {
		return
	}
	items := mailbox.Extract(threadID, turnID, runtimeAgentMessageIsAgentMessage)
	if len(items) == 0 {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	prefix := fmt.Sprintf("agent-interrupt-%s-%d", safeIdentifier(threadID), now.UTC().UnixNano())
	r.persistRuntimeAgentCommunicationItems(threadID, turnID, items, nil, prefix, now)
}

// maybeWakeRootForPendingAgentMessages mirrors Rust #54961's
// `reserve_pending_work_turn`: queue-only mail starts a new turn only for an
// idle root session whose feature is enabled. The previous turn's settings are
// recovered by the normal turn-start preparation path, while the queued mail is
// delivered as internal additional input.
func (r *RuntimeRouter) maybeWakeRootForPendingAgentMessages(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.agentWakeMu.Lock()
	defer r.agentWakeMu.Unlock()
	if r.activeRuntimeTurnSnapshot(threadID) != nil {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || !r.runtimeAgentMessageWakeEligible(threadID, record) {
		return
	}

	r.agentMessagesMu.Lock()
	items := append([]any(nil), r.agentMessages[threadID]...)
	delete(r.agentMessages, threadID)
	r.agentMessagesMu.Unlock()
	if len(items) == 0 {
		return
	}

	if err := r.startAutomaticWakeTurn(threadID, record, items); err != nil {
		r.requeueRuntimeAgentMessages(threadID, items)
		r.recordPendingAdmissionWake(threadID, err)
	}
}

// startAutomaticWakeTurn reserves Rust's automatic wake turn with the previous
// turn's settings and the given additional input.
func (r *RuntimeRouter) startAutomaticWakeTurn(threadID string, record *session.Record, items []any) error {
	if r.agentWakeShutdown.Load() {
		return ErrServerDraining
	}
	params := &turn.TurnStartParams{
		ThreadID:             threadID,
		AdditionalInputItems: items,
		AutomaticWake:        true,
	}
	if previous, ok := r.runtimePreviousTurnContext(threadID, record); ok {
		params.Model = strings.TrimSpace(previous.Model)
		if effort := strings.TrimSpace(previous.Effort); effort != "" {
			params.Effort = &effort
		}
		params.CoreCyberAccessProgram = strings.TrimSpace(previous.CyberAccessProgram)
	}
	// Rust #62585: automatic work stays queued while the published Guardian
	// policy rejects the settings it would start with; a later permitting
	// refresh retries the parked thread.
	if err := r.guardianPolicyBlocksAutomaticWake(params); err != nil {
		r.parkGuardianPolicyWake(threadID)
		return err
	}
	r.clearGuardianPolicyParkedWake(threadID)
	request := requestWithInternalParams(MethodTurnStart, params)
	// Rust #62537: an ordinary automatic wake takes a turn admission permit and
	// holds it through turn registration, so a drain or pause that starts first
	// refuses it and leaves the mail queued. Explicit follow-ups and native
	// child results finish work the sender already admitted and reserve without
	// a permit.
	if automaticWakeBypassesAdmission(items) {
		request.turnAdmissionBypass = true
	} else if r.threads != nil {
		permit, err := r.threads.AdmitTurnWork()
		if err != nil {
			return err
		}
		request.turnAdmission = permit
		defer request.releaseTurnAdmission()
	}
	_, err := r.handleTurnStart(request)
	return err
}

// maybeWakeRootAfterRecordedAgentMail mirrors Rust #63312
// (session/inject.rs::checkpoint_client_injection): plaintext agent mail
// persisted onto an idle native multi-agent v2 root reaches the mailbox
// scheduler's wake rules. The mail already sits in history, so the wake turn
// reads it from there instead of receiving a second queued copy; a turn that
// already started is left alone because it consumed the message.
func (r *RuntimeRouter) maybeWakeRootAfterRecordedAgentMail(threadID string, items []injectedResponseItem) bool {
	if r == nil || !injectedAgentMailBatch(items) {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	return r.wakeRootForRecordedAgentMail(threadID)
}

// wakeRootForRecordedAgentMail re-applies the recorded-mail wake rules for one
// idle native multi-agent v2 root. Rust #62537 retries this decision when turn
// admission reopens, so the wake can also run without the injected batch.
func (r *RuntimeRouter) wakeRootForRecordedAgentMail(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return false
	}
	r.agentWakeMu.Lock()
	defer r.agentWakeMu.Unlock()
	if r.activeRuntimeTurnSnapshot(threadID) != nil {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || !r.runtimeAgentMessageWakeEligible(threadID, record) {
		return false
	}
	cfg, err := r.effectiveConfigForThreadRecord(threadID, record)
	if err != nil || cfg == nil {
		return false
	}
	// Rust gates on MultiAgentVersion::V2 with native tools enabled.
	if !features.Enabled(cfg.FeatureSettings(), "multi_agent_v2") {
		return false
	}
	v2, err := cfg.MultiAgentV2Config(0)
	if err != nil || v2 == nil || v2.DisableNativeTools {
		return false
	}
	// Rust #64680 keeps pending_recorded_mail_sequence as the wake source and
	// reserve_pending_work_turn refuses a wake whose recorded mail was already
	// sampled. Without that gate a retried decision - including the retry after
	// an interrupted turn publishes its terminal event - would start an empty
	// automatic turn.
	withHistory, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || !recordHasUnsampledAgentMail(withHistory) {
		return false
	}
	if err := r.startAutomaticWakeTurn(threadID, record, nil); err != nil {
		r.recordPendingAdmissionWake(threadID, err)
		return false
	}
	return true
}

// recordHasUnsampledAgentMail reports whether recorded plaintext agent mail is
// still newer than the highest completed regular-inference checkpoint, which is
// the recorded-mail half of Rust's reserve_pending_work_turn gate
// (pending_recorded_mail_sequence > sampled_through(history)). A wake turn always
// has mail to read, and mail the previous turn already sampled cannot start a
// second wake.
func recordHasUnsampledAgentMail(record *session.Record) bool {
	if record == nil {
		return false
	}
	sampledThrough := session.MaxSampledThroughSequence(record.Items)
	for i := range record.Items {
		if record.Items[i].Type != "agent_message" {
			continue
		}
		if sequence := session.ItemHistorySequence(&record.Items[i]); sequence > sampledThrough {
			return true
		}
	}
	return false
}

// recordPendingAdmissionWake keeps a thread whose automatic wake a temporary
// workspace pause refused, so reopening admission retries it (Rust #62537
// TurnAdmission::admission_updates -> maybe_start_turn_for_pending_work). A
// draining server never reopens, so its mail waits for the handoff instead.
func (r *RuntimeRouter) recordPendingAdmissionWake(threadID string, err error) {
	if r == nil || !errors.Is(err, errTurnAdmissionPaused) {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.ensureAdmissionResumeHook()
	r.agentWakeRetryMu.Lock()
	if r.agentWakeRetry == nil {
		r.agentWakeRetry = map[string]struct{}{}
	}
	r.agentWakeRetry[threadID] = struct{}{}
	r.agentWakeRetryMu.Unlock()
}

// ensureAdmissionResumeHook subscribes the router to workspace-pause releases
// once, so a refused wake is retried instead of waiting for the next delivery.
func (r *RuntimeRouter) ensureAdmissionResumeHook() {
	if r == nil || r.threads == nil {
		return
	}
	r.agentWakeRetryMu.Lock()
	registered := r.agentWakeRetryHookOnce
	r.agentWakeRetryHookOnce = true
	r.agentWakeRetryMu.Unlock()
	if registered {
		return
	}
	r.threads.RegisterAdmissionResumeHook(r.retryPendingAdmissionWakes)
}

// retryPendingAdmissionWakes re-runs the wake rules for every thread whose
// automatic wake the ended pause refused.
func (r *RuntimeRouter) retryPendingAdmissionWakes() {
	if r == nil {
		return
	}
	r.agentWakeRetryMu.Lock()
	threadIDs := make([]string, 0, len(r.agentWakeRetry))
	for threadID := range r.agentWakeRetry {
		threadIDs = append(threadIDs, threadID)
	}
	r.agentWakeRetry = map[string]struct{}{}
	r.agentWakeRetryMu.Unlock()
	sort.Strings(threadIDs)
	for _, threadID := range threadIDs {
		// Queued mailbox mail is drained by its own wake; recorded mail has no
		// copy to redeliver, so the history wake is re-applied instead.
		r.maybeWakeRootForPendingAgentMessages(threadID)
		r.wakeRootForRecordedAgentMail(threadID)
	}
}

func (r *RuntimeRouter) runtimeAgentMessageWakeEligible(threadID string, record *session.Record) bool {
	if r == nil || record == nil {
		return false
	}
	// Rust #64680 keeps an interrupted turn's slot occupied through
	// `TurnAborted`; mail recorded in that window must wait for the terminal
	// event before it can start a wake turn.
	if r.threadHasFinishingTurn(threadID) {
		return false
	}
	if r.agentWakeShutdown.Load() {
		return false
	}
	// Rust's SessionSource::is_non_root_agent keeps child agents queue-only.
	if strings.TrimSpace(string(record.ParentThreadID)) != "" || runtimeRecordIsSubagent(record) {
		return false
	}
	if r.runtimeAgentWakesStopped(threadID) || runtimeAgentMessagesInterrupted(record) {
		return false
	}
	settings := r.threadSettingsForTurn(threadID)
	if runtimeCollaborationModeIsPlan(settings) {
		return false
	}

	cfg, err := r.effectiveConfigForThreadRecord(threadID, record)
	return err == nil && cfg != nil && features.Enabled(cfg.FeatureSettings(), "wake_on_agent_messages")
}

// beginInterruptedTurnFinish records that `turnID` is being interrupted and has
// not published its terminal notification yet (Rust #64680 ActiveTurn.finishing).
// Wake decisions consult threadHasFinishingTurn so agent mail arriving during the
// interruption starts a turn only after TurnAborted is published.
func (r *RuntimeRouter) beginInterruptedTurnFinish(threadID string, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	r.agentTurnFinishMu.Lock()
	defer r.agentTurnFinishMu.Unlock()
	if r.agentTurnFinishing == nil {
		r.agentTurnFinishing = map[string]string{}
	}
	r.agentTurnFinishing[threadID] = turnID
}

// completeInterruptedTurnFinish releases the finish marker once the interrupted
// turn's terminal notification is published. It is a no-op for turns that were
// never marked.
func (r *RuntimeRouter) completeInterruptedTurnFinish(threadID string, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	r.agentTurnFinishMu.Lock()
	defer r.agentTurnFinishMu.Unlock()
	if r.agentTurnFinishing[threadID] == turnID {
		delete(r.agentTurnFinishing, threadID)
	}
}

// threadHasFinishingTurn reports whether an interrupted turn on this thread is
// still publishing its terminal notification.
func (r *RuntimeRouter) threadHasFinishingTurn(threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	r.agentTurnFinishMu.Lock()
	defer r.agentTurnFinishMu.Unlock()
	_, ok := r.agentTurnFinishing[threadID]
	return ok
}

// effectiveConfigForThreadRecord resolves the thread's configuration for wake
// decisions, reusing the CWD and config overrides the thread settings carry.
func (r *RuntimeRouter) effectiveConfigForThreadRecord(threadID string, record *session.Record) (*config.Config, error) {
	if r == nil || record == nil {
		return nil, errors.New("thread config requires a thread record")
	}
	params := &turn.TurnStartParams{ThreadID: threadID}
	if settings := r.threadSettingsForTurn(threadID); settings != nil {
		params.CWD = threadSettingsCWD(settings)
	}
	params.Config = threadRecordConfigOverrides(record)
	return r.effectiveConfigForTurn(params)
}

// routesInjectedAgentMail reports whether an injection batch takes the native
// mailbox path Rust #62292/#62537 use: the target is a native child agent with
// native tools enabled and the batch is plaintext agent mail. Roots keep the
// persisted history-injection path.
func (r *RuntimeRouter) routesInjectedAgentMail(threadID string, items []injectedResponseItem) bool {
	if r == nil || strings.TrimSpace(threadID) == "" || !injectedAgentMailBatch(items) {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return false
	}
	if strings.TrimSpace(string(record.ParentThreadID)) == "" && !runtimeRecordIsSubagent(record) {
		return false
	}
	settings := r.threadSettingsForTurn(threadID)
	params := &turn.TurnStartParams{ThreadID: threadID}
	if settings != nil {
		params.CWD = threadSettingsCWD(settings)
	}
	params.Config = threadRecordConfigOverrides(record)
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return false
	}
	v2, err := cfg.MultiAgentV2Config(0)
	return err == nil && v2 != nil && !v2.DisableNativeTools
}

func runtimeAgentMessagesInterrupted(record *session.Record) bool {
	if record == nil || len(record.Metadata.RolloutTurns) == 0 {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(record.Metadata.RolloutTurns[len(record.Metadata.RolloutTurns)-1].Status))
	return status == "interrupted" || status == "aborted"
}

func runtimeCollaborationModeIsPlan(settings *Settings) bool {
	if settings == nil {
		return false
	}
	mode := collaborationModeFromAnyMap(settings.CollaborationMode)
	return mode != nil && mode.Mode == ModeKindPlan
}

// automaticWakeReservation reports whether the active turn is a reserved
// automatic wake that has not yet started its task. Rust #56330's
// `take_active_turn` clears such a reservation instead of aborting a task, and
// the reservation must keep its mail for an explicit follow-up.
func automaticWakeReservation(active *activeRuntimeTurn) bool {
	return active != nil && active.Params != nil && active.Params.AutomaticWake && !active.TaskStarted
}

// runtimeAgentWakesStopped reports whether an interrupted wake reservation is
// still blocking automatic turns. Rust models this with AgentStatus::Interrupted
// on the session; Go persists no turn for a rejected reservation, so the stop
// is tracked until the next admitted turn reports the thread as running.
func (r *RuntimeRouter) runtimeAgentWakesStopped(threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	r.agentWakeStateMu.Lock()
	defer r.agentWakeStateMu.Unlock()
	return r.agentWakeStopped[threadID]
}

func (r *RuntimeRouter) markRuntimeAgentWakesStopped(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	threadID = strings.TrimSpace(threadID)
	r.agentWakeStateMu.Lock()
	defer r.agentWakeStateMu.Unlock()
	if r.agentWakeStopped == nil {
		r.agentWakeStopped = map[string]bool{}
	}
	r.agentWakeStopped[threadID] = true
}

// clearRuntimeAgentWakeStopped mirrors Rust replacing AgentStatus::Interrupted
// with Running when a new turn starts, which makes later mail eligible again.
func (r *RuntimeRouter) clearRuntimeAgentWakeStopped(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	threadID = strings.TrimSpace(threadID)
	r.agentWakeStateMu.Lock()
	defer r.agentWakeStateMu.Unlock()
	delete(r.agentWakeStopped, threadID)
}

// revalidateAutomaticWakeTurn mirrors Rust #56330's post-discovery check. Model
// discovery can outlive an interrupt or a settings update, so a reserved wake
// must recheck that it still owns admission and that automatic turns are still
// permitted before its mail is consumed. The turn parameters captured at
// admission remain the configuration this turn runs with.
func (r *RuntimeRouter) revalidateAutomaticWakeTurn(ctx context.Context, threadID string, turnID string, params *turn.TurnStartParams) bool {
	if r == nil || params == nil || !params.AutomaticWake {
		return true
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if ctx != nil && ctx.Err() != nil {
		r.rejectAutomaticWakeReservation(threadID, turnID, false)
		return false
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		// An interrupt already rejected the reservation and preserved its mail.
		return false
	}
	if r.runtimeAgentWakesStopped(threadID) || r.agentWakeShutdown.Load() {
		r.rejectAutomaticWakeReservation(threadID, turnID, false)
		return false
	}
	if runtimeCollaborationModeIsPlan(r.threadSettingsForTurn(threadID)) {
		// Plan mode cannot accept an automatic turn. Keep the mail queued for an
		// explicit follow-up instead of running the reserved work.
		r.rejectAutomaticWakeReservation(threadID, turnID, false)
		return false
	}
	if !r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) { active.TaskStarted = true }) {
		return false
	}
	return true
}

// rejectAutomaticWakeReservation atomically gives up a wake reservation and
// returns its mail to the front of the queue. stopped records an interrupt,
// which must also block later agent messages from restarting automatic work
// (Rust #56330 take_active_turn / mark_interrupted).
func (r *RuntimeRouter) rejectAutomaticWakeReservation(threadID string, turnID string, stopped bool) (*activeRuntimeTurn, bool) {
	if r == nil {
		return nil, false
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	active, ok := r.threads.ConsumeTurnIf(threadID, turnID, false, automaticWakeReservation)
	if !ok {
		return nil, false
	}
	if active.Cancel != nil {
		active.Cancel()
	}
	r.completeAbandonedCommandApprovalsForTurn(threadID, turnID)
	r.finishSkillTurnMetrics(threadID, turnID, TurnStatusInterrupted)
	if r.networkApproval != nil {
		r.networkApproval.cancelPendingForTurn(threadID, turnID)
		r.networkApproval.clearActiveCallsForTurn(threadID, turnID)
	}
	r.clearPendingUnifiedExecItems(threadID, turnID)
	r.requeueRuntimeAgentMessages(threadID, active.Params.AdditionalInputItems)
	if stopped {
		r.markRuntimeAgentWakesStopped(threadID)
	}
	r.releaseRuntimeTurnRecord(threadID, turnID)
	r.clearActiveDiffTracker(threadID, turnID)
	r.scheduleThreadIdleUnload(threadID)
	return active, true
}

// releaseRuntimeTurnRecord removes a rejected reservation from the turn
// service without persisting a terminal turn.
func (r *RuntimeRouter) releaseRuntimeTurnRecord(threadID string, turnID string) {
	if r == nil || r.services.Turns == nil {
		return
	}
	_ = r.services.Turns.Complete(&turn.TurnCompleteParams{
		ThreadID: threadID,
		TurnID:   turnID,
		Status:   string(TurnStatusInterrupted),
	})
}

func (r *RuntimeRouter) requeueRuntimeAgentMessages(threadID string, items []any) {
	if r == nil || strings.TrimSpace(threadID) == "" || len(items) == 0 {
		return
	}
	r.agentMessagesMu.Lock()
	existing := r.agentMessages[threadID]
	queued := make([]any, 0, len(items)+len(existing))
	queued = append(queued, items...)
	queued = append(queued, existing...)
	r.agentMessages[threadID] = queued
	r.agentMessagesMu.Unlock()
	r.publishAgentActivity(threadID)
}

func (r *RuntimeRouter) discardRuntimeAgentMessages(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.agentMessagesMu.Lock()
	delete(r.agentMessages, threadID)
	r.agentMessagesMu.Unlock()
	r.discardInheritedExecPolicy(threadID)
}

func (r *RuntimeRouter) discardAllRuntimeAgentMessages() {
	if r == nil {
		return
	}
	r.agentMessagesMu.Lock()
	r.agentMessages = map[string][]any{}
	r.agentMessagesMu.Unlock()
	r.discardAllInheritedExecPolicies()
}

// agentTreeID is the correlation id of the tree this controller belongs to.
func (c *runtimeAgentController) agentTreeID() string {
	if c == nil {
		return uuid.NewString()
	}
	if id := strings.TrimSpace(c.treeID); id != "" {
		return id
	}
	return uuid.NewString()
}

// runtimeAgentTreeIDFor returns the shared tree id for router+rootID, or a fresh
// one when there is no router to share it through.
func runtimeAgentTreeIDFor(router *RuntimeRouter, rootID string) string {
	if router == nil {
		return uuid.NewString()
	}
	return router.runtimeAgentTreeID(rootID)
}

// runtimeAgentTreeID returns the tree correlation id for one root, generating it
// on first use (Rust #60190 generates the tree id when the tree is loaded rather
// than reusing a thread id, so shutdown reports of two loads never collide).
func (r *RuntimeRouter) runtimeAgentTreeID(rootID string) string {
	key := strings.TrimSpace(rootID)
	r.agentTreeIDMu.Lock()
	defer r.agentTreeIDMu.Unlock()
	if r.agentTreeIDs == nil {
		r.agentTreeIDs = map[string]string{}
	}
	if id, ok := r.agentTreeIDs[key]; ok {
		return id
	}
	id := uuid.NewString()
	r.agentTreeIDs[key] = id
	return id
}

func (r *RuntimeRouter) runtimeAgentIdentity(threadID string) (string, string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return threadID, "/root"
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return threadID, "/root"
	}
	path := strings.TrimSpace(record.Metadata.AgentPath)
	if path == "" {
		path = "/root"
	}
	rootID := threadID
	for record != nil && record.ParentThreadID != "" {
		rootID = string(record.ParentThreadID)
		parent, parentErr := r.threadRecord(record.ParentThreadID, true, false)
		if parentErr != nil || parent == nil {
			break
		}
		record = parent
	}
	if !strings.HasPrefix(path, "/") {
		path = runtimeCanonicalAgentPath("/root", path)
	}
	return strings.TrimSpace(rootID), path
}

// collabTargetOwned reports whether a collaboration target belongs to the same
// agent session as senderThreadID, matching the ownership check the runtime
// controller applies before it touches a target (Rust #65287). Item receivers use
// it so a rejected target is never reported as an agent the turn is waiting on.
func (r *RuntimeRouter) collabTargetOwned(senderThreadID string) func(string) bool {
	scope, _ := r.runtimeAgentIdentity(strings.TrimSpace(senderThreadID))
	scope = strings.TrimSpace(scope)
	return func(target string) bool {
		if r == nil || scope == "" {
			return true
		}
		targetScope, _ := r.runtimeAgentIdentity(strings.TrimSpace(target))
		return strings.TrimSpace(targetScope) == scope
	}
}

// generatedChildThreadID mirrors Rust #65359: a local child uses the host's
// parent-aware generator when one is installed and the child has a parent, and
// the regular thread ID generator otherwise.
func (r *RuntimeRouter) generatedChildThreadID(parentThreadID string) session.ThreadID {
	if r != nil {
		parentThreadID = strings.TrimSpace(parentThreadID)
		if parentThreadID != "" && r.services.ChildThreadIDGenerator != nil {
			if generated := strings.TrimSpace(r.services.ChildThreadIDGenerator(parentThreadID)); generated != "" {
				return session.ThreadID(generated)
			}
		}
	}
	return newThreadID()
}

// runtimeThreadIsLive reports whether the thread already runs in this server, the
// collision check Rust #65359 keeps around a host-generated child ID.
func (r *RuntimeRouter) runtimeThreadIsLive(threadID session.ThreadID) bool {
	if r == nil || r.threads == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	return r.threads.HasLiveThread(threadID)
}

func (r *RuntimeRouter) runtimeAgentRegistry(rootID string) *agent.Registry {
	if r == nil {
		return nil
	}
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return r.agentRegistry
	}
	r.agentRegistryMu.Lock()
	defer r.agentRegistryMu.Unlock()
	if registry := r.agentRegistries[rootID]; registry != nil {
		return registry
	}
	registry := agent.NewRegistry()
	registry.RegisterRootThread(rootID)
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		records, err := r.services.ThreadRouter.store.AllRecords()
		if err == nil {
			for i := range records {
				record := records[i]
				if strings.TrimSpace(record.Metadata.AgentPath) == "" || !runtimeRecordDescendsFrom(record, session.ThreadID(rootID), records) {
					continue
				}
				registry.RegisterSpawnedThread(agent.Metadata{
					ThreadID: string(record.ID), Path: agent.AgentPath(record.Metadata.AgentPath),
					Nickname: record.Metadata.AgentNickname, Role: record.Metadata.AgentRole,
				})
			}
		}
	}
	r.agentRegistries[rootID] = registry
	return registry
}

// spawnServiceTierOverrideExtraKey marks a child spawned with an explicit
// `service_tier`; spawnServiceTierInheritedExtraKey records the tier it would
// otherwise have inherited (Rust #63376 SpawnServiceTierOverride).
const (
	spawnServiceTierOverrideExtraKey  = "spawn_service_tier_override"
	spawnServiceTierInheritedExtraKey = "spawn_service_tier_inherited"
)

// rootServiceTierForSpawn returns the root thread's currently selected service
// tier so a subagent follows the root agent tree's tier instead of a per-spawn
// override (Rust #41308). An empty result leaves the subagent's tier to its own
// config default; a non-empty tier is applied at turn start subject to the child
// model's support (via RuntimeRouter.appServiceTierForTurn, which drops an
// unsupported tier and is gated on fast_mode).
func (c *runtimeAgentController) rootServiceTierForSpawn() string {
	if c == nil || c.router == nil || strings.TrimSpace(c.rootID) == "" {
		return ""
	}
	record, err := c.router.threadRecord(session.ThreadID(c.rootID), true, false)
	if err != nil || record == nil {
		return ""
	}
	return strings.TrimSpace(record.Metadata.ServiceTier)
}

// subagentRootServiceTier returns the service tier of the root thread that a
// subagent `threadID` descends from, walking the parent-thread chain. It returns
// "" when threadID is not a subagent (no parent) or the root has no configured
// service tier, so the subagent keeps its own config default. Used to make every
// subagent turn follow the root tier (Rust #41308 Session::get_or_prepare_turn).
func (r *RuntimeRouter) subagentRootServiceTier(threadID string) string {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return ""
	}
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false)
	if err != nil || record == nil {
		return ""
	}
	if record.ParentThreadID == "" {
		return ""
	}
	// Rust #63376: a child spawned with its own tier keeps that tier for every
	// turn, instead of following the root again.
	if override := strings.TrimSpace(stringFromMap(record.Metadata.Extra, spawnServiceTierOverrideExtraKey)); override != "" {
		return override
	}
	for record.ParentThreadID != "" {
		parent, parentErr := r.threadRecord(record.ParentThreadID, true, false)
		if parentErr != nil || parent == nil {
			return ""
		}
		record = parent
	}
	return strings.TrimSpace(record.Metadata.ServiceTier)
}

func runtimeRecordDescendsFrom(record session.Record, rootID session.ThreadID, records []session.Record) bool {
	if record.ID == rootID {
		return true
	}
	parents := make(map[session.ThreadID]session.ThreadID, len(records))
	for i := range records {
		parents[records[i].ID] = records[i].ParentThreadID
	}
	for parent := record.ParentThreadID; parent != ""; parent = parents[parent] {
		if parent == rootID {
			return true
		}
	}
	return false
}

func runtimeCanonicalAgentPath(scopePath string, reference string) string {
	scopePath = strings.TrimSpace(strings.ReplaceAll(scopePath, "\\", "/"))
	if scopePath == "" || scopePath == "/" {
		scopePath = "/root"
	}
	reference = strings.TrimSpace(strings.ReplaceAll(reference, "\\", "/"))
	if reference == "" {
		return scopePath
	}
	if strings.HasPrefix(reference, "/") {
		parts := strings.FieldsFunc(reference, func(r rune) bool { return r == '/' })
		return "/" + strings.Join(parts, "/")
	}
	parts := strings.FieldsFunc(strings.TrimSuffix(scopePath, "/")+"/"+reference, func(r rune) bool { return r == '/' })
	return "/" + strings.Join(parts, "/")
}

func (c *runtimeAgentController) resolveTarget(target string) (string, string, error) {
	if c == nil || c.registry == nil {
		return "", "", fmt.Errorf("agent runtime is unavailable")
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", fmt.Errorf("target is required")
	}
	if metadata, ok := c.registry.MetadataForThread(target); ok {
		return metadata.ThreadID, string(metadata.Path), nil
	}
	path := runtimeCanonicalAgentPath(c.scopePath, target)
	threadID, ok := c.registry.AgentIDForPath(agent.AgentPath(path))
	if !ok {
		// Rust `agent/control/target.rs` resolve_path_reference reports the
		// resolved path, not the caller-supplied reference.
		return "", path, fmt.Errorf("live agent path `%s` not found", path)
	}
	return threadID, path, nil
}

func runtimeAgentCommunicationInputItem(author string, recipient string, message string, trigger bool, plaintext bool) map[string]any {
	messageType := "MESSAGE"
	if trigger {
		messageType = "NEW_TASK"
	}
	author = runtimeCanonicalAgentPath("/root", strings.TrimPrefix(author, "/root/"))
	recipient = runtimeCanonicalAgentPath("/root", strings.TrimPrefix(recipient, "/root/"))
	envelope := fmt.Sprintf("Message Type: %s\nTask name: %s\nSender: %s\nPayload:\n", messageType, recipient, author)
	content := []any{map[string]any{"type": "input_text", "text": envelope}}
	if plaintext {
		content[0] = map[string]any{"type": "input_text", "text": envelope + strings.TrimSpace(message)}
	} else if strings.TrimSpace(message) != "" {
		content = append(content, map[string]any{"type": "encrypted_content", "encrypted_content": strings.TrimSpace(message)})
	}
	// Rust `ResponseItemId::with_suffix("amsg", ...)`: the communication carries
	// its response-item identity from creation, so a delivery that outlives its
	// turn (queued, re-queued, or steered) records exactly one history item.
	return map[string]any{"type": "agent_message", "id": "amsg_" + uuid.NewString(), "author": author, "recipient": recipient, "content": content}
}

// publishAgentActivity wakes host input-activity waits without consuming the
// queued notifications (Rust InputQueue::notify_mailbox /
// enqueue_mailbox_communication publishing InputQueueActivity::Mailbox,
// #58411).
func (r *RuntimeRouter) publishAgentActivity(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.agentActivityMu.Lock()
	if r.agentActivitySignals == nil {
		r.agentActivitySignals = map[string]chan struct{}{}
	}
	if changed := r.agentActivitySignals[threadID]; changed != nil {
		close(changed)
	}
	r.agentActivitySignals[threadID] = make(chan struct{})
	r.agentActivityMu.Unlock()
}

// subscribeAgentActivity returns the thread’s wake channel, creating it on
// first use, so a wait subscribes before it checks for pending activity.
func (r *RuntimeRouter) subscribeAgentActivity(threadID string) <-chan struct{} {
	if r == nil {
		return nil
	}
	r.agentActivityMu.Lock()
	defer r.agentActivityMu.Unlock()
	if r.agentActivitySignals == nil {
		r.agentActivitySignals = map[string]chan struct{}{}
	}
	changed := r.agentActivitySignals[strings.TrimSpace(threadID)]
	if changed == nil {
		changed = make(chan struct{})
		r.agentActivitySignals[strings.TrimSpace(threadID)] = changed
	}
	return changed
}

// pendingAgentActivity reports whether agent mail is observable without
// consuming it: a queued agent message, or a notification a wait_agent call has
// not taken yet (Rust InputQueue::has_pending_mailbox_items).
func (r *RuntimeRouter) pendingAgentActivity(threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if mailbox := r.runtimeAgentActivityMailbox(threadID); len(mailbox) > 0 {
		return true
	}
	r.agentMessagesMu.Lock()
	defer r.agentMessagesMu.Unlock()
	return len(r.agentMessages[threadID]) > 0
}

func (r *RuntimeRouter) runtimeAgentActivityMailbox(rootID string) chan string {
	if r == nil {
		return nil
	}
	rootID = strings.TrimSpace(rootID)
	r.agentActivityMu.Lock()
	defer r.agentActivityMu.Unlock()
	mailbox := r.agentActivity[rootID]
	if mailbox == nil {
		mailbox = make(chan string, 32)
		r.agentActivity[rootID] = mailbox
	}
	return mailbox
}

func (r *RuntimeRouter) notifyRuntimeAgentActivity(rootID string, message string) {
	mailbox := r.runtimeAgentActivityMailbox(rootID)
	if mailbox == nil {
		return
	}
	if strings.TrimSpace(message) == "" {
		message = "Wait completed."
	}
	select {
	case mailbox <- message:
	default:
	}
	r.publishAgentActivity(rootID)
}

func lastAgentMessage(items []session.Item) string {
	for i := len(items) - 1; i >= 0; i-- {
		if strings.EqualFold(items[i].Role, "assistant") && strings.TrimSpace(items[i].Text) != "" {
			return strings.TrimSpace(items[i].Text)
		}
	}
	return ""
}

func requestWithInternalParams(method Method, params any) *Request {
	data, _ := json.Marshal(params)
	return &Request{
		JSONRPC:        "2.0",
		ID:             StringID("internal-agent-" + string(newThreadID())),
		Method:         method,
		Params:         data,
		Internal:       true,
		InternalParams: params,
	}
}

func agentStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func runtimeForkTurns(value *string) string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "all"
	}
	return strings.ToLower(strings.TrimSpace(*value))
}

// filterInheritedCurrentTimeReminders removes current-time reminder and
// multi-agent role/mode developer content copied from a parent thread into a
// full-history fork. Filtering happens per content item so unrelated content
// sharing a developer message survives; the message is dropped only when
// filtering leaves it empty (Rust #38446/#38619/#39641).
func filterInheritedCurrentTimeReminders(items []session.Item, parentRoleBodies []string) []session.Item {
	filtered := items[:0]
	for i := range items {
		item := &items[i]
		if retainForkedDeveloperMessage(item, parentRoleBodies) {
			filtered = append(filtered, *item)
		}
	}
	return filtered
}

// inheritedMultiAgentRoleBodies mirrors Rust's prepare_forked_history
// (#62842): the parent's resolved bundled/configured role guidance bodies, so a
// forked child drops inherited role messages that carry no marker tag.
func (r *RuntimeRouter) inheritedMultiAgentRoleBodies(threadID string) []string {
	if r == nil {
		return nil
	}
	cfg := r.effectiveMCPConfigForThread(threadID)
	if cfg == nil {
		return nil
	}
	v2, err := cfg.MultiAgentV2Config(0)
	if err != nil {
		return nil
	}
	omitUpdatePlan := !cfg.UpdatePlanEnabled()
	// Rust #64750 resolves the inherited bodies through
	// `ResolvedMultiAgentMessages::for_roles`, so a V3 fork drops the V3 base
	// rather than the V2 one.
	version := r.runtimeMultiAgentVersionForTurn(threadID, cfg, nil)
	rootBundle, _ := agent.MultiAgentRoleHints(version, false)
	subagentBundle, _ := agent.MultiAgentRoleHints(version, true)
	bodies := make([]string, 0, 2)
	for _, role := range []struct {
		bundled    string
		configured *string
	}{
		{rootBundle, nilIfNilV2(v2, true)},
		{subagentBundle, nilIfNilV2(v2, false)},
	} {
		// Rust #69316 resolves the inherited bodies without a model, so the
		// direct-only warning falls back to the session configuration.
		instructions, ok := resolveMultiAgentRoleInstructions(role.configured, nil, role.bundled, version, v2, omitUpdatePlan, v2 != nil && !v2.NonCodeModeOnly)
		if !ok || strings.TrimSpace(instructions.Text) == "" {
			continue
		}
		bodies = append(bodies, strings.TrimSpace(instructions.Text))
	}
	return bodies
}

func nilIfNilV2(v2 *config.MultiAgentV2Config, root bool) *string {
	if v2 == nil {
		return nil
	}
	if root {
		return v2.RootAgentUsageHintText
	}
	return v2.SubagentUsageHintText
}

// retainForkedDeveloperMessage filters fork-specific developer instruction
// content items out of a developer message while preserving unrelated content
// (Rust #39641). It returns false only when the message would be left empty.
//
// Rust #51329 additionally strips by harness-owned classification so that
// persisted role/usage hints whose wording predates the current bundled
// instructions are dropped even though they carry no marker tag; the
// positional `content_item_kinds` metadata is the Go equivalent of Rust's
// `AnnotatedContent::kind()`.
func retainForkedDeveloperMessage(item *session.Item, parentRoleBodies []string) bool {
	if item == nil {
		return false
	}
	isDeveloper := sessionItemRole(item) == "developer"
	var kinds []string
	if isDeveloper {
		kinds = sessionItemContentItemKinds(item)
	}
	if len(item.Content) == 0 {
		if forkExcludedContentItemKind(kinds, 0) || isForkExcludedDeveloperText(item.Text) ||
			isInheritedMultiAgentRoleBody(item.Text, parentRoleBodies) {
			return false
		}
		if sessionItemIsCurrentTimeReminder(item) {
			return false
		}
		return true
	}
	retained := item.Content[:0]
	contentChanged := false
	retainedKinds := make([]string, 0, len(item.Content))
	for index, part := range item.Content {
		if forkExcludedContentItemKind(kinds, index) {
			contentChanged = true
			continue
		}
		if part.Type == "input_text" && (isForkExcludedDeveloperText(part.Text) ||
			isInheritedMultiAgentRoleBody(part.Text, parentRoleBodies)) {
			contentChanged = true
			continue
		}
		retained = append(retained, part)
		if kinds != nil {
			kind := "unknown"
			if index < len(kinds) && kinds[index] != "" {
				kind = kinds[index]
			}
			retainedKinds = append(retainedKinds, kind)
		}
	}
	item.Content = retained
	if contentChanged && kinds != nil {
		rewriteSessionItemContentItemKinds(item, retainedKinds)
	}
	if len(retained) > 0 {
		return true
	}
	if sessionItemIsCurrentTimeReminder(item) {
		return false
	}
	return strings.TrimSpace(item.Text) != ""
}

// forkExcludedContentItemKinds mirrors Rust #51329's kind-based scrub of
// inherited developer content: a persisted multi-agent role or usage hint can
// predate the bundled wording and therefore carry no marker tag, but a
// harness-authored message still classifies every content item through
// `internal_chat_message_metadata_passthrough.content_item_kinds`.
var forkExcludedContentItemKinds = map[string]struct{}{
	"multi_agent.role_instructions": {},
	"multi_agent.usage_hint":        {},
	"persistent_mode.instructions":  {},
}

func forkExcludedContentItemKind(kinds []string, index int) bool {
	if index < 0 || index >= len(kinds) {
		return false
	}
	_, excluded := forkExcludedContentItemKinds[kinds[index]]
	return excluded
}

func sessionItemRole(item *session.Item) string {
	if item == nil {
		return ""
	}
	if role := strings.TrimSpace(item.Role); role != "" {
		return role
	}
	for _, object := range sessionItemObjects(item) {
		if role, _ := object["role"].(string); strings.TrimSpace(role) != "" {
			return strings.TrimSpace(role)
		}
	}
	return ""
}

// sessionItemContentItemKinds returns the positional content classifications a
// persisted response item carries (Rust `to_annotated_content`, #51329).
func sessionItemContentItemKinds(item *session.Item) []string {
	for _, object := range sessionItemObjects(item) {
		metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
		if metadata == nil {
			continue
		}
		values, ok := metadata["content_item_kinds"].([]any)
		if !ok {
			continue
		}
		kinds := make([]string, 0, len(values))
		for _, value := range values {
			kind, _ := value.(string)
			kinds = append(kinds, strings.TrimSpace(kind))
		}
		return kinds
	}
	return nil
}

// rewriteSessionItemContentItemKinds realigns the positional classifications
// after content items are dropped, mirroring Rust `set_annotated_content`
// (#51329).
func rewriteSessionItemContentItemKinds(item *session.Item, kinds []string) {
	if item == nil {
		return
	}
	values := make([]any, 0, len(kinds))
	for _, kind := range kinds {
		values = append(values, kind)
	}
	if len(item.Raw) > 0 {
		var raw map[string]any
		if json.Unmarshal(item.Raw, &raw) == nil {
			if applyContentItemKinds(raw, values) {
				if encoded, err := json.Marshal(raw); err == nil {
					item.Raw = encoded
				}
			}
		}
	}
	applyContentItemKinds(item.Data, values)
}

func applyContentItemKinds(object map[string]any, values []any) bool {
	if object == nil {
		return false
	}
	applied := false
	targets := []map[string]any{object}
	if inner, ok := object["item"].(map[string]any); ok {
		targets = append(targets, inner)
	}
	for _, target := range targets {
		metadata, _ := target["internal_chat_message_metadata_passthrough"].(map[string]any)
		if metadata == nil {
			continue
		}
		if _, ok := metadata["content_item_kinds"]; !ok {
			continue
		}
		metadata["content_item_kinds"] = values
		applied = true
	}
	return applied
}

func sessionItemObjects(item *session.Item) []map[string]any {
	if item == nil {
		return nil
	}
	objects := make([]map[string]any, 0, 3)
	if len(item.Raw) > 0 {
		var raw map[string]any
		if json.Unmarshal(item.Raw, &raw) == nil {
			objects = append(objects, raw)
			if inner, ok := raw["item"].(map[string]any); ok {
				objects = append(objects, inner)
			}
		}
	}
	if item.Data != nil {
		objects = append(objects, item.Data)
	}
	return objects
}

// isInheritedMultiAgentRoleBody matches legacy untagged parent role guidance by
// its body text (Rust #62842 prepare_forked_history).
func isInheritedMultiAgentRoleBody(text string, parentRoleBodies []string) bool {
	if len(parentRoleBodies) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for _, body := range parentRoleBodies {
		if body != "" && trimmed == body {
			return true
		}
	}
	return false
}

func isForkExcludedDeveloperText(text string) bool {
	text = strings.TrimSpace(text)
	return strings.Contains(text, "<multi_agent_role>") ||
		strings.Contains(text, "<multi_agent_mode>") ||
		strings.Contains(text, "<multi_agent_usage_hint>") ||
		strings.Contains(text, "<persistent_mode>") ||
		strings.Contains(text, "<current_time_reminder>") ||
		// Rust #46006: the nonfatal clock-failure notice is fork-excluded too.
		strings.Contains(text, "<current_time_unavailable>")
}

func firstNonNilError(err error, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

var _ agent.ToolController = (*runtimeAgentController)(nil)
var _ agent.V2ToolController = (*runtimeAgentController)(nil)
