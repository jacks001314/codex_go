package appserver

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"codex_go/agent"
	"codex_go/agentboard"
	"codex_go/applypatch"
	"codex_go/apps"
	"codex_go/attachmentstore"
	"codex_go/audiofiles"
	"codex_go/auth"
	"codex_go/codemode"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/eventmap"
	"codex_go/execserver"
	"codex_go/features"
	"codex_go/gitutil"
	"codex_go/install"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/network"
	"codex_go/plugin"
	promptctx "codex_go/prompt"
	"codex_go/protocol"
	"codex_go/review"
	"codex_go/rollout"
	"codex_go/runtimeauth"
	"codex_go/runtimeutil"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/shell"
	"codex_go/skillprovider"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
	"codex_go/utils"
	"github.com/google/uuid"
)

type activeRuntimeTurn struct {
	SamplingInterrupt *turn.SamplingInterrupt
	PlanIdentities    *planItemIdentities
	ThreadID          string
	TurnID            string
	Cancel            context.CancelFunc
	StartedAtMS       int64
	Params            *turn.TurnStartParams
	// DaybreakResolution is the implicit Daybreak choice resolved for this
	// automatic goal turn. It is turn-scoped so a spawned helper inherits the
	// goal's choice even when the goal changed the picker or the thread did not
	// join the propagation experiment.
	DaybreakResolution *daybreakTurnResolution
	// PendingInitialInput remains with the registered turn until startup
	// records the accepted input. Cleanup can reclaim it after detaching the
	// task, so suspension cannot drop the submission (Rust #64002).
	PendingInitialInput *turn.TurnStartParams
	ConnectionID        string
	RunConfig           *appTurnRunConfig
	SteerCount          int
	// Dictation aggregates accepted user-input provenance for this turn
	// (Rust #61215): any true wins, unknown blocks a false report.
	Dictation turnDictationState
	// TaskStarted records that a reserved automatic wake passed the
	// post-discovery revalidation and now owns its reserved mail (Rust sets
	// `ActiveTurn.task` at the same boundary). Before it is set, an interrupt
	// rejects the reservation without emitting a terminal turn event.
	TaskStarted bool
	// AnalyticsRootTurnID is the trusted root captured for this turn. A nil
	// pointer with AnalyticsRootTurnIDCaptured set means the root is unknown or
	// ambiguous. Events read this live state when they are emitted (Rust #40486).
	AnalyticsRootTurnID         *string
	AnalyticsRootTurnIDCaptured bool
	// StepCapabilities is the capability snapshot used by the current sampling
	// step. Mid-turn environment updates replace it only when the next step is
	// captured, so an in-flight step's model context and skills tools agree.
	StepCapabilities       *runtimeStepCapabilitySnapshot
	GuardianModelSelection *guardianModelSelection
	// HistoryStartSequence is the append identity observed after the accepted
	// prompt and turn-start context were persisted, before the first sampling
	// request (Rust history_sequence_at_start, #66469).
	HistoryStartSequence uint64
	// Runtime is this turn's assembled runtime. A mid-turn dynamic-tool
	// replacement publishes the new catalog here so the next sampling step uses
	// it while calls from the previous step keep their executors (Rust #57553).
	Runtime *turn.Runtime
	// Recorder persists this turn's per-response usage and rate-limit updates.
	Recorder *appTurnItemRecorder
	// UserInputRequested records that the model asked the user for input during
	// this turn; the MCP request metadata reports it
	// (Rust TurnMetadataState::mark_user_input_requested_during_turn). The
	// thread manager's turn lock guards it.
	UserInputRequested bool
	// PluginInventoryCaptured records that the turn's active-plugin inventory was
	// observed when the turn was admitted, and PluginInventory holds it (Rust
	// #46323 keeps the first received inventory).
	PluginInventoryCaptured bool
	PluginInventory         *[]string
	// TurnClientMetadata is the turn's own Responses client-metadata document
	// once a steer has updated it, kept apart from the merged request metadata so
	// a spawned child inherits only client attribution
	// (Rust TurnMetadataState::responsesapi_client_metadata, #62072). The turn
	// lock guards it; a spawn reads it through ActiveTurn.
	TurnClientMetadata map[string]string
	// GuardianPolicyRevision is the published Guardian policy revision this
	// turn's captured configuration carries (Rust #62496
	// Config::guardian_policy_revision). Zero means the turn never observed a
	// published policy.
	GuardianPolicyRevision int64
	// GuardianPolicyBlocked records that a live policy refresh ruled out the
	// turn's model (Rust #62585 ConfigRefreshOutcome::Rejected). The next
	// sampling step reports the restriction instead of sampling under a
	// disallowed model.
	GuardianPolicyBlocked bool
	// GuardianPolicyBlockedReason explains a blocked turn for the step error.
	GuardianPolicyBlockedReason string
	// GitEnrichment is this turn's Git snapshot and background collection
	// (Rust #62437). It is nil for a turn that reports no local workspace.
	GitEnrichment *turnGitEnrichment
	// LatestResponseID is the newest response id received in this turn. Rust
	// #45441 keeps it until a later `response.created` replaces it - including
	// across sampling retries - so a Guardian review still has a parent response
	// id while the next response is in flight.
	LatestResponseID string
	// LatestRoutingAffinity is the transport routing pin captured from the
	// WebSocket handshake that produced LatestResponseID (Rust #57710). It stays
	// turn-scoped and never enters prompts, history, or serialized metadata.
	LatestRoutingAffinity *network.RoutingAffinity
	// ServingAssessments retains the final serving assessment delivered with an
	// output item, keyed by its call id (Rust #58075 keeps it with the
	// invocation or code cell across waits). A matching low-risk value may
	// replace the synchronous review; hooks that rewrite the input discard it.
	ServingAssessments map[string]state.ServingAssessment
	// Timing is the turn's timing profile state. It carries the direct-tool
	// critical-path registry so Guardian review and user waits can attribute
	// their blocking time to the owning tool invocation (Rust #57201/#57207).
	Timing *turn.TimingState
	// MultiAgentOverrides is the turn's live Multi-Agent V2 catalog override
	// store. A mid-turn model change replaces its contents so the next sampling
	// step publishes that model's tool schemas (Rust #46505).
	MultiAgentOverrides *agent.MultiAgentToolOverrideStore
	// MessageBoardOverrides is the turn's live channel-tool description store.
	// A mid-turn model change replaces its contents so the next sampling step
	// publishes that model's message-board descriptions (Rust #47670).
	MessageBoardOverrides *agentboard.MessageBoardToolOverrides
	// RequiredMCPServers and RequiredPlugins accumulate the MCP startup
	// requirements accepted for this turn (Rust #70068 McpStartupRequirements
	// kept in the turn worker). A steer adds its mentions to the live turn so a
	// later sampling attempt still waits for every accepted requirement.
	RequiredMCPServers []string
	RequiredPlugins    []string
	// MCPPlanRevision increments whenever accepted steer input adds or changes
	// the turn's MCP requirements, so the runtime rebuilds the step tool plan.
	MCPPlanRevision uint64
}

// recordRuntimeTurnResponseID stores the turn's newest response id (Rust #45441).
// It is turn-scoped, so a fresh turn starts without a parent response id and a
// retry that never reaches `response.created` keeps the last known one.
func (r *RuntimeRouter) recordRuntimeTurnResponseID(threadID string, turnID string, responseID string, affinity *network.RoutingAffinity) {
	if r == nil || r.threads == nil {
		return
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return
	}
	r.threads.UpdateTurn(strings.TrimSpace(threadID), strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
		active.LatestResponseID = responseID
		active.LatestRoutingAffinity = affinity
	})
}

// postTurnCompact mirrors Rust's opt-in compaction after a final response
// (#46541). The first result reports whether the attempt ran; the error is
// non-nil only when it ran and failed, and the caller decides whether that
// failure ends the turn (interruptions and aborts) or is recorded against an
// otherwise completed turn.
func (r *RuntimeRouter) postTurnCompact(ctx context.Context, threadID string, turnID string, connectionID string, params *turn.TurnStartParams, runConfig *appTurnRunConfig, status *compact.TokenStatus) (bool, error) {
	if r == nil || status == nil || runConfig == nil {
		return false, nil
	}
	// Rust gates post-turn summarization on `auto_summarization_enabled`, which is
	// `allows_auto_compaction()` plus the token-budget feature (#65473).
	if !r.allowsAutoCompactionForThread(threadID) {
		return false, nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return false, nil
	}
	// Token-budget resets do not summarize, so preserve their existing rollover
	// policy (Rust skips post-turn compaction while the feature is enabled).
	if features.Enabled(cfg.FeatureSettings(), "token_budget") {
		return false, nil
	}
	if !turnEndCompactionThresholdReached(cfg, status, r.effectiveModelContextWindowForModel(runConfig.Model, params)) {
		return false, nil
	}
	// Pending input keeps the existing rollover path: the queued submission
	// re-runs compaction before its own turn.
	if mailbox := r.requireSteerMailbox(); mailbox != nil && mailbox.HasPending(threadID, turnID) {
		return false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, nil
	}
	_, compactErr := r.compactThread(ctx, &runtimeCompactRequest{
		ThreadID:                      strings.TrimSpace(threadID),
		TurnID:                        strings.TrimSpace(turnID),
		ConnectionID:                  connectionID,
		Trigger:                       compact.TriggerAuto,
		Reason:                        compact.ReasonTokenLimit,
		Phase:                         compact.PhasePostTurn,
		ActiveContextTokensBefore:     int64(status.ActiveContextTokens),
		CyberAccessProgram:            appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
		ReplacementParams:             params,
		ReplacementModel:              runConfig.Model,
		ReplacementCyberAccessProgram: appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
		BaseInstructions:              appStringPointer(runConfig.Instructions),
		WindowModel:                   runConfig.Model,
		// Rust #49097: Rust runs the post-turn compaction with
		// `fallback_step_context = None` (core/src/session/turn.rs), and
		// compact_remote_v2 returns the attempt error when no fallback step
		// context is available, so a provider with remote compaction surfaces
		// the failed attempt instead of summarizing locally (Rust's
		// RemoteCompactionSupport::Unsupported keeps the local summary).
		RemoteOnly: r.postTurnCompactionRemoteOnly(threadID),
	})
	return true, compactErr
}

// turnEndCompactionThresholdReached mirrors Rust
// `ContextWindowTokenStatus::turn_end_compaction_threshold_reached` (#46541):
// the configured percentage of the usable context window, or an existing
// auto-compaction limit, triggers compaction after the final response.
func turnEndCompactionThresholdReached(cfg *config.Config, status *compact.TokenStatus, window int64) bool {
	if cfg == nil || status == nil {
		return false
	}
	percent := cfg.ModelPostTurnCompactThresholdPercent()
	if percent <= 0 {
		return false
	}
	if status.ShouldCompact {
		return true
	}
	if window <= 0 {
		return false
	}
	return int64(status.ActiveContextTokens)*100 >= window*int64(percent)
}

// markTurnUserInputRequested records Rust's
// mark_user_input_requested_during_turn for the turn a tool call belongs to.
func (r *RuntimeRouter) markTurnUserInputRequested(threadID string, turnID string) {
	if r == nil {
		return
	}
	r.threads.UpdateTurn(strings.TrimSpace(threadID), strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
		active.UserInputRequested = true
	})
}

// turnUserInputRequested reads the turn's user-input flag under the turn lock.
func (r *RuntimeRouter) turnUserInputRequested(threadID string, turnID string) bool {
	if r == nil {
		return false
	}
	requested := false
	r.threads.UpdateTurn(strings.TrimSpace(threadID), strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
		requested = active.UserInputRequested
	})
	return requested
}

// mcpTurnMetadataProvider returns the per-call turn-metadata document MCP tool
// calls report in `_meta` (Rust build_mcp_tool_call_request_meta): the turn's
// metadata without the request identity, minus the harness-owned agent and
// parent/root turn fields, plus the per-turn user-input flag. The document is
// built from the turn's own Responses metadata, so both describe the same turn.
func (r *RuntimeRouter) mcpTurnMetadataProvider(threadID string, turnID string) func() map[string]any {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func() map[string]any {
		if r == nil {
			return nil
		}
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil || active.RunConfig == nil {
			return nil
		}
		// The document describes the issuing step, so a mid-turn settings update
		// refreshes the captured model and reasoning effort first (Rust
		// ExecutionMetadata::from_settings).
		metadata := active.RunConfig.ClientMetadata
		stepInfo := r.modelInfoForRuntime(active.RunConfig.Model)
		if refreshed := stepTurnClientMetadata(metadata, stepInfo, active.RunConfig.Model, active.RunConfig.ReasoningEffort); len(refreshed) > 0 {
			metadata = refreshed
		}
		return turn.MCPTurnMetadataFromResponsesMetadata(
			metadata[codexapi.ClientCodexTurnMetadataHeader],
			r.turnUserInputRequested(threadID, turnID),
			appServerVersion(),
		)
	}
}

// mcpTurnRootTurnIDProvider returns the issuing turn's root turn id for
// host-owned Apps calls (Rust #51421). The MCP turn-metadata document omits the
// root, so it is read from the raw Responses metadata document.
func (r *RuntimeRouter) mcpTurnRootTurnIDProvider(threadID string, turnID string) func() string {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func() string {
		if r == nil {
			return ""
		}
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil || active.RunConfig == nil {
			return ""
		}
		return turn.RootTurnIDFromResponsesMetadata(active.RunConfig.ClientMetadata[codexapi.ClientCodexTurnMetadataHeader])
	}
}

// SetThreadAgentMCPMetadataRecipient installs the host-selected MCP plugin
// registration for one thread (Rust #58378's thread extension data). Passing
// nil removes the thread override so the router default applies.
func (r *RuntimeRouter) SetThreadAgentMCPMetadataRecipient(threadID string, recipient *mcp.AgentMCPMetadataRecipient) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.agentMCPMetadataMu.Lock()
	defer r.agentMCPMetadataMu.Unlock()
	if r.agentMCPMetadataRecipients == nil {
		r.agentMCPMetadataRecipients = map[string]*mcp.AgentMCPMetadataRecipient{}
	}
	if recipient == nil {
		delete(r.agentMCPMetadataRecipients, threadID)
		return
	}
	r.agentMCPMetadataRecipients[threadID] = recipient
}

// threadAgentMCPMetadataRecipient resolves the recipient installed for a
// thread, falling back to the router-wide host selection.
func (r *RuntimeRouter) threadAgentMCPMetadataRecipient(threadID string) *mcp.AgentMCPMetadataRecipient {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	r.agentMCPMetadataMu.Lock()
	defer r.agentMCPMetadataMu.Unlock()
	if recipient := r.agentMCPMetadataRecipients[threadID]; recipient != nil {
		return recipient
	}
	return r.agentMCPMetadataDefault
}

// mcpCyberAccessProgramProvider returns the issuing turn's explicit Cyber
// program for a matching agent MCP registration (Rust #58378 reads
// turn_context.cyber_access_program).
func (r *RuntimeRouter) mcpCyberAccessProgramProvider(threadID string, turnID string) func() string {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func() string {
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil || active.RunConfig == nil {
			return ""
		}
		return appCyberAccessProgramForTurn(active.Params, active.RunConfig.ProviderID)
	}
}

func (r *RuntimeRouter) attributeCommandExecutionItem(item *ThreadItem) {
	if r == nil || item == nil || threadItemWireType(item) != "commandExecution" || r.services.Plugins == nil || r.services.Config == nil {
		return
	}
	command := strings.TrimSpace(threadItemCommand(item))
	cwd := strings.TrimSpace(threadItemCWD(item))
	if command == "" || cwd == "" {
		return
	}
	installed := r.services.Plugins.Installed(&plugin.PluginInstalledParams{})
	pluginIDs := make([]string, 0, len(installed.Plugins))
	for _, summary := range installed.Plugins {
		if summary.Enabled && summary.Installed && strings.TrimSpace(summary.ID) != "" {
			pluginIDs = append(pluginIDs, summary.ID)
		}
	}
	attribution := plugin.NewTrustedPluginRoots(r.services.Config.CodexHome(), pluginIDs).
		Resolve(shell.SplitCommandLine(command), cwd)
	if attribution == nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data["pluginId"] = attribution.PluginID
	item.Data["scriptPath"] = attribution.ScriptPath
}

func (r *RuntimeRouter) attributeSessionCommandItems(threadID string, turnID string, items []session.Item) {
	for i := range items {
		threadItem := BuildThreadItem(items[i])
		if threadItemWireType(&threadItem) != "commandExecution" {
			continue
		}
		r.attributeCommandExecutionItem(&threadItem)
		r.emitArtifactOperationForCommandItem(threadID, turnID, &threadItem)
		items[i].Data = cloneAnyMap(threadItem.Data)
	}
}

// emitArtifactOperationForCommandItem records a codex_artifact_operation
// "started" event for a trusted primary-runtime artifact marker command
// (Rust #38057).
func (r *RuntimeRouter) emitArtifactOperationForCommandItem(threadID string, turnID string, item *ThreadItem) {
	if r == nil || item == nil {
		return
	}
	pluginID := ""
	if raw, ok := item.Data["pluginId"].(string); ok {
		pluginID = strings.TrimSpace(raw)
	}
	scriptPath := ""
	if raw, ok := item.Data["scriptPath"].(string); ok {
		scriptPath = strings.TrimSpace(raw)
	}
	if pluginID == "" || scriptPath == "" {
		return
	}
	command := strings.TrimSpace(threadItemCommand(item))
	if command == "" {
		return
	}
	attribution := &plugin.PluginCommandAttribution{PluginID: pluginID, ScriptPath: scriptPath}
	operation := plugin.RecognizeArtifactOperation(attribution, shell.SplitCommandLine(command))
	if operation == nil {
		return
	}
	// Rust's exec-command begin emission records the artifact-operation counter
	// and expected-output histogram before (and independently of) the analytics
	// event.
	if sink := r.services.TurnMetrics; sink != nil {
		tags := map[string]string{
			"skill":             operation.PluginName,
			"artifact_type":     operation.ArtifactType,
			"operation_kind":    operation.OperationKind,
			"output_format":     operation.OutputFormat,
			"execution_backend": "unified_exec",
		}
		// Rust #44242: the exec-command begin metric clone carries the issuing
		// step's model (`session_telemetry.with_model(ctx.model_info.slug, ...)`),
		// so the tag follows a mid-turn model change.
		if modelSlug := r.artifactOperationModelSlug(threadID, turnID, item); modelSlug != "" {
			tags[telemetry.MCPCallModelTag] = telemetry.SanitizeMetricTagValue(modelSlug)
		}
		sink.Counter(telemetry.ArtifactOperationStartedMetric, 1, tags)
		sink.Histogram(telemetry.ArtifactOperationExpectedOutputCountMetric, operation.ExpectedOutputCount, tags)
	}
	if r.services.Analytics == nil || r.threadAnalyticsDisabled(threadID) {
		return
	}
	sink, ok := r.services.Analytics.(telemetry.ArtifactOperationEventSink)
	if !ok {
		return
	}
	occurredAtMS := uint64(threadItemInt64FromData(item.Data, "startedAtMs", "started_at_ms"))
	if occurredAtMS == 0 {
		occurredAtMS = uint64(time.Now().UTC().UnixMilli())
	}
	sink.TrackArtifactOperationEvent(context.Background(), telemetry.NewArtifactOperationEvent(telemetry.ArtifactOperationEventParams{
		TurnTrigger:         r.analyticsTurnTriggerForTurn(threadID, turnID),
		ThreadID:            threadID,
		TurnID:              turnID,
		ItemID:              strings.TrimSpace(item.ID),
		Lifecycle:           telemetry.ArtifactOperationLifecycleStarted,
		OccurredAtMS:        occurredAtMS,
		Runtime:             telemetry.CurrentRuntimeMetadata(),
		PluginID:            pluginID,
		ScriptPath:          operation.ScriptPath,
		Skill:               operation.PluginName,
		ArtifactType:        operation.ArtifactType,
		OperationKind:       operation.OperationKind,
		ExpectedOutputCount: operation.ExpectedOutputCount,
		OutputFormat:        operation.OutputFormat,
		ExecutionBackend:    "unified_exec",
	}))
}

func appReasoningEffortForTurn(cfg *config.Config, params *turn.TurnStartParams) string {
	if effort := stringPtrValue(params.Effort); effort != "" {
		return effort
	}
	if turnStartPlanMode(params) {
		if effort := firstNonEmpty(stringConfigValue(cfg, "plan_mode_reasoning_effort"), stringConfigValue(cfg, "planModeReasoningEffort")); effort != "" {
			return effort
		}
	}
	return firstNonEmpty(stringConfigValue(cfg, "model_reasoning_effort"), stringConfigValue(cfg, "modelReasoningEffort"))
}

// applyPersistentClockDefaults mirrors Rust time_reminder::apply_persistent_defaults
// (#40942): turns using persistent reasoning effort default the current-time
// reminder and the interruptible clock.sleep tool ON, unless the feature is
// explicitly configured or a managed requirement already sets current_time_reminder.
// Review turns are excluded because turnStartReviewRuntime() routes them without
// the clock tools.
func applyPersistentClockDefaults(cfg *config.Config, params *turn.TurnStartParams) bool {
	if cfg == nil || turnStartReviewRuntime(params) {
		return false
	}
	// Rust #48611 centralizes enablement in Features::persistent_mode_enabled, so
	// the clock defaults and the persistent instructions share one decision.
	if features.PersistentModeEnabled(appReasoningEffortForTurn(cfg, params)) {
		// Explicit feature config or a managed requirement wins over the default.
		if currentTimeReminderExplicitlyConfigured(cfg) {
			return false
		}
		// Rust apply_persistent_defaults enables the feature only when managed
		// policy allows it (features.enable(...).is_ok()).
		if cfg.Requirements != nil {
			if enabled, ok := cfg.Requirements.FeatureRequirements["current_time_reminder"]; ok && !enabled {
				return false
			}
		}
		return true
	}
	return false
}

// resolvedClockReminderConfig mirrors Rust apply_persistent_defaults: an
// explicit [features].current_time_reminder value always wins, while a
// persistent-effort turn otherwise gets the default reminder config with the
// interruptible clock.sleep tool enabled. A nil result leaves reminders off.
func resolvedClockReminderConfig(cfg *config.Config, params *turn.TurnStartParams) *config.CurrentTimeReminderConfig {
	if cfg == nil {
		return nil
	}
	if reminder := cfg.CurrentTimeReminder(); reminder != nil {
		return reminder
	}
	if !applyPersistentClockDefaults(cfg, params) {
		return nil
	}
	return &config.CurrentTimeReminderConfig{
		Enabled:                 true,
		ReminderIntervalSeconds: 1,
		ClockSource:             config.CurrentTimeSourceSystem,
		DeliveryMode:            config.CurrentTimeReminderAnyInference,
		SleepTool:               true,
	}
}

// currentTimeReminderExplicitlyConfigured reports whether the turn config
// explicitly sets [features].current_time_reminder (Rust checks the effective
// config-layer stack before applying the persistent default).
func currentTimeReminderExplicitlyConfigured(cfg *config.Config) bool {
	if cfg == nil || cfg.Values == nil {
		return false
	}
	featuresValue, ok := cfg.Values["features"].(map[string]any)
	if !ok {
		return false
	}
	_, exists := featuresValue["current_time_reminder"]
	return exists
}

// decideClockToolEnablement mirrors Rust add_core_utility_tools after #41210 and
// #41243. The current-time (clock.curr_time) tool is registered when the
// current_time_reminder feature is enabled OR the model advertises the "clock"
// capability (model_has_clock). The interruptible clock.sleep tool is gated by
// the sleep_tool feature plus the structured sleep_tool.mode override:
//   - always_on registers sleep regardless of the model or legacy clock config.
//   - model_driven (the default) falls back to the current_time_reminder
//     sleep_tool config when the reminder feature is on, and to model_has_clock
//     otherwise.
//
// Rust applies the #40942 persistent-reasoning default in the turn-context
// config resolution (apply_persistent_defaults), which enables the
// current_time_reminder feature and sets sleep_tool=true for the turn. Go
// leaves the effective config untouched, so the default is synthesized here.
// currentTimeToolExposure mirrors Rust #66580: with `defer_current_time_tool`
// enabled, a clock tool that Code Mode can discover is exposed through
// ALL_TOOLS instead of the model's initial tool list. The clock name is plain,
// so `code_mode.excluded_tool_namespaces` cannot exclude it.
func currentTimeToolExposure(cfg *config.Config, toolMode string) tool.Exposure {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "defer_current_time_tool") {
		return ""
	}
	if toolMode != model.ToolModeCodeMode && toolMode != model.ToolModeCodeModeOnly {
		return ""
	}
	return tool.ExposureDiscoverable
}

func decideClockToolEnablement(cfg *config.Config, params *turn.TurnStartParams, modelHasClock bool) (enableCurrentTimeTool bool, enableSleepTool bool) {
	if cfg == nil {
		return false, false
	}
	currentTimeReminderEnabled := features.Enabled(cfg.FeatureSettings(), "current_time_reminder")
	persistentDefault := false
	if !currentTimeReminderEnabled && applyPersistentClockDefaults(cfg, params) {
		currentTimeReminderEnabled = true
		persistentDefault = true
	}
	enableCurrentTimeTool = currentTimeReminderEnabled || modelHasClock
	if features.Enabled(cfg.FeatureSettings(), "sleep_tool") {
		switch cfg.SleepToolMode() {
		case config.SleepToolModeAlwaysOn:
			enableSleepTool = true
		default: // config.SleepToolModeModelDriven
			if currentTimeReminderEnabled {
				if persistentDefault {
					// Rust apply_persistent_defaults sets sleep_tool=true.
					enableSleepTool = true
				} else if reminder := cfg.CurrentTimeReminder(); reminder != nil {
					enableSleepTool = reminder.SleepTool
				}
			} else {
				enableSleepTool = modelHasClock
			}
		}
	}
	return enableCurrentTimeTool, enableSleepTool
}

func activeTurnDiffKey(threadID string, turnID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID)
}

func (r *RuntimeRouter) responsesStreamHandler(threadID string, turnID string, params *turn.TurnStartParams) model.ResponsesStreamHandler {
	if turnStartReviewRuntime(params) {
		return nil
	}
	state := newResponsesStreamNotificationState(turnStartPlanMode(params), turnID)
	state.planIdentities = r.planIdentitiesForTurn(threadID, turnID)
	state.metrics = r.services.TurnMetrics
	if turn := r.activeRuntimeTurnStateSnapshot(threadID, turnID); turn != nil && turn.StartedAtMS > 0 {
		state.turnStartedAtMS = turn.StartedAtMS
	} else {
		state.turnStartedAtMS = time.Now().UTC().UnixMilli()
	}
	if params != nil {
		state.experimentalRawEvents = params.ExperimentalRawEvents
	}
	if cfg, err := r.effectiveConfigForTurn(params); err == nil {
		state.applyPatchStreamingEvents = features.Enabled(cfg.FeatureSettings(), "apply_patch_streaming_events")
		state.showRawAgentReasoning = cfg.ShowRawAgentReasoning()
	}
	return func(event *model.ResponsesStreamEvent) {
		r.recordTurnTimingMetrics(state, event)
		r.notifyResponsesStreamEvent(threadID, turnID, event, state)
	}
}

type responsesStreamNotificationState struct {
	toolNames                 map[string]string
	patchInputs               map[string]string
	patchFingerprints         map[string]string
	activeResponseID          string
	activeItemID              string
	activeAgentItemID         string
	activeReasoningItemID     string
	reasoningSummaryByItem    map[string]map[int]string
	planMode                  bool
	planItemID                string
	planIdentities            *planItemIdentities
	planParser                map[string]*proposedPlanStreamParser
	planStarted               bool
	startedAgentItems         map[string]bool
	agentItemPhases           map[string]string
	experimentalRawEvents     bool
	applyPatchStreamingEvents bool
	showRawAgentReasoning     bool
	retrying                  bool
	// pendingGuardianAssessment is the final serving value emitted immediately
	// before the matching output item's completion (Rust #58075).
	pendingGuardianAssessment *model.ResponsesGuardianAssessment
	// Turn timing (Rust core/src/turn_timing.rs): the turn start, the session
	// metrics sink, and the once-per-turn latches.
	turnStartedAtMS int64
	metrics         telemetry.TurnMetricSink
	ttftRecorded    bool
	ttfmRecorded    bool
	// analyticsToolCallIDs collects the tool calls of the response currently
	// being sampled (Rust #45535's per-response `analytics_tool_call_ids`), which
	// are published with the response id when the response completes.
	analyticsToolCallIDs []string
	// agentContentFormats records the renderer format of streamed assistant
	// messages so a late item start still carries it (Rust #69525).
	agentContentFormats map[string]*protocol.AgentMessageFormat
}

func newResponsesStreamNotificationState(planMode bool, turnID string) *responsesStreamNotificationState {
	return &responsesStreamNotificationState{
		toolNames:              map[string]string{},
		patchInputs:            map[string]string{},
		patchFingerprints:      map[string]string{},
		planMode:               planMode,
		planIdentities:         &planItemIdentities{},
		planParser:             map[string]*proposedPlanStreamParser{},
		startedAgentItems:      map[string]bool{},
		agentItemPhases:        map[string]string{},
		agentContentFormats:    map[string]*protocol.AgentMessageFormat{},
		reasoningSummaryByItem: map[string]map[int]string{},
	}
}

// rememberAgentContentFormat records the renderer format of an assistant
// message seen on the stream (Rust #69525). The app server recognizes the
// format even when it misses the message start event.
func (s *responsesStreamNotificationState) rememberAgentContentFormat(itemID string, format *protocol.AgentMessageFormat) {
	if s == nil || format == nil {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return
	}
	if s.agentContentFormats == nil {
		s.agentContentFormats = map[string]*protocol.AgentMessageFormat{}
	}
	s.agentContentFormats[itemID] = protocol.CloneAgentMessageFormat(format)
}

func (s *responsesStreamNotificationState) agentContentFormat(itemID string) *protocol.AgentMessageFormat {
	if s == nil {
		return nil
	}
	return protocol.CloneAgentMessageFormat(s.agentContentFormats[strings.TrimSpace(itemID)])
}

func (s *responsesStreamNotificationState) rememberOutputItem(event *model.ResponsesStreamEvent) {
	if s == nil || event == nil {
		return
	}
	s.rememberResponse(event)
	itemID := firstNonEmpty(event.ItemID, streamAgentItemID(event.Item), event.CallID)
	if itemID == "" {
		return
	}
	s.activeItemID = itemID
	if event.Item != nil {
		switch event.Item.Type {
		case "message", "agent_message":
			s.activeAgentItemID = itemID
		case "reasoning":
			s.activeReasoningItemID = itemID
		}
	}
}

func (s *responsesStreamNotificationState) rememberResponse(event *model.ResponsesStreamEvent) {
	if s == nil || event == nil {
		return
	}
	if responseID := strings.TrimSpace(event.ResponseID); responseID != "" {
		s.activeResponseID = responseID
	}
}

// rememberAnalyticsToolCallID collects the call id of one sampled output item
// (Rust #45535's per-response `analytics_tool_call_ids`), bounded per response.
func (s *responsesStreamNotificationState) rememberAnalyticsToolCallID(item *model.AgentItem) {
	if s == nil || len(s.analyticsToolCallIDs) >= maxSampledToolCallsPerResponse {
		return
	}
	if callID := sampledOutputToolCallID(item); callID != "" {
		s.analyticsToolCallIDs = append(s.analyticsToolCallIDs, callID)
	}
}

// takeAnalyticsToolCallIDs returns the call ids collected for the response that
// just completed and starts a fresh collection, the way Rust takes the vector.
func (s *responsesStreamNotificationState) takeAnalyticsToolCallIDs() []string {
	if s == nil || len(s.analyticsToolCallIDs) == 0 {
		return nil
	}
	callIDs := s.analyticsToolCallIDs
	s.analyticsToolCallIDs = nil
	return callIDs
}

func (s *responsesStreamNotificationState) reasoningItemID(values ...string) string {
	fallback := "reasoning"
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			fallback = value
			return strings.TrimSpace(value)
		}
	}
	if s != nil {
		if strings.TrimSpace(s.activeReasoningItemID) != "" {
			return strings.TrimSpace(s.activeReasoningItemID)
		}
		if strings.TrimSpace(s.activeItemID) != "" {
			return strings.TrimSpace(s.activeItemID)
		}
	}
	if len(values) > 0 {
		fallback = values[len(values)-1]
	}
	return "reasoning-" + safeIdentifier(fallback)
}

// takeReasoningSummary returns and clears the completed item's last non-empty
// public summary part. Raw reasoning deltas are never stored here. Rust #47377
// selects the last non-empty entry of the completed item's `summary_text`.
func (s *responsesStreamNotificationState) takeReasoningSummary(itemID string) string {
	if s == nil {
		return ""
	}
	itemID = strings.TrimSpace(itemID)
	parts := s.reasoningSummaryByItem[itemID]
	delete(s.reasoningSummaryByItem, itemID)
	lastIndex := -1
	for index := range parts {
		if index > lastIndex {
			lastIndex = index
		}
	}
	for index := lastIndex; index >= 0; index-- {
		if summary := strings.TrimSpace(parts[index]); summary != "" {
			return summary
		}
	}
	return ""
}

// recordReasoningSummaryDelta accumulates a public summary delta under its
// summary part index, matching Rust's `summary_text` entries so the realtime
// status relay can pick the last non-empty part (Rust #47377).
func (s *responsesStreamNotificationState) recordReasoningSummaryDelta(itemID string, summaryIndex int, delta string) {
	if s == nil || delta == "" {
		return
	}
	parts := s.reasoningSummaryByItem[itemID]
	if parts == nil {
		parts = map[int]string{}
		s.reasoningSummaryByItem[itemID] = parts
	}
	parts[summaryIndex] += delta
}

func (s *responsesStreamNotificationState) agentMessageItemID(turnID string, values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if s != nil && strings.TrimSpace(s.activeAgentItemID) != "" {
		return strings.TrimSpace(s.activeAgentItemID)
	}
	return "agent-message-" + safeIdentifier(turnID)
}

func streamAgentItemID(item *model.AgentItem) string {
	if item == nil {
		return ""
	}
	return firstNonEmpty(item.ID, item.CallID)
}

func turnStartReviewRuntime(params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(params.Originator), "review")
}

// turnStartCompactionRuntime mirrors Rust's TaskKind::Compact: a
// `thread/compact/start` task is not a regular turn, so daemon recovery never
// resumes it after a restart (Rust #45807).
func turnStartCompactionRuntime(params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(params.Originator), "compact")
}

func turnStartPlanMode(params *turn.TurnStartParams) bool {
	if params == nil || params.CollaborationMode == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(stringFromAny(params.CollaborationMode["mode"])), string(ModeKindPlan))
}

const collaborationModeDefaultInstructions = `# Collaboration Mode: Default

You are now in Default mode. Any previous instructions for other modes (e.g. Plan mode) are no longer active.

Your active mode changes only when new developer instructions with a different ` + "`<collaboration_mode>...</collaboration_mode>`" + ` change it; user requests or tool descriptions do not change mode by themselves. Known mode names are Default and Plan.

## request_user_input availability

Use the ` + "`request_user_input`" + ` tool only when it is listed in the available tools for this turn.

In Default mode, strongly prefer making reasonable assumptions and executing the user's request rather than stopping to ask questions.

Use the ` + "`request_user_input`" + ` tool only for optional questions where the answer would materially improve the quality of the work.

If ` + "`request_user_input`" + ` returns no answers, continue with best judgment instead of asking again or treating the turn as blocked.

Never use the ` + "`request_user_input`" + ` tool for permission requests or permission-related escalations.

If explicit user input is required for another reason before progress can safely continue, do not use the ` + "`request_user_input`" + ` tool. Ask the user directly with one concise plain-text question instead. Never write a multiple choice question as a textual assistant message.
`

func collaborationModeDeveloperInstructions(params *turn.TurnStartParams) string {
	if params == nil || params.CollaborationMode == nil {
		return ""
	}
	settings := collaborationModeSettings(params.CollaborationMode)
	if raw, ok := settings["developer_instructions"]; ok && raw != nil {
		return strings.TrimSpace(stringFromAny(raw))
	}
	if raw, ok := settings["developerInstructions"]; ok && raw != nil {
		return strings.TrimSpace(stringFromAny(raw))
	}
	if strings.EqualFold(strings.TrimSpace(stringFromAny(params.CollaborationMode["mode"])), string(ModeKindDefault)) {
		return collaborationModeDefaultInstructions
	}
	return ""
}

// CollaborationModeDefaultInstructions exposes the Default-mode developer
// instructions byte-for-byte (no trimming) for the parity shared-fixture
// verifier pinning the template against the Rust collaboration-mode-templates
// blob.
func CollaborationModeDefaultInstructions() string {
	return collaborationModeDefaultInstructions
}

type collaborationModeWorldStateSnapshot struct {
	Mode         string `json:"mode"`
	Model        string `json:"model"`
	Instructions string `json:"instructions,omitempty"`
	// DefaultBeforePlan marks a Default snapshot whose guidance is not live yet
	// (Rust #62857). Rust tracks this in the previous turn context's
	// collaboration_mode; Go keeps it with the section snapshot. Snapshots
	// written before this field existed are active Default modes.
	DefaultBeforePlan bool `json:"default_before_plan,omitempty"`
}

// Rust protocol COLLABORATION_MODE_OPEN_TAG / COLLABORATION_MODE_CLOSE_TAG.
const (
	collaborationModeOpenTag  = "<collaboration_mode>"
	collaborationModeCloseTag = "</collaboration_mode>"
)

func collaborationModeInstructions(params *turn.TurnStartParams, info *model.ModelInfo, updatePlanEnabled bool, defaultActive bool) (string, bool) {
	if params == nil || params.CollaborationMode == nil {
		return "", false
	}
	var catalog *model.CollaborationModeMessages
	if info != nil && info.ModelMessages != nil {
		catalog = info.ModelMessages.CollaborationModes
	}
	mode := strings.ToLower(strings.TrimSpace(stringFromAny(params.CollaborationMode["mode"])))
	// Rust #62857: Default guidance stays out of the prompt until the thread has
	// used Plan mode. Before that the mode resolves like an unset mode, so only
	// the catalog's initial guidance (Rust #62896) or eligible caller text
	// applies; after Plan, Default resolves its catalog/caller instructions.
	switch mode {
	case "":
		if defaultActive {
			mode = string(ModeKindDefault)
		}
	case string(ModeKindDefault):
		if !defaultActive {
			mode = ""
		}
	}
	var catalogValue *string
	if catalog != nil {
		switch mode {
		case string(ModeKindDefault):
			catalogValue = catalog.Default
		case string(ModeKindPlan):
			catalogValue = catalog.Plan
		}
	}
	if mode == "" {
		// Rust #62896: before the first Plan turn a catalog may supply
		// collaboration_modes.initial. Caller-supplied text only wins when it
		// would beat the catalog Default guidance; the bundled Default preset
		// is caller text the catalog replaces, so it never reaches the model
		// on its own here.
		supplied := collaborationModeDeveloperInstructions(params)
		hasDefaultOverride := catalog != nil && catalog.Default != nil
		callerWins := supplied != "" && !hasDefaultOverride &&
			strings.TrimSpace(supplied) != strings.TrimSpace(collaborationModeDefaultInstructions)
		switch {
		case !callerWins && catalog != nil && catalog.Initial != nil && *catalog.Initial != "":
			catalogValue = catalog.Initial
		case !callerWins:
			return "", false
		}
	}
	if catalogValue != nil {
		value := *catalogValue
		// Rust #41744 omits bundled planning guidance from catalog
		// collaboration instructions when update_plan is disabled, but a
		// custom model catalog owns its own instructions.
		if !updatePlanEnabled && modelUsesBundledInstructions(info) {
			value = promptctx.WithoutUpdatePlanInstructions(value)
		}
		return value, true
	}
	if legacy := collaborationModeDeveloperInstructions(params); legacy != "" {
		// Clients send the built-in presets through the override field too.
		// Match the entire preset so custom text mentioning update_plan
		// survives (Rust #41744).
		if !updatePlanEnabled && strings.TrimSpace(legacy) == strings.TrimSpace(promptctx.BuiltinPlanModeInstructions()) {
			legacy = promptctx.WithoutUpdatePlanInstructions(legacy)
		}
		return legacy, true
	}
	return "", false
}

func collaborationModeSnapshot(params *turn.TurnStartParams, info *model.ModelInfo, updatePlanEnabled bool, defaultActive bool) (collaborationModeWorldStateSnapshot, bool) {
	if params == nil || params.CollaborationMode == nil {
		return collaborationModeWorldStateSnapshot{}, false
	}
	mode := strings.ToLower(strings.TrimSpace(stringFromAny(params.CollaborationMode["mode"])))
	if mode == "" {
		// Rust's CollaborationModeSnapshot::Current records ModeKind::Default
		// when the settings carry no explicit mode, so the initial-guidance
		// snapshot stays comparable across the turns before the first Plan
		// turn (Rust #62896).
		mode = string(ModeKindDefault)
	}
	modelID := ""
	if info != nil {
		modelID = strings.TrimSpace(info.Slug)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(params.Model)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(stringFromAny(collaborationModeSettings(params.CollaborationMode)["model"]))
	}
	instructions, _ := collaborationModeInstructions(params, info, updatePlanEnabled, defaultActive)
	// Rust #39163: hash the rendered collaboration instructions so changed
	// guidance (e.g. after a model catalog refresh) refreshes retained history
	// even when the mode and model are unchanged. An empty-state hash makes
	// removal clear retained instructions exactly once.
	//
	// The fingerprint is Rust's `WorldStateHash::from_fragment` over the
	// rendered fragment (markers included), so persisted snapshots stay
	// readable across implementations.
	value := session.TextWorldStateFragmentHash(contextfrag.RoleDeveloper, collaborationModeOpenTag+instructions+collaborationModeCloseTag)
	return collaborationModeWorldStateSnapshot{
		Mode:              mode,
		Model:             modelID,
		Instructions:      value,
		DefaultBeforePlan: mode == string(ModeKindDefault) && !defaultActive,
	}, true
}

func (s *responsesStreamNotificationState) planParserFor(itemID string) *proposedPlanStreamParser {
	if s == nil {
		return newProposedPlanStreamParser()
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		itemID = "agent-message"
	}
	parser := s.planParser[itemID]
	if parser == nil {
		parser = newProposedPlanStreamParser()
		s.planParser[itemID] = parser
	}
	return parser
}

func (r *RuntimeRouter) notifyPlanModeAgentDelta(threadID string, turnID string, itemID string, delta string, state *responsesStreamNotificationState) {
	if r == nil || state == nil || delta == "" {
		return
	}
	parser := state.planParserFor(itemID)
	r.notifyPlanModeSegments(threadID, turnID, itemID, parser.push(delta), state)
}

func (r *RuntimeRouter) finishPlanModeAgentItem(threadID string, turnID string, itemID string, state *responsesStreamNotificationState) {
	if r == nil || state == nil {
		return
	}
	parser := state.planParserFor(itemID)
	r.notifyPlanModeSegments(threadID, turnID, itemID, parser.finish(), state)
	delete(state.planParser, itemID)
}

func (r *RuntimeRouter) notifyPlanModeSegments(threadID string, turnID string, itemID string, segments []proposedPlanSegment, state *responsesStreamNotificationState) {
	for _, segment := range segments {
		switch segment.Kind {
		case proposedPlanSegmentNormal:
			if segment.Text == "" {
				continue
			}
			r.notifyAgentMessageStarted(threadID, turnID, itemID, state)
			r.notify(NotificationAgentMessageDelta, &AgentMessageDeltaNotification{
				ThreadID: threadID,
				TurnID:   turnID,
				ItemID:   itemID,
				Delta:    segment.Text,
			})
		case proposedPlanSegmentStart:
			r.notifyPlanItemStarted(threadID, turnID, state)
		case proposedPlanSegmentDelta:
			if segment.Text == "" {
				continue
			}
			r.notifyPlanItemStarted(threadID, turnID, state)
			r.notify(NotificationPlanDelta, &PlanDeltaNotification{
				ThreadID: threadID,
				TurnID:   turnID,
				ItemID:   state.planItemID,
				Delta:    segment.Text,
			})
		}
	}
}

func (r *RuntimeRouter) notifyAgentMessageStarted(threadID string, turnID string, itemID string, state *responsesStreamNotificationState) {
	if r == nil || state == nil {
		return
	}
	itemID = firstNonEmpty(itemID, "agent-message-"+safeIdentifier(turnID))
	if state.startedAgentItems[itemID] {
		return
	}
	state.startedAgentItems[itemID] = true
	item := ThreadItem{
		ID:         itemID,
		Type:       "agent_message",
		Role:       "assistant",
		TurnID:     turnID,
		CreatedAt:  time.Now().UTC().UnixMilli(),
		ResponseID: strings.TrimSpace(state.activeResponseID),
		// Rust #69525: a plan-mode start item keeps the completed message's
		// renderer format even when the delta was the first event observed.
		contentFormat: state.agentContentFormat(itemID),
	}
	r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, time.Now().UTC().UnixMilli()))
}

func resourceOrHostSkillInvocationID(skill promptctx.InstructionsSkillMetadata, repoURL string, repoRoot string) string {
	if isResourceBackedSkill(skill) {
		id := strings.TrimSpace(firstNonEmpty(skill.ResourceID, skill.PackageID, skill.LocatorPath))
		if id == "" {
			return ""
		}
		digest := sha1.Sum([]byte(id))
		return fmt.Sprintf("%x", digest)
	}
	return skillInvocationID(repoURL, repoRoot, skill.Path, skill.Name)
}

func isResourceBackedSkill(skill promptctx.InstructionsSkillMetadata) bool {
	kind := strings.ToLower(strings.TrimSpace(skill.LocatorKind))
	return kind == "executor package" || kind == "orchestrator package" ||
		strings.TrimSpace(skill.PackageID) != "" || strings.TrimSpace(skill.ResourceID) != ""
}

func (r *RuntimeRouter) notifyPlanItemStarted(threadID string, turnID string, state *responsesStreamNotificationState) {
	if r == nil || state == nil || state.planStarted {
		return
	}
	state.planStarted = true
	state.planItemID = state.planIdentities.begin(state.activeResponseID)
	item := ThreadItem{
		ID:         state.planItemID,
		Type:       "plan",
		TurnID:     turnID,
		CreatedAt:  time.Now().UTC().UnixMilli(),
		ResponseID: strings.TrimSpace(state.activeResponseID),
	}
	r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, time.Now().UTC().UnixMilli()))
}

func (r *RuntimeRouter) notifyResponsesStreamEvent(threadID string, turnID string, event *model.ResponsesStreamEvent, state *responsesStreamNotificationState) {
	if r == nil || event == nil {
		return
	}
	if event.Kind == model.ResponsesStreamEventCreated && event.ResponseID != state.activeResponseID {
		state.planStarted = false
		state.planParser = map[string]*proposedPlanStreamParser{}
	}
	state.rememberResponse(event)
	if event.Kind == model.ResponsesStreamEventCreated {
		// Rust #62571 clears the pending serving value when a new response
		// starts, so a flag from an earlier response can never match a later
		// item.
		state.pendingGuardianAssessment = nil
		r.recordRuntimeTurnResponseID(threadID, turnID, event.ResponseID, event.RoutingAffinity)
	}
	if event.Kind == model.ResponsesStreamEventGuardianAssessment && event.GuardianAssessment != nil {
		// Rust #58075 delivers one final serving value immediately before the
		// matching output item's completion; retain it until that item arrives.
		state.pendingGuardianAssessment = event.GuardianAssessment
	}
	switch event.Kind {
	case model.ResponsesStreamEventRetrying:
		state.retrying = true
		attempt := event.RetryAttempt
		message := fmt.Sprintf("Reconnecting... %d/%d", attempt, event.RetryMax)
		details := strings.TrimSpace(event.RetryError)
		// Rust #65572 keeps a typed overload in the notice; every other retry
		// reports the generic stream disconnect with its HTTP status.
		codexErrorInfo := codexErrorInfoWithHTTPStatus("responseStreamDisconnected", event.RetryHTTPStatus)
		if event.RetryServerOverloaded {
			codexErrorInfo = "serverOverloaded"
		}
		r.notify(NotificationError, &ErrorNotification{
			Error: TurnError{
				Message:           message,
				CodexErrorInfo:    codexErrorInfo,
				AdditionalDetails: stringPtrIfNotEmpty(details),
			},
			WillRetry: true,
			ThreadID:  threadID,
			TurnID:    turnID,
		})
	case model.ResponsesStreamEventRateLimits:
		if event.RateLimit != nil {
			r.applyRuntimeRateLimits(threadID, turnID, event.RateLimit)
		}
	case model.ResponsesStreamEventOutputAdded:
		state.rememberOutputItem(event)
		state.rememberTool(event)
		if streamAgentItemLooksLikeMCP(event.Item) || streamAgentItemIsToolSearch(event.Item) || streamAgentItemLooksLikeCollaboration(event.Item) {
			return
		}
		item := threadItemFromStreamAgentItem(event.Item, turnID, event.ResponseID, time.Now().UTC())
		if item.ID == "" {
			return
		}
		if item.Type == "agent_message" {
			phase := streamAgentMessagePhase(event.Item)
			state.agentItemPhases[item.ID] = phase
			state.rememberAgentContentFormat(item.ID, event.Item.ContentFormat)
			r.reserveAssistantRetainedOrder(threadID, item.ID)
			r.requireRealtime().BeginCodexOutput(threadID, item.ID, phase)
			r.observeRealtimeAgentItem(threadID, turnID, item.ID, item.Text, false)
		}
		if item.Type == "imageGeneration" {
			r.promoteRealtimeAgentItem(threadID, turnID, item.ID)
		}
		if state.planMode && item.Type == "agent_message" {
			if event.Item != nil && event.Item.Text != "" {
				r.notifyPlanModeAgentDelta(threadID, turnID, item.ID, event.Item.Text, state)
			}
			return
		}
		r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, time.Now().UTC().UnixMilli()))
	case model.ResponsesStreamEventOutputDone:
		r.applyStreamGuardianAssessment(threadID, turnID, event, state)
		state.rememberOutputItem(event)
		state.rememberAnalyticsToolCallID(event.Item)
		if event.Item != nil && event.Item.Type == "reasoning" {
			itemID := firstNonEmpty(event.ItemID, event.Item.ID)
			if summary := state.takeReasoningSummary(itemID); summary != "" {
				_ = r.requireRealtime().SendReasoningStatus(threadID, summary)
			}
		}
		if event.Item != nil && (event.Item.Type == "message" || event.Item.Type == "agent_message") {
			itemID := firstNonEmpty(event.ItemID, event.Item.ID, "agent-message-"+safeIdentifier(turnID))
			state.rememberAgentContentFormat(itemID, event.Item.ContentFormat)
			phase := state.agentItemPhases[itemID]
			r.notifyRealtime(r.requireRealtime().CompleteCodexOutput(threadID, itemID, phase, event.Item.Text))
			r.observeRealtimeAgentItem(threadID, turnID, itemID, event.Item.Text, true)
			delete(state.agentItemPhases, itemID)
		}
		if event.Item != nil && event.Item.Type == "image_generation_call" {
			r.promoteRealtimeAgentItem(threadID, turnID, firstNonEmpty(event.ItemID, event.Item.ID))
		}
		if state.planMode && event.Item != nil && (event.Item.Type == "agent_message" || event.Item.Type == "message") {
			r.finishPlanModeAgentItem(threadID, turnID, firstNonEmpty(event.ItemID, event.Item.ID, "agent-message-"+safeIdentifier(turnID)), state)
			if _, text, hasPlan := splitProposedPlanText(event.Item.Text); hasPlan {
				state.planIdentities.recordCompletion(state.activeResponseID, text)
			}
		}
		if len(event.RawItem) == 0 {
			return
		}
		if !state.experimentalRawEvents {
			return
		}
		r.notify(NotificationRawResponseItemCompleted, &RawResponseItemCompletedNotification{
			ThreadID: threadID,
			TurnID:   turnID,
			Item:     event.RawItem,
		})
	case model.ResponsesStreamEventOutputText:
		// Some Responses-compatible providers omit item_id on output_text.delta.
		// Rust associates those deltas with the most recently added assistant
		// message item; retaining that identity prevents commentary and final
		// messages from being merged or rendered twice by the TUI.
		itemID := state.agentMessageItemID(turnID, event.ItemID)
		if event.Delta == "" {
			return
		}
		state.rememberAgentContentFormat(itemID, event.ContentFormat)
		if state.planMode {
			r.notifyPlanModeAgentDelta(threadID, turnID, itemID, event.Delta, state)
			return
		}
		r.notifyRealtime(r.requireRealtime().StreamCodexOutput(threadID, itemID, event.Delta))
		r.streamRealtimeAgentDelta(threadID, turnID, itemID, event.Delta)
		r.notify(NotificationAgentMessageDelta, &AgentMessageDeltaNotification{
			ThreadID: threadID,
			TurnID:   turnID,
			ItemID:   itemID,
			Delta:    event.Delta,
		})
	case model.ResponsesStreamEventToolInputDelta:
		itemID := firstNonEmpty(event.ItemID, event.CallID, "tool-call-"+safeIdentifier(turnID))
		if event.Delta == "" {
			return
		}
		if r.notifyApplyPatchInputDelta(threadID, turnID, itemID, event.Delta, event, state) {
			return
		}
		r.notify(NotificationMCPToolCallProgress, &MCPToolCallProgressNotification{
			ThreadID: threadID,
			TurnID:   turnID,
			ItemID:   itemID,
			Message:  event.Delta,
		})
	case model.ResponsesStreamEventPlanDelta:
		if event.PlanDelta == nil || event.PlanDelta.Delta == "" {
			return
		}
		r.notifyPlanItemStarted(threadID, turnID, state)
		r.notify(NotificationPlanDelta, &PlanDeltaNotification{
			ThreadID: threadID,
			TurnID:   turnID,
			ItemID:   firstNonEmpty(event.PlanDelta.ItemID, event.ItemID, "plan-"+safeIdentifier(turnID)),
			Delta:    event.PlanDelta.Delta,
		})
	case model.ResponsesStreamEventReasoningSummaryTextDelta:
		if event.ReasoningDelta == nil || event.ReasoningDelta.SummaryIndex == nil || event.ReasoningDelta.Delta == "" {
			return
		}
		itemID := state.reasoningItemID(event.ReasoningDelta.ItemID, event.ItemID)
		state.recordReasoningSummaryDelta(itemID, *event.ReasoningDelta.SummaryIndex, event.ReasoningDelta.Delta)
		r.notify(NotificationReasoningSummaryTextDelta, &ReasoningSummaryTextDeltaNotification{
			ThreadID:     threadID,
			TurnID:       turnID,
			ItemID:       itemID,
			Delta:        event.ReasoningDelta.Delta,
			SummaryIndex: *event.ReasoningDelta.SummaryIndex,
		})
	case model.ResponsesStreamEventReasoningTextDelta:
		if event.ReasoningDelta == nil || event.ReasoningDelta.ContentIndex == nil || event.ReasoningDelta.Delta == "" {
			return
		}
		if !state.showRawAgentReasoning {
			// Rust show_raw_agent_reasoning (default false): raw
			// chain-of-thought deltas are suppressed unless explicitly enabled.
			return
		}
		r.notify(NotificationReasoningTextDelta, &ReasoningTextDeltaNotification{
			ThreadID:     threadID,
			TurnID:       turnID,
			ItemID:       state.reasoningItemID(event.ReasoningDelta.ItemID, event.ItemID),
			Delta:        event.ReasoningDelta.Delta,
			ContentIndex: *event.ReasoningDelta.ContentIndex,
		})
	case model.ResponsesStreamEventReasoningSummaryPartAdded:
		if event.ReasoningPart == nil {
			return
		}
		r.notify(NotificationReasoningSummaryPartAdded, &ReasoningSummaryPartAddedNotification{
			ThreadID:     threadID,
			TurnID:       turnID,
			ItemID:       state.reasoningItemID(event.ReasoningPart.ItemID, event.ItemID),
			SummaryIndex: event.ReasoningPart.SummaryIndex,
		})
	case model.ResponsesStreamEventModelReroute:
		if event.Reroute == nil {
			return
		}
		r.notify(NotificationModelRerouted, &ModelReroutedNotification{
			ThreadID:  threadID,
			TurnID:    turnID,
			FromModel: event.Reroute.FromModel,
			ToModel:   event.Reroute.ToModel,
			Reason:    modelRerouteReason(event.Reroute.Reason),
		})
	case model.ResponsesStreamEventModelVerify:
		if event.Verification == nil {
			return
		}
		r.notify(NotificationModelVerification, &ModelVerificationNotification{
			ThreadID:      threadID,
			TurnID:        turnID,
			Verifications: modelVerifications(event.Verification.Verifications),
		})
	case model.ResponsesStreamEventModeration:
		// Rust #59842: the verdict is published turn-scoped as before, and it is
		// also kept until the turn's answer item completes so that item can carry
		// the moderation result itself.
		r.recordFinalAnswerModeration(threadID, turnID, event.ModerationMetadata)
		r.notify(NotificationTurnModerationMetadata, &TurnModerationMetadataNotification{
			ThreadID: threadID,
			TurnID:   turnID,
			Metadata: event.ModerationMetadata,
		})
	case model.ResponsesStreamEventSafetyBuffer:
		if event.SafetyBuffering == nil {
			return
		}
		buffering := event.SafetyBuffering
		var fasterModel *string
		if buffering.FasterModel != nil && strings.TrimSpace(*buffering.FasterModel) != "" {
			value := strings.TrimSpace(*buffering.FasterModel)
			fasterModel = &value
		}
		r.notify(NotificationModelSafetyBufferingUpdated, &ModelSafetyBufferingUpdatedNotification{
			ThreadID:        strings.TrimSpace(threadID),
			TurnID:          strings.TrimSpace(turnID),
			Model:           strings.TrimSpace(buffering.Model),
			UseCases:        append([]string(nil), buffering.UseCases...),
			Reasons:         append([]string(nil), buffering.Reasons...),
			ShowBufferingUI: buffering.ShowBufferingUI,
			FasterModel:     fasterModel,
		})
	case model.ResponsesStreamEventCompleted:
		r.recordTurnCostResponse(threadID, turnID, event.ResponseID)
		if state.retrying {
			state.retrying = false
		}
		// Rust #45535: the response's tool call ids become the exact call-ID
		// evidence every later tool event for this turn is classified with.
		r.rememberSampledToolCalls(threadID, turnID, event.ResponseID, state.takeAnalyticsToolCallIDs())
		if !state.experimentalRawEvents {
			return
		}
		var usage *TokenUsageBreakdown
		if event.Usage != nil {
			usage = tokenUsageBreakdownFromAgentUsage(*event.Usage)
		}
		r.notify(NotificationRawResponseCompleted, &RawResponseCompletedNotification{
			ThreadID:      threadID,
			TurnID:        turnID,
			ResponseID:    strings.TrimSpace(event.ResponseID),
			Usage:         usage,
			UsageMetadata: event.UsageMetadata,
		})
	}
}

func streamAgentItemLooksLikeCollaboration(item *model.AgentItem) bool {
	if item == nil || (item.Type != "function_call" && item.Type != "custom_tool_call") {
		return false
	}
	namespace := strings.TrimSpace(item.Namespace)
	if namespace == agent.MultiAgentV1Namespace || namespace == agent.MultiAgentV2Namespace {
		return true
	}
	name := strings.TrimSpace(item.Name)
	return strings.HasPrefix(name, agent.MultiAgentV1Namespace+".") || strings.HasPrefix(name, agent.MultiAgentV2Namespace+".")
}

func streamAgentMessagePhase(item *model.AgentItem) string {
	if item == nil {
		return ""
	}
	return strings.TrimSpace(firstNonEmpty(
		stringFromMap(item.Data, "phase"),
		stringFromMap(item.Data, "messagePhase"),
		stringFromMap(item.Data, "message_phase"),
	))
}

func (s *responsesStreamNotificationState) rememberTool(event *model.ResponsesStreamEvent) {
	if s == nil || event == nil || event.Item == nil {
		return
	}
	if strings.TrimSpace(event.Item.Name) == "" {
		return
	}
	for _, key := range []string{event.Item.ID, event.Item.CallID, event.ItemID, event.CallID} {
		if strings.TrimSpace(key) == "" {
			continue
		}
		s.toolNames[key] = event.Item.Name
	}
}

func (s *responsesStreamNotificationState) toolNameFor(event *model.ResponsesStreamEvent, itemID string) string {
	if s == nil {
		return ""
	}
	for _, key := range []string{itemID, event.ItemID, event.CallID} {
		if name := s.toolNames[key]; strings.TrimSpace(name) != "" {
			return name
		}
	}
	return ""
}

func modelRerouteReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case string(ModelRerouteReasonHighRiskCyberActivity), "high_risk_cyber_activity":
		return string(ModelRerouteReasonHighRiskCyberActivity)
	default:
		return strings.TrimSpace(reason)
	}
}

func modelVerifications(values []string) []ModelVerification {
	out := make([]ModelVerification, 0, len(values))
	for _, value := range values {
		switch strings.TrimSpace(value) {
		case string(ModelVerificationTrustedAccessForCyber), "trusted_access_for_cyber":
			out = append(out, ModelVerificationTrustedAccessForCyber)
		case "":
			continue
		default:
			out = append(out, ModelVerification(strings.TrimSpace(value)))
		}
	}
	if out == nil {
		return []ModelVerification{}
	}
	return out
}

func (r *RuntimeRouter) notifyApplyPatchInputDelta(threadID string, turnID string, itemID string, delta string, event *model.ResponsesStreamEvent, state *responsesStreamNotificationState) bool {
	if state == nil || strings.TrimSpace(itemID) == "" || delta == "" {
		return false
	}
	if state.toolNameFor(event, itemID) != "apply_patch" {
		return false
	}
	if !state.applyPatchStreamingEvents {
		return true
	}
	state.patchInputs[itemID] += delta
	input := state.patchInputs[itemID]
	action, err := applypatch.Parse(state.patchInputs[itemID])
	changes := []map[string]any{}
	environmentID := ""
	if err == nil && action != nil {
		environmentID = action.EnvironmentID
	}
	environmentCwd := r.patchEnvironmentCWD(threadID, environmentID, "")
	if err == nil && action != nil && !action.IsEmpty() {
		changes = applyPatchActionFileChangeMapsForCWD(action, "", environmentCwd)
	} else {
		changes = partialApplyPatchFileChangeMapsForCWD(input, environmentCwd)
	}
	if len(changes) == 0 || !state.rememberPatchFingerprint(itemID, changes) {
		return true
	}
	r.notify(NotificationFileChangePatchUpdated, &FileChangePatchUpdatedNotification{
		ThreadID: threadID,
		TurnID:   turnID,
		ItemID:   itemID,
		Changes:  fileChangeMapsAny(changes),
	})
	return true
}

func (s *responsesStreamNotificationState) rememberPatchFingerprint(itemID string, changes []map[string]any) bool {
	if s == nil {
		return true
	}
	if s.patchFingerprints == nil {
		s.patchFingerprints = map[string]string{}
	}
	data, err := json.Marshal(changes)
	if err != nil {
		return true
	}
	fingerprint := string(data)
	if s.patchFingerprints[itemID] == fingerprint {
		return false
	}
	s.patchFingerprints[itemID] = fingerprint
	return true
}

func applyPatchActionFileChangeAny(action *applypatch.Action) []any {
	return fileChangeMapsAny(applyPatchActionFileChangeMaps(action))
}

func fileChangeMapsAny(changes []map[string]any) []any {
	out := make([]any, 0, len(changes))
	for _, change := range changes {
		out = append(out, change)
	}
	return out
}

func applyPatchActionFileChangeMaps(action *applypatch.Action) []map[string]any {
	if action == nil {
		return []map[string]any{}
	}
	changes := make([]map[string]any, 0, len(action.Hunks))
	for index := range action.Hunks {
		change := &action.Hunks[index]
		changes = append(changes, map[string]any{
			"path": change.Path,
			"kind": applyPatchActionChangeKindData(change),
			"diff": applyPatchActionStreamingDiff(change),
		})
	}
	return changes
}

func applyPatchActionFileChangeMapsForCWD(action *applypatch.Action, cwd string, environmentCwd *utils.RegisteredPath) []map[string]any {
	changes := applyPatchActionFileChangeMaps(action)
	if len(changes) == 0 {
		return changes
	}
	if environmentCwd != nil {
		changes = tool.QualifyApplyPatchChangeMaps(changes, action, environmentCwd)
	}
	if strings.TrimSpace(cwd) == "" {
		return changes
	}
	for _, change := range changes {
		if path, ok := change["path"].(string); ok {
			change["path"] = appserverWorkspacePath(cwd, path)
		}
		if kind, ok := change["kind"].(map[string]any); ok {
			if movePath, ok := kind["move_path"].(string); ok && strings.TrimSpace(movePath) != "" {
				kind["move_path"] = appserverWorkspacePath(cwd, movePath)
			}
		}
	}
	return changes
}

func appserverWorkspacePath(cwd string, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	base := strings.TrimSpace(cwd)
	if base == "" {
		base = "."
	}
	abs, err := filepath.Abs(filepath.Join(base, path))
	if err != nil {
		return path
	}
	return filepath.Clean(abs)
}

func partialApplyPatchFileChangeMaps(input string) []map[string]any {
	return partialApplyPatchFileChangeMapsForCWD(input, nil)
}

func partialApplyPatchFileChangeMapsForCWD(input string, environmentCwd *utils.RegisteredPath) []map[string]any {
	hunks := partialApplyPatchChanges(input)
	if len(hunks) == 0 {
		return []map[string]any{}
	}
	action := &applypatch.Action{Hunks: hunks}
	changes := applyPatchActionFileChangeMaps(action)
	if environmentCwd != nil {
		changes = tool.QualifyApplyPatchPartialChangeMaps(changes, hunks, environmentCwd)
	}
	return changes
}

func partialApplyPatchChanges(input string) []applypatch.Change {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(input, "\r\n", "\n"), "\r", "\n"), "\n")
	hunks := make([]applypatch.Change, 0)
	inPatch := false
	var current *applypatch.Change
	var content strings.Builder
	flush := func() {
		if current == nil || strings.TrimSpace(current.Path) == "" {
			current = nil
			content.Reset()
			return
		}
		change := *current
		switch change.Kind {
		case applypatch.ChangeAdd, applypatch.ChangeDelete:
			change.Content = content.String()
		default:
			change.UnifiedDiff = content.String()
		}
		hunks = append(hunks, change)
		current = nil
		content.Reset()
	}
	for _, line := range lines {
		switch {
		case !inPatch:
			if line == "*** Begin Patch" {
				inPatch = true
			}
		case line == "*** End Patch":
			flush()
			return hunks
		case strings.HasPrefix(line, "*** Add File: "):
			flush()
			current = &applypatch.Change{Kind: applypatch.ChangeAdd, Path: strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))}
		case strings.HasPrefix(line, "*** Delete File: "):
			flush()
			path := strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
			if path != "" {
				hunks = append(hunks, applypatch.Change{Kind: applypatch.ChangeDelete, Path: path})
			}
		case strings.HasPrefix(line, "*** Update File: "):
			flush()
			current = &applypatch.Change{Kind: applypatch.ChangeUpdate, Path: strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))}
		case strings.HasPrefix(line, "*** Move to: "):
			if current != nil && current.Kind == applypatch.ChangeUpdate {
				current.MovePath = strings.TrimSpace(strings.TrimPrefix(line, "*** Move to: "))
			}
		default:
			appendPartialPatchLine(current, &content, line)
		}
	}
	flush()
	return hunks
}

func appendPartialPatchLine(change *applypatch.Change, content *strings.Builder, line string) {
	if change == nil || content == nil {
		return
	}
	switch change.Kind {
	case applypatch.ChangeAdd:
		if strings.HasPrefix(line, "+") {
			content.WriteString(strings.TrimPrefix(line, "+"))
			content.WriteByte('\n')
		}
	case applypatch.ChangeUpdate:
		if line == "*** End of File" || strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, " ") {
			content.WriteString(line)
			content.WriteByte('\n')
		}
	}
}

func applyPatchActionChangeKindData(change *applypatch.Change) map[string]any {
	if change == nil {
		return map[string]any{"type": "update", "move_path": nil}
	}
	switch change.Kind {
	case applypatch.ChangeAdd, applypatch.ChangeDelete:
		return map[string]any{"type": string(change.Kind)}
	default:
		kind := map[string]any{"type": string(applypatch.ChangeUpdate), "move_path": nil}
		if strings.TrimSpace(change.MovePath) != "" {
			kind["move_path"] = change.MovePath
		}
		return kind
	}
}

func applyPatchActionChangeDiff(change *applypatch.Change) string {
	if change == nil {
		return ""
	}
	switch change.Kind {
	case applypatch.ChangeAdd, applypatch.ChangeDelete:
		return change.Content
	default:
		if strings.TrimSpace(change.MovePath) == "" {
			return change.UnifiedDiff
		}
		return fmt.Sprintf("%s\n\nMoved to: %s", strings.TrimRight(change.UnifiedDiff, "\n"), change.MovePath)
	}
}

func applyPatchActionStreamingDiff(change *applypatch.Change) string {
	if change == nil {
		return ""
	}
	switch change.Kind {
	case applypatch.ChangeAdd:
		return change.Content
	case applypatch.ChangeDelete:
		return ""
	default:
		return change.UnifiedDiff
	}
}

func (r *RuntimeRouter) startReviewRuntimeAsync(params *review.StartParams, response *review.StartResponse, connectionID string) {
	if r == nil || params == nil || response == nil || !r.reviewRuntimeAvailable() {
		return
	}
	turnParams := r.reviewRuntimeTurnStartParams(params, response)
	if turnParams == nil || strings.TrimSpace(turnParams.ThreadID) == "" {
		return
	}
	turnID := strings.TrimSpace(response.Turn.ID)
	if turnID == "" {
		turnID = "review-" + strings.TrimSpace(params.ThreadID)
	}
	// Rust #70558: a review turn is a real turn and owns its SkillTurnMetrics
	// before the runtime and step tools are assembled.
	r.ensureSkillTurnMetricsForConfig(turnParams.ThreadID, turnID, "", nil, turnParams)
	runtime, err := r.buildTurnRuntime(turnParams, turnID)
	if err != nil {
		r.finishSkillTurnMetrics(turnParams.ThreadID, turnID, TurnStatusFailed)
		r.emitTurnRuntimeError(turnParams.ThreadID, turnID, err)
		return
	}
	if runtime == nil {
		r.finishSkillTurnMetrics(turnParams.ThreadID, turnID, TurnStatusFailed)
		return
	}
	startedAt := response.Turn.StartedAt
	if startedAt == 0 {
		startedAt = time.Now().UTC().Unix()
	}
	record := &turn.TurnRecord{
		ID:           turnID,
		ThreadID:     turnParams.ThreadID,
		Status:       turn.TurnStatusInProgress,
		ClientTurnID: strings.TrimSpace(turnParams.ClientTurnID),
		RootTurnID:   rootTurnIDForTurn(turnParams, turnID),
		Prompt:       promptFromTurnStart(turnParams),
		StartedAt:    startedAt,
	}
	paramsCopy := cloneTurnStartParams(turnParams)
	ctx, cancel := context.WithCancel(context.Background())
	startedAtMS := time.Unix(startedAt, 0).UTC().UnixMilli()
	if err := r.registerTrackedActiveRuntimeTurn(turnParams.ThreadID, turnID, cancel, startedAtMS, paramsCopy); err != nil {
		cancel()
		r.finishSkillTurnMetrics(turnParams.ThreadID, turnID, TurnStatusFailed)
		r.emitTurnRuntimeError(turnParams.ThreadID, turnID, err)
		return
	}
	r.updateActiveRuntimeTurnAnalytics(turnParams.ThreadID, turnID, connectionID, nil)
	go func() {
		defer r.threads.TurnWorkerDone()
		r.runReviewRuntime(ctx, paramsCopy, record, runtime, connectionID)
	}()
}

func (r *RuntimeRouter) reviewRuntimeAvailable() bool {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return false
	}
	return r.agentConfigured() || r.services.TurnRuntime != nil
}

func (r *RuntimeRouter) reviewRuntimeTurnStartParams(params *review.StartParams, response *review.StartResponse) *turn.TurnStartParams {
	if params == nil || response == nil {
		return nil
	}
	threadID := strings.TrimSpace(response.ReviewThreadID)
	if threadID == "" {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	baseInstructions := review.ReviewPrompt
	turnParams := &turn.TurnStartParams{
		ThreadID:         threadID,
		BaseInstructions: &baseInstructions,
		Originator:       "review",
		ApprovalPolicy:   string(sandbox.ApprovalNever),
		Config:           map[string]any{},
	}
	if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
		turnParams.CWD = strings.TrimSpace(record.Metadata.CWD)
		turnParams.Model = strings.TrimSpace(record.Metadata.Model)
		if providerID := strings.TrimSpace(record.Metadata.ModelProvider); providerID != "" {
			turnParams.Config["model_provider"] = providerID
		}
	}
	turnParams.Prompt = review.PromptForTargetInDir(params.Target.ToTarget(), turnParams.CWD)
	if override := r.reviewModelOverride(); override != nil {
		turnParams.Model = *override
	}
	if len(turnParams.Config) == 0 {
		turnParams.Config = nil
	}
	return turnParams
}

func (r *RuntimeRouter) runTurnRuntime(ctx context.Context, params *turn.TurnStartParams, record *turn.TurnRecord, runtime *turn.Runtime, connectionID string) {
	if r == nil || params == nil || record == nil || runtime == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID := params.ThreadID
	turnID := record.ID
	var samplingInterrupt *turn.SamplingInterrupt
	if active := r.threads.ActiveTurn(threadID); active != nil && active.TurnID == turnID {
		samplingInterrupt = active.SamplingInterrupt
	}
	if samplingInterrupt != nil {
		defer func() {
			// Hard abort has a separate terminal worker that releases the latch.
			if ctx.Err() == nil {
				r.clearActiveRuntimeTurn(threadID, turnID)
				samplingInterrupt.Finish()
			}
		}()
	}
	// Rust #70558: keep the turn's skill metrics live for the whole worker,
	// including early exits that never publish a terminal notification.
	defer r.finishSkillTurnMetrics(threadID, turnID, TurnStatusInterrupted)

	// Rust #62437 admits the deferred worktree scan here: the turn reached the
	// runtime, so its Git status is worth observing.
	r.admitTurnGitEnrichment(threadID, turnID)
	defer r.clearPreparedUserMessageContent(turnID)
	startedAt := time.Unix(record.StartedAt, 0).UTC()
	if record.StartedAt == 0 {
		startedAt = time.Now().UTC()
	}
	// Rust reports the accepted user input before the first sampling request
	// (SessionTelemetry::user_prompt).
	r.emitUserPromptRecords(ctx, threadID, params.Prompt, params.Input)
	// Rust #46508: a user turn refreshes a catalog that belongs to other
	// credentials before it samples.
	r.refreshModelCatalogAfterAuthChange()
	// Rust #56330: discovery can outlive an interrupt or a settings update. A
	// reserved wake must still own admission, and automatic turns must still be
	// permitted, before its mail is consumed.
	if !r.revalidateAutomaticWakeTurn(ctx, threadID, turnID, params) {
		return
	}
	startedAtMS := startedAt.UnixMilli()
	appTurn := appTurnFromTurnRecord(record, nil, TurnStatusInProgress, nil, nil)
	appTurn.Items = []ThreadItem{}
	appTurn.ItemsView = TurnItemsNotLoaded
	r.beginStateThreadGoalTurn(threadID, turnID, startedAtMS, turnStartPlanMode(params), connectionID)
	promptPersisted := false
	// Rust #41924: seal live realtime transcript segments before the typed user
	// message enters the canonical timeline.
	r.sealRealtimeUserInput(threadID, params.Prompt)

	runConfig, err := r.appTurnConfig(ctx, threadID, turnID, connectionID, params, startedAtMS, runtime)
	if err != nil {
		if ctx.Err() != nil {
			r.persistRuntimeTurnInitialInput(threadID, turnID, params, startedAt)
		}
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithError(threadID, turnID, startedAtMS, err)
		return
	}
	r.ensureSkillTurnMetrics(threadID, turnID, runConfig.Model, runConfig.ReasoningEffort, startedAt)
	r.maybeEmitModelMetadataWarning(threadID, runConfig)
	preparedToolMode, warning := runtime.PrepareToolMode(runConfig.ToolMode, runConfig.DisableCodeModeFallback)
	runConfig.ToolMode = preparedToolMode
	if warning != "" {
		r.notify(NotificationWarning, &WarningNotification{ThreadID: stringPtrIfNotEmpty(threadID), Message: warning})
	}
	r.notifyThreadStatus(r.requireThreadStatus().NoteTurnStartedForTurn(threadID, turnID))
	// Rust aborts the thread's pending server requests on TurnStarted, so work a
	// previous turn left waiting (a late command approval, for example) cannot
	// outlive the turn that replaced it (#61801/#61841).
	r.abortThreadPendingServerRequests(threadID)
	r.notify(NotificationTurnStarted, &TurnStartedNotification{ThreadID: threadID, Turn: appTurn})
	// Rust #61356: a deferred MCP reprojection is claimed after the turn is
	// visible and before tools are bound, so the first model request of this
	// turn sees the rebuilt projection.
	r.startDeferredMCPReprojection(threadID)
	r.beginGuardianTurn(threadID, turnID)
	r.bindRealtimeTurn(threadID, turnID)
	// Rust #49686: the active turn owns a live remote-board receiver. Its first
	// connection attempt completes before inference, and it is cancelled on
	// every stop/abort/error path as this worker unwinds.
	stopMessageBoardNotifications := r.installMessageBoardNotifications(ctx, threadID, turnID, params)
	defer stopMessageBoardNotifications()
	// Rust #51402: a regular turn persists its attribution before startup work
	// can be suspended, so recovery restores the original trigger instead of
	// substituting `retry`.
	rootTurnID := rootTurnIDForTurn(params, turnID)
	turnAttribution := turnAttributionForParams(params, turnID, rootTurnID)
	// Rust #60018: the trigger is retained with the turn so tool, artifact,
	// skill, app and hook events still report it when they finish later.
	r.recordAnalyticsTurnTrigger(threadID, turnID, turnAttribution.TurnTriggerValue())
	_ = turnAttribution
	runTaskStartedPending := true
	// Rust #59234: uploaded audio is accepted when the selected model declares
	// audio input. A model without it still accepts the turn, records the
	// accompanying text, and then fails with the unsupported-operation error
	// instead of the request being refused.
	if filtered, rejected := turnStartParamsWithoutUploadedAudio(params); rejected && !modelSupportsAudioInput(runConfig.ModelInfo) {
		if pending, claimedAt, owns := r.claimRuntimeTurnInitialInput(threadID, turnID); owns && pending != nil {
			createdAt := startedAt
			if !claimedAt.IsZero() {
				createdAt = claimedAt
			}
			r.persistRuntimeTurnSubmission(threadID, turnID, filtered, createdAt)
		}
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, errUnsupportedUploadedAudio, &turnCompletionAnalyticsContext{
			ConnectionID: connectionID,
			Params:       params,
			RunConfig:    runConfig,
		})
		return
	}
	// Rust first runs the previous-model inline compaction, then records a full
	// context window and compacts before the next user turn.
	// Do this before persisting/sending the new prompt so the prompt is retained
	// and the sampling request sees the compacted history.
	compactedPreviousModel := false
	if record, recErr := r.threadRecord(session.ThreadID(threadID), true, false); recErr == nil && record != nil {
		ran, previousErr := r.runPreviousModelInlineCompact(ctx, threadID, turnID, connectionID, params, runConfig, record)
		if previousErr != nil {
			// Rust #44487: pre-turn compaction runs before the incoming prompt is
			// recorded, so preserve the accepted prompt on every failure.
			r.persistRuntimeTurnInitialInput(threadID, turnID, params, startedAt)
			r.clearActiveRuntimeTurn(threadID, turnID)
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, previousErr, &turnCompletionAnalyticsContext{ConnectionID: connectionID, Params: params, RunConfig: runConfig})
			return
		}
		if ran {
			compactedPreviousModel = true
			// appTurnConfig contains the session history; reload it after
			// compaction.
			if runConfig, err = r.appTurnConfig(ctx, threadID, turnID, connectionID, params, startedAtMS, runtime); err != nil {
				r.persistRuntimeTurnInitialInput(threadID, turnID, params, startedAt)
				r.clearActiveRuntimeTurn(threadID, turnID)
				r.finishTurnWithError(threadID, turnID, startedAtMS, err)
				return
			}
		}
	}
	preTurnStatus := r.compactTokenStatusForTurn(threadID, runConfig.Model, params)
	// Rust core/src/session/turn.rs (#65473): the inline pre-sampling compaction
	// honors the thread's automatic-compaction policy.
	allowsAutoCompaction := r.allowsAutoCompactionForThread(threadID)
	pendingTokens := 0
	if preTurnRecord, preTurnErr := r.threadRecord(session.ThreadID(threadID), true, true); preTurnErr == nil && preTurnRecord != nil {
		history := compactItemsFromSessionItems(preTurnRecord.Items)
		r.maybeStartBackgroundCompaction(ctx, threadID, turnID, params, runConfig, history, compact.PhasePreTurn, &preTurnStatus)
		if allowsAutoCompaction && !runConfig.TokenBudgetFeatureEnabled && pendingInputCanTriggerCompaction(preTurnRecord, history) {
			estimate := pendingUserTextTokens(params)
			windowLimit := r.compactPolicyForTurn(runConfig.Model, params, preTurnRecord.Metadata.Extra).WindowTokens
			if pendingInputReachesCompactionLimit(preTurnStatus, windowLimit, estimate, compactedPreviousModel) && !r.hasSynchronousUserPromptHook(params) {
				pendingTokens = estimate
			}
		}
	}
	if allowsAutoCompaction && (preTurnStatus.ShouldCompact || pendingTokens > 0) {
		_, compactErr := r.compactThread(ctx, &runtimeCompactRequest{
			ThreadID: threadID, TurnID: turnID, ConnectionID: connectionID,
			Trigger: compact.TriggerAuto, Reason: compact.ReasonContextWindowExceeded,
			Phase: compact.PhasePreTurn, ActiveContextTokensBefore: int64(preTurnStatus.ActiveContextTokens),
			CyberAccessProgram:            appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
			ReplacementParams:             params,
			ReplacementModel:              runConfig.Model,
			ReplacementCyberAccessProgram: appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
			BaseInstructions:              appStringPointer(runConfig.Instructions),
			WindowModel:                   runConfig.Model,
			PendingUserTextTokens:         pendingTokens,
		})
		if compactErr != nil {
			r.persistCompactionFailure(threadID, compactErr)
			// Rust #44487: pre-turn compaction runs before the incoming prompt is
			// recorded, so preserve the accepted prompt on every failure, before
			// the failure is reported.
			r.persistRuntimeTurnInitialInput(threadID, turnID, params, startedAt)
			r.clearActiveRuntimeTurn(threadID, turnID)
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, compactErr, &turnCompletionAnalyticsContext{ConnectionID: connectionID, Params: params, RunConfig: runConfig})
			return
		}
		// appTurnConfig contains the session history; reload it after compaction.
		if runConfig, err = r.appTurnConfig(ctx, threadID, turnID, connectionID, params, startedAtMS, runtime); err != nil {
			// Rust #44487: a failed pre-sampling rebuild is still a pre-turn
			// failure, so the accepted prompt is preserved before the error.
			r.persistRuntimeTurnInitialInput(threadID, turnID, params, startedAt)
			r.clearActiveRuntimeTurn(threadID, turnID)
			r.finishTurnWithError(threadID, turnID, startedAtMS, err)
			return
		}
	}
	// Persist this turn's context record after the pre-turn compaction decision,
	// so the next turn compares against this turn's model and compaction hash
	// (Rust PreviousTurnSettings, #46324).
	// Turn-context persistence is placed after the developer/user context and
	// world-state baseline below, matching Rust's rollout order.
	r.updateActiveRuntimeTurnAnalytics(threadID, turnID, connectionID, runConfig)
	// Rust #66469: history_sequence_at_start distinguishes the current turn's
	// inputs from older evictable history. Freeze it after the accepted prompt
	// and context items are persisted, before the first sampling request.
	turnHistoryStart := r.turnHistorySequence(threadID)
	r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) { active.HistoryStartSequence = turnHistoryStart })
	// Rust #43110: record the trusted reasoning-effort update with this turn so
	// ordinary rollback removes it too. It is persisted after accepted input.
	if len(runConfig.OverrideInputItems) > 0 {
		params.AdditionalInputItems = append(params.AdditionalInputItems, runConfig.OverrideInputItems...)
	}
	liveRecorder := r.newAppTurnItemRecorder(threadID, turnID, startedAt)
	if liveRecorder != nil {
		r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
			active.Recorder = liveRecorder
		})
		liveRecorder.setPlanMode(turnStartPlanMode(params), r.planIdentitiesForTurn(threadID, turnID))
		liveRecorder.finalizeItem = func(item *session.Item) {
			if !item.FileBackedToolAudioPending {
				return
			}
			// Only prepare items that still carry inline audio. Items restored
			// from a persisted record have already been converted to file IDs and
			// must not be uploaded a second time.
			if !session.ItemHasInlineToolAudio(item) {
				item.FileBackedToolAudioPending = false
				return
			}
			prepared := r.prepareFileBackedToolAudioForTurn(params, []session.Item{cloneRuntimeSessionItem(*item)})
			*item = prepared[0]
		}
	}
	// Rust records turn/task start before the turn-start context, world state,
	// turn context and settings checkpoint. Keep that exact rollout order.
	if runTaskStartedPending {
		startedModelWindow := r.effectiveModelContextWindowForModel(runConfig.Model, params)
		var startedModelWindowPtr *int64
		if startedModelWindow > 0 {
			startedModelWindowPtr = &startedModelWindow
		}
		_ = r.appendRuntimeTurnStartedWithDetails(threadID, turnID, rootTurnID, turnAttribution, startedAt, runConfig.CollaborationMode, startedModelWindowPtr)
	}
	if liveRecorder != nil {
		liveRecorder.record(runConfig.SessionItems)
	}
	// Rust #51117: persist a full world-state baseline and the turn context
	// after the developer/user context items but before the accepted prompt.
	if record, recErr := r.threadRecord(session.ThreadID(threadID), true, false); recErr == nil && record != nil {
		if len(record.Metadata.WorldState) == 0 {
			record.Metadata.WorldState = json.RawMessage(`{}`)
		}
		worldStateChanged := record.Metadata.Extra == nil || record.Metadata.Extra["world_state_baseline_emitted"] != true
		if worldStateChanged {
			_ = r.appendRuntimeWorldStateBaseline(threadID, record.Metadata.WorldState, startedAt)
			r.markWorldStateBaselineEmitted(record)
		}
		// Rust publishes TurnContext and (only when a full context was injected
		// or a temporary effort override exists) thread_settings_applied. A
		// synchronous turn/start checkpoint may already have written the same
		// snapshot, so avoid duplicating an identical event.
		shouldCheckpoint := worldStateChanged || runConfig.IsFirstTurn
		r.recordRuntimeTurnContext(threadID, turnID, rootTurnID, runConfig, record)
		_ = shouldCheckpoint
	}
	// Rust #46258: prepare structured images before emitting the user message
	// event so the live event and persisted display history carry the prepared
	// uploaded file IDs.
	var preparedUserItem, preparedUserNotice any
	if turnStartUsesStructuredUserInput(params) {
		preparedUserItem, preparedUserNotice = r.preparedUserMessageInputItem(turnID, params)
	}
	var promptErr error
	promptPersisted, promptErr = r.persistRuntimeTurnInitialPromptWithError(threadID, turnID, params, startedAt)
	if promptErr != nil {
		// Rust #65739: missing uploaded-audio evidence rejects the prompt and
		// the realtime handoff that carried it before any sampling happens.
		if handoffID := strings.TrimSpace(stringFromAny(params.RealtimeHandoffProvenance["handoff_id"])); handoffID != "" {
			r.releaseRealtimeHandoff(threadID, handoffID)
		}
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithError(threadID, turnID, startedAtMS, promptErr)
		return
	}
	// Rust #41002 records a standalone named function-call output during input
	// admission and then emits its FunctionCallOutput display item. Keep that
	// pair ahead of the agent communications and sampling request.
	if params.ToolOutput != nil {
		if !r.persistRuntimeTurnToolOutput(threadID, turnID, params, startedAt) {
			r.clearActiveRuntimeTurn(threadID, turnID)
			r.finishTurnWithError(threadID, turnID, startedAtMS, errors.New("persist standalone tool output"))
			return
		}
	}
	// Rust records an accepted inter-agent communication as soon as the turn
	// takes it, so the rollout carries the delivery boundary before the first
	// sampling request.
	r.persistRuntimeAgentCommunications(threadID, turnID, params, startedAt)
	if liveRecorder != nil {
		// Trusted configuration updates follow the accepted input, matching
		// Rust's record_reasoning_effort_override at the first sampling step.
		liveRecorder.record(trustedConfigurationUpdateSessionItems(params.AdditionalInputItems, turnID, startedAt))
	}
	agentPrompt := promptFromTurnStart(params)
	inputItems := append([]any(nil), runConfig.InputItems...)
	// Configuration updates are carried as post-prompt items so they follow the
	// accepted user input in the sampling request, matching Rust's history order.
	var postPromptInputItems []any
	for _, item := range params.AdditionalInputItems {
		if isConfigurationUpdateInputItem(item) {
			postPromptInputItems = append(postPromptInputItems, item)
			continue
		}
		inputItems = append(inputItems, item)
	}
	// Rust 6f647caa9b: async hook results recorded before the user prompt
	// appear ahead of the new prompt in conversation history.
	inputItems = append(inputItems, r.asyncHookContextInputItems(threadID)...)
	if preparedUserItem != nil {
		inputItems = append(inputItems, preparedUserItem)
		if preparedUserNotice != nil {
			inputItems = append(inputItems, preparedUserNotice)
		}
		agentPrompt = ""
	}
	if params.ToolOutput != nil && !turnStartUsesStructuredUserInput(params) {
		// Rust #40991/#41002: a standalone named tool output starts the turn
		// without a user prompt. It is surfaced as a function_call_output item
		// (no call_id) so it is not treated as a user message.
		inputItems = append(inputItems, standaloneToolOutputInputItemWithID(
			params.ToolOutput,
			toolOutputResponseItemIDFromTurnStartWithService(params, r.services.Turns),
		))
		agentPrompt = ""
	}
	samplingFollowUp, tokenBudgetDelivery := r.autoCompactFallbackFollowUp(threadID, runConfig)
	if rolloutFollowUp := r.rolloutBudgetFollowUp(threadID); rolloutFollowUp != nil {
		if samplingFollowUp != nil {
			previous := samplingFollowUp
			samplingFollowUp = func(ctx *turn.SamplingFollowUpContext) []any {
				items := previous(ctx)
				return append(items, rolloutFollowUp(ctx)...)
			}
		} else {
			samplingFollowUp = rolloutFollowUp
		}
	}
	liveItems := r.openLiveThreadItems(threadID, turnID)
	if liveItems != nil {
		defer liveItems.Close()
	}
	if runConfig.RecordExtraSessionItems != nil {
		runConfig.RecordExtraSessionItems(func(items []session.Item) {
			if liveItems != nil {
				liveItems.Append(items...)
			}
			liveRecorder.record(items)
		})
	}
	samplingCompaction := r.midTurnSamplingCompaction(threadID, turnID, connectionID, params, runConfig, startedAt, liveItems, liveRecorder)
	// Rust #44675/#50050: refresh AGENTS.md, plugin, and skill context from the
	// capability snapshot captured for every model request.
	instructionsProvider := r.turnStepInstructionsProvider(threadID, turnID, params, runConfig)
	criticalPathTiming := false
	if cfg, cfgErr := r.effectiveConfigForTurn(params); cfgErr == nil && cfg != nil {
		// Rust regular.rs (#59245) captures every turn except memory
		// consolidation; child turns carry their own tool timing.
		criticalPathTiming = features.Enabled(cfg.FeatureSettings(), "critical_path_timing") &&
			!memoryConsolidationTimingSource(runConfig.ThreadSource, runConfig.SubagentSource)
	}
	timingState := turn.NewTimingState()
	if active := r.activeRuntimeTurnStateSnapshot(threadID, turnID); active != nil && active.Timing != nil {
		timingState = active.Timing
	} else {
		r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
			if active.Timing == nil {
				active.Timing = timingState
			}
		})
	}
	// Rust #57201 enables capture at task start, so pre-turn work such as
	// compaction is covered even when the turn fails before sampling.
	if criticalPathTiming {
		timingState.EnableCriticalPath()
	}
	// Rust #65560 binds a host milestone registration at task start; only the
	// first regular turn to take it owns its watches.
	if params != nil {
		timingState.BindMilestoneWatches(params.MilestoneWatches)
	}
	onToolCallRecorded := func(_ context.Context, invocation *tool.Invocation, recordedAt time.Time) {
		if liveItems != nil {
			execution := &turn.ToolExecutionResult{Invocation: invocation, StartedAt: invocation.StartedAt}
			if item, ok := sessionItemForAppToolCall(turnID, execution, recordedAt, nil); ok {
				liveItems.Append(item)
			}
		}
		liveRecorder.recordToolCallRecorded(invocation, recordedAt)
	}
	notifyToolCompleted := r.runtimeToolCompletedNotifier(threadID, turnID, firstNonEmpty(params.CWD, r.services.DefaultCWD), runConfig.UnifiedExecEnabled)
	onToolCompleted := func(cbCtx context.Context, execution *turn.ToolExecutionResult) {
		if liveItems != nil {
			r.recordLiveToolExecution(liveItems, turnID, execution)
		}
		liveRecorder.recordToolCompleted(execution)
		if notifyToolCompleted != nil {
			notifyToolCompleted(cbCtx, execution)
		}
		r.trackLiveMCPCompletedResult(threadID, turnID, execution)
	}
	agentResponseLog := r.agentResponseRecorder(ctx, threadID, turnID, runConfig)
	onCompletedResponseItem := liveRecorder.liveResponseItemRecorder(liveItems, agentResponseLog)
	onCompletedResponseItemWithContext := func(item model.AgentItem, itemCtx turn.CompletedResponseItemContext) {
		liveRecorder.recordCompletedResponseItem(item, itemCtx)
		if onCompletedResponseItem != nil {
			onCompletedResponseItem(item)
		}
	}
	responseProcessMode := config.ResponseProcessModeStreaming
	if cfg, cfgErr := r.effectiveConfigForTurn(params); cfgErr == nil && cfg != nil {
		responseProcessMode = cfg.ResponseProcessMode()
	}
	// Rust #70194 assigns the admitted user message id in core. Go's
	// prompt-only shorthand stays on AgentLoopRequest.Prompt, whose first model
	// message is built with this admitted Responses id. Structured inputs are
	// already explicit message items.
	promptResponseItemID := ""
	if params != nil {
		promptResponseItemID = userInputResponseItemID(userItemUUIDFromTurnStartWithService(params, r.services.Turns))
	}
	audioRecovery := r.newAudioRecoveryController(threadID, turnID, params, runConfig, turnHistoryStart, liveItems, liveRecorder)
	agentRequest := &turn.AgentLoopRequest{SamplingInterrupt: samplingInterrupt,
		WorkerSelfStop:          knownRuntimeMultiAgentVersion(runConfig.MultiAgentVersion) == agent.VersionV3,
		Prompt:                  agentPrompt,
		PromptResponseItemID:    promptResponseItemID,
		Timing:                  timingState,
		CriticalPathTiming:      criticalPathTiming,
		Instructions:            runConfig.Instructions,
		InstructionsProvider:    instructionsProvider,
		InputItems:              inputItems,
		PostPromptInputItems:    postPromptInputItems,
		HostedTools:             append([]any(nil), runConfig.HostedTools...),
		SteerMailbox:            r.requireSteerMailbox(),
		Model:                   runConfig.Model,
		ToolMode:                runConfig.ToolMode,
		IncrementalTools:        runConfig.IncrementalTools,
		DisableCodeModeFallback: runConfig.DisableCodeModeFallback,
		ProviderID:              runConfig.ProviderID,
		TaskKind:                model.AgentTaskRegular,
		ThreadID:                threadID,
		SessionID:               runConfig.SessionID,
		TurnID:                  turnID,
		Ephemeral:               r.threadIsEphemeral(threadID),
		PreSamplingValidation:   r.requiredSkillsPreSamplingValidation(params, threadID, turnID),
		Originator:              runConfig.Originator,
		// Rust #65370: tool attribution classifies the accepted input of this turn.
		TurnTrigger:                  params.TurnTrigger,
		RealtimeHandoffProvenance:    params.RealtimeHandoffProvenance,
		Store:                        runConfig.Store,
		PreviousResponseID:           runConfig.PreviousResponseID,
		PreviousResponseFromPrewarm:  runConfig.PreviousResponseFromPrewarm,
		ParallelToolCalls:            runConfig.ParallelToolCalls,
		ReasoningEffort:              runConfig.ReasoningEffort,
		ReasoningSummary:             runConfig.ReasoningSummary,
		DropReasoningEffortUpdates:   !runConfig.ReasoningEffortOverrideEnabled,
		ConcurrentReasoningSummaries: runConfig.ConcurrentReasoningSummaries,
		ModelVerbosity:               runConfig.ModelVerbosity,
		IncludeTimingMetrics:         runConfig.IncludeTimingMetrics,
		BetaFeaturesHeader:           runConfig.BetaFeaturesHeader,
		ItemIDsEnabled:               runConfig.ItemIDsEnabled,
		PromptCacheKey:               runConfig.PromptCacheKey,
		PromptCacheTTL:               runConfig.PromptCacheTTL,
		ServiceTier:                  runConfig.ServiceTier,
		CyberAccessProgram:           runConfig.CyberAccessProgram,
		RequestCountry:               runConfig.RequestCountry,
		RequiredCyberAccessPrograms:  r.requiredCyberAccessProgramsForThread(threadID),
		UsageTags:                    runConfig.UsageTags,
		ClientMetadata:               cloneStringMap(runConfig.ClientMetadata),
		Trace:                        params.Trace,
		CWD:                          firstNonEmpty(params.CWD, r.services.DefaultCWD),
		Tracer:                       r.sessionTelemetryForThread(threadID),
		OnModelRequest:               r.modelRequestHookCallback(threadID, firstNonEmpty(runConfig.SessionID, threadID), firstNonEmpty(params.CWD, r.services.DefaultCWD)),
		RefreshClientMetadata:        r.turnWorkspaceRefresh(threadID, turnID),
		StepSettingsContext:          r.hostTurnStepSettingsProvider(threadID, turnID),
		SamplingStepContext:          r.runtimeSamplingStepContext(threadID, turnID),
		ProjectModelItem:             projectAgentItemFileEnvironment,
		StepInputItems:               r.turnStepInputItemsProvider(threadID, turnID, runConfig),
		AttestationProvider:          runConfig.AttestationProvider,
		OutputSchema:                 params.OutputSchema,
		PostToolInputItems:           runConfig.PostToolInputItems,
		OnToolCallRecorded:           onToolCallRecorded,
		OnToolStarted:                r.runtimeToolStartedNotifierForConnection(threadID, turnID, firstNonEmpty(params.CWD, r.services.DefaultCWD), runConfig.UnifiedExecEnabled, connectionID),
		OnToolCompleted:              onToolCompleted,
		EmitCodeModeNestedLifecycle:  true,
		OnWarning: func(message string) {
			r.notify(NotificationWarning, &WarningNotification{ThreadID: stringPtrIfNotEmpty(threadID), Message: message})
		},
		SamplingFollowUp:         samplingFollowUp,
		CompletionHook:           r.turnStopHookCallback(params, runConfig),
		SamplingSettlement:       r.rolloutBudgetSettlement(threadID, turnID),
		SamplingCompaction:       samplingCompaction,
		AudioHistoryOffset:       runConfig.HistoryInputOffset,
		AudioHistoryItemCount:    runConfig.HistoryInputItemCount,
		PreSamplingAudioTrim:     r.audioHistoryTrimHook(threadID, turnID, params, runConfig, turnHistoryStart, liveItems, liveRecorder),
		PrepareAudioRecovery:     audioRecovery.Prepare,
		RecoverAudioRejection:    audioRecovery.Recover,
		SettleBeforeToolDispatch: responseProcessMode == config.ResponseProcessModeAfterCompleteResponse,
		CheckWorkBudget:          r.guardianPolicyStepCheck(threadID, r.rolloutBudgetCheck(threadID)),
		SamplingCheckpoint: func() (uint64, bool) {
			return r.runtimeSamplingCheckpoint(session.ThreadID(threadID))
		},
		// Rust #59234: a steer that carries uploaded audio fails the running turn
		// after the accompanying text is recorded only when the model has no audio
		// input; an audio-capable model accepts it into the next request.
		// Rust's hook runtime records an admitted `TurnInput::InterAgentCommunication`
		// before the next sampling request, so steered mail reaches the thread
		// history and rollout at the same point.
		OnSteerInputItems: func(items []any) {
			r.persistRuntimeSteerAgentCommunications(threadID, turnID, items, time.Now().UTC())
			r.accumulateTurnMCPRequirementsForSteerItems(threadID, turnID, items)
		},
		ValidateSteerInput: func(items []any) error {
			if modelSupportsAudioInput(runConfig.ModelInfo) {
				return nil
			}
			return validateSteerInputAudioLikeRust(items)
		},
		OnTokenUsage: func(usage model.AgentUsage) {
			r.recordGoalTokenUsageWithDescendants(threadID, turnID, usage)
		},
		OnCompletedResponseItem:            onCompletedResponseItem,
		OnCompletedResponseItemWithContext: onCompletedResponseItemWithContext,
		OnCompletedResponse: func(response *model.AgentResponse, responseCtx turn.CompletedResponseItemContext) {
			liveRecorder.recordCompletedResponse(response, responseCtx, runConfig.Model, params)
		},
		OnContinuedSampling: func(_ *model.AgentResponse, _ *turn.ContinuedSamplingContext) {
			liveRecorder.flushTokenCount(runConfig.Model, params)
		},
		// Rust #53670: the usage a terminal incomplete response reported is
		// charged to the cumulative total and to the shared rollout budget
		// instead of being dropped with the error, while the context baseline
		// stays put and the turn keeps failing with its own terminal error.
		OnIncompleteResponseUsage: func(usage model.AgentUsage) {
			r.recordIncompleteResponseUsage(threadID, turnID, runConfig.Model, params, usage)
		},
		ExecutedToolCallMetadataEnabled:       runConfig.ExecutedToolCallMetadataEnabled,
		ConnectorResultBodyPassthroughEnabled: runConfig.ConnectorResultBodyPassthroughEnabled,
	}
	result, err := runtime.Run(ctx, agentRequest)
	// Rust #58877: the final pending-input check and closing steer admission form
	// one atomic step. Input accepted before admission closed resumes sampling in
	// the same turn with the transcript this turn already produced, instead of
	// being dropped when the turn completes.
	var finishTurn func()
	for err == nil && ctx.Err() == nil && result.SamplingError == nil && !samplingInterrupt.Requested() {
		if hook := r.turnFinishHook; hook != nil {
			hook(threadID, turnID)
		}
		pending, release := r.finishRuntimeTurnOrTakePending(threadID, turnID)
		finishTurn = release
		if pending == nil || (len(pending.InputItems) == 0 && len(pending.ClientMetadata) == 0) {
			break
		}
		if !modelSupportsAudioInput(runConfig.ModelInfo) {
			if validateErr := validateSteerInputAudioLikeRust(pending.InputItems); validateErr != nil {
				err = validateErr
				break
			}
		}
		r.accumulateTurnMCPRequirementsForSteerItems(threadID, turnID, pending.InputItems)
		nextRequest := *agentRequest
		nextRequest.Prompt = ""
		nextRequest.PostPromptInputItems = nil
		nextRequest.InputItems = append(append([]any(nil), result.InputItems...), pending.InputItems...)
		if result.Response != nil {
			if responseID := strings.TrimSpace(result.Response.ResponseID); responseID != "" {
				nextRequest.PreviousResponseID = responseID
			}
		}
		nextRequest.PreviousResponseFromPrewarm = false
		// Rust #70068: a steer accepted at the finish boundary starts a fresh
		// sampling attempt. Refresh the turn's tool plan before the first
		// iteration of that attempt, since AgentLoop only calls ToolsForStep for
		// iterations after the first.
		runtime.RefreshStepToolPlan(nextRequest.Model)
		next, nextErr := runtime.Run(ctx, &nextRequest)
		if nextErr != nil {
			err = nextErr
			break
		}
		if next != nil {
			// Pending input was accepted at the finish boundary and seeded the
			// next sampling attempt as initial input. Keep it on the merged
			// result so goal accounting can observe a real user steer.
			nextSteerInputItems := make([]any, 0, len(pending.InputItems)+len(next.SteerInputItems))
			nextSteerInputItems = append(nextSteerInputItems, pending.InputItems...)
			nextSteerInputItems = append(nextSteerInputItems, next.SteerInputItems...)
			next.SteerInputItems = nextSteerInputItems
			nextSteerClientIDs := make([]string, len(pending.InputItems)+len(next.SteerClientUserMessageIDs))
			copy(nextSteerClientIDs, pending.ClientUserMessageIDs)
			copy(nextSteerClientIDs[len(pending.InputItems):], next.SteerClientUserMessageIDs)
			next.SteerClientUserMessageIDs = nextSteerClientIDs
		}
		result = mergeAgentLoopAttempts(result, next)
	}
	submittedInputItems := append(append([]any(nil), agentRequest.InputItems...), agentRequest.PostPromptInputItems...)
	if exact := audioRecovery.LastInputItems(); len(exact) > 0 {
		submittedInputItems = exact
	}
	if err == nil {
		// Rust #59234: a completed request proves these recordings decoded for this
		// model and provider, and #59268 records the measured durations for future
		// budgets.
		r.resolveAudioDurations(threadID, submittedInputItems)
		if pending := audiofiles.PendingConfirmation(r.acceptedFileAudio(threadID), turnID, runConfig.Model, runConfig.ProviderID, submittedInputItems); pending != nil {
			r.recordAcceptedFileAudio(threadID, pending)
		}
	}
	if finishTurn == nil {
		finishTurn = r.beginRuntimeTurnFinish(threadID, turnID)
	}
	// Rust #53452: the turn's task has finished, so its input admission closes
	// while the final batch below is recorded. The deferred release keeps the
	// window closed on every return path (it never opens earlier than upstream,
	// which drops its guard directly after the final items are recorded).
	defer finishTurn()
	executorStepCapabilities := r.activeStepCapabilitySnapshot(threadID)
	if err != nil {
		// Rust immediately refreshes token_count/rate limits when a sampling step
		// fails with a usage-limit or gateway spend-limit error. Flush pending
		// recorder state before clearing the active turn.
		if liveRecorder != nil {
			liveRecorder.flushTokenCount(runConfig.Model, params)
		}
		// Rust #59234: attribute a terminal audio failure against this exact
		// submitted request before the error reaches the client.
		err = r.attributeRejectedAudio(ctx, threadID, submittedInputItems, err)
		steerCount := r.activeRuntimeTurnSteerCount(threadID, turnID)
		usedDictation := r.activeRuntimeTurnUsedDictation(threadID, turnID)
		if ctx.Err() != nil {
			r.clearActiveRuntimeTurn(threadID, turnID)
			return
		}
		if isContextWindowExceededError(err) {
			_ = r.persistContextWindowExceededStatus(threadID)
		}
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, err, &turnCompletionAnalyticsContext{
			ConnectionID:  connectionID,
			Params:        params,
			RunConfig:     runConfig,
			Timing:        timingState,
			SteerCount:    steerCount,
			UsedDictation: usedDictation,
		})
		return
	}
	steerCount := r.activeRuntimeTurnSteerCount(threadID, turnID)
	usedDictation := r.activeRuntimeTurnUsedDictation(threadID, turnID)
	planIdentities := r.planIdentitiesForTurn(threadID, turnID)
	if liveRecorder != nil {
		// From here on, token status persistence and the final token_count
		// notification are owned by the finalization section below.
		liveRecorder.beginFinalizing()
	}
	r.unifiedExecPersistMu.Lock()
	if !r.consumeCompletedRuntimeTurn(threadID, turnID) {
		r.unifiedExecPersistMu.Unlock()
		return
	}
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.notifyTurnPlanUpdates(threadID, turnID, result)
	_ = r.persistLastResponseID(threadID, result)
	items := append([]session.Item(nil), runConfig.SessionItems...)
	if runConfig.ExtraSessionItems != nil {
		items = append(items, runConfig.ExtraSessionItems()...)
	}
	items = append(items, r.sessionItemsForTurn(turnID, params, result, startedAt, planIdentities)...)
	items = interleavePendingUnifiedExecItems(items, r.drainPendingUnifiedExecItems(threadID, turnID))
	if promptPersisted {
		items = withoutRuntimeUserPromptItemForParams(items, turnID, params, r.services.Turns)
	}
	// The durable record already contains live turn-start/generated items,
	// including live tool audio that was prepared before its append. Only
	// prepare fresh tool audio for candidate items not yet in the record, so a
	// live-recorded clip is never uploaded twice.
	candidateItems := items
	if record, recErr := r.threadRecord(session.ThreadID(threadID), true, true); recErr == nil && record != nil {
		missingForPrepare := liveRecorder.takeMissing(record.Items, candidateItems)
		prepared := r.prepareFileBackedToolAudioForTurn(params, missingForPrepare)
		items = mergeFinalTurnSessionItems(record, prepared)
		// The live item may already be durable, so prepared only contains
		// missing items. Restore in-process renderer fields from the full
		// final projection onto the durable baseline (Rust #69546).
		overlayRuntimeSessionRenderFields(items, candidateItems)
	} else {
		items = r.prepareFileBackedToolAudioForTurn(params, candidateItems)
	}
	r.attributeSessionCommandItems(threadID, turnID, items)
	liveRecorder.applyFinalMetadata(items, result.TimingProfile, result.SampledThroughSequence)
	// Completed response items, tool calls, and tool outputs were persisted as
	// they happened. Append only the remaining final projection (turn-start
	// context, injected extras, and any fallback item the live callbacks did not
	// see), preserving the durable history and rollout order.
	var missingItems []session.Item
	if record, recErr := r.threadRecord(session.ThreadID(threadID), true, true); recErr == nil && record != nil {
		missingItems = liveRecorder.takeMissing(record.Items, items)
	} else {
		missingItems = items
	}
	if len(missingItems) > 0 {
		if _, err := r.runtimeAppendItemsWithRawEvents(session.ThreadID(threadID), missingItems, false); err != nil {
			r.unifiedExecPersistMu.Unlock()
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, err, &turnCompletionAnalyticsContext{
				ConnectionID: connectionID,
				Params:       params,
				RunConfig:    runConfig,
				Result:       result,
				Timing:       timingState,
				SteerCount:   steerCount,
			})
			return
		}
		if rolloutErr := r.appendRuntimeRollout(threadID, missingItems, startedAt); rolloutErr != nil {
			slog.Warn("failed to persist turn items to rollout", "thread_id", threadID, "turn_id", turnID, "item_count", len(missingItems), "error", rolloutErr)
		}
	}
	liveRecorder.flushRolloutUnderRouterLock()
	hasMemoryCitation := r.recordMemoryCitationUsage(threadID, items)
	memoryCfg := r.effectiveMCPConfigForThread(threadID)
	memoryFeatureEnabled := features.Enabled(memoryCfg.FeatureSettings(), "memories")
	r.emitTurnTokenUsageMetrics(r.services.TurnMetrics, result.ModelResponses(), runConfig.Model, memoryFeatureEnabled)
	r.emitTurnMemoryMetric(r.services.TurnMetrics, memoryFeatureEnabled, memoryCfg.Memories().UseMemories, hasMemoryCitation)
	r.emitTurnToolCallMetric(r.services.TurnMetrics, len(result.ToolExecutions), memoryFeatureEnabled)
	r.emitTurnNetworkProxyMetric(r.services.TurnMetrics, r.managedNetworkProxyActive(), memoryFeatureEnabled)
	r.emitTurnRunningProcessesMetric(r.services.TurnMetrics, threadID)
	r.unifiedExecPersistMu.Unlock()
	// Rust #45535: a sampled response publishes the tool calls it emitted, which
	// is the exact call-ID evidence the tool events below are classified with.
	r.rememberSampledToolCallsFromTurnResult(threadID, turnID, result)
	threadItems := make([]ThreadItem, 0, len(items))
	contentTokenCounts := contentTokenCountsByItemID(result)
	// Rust #59842: the moderation verdict the model stream reported for this turn
	// belongs to its final answer, so the completed answer item carries it.
	finalAnswerID := finalAnswerThreadItemID(items)
	finalAnswerModeration := r.takeFinalAnswerModeration(threadID, turnID)
	for _, item := range items {
		if sessionItemIsHiddenThreadItem(&item) {
			continue
		}
		if item.Type == "tool_output" {
			r.notifyTurnDiffFromSessionItem(threadID, turnID, &item)
		}
		threadItem := BuildThreadItem(item)
		r.attributeCommandExecutionItem(&threadItem)
		applyFinalAnswerModeration(&threadItem, finalAnswerID, finalAnswerModeration)
		threadItems = append(threadItems, threadItem)
		// Rust's Session observes the core ItemCompleted event regardless of
		// whether the app-server client opted into this notification.
		r.observeRuntimeMcpToolCallItem(threadID, turnID, threadItem)
		payload := threadItemPayload(threadItem)
		if item.Type == "configuration_update" && params.ExperimentalRawEvents {
			if raw := configurationUpdateRawResponseItem(item); len(raw) > 0 {
				r.notify(NotificationRawResponseItemCompleted, &RawResponseItemCompletedNotification{
					ThreadID: threadID,
					TurnID:   turnID,
					Item:     raw,
				})
			}
		}
		if threadItemWireType(&threadItem) == "userMessage" {
			// The accepted user prompt already emitted its started/completed pair
			// in appendRuntimeUserPromptItem; do not send a second completion.
			continue
		}
		if shouldNotifyRuntimeItemCompleted(threadItem) {
			r.notify(NotificationItemCompleted, &ItemCompletedNotification{
				Item:              payload,
				ThreadID:          threadID,
				TurnID:            turnID,
				ContentTokenCount: contentTokenCounts[item.ID],
				CompletedAtMS:     item.CreatedAt.UTC().UnixMilli(),
				inProcessItem:     cloneThreadItemPtr(&threadItem),
			})
			r.emitCommandExecutionAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitFileChangeAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitMCPToolCallAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitDynamicToolCallAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitCollabAgentToolCallAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitWebSearchAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
			r.emitImageGenerationAnalyticsEvent(ctx, connectionID, threadID, turnID, &threadItem, runConfig)
		}
	}
	// Typed items take precedence over raw tool results in exec JSONL. Publish
	// both after recording succeeds, with the typed items first.
	r.emitRecordedRawResponseItems(session.ThreadID(threadID), items)
	// Rust flushes a turn's tool-response state once the turn closes, so its
	// sampled call-id evidence cannot classify a later turn's events.
	r.flushPendingToolEvents(threadID, turnID)
	r.forgetSampledToolCalls(threadID, turnID)
	if usage := tokenUsageFromAgentLoopResult(result); usage != nil {
		usage.ModelContextWindow = positiveInt64Ptr(r.effectiveModelContextWindowForModel(runConfig.Model, params))
		lastUsage := lastAgentResponseUsage(result)
		var status *compact.TokenStatus
		var tokenInfo *TokenUsage
		var statusErr error
		pendingInfo, pendingSnapshot, pendingHasRate, hasPendingTokenCount := map[string]any(nil), auth.RateLimitSnapshot{}, false, false
		if liveRecorder != nil && !(result.SamplingInterrupted && result.Compactions > 0) {
			pendingInfo, pendingSnapshot, pendingHasRate, hasPendingTokenCount = liveRecorder.takePendingTokenCount()
		}
		if result.SamplingInterrupted && result.Compactions > 0 {
			status, tokenInfo, statusErr = r.persistInterruptedCompactionUsage(threadID, result.Usage)
		} else if hasPendingTokenCount && len(pendingInfo) > 0 {
			// Persist the exact TokenUsageInfo the live recorder accumulated
			// (including reasoning accounting) before publishing token_count.
			status, tokenInfo, statusErr = r.persistCompactTokenStatusFromTokenInfo(threadID, runConfig.Model, params, pendingInfo)
		} else {
			status, tokenInfo, statusErr = r.persistCompactTokenStatus(threadID, runConfig.Model, params, result.Usage, lastUsage, result.ReasoningIncluded)
		}
		if liveRecorder != nil && hasPendingTokenCount {
			liveRecorder.commitFinalTokenCount(pendingInfo, pendingSnapshot, pendingHasRate, runConfig.Model, params)
		}
		if tokenInfo != nil {
			usage.Total = tokenInfo.Total
			usage.Last = tokenInfo.Last
			// Per-response usage records and token_count events are written live
			// at their Rust boundaries. Only turns without a live recorder need
			// the compatibility fan-out here.
			if liveRecorder == nil {
				total := TokenUsageBreakdown{}
				if tokenInfo.Total != nil {
					total = *tokenInfo.Total
				}
				r.appendTurnTokenUsageRecords(threadID, turnID, rootTurnID, runConfig.Model, result, total)
			}
		}
		if liveRecorder == nil || result.SamplingInterrupted {
			r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
				ThreadID:   threadID,
				TurnID:     turnID,
				TokenUsage: *usage,
			})
		} else {
			// token_status is persisted before notifying the client.
			r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
				ThreadID:   threadID,
				TurnID:     turnID,
				TokenUsage: *usage,
			})
		}
		if result.SamplingError != nil {
			// Rust #61958 reports the accounting failure after the response's
			// output and usage are recorded, before any post-turn compaction.
			r.clearActiveRuntimeTurn(threadID, turnID)
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, result.SamplingError, nil)
			return
		}
		if statusErr == nil && status != nil && !result.SamplingInterrupted {
			_ = r.persistAutoCompactFallbackOutcome(threadID, turnID, result, status, tokenBudgetDelivery)
			fallbackRecorded, fallbackErr := r.recordAutoCompactFallbackPrompt(threadID, turnID, status)
			if !fallbackRecorded && fallbackErr == nil {
				// Rust #46541: opt-in compaction after the turn's final response
				// takes precedence over the ordinary turn-end compaction, so the
				// attempt is recorded with the PostTurn phase and the history is
				// summarized only once. It runs before the turn completes so an
				// interrupted or aborted compaction still fails the turn, while
				// other failures leave the completed turn intact.
				if postTurnRecord, postTurnRecordErr := r.threadRecord(session.ThreadID(threadID), true, false); postTurnRecordErr == nil && postTurnRecord != nil {
					r.maybeStartBackgroundCompaction(ctx, threadID, turnID, params, runConfig, compactItemsFromSessionItems(postTurnRecord.Items), compact.PhasePostTurn, status)
				}
				_, compactErr := r.postTurnCompact(ctx, threadID, turnID, connectionID, params, runConfig, status)
				if compactErr != nil {
					r.persistCompactionFailure(threadID, compactErr)
					if errors.Is(compactErr, context.Canceled) || errors.Is(compactErr, context.DeadlineExceeded) {
						r.clearActiveRuntimeTurn(threadID, turnID)
						r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, compactErr, nil)
						return
					}
					// Rust #49097 (core/src/session/turn.rs): a usage-limit failure
					// during post-turn compaction notifies the turn lifecycle so the
					// goal extension stops automatic continuation, while the
					// completed turn and its answer are preserved.
					if errorFields := turnAnalyticsErrorFieldsFromError(compactErr); codexErrorIsUsageLimited(errorFields.TurnError) {
						r.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, errorFields.TurnError)
					}
					r.notify(NotificationWarning, &WarningNotification{
						ThreadID: stringPtrIfNotEmpty(threadID),
						Message:  "Post-turn context compaction failed: " + compactErr.Error(),
					})
				}
			}
		}
	}
	if result.SamplingError != nil {
		// Rust #61958: a completed response whose settlement failed keeps its
		// output and usage - both were persisted above - while the turn reports
		// the accounting failure (SessionBudgetExceeded or
		// UsageAccountingFailed).
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, result.SamplingError, nil)
		return
	}
	if result.SamplingInterrupted {
		r.runInterruptHook(r.threads.ActiveTurn(threadID))
		r.finishTurnInterruptedAnalytics(threadID, turnID, startedAtMS, &turnCompletionAnalyticsContext{ConnectionID: connectionID, Params: params, RunConfig: runConfig, Result: result, Timing: timingState}, turnAbortReasonInterrupted)
		return
	}
	if r.hostBudgetExhaustedFor(threadID) {
		// Rust UsageAccountingDecision::Exhausted stops new work across the
		// rollout tree; the turn that observed it fails, later turns stay
		// gated until the host lifts the decision.
		r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, ErrSessionBudgetExceeded, nil)
		return
	}
	if budget := r.rolloutBudgetForThread(threadID); budget != nil {
		// Per-response charging happens in the sampling settlement; turns that
		// produced no model responses are charged here. Exhaustion (from either
		// path) fails the turn with the sessionBudgetExceeded codexErrorInfo,
		// mirroring Rust Session::record_rollout_budget_usage.
		if len(result.Responses) == 0 && result.SettledResponses == 0 {
			_, budgetErr := budget.RecordUsage(runtimeutil.TokenUsage{
				InputTokens:             result.Usage.InputTokens,
				CachedInputTokens:       result.Usage.CachedInputTokens,
				OutputTokens:            result.Usage.OutputTokens,
				CodexRolloutBudgetUnits: result.Usage.CodexRolloutBudgetUnits,
			})
			if budgetErr != nil {
				r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, budgetErr, nil)
				return
			}
		}
		if budget.Exhausted() {
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, ErrSessionBudgetExceeded, nil)
			return
		}
	}
	completedAt := time.Now().UTC()
	completedAtUnix := completedAt.Unix()
	durationMS := completedAt.UnixMilli() - startedAtMS
	r.recordGoalResultItems(threadID, turnID, params, result)
	r.finishStateThreadGoalTurn(threadID, turnID, completedAt, model.AgentUsageTotalTokens(result.Usage), nil)
	lastAgentMessage := lastAgentMessageFromThreadItems(threadItems)
	var lastAgentMessagePtr *string
	if strings.TrimSpace(lastAgentMessage) != "" {
		lastAgentMessagePtr = &lastAgentMessage
	}
	var ttftPtr *int64
	if timingState != nil {
		if ttft, ok := timingState.TimeToFirstToken(); ok && ttft > 0 {
			value := ttft.Milliseconds()
			ttftPtr = &value
		}
	}
	_ = r.appendRuntimeTurnCompleteWithDetails(threadID, turnID, rootTurnIDForTurn(params, turnID), r.clientTurnIDForTurnEvent(threadID, turnID, nil), lastAgentMessagePtr, &startedAt, ttftPtr, completedAt, durationMS)
	r.completeTurnRecord(threadID, turnID, TurnStatusCompleted)
	// Rust #40437/#46552: a Multi-Agent V2 child can finish after the parent
	// turn that spawned it, so its successful completion is recorded as an item
	// on that parent turn.
	// Rust #51402 (agent/control/completion.rs:44-70): a turn started by another
	// agent's triggered communication reports its completed activity to that
	// initiating agent when it is not the child's direct parent.
	r.emitRuntimeSubAgentCompletedActivity(threadID, turnID, params.ParentTurnID, params.InitiatingAgentPath)
	r.reportAgentTurnOutcome(AgentTurnOutcome{
		ThreadID:            threadID,
		TurnID:              turnID,
		Status:              CollabAgentStatusCompleted,
		ParentTurnID:        params.ParentTurnID,
		InitiatingAgentPath: params.InitiatingAgentPath,
	})
	// Rust's turn task timer records the end-to-end duration when the task ends.
	r.emitTurnE2EDurationMetric(r.services.TurnMetrics, durationMS)
	completedTurn := completedTurnNotificationTurn(turnID, rootTurnIDForTurn(params, turnID), TurnStatusCompleted, nil, &record.StartedAt, &completedAtUnix, &durationMS)
	if summary := finalAgentMessageSummary(threadItems); len(summary) > 0 {
		completedTurn.Items = summary
		completedTurn.ItemsView = TurnItemsSummary
	}
	executorEvent := r.executorCleanupEventForThread(threadID)
	if executorInput, inputErr := executorStopCleanupInput(
		executorEvent,
		threadID,
		turnID,
		params.CWD,
		runConfig.Model,
		"",
		"",
	); inputErr == nil {
		r.scheduleExecutorCleanupHooks(threadID, executorStepCapabilities, executorEvent, executorInput)
	}
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnCompletedForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{ThreadID: threadID, Turn: completedTurn})
	r.maybeDispatchNextQueuedSubmission(threadID)
	r.deliverRuntimeAgentCompletion(threadID, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusCompleted, Message: lastAgentMessageFromThreadItems(threadItems)})
	r.maybeWakeRootForPendingAgentMessages(threadID)
	r.emitCodexTurnAnalyticsEvent(ctx, connectionID, params, record, runConfig, result, TurnStatusCompleted, startedAt, completedAt, durationMS, steerCount, usedDictation, nil, nil, nil, nil, nil, nil, timingState)
	r.emitAcceptedLineFingerprintsAnalyticsEvent(ctx, threadID, turnID, runConfig, completedAt)
	r.clearActiveDiffTracker(threadID, turnID)
}

func configurationUpdateRawResponseItem(item session.Item) json.RawMessage {
	if item.Type != "configuration_update" {
		return nil
	}
	reasoning, _ := item.Data["reasoning"].(map[string]any)
	effort := strings.TrimSpace(stringFromMap(reasoning, "effort"))
	if effort == "" {
		return nil
	}
	raw, err := json.Marshal(map[string]any{
		"type":      "configuration_update",
		"reasoning": map[string]any{"effort": effort},
	})
	if err != nil {
		return nil
	}
	return raw
}

func (r *RuntimeRouter) notifyCompactionActivity(threadID string, active bool) {
	message := "Context compaction completed"
	if active {
		message = "Compacting context..."
	}
	r.notify(NotificationWarning, &WarningNotification{Message: message, ThreadID: stringPtrIfNotEmpty(threadID)})
}

func (r *RuntimeRouter) persistAutoCompactFallbackOutcome(threadID string, turnID string, result *turn.AgentLoopResult, status *compact.TokenStatus, delivery *tokenBudgetDeliveryState) error {
	if r == nil || result == nil || result.SamplingFollowUps == 0 || status == nil || delivery == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return err
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	if delivery.reminderDelivered {
		extra["token_budget_reminder_delivered"] = true
		extra["token_budget_reminder_turn_id"] = strings.TrimSpace(turnID)
		extra["token_budget_reminder_active_context_tokens"] = status.ActiveContextTokens
	}
	if delivery.fallbackDelivered {
		extra["auto_compact_fallback_delivered"] = true
		extra["auto_compact_fallback_turn_id"] = strings.TrimSpace(turnID)
		extra["auto_compact_fallback_follow_up_count"] = result.SamplingFollowUps
		extra["auto_compact_fallback_active_context_tokens"] = status.ActiveContextTokens
		outcome := "reserve_remaining"
		if status.ShouldCompact {
			outcome = "reserve_exhausted"
		}
		extra["auto_compact_fallback_outcome"] = outcome
	}
	record.Metadata.Extra = extra
	if runtimeRecordEphemeral(record) {
		r.saveEphemeralThreadRecord(record)
		return nil
	}
	return r.runtimeSaveThreadRecord(record)
}

type tokenBudgetDeliveryState struct {
	reminderDelivered bool
	fallbackDelivered bool
}

// autoCompactFallbackFollowUp mirrors Rust token_budget::maybe_record: the
// token-budget reminder fires once per window when the base window remaining
// drops to the reminder threshold, and the auto-compact fallback prompt fires
// once per window when the base window is exactly exhausted without forcing
// compaction. Delivery state is shared with persistAutoCompactFallbackOutcome
// so the persisted per-window markers distinguish the two.
func (r *RuntimeRouter) autoCompactFallbackFollowUp(threadID string, runConfig *appTurnRunConfig) (turn.SamplingFollowUp, *tokenBudgetDeliveryState) {
	if r == nil || runConfig == nil {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, nil
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	prompt := strings.TrimSpace(stringFromAny(extra["auto_compact_fallback_prompt"]))
	buffer := intFromAny(extra["auto_compact_fallback_buffer_tokens"])
	limit := compactTokenLimitFromMetadata(extra)
	reminderThreshold := intFromAny(extra["token_budget_reminder_threshold_tokens"])
	reminderTemplate := strings.TrimSpace(stringFromAny(extra["token_budget_reminder_message_template"]))
	fallbackConfigured := prompt != "" && buffer > 0 && limit > 0 && !boolFromAny(extra["auto_compact_fallback_delivered"])
	reminderConfigured := reminderThreshold > 0 && reminderTemplate != "" && !boolFromAny(extra["token_budget_reminder_delivered"])
	if !fallbackConfigured && !reminderConfigured {
		return nil, nil
	}
	delivery := &tokenBudgetDeliveryState{}
	return func(ctx *turn.SamplingFollowUpContext) []any {
		if ctx == nil {
			return nil
		}
		status := compact.Evaluate(compact.Policy{Enabled: true, TokenLimit: limit, FallbackBufferTokens: buffer}, int(model.AgentUsageTotalTokens(ctx.Usage)))
		if status.BaseWindowTokensRemaining == nil {
			return nil
		}
		remaining := *status.BaseWindowTokensRemaining
		var items []any
		// The reminder fires even when compaction is already due (Rust records
		// it before the roll-over check).
		if reminderConfigured && !delivery.reminderDelivered && remaining <= reminderThreshold {
			if item := model.DeveloperMessageInputItem(strings.ReplaceAll(reminderTemplate, "{n_remaining}", strconv.Itoa(remaining))); item != nil {
				items = append(items, item)
				delivery.reminderDelivered = true
			}
		}
		if fallbackConfigured && !delivery.fallbackDelivered && !status.ShouldCompact && remaining == 0 {
			if item := model.DeveloperMessageInputItem(prompt); item != nil {
				items = append(items, item)
				delivery.fallbackDelivered = true
			}
		}
		return items
	}, delivery
}

// midTurnSamplingCompaction mirrors Rust's mid-turn roll-over: when a turn
// still needs follow-up and the auto-compact token limit is reached, the
// in-flight conversation is compacted in place and the sampling loop continues
// against the compacted history instead of executing the pending tool calls.
// The active context is measured from the last sampled response (Rust's
// context_window_token_status uses the last response plus items recorded after
// it), not the accumulated turn usage.
func (r *RuntimeRouter) midTurnSamplingCompaction(threadID string, turnID string, connectionID string, params *turn.TurnStartParams, runConfig *appTurnRunConfig, startedAt time.Time, liveItems *session.LiveThreadItems, liveRecorder *appTurnItemRecorder) turn.SamplingCompaction {
	if r == nil || runConfig == nil || params == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	return func(ctx *turn.SamplingCompactionContext) (*turn.SamplingCompactionResult, error) {
		if ctx == nil || ctx.Result == nil || ctx.Response == nil {
			return nil, nil
		}
		record, err := r.threadRecord(session.ThreadID(threadID), true, true)
		if err != nil || record == nil {
			return nil, err
		}
		// Rust core/src/session/turn.rs (#65473): a thread that disables automatic
		// compaction neither rolls the window over on `new_context` nor
		// summarizes mid-turn.
		if !threadAllowsAutoCompaction(record) {
			return nil, nil
		}
		extra := cloneAnyMap(record.Metadata.Extra)
		// Rust #44200 keeps the step captured for the current sampling iteration
		// when rebuilding the initial context for compaction, so the roll-over
		// measures and recounts the window with that step's model.
		stepModel, stepInfo := r.midTurnCompactionStep(threadID, turnID, runConfig)
		policy := r.compactPolicyForTurn(stepModel, params, extra)
		if policy.Scope == compact.ScopeBodyAfterPrefix && policy.PrefillTokens <= 0 {
			policy.PrefillTokens = compact.EstimateTokens(compactItemsFromSessionItems(record.Items))
		}
		var historyItems []any
		var history []compact.Item
		historyBuilt := false
		buildHistory := func() {
			if historyBuilt {
				return
			}
			historyBuilt = true
			historyItems, _ = r.historyInputItemsForTurn(threadID)
			currentItems := r.sessionItemsForTurn(turnID, params, ctx.Result, startedAt)
			history = r.midTurnCompactionHistory(turnID, record.Items, runConfig, currentItems, ctx.Response, startedAt)
		}
		activeContextTokens := int(model.AgentUsageTotalTokens(ctx.Response.Usage))
		if activeContextTokens <= 0 {
			// Rust #58404: a response without usable usage keeps everything it
			// retained in the estimate instead of reporting an empty context, which
			// would postpone compaction while reasoning accumulates.
			buildHistory()
			activeContextTokens = midTurnActiveContextTokensLikeRust(history, ctx.Result, extra)
		}
		status := compact.Evaluate(policy, activeContextTokens)
		if _, asyncEnabled := asyncCompactionThresholdPercent(runConfig.Config); asyncEnabled {
			buildHistory()
			r.maybeStartBackgroundCompaction(ctx.Context, threadID, turnID, params, runConfig, history, compact.PhaseMidTurn, &status)
		}
		newContextWindowRequested := r.takeNewContextWindowRequest(threadID)
		if !status.ShouldCompact && !newContextWindowRequested {
			return nil, nil
		}
		if newContextWindowRequested && !status.ShouldCompact {
			// Rust's token-budget new_context roll-over restarts the context
			// window without summarizing the conversation history.
			if err := r.resetContextWindow(threadID, turnID); err != nil {
				return nil, err
			}
			return &turn.SamplingCompactionResult{
				Compacted:   true,
				ResetWindow: true,
			}, nil
		}
		buildHistory()
		_, compactedItems, err := r.compactThreadWithHistory(context.Background(), &runtimeCompactRequest{
			ThreadID:                      threadID,
			TurnID:                        turnID,
			ConnectionID:                  connectionID,
			Trigger:                       compact.TriggerAuto,
			Reason:                        compactReasonFromStatus(&status),
			Phase:                         compact.PhaseMidTurn,
			ActiveContextTokensBefore:     int64(status.ActiveContextTokens),
			History:                       history,
			CyberAccessProgram:            appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
			ReplacementParams:             params,
			ReplacementModel:              stepModel,
			ReplacementCyberAccessProgram: appCyberAccessProgramForTurnPointer(params, runConfig.ProviderID),
			BaseInstructions:              r.compactionStepBaseInstructions(stepInfo, runConfig, params),
			WindowModel:                   stepModel,
		}, nil)
		if err != nil {
			return nil, err
		}
		// Compaction replaced the durable history with a baseline that already
		// includes every item recorded so far, so the pre-compaction suffix must
		// not reappear in a later fork or be re-appended by the final batch.
		_ = liveItems.Rebase(nil)
		liveRecorder.reset()
		if len(compactedItems) == 0 {
			return nil, errors.New("context compaction returned an empty replacement history")
		}
		// Preserve the turn's non-conversation prefix items (world state,
		// skills, ...) so the compacted context continues with the same
		// injected state. The compacted history ends with the last real user
		// message, so the prefix is placed ahead of it.
		// Rust #51480: a responses-lite window's recorded declaration prefix is
		// rebuilt for the replacement window, so it is not carried into the
		// compacted history; skip it when splitting the injected prefix off the
		// conversation history.
		prefix := runConfig.InputItems
		prefixOffset := len(historyItems) + len(runConfig.ResponsesLiteDeclarationItems)
		if prefixOffset <= len(prefix) {
			prefix = append([]any(nil), prefix[prefixOffset:]...)
		} else {
			prefix = nil
		}
		// The compacted replacement already carries the fresh memory fragments
		// installed from the replacement context, so drop the turn's own copy to
		// avoid duplicating them in the continued sampling request.
		prefix = withoutMemoryInstructionItems(prefix)
		compactedInputItems := session.InputItemsFromItems(compactedItems, &session.HistoryBuildOptions{
			IncludeToolOutputs: true,
			CWD:                strings.TrimSpace(record.Metadata.CWD),
		})
		replacement := append(prefix, compactedInputItems...)
		return &turn.SamplingCompactionResult{
			Compacted:          true,
			InputItems:         replacement,
			PreviousResponseID: "",
		}, nil
	}
}

// midTurnCompactionHistory assembles the in-flight conversation a mid-turn
// compaction summarizes. The durable record lacks the turn's unpersisted
// initial context, completed responses/executions, and the response's pending
// tool calls; merge them in chronological order using session.MissingItems'
// identity rules (call_id for tool calls/outputs) so none is duplicated.
func (r *RuntimeRouter) midTurnCompactionHistory(turnID string, recordItems []session.Item, runConfig *appTurnRunConfig, currentItems []session.Item, response *model.AgentResponse, createdAt time.Time) []compact.Item {
	// Turn-start session items (world state, skills, environment, ...) belong
	// ahead of the current user prompt, matching Rust's order:
	// record_step_context -> record_input_entries(user) -> injection items.
	// Persisted record.Items usually already contains the user prompt, so
	// appending SessionItems to its tail would place context after the prompt.
	merged := append([]session.Item(nil), recordItems...)
	appendMissing := func(batch []session.Item) {
		if len(batch) == 0 {
			return
		}
		merged = append(merged, session.MissingItems(merged, batch)...)
	}
	if runConfig != nil {
		missing := session.MissingItems(merged, runConfig.SessionItems)
		if len(missing) > 0 {
			insertAt := len(merged)
			for i := range recordItems {
				if runtimeUserPromptItemForTurn(&recordItems[i], turnID) {
					insertAt = i
					break
				}
			}
			if insertAt == len(merged) {
				merged = append(merged, missing...)
			} else {
				placed := make([]session.Item, 0, len(merged)+len(missing))
				placed = append(placed, merged[:insertAt]...)
				placed = append(placed, missing...)
				placed = append(placed, merged[insertAt:]...)
				merged = placed
			}
		}
		if runConfig.ExtraSessionItems != nil {
			appendMissing(runConfig.ExtraSessionItems())
		}
	}
	appendMissing(currentItems)
	appendMissing(pendingResponseToolCallSessionItems(turnID, response, createdAt))
	return compactItemsFromSessionItems(merged)
}

// runtimeUserPromptItemForTurn reports whether a session item is the turn's
// accepted user prompt (the insertion boundary for turn-start session context).
func runtimeUserPromptItemForTurn(item *session.Item, turnID string) bool {
	if item == nil {
		return false
	}
	if item.ID == runtimeUserPromptSessionItemID(turnID) {
		return true
	}
	if item.Type == "message" && item.Role == "user" {
		for _, key := range []string{"turnId", "turn_id"} {
			if value, ok := item.Metadata[key].(string); ok && strings.TrimSpace(value) == turnID {
				return true
			}
		}
	}
	return false
}

// pendingResponseToolCallSessionItems converts tool calls from the response that
// triggered mid-turn compaction into temporary model-visible session items.
// They have not been dispatched yet, so they do not exist in result.ToolExecutions
// or the session record; Rust records them before dispatch so the compactor sees
// the pending work.
func pendingResponseToolCallSessionItems(turnID string, response *model.AgentResponse, createdAt time.Time) []session.Item {
	if response == nil || len(response.Items) == 0 {
		return nil
	}
	out := make([]session.Item, 0, len(response.Items))
	seen := make(map[string]struct{}, len(response.Items))
	for i := range response.Items {
		item := response.Items[i]
		if !isAppToolItem(&item) {
			continue
		}
		callID := strings.TrimSpace(firstNonEmpty(item.CallID, item.ID))
		if callID == "" {
			continue
		}
		if _, ok := seen[callID]; ok {
			continue
		}
		seen[callID] = struct{}{}
		text := firstNonEmpty(item.Arguments, item.Input, item.Text)
		if strings.TrimSpace(text) == "" && len(item.Search) > 0 {
			if encoded, err := json.Marshal(item.Search); err == nil {
				text = string(encoded)
			}
		}
		raw, _ := json.Marshal(&item)
		out = append(out, session.Item{
			ID:        firstNonEmpty(item.ID, "tool-call-"+safeIdentifier(turnID)+"-"+safeIdentifier(callID)),
			Type:      firstNonEmpty(item.Type, "function_call"),
			Name:      item.Name,
			Namespace: item.Namespace,
			CallID:    callID,
			Text:      text,
			Data:      cloneAnyMap(item.Data),
			CreatedAt: createdAt,
			Metadata: appTurnMetadata(turnID, map[string]any{
				"kind":     firstNonEmpty(item.Type, "function_call"),
				"toolName": item.Name,
			}),
			Raw: raw,
		})
	}
	return out
}

// midTurnCompactionStep resolves the model captured for the turn's current
// sampling step together with its catalog entry. Rust #44200 retains that step
// when rebuilding the initial context for compaction, so a mid-turn model
// switch compacts against the new model's context window and instructions
// instead of the turn's initial model.
func (r *RuntimeRouter) midTurnCompactionStep(threadID string, turnID string, runConfig *appTurnRunConfig) (string, *model.ModelInfo) {
	var cfg *config.Config
	if runConfig != nil {
		cfg = runConfig.Config
	}
	modelID := r.currentTurnModel(threadID, turnID)
	if modelID == "" && runConfig != nil {
		modelID = strings.TrimSpace(runConfig.Model)
	}
	return modelID, r.modelInfoForRuntimeWithConfig(modelID, cfg)
}

// compactionStepBaseInstructions returns the base instructions for the retained
// compaction step. An explicit turn or config override stays authoritative and
// applies to every model; otherwise the step model's own instructions replace
// the turn-start model's text (Rust #44200).
func (r *RuntimeRouter) compactionStepBaseInstructions(info *model.ModelInfo, runConfig *appTurnRunConfig, params *turn.TurnStartParams) *string {
	if runConfig == nil {
		return nil
	}
	if params != nil && params.BaseInstructions != nil {
		return appStringPointer(runConfig.Instructions)
	}
	if info == nil {
		return appStringPointer(runConfig.Instructions)
	}
	cfg := runConfig.Config
	if cfg != nil {
		if configured, err := appBaseInstructionsForConfig(cfg); err == nil && strings.TrimSpace(configured) != "" {
			return appStringPointer(runConfig.Instructions)
		}
	}
	instructions := info.ModelInstructions(appPersonalityForTurn(cfg, params))
	if instructions != "" && cfg != nil && !cfg.UpdatePlanEnabled() && modelUsesBundledInstructions(info) {
		instructions = promptctx.WithoutUpdatePlanInstructions(instructions)
	}
	if strings.TrimSpace(instructions) == "" {
		return appStringPointer(runConfig.Instructions)
	}
	return appStringPointer(instructions)
}

func (r *RuntimeRouter) runReviewRuntime(ctx context.Context, params *turn.TurnStartParams, record *turn.TurnRecord, runtime *turn.Runtime, connectionID string) {
	if r == nil || params == nil || record == nil || runtime == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID := params.ThreadID
	turnID := record.ID
	// Rust #70558: review turns also keep their skill metrics attached to the
	// originating turn and release them on every worker exit.
	defer r.finishSkillTurnMetrics(threadID, turnID, TurnStatusInterrupted)
	startedAt := time.Unix(record.StartedAt, 0).UTC()
	if record.StartedAt == 0 {
		startedAt = time.Now().UTC()
	}
	startedAtMS := startedAt.UnixMilli()
	r.beginStateThreadGoalTurn(threadID, turnID, startedAtMS, turnStartPlanMode(params), connectionID)
	runConfig, err := r.appTurnConfig(ctx, threadID, turnID, connectionID, params, startedAtMS, runtime)
	if err != nil {
		r.clearActiveRuntimeTurn(threadID, turnID)
		r.finishTurnWithError(threadID, turnID, startedAtMS, err)
		return
	}
	r.updateActiveRuntimeTurnAnalytics(threadID, turnID, connectionID, runConfig)
	inputItems := append(append([]any(nil), runConfig.InputItems...), params.AdditionalInputItems...)
	inputItems = append(inputItems, r.asyncHookContextInputItems(threadID)...)
	result, err := runtime.Run(ctx, &turn.AgentLoopRequest{
		Prompt:                       promptFromTurnStart(params),
		Instructions:                 runConfig.Instructions,
		InputItems:                   inputItems,
		HostedTools:                  append([]any(nil), runConfig.HostedTools...),
		SteerMailbox:                 r.requireSteerMailbox(),
		Model:                        runConfig.Model,
		ToolMode:                     runConfig.ToolMode,
		IncrementalTools:             runConfig.IncrementalTools,
		DisableCodeModeFallback:      runConfig.DisableCodeModeFallback,
		ProviderID:                   runConfig.ProviderID,
		TaskKind:                     model.AgentTaskReview,
		ThreadID:                     threadID,
		SessionID:                    runConfig.SessionID,
		TurnID:                       turnID,
		Ephemeral:                    r.threadIsEphemeral(threadID),
		PreSamplingValidation:        r.requiredSkillsPreSamplingValidation(params, threadID, turnID),
		Originator:                   runConfig.Originator,
		Store:                        runConfig.Store,
		PreviousResponseID:           runConfig.PreviousResponseID,
		PreviousResponseFromPrewarm:  runConfig.PreviousResponseFromPrewarm,
		ParallelToolCalls:            runConfig.ParallelToolCalls,
		ReasoningEffort:              runConfig.ReasoningEffort,
		ReasoningSummary:             runConfig.ReasoningSummary,
		ConcurrentReasoningSummaries: runConfig.ConcurrentReasoningSummaries,
		ModelVerbosity:               runConfig.ModelVerbosity,
		IncludeTimingMetrics:         runConfig.IncludeTimingMetrics,
		BetaFeaturesHeader:           runConfig.BetaFeaturesHeader,
		ItemIDsEnabled:               runConfig.ItemIDsEnabled,
		PromptCacheKey:               runConfig.PromptCacheKey,
		PromptCacheTTL:               runConfig.PromptCacheTTL,
		ServiceTier:                  runConfig.ServiceTier,
		RequestCountry:               runConfig.RequestCountry,
		UsageTags:                    runConfig.UsageTags,
		ClientMetadata:               cloneStringMap(runConfig.ClientMetadata),
		Trace:                        params.Trace,
		CWD:                          firstNonEmpty(params.CWD, r.services.DefaultCWD),
		Tracer:                       r.sessionTelemetryForThread(threadID),
		OnModelRequest:               r.modelRequestHookCallback(threadID, firstNonEmpty(runConfig.SessionID, threadID), firstNonEmpty(params.CWD, r.services.DefaultCWD)),
		AttestationProvider:          runConfig.AttestationProvider,
		RefreshClientMetadata:        r.turnWorkspaceRefresh(threadID, turnID),
		PostToolInputItems:           runConfig.PostToolInputItems,
		DisableHostedImageGeneration: true,
		SamplingStepContext:          r.runtimeSamplingStepContext(threadID, turnID),
		ProjectModelItem:             projectAgentItemFileEnvironment,
		OnToolStarted:                r.runtimeToolStartedNotifier(threadID, turnID, firstNonEmpty(params.CWD, r.services.DefaultCWD), runConfig.UnifiedExecEnabled),
		OnToolCompleted:              r.runtimeToolCompletedNotifier(threadID, turnID, firstNonEmpty(params.CWD, r.services.DefaultCWD), runConfig.UnifiedExecEnabled),
		EmitCodeModeNestedLifecycle:  true,
		OnWarning: func(message string) {
			r.notify(NotificationWarning, &WarningNotification{ThreadID: stringPtrIfNotEmpty(threadID), Message: message})
		},
		ExecutedToolCallMetadataEnabled:       runConfig.ExecutedToolCallMetadataEnabled,
		ConnectorResultBodyPassthroughEnabled: runConfig.ConnectorResultBodyPassthroughEnabled,
	})
	// Rust #53452: the review turn's task has finished, so its input admission
	// closes while the final batch below is recorded.
	finishReviewTurn := r.beginRuntimeTurnFinish(threadID, turnID)
	defer finishReviewTurn()
	if err != nil {
		steerCount := r.activeRuntimeTurnSteerCount(threadID, turnID)
		usedDictation := r.activeRuntimeTurnUsedDictation(threadID, turnID)
		if ctx.Err() != nil {
			r.clearActiveRuntimeTurn(threadID, turnID)
			return
		}
		r.clearActiveRuntimeTurn(threadID, turnID)
		// Rust #50804: a failed review turn forwards its error to the client
		// before the review-exit lifecycle, so the observable order stays
		// `enteredReviewMode` -> `error` -> `exitedReviewMode` -> `turn/completed`
		// instead of losing the failure behind the exit item.
		r.notifyReviewRuntimeFailure(threadID, turnID, err)
		r.finishReviewRuntimeFallbackCompleted(threadID, turnID, record.StartedAt, startedAtMS, &turnCompletionAnalyticsContext{
			ConnectionID:  connectionID,
			Params:        params,
			RunConfig:     runConfig,
			SteerCount:    steerCount,
			UsedDictation: usedDictation,
		})
		return
	}
	steerCount := r.activeRuntimeTurnSteerCount(threadID, turnID)
	usedDictation := r.activeRuntimeTurnUsedDictation(threadID, turnID)
	r.unifiedExecPersistMu.Lock()
	if !r.consumeCompletedRuntimeTurn(threadID, turnID) {
		r.unifiedExecPersistMu.Unlock()
		return
	}
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.notifyTurnPlanUpdates(threadID, turnID, result)
	_ = r.persistLastResponseID(threadID, result)
	output := reviewOutputFromAgentLoopResult(result)
	completedAt := time.Now().UTC()
	items := append([]session.Item(nil), runConfig.SessionItems...)
	if runConfig.ExtraSessionItems != nil {
		items = append(items, runConfig.ExtraSessionItems()...)
	}
	items = append(items, r.drainPendingUnifiedExecItems(threadID, turnID)...)
	items = append(items, reviewRuntimeSessionItems(turnID, output, result, completedAt)...)
	if len(items) > 0 {
		if _, err := r.runtimeAppendItems(session.ThreadID(threadID), items); err != nil {
			r.unifiedExecPersistMu.Unlock()
			r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, err, &turnCompletionAnalyticsContext{
				ConnectionID: connectionID,
				Params:       params,
				RunConfig:    runConfig,
				Result:       result,
				SteerCount:   steerCount,
			})
			return
		}
		if rolloutErr := r.appendRuntimeRollout(threadID, items, startedAt); rolloutErr != nil {
			slog.Warn("failed to persist review turn items to rollout", "thread_id", threadID, "turn_id", turnID, "item_count", len(items), "error", rolloutErr)
		}
	}
	r.unifiedExecPersistMu.Unlock()
	if usage := tokenUsageFromAgentLoopResult(result); usage != nil {
		usage.ModelContextWindow = positiveInt64Ptr(r.effectiveModelContextWindowForModel(runConfig.Model, params))
		r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
			ThreadID:   threadID,
			TurnID:     turnID,
			TokenUsage: *usage,
		})
	}
	r.notifyReviewRuntimeItems(threadID, turnID, items)
	completedAtUnix := completedAt.Unix()
	durationMS := completedAt.UnixMilli() - startedAtMS
	r.recordGoalResultItems(threadID, turnID, params, result)
	r.finishStateThreadGoalTurn(threadID, turnID, completedAt, model.AgentUsageTotalTokens(result.Usage), nil)
	_ = r.appendRuntimeTurnComplete(threadID, turnID, rootTurnIDForTurn(params, turnID), completedAt, durationMS)
	r.completeTurnRecord(threadID, turnID, TurnStatusCompleted)
	completedTurn := completedTurnNotificationTurn(turnID, rootTurnIDForTurn(params, turnID), TurnStatusCompleted, nil, &record.StartedAt, &completedAtUnix, &durationMS)
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnCompletedForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{ThreadID: threadID, Turn: completedTurn})
	r.deliverRuntimeAgentCompletion(threadID, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusCompleted, Message: reviewFinalAgentMessage(result)})
	r.emitCodexTurnAnalyticsEvent(ctx, connectionID, params, record, runConfig, result, TurnStatusCompleted, startedAt, completedAt, durationMS, steerCount, usedDictation, nil, nil, nil, nil, nil, nil, nil)
	r.clearActiveDiffTracker(threadID, turnID)
}

func reviewOutputFromAgentLoopResult(result *turn.AgentLoopResult) *review.OutputEvent {
	text := reviewFinalAgentMessage(result)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return review.ParseOutputEvent(text)
}

func reviewFinalAgentMessage(result *turn.AgentLoopResult) string {
	if result == nil {
		return ""
	}
	responses := result.ModelResponses()
	for i := len(responses) - 1; i >= 0; i-- {
		response := responses[i]
		if response == nil {
			continue
		}
		for j := len(response.Items) - 1; j >= 0; j-- {
			item := response.Items[j]
			itemType := strings.TrimSpace(item.Type)
			if itemType != "agent_message" && itemType != "message" {
				continue
			}
			if strings.TrimSpace(item.Text) != "" {
				return item.Text
			}
		}
		if strings.TrimSpace(response.Message) != "" {
			return response.Message
		}
	}
	return ""
}

func reviewRuntimeSessionItems(turnID string, output *review.OutputEvent, result *turn.AgentLoopResult, createdAt time.Time) []session.Item {
	userMessage, assistantMessage := review.ReviewRolloutMessages(output)
	response := (*model.AgentResponse)(nil)
	usage := model.AgentUsage{}
	var profile *turn.Profile
	if result != nil {
		response = result.Response
		usage = result.Usage
		profile = result.TimingProfile
	}
	metadata := appResponseMetadata(turnID, response, &usage, profile)
	// Match the formatted review text to the review agent's raw final reply
	// before inheriting its location. An earlier comment must not supply the
	// environment for the final review item.
	if environment := messageFileEnvironmentFromAgentLoopResult(result); environment != nil &&
		assistantMessage == reviewFinalAgentMessage(result) {
		metadata["fileEnvironment"] = *environment
	}
	exitedReviewText := review.FallbackMessage
	if output != nil {
		exitedReviewText = review.RenderOutputText(output)
	}
	responseID := ""
	if response != nil {
		responseID = response.ResponseID
	}
	exitedReviewItemID := newTurnItemUUID()
	return []session.Item{
		{
			ID:        review.ReviewRolloutUserMessageID,
			Type:      "message",
			Role:      "user",
			Text:      userMessage,
			Content:   []session.ContentPart{{Type: "input_text", Text: userMessage}},
			CreatedAt: createdAt,
			Metadata: appTurnMetadata(turnID, map[string]any{
				"kind": "review_rollout_user",
			}),
		},
		{
			ID:        exitedReviewItemID,
			Type:      "exitedReviewMode",
			Text:      exitedReviewText,
			CreatedAt: createdAt,
			Metadata: appTurnMetadata(turnID, map[string]any{
				"kind":   "review_exit",
				"review": exitedReviewText,
			}),
		},
		{
			ID:         review.ReviewRolloutAssistantMessageID,
			Type:       "agent_message",
			Role:       "assistant",
			Text:       assistantMessage,
			CreatedAt:  createdAt,
			Metadata:   metadata,
			ResponseID: responseID,
		},
	}
}

func (r *RuntimeRouter) notifyReviewRuntimeItems(threadID string, turnID string, items []session.Item) {
	if r == nil {
		return
	}
	for i := range items {
		item := items[i]
		threadItem := BuildThreadItem(item)
		switch threadItemWireType(&threadItem) {
		case "exitedReviewMode":
			completedAtMS := item.CreatedAt.UTC().UnixMilli()
			r.notify(NotificationItemStarted, itemStartedWithStructured(threadItem, threadID, turnID, completedAtMS))
			r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, threadID, turnID, completedAtMS, completedAtMS))
		case "agentMessage":
			if strings.TrimSpace(threadItem.Text) != "" {
				r.notify(NotificationAgentMessageDelta, &AgentMessageDeltaNotification{
					ThreadID: threadID,
					TurnID:   turnID,
					ItemID:   threadItem.ID,
					Delta:    threadItem.Text,
				})
			}
			r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, threadID, turnID, 0, item.CreatedAt.UTC().UnixMilli()))
		}
	}
}

func shouldNotifyRuntimeItemCompleted(item ThreadItem) bool {
	if evented, _ := item.Data["unified_exec_evented"].(bool); evented {
		return false
	}
	if notified, _ := item.Data["lifecycleNotified"].(bool); notified {
		return false
	}
	if item.Type == "tool_search_call" || item.Type == "tool_search_output" {
		return false
	}
	switch threadItemWireType(&item) {
	case "commandExecution":
		return threadItemCommandStatus(&item) != CommandExecutionInProgress
	case "fileChange":
		return threadItemFileChangeStatus(&item) != PatchApplyInProgress
	case "mcpToolCall":
		return threadItemMCPStatus(&item) != "inProgress"
	default:
		return true
	}
}

func completedTurnNotificationTurn(turnID string, rootTurnID string, status TurnStatus, appErr *TurnError, startedAt *int64, completedAt *int64, durationMS *int64) Turn {
	return Turn{
		ID:          turnID,
		RootTurnID:  stringPtrIfNotEmpty(strings.TrimSpace(rootTurnID)),
		Items:       []ThreadItem{},
		ItemsView:   TurnItemsNotLoaded,
		Status:      status,
		Error:       appErr,
		StartedAt:   startedAt,
		CompletedAt: completedAt,
		DurationMS:  durationMS,
	}
}

// turnStartedAtSeconds converts the millisecond start time the runtime carries
// into the seconds-based `Turn.startedAt` Rust reports on every terminal turn.
// A turn that never recorded a start keeps the field null instead of inventing
// one (Rust #61817: completed turns include the start timestamp).
func turnStartedAtSeconds(startedAtMS int64) *int64 {
	if startedAtMS <= 0 {
		return nil
	}
	seconds := startedAtMS / 1000
	return &seconds
}

func finalAgentMessageSummary(items []ThreadItem) []ThreadItem {
	for i := len(items) - 1; i >= 0; i-- {
		if normalizeThreadItemType(items[i].Type) != "agentMessage" ||
			strings.TrimSpace(items[i].Text) == "" ||
			strings.TrimSpace(items[i].Delivery) == "async" {
			continue
		}
		return []ThreadItem{items[i]}
	}
	return nil
}

func lastAgentMessageFromThreadItems(items []ThreadItem) string {
	for i := len(items) - 1; i >= 0; i-- {
		if normalizeThreadItemType(items[i].Type) == "agentMessage" &&
			strings.TrimSpace(items[i].Text) != "" &&
			strings.TrimSpace(items[i].Delivery) != "async" {
			return strings.TrimSpace(items[i].Text)
		}
	}
	return ""
}

// emitRuntimeSubAgentCompletedActivity mirrors Rust's controller-side
// `SubAgentActivityKind::Completed` emission (`agent/control/completion.rs`,
// #40437 / #46552): a successful Multi-Agent V2 thread-spawn child records a
// completed activity item on the parent turn that spawned it, even when that
// turn has already finished. #51402 extends the routing: when the child turn
// was started by another agent's triggered communication (its
// `initiating_agent_path` differs from the child's direct parent path), the
// item is recorded on the initiating agent's thread instead.
func (r *RuntimeRouter) emitRuntimeSubAgentCompletedActivity(childThreadID string, childTurnID string, parentTurnID string, initiatingAgentPath string) {
	if r == nil || !r.hasRuntimeThreadStore() {
		return
	}
	childThreadID = strings.TrimSpace(childThreadID)
	childTurnID = strings.TrimSpace(childTurnID)
	parentTurnID = strings.TrimSpace(parentTurnID)
	if childThreadID == "" || childTurnID == "" || parentTurnID == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(childThreadID), true, false)
	if err != nil || record == nil || !runtimeRecordIsThreadSpawn(record) {
		return
	}
	agentPath := strings.TrimSpace(record.Metadata.AgentPath)
	parentThreadID := strings.TrimSpace(string(record.ParentThreadID))
	if agentPath == "" || parentThreadID == "" {
		return
	}
	// Rust #51402 (agent/control/completion.rs:44-70): the child's direct
	// parent path is derived from its own agent path; a path with no parent
	// segment drops the notice. A triggered sender that is not the direct
	// parent reroutes the activity to the initiating agent, and an initiator
	// no live agent owns drops it rather than misrouting it to the parent
	// (Rust `resolve_agent_reference(..).ok()` yields `None`).
	parentPath, hasParentPath := parentAgentPathOf(agentPath)
	if !hasParentPath {
		return
	}
	if initiating := strings.TrimSpace(initiatingAgentPath); initiating != "" && initiating != parentPath {
		resolved, found := r.agentThreadIDForPath(initiating)
		if !found {
			return
		}
		parentThreadID = resolved
	}
	item := session.Item{
		ID:        "subagent-completed-" + childTurnID,
		Type:      "subAgentActivity",
		CreatedAt: time.Now().UTC(),
		Metadata:  map[string]any{"turnId": parentTurnID},
		Data: map[string]any{
			"kind":          "completed",
			"agentThreadId": childThreadID,
			"agentPath":     agentPath,
		},
	}
	if _, err := r.runtimeAppendItem(session.ThreadID(parentThreadID), item); err != nil {
		return
	}
	_ = r.appendRuntimeRollout(parentThreadID, []session.Item{item}, item.CreatedAt)
	r.notifyRuntimeTurnItem(parentThreadID, parentTurnID, item)
}

// notifyRuntimeTurnItem publishes an already-persisted turn item as Rust's
// `ItemStarted` + `ItemCompleted` pair (`emit_sub_agent_activity`).
func (r *RuntimeRouter) notifyRuntimeTurnItem(threadID string, turnID string, item session.Item) {
	if r == nil {
		return
	}
	threadItem := BuildThreadItem(item)
	atMS := item.CreatedAt.UTC().UnixMilli()
	r.observeRuntimeMcpToolCallItem(threadID, turnID, threadItem)
	r.notify(NotificationItemStarted, itemStartedWithStructured(threadItem, strings.TrimSpace(threadID), strings.TrimSpace(turnID), atMS))
	r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, strings.TrimSpace(threadID), strings.TrimSpace(turnID), atMS, atMS))
}

func (r *RuntimeRouter) deliverRuntimeAgentCompletion(threadID string, status agent.AgentMessageStatus) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || strings.TrimSpace(record.Metadata.AgentPath) == "" || record.ParentThreadID == "" {
		return
	}
	// Rust #65076: a V3 worker reports successful results with send_message, so
	// its final answer is not forwarded to the parent automatically. Failures
	// still are, and V2 keeps the automatic success result.
	if status.Kind == agent.AgentMessageStatusCompleted &&
		knownRuntimeMultiAgentVersion(record.Metadata.MultiAgentVersion) == agent.VersionV3 {
		return
	}
	rootID, _ := r.runtimeAgentIdentity(threadID)
	parentPath := "/root"
	if parent, parentErr := r.threadRecord(record.ParentThreadID, true, false); parentErr == nil && parent != nil && strings.TrimSpace(parent.Metadata.AgentPath) != "" {
		parentPath = strings.TrimSpace(parent.Metadata.AgentPath)
	}
	message, ok := agent.FormatInterAgentCompletionMessage(parentPath, record.Metadata.AgentPath, status)
	if ok {
		input := map[string]any{
			"type": "agent_message", "author": record.Metadata.AgentPath, "recipient": parentPath,
			"content": []any{map[string]any{"type": "input_text", "text": message}},
		}
		parentID := string(record.ParentThreadID)
		if active := r.activeRuntimeTurnSnapshot(parentID); active != nil {
			// Rust's send_inter_agent_communication reports the queue outcome, which
			// completion.rs counts as queued | failed (Rust #51331).
			r.recordMultiAgentResultDelivery(r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: parentID, TurnID: active.ID, InputItems: []any{input}}))
		} else {
			r.enqueueRuntimeAgentMessage(parentID, input)
			r.recordMultiAgentResultDelivery(nil)
		}
	}
	r.notifyRuntimeAgentActivity(rootID, "Wait completed.")
}

func (r *RuntimeRouter) notifyTurnPlanUpdates(threadID string, turnID string, result *turn.AgentLoopResult) {
	if r == nil || result == nil {
		return
	}
	for i := range result.ToolExecutions {
		update, ok := turnPlanUpdatedNotification(threadID, turnID, &result.ToolExecutions[i])
		if !ok {
			continue
		}
		r.notify(NotificationTurnPlanUpdated, update)
	}
}

func (r *RuntimeRouter) runtimeToolStartedNotifier(threadID string, turnID string, cwd string, unifiedExecEnabled bool) turn.ToolStartedCallback {
	return r.runtimeToolStartedNotifierForConnection(threadID, turnID, cwd, unifiedExecEnabled, "")
}

// runtimeToolStartedNotifierForConnection is runtimeToolStartedNotifier for a run
// that knows its app-server connection. The connection is only consumed by the
// analytics events raised from the start notification, so callers without one
// keep the shorter form and report no app-server client.
func (r *RuntimeRouter) runtimeToolStartedNotifierForConnection(threadID string, turnID string, cwd string, unifiedExecEnabled bool, connectionID string) turn.ToolStartedCallback {
	return func(ctx context.Context, invocation *tool.Invocation, startedAt time.Time) {
		if r == nil || invocation == nil {
			return
		}
		r.recordGuardianToolStart(ctx, threadID, turnID, invocation)
		if r.networkApproval != nil {
			r.networkApproval.registerActiveCallWithContext(ctx, threadID, turnID, invocation)
		}
		// Rust brackets every MCP tool call with the `mcp.tools.call` span, so the
		// trace-safe records the call emits attach to it.
		r.startMCPToolCallSpan(ctx, invocation, threadID, turnID)
		if item, ok := collaborationStartedThreadItem(invocation, threadID, turnID, startedAt, r.collabTargetOwned(threadID)); ok {
			r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, startedAt.UTC().UnixMilli()))
			return
		}
		if item, ok := commandExecutionStartedThreadItem(invocation, turnID, cwd, startedAt); ok {
			// Unified exec owns the canonical command lifecycle for every command,
			// including commands delegated from code mode. Emitting the dispatcher
			// callback as well produces a duplicate item/started notification.
			if unifiedExecEnabled {
				return
			}
			r.attributeCommandExecutionItem(&item)
			// Rust #45445: the analytics event is attributed to the step that
			// invoked the command, captured here and kept even if the model
			// changes before the command finishes.
			r.rememberToolItemModelContext(threadID, turnID, threadItemExternalID(&item), r.modelInvocationContextForTurn(threadID, turnID))
			r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, startedAt.UTC().UnixMilli()))
			return
		}
		if item, ok := r.fileChangeStartedThreadItem(threadID, invocation, turnID, cwd, startedAt); ok {
			r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, startedAt.UTC().UnixMilli()))
			return
		}
		if isWebSearchInvocation(invocation) {
			webItem := ThreadItem{ID: firstNonEmpty(invocation.CallID, "web-search-"+safeIdentifier(turnID)), Type: "webSearch", Data: map[string]any{"query": "", "action": map[string]any{"type": "other"}}}
			r.notify(NotificationItemStarted, itemStartedWithStructured(webItem, threadID, turnID, startedAt.UTC().UnixMilli()))
			return
		}
		if isImageGenerationInvocation(invocation) {
			imageItem := ThreadItem{ID: firstNonEmpty(invocation.CallID, "image-generation-"+safeIdentifier(turnID)), Type: "imageGeneration", Status: "in_progress"}
			r.notify(NotificationItemStarted, itemStartedWithStructured(imageItem, threadID, turnID, startedAt.UTC().UnixMilli()))
			return
		}
		if item, ok := mcpToolCallStartedThreadItem(invocation, turnID, startedAt); ok {
			r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, startedAt.UTC().UnixMilli()))
			r.emitCUAToolCallStartedAnalyticsEvent(ctx, connectionID, threadID, turnID, &item)
			return
		}
		if !isClockSleepInvocation(invocation) {
			return
		}
		durationMS, ok := clockSleepDurationMS(invocation)
		if !ok {
			return
		}
		sleepItem := ThreadItem{ID: firstNonEmpty(invocation.CallID, "sleep-"+safeIdentifier(turnID)), Type: "sleep", Data: map[string]any{"durationMs": durationMS}}
		r.notify(NotificationItemStarted, itemStartedWithStructured(sleepItem, threadID, turnID, startedAt.UTC().UnixMilli()))
	}
}

func (r *RuntimeRouter) runtimeToolCompletedNotifier(threadID string, turnID string, cwd string, unifiedExecEnabled bool) turn.ToolCompletedCallback {
	return func(ctx context.Context, execution *turn.ToolExecutionResult) {
		if r == nil || execution == nil || execution.Invocation == nil {
			return
		}
		// Rust emits the per-tool-call counter and duration histogram when the
		// call completes (SessionTelemetry::tool_result_with_tags); the notifier
		// runs for every completed dispatch, before its notification-only
		// branches.
		// An MCP call's span closes with the call, and the records below attach to
		// it (Rust instruments the call body with mcp.tools.call).
		mcpOutcome, isMCPCall := telemetry.MCPCallOutcomeForExecution(execution)
		if span := r.takeMCPToolCallSpan(threadID, turnID, execution.Invocation.CallID); span != nil {
			// Rust records the call's outcome and result telemetry on the span
			// before it closes (record_mcp_result_span_telemetry).
			if isMCPCall {
				if attributes := telemetry.MCPCallSpanAttributes(mcpOutcome, telemetry.MCPExecutionResultMeta(execution)); len(attributes) > 0 {
					for key, value := range attributes {
						span.SetAttribute(key, value)
					}
				}
			}
			ctx = telemetry.WithSpan(ctx, span)
			defer span.End()
		}
		r.emitToolCallMetrics(r.services.TurnMetrics, execution)
		// Rust #69666 resolves the diff display root from the apply_patch handler
		// while the step context is alive; the Go runtime publishes the turn diff
		// from committed items after the active turn is consumed, so the root is
		// cached here instead.
		r.resolveTurnDiffDisplayRootForToolExecution(threadID, turnID, execution)
		// Rust's registry classifies the call's shell script for memory reads
		// once the result is known (core's memory_usage::emit_metric_for_tool_read).
		r.emitMemoryUsageMetrics(execution)
		if isMCPCall {
			r.emitMCPCallMetrics(execution)
		}
		// The same call emits the diagnostic log record and the trace-safe span
		// event; the wrapper's context carries the span the turn runs inside.
		r.emitToolResultRecords(ctx, threadID, execution)
		r.recordNodeReplReviewEvidenceForStep(ctx, threadID, turnID, execution)
		r.accountGoalToolProgressForCompletion(threadID, turnID, execution)
		if item, ok := collaborationCompletedThreadItem(execution, threadID, turnID); ok {
			completedAt := execution.FinishedAt
			if completedAt.IsZero() {
				completedAt = time.Now().UTC()
			}
			payload := threadItemPayload(item)
			if threadItemWireType(&item) == "subAgentActivity" {
				r.notify(NotificationItemStarted, &ItemStartedNotification{
					Item: payload, ThreadID: threadID, TurnID: turnID, StartedAtMS: completedAt.UTC().UnixMilli(),
					inProcessItem: cloneThreadItemPtr(&item),
				})
			}
			r.notify(NotificationItemCompleted, &ItemCompletedNotification{
				Item: payload, ThreadID: threadID, TurnID: turnID, CompletedAtMS: completedAt.UTC().UnixMilli(),
				inProcessItem: cloneThreadItemPtr(&item),
			})
			return
		}
		if unifiedExecEnabled || execution.Invocation.Source != "code_mode" {
			return
		}
		item, ok := commandExecutionStartedThreadItem(execution.Invocation, turnID, cwd, execution.StartedAt)
		if !ok {
			return
		}
		// Rust #57172: a completion carries the start time recorded when the
		// command began so the item stays timed across the lifecycle pair.
		if !execution.StartedAt.IsZero() {
			startedAtMS := execution.StartedAt.UTC().UnixMilli()
			item.StartedAtMS = &startedAtMS
		}
		status := CommandExecutionCompleted
		output := ""
		exitCode := 0
		hasExitCode := false
		if execution.Output != nil {
			output = firstNonEmpty(stringFromAny(execution.Output.Data["hook_response"]), execution.Output.Body)
			if execution.Output.Data != nil {
				if _, ok := execution.Output.Data["exit_code"]; ok {
					exitCode = intFromAny(execution.Output.Data["exit_code"])
					hasExitCode = true
				}
				switch strings.ToLower(strings.TrimSpace(stringFromAny(execution.Output.Data["approval_decision"]))) {
				case "deny", "denied", "decline", "declined", "cancel", "cancelled", "canceled", "turntransition", "turn_transition":
					status = CommandExecutionDeclined
					hasExitCode = false
					if output == "" {
						output = "exec command rejected by user"
					}
				case "error", "failed", "failure":
					status = CommandExecutionFailed
				}
			}
			if !execution.Output.Success && status == CommandExecutionCompleted {
				status = CommandExecutionFailed
			}
		}
		if hasExitCode && exitCode != 0 {
			status = CommandExecutionFailed
		}
		item.Data["status"] = string(status)
		item.Data["aggregatedOutput"] = output
		item.Data["aggregated_output"] = output
		if hasExitCode && status != CommandExecutionDeclined {
			item.Data["exitCode"] = exitCode
			item.Data["exit_code"] = exitCode
		}
		completedAt := execution.FinishedAt
		if completedAt.IsZero() {
			completedAt = time.Now().UTC()
		}
		item.Data["completedAtMs"] = completedAt.UTC().UnixMilli()
		item.Data["completed_at_ms"] = completedAt.UTC().UnixMilli()
		if execution.Output != nil {
			item.sandboxBackend = sandboxBackendTag(execution.Output.SandboxType)
		}
		r.attributeCommandExecutionItem(&item)
		r.notify(NotificationItemCompleted, itemCompletedWithStructured(item, threadID, turnID, 0, completedAt.UTC().UnixMilli()))
	}
}

func collaborationStartedThreadItem(invocation *tool.Invocation, senderThreadID string, turnID string, startedAt time.Time, targetOwned func(string) bool) (ThreadItem, bool) {
	if invocation == nil || !appCollaborationToolName(invocation.ToolName) {
		return ThreadItem{}, false
	}
	name := strings.TrimSpace(invocation.ToolName.Name)
	versionV2 := strings.TrimSpace(invocation.ToolName.Namespace) == agent.MultiAgentV2Namespace
	if versionV2 && name != "wait_agent" {
		return ThreadItem{}, false
	}
	toolKind, ok := appCollabToolKind(name)
	if !ok {
		return ThreadItem{}, false
	}
	// Rust #65287: a wait only names the targets it was authorized to observe, so
	// a rejected target never inflates the "waiting for N agents" row.
	var owned func(string) bool
	if toolKind == CollabAgentToolWait && !versionV2 {
		owned = targetOwned
	}
	return appCollabAgentThreadItem(invocation, nil, senderThreadID, turnID, string(CollabAgentToolCallInProgress), toolKind, startedAt, owned), true
}

func collaborationCompletedThreadItem(execution *turn.ToolExecutionResult, senderThreadID string, turnID string) (ThreadItem, bool) {
	if execution == nil || execution.Invocation == nil || !appCollaborationToolName(execution.Invocation.ToolName) {
		return ThreadItem{}, false
	}
	name := strings.TrimSpace(execution.Invocation.ToolName.Name)
	versionV2 := strings.TrimSpace(execution.Invocation.ToolName.Namespace) == agent.MultiAgentV2Namespace
	if versionV2 && name != "wait_agent" {
		if activity, ok := appSubAgentActivityFromExecution(execution); ok {
			return ThreadItem{
				ID: firstNonEmpty(execution.Invocation.CallID, "sub-agent-activity-"+safeIdentifier(turnID)), Type: "subAgentActivity", TurnID: turnID,
				CreatedAt: execution.FinishedAt.UTC().UnixMilli(), Data: activity,
			}, true
		}
		return ThreadItem{}, false
	}
	toolKind, ok := appCollabToolKind(name)
	if !ok {
		return ThreadItem{}, false
	}
	status := string(CollabAgentToolCallCompleted)
	if execution.Output == nil || !execution.Output.Success ||
		(toolKind == CollabAgentToolCloseAgent && appCollabCloseStatusFails(execution.Output)) {
		status = string(CollabAgentToolCallFailed)
	}
	return appCollabAgentThreadItem(execution.Invocation, execution.Output, senderThreadID, turnID, status, toolKind, execution.FinishedAt, nil), true
}

func appCollaborationToolName(name tool.ToolName) bool {
	namespace := strings.TrimSpace(name.Namespace)
	return namespace == agent.MultiAgentV1Namespace || namespace == agent.MultiAgentV2Namespace
}

func appCollabToolKind(name string) (CollabAgentTool, bool) {
	switch strings.TrimSpace(name) {
	case "spawn_agent":
		return CollabAgentToolSpawnAgent, true
	case "send_input", "send_message", "followup_task":
		return CollabAgentToolSendInput, true
	case "resume_agent":
		return CollabAgentToolResumeAgent, true
	case "wait_agent":
		return CollabAgentToolWait, true
	case "close_agent", "interrupt_agent", "stop_agent":
		return CollabAgentToolCloseAgent, true
	default:
		return "", false
	}
}

func appCollabAgentThreadItem(invocation *tool.Invocation, output *tool.Output, senderThreadID string, turnID string, status string, kind CollabAgentTool, at time.Time, owned func(string) bool) ThreadItem {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	args := map[string]any{}
	if invocation != nil && strings.TrimSpace(invocation.Payload.Arguments) != "" {
		_ = json.Unmarshal([]byte(invocation.Payload.Arguments), &args)
	}
	receivers := appCollabReceiverThreadIDs(args, output)
	prompt := firstNonEmpty(stringFromAny(args["prompt"]), stringFromAny(args["message"]))
	if looksLikeEncryptedCollaborationText(prompt) {
		prompt = ""
	}
	states := map[string]any{}
	if result := appCollabResultMap(output); result != nil {
		if raw, ok := result["status"].(map[string]any); ok {
			for key, value := range raw {
				states[key] = appCollabAgentStateFromAny(value)
			}
		}
		// Rust #47252: close_agent reports the snapshot captured before shutdown
		// as the target's state instead of leaving the map empty.
		if kind == CollabAgentToolCloseAgent {
			if previous, ok := result["previous_status"]; ok {
				state := appCollabAgentStateFromAny(previous)
				for _, receiver := range receivers {
					states[receiver] = state
				}
			}
		}
	}
	if kind == CollabAgentToolWait {
		if output == nil {
			if owned != nil {
				kept := make([]string, 0, len(receivers))
				for _, receiver := range receivers {
					if owned(receiver) {
						kept = append(kept, receiver)
					}
				}
				receivers = kept
			}
		} else {
			// Rust #65287: a completed wait reports only the targets it observed and
			// fails when one of them errored or vanished.
			typed := make(map[string]protocol.CollabAgentState, len(states))
			for id, state := range states {
				if typedState, ok := state.(map[string]any); ok {
					typed[id] = appCollabTypedAgentState(typedState)
				}
			}
			status, receivers = protocol.CollabWaitCallPolicy(status, typed)
			observed := make(map[string]any, len(receivers))
			for _, id := range receivers {
				observed[id] = states[id]
			}
			states = observed
		}
	}
	data := map[string]any{
		"tool": string(kind), "status": status, "senderThreadId": senderThreadID,
		"receiverThreadIds": receivers, "agentsStates": states,
	}
	if prompt != "" {
		data["prompt"] = prompt
	}
	return ThreadItem{ID: firstNonEmpty(invocation.CallID, "collab-"+safeIdentifier(turnID)), Type: "collabAgentToolCall", TurnID: turnID, CreatedAt: at.UTC().UnixMilli(), Data: data}
}

// appCollabTypedAgentState converts an item state into the protocol shape the
// shared wait policy reads.
func appCollabTypedAgentState(state map[string]any) protocol.CollabAgentState {
	typed := protocol.CollabAgentState{Status: strings.TrimSpace(stringFromAny(state["status"]))}
	if message := strings.TrimSpace(stringFromAny(state["message"])); message != "" {
		typed.Message = &message
	}
	return typed
}

func appCollabReceiverThreadIDs(args map[string]any, output *tool.Output) []string {
	values := []string{}
	if targets, ok := args["targets"].([]any); ok {
		for _, target := range targets {
			if value := strings.TrimSpace(stringFromAny(target)); value != "" {
				values = append(values, value)
			}
		}
	}
	for _, key := range []string{"target", "id"} {
		if value := strings.TrimSpace(stringFromAny(args[key])); value != "" {
			values = append(values, value)
		}
	}
	if result := appCollabResultMap(output); result != nil {
		if id := strings.TrimSpace(stringFromAny(result["agent_id"])); id != "" {
			values = []string{id}
		}
	}
	return values
}

func appCollabResultMap(output *tool.Output) map[string]any {
	if output == nil || output.Data == nil || output.Data["result"] == nil {
		return nil
	}
	if result, ok := output.Data["result"].(map[string]any); ok {
		return result
	}
	data, err := json.Marshal(output.Data["result"])
	if err != nil {
		return nil
	}
	var result map[string]any
	if json.Unmarshal(data, &result) != nil {
		return nil
	}
	return result
}

func appCollabAgentStateFromAny(value any) map[string]any {
	if status, ok := value.(agent.AgentMessageStatus); ok {
		state := map[string]any{"status": appCollabStatus(status.Kind)}
		if strings.TrimSpace(status.Message) != "" {
			state["message"] = status.Message
		}
		return state
	}
	data, _ := json.Marshal(value)
	var status agent.AgentMessageStatus
	if json.Unmarshal(data, &status) == nil && status.Kind != "" {
		return appCollabAgentStateFromAny(status)
	}
	return map[string]any{"status": string(CollabAgentStatusNotFound)}
}

func appCollabStatus(kind agent.AgentMessageStatusKind) string {
	switch kind {
	case agent.AgentMessageStatusPendingInit:
		return string(CollabAgentStatusPendingInit)
	case agent.AgentMessageStatusRunning:
		return string(CollabAgentStatusRunning)
	case agent.AgentMessageStatusInterrupted:
		return string(CollabAgentStatusInterrupted)
	case agent.AgentMessageStatusCompleted:
		return string(CollabAgentStatusCompleted)
	case agent.AgentMessageStatusErrored:
		return string(CollabAgentStatusErrored)
	case agent.AgentMessageStatusShutdown:
		return string(CollabAgentStatusShutdown)
	default:
		return string(CollabAgentStatusNotFound)
	}
}

// appCollabCloseStatusFails mirrors Rust's collab_tool_call_status for
// close_agent: the completed item is failed when the pre-close snapshot is
// NotFound or Errored, even though the tool call itself succeeded.
func appCollabCloseStatusFails(output *tool.Output) bool {
	result := appCollabResultMap(output)
	if result == nil {
		return false
	}
	previous, ok := result["previous_status"]
	if !ok {
		return false
	}
	state := appCollabAgentStateFromAny(previous)
	switch state["status"] {
	case string(CollabAgentStatusNotFound), string(CollabAgentStatusErrored):
		return true
	default:
		return false
	}
}

func appSubAgentActivityFromExecution(execution *turn.ToolExecutionResult) (map[string]any, bool) {
	if execution == nil || execution.Output == nil || execution.Output.Data == nil {
		return nil, false
	}
	raw, ok := execution.Output.Data["subAgentActivity"].(map[string]any)
	if !ok {
		return nil, false
	}
	kind := strings.TrimSpace(stringFromAny(raw["kind"]))
	if kind == "" {
		return nil, false
	}
	return map[string]any{
		"kind":          kind,
		"agentThreadId": firstNonEmpty(stringFromAny(raw["agent_thread_id"]), stringFromAny(raw["agentThreadId"])),
		"agentPath":     firstNonEmpty(stringFromAny(raw["agent_path"]), stringFromAny(raw["agentPath"])),
		// Rust #51463: the resolved model and reasoning effort are only present
		// for started activities; other kinds and older records report null.
		"model":           stringFromAny(raw["model"]),
		"reasoningEffort": firstNonEmpty(stringFromAny(raw["reasoning_effort"]), stringFromAny(raw["reasoningEffort"])),
	}, true
}

func looksLikeEncryptedCollaborationText(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), "gAAAA")
}

func (r *RuntimeRouter) runtimeUnifiedExecEventSink(threadID string, turnID string) tool.UnifiedExecEventSink {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if r == nil || threadID == "" || turnID == "" {
		return nil
	}
	return func(event tool.UnifiedExecEvent) {
		callID := strings.TrimSpace(event.CallID)
		if callID == "" {
			return
		}
		processID := strconv.Itoa(event.ProcessID)
		switch event.Kind {
		case tool.UnifiedExecEventBegin:
			// Rust's emit_unified_exec_tty_metric: one codex.tool.unified_exec
			// counter per exec_command invocation, tagged by tty.
			if r.services.TurnMetrics != nil {
				r.services.TurnMetrics.Counter(telemetry.ToolCallUnifiedExecMetric, 1, map[string]string{
					"tty": boolTagValue(event.TTY),
				})
			}
			if active := r.activeRuntimeTurnStateSnapshot(threadID, turnID); active != nil && active.RunConfig != nil {
				r.rememberUnifiedExecAnalytics(threadID, turnID, callID, active.ConnectionID, active.RunConfig)
			}
			if r.networkApproval != nil {
				// A unified exec process can outlive this tool call and turn; keep
				// its network-approval execution snapshot until it exits (#44575).
				r.networkApproval.markExecutionPersistent(threadID, turnID, callID)
			}
			startedAt := event.StartedAt
			if startedAt.IsZero() {
				startedAt = time.Now()
			}
			item := unifiedExecThreadItem(event, CommandExecutionInProgress)
			r.attributeCommandExecutionItem(&item)
			// Rust #45445: unified exec captures the invoking model when the
			// command starts, next to the connection it reports the event on.
			r.rememberToolItemModelContext(threadID, turnID, threadItemExternalID(&item), r.modelInvocationContextForTurn(threadID, turnID))
			r.notify(NotificationItemStarted, itemStartedWithStructured(item, threadID, turnID, startedAt.UTC().UnixMilli()))
		case tool.UnifiedExecEventOutputDelta:
			if event.Output == "" {
				return
			}
			r.notify(NotificationCommandExecutionOutputDelta, &CommandExecutionOutputDeltaNotification{
				ThreadID: threadID,
				TurnID:   turnID,
				ItemID:   callID,
				Delta:    event.Output,
			})
		case tool.UnifiedExecEventTerminalInteraction:
			r.notify(NotificationTerminalInteraction, &TerminalInteractionNotification{
				ThreadID:  threadID,
				TurnID:    turnID,
				ItemID:    callID,
				ProcessID: processID,
				Stdin:     event.Input,
			})
		case tool.UnifiedExecEventEnd:
			if r.networkApproval != nil {
				r.networkApproval.finishExecution(threadID, callID, "process exited")
			}
			status := CommandExecutionCompleted
			if event.ExitCode != 0 {
				status = CommandExecutionFailed
			}
			item := unifiedExecThreadItem(event, status)
			r.attributeCommandExecutionItem(&item)
			// Rust publishes ExecCommandEnd to the client-facing event stream
			// before rollout persistence can delay any other work. In particular,
			// the foreground unified-exec collector waits for this sink to return;
			// doing store/rollout I/O first can deadlock a real app-server turn
			// after outputDelta and leave the TUI without item/completed.
			r.notify(NotificationItemCompleted, itemCompletedWithStructured(item, threadID, turnID, 0, time.Now().UTC().UnixMilli()))
			if analytics, ok := r.takeUnifiedExecAnalytics(threadID, turnID, callID); ok {
				r.emitCommandExecutionAnalyticsEvent(context.Background(), analytics.ConnectionID, threadID, turnID, &item, analytics.RunConfig)
			}
			persisted := unifiedExecSessionItem(turnID, item, event)
			r.enqueuePendingUnifiedExecItem(threadID, turnID, persisted)
			// A foreground Code Mode child command is part of the enclosing exec
			// result. Persist its completion before returning from the event sink,
			// because the unified-exec collector releases that outer result as soon
			// as this callback returns. Other commands keep the non-blocking queue.
			if strings.Contains(callID, "-nested-") {
				r.persistPendingUnifiedExecItemsDuringTurn(threadID, turnID)
			}
			// A background process can finish after its originating turn has
			// already drained the pending queue. Persist that late completion on
			// the watcher path; foreground completions remain owned by turn
			// finalization and never block the tool result.
			if r.activeRuntimeTurnStateSnapshot(threadID, turnID) == nil {
				r.persistPendingUnifiedExecItemsAfterTurn(threadID, turnID)
			}
		}
	}
}

func unifiedExecAnalyticsKey(threadID string, turnID string, callID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID) + "\x00" + strings.TrimSpace(callID)
}

func (r *RuntimeRouter) rememberUnifiedExecAnalytics(threadID string, turnID string, callID string, connectionID string, runConfig *appTurnRunConfig) {
	if r == nil || runConfig == nil {
		return
	}
	r.registerAnalyticsTurn(threadID, turnID)
	r.unifiedExecAnalyticsMu.Lock()
	defer r.unifiedExecAnalyticsMu.Unlock()
	if r.unifiedExecAnalytics == nil {
		r.unifiedExecAnalytics = map[string]unifiedExecAnalyticsContext{}
	}
	r.unifiedExecAnalytics[unifiedExecAnalyticsKey(threadID, turnID, callID)] = unifiedExecAnalyticsContext{
		ConnectionID: normalizeConnectionID(connectionID),
		RunConfig:    runConfig,
	}
}

func (r *RuntimeRouter) takeUnifiedExecAnalytics(threadID string, turnID string, callID string) (unifiedExecAnalyticsContext, bool) {
	if r == nil {
		return unifiedExecAnalyticsContext{}, false
	}
	r.unifiedExecAnalyticsMu.Lock()
	defer r.unifiedExecAnalyticsMu.Unlock()
	key := unifiedExecAnalyticsKey(threadID, turnID, callID)
	analytics, ok := r.unifiedExecAnalytics[key]
	delete(r.unifiedExecAnalytics, key)
	return analytics, ok
}

// modelInvocationContext is the model attribution carried from a tool item's
// start to its analytics event (Rust #45445's ModelInvocationContext).
type modelInvocationContext struct {
	ModelSlug       string
	ReasoningEffort string
}

func (m modelInvocationContext) isZero() bool {
	return m.ModelSlug == "" && m.ReasoningEffort == ""
}

func toolItemModelContextKey(threadID string, turnID string, itemID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID) + "\x00" + strings.TrimSpace(itemID)
}

// rememberToolItemModelContext records the resolved step settings that invoked a
// tool item. The first context wins: Rust keeps the original context when a
// repeated start notification arrives, so a model switch mid-execution cannot
// retarget the event.
func (r *RuntimeRouter) rememberToolItemModelContext(threadID string, turnID string, itemID string, context modelInvocationContext) {
	if r == nil || context.isZero() {
		return
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return
	}
	r.registerAnalyticsTurn(threadID, turnID)
	r.toolItemModelContextsMu.Lock()
	defer r.toolItemModelContextsMu.Unlock()
	if r.toolItemModelContexts == nil {
		r.toolItemModelContexts = map[string]modelInvocationContext{}
	}
	key := toolItemModelContextKey(threadID, turnID, itemID)
	if existing, present := r.toolItemModelContexts[key]; present && !existing.isZero() {
		return
	}
	r.toolItemModelContexts[key] = context
}

func (r *RuntimeRouter) takeToolItemModelContext(threadID string, turnID string, itemID string) (modelInvocationContext, bool) {
	if r == nil {
		return modelInvocationContext{}, false
	}
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return modelInvocationContext{}, false
	}
	r.toolItemModelContextsMu.Lock()
	defer r.toolItemModelContextsMu.Unlock()
	key := toolItemModelContextKey(threadID, turnID, itemID)
	context, ok := r.toolItemModelContexts[key]
	delete(r.toolItemModelContexts, key)
	return context, ok
}

// modelInvocationContextForTurn reports the resolved step settings of the turn
// the tool call belongs to, which is what Rust captures as the invoking model.
func (r *RuntimeRouter) modelInvocationContextForTurn(threadID string, turnID string) modelInvocationContext {
	if r == nil {
		return modelInvocationContext{}
	}
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil || active.RunConfig == nil {
		return modelInvocationContext{}
	}
	return r.modelInvocationContextForRunConfig(active.RunConfig)
}

// modelInvocationContextForRunConfig resolves the analytics model labels for a
// step's run config. Rust's StepContext::model_context reports
// effective_reasoning_effort(), which falls back to the model's default
// reasoning level when the step did not select one (Rust #45445).
func (r *RuntimeRouter) modelInvocationContextForRunConfig(runConfig *appTurnRunConfig) modelInvocationContext {
	if runConfig == nil {
		return modelInvocationContext{}
	}
	context := modelInvocationContext{
		ModelSlug:       strings.TrimSpace(runConfig.Model),
		ReasoningEffort: strings.TrimSpace(runConfig.ReasoningEffort),
	}
	if context.ReasoningEffort != "" || context.ModelSlug == "" || r == nil {
		return context
	}
	if info := r.modelInfoForRuntimeWithConfig(context.ModelSlug, runConfig.Config); info != nil {
		context.ReasoningEffort = strings.TrimSpace(info.DefaultReasoningLevel)
	}
	return context
}

func unifiedExecSessionItem(turnID string, item ThreadItem, event tool.UnifiedExecEvent) session.Item {
	createdAt := time.Time{}
	if !event.StartedAt.IsZero() {
		createdAt = event.StartedAt.Add(event.Duration).UTC()
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	data := cloneAnyMap(item.Data)
	data["unified_exec_evented"] = true
	return session.Item{
		ID:        item.ID,
		Type:      "commandExecution",
		CallID:    item.ID,
		Text:      event.Output,
		CreatedAt: createdAt,
		Data:      data,
		Metadata:  appTurnMetadata(turnID, map[string]any{"source": string(CommandExecutionSourceUnifiedExecStartup)}),
	}
}

func pendingUnifiedExecItemsKey(threadID string, turnID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID)
}

func (r *RuntimeRouter) enqueuePendingUnifiedExecItem(threadID string, turnID string, item session.Item) {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" || strings.TrimSpace(item.ID) == "" {
		return
	}
	key := pendingUnifiedExecItemsKey(threadID, turnID)
	r.unifiedExecPendingMu.Lock()
	defer r.unifiedExecPendingMu.Unlock()
	if r.unifiedExecPending == nil {
		r.unifiedExecPending = map[string][]session.Item{}
	}
	pending := r.unifiedExecPending[key]
	for index := range pending {
		if pending[index].ID == item.ID {
			pending[index] = cloneRuntimeSessionItem(item)
			r.unifiedExecPending[key] = pending
			return
		}
	}
	r.unifiedExecPending[key] = append(pending, cloneRuntimeSessionItem(item))
}

func (r *RuntimeRouter) drainPendingUnifiedExecItems(threadID string, turnID string) []session.Item {
	if r == nil {
		return nil
	}
	key := pendingUnifiedExecItemsKey(threadID, turnID)
	r.unifiedExecPendingMu.Lock()
	pending := cloneRuntimeSessionItems(r.unifiedExecPending[key])
	delete(r.unifiedExecPending, key)
	r.unifiedExecPendingMu.Unlock()
	return pending
}

// interleavePendingUnifiedExecItems places a Code Mode child command between
// its enclosing custom tool call and output, matching Rust's recorder order.
// Commands without an enclosing output stay at the batch boundary where the
// caller drained them (for example, a background completion).
func interleavePendingUnifiedExecItems(items []session.Item, pending []session.Item) []session.Item {
	if len(pending) == 0 {
		return items
	}
	remaining := append([]session.Item(nil), pending...)
	combined := make([]session.Item, 0, len(items)+len(pending))
	for i := range items {
		if runtimeSessionItemIsToolOutput(&items[i]) && strings.TrimSpace(items[i].CallID) != "" {
			outerCallID := strings.TrimSpace(items[i].CallID)
			kept := remaining[:0]
			for j := range remaining {
				if pendingUnifiedExecOuterCallID(&remaining[j]) == outerCallID {
					combined = append(combined, remaining[j])
					continue
				}
				kept = append(kept, remaining[j])
			}
			remaining = kept
		}
		combined = append(combined, items[i])
	}
	return append(combined, remaining...)
}

func pendingUnifiedExecOuterCallID(item *session.Item) string {
	if item == nil {
		return ""
	}
	if item.Metadata != nil {
		if value := strings.TrimSpace(stringFromAny(item.Metadata["outerCallId"])); value != "" {
			return value
		}
		if value := strings.TrimSpace(stringFromAny(item.Metadata["outer_call_id"])); value != "" {
			return value
		}
	}
	callID := strings.TrimSpace(item.CallID)
	if index := strings.LastIndex(callID, "-nested-"); index > 0 {
		return callID[:index]
	}
	id := strings.TrimSpace(item.ID)
	if index := strings.LastIndex(id, "-nested-"); index > 0 {
		return id[:index]
	}
	return ""
}

func runtimeSessionItemIsToolOutput(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) persistPendingUnifiedExecItemsAfterTurn(threadID string, turnID string) {
	if r == nil || !r.hasRuntimeThreadStore() {
		r.clearPendingUnifiedExecItems(threadID, turnID)
		return
	}
	r.unifiedExecPersistMu.Lock()
	defer r.unifiedExecPersistMu.Unlock()
	items := r.drainPendingUnifiedExecItems(threadID, turnID)
	if len(items) == 0 {
		return
	}
	if _, err := r.runtimeAppendItems(session.ThreadID(threadID), items); err != nil {
		return
	}
	createdAt := items[0].CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if rolloutErr := r.appendRuntimeRollout(threadID, items, createdAt); rolloutErr != nil {
		slog.Warn("failed to persist pending unified exec items to rollout", "thread_id", threadID, "turn_id", turnID, "item_count", len(items), "error", rolloutErr)
	}
}

func (r *RuntimeRouter) persistPendingUnifiedExecItemsDuringTurn(threadID string, turnID string) {
	if r == nil || !r.hasRuntimeThreadStore() {
		return
	}
	r.unifiedExecPersistMu.Lock()
	defer r.unifiedExecPersistMu.Unlock()
	items := r.drainPendingUnifiedExecItems(threadID, turnID)
	if len(items) == 0 {
		return
	}
	if _, err := r.runtimeAppendItems(session.ThreadID(threadID), items); err != nil {
		for i := range items {
			r.enqueuePendingUnifiedExecItem(threadID, turnID, items[i])
		}
		return
	}
	createdAt := items[0].CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if rolloutErr := r.appendRuntimeRollout(threadID, items, createdAt); rolloutErr != nil {
		slog.Warn("failed to persist pending unified exec items during turn to rollout", "thread_id", threadID, "turn_id", turnID, "item_count", len(items), "error", rolloutErr)
	}
}

func (r *RuntimeRouter) clearPendingUnifiedExecItems(threadID string, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	r.unifiedExecPendingMu.Lock()
	defer r.unifiedExecPendingMu.Unlock()
	if turnID != "" {
		delete(r.unifiedExecPending, pendingUnifiedExecItemsKey(threadID, turnID))
		return
	}
	prefix := threadID + "\x00"
	for key := range r.unifiedExecPending {
		if strings.HasPrefix(key, prefix) {
			delete(r.unifiedExecPending, key)
		}
	}
}

func unifiedExecThreadItem(event tool.UnifiedExecEvent, status CommandExecutionStatus) ThreadItem {
	command := strings.TrimSpace(event.HookCommand)
	if command == "" {
		command = strings.Join(event.Command, " ")
	}
	commandArgs := append([]string(nil), event.Command...)
	if len(commandArgs) == 0 {
		commandArgs = shell.SplitCommandLine(command)
	}
	data := map[string]any{
		"command":        command,
		"cwd":            event.CWD,
		"source":         string(CommandExecutionSourceUnifiedExecStartup),
		"status":         string(status),
		"commandActions": commandExecutionActions(commandArgs, command, event.CWD),
	}
	if event.ProcessID > 0 {
		data["processId"] = strconv.Itoa(event.ProcessID)
		data["process_id"] = event.ProcessID
	}
	if !event.StartedAt.IsZero() {
		data["startedAtMs"] = event.StartedAt.UTC().UnixMilli()
		data["started_at_ms"] = event.StartedAt.UTC().UnixMilli()
	}
	if status != CommandExecutionInProgress {
		completedAt := event.StartedAt.Add(event.Duration)
		if completedAt.IsZero() {
			completedAt = time.Now()
		}
		data["completedAtMs"] = completedAt.UTC().UnixMilli()
		data["completed_at_ms"] = completedAt.UTC().UnixMilli()
		data["aggregatedOutput"] = event.Output
		data["exitCode"] = event.ExitCode
		data["exit_code"] = event.ExitCode
		data["durationMs"] = event.Duration.Milliseconds()
		data["duration_ms"] = event.Duration.Milliseconds()
	}
	return ThreadItem{
		ID:             event.CallID,
		Type:           "commandExecution",
		TurnID:         "",
		CreatedAt:      event.StartedAt.UTC().UnixMilli(),
		Data:           data,
		sandboxBackend: sandboxBackendTag(event.SandboxType),
	}
}

func commandExecutionStartedThreadItem(invocation *tool.Invocation, turnID string, cwd string, startedAt time.Time) (ThreadItem, bool) {
	if invocation == nil || !tool.IsShellCommandToolName(invocation.ToolName) || invocation.Payload.Kind != tool.PayloadFunction {
		return ThreadItem{}, false
	}
	var args struct {
		Cmd     string `json:"cmd"`
		Command string `json:"command"`
		CWD     string `json:"cwd"`
		Workdir string `json:"workdir"`
	}
	if strings.TrimSpace(invocation.Payload.Arguments) != "" {
		if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &args); err != nil {
			return ThreadItem{}, false
		}
	}
	command := strings.TrimSpace(firstNonEmpty(args.Cmd, args.Command))
	if command == "" {
		return ThreadItem{}, false
	}
	itemCWD := firstNonEmpty(args.CWD, args.Workdir, cwd)
	if itemCWD != "" {
		legacy := utils.NewLegacyAppPathString(itemCWD)
		if _, absolute := legacy.InferAbsolutePathConvention(); !absolute {
			if abs, err := filepath.Abs(itemCWD); err == nil {
				itemCWD = abs
			}
		}
	}
	callID := firstNonEmpty(invocation.CallID, "command-"+safeIdentifier(turnID))
	return ThreadItem{
		ID:        callID,
		Type:      "commandExecution",
		TurnID:    turnID,
		CreatedAt: startedAt.UTC().UnixMilli(),
		Data: map[string]any{
			"command":        command,
			"cwd":            itemCWD,
			"source":         string(CommandExecutionSourceAgent),
			"status":         string(CommandExecutionInProgress),
			"commandActions": commandExecutionActions(shell.SplitCommandLine(command), command, itemCWD),
		},
	}, true
}

func commandExecutionActions(commandArgs []string, command string, cwd string) []map[string]any {
	// Rust parity: CommandExecutionPresentation::from_raw projects the
	// display-only parse_command actions (read/listFiles/search/unknown) onto
	// the client shape, resolving read paths against the executor cwd
	// (command_actions_for_path_uri).
	parsed := shell.ParseDisplayCommands(commandArgs)
	actions := make([]map[string]any, 0, len(parsed))
	for _, action := range parsed {
		switch action.Kind {
		case shell.DisplayCommandRead:
			resolved, err := utils.ResolveExecutorPath(cwd, action.Path)
			if err != nil {
				continue
			}
			actions = append(actions, map[string]any{
				"type":    "read",
				"command": action.Cmd,
				"name":    action.Name,
				"path":    resolved.Value,
			})
		case shell.DisplayCommandListFiles:
			actions = append(actions, map[string]any{
				"type":    "listFiles",
				"command": action.Cmd,
				"path":    optionalDisplayActionString(action.Path),
			})
		case shell.DisplayCommandSearch:
			actions = append(actions, map[string]any{
				"type":    "search",
				"command": action.Cmd,
				"query":   optionalDisplayActionString(action.Query),
				"path":    optionalDisplayActionString(action.Path),
			})
		default:
			actions = append(actions, map[string]any{
				"type":    "unknown",
				"command": action.Cmd,
			})
		}
	}
	if len(actions) == 0 {
		return []map[string]any{{"type": "unknown", "command": command}}
	}
	return actions
}

// optionalDisplayActionString keeps Rust's Option<String> distinction for the
// listFiles/search path and search query fields: an absent value is nil (which
// serializes as null), never an empty string.
func optionalDisplayActionString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (r *RuntimeRouter) fileChangeStartedThreadItem(threadID string, invocation *tool.Invocation, turnID string, cwd string, startedAt time.Time) (ThreadItem, bool) {
	if invocation == nil || invocation.ToolName.Key() != tool.DefaultApplyPatchToolName || invocation.Payload.Kind != tool.PayloadCustom {
		return ThreadItem{}, false
	}
	action, err := applypatch.Parse(invocation.Payload.Input)
	if err != nil || action == nil || action.IsEmpty() {
		return ThreadItem{}, false
	}
	environmentCwd := r.patchEnvironmentCWD(threadID, action.EnvironmentID, cwd)
	data := map[string]any{
		"fileChange": true,
		"status":     string(PatchApplyInProgress),
		"changes":    applyPatchActionFileChangeMapsForCWD(action, cwd, environmentCwd),
	}
	if environmentCwd != nil {
		data["environmentCwd"] = environmentCwd
	}
	callID := firstNonEmpty(invocation.CallID, "patch-"+safeIdentifier(turnID))
	return ThreadItem{
		ID:        callID,
		Type:      "fileChange",
		Name:      tool.DefaultApplyPatchToolName,
		TurnID:    turnID,
		CreatedAt: startedAt.UTC().UnixMilli(),
		Data:      data,
	}, true
}

// patchEnvironmentCWD resolves the environment id and working directory a
// patch targets for streamed previews and started items (Rust #69076/#69499
// RegisteredPath from the selected turn environment). An unselected id falls
// back to the turn's only environment, then to the turn cwd.
func (r *RuntimeRouter) patchEnvironmentCWD(threadID string, requestedID string, fallbackCWD string) *utils.RegisteredPath {
	requestedID = strings.TrimSpace(requestedID)
	params := r.activeTurnParams(threadID)
	environments := r.unifiedExecEnvironmentsForTurn(params)
	cwd := func(environment tool.UnifiedExecEnvironment) string {
		return strings.TrimSpace(firstNonEmpty(environment.CWD, turnCWD(params), fallbackCWD, r.services.DefaultCWD))
	}
	if requestedID != "" {
		for _, environment := range environments {
			if strings.TrimSpace(environment.ID) == requestedID {
				return tool.RegisteredPathForEnvironmentCWD(requestedID, cwd(environment))
			}
		}
	}
	if len(environments) == 1 {
		id := strings.TrimSpace(environments[0].ID)
		if id == "" {
			id = localEnvironmentID
		}
		return tool.RegisteredPathForEnvironmentCWD(id, cwd(environments[0]))
	}
	defaultCWD := strings.TrimSpace(firstNonEmpty(turnCWD(params), fallbackCWD, r.services.DefaultCWD))
	return tool.RegisteredPathForEnvironmentCWD(localEnvironmentID, defaultCWD)
}

func turnPlanUpdatedNotification(threadID string, turnID string, execution *turn.ToolExecutionResult) (*TurnPlanUpdatedNotification, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return nil, false
	}
	if execution.Invocation.ToolName.Key() != "update_plan" && execution.Output.ToolName.Key() != "update_plan" {
		return nil, false
	}
	if execution.Output.Data == nil {
		return nil, false
	}
	if marker, ok := execution.Output.Data["planUpdate"].(bool); ok && !marker {
		return nil, false
	}
	plan := turnPlanStepsFromAny(execution.Output.Data["plan"])
	if len(plan) == 0 {
		return nil, false
	}
	return &TurnPlanUpdatedNotification{
		ThreadID:    threadID,
		TurnID:      turnID,
		Explanation: threadItemStringPtrFromAnyMap(execution.Output.Data, "explanation"),
		Plan:        plan,
	}, true
}

func turnPlanStepsFromAny(value any) []TurnPlanStep {
	switch typed := value.(type) {
	case nil:
		return nil
	case []tool.PlanItem:
		out := make([]TurnPlanStep, 0, len(typed))
		for i := range typed {
			if step, ok := turnPlanStepFromPlanItem(&typed[i]); ok {
				out = append(out, step)
			}
		}
		return out
	case []any:
		out := make([]TurnPlanStep, 0, len(typed))
		for _, item := range typed {
			if step, ok := turnPlanStepFromAny(item); ok {
				out = append(out, step)
			}
		}
		return out
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var decoded []map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil
		}
		out := make([]TurnPlanStep, 0, len(decoded))
		for i := range decoded {
			if step, ok := turnPlanStepFromMap(decoded[i]); ok {
				out = append(out, step)
			}
		}
		return out
	}
}

func turnPlanStepFromAny(value any) (TurnPlanStep, bool) {
	switch typed := value.(type) {
	case tool.PlanItem:
		return turnPlanStepFromPlanItem(&typed)
	case map[string]any:
		return turnPlanStepFromMap(typed)
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return TurnPlanStep{}, false
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return TurnPlanStep{}, false
		}
		return turnPlanStepFromMap(decoded)
	}
}

func turnPlanStepFromPlanItem(item *tool.PlanItem) (TurnPlanStep, bool) {
	if item == nil {
		return TurnPlanStep{}, false
	}
	step := strings.TrimSpace(item.Step)
	if step == "" {
		return TurnPlanStep{}, false
	}
	return TurnPlanStep{Step: step, Status: turnPlanStepStatus(item.Status)}, true
}

func turnPlanStepFromMap(item map[string]any) (TurnPlanStep, bool) {
	if item == nil {
		return TurnPlanStep{}, false
	}
	step := strings.TrimSpace(threadItemStringFromAnyMap(item, "step"))
	if step == "" {
		return TurnPlanStep{}, false
	}
	return TurnPlanStep{Step: step, Status: turnPlanStepStatus(threadItemStringFromAnyMap(item, "status"))}, true
}

func turnPlanStepStatus(value any) TurnPlanStepStatus {
	switch strings.TrimSpace(fmt.Sprint(value)) {
	case "pending":
		return TurnPlanStepPending
	case "inProgress", "in_progress":
		return TurnPlanStepInProgress
	case "completed":
		return TurnPlanStepCompleted
	default:
		return TurnPlanStepPending
	}
}

func (r *RuntimeRouter) reserveRuntimeThread(threadID string) error {
	if r == nil {
		return fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
	}
	return r.threads.ReserveTurn(threadID)
}

func (r *RuntimeRouter) registerActiveRuntimeTurn(threadID string, turnID string, cancel context.CancelFunc, startedAtMS int64, params *turn.TurnStartParams) error {
	if r == nil {
		if cancel != nil {
			cancel()
		}
		return fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
	}
	if r.diagnosticsGauges != nil {
		defer r.diagnosticsGauges.track("app.turns.active")()
	}
	if err := r.threads.RegisterTurn(threadID, turnID, cancel, startedAtMS, params); err != nil {
		return err
	}
	r.initializeSamplingInterrupt(threadID, turnID, params)
	return nil
}

func (r *RuntimeRouter) registerTrackedActiveRuntimeTurn(threadID string, turnID string, cancel context.CancelFunc, startedAtMS int64, params *turn.TurnStartParams) error {
	if r == nil {
		if cancel != nil {
			cancel()
		}
		return fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
	}
	if err := r.threads.RegisterTrackedTurn(threadID, turnID, cancel, startedAtMS, params); err != nil {
		return err
	}
	r.initializeSamplingInterrupt(threadID, turnID, params)
	r.refreshTurnDiffDisplayRoots(threadID, turnID)
	return nil
}

// parkRuntimeTurnInitialInput keeps the accepted submission with the registered
// turn while startup work can be suspended. The turn worker and cleanup claim
// this value under the active-turn lock, so exactly one path records it.
func (r *RuntimeRouter) parkRuntimeTurnInitialInput(threadID, turnID string, params *turn.TurnStartParams) bool {
	if r == nil || r.threads == nil || params == nil {
		return false
	}
	parked := false
	r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
		active.PendingInitialInput = cloneTurnStartParams(params)
		parked = true
	})
	return parked
}

// armRuntimeTurnInitialInputPersistence lets cancellation paths that only
// cancel the task (agent-tree suspension) preserve the parked submission after
// the worker exits.
func (r *RuntimeRouter) armRuntimeTurnInitialInputPersistence(ctx context.Context, threadID, turnID string) {
	if r == nil || ctx == nil {
		return
	}
	context.AfterFunc(ctx, func() {
		r.persistPendingRuntimeTurnInput(threadID, turnID)
	})
}

func (r *RuntimeRouter) persistPendingRuntimeTurnInput(threadID, turnID string) bool {
	if r == nil || r.threads == nil {
		return false
	}
	pending, startedAtMS, owns := r.threads.TakePendingInitialInput(threadID, turnID)
	if !owns {
		return false
	}
	createdAt := time.Now().UTC()
	if startedAtMS > 0 {
		createdAt = time.UnixMilli(startedAtMS).UTC()
	}
	return r.persistRuntimeTurnSubmission(threadID, turnID, pending, createdAt)
}

// persistRuntimeTurnInitialInput claims and records the parked submission. A
// false result means cleanup already owns the input or the accepted
// submission contained no durable prompt or context item.
func (r *RuntimeRouter) claimRuntimeTurnInitialInput(threadID, turnID string) (*turn.TurnStartParams, time.Time, bool) {
	if r == nil || r.threads == nil {
		return nil, time.Time{}, false
	}
	pending, startedAtMS, owns := r.threads.TakePendingInitialInput(threadID, turnID)
	if !owns {
		return nil, time.Time{}, false
	}
	createdAt := time.Now().UTC()
	if startedAtMS > 0 {
		createdAt = time.UnixMilli(startedAtMS).UTC()
	}
	return pending, createdAt, true
}

func (r *RuntimeRouter) persistRuntimeTurnInitialInput(threadID, turnID string, fallback *turn.TurnStartParams, createdAt time.Time) bool {
	pending, claimedAt, owns := r.claimRuntimeTurnInitialInput(threadID, turnID)
	if !owns || pending == nil {
		return false
	}
	fallback = pending
	if !claimedAt.IsZero() {
		createdAt = claimedAt
	}
	return r.persistRuntimeTurnSubmission(threadID, turnID, fallback, createdAt)
}

// persistRuntimeTurnInitialPrompt lets normal startup reclaim the parked
// submission without writing its additional context ahead of runConfig's
// session items. Cancellation and abort cleanup use
// persistRuntimeTurnInitialInput instead so a detached startup cannot lose a
// context-only submission.
func (r *RuntimeRouter) persistRuntimeTurnInitialPrompt(threadID, turnID string, fallback *turn.TurnStartParams, createdAt time.Time) bool {
	persisted, _ := r.persistRuntimeTurnInitialPromptWithError(threadID, turnID, fallback, createdAt)
	return persisted
}

// persistRuntimeTurnInitialPromptWithError is the turn-start admission path: a
// claimed submission whose uploaded audio lacks a host transcript is rejected
// instead of being recorded without its Guardian evidence (Rust #65739).
func (r *RuntimeRouter) persistRuntimeTurnInitialPromptWithError(threadID, turnID string, fallback *turn.TurnStartParams, createdAt time.Time) (bool, error) {
	pending, claimedAt, owns := r.claimRuntimeTurnInitialInput(threadID, turnID)
	if !owns || pending == nil {
		return false, nil
	}
	fallback = pending
	if !claimedAt.IsZero() {
		createdAt = claimedAt
	}
	return r.persistRuntimeTurnPromptWithError(threadID, turnID, fallback, createdAt)
}

func (r *RuntimeRouter) persistCapturedRuntimeTurnInput(active *activeRuntimeTurn) bool {
	if r == nil || active == nil || active.PendingInitialInput == nil {
		return false
	}
	createdAt := time.Now().UTC()
	if active.StartedAtMS > 0 {
		createdAt = time.UnixMilli(active.StartedAtMS).UTC()
	}
	return r.persistRuntimeTurnSubmission(active.ThreadID, active.TurnID, active.PendingInitialInput, createdAt)
}

func (r *RuntimeRouter) updateActiveRuntimeTurnAnalytics(threadID string, turnID string, connectionID string, runConfig *appTurnRunConfig) {
	if r == nil {
		return
	}
	r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
		if strings.TrimSpace(connectionID) != "" {
			active.ConnectionID = normalizeConnectionID(connectionID)
		}
		active.RunConfig = runConfig
		if runConfig != nil {
			active.AnalyticsRootTurnID = stringPtrIfNotEmpty(strings.TrimSpace(runConfig.RootTurnID))
			active.AnalyticsRootTurnIDCaptured = true
		} else {
			active.AnalyticsRootTurnID = nil
			active.AnalyticsRootTurnIDCaptured = false
		}
	})
}

func (r *RuntimeRouter) noteAcceptedTurnSteer(threadID string, turnID string) {
	if r == nil {
		return
	}
	r.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) { active.SteerCount++ })
}

func (r *RuntimeRouter) activeRuntimeTurnSteerCount(threadID string, turnID string) int {
	if r == nil {
		return 0
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		return 0
	}
	return active.SteerCount
}

func (r *RuntimeRouter) activeRuntimeTurnIsReview(threadID string, turnID string) bool {
	if r == nil {
		return false
	}
	// Rust #46305: probe the id first so a mismatched interrupt never clones the
	// active turn's params.
	if activeTurnID := r.threads.ActiveTurnID(threadID); activeTurnID == "" || activeTurnID != turnID {
		return false
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID || active.Params == nil {
		return false
	}
	return turnStartReviewRuntime(active.Params)
}

func (r *RuntimeRouter) consumeCompletedRuntimeTurn(threadID string, turnID string) bool {
	if r == nil {
		return false
	}
	if active := r.threads.ActiveTurn(threadID); active != nil && active.TurnID == turnID && active.SamplingInterrupt != nil {
		return true
	}
	if _, ok := r.threads.ConsumeTurn(threadID, turnID, false); !ok {
		return false
	}
	if r.networkApproval != nil {
		r.networkApproval.clearActiveCallsForTurn(threadID, turnID)
	}
	return true
}

func (r *RuntimeRouter) cancelActiveRuntimeTurn(threadID string, turnID string) (*activeRuntimeTurn, bool) {
	if r == nil {
		return nil, false
	}
	active, ok := r.threads.ConsumeTurn(threadID, turnID, true)
	if !ok {
		return nil, false
	}
	if active.Cancel != nil {
		active.Cancel()
	}
	r.completeAbandonedCommandApprovalsForTurn(threadID, turnID)
	r.persistCapturedRuntimeTurnInput(active)
	if r.networkApproval != nil {
		r.networkApproval.cancelPendingForTurn(threadID, turnID)
		r.networkApproval.clearActiveCallsForTurn(threadID, turnID)
	}
	r.clearPendingUnifiedExecItems(threadID, turnID)
	return active, true
}

// interruptRuntimeTurnIfNoPendingInput mirrors Rust's conditional extension
// interruption (#47340): cancel only the named active turn and only when no
// queued input is waiting for it. A stale turn ID or pending input leaves the
// turn running so the caller cannot discard work it did not own.
func (r *RuntimeRouter) interruptRuntimeTurnIfNoPendingInput(threadID string, turnID string) (*activeRuntimeTurn, bool) {
	if r == nil {
		return nil, false
	}
	active := r.activeRuntimeTurnSnapshot(threadID)
	if active == nil || active.ID != strings.TrimSpace(turnID) {
		return nil, false
	}
	mailbox := r.requireSteerMailbox()
	if mailbox != nil && (mailbox.IsTurnFinishing(threadID, turnID) || mailbox.HasPending(threadID, turnID)) {
		return nil, false
	}
	if state := r.threads.ActiveTurn(threadID); automaticWakeReservation(state) {
		// Rust requires a registered task for this conditional interrupt; a
		// wake reservation is not one.
		return nil, false
	}
	// Rust #64680 keeps the interrupted turn's slot occupied through
	// TurnAborted. The turn worker's terminal path releases the marker.
	r.beginInterruptedTurnFinish(threadID, turnID)
	activeTurn, ok := r.cancelActiveRuntimeTurn(threadID, turnID)
	if !ok {
		r.completeInterruptedTurnFinish(threadID, turnID)
	}
	return activeTurn, ok
}

func (r *RuntimeRouter) cancelActiveRuntimeTurnTracked(threadID string, turnID string) (*activeRuntimeTurn, bool) {
	if r == nil {
		return nil, false
	}
	active, ok := r.threads.ConsumeTurnTracked(threadID, turnID, true)
	if !ok {
		return nil, false
	}
	if active.Cancel != nil {
		// Rust #62357: a capture still in flight when its task is cancelled
		// reports a forced teardown.
		if active.Timing != nil {
			active.Timing.InvalidateCriticalPath(turn.CriticalPathReasonForcedTeardown)
		}
		active.Cancel()
	}
	r.completeAbandonedCommandApprovalsForTurn(threadID, turnID)
	r.persistCapturedRuntimeTurnInput(active)
	if r.networkApproval != nil {
		r.networkApproval.cancelPendingForTurn(threadID, turnID)
		r.networkApproval.clearActiveCallsForTurn(threadID, turnID)
	}
	r.clearPendingUnifiedExecItems(threadID, turnID)
	return active, true
}

// beginRuntimeTurnFinish closes input admission for the turn while its final
// batch is recorded and returns the release (Rust #53452: tasks/mod.rs sets
// ActiveTurn.finishing before pending input is drained and drops the guard once
// the final items are recorded). Mail that arrives in this window, including a
// child's completion, is rejected instead of being queued after the final batch
// was drained; a turn reserved but not yet started still accepts input.
func (r *RuntimeRouter) beginRuntimeTurnFinish(threadID string, turnID string) func() {
	if r == nil {
		return func() {}
	}
	mailbox := r.requireSteerMailbox()
	if mailbox == nil {
		return func() {}
	}
	return mailbox.BeginTurnFinish(threadID, turnID)
}

// finishRuntimeTurnOrTakePending mirrors Rust #58877's atomic finish step: it
// closes steer admission and, when input was accepted before admission closed,
// returns that input so the turn keeps sampling. The returned release is
// non-nil only when admission closed.
func (r *RuntimeRouter) finishRuntimeTurnOrTakePending(threadID string, turnID string) (*turn.SteerDrainResult, func()) {
	if r == nil {
		return nil, func() {}
	}
	mailbox := r.requireSteerMailbox()
	if mailbox == nil {
		return nil, func() {}
	}
	pending, taken := mailbox.FinishTurnOrTakePending(threadID, turnID)
	if taken {
		return pending, nil
	}
	return nil, mailbox.BeginTurnFinish(threadID, turnID)
}

// mergeAgentLoopAttempts joins the sampling attempts of one turn after a steer
// resumed it (Rust #58877). The second attempt was seeded with the first
// attempt's input items, so only the responses, usage, and counters accumulate.
func mergeAgentLoopAttempts(first *turn.AgentLoopResult, second *turn.AgentLoopResult) *turn.AgentLoopResult {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	merged := *second
	responses := append([]*model.AgentResponse(nil), first.ModelResponses()...)
	merged.Responses = append(responses, second.ModelResponses()...)
	merged.Usage = addAgentLoopUsage(first.Usage, second.Usage)
	merged.SteerInputItems = append(append([]any(nil), first.SteerInputItems...), second.SteerInputItems...)
	merged.SteerClientUserMessageIDs = append(append([]string(nil), first.SteerClientUserMessageIDs...), second.SteerClientUserMessageIDs...)
	merged.Compactions += first.Compactions
	merged.SamplingFollowUps += first.SamplingFollowUps
	merged.SettledResponses += first.SettledResponses
	if first.SampledThroughSequence != nil && (merged.SampledThroughSequence == nil || *first.SampledThroughSequence > *merged.SampledThroughSequence) {
		value := *first.SampledThroughSequence
		merged.SampledThroughSequence = &value
	}
	merged.Iterations += first.Iterations
	merged.InitialInputCount = first.InitialInputCount
	if merged.SamplingError == nil {
		merged.SamplingError = first.SamplingError
	}
	if merged.Response == nil {
		merged.Response = first.Response
	}
	return &merged
}

func addAgentLoopUsage(left model.AgentUsage, right model.AgentUsage) model.AgentUsage {
	combined := left
	combined.InputTokens += right.InputTokens
	combined.CachedInputTokens += right.CachedInputTokens
	combined.CacheWriteInputTokens += right.CacheWriteInputTokens
	combined.OutputTokens += right.OutputTokens
	combined.ReasoningOutputTokens += right.ReasoningOutputTokens
	combined.TotalTokens = model.AgentUsageTotalTokens(left) + model.AgentUsageTotalTokens(right)
	return combined
}

func (r *RuntimeRouter) clearActiveRuntimeTurn(threadID string, turnID string) {
	if r == nil {
		return
	}
	if _, ok := r.threads.ConsumeTurn(threadID, turnID, true); !ok {
		return
	}
	r.resetLiveMCPResultTracking(threadID, turnID)
	r.clearTurnPermissionGrants(threadID, turnID)
	if r.diagnosticsGauges != nil {
		if v := r.diagnosticsGauges.gauge("app.turns.active"); v.Load() > 0 {
			v.Add(^uint64(0))
		}
	}
	if r.networkApproval != nil {
		r.networkApproval.cancelPendingForTurn(threadID, turnID)
		r.networkApproval.clearActiveCallsForTurn(threadID, turnID)
	}
	r.clearPendingUnifiedExecItems(threadID, turnID)
	r.scheduleThreadIdleUnload(threadID)
}

func (r *RuntimeRouter) ensureActiveDiffTrackerLocked(threadID string, turnID string) *runtimeutil.DiffTracker {
	return r.threads.ensureDiffLocked(threadID, turnID)
}

func (r *RuntimeRouter) activeDiffTracker(threadID string, turnID string) *runtimeutil.DiffTracker {
	if r == nil {
		return nil
	}
	return r.threads.DiffTracker(threadID, turnID)
}

func (r *RuntimeRouter) activeUnifiedDiffSnapshot(threadID string, turnID string) string {
	if r == nil {
		return ""
	}
	return r.threads.DiffSnapshot(threadID, turnID)
}

func (r *RuntimeRouter) clearActiveDiffTracker(threadID string, turnID string) {
	if r == nil {
		return
	}
	r.threads.ClearDiff(threadID, turnID)
	r.clearToolItemReviewSummaries(threadID, turnID)
	r.endMCPToolCallSpansForTurn(threadID, turnID)
}

func (r *RuntimeRouter) hasRuntimeThreadStore() bool {
	return r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil
}

func (r *RuntimeRouter) appendRuntimeRollout(threadID string, items []session.Item, now time.Time) error {
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return rollout.AppendSessionItems(recorder, items, now)
	})
}

func (r *RuntimeRouter) persistRuntimeTurnPrompt(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) bool {
	item, ok := r.runtimeUserPromptSessionItemForPersistence(turnID, params, createdAt)
	if !ok {
		return false
	}
	// Parked submissions and cancellation cleanup have no admission error
	// channel. They still refuse to record a user message whose required
	// uploaded-audio transcript is missing, matching Rust #65739 admission.
	if err := r.captureUserAudioTranscriptsForPrompt(threadID, &item); err != nil {
		return false
	}
	return r.appendRuntimeUserPromptItem(threadID, turnID, item, params, createdAt)
}

// persistRuntimeTurnPromptWithError is the admission path for a user prompt.
// Rust #65739 fails admission when a non-rejected uploaded recording has no
// host transcript, so the prompt is neither recorded nor sampled.
func (r *RuntimeRouter) persistRuntimeTurnPromptWithError(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) (bool, error) {
	item, ok := r.runtimeUserPromptSessionItemForPersistence(turnID, params, createdAt)
	if !ok {
		return false, nil
	}
	if err := r.captureUserAudioTranscriptsForPrompt(threadID, &item); err != nil {
		return false, err
	}
	persisted := r.appendRuntimeUserPromptItem(threadID, turnID, item, params, createdAt)
	return persisted, nil
}

func (r *RuntimeRouter) runtimeUserPromptSessionItemForPersistence(turnID string, params *turn.TurnStartParams, createdAt time.Time) (session.Item, bool) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return session.Item{}, false
	}
	if params != nil && strings.TrimSpace(params.AdmittedUserItemUUID) == "" && r.services.Turns != nil {
		admittedParams := cloneTurnStartParams(params)
		if admitted := userItemUUIDFromTurnStartWithService(params, r.services.Turns); admitted != "" {
			admittedParams.AdmittedUserItemUUID = admitted
			params = admittedParams
		}
	}
	return r.runtimeUserPromptSessionItem(turnID, params, createdAt)
}

// captureUserAudioTranscriptsForPrompt resolves host-provided transcripts for
// the uploaded and inline recordings carried by an admissible user prompt and
// stores them in the prompt's durable harness metadata (Rust #65739
// `capture_user_audio`, Rust #66512 `prepare_input_items`). A mixed prompt that
// the host cannot transcribe keeps its inline recordings but records the
// evidence gap for Guardian.
func (r *RuntimeRouter) captureUserAudioTranscriptsForPrompt(threadID string, item *session.Item) error {
	if r == nil || item == nil {
		return nil
	}
	if r.threads != nil {
		if provider := r.threads.AudioTranscriptProvider(); provider != nil {
			if err := session.CaptureUserAudioTranscripts(item, provider, r.rejectedAudioFileIDs(threadID)); err != nil {
				return err
			}
		}
	}
	transcriber, _ := r.inlineAudioTranscriberForThread(threadID)
	return session.CaptureInlineUserAudioTranscripts(context.Background(), item, transcriber)
}

func (r *RuntimeRouter) appendRuntimeUserPromptItem(threadID string, turnID string, item session.Item, params *turn.TurnStartParams, createdAt time.Time) bool {
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		return false
	}
	// Rust #62271 commits an accepted input through a seal so a retry after an
	// uncertain flush cannot append the same message twice.
	if err := r.sealRealtimeInput(threadID, item); err != nil {
		return false
	}
	threadItem := BuildThreadItem(item)
	r.notify(NotificationItemStarted, itemStartedWithStructured(threadItem, threadID, turnID, createdAt.UTC().UnixMilli()))
	r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, threadID, turnID, createdAt.UTC().UnixMilli(), createdAt.UTC().UnixMilli()))
	r.emitTurnItemCompletedLifecycle(threadID, turnID, threadItem, params.UserInputExtensionData)
	return true
}

// persistRuntimeTurnSubmission records every durable part of an accepted
// submission owned by suspension/abort cleanup. Additional context is written
// first, matching its position ahead of the user prompt in normal turn history.
func (r *RuntimeRouter) persistRuntimeTurnSubmission(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) bool {
	contextPersisted := r.persistRuntimeTurnAdditionalContext(threadID, turnID, params, createdAt)
	promptPersisted := r.persistRuntimeTurnPrompt(threadID, turnID, params, createdAt)
	toolOutputPersisted := r.persistRuntimeTurnToolOutput(threadID, turnID, params, createdAt)
	return contextPersisted || promptPersisted || toolOutputPersisted
}

// persistRuntimeTurnToolOutput records a standalone named function-call output
// as both its model-visible ResponseItem and its display FunctionCallOutput
// TurnItem. Rust records the response item during admission and emits the
// TurnItem pair immediately afterwards (turn_recording.rs).
func (r *RuntimeRouter) persistRuntimeTurnToolOutput(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) bool {
	item, ok := r.standaloneToolOutputSessionItemForPersistence(threadID, turnID, params, createdAt)
	if !ok {
		return false
	}
	return r.appendRuntimeToolOutputItem(threadID, turnID, item, createdAt)
}

func (r *RuntimeRouter) standaloneToolOutputSessionItemForPersistence(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) (session.Item, bool) {
	if r == nil || params == nil || params.ToolOutput == nil || !r.hasRuntimeThreadStore() || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return session.Item{}, false
	}
	resolved := params
	if strings.TrimSpace(params.ToolOutputResponseItemID) == "" && r.services.Turns != nil {
		if id := r.AdmittedToolOutputResponseItemID(params); id != "" {
			clone := cloneTurnStartParams(params)
			clone.ToolOutputResponseItemID = id
			resolved = clone
		}
	}
	return standaloneToolOutputSessionItem(turnID, resolved.ToolOutput, resolved.ToolOutputResponseItemID, r.toolOutputRetainClientOutputs(resolved), createdAt), true
}

func (r *RuntimeRouter) toolOutputRetainClientOutputs(params *turn.TurnStartParams) bool {
	if r == nil {
		return false
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), compact.RetainClientToolOutputsKey)
}

func (r *RuntimeRouter) appendRuntimeToolOutputItem(threadID string, turnID string, item session.Item, createdAt time.Time) bool {
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		return false
	}
	// Rust calls ensure_rollout_materialized after recording the input item so a
	// suspended turn still leaves its durable response_item on disk.
	if err := r.appendRuntimeRollout(threadID, []session.Item{item}, createdAt); err != nil {
		return false
	}
	threadItem := BuildThreadItem(item)
	r.notify(NotificationItemStarted, itemStartedWithStructured(threadItem, threadID, turnID, createdAt.UTC().UnixMilli()))
	r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, threadID, turnID, createdAt.UTC().UnixMilli(), createdAt.UTC().UnixMilli()))
	r.emitTurnItemCompletedLifecycle(threadID, turnID, threadItem, nil)
	return true
}

// persistRuntimeTurnAdditionalContext makes a parked context-only submission
// recoverable when cancellation wins before normal startup appends runConfig's
// session items. The record-ID check also covers the race where appTurnConfig
// already updated the in-memory context store but had not persisted its output.
func (r *RuntimeRouter) persistRuntimeTurnAdditionalContext(threadID string, turnID string, params *turn.TurnStartParams, createdAt time.Time) bool {
	if r == nil || params == nil || params.AdditionalContext == nil || !r.hasRuntimeThreadStore() {
		return false
	}
	cfg, err := r.loadEffectiveConfigForTurn(params)
	if err != nil {
		cfg = nil
	}
	toolOutputs := additionalContextToolOutputsEnabled(cfg)
	r.additionalContextMu.Lock()
	stored := make(map[string]storedAdditionalContext, len(r.additionalContext[threadID]))
	for key, value := range r.additionalContext[threadID] {
		stored[key] = value
	}
	r.additionalContextMu.Unlock()
	if !storedAdditionalContextMatches(params.AdditionalContext, stored, toolOutputs) {
		r.mergeAdditionalContext(threadID, params.AdditionalContext, toolOutputs)
		r.additionalContextMu.Lock()
		stored = make(map[string]storedAdditionalContext, len(r.additionalContext[threadID]))
		for key, value := range r.additionalContext[threadID] {
			stored[key] = value
		}
		r.additionalContextMu.Unlock()
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return false
	}
	existing := make(map[string]struct{}, len(record.Items))
	for _, item := range record.Items {
		if id := strings.TrimSpace(item.ID); id != "" {
			existing[id] = struct{}{}
		}
	}
	outputs := make([]additionalContextToolOutput, 0, len(params.AdditionalContext))
	for _, key := range sortedStoredAdditionalContextKeys(stored) {
		if _, submitted := params.AdditionalContext[key]; !submitted {
			continue
		}
		output, ok := storedAdditionalContextOutput(key, stored[key])
		if !ok {
			continue
		}
		outputs = append(outputs, output)
	}
	items := additionalContextSessionItems(turnID, outputs, createdAt)
	if len(items) == 0 {
		return false
	}
	// Seal each stable context item before updating the thread store. If a
	// flush has an uncertain outcome, a retry recognizes the item ID already
	// present in the rollout and continues without duplicating it.
	for i := range items {
		if err := r.sealRealtimeInput(threadID, items[i]); err != nil {
			return false
		}
	}
	missing := make([]session.Item, 0, len(items))
	for i := range items {
		if _, alreadyPersisted := existing[items[i].ID]; !alreadyPersisted {
			missing = append(missing, items[i])
		}
	}
	if len(missing) == 0 {
		return true
	}
	_, err = r.runtimeAppendItems(session.ThreadID(threadID), missing)
	return err == nil
}

func (r *RuntimeRouter) appendRuntimeTurnStarted(threadID string, turnID string, rootTurnID string, startedAt time.Time) error {
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnStartedWithRoot(rootTurnID, turnID, startedAt)
	})
}

func (r *RuntimeRouter) appendRuntimeTurnStartedWithAttribution(threadID string, turnID string, rootTurnID string, attribution *rollout.TurnAttribution, startedAt time.Time) error {
	return r.appendRuntimeTurnStartedWithDetails(threadID, turnID, rootTurnID, attribution, startedAt, "default", nil)
}

func (r *RuntimeRouter) appendRuntimeTurnStartedWithDetails(threadID string, turnID string, rootTurnID string, attribution *rollout.TurnAttribution, startedAt time.Time, collaborationMode string, modelContextWindow *int64) error {
	mode := strings.TrimSpace(collaborationMode)
	if mode == "" {
		mode = "default"
	}
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnStartedWithDetails(attribution, rootTurnID, turnID, startedAt, rollout.TurnStartedDetails{
			ModelContextWindow:    modelContextWindow,
			CollaborationModeKind: mode,
		})
	})
}

// turnAttributionForParams mirrors Rust #51402 `TurnContext::attribution()`:
// the provenance of a regular turn, persisted on the `turn_started` event
// before startup work can be suspended so recovery can restore the turn's
// trigger, lineage and initiating agent path. An omitted lineage field stays
// absent on the wire rather than becoming an empty string.
func turnAttributionForParams(params *turn.TurnStartParams, turnID string, rootTurnID string) *rollout.TurnAttribution {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	attribution := &rollout.TurnAttribution{TurnID: turnID}
	if params == nil {
		if root := strings.TrimSpace(rootTurnID); root != "" {
			attribution.RootTurnID = &root
		}
		return attribution
	}
	if clientTurnID := strings.TrimSpace(params.ClientTurnID); clientTurnID != "" {
		attribution.ClientTurnID = &clientTurnID
	}
	if trigger := strings.TrimSpace(params.TurnTrigger); trigger != "" {
		attribution.TurnTrigger = &trigger
	}
	if parent := strings.TrimSpace(params.ParentTurnID); parent != "" {
		attribution.ParentTurnID = &parent
	}
	if root := strings.TrimSpace(rootTurnID); root != "" {
		attribution.RootTurnID = &root
	}
	if path := strings.TrimSpace(params.InitiatingAgentPath); path != "" {
		attribution.InitiatingAgentPath = &path
	}
	return attribution
}

// rootTurnIDForTurn mirrors Rust #44611: use the inherited root turn ID when
// available, otherwise the turn's own ID.
func rootTurnIDForTurn(params *turn.TurnStartParams, turnID string) string {
	if params != nil {
		if root := strings.TrimSpace(params.RootTurnID); root != "" {
			return root
		}
	}
	return strings.TrimSpace(turnID)
}

// activeAnalyticsRootTurnID reads the turn's current trusted analytics root.
// The second result distinguishes a turn whose root is explicitly unknown from
// a turn that is no longer active.
func (r *RuntimeRouter) activeAnalyticsRootTurnID(threadID string, turnID string) (*string, bool) {
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil {
		return nil, false
	}
	if active.AnalyticsRootTurnIDCaptured {
		root := ""
		if active.AnalyticsRootTurnID != nil {
			root = strings.TrimSpace(*active.AnalyticsRootTurnID)
		}
		return stringPtrIfNotEmpty(root), true
	}
	if active.RunConfig != nil {
		return stringPtrIfNotEmpty(strings.TrimSpace(active.RunConfig.RootTurnID)), true
	}
	if active.Params != nil {
		return stringPtrIfNotEmpty(rootTurnIDForTurn(active.Params, active.TurnID)), true
	}
	return nil, true
}

// analyticsRootTurnIDForEvent reads the live root when the turn is active and
// otherwise falls back to the root captured by that turn's run configuration.
func (r *RuntimeRouter) analyticsRootTurnIDForEvent(threadID string, turnID string, fallback string) *string {
	if root, ok := r.activeAnalyticsRootTurnID(threadID, turnID); ok {
		return root
	}
	return stringPtrIfNotEmpty(strings.TrimSpace(fallback))
}

func (r *RuntimeRouter) toolEventRootTurnID(threadID string, turnID string, runConfig *appTurnRunConfig) *string {
	fallback := ""
	if runConfig != nil {
		fallback = runConfig.RootTurnID
	}
	return r.analyticsRootTurnIDForEvent(threadID, turnID, fallback)
}

// clientTurnIDForTurnEvent resolves the caller-supplied ID for a terminal
// lifecycle event. The analytics params remain available when an early terminal
// path has already cleared the active-turn slot; the live turn is the fallback
// for ordinary success and interrupt paths.
func (r *RuntimeRouter) clientTurnIDForTurnEvent(threadID string, turnID string, analytics *turnCompletionAnalyticsContext) string {
	if analytics != nil && analytics.Params != nil {
		return strings.TrimSpace(analytics.Params.ClientTurnID)
	}
	if active := r.activeRuntimeTurnStateSnapshot(threadID, turnID); active != nil && active.Params != nil {
		return strings.TrimSpace(active.Params.ClientTurnID)
	}
	return ""
}

// analyticsRootTurnID resolves the effective root turn id for a completion
// notification from a possibly-nil analytics context (Rust #51415).
func analyticsRootTurnID(analytics *turnCompletionAnalyticsContext, turnID string) string {
	if analytics == nil {
		return rootTurnIDForTurn(nil, turnID)
	}
	return rootTurnIDForTurn(analytics.Params, turnID)
}

func (r *RuntimeRouter) appendRuntimeTurnComplete(threadID string, turnID string, rootTurnID string, completedAt time.Time, durationMS int64) error {
	return r.appendRuntimeTurnCompleteWithClientTurnID(threadID, turnID, rootTurnID, r.clientTurnIDForTurnEvent(threadID, turnID, nil), completedAt, durationMS)
}

func (r *RuntimeRouter) appendRuntimeTurnCompleteWithClientTurnID(threadID string, turnID string, rootTurnID string, clientTurnID string, completedAt time.Time, durationMS int64) error {
	return r.appendRuntimeTurnCompleteWithDetails(threadID, turnID, rootTurnID, clientTurnID, nil, nil, nil, completedAt, durationMS)
}

func (r *RuntimeRouter) appendRuntimeTurnCompleteWithDetails(threadID string, turnID string, rootTurnID string, clientTurnID string, lastMessage *string, startedAt *time.Time, ttftMS *int64, completedAt time.Time, durationMS int64) error {
	var startedAtUnix *int64
	if startedAt != nil && !startedAt.IsZero() {
		value := startedAt.UTC().Unix()
		startedAtUnix = &value
	}
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnCompleteWithDetails(rootTurnID, turnID, clientTurnID, lastMessage, nil, completedAt, durationMS, rollout.TurnCompleteDetails{
			StartedAt:          startedAtUnix,
			TimeToFirstTokenMS: ttftMS,
		})
	})
}

func (r *RuntimeRouter) appendRuntimeTurnError(threadID string, message string, now time.Time) error {
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnError(message, now)
	})
}

func (r *RuntimeRouter) appendRuntimeTurnAborted(threadID string, turnID string, rootTurnID string, reason string, completedAt time.Time, durationMS int64) error {
	return r.appendRuntimeTurnAbortedWithError(threadID, turnID, rootTurnID, reason, nil, completedAt, durationMS)
}

func (r *RuntimeRouter) appendRuntimeTurnAbortedWithError(threadID string, turnID string, rootTurnID string, reason string, appErr *TurnError, completedAt time.Time, durationMS int64) error {
	return r.appendRuntimeTurnAbortedWithErrorAndClientTurnID(threadID, turnID, rootTurnID, r.clientTurnIDForTurnEvent(threadID, turnID, nil), reason, appErr, completedAt, durationMS)
}

func (r *RuntimeRouter) appendRuntimeTurnAbortedWithErrorAndClientTurnID(threadID string, turnID string, rootTurnID string, clientTurnID string, reason string, appErr *TurnError, completedAt time.Time, durationMS int64) error {
	var turnError *rollout.TurnAbortedError
	if appErr != nil {
		turnError = &rollout.TurnAbortedError{Message: appErr.Message, CodexErrorInfo: appErr.CodexErrorInfo}
	}
	err := r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnAbortedWithRootAndClientTurnIDAndError(rootTurnID, turnID, clientTurnID, reason, turnError, completedAt, durationMS)
	})
	message := ""
	if appErr != nil {
		message = appErr.Message
	} else {
		message = reason
	}
	r.reportAgentTurnOutcome(AgentTurnOutcome{
		ThreadID:     threadID,
		TurnID:       turnID,
		Status:       CollabAgentStatusInterrupted,
		ErrorMessage: message,
	})
	return err
}

func (r *RuntimeRouter) withRuntimeRollout(threadID string, apply func(*rollout.Recorder) error) error {
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(threadID), false); ok {
		return nil
	}
	open := func() (*rollout.Recorder, error) { return r.openRuntimeRollout(threadID) }
	if handled, err := r.threads.WithRolloutRecorder(session.ThreadID(threadID), open, apply); handled {
		return err
	}
	recorder, err := open()
	if err != nil || recorder == nil {
		return err
	}
	applyErr := apply(recorder)
	closeErr := recorder.Close()
	if applyErr != nil {
		return applyErr
	}
	return closeErr
}

func (r *RuntimeRouter) openRuntimeRollout(threadID string) (*rollout.Recorder, error) {
	// The ThreadRouter owns rollout creation under its session store root.
	// Prefer that home so a test or embedded router whose Config home differs
	// from the store home does not look for the rollout in the wrong tree,
	// create a second file, or fail with Windows' "The file exists".
	codexHome := r.rolloutHome()
	if codexHome == "" {
		return nil, nil
	}
	var record *session.Record
	var readErr error
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		record, readErr = r.services.ThreadRouter.readThreadRecord(session.ThreadID(threadID), true, true)
	}
	path, err := rollout.FindThreadPath(codexHome, threadID, false)
	if err == nil {
		if recorder, replaced, replaceErr := r.replaceRuntimeSeedRollout(record, path); replaceErr != nil || replaced {
			return recorder, replaceErr
		}
		recorder, resumeErr := rollout.Resume(path)
		if resumeErr == nil {
			r.services.ThreadRouter.configureThreadHistoryRecorder(recorder, session.ThreadID(threadID))
		}
		return recorder, resumeErr
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, nil
	}
	if readErr != nil || record == nil || record.Archived {
		return nil, nil
	}
	recordForRollout := record
	if runtimeSeedRolloutMarked(record) {
		recordForRollout = runtimeSeedRolloutRecord(record)
		r.clearRuntimeSeedRolloutMarker(record)
	}
	if err := r.services.ThreadRouter.createThreadRollout(recordForRollout, recordForRollout.CreatedAt); err != nil {
		// Another writer may have materialized the same thread rollout between
		// FindThreadPath and createThreadRollout (the filename is stable per
		// thread). Treat that as success and resume the existing file.
		if existing, findErr := rollout.FindThreadPath(codexHome, threadID, false); findErr == nil {
			path = existing
		} else {
			return nil, err
		}
	}
	if strings.TrimSpace(path) == "" {
		path, err = rollout.FindThreadPath(codexHome, threadID, false)
	}
	if err != nil {
		return nil, nil
	}
	recorder, resumeErr := rollout.Resume(path)
	if resumeErr == nil {
		r.services.ThreadRouter.configureThreadHistoryRecorder(recorder, session.ThreadID(threadID))
	}
	return recorder, resumeErr
}

func (r *RuntimeRouter) replaceRuntimeSeedRollout(record *session.Record, path string) (*rollout.Recorder, bool, error) {
	if r == nil || r.services.ThreadRouter == nil || record == nil || record.Archived || !runtimeSeedRolloutMarked(record) {
		return nil, false, nil
	}
	rolloutRecord, err := rollout.RecordFromPath(path, false)
	if err != nil || !runtimeSeedRolloutMatches(record, rolloutRecord) {
		return nil, false, nil
	}
	recordForRollout := runtimeSeedRolloutRecord(record)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, true, err
	}
	recorder, err := r.services.ThreadRouter.newThreadRolloutRecorder(recordForRollout, recordForRollout.CreatedAt)
	if err != nil {
		return nil, true, err
	}
	r.clearRuntimeSeedRolloutMarker(record)
	return recorder, true, nil
}

func runtimeSeedRolloutMarked(record *session.Record) bool {
	return record != nil && boolFromMap(record.Metadata.Extra, runtimeSeedRolloutExtraKey)
}

func runtimeSeedRolloutRecord(record *session.Record) *session.Record {
	clone := cloneRuntimeSessionRecord(record)
	if clone == nil {
		return nil
	}
	clone.Items = nil
	clone.Metadata.RolloutTurns = nil
	clone.Metadata.Extra = ensureRecordExtra(clone.Metadata.Extra)
	delete(clone.Metadata.Extra, runtimeSeedRolloutExtraKey)
	return clone
}

func runtimeSeedRolloutMatches(record *session.Record, rolloutRecord *session.Record) bool {
	if record == nil || rolloutRecord == nil || len(record.Items) != 1 || len(rolloutRecord.Items) != 1 || len(rolloutRecord.Metadata.RolloutTurns) != 0 {
		return false
	}
	seed := &record.Items[0]
	item := &rolloutRecord.Items[0]
	return seed.ID == item.ID &&
		seed.Role == item.Role &&
		seed.Text == item.Text &&
		runtimeSessionItemTurnID(seed, 0) == runtimeSessionItemTurnID(item, 0)
}

func (r *RuntimeRouter) clearRuntimeSeedRolloutMarker(record *session.Record) {
	if r == nil || record == nil || !runtimeSeedRolloutMarked(record) {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	delete(record.Metadata.Extra, runtimeSeedRolloutExtraKey)
	_ = r.runtimeSaveThreadRecord(record)
}

func (r *RuntimeRouter) appendRuntimeCompacted(threadID string, turnID string, message string, replacement []session.Item, now time.Time) error {
	return r.appendRuntimeCompactedWithResponse(threadID, turnID, message, replacement, "", now)
}

func (r *RuntimeRouter) appendRuntimeCompactedWithResponse(threadID string, turnID string, message string, replacement []session.Item, compactionResponseID string, now time.Time) error {
	return r.appendRuntimeCompactedWithWindow(threadID, turnID, message, replacement, compactionResponseID, now, r.windowNumberForThread(threadID), r.autoCompactWindowIDsForThread(threadID))
}

func (r *RuntimeRouter) appendRuntimeCompactedWithWindow(threadID string, turnID string, message string, replacement []session.Item, compactionResponseID string, now time.Time, windowNumber uint64, windowIDs autoCompactWindowIDs) error {
	items := make([]rollout.Item, 0, len(replacement))
	for i := range replacement {
		item := rollout.ItemFromSessionItem(&replacement[i])
		if item == nil {
			continue
		}
		items = append(items, *item)
	}
	// Rust persists the retained snapshot with every compaction checkpoint, so a
	// resumed thread can still show its original instructions even though the
	// model's history was compacted.
	retained := r.retainedContextForThread(threadID)
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		resume := checkpointResumeMetadata(recorder.Path(), threadID, turnID)
		var latest *rollout.TokenUsageRecord
		if lines, _, loadErr := rollout.Load(recorder.Path()); loadErr == nil {
			latest = rollout.LatestTokenUsageRecord(lines)
		}
		guardianHistory := r.guardianHistoryCheckpointForThread(threadID, now)
		var resourceOrigins json.RawMessage
		if mcpService := r.mcpServiceForThread(threadID, nil); mcpService != nil {
			if checkpoint := mcpService.ResourceOriginCheckpointForThread(threadID); checkpoint != nil {
				if encoded, encodeErr := mcp.MarshalResourceOriginCheckpoint(checkpoint); encodeErr == nil {
					resourceOrigins = encoded
				}
			}
		}
		return recorder.AppendCompactedWithCheckpointAndOrigins(message, items, retained, resume, uint64PtrAppserver(windowNumber), compactionResponseID, latest, guardianHistory, resourceOrigins, now, windowIDs.First, windowIDs.Previous, windowIDs.Current)
	})
}

// appendRuntimeCompactionBaseline writes the full world-state and turn-context
// baselines that belong to the replacement history. Rust persists both after
// the Compacted item so a cold resume restores the exact context the new window
// was built from (#51117).
// markWorldStateBaselineEmitted records on the thread that a full world_state
// baseline has been persisted in this context window. Rust writes the baseline
// only on the first turn of a window (and when compaction rebuilds one), not on
// every subsequent turn.
func (r *RuntimeRouter) markWorldStateBaselineEmitted(record *session.Record) {
	if record == nil || r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	extra["world_state_baseline_emitted"] = true
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
		return
	}
	if _, err := r.runtimeUpdateThreadMetadata(record.ID, &session.MetadataPatch{Extra: extra}, true); err != nil {
		slog.Warn("failed to mark world-state baseline emitted", "thread_id", record.ID, "error", err)
	}
}

func (r *RuntimeRouter) appendRuntimeWorldStateBaseline(threadID string, state json.RawMessage, now time.Time) error {
	if len(state) == 0 || !json.Valid(state) {
		state = json.RawMessage(`{}`)
	}
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendWorldState(state, now)
	})
}

func (r *RuntimeRouter) appendRuntimeCompactionBaseline(threadID string, worldState json.RawMessage, turnContext rollout.TurnContextRecord, payload json.RawMessage, now time.Time) error {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	if len(payload) > 0 {
		r.setRuntimeTurnContext(threadID, payload)
	}
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		if err := recorder.AppendWorldState(worldState, now); err != nil {
			return err
		}
		return recorder.AppendTurnContext(turnContext, now)
	})
}

// checkpointResumeMetadata builds the Rust #51402 resume metadata a compaction
// checkpoint carries: the turn identity the checkpoint was written under plus
// the attribution of the thread's newest surviving regular turn.
//
// Rust keeps that attribution in session state (`SessionState::turn_attribution`)
// and restores it on a cold resume through the checkpoint, because recovery only
// replays the suffix after the newest compaction - the `turn_started` records
// that preceded it are not scanned. Go has no session-state field for it, so it
// derives the same value with the very reconstruction a resume uses
// (`rollout.ReconstructTurnAttribution`), which keeps the checkpoint and the
// reader in agreement. An unknown attribution stays absent rather than becoming
// an empty object.
func checkpointResumeMetadata(rolloutPath string, threadID string, turnID string) *rollout.CompactionResumeMetadata {
	resume := &rollout.CompactionResumeMetadata{}
	if id := strings.TrimSpace(turnID); id != "" {
		resume.LastStartedTurnID = &id
	}
	lines := checkpointRolloutLines(rolloutPath)
	resume.TurnAttribution = rollout.ReconstructTurnAttribution(lines)
	resume.ObservationClockFloorMS = rollout.ObservationClockFloor(lines)
	// Rust #57553: the checkpoint carries the producing thread's persisted
	// dynamic-tool catalog so compaction never drops a replacement or a clear.
	if id := strings.TrimSpace(threadID); id != "" {
		tools, _ := rollout.LatestDynamicTools(lines)
		if tools == nil {
			tools = []json.RawMessage{}
		}
		resume.DynamicTools = &rollout.DynamicToolsSnapshot{ThreadID: id, Tools: tools}
	}
	return resume
}

func checkpointRolloutLines(rolloutPath string) []rollout.Line {
	rolloutPath = strings.TrimSpace(rolloutPath)
	if rolloutPath == "" {
		return nil
	}
	lines, _, err := rollout.Load(rolloutPath)
	if err != nil {
		return nil
	}
	return lines
}

// checkpointTurnAttribution reconstructs the provenance of the newest surviving
// regular turn from the thread's rollout, or nil when the rollout carries none.
func checkpointTurnAttribution(rolloutPath string) *rollout.TurnAttribution {
	lines := checkpointRolloutLines(rolloutPath)
	if len(lines) == 0 {
		return nil
	}
	return rollout.ReconstructTurnAttribution(lines)
}

// rolloutHome resolves the directory that owns thread rollouts. When the
// RuntimeRouter is backed by a ThreadRouter, route every rollout lookup and
// append through the same session store root the ThreadRouter writes with.
func (r *RuntimeRouter) rolloutHome() string {
	if r == nil {
		return ""
	}
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		if home := strings.TrimSpace(codexHomeFromSessionStore(r.services.ThreadRouter.store)); home != "" {
			return home
		}
	}
	return r.codexHomeForRollout()
}

func (r *RuntimeRouter) codexHomeForRollout() string {
	if r == nil {
		return ""
	}
	if r.services.Config != nil {
		if home := strings.TrimSpace(r.services.Config.CodexHome()); home != "" {
			return home
		}
	}
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		return codexHomeFromSessionStore(r.services.ThreadRouter.store)
	}
	return strings.TrimSpace(r.services.DefaultCWD)
}

func stringPtrValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func stringPointerIfNotEmpty(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

type turnCompletionAnalyticsContext struct {
	ConnectionID string
	Params       *turn.TurnStartParams
	RunConfig    *appTurnRunConfig
	Result       *turn.AgentLoopResult
	// Timing reports capture coverage for a turn that failed before its
	// profile was frozen (Rust #57201 reports incomplete, never disabled).
	Timing                               *turn.TimingState
	SteerCount                           int
	UsedDictation                        *bool
	TurnError                            CodexErrorInfo
	CodexErrorKind                       *string
	CodexErrorSubreason                  *string
	CodexErrorHTTPStatusCode             *uint16
	UsageLimitWindowMinutes              *uint16
	ExplicitClientInterruptRequestedAtMS *uint64
}

func analyticsContextFromActiveRuntimeTurn(active *activeRuntimeTurn) *turnCompletionAnalyticsContext {
	if active == nil || active.Params == nil || active.RunConfig == nil {
		return nil
	}
	return &turnCompletionAnalyticsContext{
		ConnectionID:  active.ConnectionID,
		Params:        cloneTurnStartParams(active.Params),
		RunConfig:     active.RunConfig,
		Timing:        active.Timing,
		SteerCount:    active.SteerCount,
		UsedDictation: active.Dictation.analyticsValue(),
	}
}

func (r *RuntimeRouter) noteAcceptedTurnDictation(threadID string, turnID string, used *bool) {
	if r == nil {
		return
	}
	r.threads.UpdateTurn(strings.TrimSpace(threadID), strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
		if active != nil {
			active.Dictation = mergeTurnDictation(active.Dictation, used)
		}
	})
}

func (r *RuntimeRouter) activeRuntimeTurnUsedDictation(threadID string, turnID string) *bool {
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil {
		return nil
	}
	return active.Dictation.analyticsValue()
}

func (r *RuntimeRouter) finishTurnWithError(threadID string, turnID string, startedAtMS int64, err error) {
	r.finishTurnWithErrorAnalytics(threadID, turnID, startedAtMS, err, nil)
}

func (r *RuntimeRouter) finishTurnWithErrorAnalytics(threadID string, turnID string, startedAtMS int64, err error, analytics *turnCompletionAnalyticsContext) {
	if r == nil {
		return
	}
	if err == nil {
		err = fmt.Errorf("turn failed")
	}
	now := time.Now().UTC()
	completedAt := now.Unix()
	durationMS := now.UnixMilli() - startedAtMS
	errorFields := turnAnalyticsErrorFieldsFromError(err)
	// Rust #43581: a misalignment failure also retires the voice handoffs still
	// queued for this thread, so a late handoff cannot start another turn.
	if isMisalignmentPolicyError(err) {
		r.retireVoiceHandoffsForMisalignment(threadID)
	}
	// Rust #66969: a terminal 429 ends the turn with the retry-limit error
	// alone, so the message carries retry guidance. The guidance is part of
	// the message because it is replayed from history on resume.
	message := terminalTurnErrorMessage(err)
	appErr := &TurnError{Message: message, CodexErrorInfo: errorFields.TurnError, Misalignment: misalignmentDetailsFromError(err)}
	// Rust #61581: an exhausted rollout budget records a neutral interruption
	// marker before the terminal event, so a later turn knows the stop was
	// automatic rather than a user interrupt.
	if errors.Is(err, ErrSessionBudgetExceeded) {
		r.recordAutomaticRolloutStopMarker(threadID, turnID, now)
	}
	if analytics != nil {
		analytics.TurnError = errorFields.TurnError
		analytics.CodexErrorKind = errorFields.CodexErrorKind
		analytics.CodexErrorSubreason = errorFields.Subreason
		analytics.CodexErrorHTTPStatusCode = errorFields.HTTPStatusCode
		analytics.UsageLimitWindowMinutes = errorFields.UsageLimitWindowMinutes
	}
	_ = r.appendRuntimeTurnError(threadID, message, now)
	tokenDelta := int64(0)
	if analytics != nil && analytics.Result != nil {
		tokenDelta = model.AgentUsageTotalTokens(analytics.Result.Usage)
	}
	r.finishStateThreadGoalTurn(threadID, turnID, now, tokenDelta, errorFields.TurnError)
	var startedAtPtr *time.Time
	if startedAtMS > 0 {
		value := time.UnixMilli(startedAtMS).UTC()
		startedAtPtr = &value
	}
	var ttftPtr *int64
	if analytics != nil && analytics.Timing != nil {
		if ttft, ok := analytics.Timing.TimeToFirstToken(); ok && ttft > 0 {
			value := ttft.Milliseconds()
			ttftPtr = &value
		}
	}
	_ = r.appendRuntimeTurnCompleteWithDetails(threadID, turnID, analyticsRootTurnID(analytics, turnID), r.clientTurnIDForTurnEvent(threadID, turnID, analytics), nil, startedAtPtr, ttftPtr, now, durationMS)
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.completeTurnRecord(threadID, turnID, TurnStatusFailed)
	r.emitTurnE2EDurationMetric(r.services.TurnMetrics, durationMS)
	r.notify(NotificationError, &ErrorNotification{
		Error:     *appErr,
		WillRetry: false,
		ThreadID:  threadID,
		TurnID:    turnID,
	})
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteSystemErrorForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{
		ThreadID: threadID,
		Turn:     completedTurnNotificationTurn(turnID, analyticsRootTurnID(analytics, turnID), TurnStatusFailed, appErr, turnStartedAtSeconds(startedAtMS), &completedAt, &durationMS),
	})
	r.maybeDispatchNextQueuedSubmission(threadID)
	r.deliverRuntimeAgentCompletion(threadID, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusErrored, Message: err.Error()})
	r.maybeWakeRootForPendingAgentMessages(threadID)
	r.emitTurnCompletionAnalytics(context.Background(), analytics, turnID, TurnStatusFailed, startedAtMS, now, durationMS)
	r.clearActiveDiffTracker(threadID, turnID)
}

// Turn abort reasons mirror codex_protocol::protocol::TurnAbortReason. The
// reason is persisted on the rollout's `turn_aborted` marker; the app-server
// reports every reason as an interrupted turn completion, exactly like Rust's
// `handle_turn_interrupted`.
const (
	turnAbortReasonInterrupted = "interrupted"
	// Rust `TurnAbortReason::Replaced`: a new task (manual compaction) takes
	// over the thread and the previous turn is superseded.
	turnAbortReasonReplaced = "replaced"
)

func (r *RuntimeRouter) finishTurnInterrupted(threadID string, turnID string, startedAtMS int64) {
	r.finishTurnInterruptedAnalytics(threadID, turnID, startedAtMS, nil, turnAbortReasonInterrupted)
}

func (r *RuntimeRouter) finishTurnInterruptedAnalytics(threadID string, turnID string, startedAtMS int64, analytics *turnCompletionAnalyticsContext, reason string) {
	r.finishTurnInterruptedAnalyticsWithError(threadID, turnID, startedAtMS, analytics, reason, nil, true)
}

// finishTurnInterruptedAnalyticsWithError completes an interrupted turn. A
// conditional interruption (Rust #65341 `InterruptIfNoPendingInput`) passes
// recordInterruptedTurnMarker=false: the turn still emits TurnAborted for
// clients, but no synthetic `<turn_aborted>` message is added to the model
// request that wakes the thread.
func (r *RuntimeRouter) finishTurnInterruptedAnalyticsWithError(threadID string, turnID string, startedAtMS int64, analytics *turnCompletionAnalyticsContext, reason string, appErr *TurnError, recordInterruptedTurnMarker bool) {
	if r == nil {
		return
	}
	// Rust #64368/#64960: the declines that stopped this turn must reach
	// history before TurnAborted is published. The interrupt path claims those
	// proposals before this call, and a claim registers its history write under
	// the same lock the abandonment scan takes, so this wait cannot miss one.
	r.drainCommandApprovalHistoryWrites(threadID, turnID)
	// Rust 509565820f: interrupting a turn stops active code-mode cells when
	// the code_mode_interrupt feature is enabled, keeping the session alive.
	if r.codeModeInterruptEnabledForThread(threadID) {
		if runtime := r.codeModeRuntimeForThread(threadID); runtime != nil {
			runtime.InterruptActiveCells()
		}
	}
	now := time.Now().UTC()
	completedAt := now.Unix()
	durationMS := now.UnixMilli() - startedAtMS
	r.preserveQueuedAgentMessagesOnInterrupt(threadID, turnID, now)
	if recordInterruptedTurnMarker {
		r.persistInterruptedTurnMarker(threadID, turnID, now)
	}
	if strings.EqualFold(strings.TrimSpace(reason), turnAbortReasonInterrupted) {
		if analytics != nil && analytics.Result != nil {
			r.recordGoalResultItems(threadID, turnID, analytics.Params, analytics.Result)
		}
		r.markGoalTurnInterrupted(threadID, turnID)
	}
	r.finishStateThreadGoalTurn(threadID, turnID, now, 0, nil)
	_ = r.appendRuntimeTurnAbortedWithErrorAndClientTurnID(threadID, turnID, analyticsRootTurnID(analytics, turnID), r.clientTurnIDForTurnEvent(threadID, turnID, analytics), firstNonEmpty(strings.TrimSpace(reason), turnAbortReasonInterrupted), appErr, now, durationMS)
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.completeTurnRecord(threadID, turnID, TurnStatusInterrupted)
	r.emitTurnE2EDurationMetric(r.services.TurnMetrics, durationMS)
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnInterruptedForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{
		ThreadID: threadID,
		Turn:     completedTurnNotificationTurn(turnID, analyticsRootTurnID(analytics, turnID), TurnStatusInterrupted, appErr, turnStartedAtSeconds(startedAtMS), &completedAt, &durationMS),
	})
	r.deliverRuntimeAgentCompletion(threadID, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusInterrupted})
	r.maybeWakeRootForPendingAgentMessages(threadID)
	// Rust #64680 re-applies the recorded-mail wake rules once TurnAborted is
	// published, because mail recorded during the interruption found the slot
	// occupied and could not start its turn yet.
	if strings.EqualFold(strings.TrimSpace(reason), turnAbortReasonInterrupted) {
		r.wakeRootForRecordedAgentMail(threadID)
	}
	r.emitTurnCompletionAnalytics(context.Background(), analytics, turnID, TurnStatusInterrupted, startedAtMS, now, durationMS)
	r.clearActiveDiffTracker(threadID, turnID)
}

func (r *RuntimeRouter) finishReviewRuntimeInterrupted(threadID string, turnID string, startedAtMS int64, analytics *turnCompletionAnalyticsContext) {
	if r == nil {
		return
	}
	now := time.Now().UTC()
	items := reviewRuntimeSessionItems(turnID, nil, nil, now)
	if len(items) > 0 {
		if _, err := r.runtimeAppendItems(session.ThreadID(threadID), items); err == nil {
			_ = r.appendRuntimeRollout(threadID, items, time.UnixMilli(startedAtMS).UTC())
			r.notifyReviewRuntimeItems(threadID, turnID, items)
		}
	}
	completedAt := now.Unix()
	durationMS := now.UnixMilli() - startedAtMS
	r.finishStateThreadGoalTurn(threadID, turnID, now, 0, nil)
	_ = r.appendRuntimeTurnAbortedWithErrorAndClientTurnID(threadID, turnID, analyticsRootTurnID(analytics, turnID), r.clientTurnIDForTurnEvent(threadID, turnID, analytics), "interrupted", nil, now, durationMS)
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.completeTurnRecord(threadID, turnID, TurnStatusInterrupted)
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnInterruptedForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{
		ThreadID: threadID,
		Turn:     completedTurnNotificationTurn(turnID, analyticsRootTurnID(analytics, turnID), TurnStatusInterrupted, nil, turnStartedAtSeconds(startedAtMS), &completedAt, &durationMS),
	})
	// Rust #64680 re-applies the ordinary wake rules once TurnAborted is
	// published; mail that arrived during the interruption found the slot
	// occupied and could not start its turn yet.
	r.maybeWakeRootForPendingAgentMessages(threadID)
	r.wakeRootForRecordedAgentMail(threadID)
	r.emitTurnCompletionAnalytics(context.Background(), analytics, turnID, TurnStatusInterrupted, startedAtMS, now, durationMS)
	r.clearActiveDiffTracker(threadID, turnID)
}

// notifyReviewRuntimeFailure reports a failed review turn's error to the
// client before the review-exit lifecycle is emitted (Rust #50804
// `review_overload_preserves_lifecycle_order`: the review sub-session's error
// is forwarded while the review is still entered, so the observable order is
// `enteredReviewMode` -> `error` -> `exitedReviewMode` -> `turn/completed`).
// The review turn still completes as `completed` with the interrupted
// placeholder output, exactly like Rust's `exit_review_mode(None)`.
func (r *RuntimeRouter) notifyReviewRuntimeFailure(threadID string, turnID string, err error) {
	if r == nil || err == nil {
		return
	}
	fields := turnAnalyticsErrorFieldsFromError(err)
	r.notify(NotificationError, &ErrorNotification{
		Error: TurnError{
			Message:        err.Error(),
			CodexErrorInfo: fields.TurnError,
			Misalignment:   misalignmentDetailsFromError(err),
		},
		WillRetry: false,
		ThreadID:  threadID,
		TurnID:    turnID,
	})
}

func (r *RuntimeRouter) finishReviewRuntimeFallbackCompleted(threadID string, turnID string, recordStartedAt int64, startedAtMS int64, analytics *turnCompletionAnalyticsContext) {
	if r == nil {
		return
	}
	now := time.Now().UTC()
	items := reviewRuntimeSessionItems(turnID, nil, nil, now)
	if len(items) > 0 {
		if _, err := r.runtimeAppendItems(session.ThreadID(threadID), items); err == nil {
			_ = r.appendRuntimeRollout(threadID, items, time.UnixMilli(startedAtMS).UTC())
			r.notifyReviewRuntimeItems(threadID, turnID, items)
		}
	}
	completedAt := now.Unix()
	durationMS := now.UnixMilli() - startedAtMS
	r.finishStateThreadGoalTurn(threadID, turnID, now, 0, nil)
	_ = r.appendRuntimeTurnCompleteWithClientTurnID(threadID, turnID, analyticsRootTurnID(analytics, turnID), r.clientTurnIDForTurnEvent(threadID, turnID, analytics), now, durationMS)
	r.requireSteerMailbox().Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	r.completeTurnRecord(threadID, turnID, TurnStatusCompleted)
	completedTurn := completedTurnNotificationTurn(turnID, analyticsRootTurnID(analytics, turnID), TurnStatusCompleted, nil, &recordStartedAt, &completedAt, &durationMS)
	r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnCompletedForTurn(threadID, turnID), threadID, turnID)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{
		ThreadID: threadID,
		Turn:     completedTurn,
	})
	r.emitTurnCompletionAnalytics(context.Background(), analytics, turnID, TurnStatusCompleted, startedAtMS, now, durationMS)
	r.clearActiveDiffTracker(threadID, turnID)
}

func (r *RuntimeRouter) emitTurnCompletionAnalytics(ctx context.Context, analytics *turnCompletionAnalyticsContext, turnID string, status TurnStatus, startedAtMS int64, completedAt time.Time, durationMS int64) {
	if r == nil || analytics == nil || analytics.Params == nil || analytics.RunConfig == nil {
		return
	}
	startedAt := time.UnixMilli(startedAtMS).UTC()
	record := &turn.TurnRecord{ID: turnID}
	r.emitCodexTurnAnalyticsEvent(ctx, analytics.ConnectionID, analytics.Params, record, analytics.RunConfig, analytics.Result, status, startedAt, completedAt, durationMS, analytics.SteerCount, analytics.UsedDictation, analytics.TurnError, analytics.CodexErrorKind, analytics.CodexErrorSubreason, analytics.CodexErrorHTTPStatusCode, analytics.UsageLimitWindowMinutes, analytics.ExplicitClientInterruptRequestedAtMS, analytics.Timing)
}

type turnAnalyticsErrorFields struct {
	TurnError      CodexErrorInfo
	CodexErrorKind *string
	Subreason      *string
	HTTPStatusCode *uint16
	// UsageLimitWindowMinutes is the server-selected window responsible for a
	// usage limit, when known (Rust #48174).
	UsageLimitWindowMinutes *uint16
}

func turnAnalyticsErrorFieldsFromError(err error) turnAnalyticsErrorFields {
	if err == nil {
		return turnAnalyticsErrorFields{}
	}
	// Rust protocol/src/error.rs maps RefreshTokenFailed to
	// CodexErrorInfo::Unauthorized (#57304).
	var refreshFailed *auth.RefreshTokenFailedError
	if errors.As(err, &refreshFailed) {
		return turnAnalyticsErrorFields{TurnError: "unauthorized", CodexErrorKind: stringPtrIfNotEmpty("refresh_token_failed")}
	}
	var apiErr *codexapi.APIError
	if errors.As(err, &apiErr) {
		return turnAnalyticsErrorFieldsFromAPIError(apiErr)
	}
	// Rust #65570: an unexpected provider status keeps the UnexpectedStatus
	// details, so analytics reports its kind, status and subreason.
	var responsesErr *model.ResponsesAPIError
	if errors.As(err, &responsesErr) {
		return turnAnalyticsErrorFieldsFromAPIStatus(responsesErr.StatusCode, responsesErr.ErrorSubreason())
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return turnAnalyticsErrorFields{TurnError: "other", CodexErrorKind: stringPtrIfNotEmpty("timeout")}
	case errors.Is(err, context.Canceled):
		return turnAnalyticsErrorFields{TurnError: "other", CodexErrorKind: stringPtrIfNotEmpty("interrupted")}
	case errors.Is(err, turn.ErrInvalidTurnRequest),
		errors.Is(err, ErrInvalidRequest),
		errors.Is(err, ErrJSONRPCInvalidRequest),
		errors.Is(err, model.ErrInvalidAgentRequest),
		errors.Is(err, session.ErrInvalidThreadID),
		errors.Is(err, tool.ErrToolInvalidCall),
		errors.Is(err, tool.ErrToolNotFound):
		return turnAnalyticsErrorFields{TurnError: "badRequest", CodexErrorKind: stringPtrIfNotEmpty("invalid_request")}
	case errors.Is(err, sandbox.ErrInvalidSandboxRunRequest),
		errors.Is(err, sandbox.ErrInvalidPermissionProfileRequest),
		errors.Is(err, sandbox.ErrInvalidWindowsSandboxRequest):
		return turnAnalyticsErrorFields{TurnError: "sandboxError", CodexErrorKind: stringPtrIfNotEmpty("sandbox")}
	case errors.Is(err, errUnsupportedUploadedAudio):
		// Rust #58430 maps CodexErr::UnsupportedOperation to
		// CodexErrorInfo::BadRequest while the analytics kind keeps the detail name.
		return turnAnalyticsErrorFields{TurnError: "badRequest", CodexErrorKind: stringPtrIfNotEmpty("unsupported_operation")}
	case errors.Is(err, ErrSessionBudgetExceeded):
		return turnAnalyticsErrorFields{TurnError: "sessionBudgetExceeded", CodexErrorKind: stringPtrIfNotEmpty("rollout_budget")}
	case errors.Is(err, model.ErrUsageAccountingFailed):
		// Rust #61580: UsageAccountingFailed falls through to
		// CodexErrorInfo::Other; retrying cannot settle the bill.
		return turnAnalyticsErrorFields{TurnError: "other", CodexErrorKind: stringPtrIfNotEmpty("usage_accounting_failed")}
	default:
		return turnAnalyticsErrorFields{}
	}
}

// isMisalignmentPolicyError reports whether a turn failure is the provider's
// misalignment policy rejection (Rust #43581 retires voice handoffs on it).
func isMisalignmentPolicyError(err error) bool {
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	return apiErr.Details().Kind == codexapi.ErrorMisalignmentPolicyViolation
}

// misalignmentDetailsFromError extracts the optional public misalignment
// explanation and continuation instruction from a misalignment policy
// violation error so live app-server clients can offer a user-confirmed
// continuation (Rust #40952). The details are never written to rollout.
func misalignmentDetailsFromError(err error) *MisalignmentErrorDetails {
	if err == nil {
		return nil
	}
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr.Misalignment == nil {
		return nil
	}
	m := apiErr.Misalignment
	out := &MisalignmentErrorDetails{
		ErrorType:           m.ErrorType,
		DetailedExplanation: m.DetailedExplanation,
		// Rust #51217: the opaque review target rides along with the
		// explanation so clients can ask for target-based continuation.
		ReviewTarget: m.ReviewTarget,
	}
	if m.Steer != nil {
		out.Steer = &MisalignmentSteer{Message: m.Steer.Message}
	}
	return out
}

// turnErrorSubreason mirrors Rust #65356's reducer arm: a provider subreason is
// recorded only when it explains the turn's terminal failure. A successful turn,
// a mismatched terminal error, or an unrelated subreason reports nothing.
func turnErrorSubreason(info CodexErrorInfo, httpStatus *uint16, subreason codexapi.CodexErrorSubreason) *string {
	switch {
	case subreason == "":
		return nil
	case info == "modelNotFound" && subreason == codexapi.SubreasonModelNotInAccessibleCatalog:
	case info == "other" && subreason == codexapi.SubreasonUnsupportedValue:
	case codexErrorInfoKind(info) == "responseTooManyFailedAttempts" &&
		httpStatus != nil && *httpStatus == http.StatusTooManyRequests &&
		subreason == codexapi.SubreasonRouteRateLimitExceeded:
	case codexErrorInfoKind(info) == "httpConnectionFailed" &&
		httpStatus != nil && *httpStatus == http.StatusForbidden &&
		subreason == codexapi.SubreasonRequestAuthorizationDenied:
	default:
		return nil
	}
	return stringPtrIfNotEmpty(string(subreason))
}

// codexErrorInfoKind reports the variant a CodexErrorInfo names. Carrying
// variants serialize as {"kind": {"httpStatusCode": ...}}, so the name is that
// object's single key while the plain variants are their own name.
func codexErrorInfoKind(info CodexErrorInfo) string {
	if name, ok := info.(string); ok {
		return name
	}
	if object, ok := info.(map[string]any); ok && len(object) == 1 {
		for name := range object {
			return name
		}
	}
	return ""
}

func turnAnalyticsErrorFieldsFromAPIError(err *codexapi.APIError) turnAnalyticsErrorFields {
	if err == nil {
		return turnAnalyticsErrorFields{}
	}
	details := err.Details()
	// Rust's `CodexErrorDetails::http_status_code_value` reports the HTTP status
	// only for the retry-limit, unexpected-status, connection-failure,
	// stream-failure and Flex-capacity details; every other kind - usage limits,
	// quota, usage-not-included, context window, policy refusals - reports null,
	// so the analytics event must not carry one either.
	status := analyticsErrorHTTPStatus(details.Kind, uint16PtrFromHTTPStatus(details.Status))
	fields := func(info CodexErrorInfo, kind string) turnAnalyticsErrorFields {
		return turnAnalyticsErrorFields{
			TurnError:      info,
			CodexErrorKind: stringPtrIfNotEmpty(kind),
			Subreason:      turnErrorSubreason(info, status, details.Subreason),
			HTTPStatusCode: status,
		}
	}
	switch details.Kind {
	case codexapi.ErrorContextWindowExceeded:
		return fields("contextWindowExceeded", "context_window_exceeded")
	case codexapi.ErrorQuotaExceeded:
		return fields("usageLimitExceeded", "quota_exceeded")
	case codexapi.ErrorAPIKeySpendLimitExceeded:
		// Rust #62329 exposes each spend-limit scope as its own app-server v2
		// variant while analytics keeps the scoped error kind.
		return fields("apiKeySpendLimitExceeded", "api_key_spend_limit_exceeded")
	case codexapi.ErrorProjectSpendLimitExceeded:
		return fields("projectSpendLimitExceeded", "project_spend_limit_exceeded")
	case codexapi.ErrorOrganizationSpendLimitExceeded:
		return fields("organizationSpendLimitExceeded", "organization_spend_limit_exceeded")
	case codexapi.ErrorGatewaySpendLimitExceeded:
		return fields("gatewaySpendLimitExceeded", "gateway_spend_limit_exceeded")
	case codexapi.ErrorUsageNotIncluded:
		return fields("usageLimitExceeded", "usage_not_included")
	case codexapi.ErrorSessionBudgetExceeded:
		// Rust #59228: the provider's budget stop is the same terminal session
		// budget failure the rollout budget reports.
		return fields("sessionBudgetExceeded", "session_budget_exceeded")
	case codexapi.ErrorRateLimit:
		// Rust #48174: only the usage-limit error carries the window; other
		// error kinds report null.
		out := fields("usageLimitExceeded", "usage_limit_reached")
		out.UsageLimitWindowMinutes = details.UsageLimitWindowMinutes
		return out
	case codexapi.ErrorRateLimitExceeded:
		return fields("rateLimitExceeded", "rate_limit_exceeded")
	case codexapi.ErrorServerOverloaded:
		return fields("serverOverloaded", "server_overloaded")
	case codexapi.ErrorPolicyCapacityUnavailable:
		return fields("policyCapacityUnavailable", "policy_capacity_unavailable")
	case codexapi.ErrorFlexUnavailable:
		// Rust #47967: FlexUnavailable reports the 429 the Flex capacity
		// failure arrived with (CodexErrorDetails::http_status_code_value).
		return fields("flexUnavailable", "flex_unavailable")
	case codexapi.ErrorModelNotFound:
		// Rust #56445: ModelNotFound preserves the provider message and reports
		// the HTTP status when the error arrived with one.
		return fields("modelNotFound", "model_not_found")
	case codexapi.ErrorCyberPolicy:
		return fields("cyberPolicy", "cyber_policy")
	case codexapi.ErrorBioPolicy:
		// Rust #62176 exposes BioPolicy as its own app-server v2 variant.
		return fields("bioPolicy", "bio_policy")
	case codexapi.ErrorMisalignmentPolicyViolation:
		return fields("misalignmentPolicyViolation", "misalignment_policy_violation")
	case codexapi.ErrorInvalidPrompt:
		// Rust #47353 maps InvalidPrompt to the app-server v2 `other` variant
		// while analytics keeps the distinct invalid_prompt error kind.
		return fields("other", "invalid_prompt")
	case codexapi.ErrorInvalidRequest:
		// Rust #65356: to_codex_protocol_error renders
		// CodexErrorDetails::InvalidRequest through its catch-all as
		// CodexErrorInfo::Other - the same variant that accepts the
		// unsupported-value provider subreason.
		return fields("other", "invalid_request")
	case codexapi.ErrorInvalidAudioInput:
		// Rust #58434: an audio validation failure is a non-retryable input
		// error. Rust maps CodexErrorDetails::InvalidAudioInput to
		// CodexErrorInfo::BadRequest while analytics keeps the
		// invalid_audio_input kind and reports no HTTP status.
		return fields("badRequest", "invalid_audio_input")
	case codexapi.ErrorWorkspaceAccessDenied:
		// Rust #60475/#60480: a workspace access denial reports the same
		// HttpConnectionFailed shape as an unexpected status while analytics keeps
		// the dedicated kind.
		return fields(codexErrorInfoWithHTTPStatus("httpConnectionFailed", status), "workspace_access_denied")
	case codexapi.ErrorAccessProgramNotEnabled:
		// Rust #60476: the access-program rejection maps to
		// CodexErrorInfo::HttpConnectionFailed too.
		return fields(codexErrorInfoWithHTTPStatus("httpConnectionFailed", status), "access_program_not_enabled")
	case codexapi.ErrorStrongSessionRequired:
		// Rust #67964: an HTTP stronger-sign-in rejection maps to
		// CodexErrorInfo::HttpConnectionFailed; the statusless streamed form
		// falls through Rust's catch-all to CodexErrorInfo::Other.
		if status == nil {
			return fields("other", "strong_session_required")
		}
		return fields(codexErrorInfoWithHTTPStatus("httpConnectionFailed", status), "strong_session_required")
	case codexapi.ErrorInferenceHookDenied:
		// Rust #60511: a workspace inference-hook denial has its own
		// app-server variant and analytics kind; the provider status is not
		// reported because the core error carries only the message.
		return fields("inferenceHookDenied", "inference_hook_denied")
	case codexapi.ErrorContentPolicyViolation:
		// Rust #60479 maps ContentPolicyViolation to CodexErrorInfo::InvalidPrompt,
		// which the app-server v2 surface renders as `other` while analytics keeps
		// the content-policy kind.
		return fields("other", "content_policy_violation")
	case codexapi.ErrorRetryable:
		return fields(codexErrorInfoWithHTTPStatus("responseTooManyFailedAttempts", status), "retry_limit")
	case codexapi.ErrorTransport:
		return fields(codexErrorInfoWithHTTPStatus("httpConnectionFailed", status), "connection_failed")
	case codexapi.ErrorStream:
		return fields(codexErrorInfoWithHTTPStatus("responseStreamConnectionFailed", status), "response_stream_failed")
	case codexapi.ErrorAPI:
		return turnAnalyticsErrorFieldsFromAPIStatus(details.Status, details.Subreason)
	default:
		return turnAnalyticsErrorFields{}
	}
}

// analyticsErrorHTTPStatus mirrors Rust's `CodexErrorDetails::http_status_code_value`:
// only these error kinds report the HTTP status they arrived with.
func analyticsErrorHTTPStatus(kind codexapi.APIErrorKind, status *uint16) *uint16 {
	switch kind {
	case codexapi.ErrorRetryable, codexapi.ErrorAPI, codexapi.ErrorTransport, codexapi.ErrorStream:
		return status
	case codexapi.ErrorFlexUnavailable:
		if status != nil {
			return status
		}
		tooManyRequests := uint16(http.StatusTooManyRequests)
		return &tooManyRequests
	case codexapi.ErrorModelNotFound:
		// Rust reports the ModelNotFound status only when the error carried one.
		return status
	case codexapi.ErrorWorkspaceAccessDenied, codexapi.ErrorAccessProgramNotEnabled, codexapi.ErrorStrongSessionRequired, codexapi.ErrorContentPolicyViolation:
		// Rust #60475/#60476/#60479: these kinds report the status they arrived
		// with; a statusless streamed rejection reports none.
		return status
	default:
		return nil
	}
}

// turnAnalyticsErrorFieldsFromAPIStatus projects an unexpected provider status
// the way Rust's `CodexErrorDetails::UnexpectedStatus` does: every status renders
// CodexErrorInfo::HttpConnectionFailed with the status it arrived with, keeps
// the `unexpected_status` analytics kind, and only reports a subreason when that
// status explains the terminal failure (Rust #65570).
func turnAnalyticsErrorFieldsFromAPIStatus(status int, subreason codexapi.CodexErrorSubreason) turnAnalyticsErrorFields {
	httpStatus := uint16PtrFromHTTPStatus(status)
	info := codexErrorInfoWithHTTPStatus("httpConnectionFailed", httpStatus)
	return turnAnalyticsErrorFields{
		TurnError:      info,
		CodexErrorKind: stringPtrIfNotEmpty("unexpected_status"),
		Subreason:      turnErrorSubreason(info, httpStatus, subreason),
		HTTPStatusCode: httpStatus,
	}
}

func codexErrorInfoWithHTTPStatus(kind string, status *uint16) CodexErrorInfo {
	value := any(nil)
	if status != nil {
		value = *status
	}
	return map[string]any{kind: map[string]any{"httpStatusCode": value}}
}

func uint16PtrFromHTTPStatus(status int) *uint16 {
	if status <= 0 || status > 65535 {
		return nil
	}
	value := uint16(status)
	return &value
}

func (r *RuntimeRouter) persistInterruptedTurnMarker(threadID string, turnID string, now time.Time) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	item := interruptedTurnMarkerSessionItem(turnID, now)
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		return
	}
	_ = r.appendRuntimeRollout(threadID, []session.Item{item}, now)
}

// recordAutomaticRolloutStopMarker persists Rust's neutral developer marker for
// a turn stopped by the shared rollout budget. `agents.interrupt_message =
// false` disables it exactly like the user-interrupt path.
func (r *RuntimeRouter) recordAutomaticRolloutStopMarker(threadID string, turnID string, now time.Time) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	if !r.agentInterruptMessageEnabled() {
		return
	}
	item := budgetStopTurnMarkerSessionItem(turnID, now)
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		return
	}
	_ = r.appendRuntimeRollout(threadID, []session.Item{item}, now)
}

func budgetStopTurnMarkerSessionItem(turnID string, now time.Time) session.Item {
	const guidance = "The previous turn was interrupted on purpose. Any running unified exec processes may still be running in the background. If any tools/commands were aborted, they may have partially executed."
	text := "<turn_aborted>\n" + guidance + "\n</turn_aborted>"
	return session.Item{
		ID:        "turn-aborted-budget-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      "developer",
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: now,
		Metadata: map[string]any{
			"kind":   "turn_aborted",
			"turnId": turnID,
			"reason": "sessionBudgetExceeded",
		},
	}
}

// agentInterruptMessageEnabled resolves the interrupt-message setting for the
// current thread config. A missing or unreadable config keeps Rust's default.
func (r *RuntimeRouter) agentInterruptMessageEnabled() bool {
	if r == nil || r.services.Config == nil {
		return true
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return true
	}
	return config.NewConfigFromRead(read).AgentInterruptMessageEnabled()
}

func interruptedTurnMarkerSessionItem(turnID string, now time.Time) session.Item {
	const guidance = "The user interrupted the previous turn on purpose. Any running unified exec processes may still be running in the background. If any tools/commands were aborted, they may have partially executed."
	text := "<turn_aborted>\n" + guidance + "\n</turn_aborted>"
	return session.Item{
		ID:        "turn-aborted-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      "user",
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: now,
		Metadata: map[string]any{
			"kind":   "turn_aborted",
			"turnId": turnID,
		},
	}
}

func (r *RuntimeRouter) completeTurnRecord(threadID string, turnID string, status TurnStatus) {
	if r == nil {
		return
	}
	r.internalHost.forgetTurn(turnID)
	if r.services.Turns == nil {
		return
	}
	_ = r.services.Turns.Complete(&turn.TurnCompleteParams{
		ThreadID: threadID,
		TurnID:   turnID,
		Status:   string(status),
	})
}

func (r *RuntimeRouter) emitTurnRuntimeError(threadID string, turnID string, err error) {
	if r == nil || err == nil {
		return
	}
	r.finishTurnWithError(threadID, turnID, time.Now().UTC().UnixMilli(), err)
}

func (r *RuntimeRouter) notifyThreadStatus(notification *ThreadStatusNotification) {
	if r == nil || notification == nil {
		return
	}
	r.notify(NotificationThreadStatusChanged, &ThreadStatusChangedNotification{
		ThreadID: notification.ThreadID,
		Status:   notification.Status,
	})
	if strings.EqualFold(notification.Status.Type, IdleStatus().Type) {
		r.continueThreadGoalIfIdle(notification.ThreadID)
	}
}

func (r *RuntimeRouter) notifyTurnDiffFromSessionItem(threadID string, turnID string, item *session.Item) {
	if r == nil || item == nil || item.Data == nil {
		return
	}
	if !sessionItemHasSuccessfulFileChange(item) {
		return
	}
	changes := runtimeFileChangesFromAny(firstNonNil(item.Data["appliedChanges"], item.Data["applied_changes"]))
	if len(changes) == 0 {
		return
	}
	tracker := r.activeDiffTracker(threadID, turnID)
	if tracker == nil {
		return
	}
	registered := runtimeFileChangeEnvironmentCWD(item)
	environmentID := runtimeFileChangeEnvironmentID(item)
	r.resolveTurnDiffDisplayRootForEnvironment(threadID, tracker, environmentID, turnDiffRegisteredCWD(registered))
	changes = r.absoluteTurnDiffFileChanges(registered, threadID, environmentID, changes)
	hadDiff := tracker.UnifiedDiff() != nil
	tracker.Track(environmentID, changes, true)
	diff := tracker.UnifiedDiff()
	if !hadDiff && diff == nil {
		return
	}
	unifiedDiff := ""
	if diff != nil {
		unifiedDiff = *diff
	}
	r.notify(NotificationTurnDiffUpdated, &TurnDiffUpdatedNotification{
		ThreadID: threadID,
		TurnID:   turnID,
		Diff:     unifiedDiff,
	})
}

// absoluteTurnDiffFileChanges resolves each applied change against the
// environment working directory. Rust's `AppliedPatchChange.path` is an
// absolute `PathUri`, which is what lets the tracker render a repo-relative
// display path from the environment's display root (Rust #69666). The item's
// registered working directory is authoritative; the turn's environment table
// is only a fallback for items recorded without one.
func (r *RuntimeRouter) absoluteTurnDiffFileChanges(registered *utils.RegisteredPath, threadID string, environmentID string, changes []runtimeutil.FileChange) []runtimeutil.FileChange {
	if len(changes) == 0 {
		return changes
	}
	cwd := turnDiffRegisteredCWD(registered)
	if cwd == "" {
		cwd = r.turnDiffEnvironmentCWD(threadID, environmentID)
	}
	if strings.TrimSpace(cwd) == "" {
		return changes
	}
	resolved := make([]runtimeutil.FileChange, len(changes))
	copy(resolved, changes)
	for index := range resolved {
		resolved[index].Path = absoluteTurnDiffPath(cwd, resolved[index].Path)
		if resolved[index].MovePath != nil {
			movePath := absoluteTurnDiffPath(cwd, *resolved[index].MovePath)
			resolved[index].MovePath = &movePath
		}
	}
	return resolved
}

// turnDiffRegisteredCWD returns the native path spelling of a registered
// working directory (Rust `RegisteredPath::path`).
func turnDiffRegisteredCWD(registered *utils.RegisteredPath) string {
	if registered == nil || registered.Path == nil {
		return ""
	}
	return strings.TrimSpace(registered.Path.NativePathString())
}

func absoluteTurnDiffPath(cwd string, path string) string {
	path = strings.TrimSpace(path)
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	joined := filepath.Join(cwd, path)
	if abs, err := filepath.Abs(joined); err == nil {
		return abs
	}
	return filepath.Clean(joined)
}

// turnDiffEnvironmentCWD returns the working directory of one turn environment,
// falling back to the turn cwd for the implicit local environment.
func (r *RuntimeRouter) turnDiffEnvironmentCWD(threadID string, environmentID string) string {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		environmentID = localEnvironmentID
	}
	if roots := r.turnDiffEnvironmentCWDs(threadID); len(roots) > 0 {
		if cwd := strings.TrimSpace(roots[environmentID]); cwd != "" {
			return cwd
		}
		if environmentID == localEnvironmentID {
			if cwd := strings.TrimSpace(roots[""]); cwd != "" {
				return cwd
			}
		}
	}
	if params := r.activeTurnParams(threadID); params != nil {
		return strings.TrimSpace(firstNonEmpty(turnCWD(params), r.services.DefaultCWD))
	}
	return strings.TrimSpace(r.services.DefaultCWD)
}

// turnDiffEnvironmentCWDs mirrors the environment working directories a turn
// resolves, each as a display root candidate (Rust #61820/#69666
// `turn_diff_display_roots`). The tracker keeps the first root it saw per
// environment, so a steer that changes the working directory cannot rewrite an
// already published header.
func (r *RuntimeRouter) turnDiffEnvironmentCWDs(threadID string) map[string]string {
	if r == nil {
		return nil
	}
	params := r.activeTurnParams(threadID)
	if params == nil {
		return nil
	}
	environments := r.unifiedExecEnvironmentsForTurn(params)
	roots := make(map[string]string, len(environments))
	for _, environment := range environments {
		id := strings.TrimSpace(environment.ID)
		root := strings.TrimSpace(firstNonEmpty(environment.CWD, turnCWD(params), r.services.DefaultCWD))
		if id == "" || root == "" {
			continue
		}
		roots[id] = root
	}
	if len(environments) == 0 {
		// Rust's TurnContext always carries the primary local environment, even
		// when the turn selects none, so relative paths still resolve.
		if root := strings.TrimSpace(firstNonEmpty(turnCWD(params), r.services.DefaultCWD)); root != "" {
			roots[localEnvironmentID] = root
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return roots
}

// turnDiffDisplayRootsForEnvironment mirrors Rust #69666
// `turn_diff_display_roots(step_context, target_id)`: only the environment a
// patch targets has its display root resolved, and the repository root is
// discovered then instead of at turn start. A Guardian review session, or a
// turn with the cwd-relative diff feature enabled, uses the environment's
// working directory directly so no Git discovery can block it.
func (r *RuntimeRouter) turnDiffDisplayRootsForEnvironment(threadID string, targetID string, cwdOverride string) map[string]string {
	if r == nil {
		return nil
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		targetID = localEnvironmentID
	}
	params := r.activeTurnParams(threadID)
	cwdOverride = strings.TrimSpace(cwdOverride)
	if params == nil {
		// The turn's environment table is already gone (the runtime publishes
		// its diff after the active turn is consumed), so the registered
		// working directory the patch recorded is all that is left.
		if cwdOverride == "" {
			return nil
		}
		return map[string]string{targetID: turnDiffDisplayRoot(context.Background(), nil, cwdOverride)}
	}
	environments := r.unifiedExecEnvironmentsForTurn(params)
	if r.guardianReviewTurn(threadID, params) || r.turnUsesCWDRelativeDiffs(threadID) {
		roots := r.turnDiffEnvironmentCWDs(threadID)
		if len(roots) == 0 && cwdOverride != "" {
			return map[string]string{targetID: cwdOverride}
		}
		return roots
	}
	cwd := func(environment tool.UnifiedExecEnvironment) string {
		return strings.TrimSpace(firstNonEmpty(environment.CWD, turnCWD(params), r.services.DefaultCWD))
	}
	resolveID := ""
	resolveCWD := ""
	if cwdOverride != "" {
		// Rust's apply_patch resolves the display root from the registered
		// working directory the patch was prepared against (#69076/#69666).
		resolveID = targetID
		resolveCWD = cwdOverride
	}
	if resolveID == "" && len(environments) == 0 && (targetID == localEnvironmentID) {
		resolveID = localEnvironmentID
		resolveCWD = strings.TrimSpace(firstNonEmpty(turnCWD(params), r.services.DefaultCWD))
	}
	if resolveID == "" {
		for _, environment := range environments {
			id := strings.TrimSpace(environment.ID)
			if id == "" {
				id = localEnvironmentID
			}
			if id != targetID {
				continue
			}
			resolveID = id
			resolveCWD = cwd(environment)
			break
		}
	}
	if resolveID == "" || resolveCWD == "" {
		return nil
	}
	fileSystems := tool.NewUnifiedExecEnvironmentFileSystems(environments, strings.TrimSpace(firstNonEmpty(turnCWD(params), r.services.DefaultCWD)))
	fileSystem, _ := fileSystems.FileSystemFor(resolveID)
	return map[string]string{resolveID: turnDiffDisplayRoot(context.Background(), fileSystem, resolveCWD)}
}

// turnDiffDisplayRoot finds the nearest ancestor of cwd carrying a `.git`
// marker on the given environment filesystem, falling back to the working
// directory itself (Rust #69666
// `find_nearest_ancestor_with_markers(.., [".git"], FindUpErrorPolicy::Ignore)`
// through the selected environment's `ExecutorFileSystem`). A turn cwd that is
// a file simply fails its own probe and the walk continues from its parent.
func turnDiffDisplayRoot(ctx context.Context, fileSystem tool.EnvironmentFileSystem, cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	if fileSystem == nil {
		if root, found := config.DiscoverProjectRoot(cwd, []string{".git"}); found && strings.TrimSpace(root) != "" {
			return root
		}
		return cwd
	}
	uri, ok := utils.InferredPathURI(cwd)
	if !ok || uri == nil {
		return cwd
	}
	for _, ancestor := range uri.Ancestors() {
		probe, err := ancestor.Join(".git")
		if err != nil || probe == nil {
			continue
		}
		// Metadata errors are ignored so an unreadable ancestor cannot block
		// displaying a diff path.
		if _, err := fileSystem.GetMetadata(ctx, probe.NativePathString(), nil); err == nil {
			return ancestor.NativePathString()
		}
	}
	return cwd
}

// turnUsesCWDRelativeDiffs reports whether the turn's configuration enables the
// cwd-relative turn diff feature, which skips Git root discovery for display
// paths (Rust `Feature::CwdRelativeTurnDiffs`).
func (r *RuntimeRouter) turnUsesCWDRelativeDiffs(threadID string) bool {
	if r == nil {
		return false
	}
	cfg := r.effectiveMCPConfigForThread(threadID)
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "cwd_relative_turn_diffs")
}

// resolveTurnDiffDisplayRootForEnvironment resolves one environment's display
// root the first time a patch targets it (Rust #69666). A turn that never edits
// an environment never pays for that environment's Git lookup. The registered
// working directory the patch recorded is preferred, because the turn's
// environment table is gone by the time the runtime publishes its diff.
func (r *RuntimeRouter) resolveTurnDiffDisplayRootForEnvironment(threadID string, tracker *runtimeutil.DiffTracker, environmentID string, cwdOverride string) {
	if r == nil || tracker == nil {
		return
	}
	// Rust #69666: the environment count is recorded before the root check, so
	// the first patch of a multi-environment turn already carries the id prefix.
	tracker.UpdateEnvironmentCount(r.turnDiffEnvironmentCount(threadID))
	targetID := strings.TrimSpace(environmentID)
	if targetID == "" {
		targetID = localEnvironmentID
	}
	if !tracker.NeedsDisplayRoot(targetID) {
		return
	}
	tracker.UpdateDisplayRoots(r.turnDiffDisplayRootsForEnvironment(threadID, targetID, cwdOverride))
}

// resolveTurnDiffDisplayRootForToolExecution mirrors Rust #69666's apply_patch
// hook: the target environment's display root is discovered (and cached on the
// tracker) when the first patch of a turn touches it, while the turn's
// environment table still exists. The Go runtime publishes turn diffs from the
// committed session items after the active turn is consumed, so the root has to
// be resolved here or the published paths stay absolute.
func (r *RuntimeRouter) resolveTurnDiffDisplayRootForToolExecution(threadID string, turnID string, execution *turn.ToolExecutionResult) {
	if r == nil || execution == nil || execution.Invocation == nil || execution.Output == nil || execution.Output.Data == nil {
		return
	}
	if execution.Invocation.ToolName.Key() != tool.DefaultApplyPatchToolName {
		return
	}
	if !execution.Output.Success {
		return
	}
	registered := utils.RegisteredPathFromAny(firstDefinedMapValue(execution.Output.Data, "environmentCwd", "environment_cwd"))
	environmentID := localEnvironmentID
	if registered != nil && strings.TrimSpace(registered.EnvironmentID) != "" {
		environmentID = strings.TrimSpace(registered.EnvironmentID)
	}
	tracker := r.activeDiffTracker(threadID, turnID)
	r.resolveTurnDiffDisplayRootForEnvironment(threadID, tracker, environmentID, turnDiffRegisteredCWD(registered))
}

func (r *RuntimeRouter) refreshTurnDiffDisplayRoots(threadID string, turnID string) {
	if r == nil {
		return
	}
	tracker := r.activeDiffTracker(threadID, turnID)
	if tracker == nil {
		return
	}
	// Rust #69666 records the turn's environment count instead of resolving
	// every root, so a multi-environment turn prefixes diff headers from its
	// first diff onward.
	tracker.UpdateEnvironmentCount(r.turnDiffEnvironmentCount(threadID))
}

// turnDiffEnvironmentCount counts the environments a turn resolves (Rust
// `turn_environments().count()`). The implicit local environment always
// counts, so a turn that selected none is still a single-environment turn.
func (r *RuntimeRouter) turnDiffEnvironmentCount(threadID string) int {
	if r == nil {
		return 1
	}
	params := r.activeTurnParams(threadID)
	if params == nil {
		return 1
	}
	count := len(r.unifiedExecEnvironmentsForTurn(params))
	if count < 1 {
		return 1
	}
	return count
}

func sessionItemHasSuccessfulFileChange(item *session.Item) bool {
	if item == nil || item.Data == nil {
		return false
	}
	if success, ok := item.Data["success"].(bool); ok && !success {
		return false
	}
	if status, ok := item.Data["status"].(string); ok && strings.TrimSpace(status) != "" && status != string(PatchApplyCompleted) {
		return false
	}
	if marker, ok := item.Data["fileChange"].(bool); ok && marker {
		return true
	}
	if marker, ok := item.Data["file_change"].(bool); ok && marker {
		return true
	}
	return strings.TrimSpace(item.Name) == "apply_patch"
}

func runtimeFileChangeEnvironmentID(item *session.Item) string {
	if item == nil || item.Data == nil {
		return ""
	}
	for _, key := range []string{"environmentId", "environment_id"} {
		if value, ok := item.Data[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if registered := runtimeFileChangeEnvironmentCWD(item); registered != nil {
		return strings.TrimSpace(registered.EnvironmentID)
	}
	return ""
}

// runtimeFileChangeEnvironmentCWD decodes the registered working directory an
// apply_patch session item recorded (Rust #69076/#69499
// `FileChangeItem.environment_cwd`). It carries both the environment id and the
// directory the patch ran in, which is what the tracker's display path needs
// once the turn's environment table is gone (Rust #69666).
func runtimeFileChangeEnvironmentCWD(item *session.Item) *utils.RegisteredPath {
	if item == nil || item.Data == nil {
		return nil
	}
	return utils.RegisteredPathFromAny(firstDefinedMapValue(item.Data, "environmentCwd", "environment_cwd"))
}

func firstNonNil(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func runtimeFileChangesFromAny(value any) []runtimeutil.FileChange {
	switch typed := value.(type) {
	case nil:
		return nil
	case []runtimeutil.FileChange:
		return append([]runtimeutil.FileChange(nil), typed...)
	case []map[string]any:
		changes := make([]runtimeutil.FileChange, 0, len(typed))
		for _, change := range typed {
			if converted, ok := runtimeFileChangeFromMap(change); ok {
				changes = append(changes, converted)
			}
		}
		return changes
	case []any:
		changes := make([]runtimeutil.FileChange, 0, len(typed))
		for _, change := range typed {
			if converted, ok := runtimeFileChangeFromAny(change); ok {
				changes = append(changes, converted)
			}
		}
		return changes
	default:
		if converted, ok := runtimeFileChangeFromAny(value); ok {
			return []runtimeutil.FileChange{converted}
		}
		return nil
	}
}

func runtimeFileChangeFromAny(value any) (runtimeutil.FileChange, bool) {
	switch typed := value.(type) {
	case runtimeutil.FileChange:
		return typed, true
	case map[string]any:
		return runtimeFileChangeFromMap(typed)
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return runtimeutil.FileChange{}, false
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return runtimeutil.FileChange{}, false
		}
		return runtimeFileChangeFromMap(decoded)
	}
}

func runtimeFileChangeFromMap(change map[string]any) (runtimeutil.FileChange, bool) {
	if change == nil {
		return runtimeutil.FileChange{}, false
	}
	path := threadItemStringFromAnyMap(change, "path")
	if strings.TrimSpace(path) == "" {
		return runtimeutil.FileChange{}, false
	}
	out := runtimeutil.FileChange{
		Path:       path,
		OldContent: threadItemStringFromAnyMap(change, "oldContent", "old_content"),
		NewContent: threadItemStringFromAnyMap(change, "newContent", "new_content"),
	}
	switch threadItemPatchChangeKindType(threadItemStringFromAnyMap(change, "kind")) {
	case "add":
		out.Kind = runtimeutil.ChangeAdd
	case "delete":
		out.Kind = runtimeutil.ChangeDelete
	default:
		out.Kind = runtimeutil.ChangeUpdate
	}
	if movePath := threadItemStringFromAnyMap(change, "movePath", "move_path"); strings.TrimSpace(movePath) != "" {
		out.MovePath = &movePath
	}
	if overwritten, ok := change["overwrittenContent"].(string); ok {
		out.OverwrittenContent = &overwritten
	} else if overwritten, ok := change["overwritten_content"].(string); ok {
		out.OverwrittenContent = &overwritten
	}
	return out, true
}

// contentTokenCountsByItemID collects the completion-only token counts the
// producer supplied for assistant messages (Rust #59041). The counts ride on
// the in-memory agent items; they are never written to the thread store or
// replayed into later model requests.
func contentTokenCountsByItemID(result *turn.AgentLoopResult) map[string]*uint64 {
	counts := map[string]*uint64{}
	if result == nil {
		return counts
	}
	for _, response := range result.ModelResponses() {
		if response == nil {
			continue
		}
		for i := range response.Items {
			item := &response.Items[i]
			if item.ContentTokenCount == nil || strings.TrimSpace(item.ID) == "" {
				continue
			}
			switch strings.TrimSpace(item.Type) {
			case "", "message", "agent_message":
				counts[item.ID] = item.ContentTokenCount
			}
		}
	}
	return counts
}

func (r *RuntimeRouter) sessionItemsForTurn(turnID string, params *turn.TurnStartParams, result *turn.AgentLoopResult, createdAt time.Time, identities ...*planItemIdentities) []session.Item {
	if params == nil {
		return nil
	}
	items := []session.Item{}
	if item, ok := r.runtimeUserPromptSessionItemResolved(turnID, params, createdAt); ok {
		items = append(items, item)
	}
	if params.ToolOutput != nil {
		responseID := toolOutputResponseItemIDFromTurnStartWithService(params, r.services.Turns)
		if responseID != "" {
			items = append(items, standaloneToolOutputSessionItem(turnID, params.ToolOutput, responseID, r.toolOutputRetainClientOutputs(params), createdAt))
		}
	}
	items = append(items, trustedConfigurationUpdateSessionItems(params.AdditionalInputItems, turnID, createdAt)...)
	if result == nil {
		return items
	}
	planIDs := r.planIdentitiesForTurn(params.ThreadID, turnID)
	if len(identities) > 0 && identities[0] != nil {
		planIDs = identities[0]
	}
	responses := result.ModelResponses()
	executionIndex := 0
	if len(responses) > 0 {
		planMode := turnStartPlanMode(params)
		for responseIndex, response := range responses {
			planItemAdded := false
			if response == nil {
				continue
			}
			usage := response.Usage
			if response == result.Response && usage == (model.AgentUsage{}) {
				usage = result.Usage
			}
			metadata := appResponseMetadata(turnID, response, &usage, result.TimingProfile)
			fallbackAssistantID := fallbackAssistantSessionItemID(turnID, responseIndex)
			toolItemCount := 0
			for i := range response.Items {
				item := response.Items[i]
				if isAppToolItem(&item) {
					toolItemCount++
					continue
				}
				if item.Type == "image_generation_call" {
					if imageItem, ok := r.sessionItemForImageGeneration(params.ThreadID, &item, createdAt, metadata, response.ResponseID); ok {
						items = append(items, imageItem)
						if instructions, ok := imageGenerationInstructionsSessionItem(turnID, &imageItem, metadata); ok {
							items = append(items, instructions)
						}
					}
					continue
				}
				if item.Type == "web_search_call" {
					action, query := appWebSearchActionFromAgentItem(&item)
					raw, _ := json.Marshal(&item)
					items = append(items, session.Item{
						ID:         firstNonEmpty(item.ID, item.CallID, "web-search-"+safeIdentifier(turnID)),
						Type:       "webSearch",
						Text:       query,
						CreatedAt:  createdAt,
						Data:       map[string]any{"query": query, "action": action},
						Metadata:   metadata,
						Raw:        raw,
						ResponseID: response.ResponseID,
					})
					continue
				}
				text := firstNonEmpty(item.Text, response.Message)
				if strings.TrimSpace(text) == "" && item.Type != "reasoning" {
					continue
				}
				itemType := firstNonEmpty(item.Type, "agent_message")
				if itemType == "message" {
					itemType = "agent_message"
				}
				if planMode && itemType == "agent_message" {
					visibleText, planText, hasPlan := splitProposedPlanText(text)
					if strings.TrimSpace(visibleText) != "" {
						raw, _ := json.Marshal(&item)
						items = append(items, session.Item{
							ID:            firstNonEmpty(item.ID, fallbackAssistantID),
							Type:          "agent_message",
							Role:          "assistant",
							Text:          visibleText,
							CreatedAt:     createdAt,
							Data:          cloneAnyMap(item.Data),
							Metadata:      cloneAnyMap(metadata),
							Raw:           raw,
							ResponseID:    response.ResponseID,
							ContentFormat: cloneAgentMessageFormat(item.ContentFormat),
							Rendering:     item.Rendering.Clone(),
							IntelligentUI: cloneIntelligentUI(item.IntelligentUI),
						})
					}
					if hasPlan && !planItemAdded {
						planItemAdded = true
						items = append(items, session.Item{
							ID:         planIDs.complete(firstNonEmpty(response.ResponseID, fmt.Sprintf("response-%d", responseIndex))),
							Type:       "plan",
							Text:       planText,
							CreatedAt:  createdAt,
							Metadata:   cloneAnyMap(metadata),
							ResponseID: response.ResponseID,
						})
					}
					continue
				}
				role := "assistant"
				if itemType == "reasoning" {
					role = ""
				}
				raw, _ := json.Marshal(&item)
				items = append(items, session.Item{
					ID:            firstNonEmpty(item.ID, fallbackAssistantID),
					Type:          itemType,
					Role:          role,
					Text:          text,
					CreatedAt:     createdAt,
					Data:          cloneAnyMap(item.Data),
					Metadata:      cloneAnyMap(metadata),
					Raw:           raw,
					ResponseID:    response.ResponseID,
					ContentFormat: cloneAgentMessageFormat(item.ContentFormat),
					Rendering:     item.Rendering.Clone(),
					IntelligentUI: cloneIntelligentUI(item.IntelligentUI),
				})
			}
			if len(response.Items) == 0 && strings.TrimSpace(response.Message) != "" {
				if planMode {
					visibleText, planText, hasPlan := splitProposedPlanText(response.Message)
					if strings.TrimSpace(visibleText) != "" {
						items = append(items, session.Item{
							ID:         fallbackAssistantID,
							Type:       "agent_message",
							Role:       "assistant",
							Text:       visibleText,
							CreatedAt:  createdAt,
							Metadata:   cloneAnyMap(metadata),
							ResponseID: response.ResponseID,
						})
					}
					if hasPlan && !planItemAdded {
						planItemAdded = true
						items = append(items, session.Item{
							ID:         planIDs.complete(firstNonEmpty(response.ResponseID, fmt.Sprintf("response-%d", responseIndex))),
							Type:       "plan",
							Text:       planText,
							CreatedAt:  createdAt,
							Metadata:   cloneAnyMap(metadata),
							ResponseID: response.ResponseID,
						})
					}
				} else {
					items = append(items, session.Item{
						ID:         fallbackAssistantID,
						Type:       "agent_message",
						Role:       "assistant",
						Text:       response.Message,
						CreatedAt:  createdAt,
						Metadata:   cloneAnyMap(metadata),
						ResponseID: response.ResponseID,
					})
				}
			}
			toolExecutions := toolExecutionsForResponse(result.ToolExecutions, executionIndex, toolItemCount)
			for i := range toolExecutions {
				if isWebSearchExecution(&toolExecutions[i]) || isImageGenerationExecution(&toolExecutions[i]) {
					continue
				}
				if item, ok := sessionItemForClockSleepExecution(turnID, &toolExecutions[i], createdAt); ok {
					items = append(items, item)
					continue
				}
				if item, ok := sessionItemForAppToolCall(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
				}
			}
			for i := range toolExecutions {
				if isClockSleepExecution(&toolExecutions[i]) {
					continue
				}
				if item, ok := sessionItemForWebSearchExecution(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
					continue
				}
				if item, ok := sessionItemForStandaloneImageGenerationExecution(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
					if instructions, ok := imageGenerationInstructionsSessionItem(turnID, &item, metadata); ok {
						items = append(items, instructions)
					}
					continue
				}
				if item, ok := sessionItemForAppToolOutput(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
				}
				if item, ok := sessionItemForAppAsyncMessage(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
				}
				if item, ok := sessionItemForAppCollaborationPresentation(turnID, &toolExecutions[i], createdAt, metadata); ok {
					items = append(items, item)
				}
			}
			executionIndex += len(toolExecutions)
		}
	}
	for executionIndex < len(result.ToolExecutions) {
		items = append(items, sessionItemsForAppToolExecution(turnID, &result.ToolExecutions[executionIndex], createdAt)...)
		executionIndex++
	}
	// A completed output item survives a later stream failure even when the
	// model runner only returns the successful retry's response.
	var retainedPlans []session.Item
	for _, plan := range planIDs.completedPlans() {
		found := false
		for _, item := range items {
			if item.ID == plan.ID {
				found = true
				break
			}
		}
		if !found {
			retainedPlans = append(retainedPlans, session.Item{ID: plan.ID, Type: "plan", Text: plan.Text, ResponseID: plan.ResponseID, CreatedAt: createdAt, Metadata: appTurnMetadata(turnID, map[string]any{"responseId": plan.ResponseID, "response_id": plan.ResponseID})})
		}
	}
	if len(retainedPlans) > 0 {
		// Keep turn inputs ahead of output, and failed-attempt completions
		// ahead of the successful retry's plan.
		index := len(items)
		for i, item := range items {
			if item.Type == "plan" {
				index = i
				break
			}
		}
		combined := append([]session.Item(nil), items[:index]...)
		combined = append(combined, retainedPlans...)
		items = append(combined, items[index:]...)
	}
	if result.SampledThroughSequence != nil {
		for i := range items {
			session.MergeItemHarnessMetadata(&items[i], map[string]any{
				"sampled_through_sequence": *result.SampledThroughSequence,
			})
		}
	}
	return items
}

// prepareFileBackedToolAudioForTurn mirrors Rust #61394
// `Session::prepare_conversation_items_for_history` for fresh tool audio: inline
// clips are validated and budgeted before the items are persisted, and uploaded
// when the file-backed feature is enabled. Rust #66512 also admits recordings
// for an eligible host transcriber, so the audio-aware budget runs even without
// the upload feature and only the speech the model still receives is
// transcribed. Measured durations are recorded immediately so the following
// continuation compaction check charges the real clip size.
func (r *RuntimeRouter) prepareFileBackedToolAudioForTurn(params *turn.TurnStartParams, items []session.Item) []session.Item {
	if params == nil || len(items) == 0 {
		return items
	}
	enabled := false
	defaultLimit := 10_000
	var policy *utils.TruncationPolicy
	cfg, cfgErr := r.effectiveConfigForTurn(params)
	if cfgErr == nil && cfg != nil {
		enabled = features.Enabled(cfg.FeatureSettings(), "file_backed_tool_audio")
		modelID := firstNonEmpty(turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
		if modelPolicy := appModelTruncationPolicy(r.modelInfoForRuntimeWithConfig(modelID, cfg)); modelPolicy != nil {
			policy = modelPolicy
			allowance := modelPolicy.WithSerializationAllowance()
			if limit := (&allowance).TokenBudget(); limit > 0 {
				defaultLimit = limit
			}
		}
	}
	threadID := strings.TrimSpace(params.ThreadID)
	transcriber, eligible := r.inlineAudioTranscriberFor(threadID, cfg)
	if !enabled && !eligible {
		for i := range items {
			if !items[i].FileBackedToolAudioPending {
				continue
			}
			items[i].FileBackedToolAudioPending = false
			// With the feature off the clip stays inline; apply the history
			// budget Rust records after prepare_response_items.
			itemPolicy := items[i].ToolAudioHistoryPolicy
			if itemPolicy == nil {
				itemPolicy = policy
			}
			session.ApplyHistoryTruncationBudget(&items[i], itemPolicy, true)
			items[i].ToolAudioHistoryPolicy = nil
		}
		return items
	}
	var store attachmentstore.Store
	if enabled {
		store = attachmentstore.StoreOrDefault(r.attachmentStoreForAudio())
	}
	ephemeral := r.threadIsEphemeral(threadID)
	prepared := session.PrepareFileBackedToolAudio(items, store, threadID, ephemeral, defaultLimit)
	if len(prepared.FileIDs) > 0 {
		audiofiles.Resolve(context.Background(), store, r.audioDurationsFor(threadID), prepared.FileIDs)
	}
	var provider session.AudioTranscriptProvider
	if r.threads != nil {
		provider = r.threads.AudioTranscriptProvider()
	}
	var inline []map[int]string
	if transcriber != nil {
		inline = make([]map[int]string, len(items))
		for i := range prepared.Inline {
			if len(prepared.Inline[i]) == 0 {
				continue
			}
			inline[i] = transcribePreparedToolAudio(context.Background(), transcriber, prepared.Inline[i])
		}
	}
	// Rust #65817 captures transcript evidence only after preparation has
	// resolved the durable file IDs; Rust #66512 also records the inline slots.
	session.CaptureToolAudioTranscripts(items, provider, inline)
	return items
}

// transcribePreparedToolAudio resolves the retained inline recordings of one
// result into transcripts keyed by their content-part index.
func transcribePreparedToolAudio(ctx context.Context, transcriber session.InlineAudioTranscriber, clips []session.PreparedToolAudioClip) map[int]string {
	recordings := make([]session.InlineAudioClip, len(clips))
	for i := range clips {
		recordings[i] = session.InlineAudioClip{MIME: clips[i].Clip.MIME, Data: clips[i].Clip.Data}
	}
	transcripts := map[int]string{}
	for i, slot := range transcriber(ctx, recordings) {
		if i >= len(clips) || slot == nil {
			continue
		}
		transcripts[clips[i].Index] = *slot
	}
	return transcripts
}

// trustedConfigurationUpdateSessionItems extracts harness-authored
// configuration_update items from internal additional input items. Client wire
// inputs cannot reach this path because AdditionalInputItems is not serialized
// into JSON-RPC parameters; it is only carried on in-process internal requests
// via Request.InternalParams.
func trustedConfigurationUpdateSessionItems(inputs []any, turnID string, createdAt time.Time) []session.Item {
	items := make([]session.Item, 0, len(inputs))
	for i, input := range inputs {
		payload, ok := configurationUpdatePayload(input)
		if !ok || stringFromMap(payload, "type") != "configuration_update" {
			continue
		}
		reasoning, _ := payload["reasoning"].(map[string]any)
		effort := strings.TrimSpace(stringFromMap(reasoning, "effort"))
		if effort == "" {
			continue
		}
		items = append(items, session.Item{
			ID:        fmt.Sprintf("configuration-update-%s-%d", safeIdentifier(turnID), i),
			Type:      "configuration_update",
			CreatedAt: createdAt,
			Data: map[string]any{
				"reasoning":        map[string]any{"effort": effort},
				"harness_metadata": json.RawMessage(`{"harness_authored_configuration":true}`),
			},
			Metadata: map[string]any{"turnId": turnID},
		})
	}
	return items
}

func configurationUpdatePayload(input any) (map[string]any, bool) {
	switch value := input.(type) {
	case map[string]any:
		return value, true
	case json.RawMessage:
		var decoded map[string]any
		if json.Unmarshal(value, &decoded) == nil {
			return decoded, true
		}
	case []byte:
		var decoded map[string]any
		if json.Unmarshal(value, &decoded) == nil {
			return decoded, true
		}
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			return decoded, true
		}
	}
	return nil, false
}

func (r *RuntimeRouter) sessionItemForImageGeneration(threadID string, item *model.AgentItem, createdAt time.Time, metadata map[string]any, responseID string) (session.Item, bool) {
	if item == nil || item.Type != "image_generation_call" {
		return session.Item{}, false
	}
	itemID := strings.TrimSpace(item.ID)
	if itemID == "" {
		itemID = "image-generation-" + safeIdentifier(threadID)
	}
	data := cloneAnyMap(item.Data)
	if data == nil {
		data = map[string]any{}
	}
	result := firstNonEmpty(stringFromMap(data, "result"), item.Text)
	status := model.NormalizeImageGenerationStatus(firstNonEmpty(item.Status, stringFromMap(data, "status")), result)
	revisedPrompt := firstNonEmpty(stringFromMap(data, "revisedPrompt"), stringFromMap(data, "revised_prompt"))
	data["status"] = status
	data["result"] = result
	if revisedPrompt != "" {
		data["revisedPrompt"] = revisedPrompt
		data["revised_prompt"] = revisedPrompt
	}
	if generationID := firstNonEmpty(stringFromMap(data, "generationId"), stringFromMap(data, "generation_id")); generationID != "" {
		data["generationId"] = generationID
		data["generation_id"] = generationID
	}
	// Rust #62871: the completed item keeps the backend's per-image metadata
	// under both the wire and internal spellings so persistence and resume
	// replay the same object.
	imageMetadataValue := data["imageMetadata"]
	if imageMetadataValue == nil {
		imageMetadataValue = data["image_metadata"]
	}
	if imageMetadata := codexapi.StoredImageMetadata(imageMetadataValue); len(imageMetadata) > 0 {
		data["imageMetadata"] = imageMetadata
		data["image_metadata"] = imageMetadata
	}
	if strings.TrimSpace(result) != "" {
		if codexHome := r.codexHomeForImageGeneration(); codexHome != "" {
			if savedPath, err := eventmap.SaveImageGenerationResult(codexHome, threadID, itemID, result); err == nil {
				data["savedPath"] = savedPath
				data["saved_path"] = savedPath
			}
		}
	}
	raw, _ := json.Marshal(item)
	return session.Item{
		ID:         itemID,
		Type:       "imageGeneration",
		Status:     status,
		Text:       revisedPrompt,
		CreatedAt:  createdAt,
		Data:       data,
		Metadata:   cloneAnyMap(metadata),
		Raw:        raw,
		ResponseID: responseID,
	}, true
}

func (r *RuntimeRouter) codexHomeForImageGeneration() string {
	if r == nil {
		return ""
	}
	if r.services.Config != nil {
		if codexHome := strings.TrimSpace(r.services.Config.CodexHome()); codexHome != "" {
			return codexHome
		}
	}
	if r.services.ThreadRouter != nil {
		return strings.TrimSpace(codexHomeFromSessionStore(r.services.ThreadRouter.store))
	}
	return ""
}

const (
	imageGenerationInstructionsKind = "image_generation_instructions"
	skillInstructionsKind           = "skill_instructions"
)

func truncateSkillDeveloperItems(items []any) []any {
	out := make([]any, 0, len(items))
	for _, value := range items {
		raw, ok := value.(map[string]any)
		if !ok || strings.TrimSpace(stringFromAny(raw["role"])) != "developer" {
			out = append(out, value)
			continue
		}
		text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
		if end := strings.Index(text, "</skills_instructions>"); end >= 0 && strings.HasPrefix(text, "<skills_instructions>") {
			reset := cloneAnyMap(raw)
			reset["content"] = []any{map[string]any{"type": "input_text", "text": strings.TrimSpace(text[:end+len("</skills_instructions>")])}}
			out = append(out, reset)
			continue
		}
		out = append(out, value)
	}
	return out
}

func stripTrailingInstructionsFromDeveloperItems(items []any, instructions string) []any {
	_ = instructions
	if len(items) == 0 {
		return items
	}
	out := make([]any, 0, len(items))
	for _, value := range items {
		raw, ok := value.(map[string]any)
		if !ok || strings.TrimSpace(stringFromAny(raw["role"])) != "developer" {
			out = append(out, value)
			continue
		}
		text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
		end := strings.Index(text, "</skills_instructions>")
		if end < 0 {
			out = append(out, value)
			continue
		}
		trimmed := strings.TrimSpace(text[:end+len("</skills_instructions>")])
		reset := cloneAnyMap(raw)
		reset["content"] = []any{map[string]any{"type": "input_text", "text": trimmed}}
		out = append(out, reset)
	}
	return out
}

// mergePermissionsIntoSkillInstructionItems merges the permissions instructions
// into the first developer skills message, mirroring Rust's combined
// skills/permissions developer response item.
func mergePermissionsIntoSkillInstructionItems(skillItems []any, permissionItems []any) []any {
	for _, permission := range permissionItems {
		praw, ok := permission.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(stringFromAny(praw["role"])) != "developer" {
			continue
		}
		pcontent, _ := praw["content"].([]any)
		if len(pcontent) == 0 {
			continue
		}
		for i, skill := range skillItems {
			sraw, ok := skill.(map[string]any)
			if !ok || strings.TrimSpace(stringFromAny(sraw["role"])) != "developer" {
				continue
			}
			scontent, _ := sraw["content"].([]any)
			sraw["content"] = append(append([]any{}, scontent...), pcontent...)
			skillItems[i] = sraw
			return skillItems
		}
	}
	// No skills message: keep the permissions developer item standalone.
	return append(append([]any{}, skillItems...), permissionItems...)
}

func skillInstructionSessionItemsForTurn(turnID string, inputItems []any, createdAt time.Time) []session.Item {
	if len(inputItems) == 0 {
		return nil
	}
	items := make([]session.Item, 0, len(inputItems))
	for i, item := range inputItems {
		role, text, ok := skillInstructionInputItemText(item)
		if !ok {
			continue
		}
		metadata := appTurnMetadata(turnID, map[string]any{"kind": skillInstructionsKind})
		items = append(items, session.Item{
			ID:        fmt.Sprintf("skill-instructions-%s-%d", safeIdentifier(turnID), i+1),
			Type:      "message",
			Role:      role,
			Text:      text,
			Content:   []session.ContentPart{{Type: defaultSessionContentTypeForRole(role), Text: text}},
			CreatedAt: createdAt,
			Data:      map[string]any{"kind": skillInstructionsKind},
			Metadata:  metadata,
		})
	}
	return items
}

func skillInstructionInputItemText(item any) (string, string, bool) {
	raw, ok := item.(map[string]any)
	if !ok {
		return "", "", false
	}
	if strings.TrimSpace(stringFromAny(raw["type"])) != "message" {
		return "", "", false
	}
	role := strings.TrimSpace(stringFromAny(raw["role"]))
	if role == "" {
		role = contextfrag.RoleUser
	}
	text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
	if text == "" || (!strings.Contains(text, "<skills_instructions>") && !strings.Contains(text, "<skill>") && !strings.Contains(text, "</skill>")) {
		return "", "", false
	}
	return role, text, true
}

func textFromInputItemContent(content any) string {
	switch typed := content.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []map[string]any:
		parts := make([]string, 0, len(typed))
		for _, block := range typed {
			if text := strings.TrimSpace(stringFromAny(block["text"])); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case []any:
		parts := make([]string, 0, len(typed))
		for _, raw := range typed {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text := strings.TrimSpace(stringFromAny(block["text"])); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func defaultSessionContentTypeForRole(role string) string {
	if strings.TrimSpace(role) == contextfrag.RoleDeveloper {
		return "input_text"
	}
	return "input_text"
}

func imageGenerationInstructionsSessionItem(turnID string, imageItem *session.Item, responseMetadata map[string]any) (session.Item, bool) {
	if imageItem == nil || imageItem.Type != "imageGeneration" {
		return session.Item{}, false
	}
	savedPath := firstNonEmpty(stringFromMap(imageItem.Data, "savedPath"), stringFromMap(imageItem.Data, "saved_path"))
	hint := imageGenerationInstructionsText(savedPath)
	if hint == "" {
		return session.Item{}, false
	}
	itemID := "image-generation-instructions-" + safeIdentifier(firstNonEmpty(imageItem.ID, turnID))
	metadata := appTurnMetadata(turnID, cloneAnyMap(responseMetadata))
	metadata["kind"] = imageGenerationInstructionsKind
	return session.Item{
		ID:        itemID,
		Type:      "message",
		Role:      "developer",
		Text:      hint,
		CreatedAt: imageItem.CreatedAt,
		Data: map[string]any{
			"kind":                imageGenerationInstructionsKind,
			"imageGenerationId":   imageItem.ID,
			"image_generation_id": imageItem.ID,
			"savedPath":           savedPath,
			"saved_path":          savedPath,
		},
		Metadata:   metadata,
		ResponseID: imageItem.ResponseID,
	}, true
}

func imageGenerationInstructionsText(savedPath string) string {
	savedPath = strings.TrimSpace(savedPath)
	if savedPath == "" {
		return ""
	}
	outputDir := filepath.Dir(savedPath)
	outputPath := filepath.Join(outputDir, "<image_id>.png")
	hint := fmt.Sprintf("Generated images are saved to %s as %s by default.\nIf you need to use a generated image at another path, copy it and leave the original in place unless the user explicitly asks you to delete it.", outputDir, outputPath)
	if len(hint) > 1024 {
		return ""
	}
	return hint
}

func sessionItemIsImageGenerationInstructions(item *session.Item) bool {
	if item == nil {
		return false
	}
	if stringValueFromMap(item.Data, "kind") == imageGenerationInstructionsKind {
		return true
	}
	if stringValueFromMap(item.Metadata, "kind") == imageGenerationInstructionsKind {
		return true
	}
	return false
}

func sessionItemIsSkillInstructions(item *session.Item) bool {
	if item == nil {
		return false
	}
	if stringValueFromMap(item.Data, "kind") == skillInstructionsKind {
		return true
	}
	if stringValueFromMap(item.Metadata, "kind") == skillInstructionsKind {
		return true
	}
	return false
}

func sessionItemIsHiddenContextInstruction(item *session.Item) bool {
	return sessionItemIsImageGenerationInstructions(item) || sessionItemIsSkillInstructions(item)
}

func isImportedCompactionDisplayItem(item *session.Item) bool {
	if item == nil {
		return false
	}
	display, _ := item.Metadata["displayOnly"].(bool)
	kind, _ := item.Metadata["kind"].(string)
	return display && strings.EqualFold(strings.TrimSpace(kind), "compaction_summary")
}

func sessionItemIsHiddenThreadItem(item *session.Item) bool {
	if sessionItemIsHiddenContextInstruction(item) {
		return true
	}
	// External import stores the visible compaction-summary turn as a display
	// item beside the hidden model response item. Only the response half is
	// hidden from the public transcript.
	if sessionItemIsCompactionOutput(item) && !isImportedCompactionDisplayItem(item) {
		return true
	}
	if item == nil {
		return false
	}
	if hidden, _ := item.Data["hiddenFromThread"].(bool); hidden {
		return true
	}
	if hidden, _ := item.Metadata["hiddenFromThread"].(bool); hidden {
		return true
	}
	// Rust records untrusted additional context as model-visible response items
	// but never projects those response items into the public thread history.
	// Recognize the durable Rust fields as well as the in-memory marker so a
	// cold reload keeps the same isolation.
	if strings.EqualFold(strings.TrimSpace(item.Type), "function_call_output") {
		if flagged, _ := session.ItemHarnessMetadata(item)["additional_context_tool_output"].(bool); flagged {
			return true
		}
	}
	if strings.EqualFold(strings.TrimSpace(item.Type), "message") {
		for _, object := range sessionItemMessageObjects(item) {
			if rawInternalChatMessageMetadataHasKindPrefix(object, "additional_content.") {
				return true
			}
		}
	}
	return false
}

func sessionItemMessageObjects(item *session.Item) []map[string]any {
	if item == nil {
		return nil
	}
	objects := make([]map[string]any, 0, 3)
	if len(item.Raw) > 0 {
		var raw map[string]any
		if json.Unmarshal(item.Raw, &raw) == nil {
			objects = append(objects, raw)
		}
	}
	if len(item.Data) > 0 {
		objects = append(objects, item.Data)
	}
	if len(item.Metadata) > 0 {
		objects = append(objects, item.Metadata)
	}
	return objects
}

func rawInternalChatMessageMetadataHasKindPrefix(object map[string]any, prefix string) bool {
	if len(object) == 0 {
		return false
	}
	passthrough := firstNonNil(object["internal_chat_message_metadata_passthrough"], object["metadata"])
	switch typed := passthrough.(type) {
	case map[string]any:
		return contentItemKindsContainPrefix(typed["content_item_kinds"], prefix)
	case json.RawMessage:
		var decoded map[string]any
		if json.Unmarshal(typed, &decoded) == nil {
			return contentItemKindsContainPrefix(decoded["content_item_kinds"], prefix)
		}
	case string:
		var decoded map[string]any
		if strings.TrimSpace(typed) != "" && json.Unmarshal([]byte(typed), &decoded) == nil {
			return contentItemKindsContainPrefix(decoded["content_item_kinds"], prefix)
		}
	}
	return false
}

func contentItemKindsContainPrefix(value any, prefix string) bool {
	for _, kind := range stringSliceFromAny(value) {
		if strings.HasPrefix(strings.TrimSpace(kind), prefix) {
			return true
		}
	}
	return false
}

func runtimeUserPromptSessionItem(turnID string, params *turn.TurnStartParams, createdAt time.Time) (session.Item, bool) {
	return runtimeUserPromptSessionItemWithPreparedContent(turnID, params, createdAt, nil)
}

func (r *RuntimeRouter) runtimeUserPromptSessionItem(turnID string, params *turn.TurnStartParams, createdAt time.Time) (session.Item, bool) {
	var prepared []map[string]any
	if r != nil {
		prepared = r.preparedUserMessageContentFor(turnID)
	}
	return runtimeUserPromptSessionItemWithPreparedContent(turnID, params, createdAt, prepared)
}

func (r *RuntimeRouter) runtimeUserPromptSessionItemResolved(turnID string, params *turn.TurnStartParams, createdAt time.Time) (session.Item, bool) {
	if r != nil && params != nil && strings.TrimSpace(params.AdmittedUserItemUUID) == "" && r.services.Turns != nil {
		if admitted := userItemUUIDFromTurnStartWithService(params, r.services.Turns); admitted != "" {
			resolved := cloneTurnStartParams(params)
			resolved.AdmittedUserItemUUID = admitted
			params = resolved
		}
	}
	var prepared []map[string]any
	if r != nil {
		prepared = r.preparedUserMessageContentFor(turnID)
	}
	return runtimeUserPromptSessionItemWithPreparedContent(turnID, params, createdAt, prepared)
}

// withRealtimeHandoffTurn records the turn the accepted handoff entered. Go's
// user response items do not carry the metadata passthrough Rust reads the turn
// id from, so the provenance keeps it for the receipt projection.
func withRealtimeHandoffTurn(provenance map[string]any, turnID string) map[string]any {
	if len(provenance) == 0 || strings.TrimSpace(turnID) == "" {
		return provenance
	}
	copied := make(map[string]any, len(provenance)+1)
	for key, value := range provenance {
		copied[key] = value
	}
	copied["turn_id"] = strings.TrimSpace(turnID)
	return copied
}

// attachRealtimeProvenance stores host-only realtime provenance in the user
// message's harness metadata, the sidecar Rust #62251 reads back to project a
// turnInputAccepted receipt (the message itself keeps the only text copy).
func attachRealtimeProvenance(data map[string]any, provenance map[string]any) map[string]any {
	return attachRealtimeProvenanceMember(data, "realtime_handoff", provenance)
}

// attachRealtimeProvenanceMember stores one realtime provenance member (a
// handoff or a saved transcript chunk) beside a user message.
func attachRealtimeProvenanceMember(data map[string]any, member string, provenance map[string]any) map[string]any {
	if len(provenance) == 0 || strings.TrimSpace(member) == "" {
		return data
	}
	if data == nil {
		data = map[string]any{}
	}
	harness := map[string]any{}
	switch existing := data["harness_metadata"].(type) {
	case map[string]any:
		for key, value := range existing {
			harness[key] = value
		}
	case json.RawMessage:
		if len(existing) > 0 {
			var decoded map[string]any
			if json.Unmarshal(existing, &decoded) == nil {
				for key, value := range decoded {
					harness[key] = value
				}
			}
		}
	}
	harness[member] = provenance
	encoded, err := json.Marshal(harness)
	if err != nil {
		return data
	}
	data["harness_metadata"] = json.RawMessage(encoded)
	return data
}

func runtimeUserPromptSessionItemWithPreparedContent(turnID string, params *turn.TurnStartParams, createdAt time.Time, prepared []map[string]any) (session.Item, bool) {
	prompt := promptFromTurnStart(params)
	content := sessionContentFromTurnStart(params)
	dataContent := threadUserInputContentFromTurnStart(params)
	// Rust #46258: the display history carries the prepared image file IDs from
	// the same content the model request used, not the original local paths.
	if len(prepared) > 0 {
		content = sessionContentFromPreparedUserBlocks(prepared)
		dataContent = threadContentFromPreparedUserBlocks(prepared, dataContent)
	}
	if strings.TrimSpace(prompt) == "" && len(content) == 0 && len(dataContent) == 0 {
		return session.Item{}, false
	}
	clientID := ""
	if params != nil {
		clientID = params.ClientUserMessageID
	}
	data := userPromptThreadItemData(dataContent)
	if params != nil {
		data = attachRealtimeProvenance(data, withRealtimeHandoffTurn(params.RealtimeHandoffProvenance, turnID))
	}
	return session.Item{
		ID:             runtimeUserPromptSessionItemIDForParams(turnID, params),
		ResponseItemID: userInputResponseItemID(userItemUUIDFromTurnStart(params)),
		Type:           "message",
		Role:           "user",
		Text:           prompt,
		Content:        content,
		CreatedAt:      createdAt,
		Data:           data,
		Metadata: appTurnMetadata(turnID, map[string]any{
			"clientId":            clientID,
			"client_user_message": clientID,
		}),
	}, true
}

func userPromptThreadItemData(content []map[string]any) map[string]any {
	if len(content) == 0 {
		return nil
	}
	return map[string]any{"content": content}
}

// sessionContentFromPreparedUserBlocks converts prepared model input blocks to
// the session item's display content.
func sessionContentFromPreparedUserBlocks(blocks []map[string]any) []session.ContentPart {
	content := make([]session.ContentPart, 0, len(blocks))
	for _, block := range blocks {
		switch strings.TrimSpace(stringFromAny(block["type"])) {
		case "input_text":
			content = append(content, session.ContentPart{Type: "input_text", Text: stringFromAny(block["text"])})
		case "input_image":
			part := session.ContentPart{
				Type:     "input_image",
				ImageURL: stringFromAny(block["image_url"]),
				FileID:   firstNonEmpty(stringFromAny(block["file_id"]), stringFromAny(block["fileId"])),
			}
			if detail := stringFromAny(block["detail"]); detail != "" {
				part.Detail = &detail
			}
			content = append(content, part)
		case "input_audio":
			// Rust keeps inline audio (and `AudioReference::File`) in the
			// persisted user message; dropping it here would make later
			// requests replay the turn without its audio.
			part := session.ContentPart{Type: "input_audio", AudioURL: stringFromAny(block["audio_url"])}
			if fileID := firstNonEmpty(stringFromAny(block["file_id"]), stringFromAny(block["fileId"])); fileID != "" {
				part.FileID = fileID
			}
			content = append(content, part)
		}
	}
	if len(content) == 0 {
		return nil
	}
	return content
}

// threadContentFromPreparedUserBlocks converts prepared model input blocks to
// the app-server thread item's display content.
func threadContentFromPreparedUserBlocks(blocks []map[string]any, original []map[string]any) []map[string]any {
	content := make([]map[string]any, 0, len(blocks))
	for index, block := range blocks {
		switch strings.TrimSpace(stringFromAny(block["type"])) {
		case "input_text":
			entry := map[string]any{"type": "text", "text": stringFromAny(block["text"]), "text_elements": []turn.TextElement{}}
			if index < len(original) {
				if elements, ok := original[index]["text_elements"].([]turn.TextElement); ok {
					entry["text_elements"] = elements
				}
			}
			content = append(content, entry)
		case "input_image":
			entry := map[string]any{"type": "image"}
			if fileID := firstNonEmpty(stringFromAny(block["file_id"]), stringFromAny(block["fileId"])); fileID != "" {
				entry["fileId"] = fileID
			} else if imageURL := stringFromAny(block["image_url"]); imageURL != "" {
				entry["url"] = imageURL
			}
			if detail := stringFromAny(block["detail"]); detail != "" {
				entry["detail"] = detail
			}
			content = append(content, entry)
		case "input_audio":
			entry := map[string]any{"type": "audio"}
			if fileID := firstNonEmpty(stringFromAny(block["file_id"]), stringFromAny(block["fileId"])); fileID != "" {
				entry["fileId"] = fileID
			} else if audioURL := stringFromAny(block["audio_url"]); audioURL != "" {
				entry["url"] = audioURL
			}
			content = append(content, entry)
		}
	}
	if len(content) == 0 {
		return nil
	}
	return content
}

func runtimeUserPromptThreadItemData(params *turn.TurnStartParams) map[string]any {
	if params == nil {
		return nil
	}
	return runtimeUserInputThreadItemData(params.Prompt, params.Input)
}

func runtimeUserInputThreadItemData(prompt string, inputs []turn.TurnUserInput) map[string]any {
	content := threadUserInputContent(prompt, inputs)
	if len(content) == 0 {
		return nil
	}
	return map[string]any{"content": content}
}

func threadUserInputContentFromTurnStart(params *turn.TurnStartParams) []map[string]any {
	if params == nil {
		return nil
	}
	return threadUserInputContent(params.Prompt, params.Input)
}

func threadUserInputContent(prompt string, inputs []turn.TurnUserInput) []map[string]any {
	content := []map[string]any{}
	if text := strings.TrimSpace(prompt); text != "" {
		content = append(content, map[string]any{
			"type":          "text",
			"text":          text,
			"text_elements": []turn.TextElement{},
		})
	}
	for i := range inputs {
		input := inputs[i]
		inputType := strings.TrimSpace(input.Type)
		if text := strings.TrimSpace(input.Text); text != "" {
			elements := append([]turn.TextElement(nil), input.TextElements...)
			if elements == nil {
				elements = []turn.TextElement{}
			}
			content = append(content, map[string]any{
				"type":          "text",
				"text":          text,
				"text_elements": elements,
			})
			continue
		}
		if imageURL := strings.TrimSpace(input.URL); imageURL != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			entry := map[string]any{"type": "image", "url": imageURL}
			if input.Detail != nil {
				entry["detail"] = *input.Detail
			}
			content = append(content, entry)
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			// Rust #45794: a file reference is the `fileId` form of an image
			// input and carries no URL.
			entry := map[string]any{"type": "image", "fileId": fileID}
			if input.Detail != nil {
				entry["detail"] = *input.Detail
			}
			content = append(content, entry)
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" && (inputType == "" || strings.EqualFold(inputType, "localImage")) {
			entry := map[string]any{"type": "localImage", "path": path}
			if input.Detail != nil {
				entry["detail"] = *input.Detail
			}
			content = append(content, entry)
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && strings.EqualFold(inputType, "audio") {
			content = append(content, map[string]any{"type": "audio", "file_id": fileID})
			continue
		}
		if audioURL := strings.TrimSpace(input.URL); audioURL != "" && strings.EqualFold(inputType, "audio") {
			content = append(content, map[string]any{"type": "audio", "url": audioURL})
			continue
		}
		if inputType != "" {
			entry := map[string]any{"type": inputType}
			if input.Name != "" {
				entry["name"] = input.Name
			}
			if input.Path != "" {
				entry["path"] = input.Path
			}
			content = append(content, entry)
		}
	}
	if len(content) == 0 {
		return nil
	}
	return content
}

func runtimeUserPromptSessionItemID(turnID string) string {
	return "user-" + safeIdentifier(turnID)
}

// runtimeUserPromptSessionItemIDForParams uses the core-assigned admission UUID
// as the UI user item id (Rust #70194). Unit fixtures and legacy callers that
// construct params directly still use the deterministic turn-based fallback.
func runtimeUserPromptSessionItemIDForParams(turnID string, params *turn.TurnStartParams) string {
	if params != nil {
		if admitted := userItemUUIDFromTurnStart(params); admitted != "" {
			return admitted
		}
	}
	return runtimeUserPromptSessionItemID(turnID)
}

func withoutRuntimeUserPromptItem(items []session.Item, turnID string) []session.Item {
	return withoutRuntimeUserPromptItemForParams(items, turnID, nil, nil)
}

func withoutRuntimeUserPromptItemForParams(items []session.Item, turnID string, params *turn.TurnStartParams, turns *turn.TurnService) []session.Item {
	if len(items) == 0 {
		return items
	}
	promptIDs := map[string]struct{}{
		runtimeUserPromptSessionItemID(turnID): {},
	}
	if params != nil {
		if admitted := userItemUUIDFromTurnStartWithService(params, turns); admitted != "" {
			promptIDs[admitted] = struct{}{}
		}
	}
	out := items[:0]
	removed := false
	for _, item := range items {
		if !removed {
			if _, ok := promptIDs[item.ID]; ok {
				removed = true
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func fallbackAssistantSessionItemID(turnID string, responseIndex int) string {
	base := "assistant-" + safeIdentifier(turnID)
	if responseIndex <= 0 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, responseIndex+1)
}

func toolExecutionsForResponse(executions []turn.ToolExecutionResult, start int, count int) []turn.ToolExecutionResult {
	if start < 0 || count <= 0 || start >= len(executions) {
		return nil
	}
	end := start + count
	if end > len(executions) {
		end = len(executions)
	}
	return executions[start:end]
}

func tokenUsageFromAgentLoopResult(result *turn.AgentLoopResult) *TokenUsage {
	if result == nil {
		return nil
	}
	return tokenUsageFromAgentUsage(result.Usage)
}

func tokenUsageFromAgentUsage(usage model.AgentUsage) *TokenUsage {
	if usage.InputTokens == 0 && usage.CachedInputTokens == 0 && usage.CacheWriteInputTokens == 0 && usage.OutputTokens == 0 && usage.ReasoningOutputTokens == 0 && usage.TotalTokens == 0 {
		return nil
	}
	return &TokenUsage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
		TotalTokens:           model.AgentUsageTotalTokens(usage),
	}
}

// appendTurnTokenUsageRecords mirrors Rust #41912's durable per-response
// TokenUsageRecord lines. The turn total is cumulative at each response; the
// thread total starts from the turn baseline and adds the turn's running total.
// Rust #64804 attaches the model that produced each response, with the turn's
// model as the fallback for a response that does not report one.
func (r *RuntimeRouter) appendTurnTokenUsageRecords(threadID string, turnID string, rootTurnID string, turnModel string, result *turn.AgentLoopResult, threadTotal TokenUsageBreakdown) {
	if r == nil || result == nil || len(result.Responses) == 0 {
		return
	}
	baseline := threadTotal
	subtractAgentUsageFromBreakdown(&baseline, result.Usage)
	turnTotal := model.AgentUsage{}
	now := time.Now().UTC()
	for _, response := range result.Responses {
		if response == nil {
			continue
		}
		turnTotal = addTokenUsageRecordUsage(turnTotal, response.Usage)
		threadAtResponse := baseline
		addAgentUsageToBreakdown(&threadAtResponse, turnTotal)
		record := rollout.TokenUsageRecord{
			ThreadID:         strings.TrimSpace(threadID),
			TurnID:           strings.TrimSpace(turnID),
			SessionID:        strings.TrimSpace(threadID),
			RootTurnID:       strings.TrimSpace(rootTurnID),
			ResponseID:       strings.TrimSpace(response.ResponseID),
			Model:            rollout.TokenUsageModel(response.Model, turnModel),
			Usage:            tokenUsageRecordMap(response.Usage),
			TurnTokenUsage:   tokenUsageRecordMap(turnTotal),
			ThreadTokenUsage: tokenUsageBreakdownRecordMap(&threadAtResponse),
		}
		_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
			return recorder.AppendTokenUsageRecord(record, now)
		})
	}
}

func addTokenUsageRecordUsage(total model.AgentUsage, usage model.AgentUsage) model.AgentUsage {
	total.InputTokens += usage.InputTokens
	total.CachedInputTokens += usage.CachedInputTokens
	total.CacheWriteInputTokens += usage.CacheWriteInputTokens
	total.OutputTokens += usage.OutputTokens
	total.ReasoningOutputTokens += usage.ReasoningOutputTokens
	total.TotalTokens += model.AgentUsageTotalTokens(usage)
	return total
}

func subtractAgentUsageFromBreakdown(total *TokenUsageBreakdown, usage model.AgentUsage) {
	if total == nil {
		return
	}
	total.InputTokens -= usage.InputTokens
	total.CachedInputTokens -= usage.CachedInputTokens
	total.CacheWriteInputTokens -= usage.CacheWriteInputTokens
	total.OutputTokens -= usage.OutputTokens
	total.ReasoningOutputTokens -= usage.ReasoningOutputTokens
	total.TotalTokens -= model.AgentUsageTotalTokens(usage)
}

func tokenUsageRecordMap(usage model.AgentUsage) map[string]any {
	return map[string]any{
		"input_tokens":             usage.InputTokens,
		"cached_input_tokens":      usage.CachedInputTokens,
		"cache_write_input_tokens": usage.CacheWriteInputTokens,
		"output_tokens":            usage.OutputTokens,
		"reasoning_output_tokens":  usage.ReasoningOutputTokens,
		"total_tokens":             model.AgentUsageTotalTokens(usage),
	}
}

func tokenUsageBreakdownRecordMap(usage *TokenUsageBreakdown) map[string]any {
	if usage == nil {
		return nil
	}
	return map[string]any{
		"input_tokens":             usage.InputTokens,
		"cached_input_tokens":      usage.CachedInputTokens,
		"cache_write_input_tokens": usage.CacheWriteInputTokens,
		"output_tokens":            usage.OutputTokens,
		"reasoning_output_tokens":  usage.ReasoningOutputTokens,
		"total_tokens":             usage.TotalTokens,
	}
}

func tokenUsageBreakdownFromAgentUsage(usage model.AgentUsage) *TokenUsageBreakdown {
	return &TokenUsageBreakdown{
		TotalTokens:           model.AgentUsageTotalTokens(usage),
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
	}
}

func (r *RuntimeRouter) persistLastResponseID(threadID string, result *turn.AgentLoopResult) error {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || result == nil || result.Response == nil {
		return nil
	}
	responseID := strings.TrimSpace(result.Response.ResponseID)
	if responseID == "" {
		return nil
	}
	if record, ok := r.ephemeralThreadRecord(session.ThreadID(threadID), true); ok {
		record.Metadata.LastResponseID = responseID
		r.saveEphemeralThreadRecord(record)
		return nil
	}
	_, err := r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{
		LastResponseID: stringPointerIfNotEmpty(responseID),
	}, true)
	return err
}

// persistCompactTokenStatusFromTokenInfo mirrors Rust SessionState's
// update_token_info_from_usage path for a live turn. The recorder already owns
// the accumulated TokenUsageInfo (including the latest response's reasoning
// accounting), so persist that exact snapshot instead of re-accumulating it.
func (r *RuntimeRouter) persistCompactTokenStatusFromTokenInfo(threadID string, modelID string, params *turn.TurnStartParams, tokenInfo map[string]any) (*compact.TokenStatus, *TokenUsage, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || strings.TrimSpace(threadID) == "" || len(tokenInfo) == 0 {
		return nil, nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, nil, err
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	lastMap, _ := tokenInfo["last_token_usage"].(map[string]any)
	lastMap = cloneAnyMap(lastMap)
	if lastMap == nil {
		lastMap = map[string]any{}
	}
	totalMap, _ := tokenInfo["total_token_usage"].(map[string]any)
	totalMap = cloneAnyMap(totalMap)
	if totalMap == nil {
		totalMap = map[string]any{}
	}
	lastUsage := tokenUsageBreakdownFromMetadata(lastMap)
	if lastUsage == nil {
		lastUsage = &TokenUsageBreakdown{}
	}
	total := tokenUsageBreakdownFromMetadata(totalMap)
	if total == nil {
		total = &TokenUsageBreakdown{}
	}
	window := int64FromAnyValue(tokenInfo["model_context_window"])
	if window <= 0 {
		window = r.effectiveModelContextWindowForModel(modelID, params)
	}
	if window > 0 {
		extra["model_context_window"] = window
	}
	reasoningIncluded := r.modelUsesResponsesLite(modelID)
	if value, ok := tokenInfo["last_usage_includes_reasoning"].(bool); ok {
		reasoningIncluded = value
	}
	extra["token_usage_boundary"] = len(compactItemsFromSessionItems(record.Items))
	extra["server_reasoning_included"] = reasoningIncluded
	statusInfo := map[string]any{
		"total_token_usage":             cloneAnyMapForRouter(totalMap),
		"last_token_usage":              cloneAnyMapForRouter(lastMap),
		"model_context_window":          window,
		"last_usage_includes_reasoning": reasoningIncluded,
	}
	extra["last_token_usage"] = tokenUsageBreakdownMetadataMap(total)
	extra["total_token_usage"] = tokenUsageBreakdownMetadataMap(total)
	extra["token_usage_info"] = statusInfo
	policy := r.compactPolicyForTurn(modelID, params, extra)
	status := compact.Evaluate(policy, int(lastUsage.TotalTokens))
	extra["token_status"] = compactTokenStatusMap(status)
	if policy.Scope == compact.ScopeBodyAfterPrefix && !boolFromAny(extra["auto_compact_window_prefill_server_observed"]) && lastUsage.InputTokens > 0 {
		extra["auto_compact_window_prefill"] = lastUsage.InputTokens
		extra["auto_compact_window_prefill_server_observed"] = true
	}
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
		return &status, &TokenUsage{Total: total, Last: lastUsage, ModelContextWindow: positiveInt64Ptr(window)}, nil
	}
	if _, err := r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true); err != nil {
		return nil, nil, err
	}
	return &status, &TokenUsage{Total: total, Last: lastUsage, ModelContextWindow: positiveInt64Ptr(window)}, nil
}

func (r *RuntimeRouter) persistCompactTokenStatus(threadID string, modelID string, params *turn.TurnStartParams, aggregateUsage model.AgentUsage, lastUsage model.AgentUsage, reportedReasoningIncluded ...*bool) (*compact.TokenStatus, *TokenUsage, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || strings.TrimSpace(threadID) == "" {
		return nil, nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, nil, err
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	policy := r.compactPolicyForTurn(modelID, params, extra)
	status := compact.Evaluate(policy, int(model.AgentUsageTotalTokens(lastUsage)))
	extra["token_status"] = compactTokenStatusMap(status)
	lastMap := tokenUsageMetadataMap(lastUsage)
	total := tokenUsageBreakdownFromMetadata(extra["total_token_usage"])
	if total == nil {
		total = &TokenUsageBreakdown{}
	}
	// Rust records every completed model response. AgentLoopResult.Usage is the
	// sum of those responses, while lastUsage represents the active context.
	addAgentUsageToBreakdown(total, aggregateUsage)
	totalMap := tokenUsageBreakdownMetadataMap(total)
	window := r.effectiveModelContextWindowForModel(modelID, params)
	extra["last_token_usage"] = lastMap
	extra["total_token_usage"] = totalMap
	extra["model_context_window"] = window
	// Rust #58404: the history boundary this server-reported usage covers.
	// The turn's items are already appended and a usage report always covers its
	// own response, so the record length is Rust's `max(last model output item,
	// request input item count)`. Later reads estimate only the items added after
	// it, keeping failed or usage-less output in the estimate.
	// The boundary indexes the model-visible history, not Record.Items: display
	// projections are never sent and therefore never covered by a usage report.
	extra["token_usage_boundary"] = len(compactItemsFromSessionItems(record.Items))
	// Rust #55991 seeds the reasoning-inclusion state from the model's Responses
	// Lite setting before the request and lets a server event override it. A
	// later compaction check reads this value so lite usage is not charged twice.
	serverReasoningIncluded := r.modelUsesResponsesLite(modelID)
	if len(reportedReasoningIncluded) > 0 && reportedReasoningIncluded[0] != nil {
		serverReasoningIncluded = *reportedReasoningIncluded[0]
	}
	extra["server_reasoning_included"] = serverReasoningIncluded
	extra["token_usage_info"] = map[string]any{
		"total_token_usage": totalMap, "last_token_usage": lastMap, "model_context_window": window,
		// Rust #57839: the reasoning-inclusion bit belongs to the saved usage so
		// resume and fork keep this response's accounting decision.
		"last_usage_includes_reasoning": serverReasoningIncluded,
	}
	// BodyAfterPrefix scope: the first server-observed request input in a
	// window becomes the carried-prefix baseline (mirrors Rust
	// ensure_server_observed_prefill_from_usage). Estimates written after
	// compaction are replaced by the next real usage sample.
	if policy.Scope == compact.ScopeBodyAfterPrefix && !boolFromAny(extra["auto_compact_window_prefill_server_observed"]) && lastUsage.InputTokens > 0 {
		extra["auto_compact_window_prefill"] = lastUsage.InputTokens
		extra["auto_compact_window_prefill_server_observed"] = true
	}
	info := &TokenUsage{Total: total, Last: tokenUsageBreakdownFromAgentUsage(lastUsage), ModelContextWindow: positiveInt64Ptr(window)}
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
		return &status, info, nil
	}
	_, err = r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true)
	if err != nil {
		return nil, nil, err
	}
	return &status, info, nil
}

// recomputeCompactedTokenUsage mirrors Rust `Session::recompute_token_usage`
// (core/src/session/mod.rs): installing a compacted history replaces the
// context baseline with a local estimate of the replacement, because the last
// server-reported usage describes the pre-compaction request. Without this the
// next pre-turn check keeps reading the old high-water mark and compacts again
// on every turn.
func (r *RuntimeRouter) recomputeCompactedTokenUsage(record *session.Record, extra map[string]any, modelID string, params *turn.TurnStartParams, baseInstructions string) compact.TokenStatus {
	if record == nil {
		return compact.TokenStatus{}
	}
	if extra == nil {
		extra = map[string]any{}
	}
	if params == nil {
		// A standalone/manual compaction has no replacement turn in flight; the
		// model policy still has to resolve against the thread's own config.
		params = &turn.TurnStartParams{ThreadID: string(record.ID), CWD: record.Metadata.CWD, Model: modelID}
	}
	items := compactItemsFromSessionItems(record.Items)
	baseTokens := 0
	if !compactedHistoryHasRecordedInstructions(record.Items) {
		baseTokens = compact.EstimateTextTokens(strings.TrimSpace(baseInstructions))
	}
	estimated := compact.EstimateTokens(items) + baseTokens
	if estimated < 0 {
		estimated = 0
	}
	lastUsage := tokenUsageMetadataMap(model.AgentUsage{TotalTokens: int64(estimated)})
	extra["last_token_usage"] = lastUsage
	// Rust records the boundary at the replacement's length and marks the local
	// estimate as already covering every retained reasoning item.
	extra["token_usage_boundary"] = len(items)
	extra["server_reasoning_included"] = true
	totalUsage := extra["total_token_usage"]
	window := extra["model_context_window"]
	if modelID = firstNonEmpty(strings.TrimSpace(modelID), record.Metadata.Model); modelID != "" {
		if resolved := r.effectiveModelContextWindowForModel(modelID, params); resolved > 0 {
			window = resolved
			extra["model_context_window"] = resolved
		}
	}
	extra["token_usage_info"] = map[string]any{
		"total_token_usage":             totalUsage,
		"last_token_usage":              lastUsage,
		"model_context_window":          window,
		"last_usage_includes_reasoning": true,
	}
	policy := r.compactPolicyForTurn(modelID, params, extra)
	status := compact.Evaluate(policy, estimated)
	extra["token_status"] = compactTokenStatusMap(status)
	return status
}

// compactedHistoryHasRecordedInstructions mirrors Rust
// `History::estimate_token_count_with_base_instructions`: a window that already
// recorded its tool declarations or base-instruction fragment carries the
// prompt in history, so recomputing must not charge base_instructions again.
func compactedHistoryHasRecordedInstructions(items []session.Item) bool {
	for i := range items {
		item := &items[i]
		if !session.ModelVisibleHistoryItem(item) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(item.Type), "additional_tools") {
			return true
		}
		for _, object := range sessionItemObjects(item) {
			if strings.EqualFold(strings.TrimSpace(stringFromMap(object, "type")), "additional_tools") {
				return true
			}
		}
		for _, kind := range sessionItemContentItemKinds(item) {
			if kind == session.BaseInstructionsContentKind {
				return true
			}
		}
	}
	return false
}

// recordIncompleteResponseUsage mirrors Rust #53670's
// `Session::record_incomplete_response_usage` (core/src/session/mod.rs): the
// usage a terminal incomplete response reported is charged to the thread's
// cumulative total, to the shared rollout budget and to the token-usage
// contributors, while the stored context baseline is deliberately left alone.
// Counting the partial response as a new baseline would double-count its input
// and trigger another compaction on the next turn.
//
// The budget result is swallowed on purpose, like the Rust caller's
// `let _ = ...`: accounting that exhausts the budget must not replace the
// terminal error the turn is already failing with.
func (r *RuntimeRouter) recordIncompleteResponseUsage(threadID string, turnID string, modelID string, params *turn.TurnStartParams, usage model.AgentUsage) {
	if r == nil {
		return
	}
	total := r.accumulateSpendingOnlyTokenUsage(threadID, modelID, params, usage)
	if total == nil {
		return
	}
	// Rust's `record_token_usage_info` hands the freshly accumulated totals to
	// the token-usage contributors.
	if strings.TrimSpace(turnID) != "" {
		r.recordGoalTokenUsageWithDescendants(threadID, turnID, *total)
	}
	if r.chargeIncompleteUsageLikeRust(threadID, turnID, runtimeutil.TokenUsage{
		InputTokens:             usage.InputTokens,
		CachedInputTokens:       usage.CachedInputTokens,
		OutputTokens:            usage.OutputTokens,
		CodexRolloutBudgetUnits: usage.CodexRolloutBudgetUnits,
	}) {
		return
	}
	if budget := r.rolloutBudgetForThread(threadID); budget != nil {
		// Per-response charging, mirroring Rust's `record_rollout_budget_usage`
		// reached from `record_token_usage_info`.
		r.rolloutBudgetCharged.Store(true)
		exhausted, err := budget.RecordUsage(runtimeutil.TokenUsage{
			InputTokens:             usage.InputTokens,
			CachedInputTokens:       usage.CachedInputTokens,
			OutputTokens:            usage.OutputTokens,
			CodexRolloutBudgetUnits: usage.CodexRolloutBudgetUnits,
		})
		if err == nil && exhausted {
			r.rolloutBudgetExhausted.Store(true)
		}
	}
}

// recordIncompleteCompactionUsage mirrors Rust #53670's
// `compact_remote_v2::collect_compaction_output` handling of a terminal
// `response.incomplete` event for compaction requests:
//
//   - Background requests (Rust's `CompactionRequestKind::Background`, i.e. the
//     auto compaction that runs inline with a turn) may only charge the shared
//     rollout budget. They must not publish foreground token usage or move the
//     stored context baseline.
//   - Foreground requests (a standalone/manual compaction) record the reported
//     usage as spending-only, exactly like an incomplete sampling response.
//
// A missing or malformed usage is ignored rather than estimated, and the
// terminal error is never replaced: charging may exhaust the budget, but Rust
// swallows that result with `let _ = ...` (codex-rs/core/src/compact_remote_v2.rs
// :397-420). Go has no `CompactionRequestKind` enum; the trigger is the same
// distinction (manual compaction is the standalone foreground path).
func (r *RuntimeRouter) recordIncompleteCompactionUsage(record *session.Record, request *compact.Request, params *runtimeCompactRequest, err error) {
	if r == nil || request == nil {
		return
	}
	var incomplete model.ResponseIncompleteError
	if !errors.As(err, &incomplete) || incomplete.Usage == nil {
		return
	}
	usage := *incomplete.Usage
	threadID := strings.TrimSpace(request.ThreadID)
	if request.Trigger != compact.TriggerManual {
		r.chargeRolloutBudgetUsage(threadID, request.TurnID, usage)
		return
	}
	modelID := ""
	cwd := ""
	if params != nil {
		modelID = strings.TrimSpace(params.Model)
	}
	if record != nil {
		cwd = strings.TrimSpace(record.Metadata.CWD)
		if modelID == "" {
			modelID = strings.TrimSpace(record.Metadata.Model)
		}
	}
	turnParams := &turn.TurnStartParams{
		ThreadID: threadID,
		CWD:      cwd,
		Model:    modelID,
	}
	r.recordIncompleteResponseUsage(threadID, strings.TrimSpace(request.TurnID), modelID, turnParams, usage)
}

// chargeRolloutBudgetUsage charges one reported response against the shared
// rollout budget, mirroring Rust's `Session::record_rollout_budget_usage`
// reached from the background compaction arm. Budget exhaustion is recorded for
// later reporting but never turned into an error: the caller already holds a
// terminal failure.
func (r *RuntimeRouter) chargeRolloutBudgetUsage(threadID string, turnID string, usage model.AgentUsage) {
	if r == nil {
		return
	}
	if r.chargeIncompleteUsageLikeRust(threadID, turnID, runtimeutil.TokenUsage{
		InputTokens:             usage.InputTokens,
		CachedInputTokens:       usage.CachedInputTokens,
		OutputTokens:            usage.OutputTokens,
		CodexRolloutBudgetUnits: usage.CodexRolloutBudgetUnits,
	}) {
		return
	}
	budget := r.rolloutBudgetForThread(threadID)
	if budget == nil {
		return
	}
	r.rolloutBudgetCharged.Store(true)
	exhausted, err := budget.RecordUsage(runtimeutil.TokenUsage{
		InputTokens:             usage.InputTokens,
		CachedInputTokens:       usage.CachedInputTokens,
		OutputTokens:            usage.OutputTokens,
		CodexRolloutBudgetUnits: usage.CodexRolloutBudgetUnits,
	})
	if err == nil && exhausted {
		r.rolloutBudgetExhausted.Store(true)
	}
}

// accumulateSpendingOnlyTokenUsage adds a reported usage to the thread's
// cumulative total and returns the accumulated usage. It is Go's
// `TokenUsageContext::SpendingOnly` arm of Rust's `record_token_usage_info`
// (core/src/session/mod.rs): only `total_token_usage` moves, so the response is
// charged without becoming the context baseline compaction is evaluated
// against. `last_token_usage`, `auto_compact_window_prefill*` and
// `model_context_window` keep their previous values.
func (r *RuntimeRouter) accumulateSpendingOnlyTokenUsage(threadID string, modelID string, params *turn.TurnStartParams, usage model.AgentUsage) *model.AgentUsage {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	total := tokenUsageBreakdownFromMetadata(extra["total_token_usage"])
	if total == nil {
		total = &TokenUsageBreakdown{}
	}
	addAgentUsageToBreakdown(total, usage)
	totalMap := tokenUsageBreakdownMetadataMap(total)
	extra["total_token_usage"] = totalMap
	info, _ := extra["token_usage_info"].(map[string]any)
	info = cloneAnyMap(info)
	if info == nil {
		info = map[string]any{}
		// A thread that never sampled carries no window yet; Rust seeds the
		// fresh info with the turn's context window.
		if window := r.effectiveModelContextWindowForModel(modelID, params); window > 0 {
			extra["model_context_window"] = window
		}
	}
	info["total_token_usage"] = totalMap
	extra["token_usage_info"] = info
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
	} else if _, err := r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true); err != nil {
		return nil
	}
	accumulated := model.AgentUsage{
		InputTokens:           total.InputTokens,
		CachedInputTokens:     total.CachedInputTokens,
		CacheWriteInputTokens: total.CacheWriteInputTokens,
		OutputTokens:          total.OutputTokens,
		ReasoningOutputTokens: total.ReasoningOutputTokens,
		TotalTokens:           total.TotalTokens,
	}
	return &accumulated
}

func addAgentUsageToBreakdown(total *TokenUsageBreakdown, usage model.AgentUsage) {
	if total == nil {
		return
	}
	total.InputTokens += usage.InputTokens
	total.CachedInputTokens += usage.CachedInputTokens
	total.CacheWriteInputTokens += usage.CacheWriteInputTokens
	total.OutputTokens += usage.OutputTokens
	total.ReasoningOutputTokens += usage.ReasoningOutputTokens
	total.TotalTokens += model.AgentUsageTotalTokens(usage)
}

func tokenUsageBreakdownMetadataMap(usage *TokenUsageBreakdown) map[string]any {
	if usage == nil {
		return nil
	}
	return map[string]any{
		"inputTokens": usage.InputTokens, "cachedInputTokens": usage.CachedInputTokens,
		"cacheWriteInputTokens": usage.CacheWriteInputTokens, "outputTokens": usage.OutputTokens,
		"reasoningOutputTokens": usage.ReasoningOutputTokens, "totalTokens": usage.TotalTokens,
	}
}

func positiveInt64Ptr(value int64) *int64 {
	if value <= 0 {
		return nil
	}
	return &value
}

func (r *RuntimeRouter) effectiveModelContextWindowForModel(modelID string, params *turn.TurnStartParams) int64 {
	cfg, _ := r.effectiveConfigForTurn(params)
	info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
	if info == nil {
		return 0
	}
	window := info.ContextWindow
	if window <= 0 {
		window = info.MaxContextWindow
	}
	percent := info.EffectiveContextWindowPercent
	if percent <= 0 {
		percent = 95
	}
	return window * int64(percent) / 100
}

func lastAgentResponseUsage(result *turn.AgentLoopResult) model.AgentUsage {
	if result == nil {
		return model.AgentUsage{}
	}
	// Use the latest response that reported a usable context count. A later
	// usage-less response (for example a stop or an interrupted follow-up) must
	// not replace the context baseline with zero, and the aggregate Usage field
	// is the sum of all responses in the turn rather than the active context.
	for i := len(result.Responses) - 1; i >= 0; i-- {
		response := result.Responses[i]
		if response == nil {
			continue
		}
		if model.AgentUsageTotalTokens(response.Usage) > 0 {
			return response.Usage
		}
	}
	if result.Response != nil && model.AgentUsageTotalTokens(result.Response.Usage) > 0 {
		return result.Response.Usage
	}
	return result.Usage
}

func isContextWindowExceededError(err error) bool {
	var apiErr *codexapi.APIError
	return errors.As(err, &apiErr) && apiErr != nil && apiErr.Kind == codexapi.ErrorContextWindowExceeded
}

// tokenUsageIncludesReasoning reports whether the saved token usage already
// accounts for retained reasoning. Rust #57839 stores that decision inside
// `token_usage_info.last_usage_includes_reasoning` so a resumed or forked thread
// keeps the accounting instead of re-estimating reasoning it already paid for.
// Go rollouts written before the move kept the same bit next to the usage map
// (`server_reasoning_included`), so those stay honored; a usage record that
// carries neither falls back to Rust's legacy re-estimating count.
func tokenUsageIncludesReasoning(extra map[string]any) bool {
	if info, ok := extra["token_usage_info"].(map[string]any); ok {
		if value, ok := info["last_usage_includes_reasoning"]; ok && value != nil {
			return boolFromAny(value)
		}
	}
	return boolFromAny(extra["server_reasoning_included"])
}

// tokenUsageBoundaryFromMetadata reads the history boundary covered by the last
// server-reported usage (Rust #58404
// `History::last_server_reported_usage_item_count`). A negative value means the
// persisted usage predates the boundary, so the restored-history approximation
// (everything after the last model-generated item) still applies.
func tokenUsageBoundaryFromMetadata(extra map[string]any) int {
	if extra == nil {
		return -1
	}
	raw, ok := extra["token_usage_boundary"]
	if !ok || raw == nil {
		return -1
	}
	boundary := intFromAny(raw)
	if boundary < 0 {
		return -1
	}
	return boundary
}

// inTurnUsageBoundaryLikeRust returns the history boundary covered by the last
// usable usage report in an in-flight turn together with that report's context
// total. Rust records the boundary as `max(last model output item, request input
// item count)` for the response the usage belongs to (#58404), which in the
// merged history is the position just after that response's last item.
func inTurnUsageBoundaryLikeRust(history []compact.Item, result *turn.AgentLoopResult) (int, int, bool) {
	if result == nil || len(result.Responses) == 0 {
		return 0, 0, false
	}
	for i := len(result.Responses) - 1; i >= 0; i-- {
		response := result.Responses[i]
		if response == nil {
			continue
		}
		total := int(model.AgentUsageTotalTokens(response.Usage))
		if total <= 0 {
			continue
		}
		ids := make(map[string]struct{}, len(response.Items))
		for j := range response.Items {
			if id := strings.TrimSpace(response.Items[j].ID); id != "" {
				ids[id] = struct{}{}
			}
		}
		if len(ids) == 0 {
			continue
		}
		last := -1
		for k := range history {
			if history[k].ID == "" {
				continue
			}
			if _, ok := ids[history[k].ID]; ok && k > last {
				last = k
			}
		}
		if last < 0 {
			continue
		}
		return last + 1, total, true
	}
	return 0, 0, false
}

// midTurnActiveContextTokensLikeRust estimates the active context for a response
// that reported no usable usage. The last usable report in the turn (or the
// persisted one) sets the baseline, and only items recorded after its boundary
// are estimated, mirroring Rust #58404 `Session::get_total_token_usage`.
func midTurnActiveContextTokensLikeRust(history []compact.Item, result *turn.AgentLoopResult, extra map[string]any) int {
	includesReasoning := tokenUsageIncludesReasoning(extra)
	if boundary, lastTotal, ok := inTurnUsageBoundaryLikeRust(history, result); ok {
		return compact.EstimateActiveContextTokensWithUsageBoundary(history, lastTotal, includesReasoning, boundary)
	}
	lastTotal := 0
	if usage, ok := extra["last_token_usage"].(map[string]any); ok {
		lastTotal = intFromAny(firstMapValue(usage, "totalTokens", "total_tokens"))
	}
	if lastTotal <= 0 {
		// No usable usage report exists yet, so every retained item is estimated.
		return compact.EstimateTokens(history)
	}
	return compact.EstimateActiveContextTokensWithUsageBoundary(history, lastTotal, includesReasoning, usageBoundaryForHistory(extra, history))
}

// usageBoundaryForHistory translates a persisted usage boundary onto the
// model-visible history. Builds before the display-item filter recorded the
// boundary as a raw Record.Items index; when it exceeds the filtered length the
// two indexes cannot be reconciled, so fall back to Rust's restored-history
// approximation (estimate everything after the last model-generated item)
// instead of treating every item as already covered by the usage report.
func usageBoundaryForHistory(extra map[string]any, history []compact.Item) int {
	boundary := tokenUsageBoundaryFromMetadata(extra)
	if boundary > len(history) {
		return -1
	}
	return boundary
}

func (r *RuntimeRouter) compactTokenStatusForThread(threadID string) compact.TokenStatus {
	if r == nil {
		return compact.TokenStatus{}
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return compact.TokenStatus{}
	}
	return compactTokenStatusFromMetadata(record.Metadata.Extra)
}

func (r *RuntimeRouter) compactTokenStatusForTurn(threadID string, modelID string, params *turn.TurnStartParams) compact.TokenStatus {
	return r.compactTokenStatusForTurnWithPolicy(threadID, modelID, params, nil)
}

func (r *RuntimeRouter) compactTokenStatusForTurnWithPolicy(threadID string, modelID string, params *turn.TurnStartParams, adjust func(compact.Policy) compact.Policy) compact.TokenStatus {
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return compact.TokenStatus{}
	}
	extra := record.Metadata.Extra
	stored := compactTokenStatusFromMetadata(extra)
	active := stored.ActiveContextTokens
	if usage, ok := extra["last_token_usage"].(map[string]any); ok {
		// Threads may carry usage persisted by the exec runner (snake_case)
		// or by the runtime (camelCase); accept both like execStoredTokenUsage.
		active = intFromAny(firstMapValue(usage, "totalTokens", "total_tokens"))
	}
	// Resumed threads may predate token usage persistence. Rust derives the
	// current context from the loaded session, so estimate it from history
	// instead of treating the resumed context as zero.
	if active <= 0 {
		active = compact.EstimateTokens(compactItemsFromSessionItems(record.Items))
	} else {
		// Rust adds an estimate of any local items recorded after the last
		// model-generated item (for example a persisted prompt from an
		// interrupted turn). Retained reasoning is only re-estimated when the
		// last sampling request did not report that the server already includes
		// it (Rust #55991).
		history := compactItemsFromSessionItems(record.Items)
		active = compact.EstimateActiveContextTokensWithUsageBoundary(
			history, active, tokenUsageIncludesReasoning(extra),
			usageBoundaryForHistory(extra, history))
	}
	policy := r.compactPolicyForTurn(modelID, params, extra)
	if adjust != nil {
		policy = adjust(policy)
	}
	if policy.Scope == compact.ScopeBodyAfterPrefix && policy.PrefillTokens <= 0 {
		// Rust estimates the carried prefix from the resumed history when no
		// server-observed baseline exists yet for the current window.
		policy.PrefillTokens = compact.EstimateTokens(compactItemsFromSessionItems(record.Items))
	}
	status := compact.Evaluate(policy, active)
	if stored.ShouldCompact && stored.Reason == compact.ReasonContextWindowExceeded {
		// The last successful sampling request may report fewer tokens than the
		// rejected request that triggered the overflow. Keep the recovery marker
		// until a successful compaction or context reset clears it, otherwise the
		// next turn skips the pre-turn compaction and can overflow again.
		status.ShouldCompact = true
		status.Reason = compact.ReasonContextWindowExceeded
		status.NewContextWindowRequired = true
	}
	return status
}

// compactPolicyForTurn mirrors Rust ModelInfo::auto_compact_token_limit and
// TurnContext::model_context_window. Explicit config overrides the catalog
// auto-compact limit; the model's resolved window still supplies the hard cap.
func (r *RuntimeRouter) compactPolicyForTurn(modelID string, params *turn.TurnStartParams, extra map[string]any) compact.Policy {
	cfg, _ := r.effectiveConfigForTurn(params)
	info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
	policy := compact.Policy{Enabled: true, FallbackBufferTokens: intFromAny(extra["auto_compact_fallback_buffer_tokens"])}
	if info == nil {
		return policy
	}
	resolvedWindow := info.ContextWindow
	if resolvedWindow <= 0 {
		resolvedWindow = info.MaxContextWindow
	}
	if resolvedWindow > 0 {
		percent := info.EffectiveContextWindowPercent
		if percent <= 0 {
			percent = 95
		}
		policy.WindowTokens = int(resolvedWindow * int64(percent) / 100)
		policy.TokenLimit = int(resolvedWindow * 9 / 10)
	}
	if info.AutoCompactTokenLimit > 0 && (policy.TokenLimit == 0 || info.AutoCompactTokenLimit < int64(policy.TokenLimit)) {
		policy.TokenLimit = int(info.AutoCompactTokenLimit)
	}
	if cfg != nil {
		if limit := intFromAny(cfg.Values["model_auto_compact_token_limit"]); limit > 0 {
			policy.TokenLimit = limit
		}
		if stringConfigValue(cfg, "model_auto_compact_token_limit_scope") == string(AutoCompactTokenLimitScopeBodyAfterPrefix) {
			policy.Scope = compact.ScopeBodyAfterPrefix
			if prefill := intFromAny(extra["auto_compact_window_prefill"]); prefill > 0 {
				policy.PrefillTokens = prefill
			}
		}
	}
	// Turn config overrides are authoritative even when the loaded config
	// snapshot does not carry them (for example an empty CODEX_HOME).
	if params != nil {
		if limit := intFromAny(params.Config["model_auto_compact_token_limit"]); limit > 0 {
			policy.TokenLimit = limit
		}
		if stringFromAny(params.Config["model_auto_compact_token_limit_scope"]) == string(AutoCompactTokenLimitScopeBodyAfterPrefix) {
			policy.Scope = compact.ScopeBodyAfterPrefix
			if prefill := intFromAny(extra["auto_compact_window_prefill"]); prefill > 0 {
				policy.PrefillTokens = prefill
			}
		}
	}
	return policy
}

// compactionHistoryTokenBudget resolves the history budget for the model that
// will summarize the thread. Rust bounds the same request against the step's
// context window; Go's estimator also needs a reserve for the request prefix.
func (r *RuntimeRouter) compactionHistoryTokenBudget(record *session.Record, params *runtimeCompactRequest) int {
	if r == nil || record == nil {
		return 0
	}
	modelID := firstNonEmpty(strings.TrimSpace(params.Model), strings.TrimSpace(record.Metadata.Model))
	if modelID == "" {
		return 0
	}
	turnParams := &turn.TurnStartParams{
		ThreadID: string(record.ID),
		CWD:      strings.TrimSpace(record.Metadata.CWD),
		Model:    modelID,
	}
	if active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, params.TurnID); active != nil && active.Params != nil {
		// Turn-scoped model_context_window overrides are authoritative for the
		// attempt, even when they are not present in the loaded config snapshot.
		turnParams.Config = active.Params.Config
	}
	cfg, err := r.effectiveConfigForTurn(turnParams)
	if err != nil {
		cfg = nil
	}
	return compactionHistoryTokenBudget(r.modelInfoForRuntimeWithConfig(modelID, cfg))
}

func compactionHistoryTokenBudget(info *model.ModelInfo) int {
	if info == nil {
		return 0
	}
	window := info.ContextWindow
	if window <= 0 {
		window = info.MaxContextWindow
	}
	if window <= 0 {
		return 0
	}
	percent := info.EffectiveContextWindowPercent
	if percent <= 0 {
		percent = 95
	}
	usable := int(window * int64(percent) / 100)
	if usable <= 0 {
		return 0
	}
	// Keep an eighth of the usable window for everything that is not replayed
	// conversation history.
	return usable * 7 / 8
}

func (r *RuntimeRouter) persistContextWindowExceededStatus(threadID string) error {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return err
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	status := compactTokenStatusFromMetadata(extra)
	status.ShouldCompact = true
	status.Reason = compact.ReasonContextWindowExceeded
	status.NewContextWindowRequired = true
	extra["token_status"] = compactTokenStatusMap(status)
	record.Metadata.Extra = extra
	if runtimeRecordEphemeral(record) {
		r.saveEphemeralThreadRecord(record)
		return nil
	}
	return r.runtimeSaveThreadRecord(record)
}

func (r *RuntimeRouter) recordAutoCompactFallbackPrompt(threadID string, turnID string, status *compact.TokenStatus) (bool, error) {
	if r == nil || status == nil || status.ShouldCompact || status.BaseWindowTokensRemaining == nil || *status.BaseWindowTokensRemaining != 0 {
		return false, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return false, err
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	prompt := strings.TrimSpace(stringFromAny(extra["auto_compact_fallback_prompt"]))
	if prompt == "" || boolFromAny(extra["auto_compact_fallback_delivered"]) {
		return false, nil
	}
	now := time.Now().UTC()
	item := session.Item{
		ID: "auto-compact-fallback-" + safeIdentifier(turnID), Type: "message", Role: "developer", Text: prompt, CreatedAt: now,
		Metadata: map[string]any{"turnId": turnID, "kind": "auto_compact_fallback_prompt"},
	}
	record.Items = append(record.Items, item)
	extra["auto_compact_fallback_delivered"] = true
	record.Metadata.Extra = extra
	if runtimeRecordEphemeral(record) {
		r.saveEphemeralThreadRecord(record)
		return true, nil
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return false, err
	}
	_ = r.services.ThreadRouter.appendThreadRollout(record.ID, []session.Item{item}, now)
	return true, nil
}

// persistCompactionFailure records a failed automatic compaction on the thread
// metadata so the failure is observable and the next turn still re-attempts
// compaction. Errors are best-effort: the thread store may be unavailable.
func (r *RuntimeRouter) persistCompactionFailure(threadID string, compactErr error) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return
	}
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	extra["compaction_error"] = compactErr.Error()
	extra["compaction_error_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	status := compactTokenStatusFromMetadata(extra)
	status.ShouldCompact = true
	status.NewContextWindowRequired = true
	extra["token_status"] = compactTokenStatusMap(status)
	record.Metadata.Extra = extra
	if runtimeRecordEphemeral(record) {
		r.saveEphemeralThreadRecord(record)
		return
	}
	_, _ = r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true)
}

type runtimeCompactRequest struct {
	ThreadID     string
	TurnID       string
	ConnectionID string
	Trigger      compact.Trigger
	Reason       compact.Reason
	Phase        compact.Phase
	Prompt       string
	// Model overrides the compaction model. Rust runs the pre-turn
	// previous-model compaction against the previous model's step context, so the
	// attempt must not use the thread's newly selected model (#46324).
	Model string
	// CyberAccessProgram fixes the compaction attempt's program. Rust compacts
	// with the model/program pair of the turn whose context drives the attempt
	// (#48224): the previous-model attempt carries the previous turn's program
	// (including an absent one), while a nil value resolves the thread's latest
	// turn context.
	CyberAccessProgram *string
	// RemoteOnly surfaces a failed remote attempt instead of summarizing locally,
	// which is what lets the previous-model compaction retry with the selected
	// model (Rust's V2 auto-compaction path has no local fallback, #46324).
	RemoteOnly                bool
	ActiveContextTokensBefore int64
	PendingUserTextTokens     int
	skipBackground            bool
	// History overrides the persisted thread history for mid-turn
	// compaction, which must include the items accumulated by the current
	// turn before they are persisted.
	History []compact.Item
	// BaseInstructions and WindowModel carry the active step's latest model
	// context into the replacement incremental-tools window (#53872).
	BaseInstructions *string
	WindowModel      string
	// ReplacementParams, ReplacementModel and ReplacementCyberAccessProgram
	// describe the context the replacement history belongs to. They can differ
	// from the model that summarizes: a previous-model compaction still installs
	// the selected model's refreshed context (Rust #51117).
	ReplacementParams             *turn.TurnStartParams
	ReplacementModel              string
	ReplacementCyberAccessProgram *string
}

func (r *RuntimeRouter) compactThread(ctx context.Context, params *runtimeCompactRequest) (*ContextCompactedNotification, error) {
	notification, _, err := r.compactThreadWithHistory(ctx, params, nil)
	return notification, err
}

func (r *RuntimeRouter) compactThreadWithHistory(ctx context.Context, params *runtimeCompactRequest, historyOverride []compact.Item) (*ContextCompactedNotification, []session.Item, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || params == nil || strings.TrimSpace(params.ThreadID) == "" {
		return nil, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil || record == nil {
		return nil, nil, err
	}
	startedAt := time.Now().UTC()
	activeContextTokensBefore := params.ActiveContextTokensBefore
	if activeContextTokensBefore <= 0 {
		// Capture the pre-replacement baseline before recompute_token_usage
		// installs the compacted estimate on the record.
		activeContextTokensBefore = compactionAnalyticsActiveContextTokensFromRecord(record)
	}
	historyProvided := len(historyOverride) > 0 || len(params.History) > 0
	history := compact.CloneItems(historyOverride)
	if len(history) == 0 {
		history = compact.CloneItems(params.History)
	}
	if len(history) == 0 {
		history = compact.CloneItems(compactItemsFromSessionItems(record.Items))
	}
	request := &compact.Request{
		ThreadID:             strings.TrimSpace(params.ThreadID),
		TurnID:               strings.TrimSpace(params.TurnID),
		Trigger:              params.Trigger,
		Reason:               params.Reason,
		Phase:                params.Phase,
		Prompt:               strings.TrimSpace(params.Prompt),
		History:              history,
		StartedAt:            startedAt,
		HistoryStartSequence: r.compactionHistoryStartSequence(params.ThreadID, params.TurnID),
		RemoteProtocol:       r.compactProtocolForRecord(record),
	}
	if request.Trigger == "" {
		request.Trigger = compact.TriggerManual
	}
	if request.Reason == "" {
		request.Reason = compact.ReasonUserRequested
	}
	if request.Phase == "" {
		request.Phase = compact.PhaseStandaloneTurn
	}
	if request.TurnID == "" {
		request.TurnID = string(newThreadID())
	}
	// Rust core/src/compact.rs: an unset prompt falls back to the configured
	// compact prompt (config value or experimental compact prompt file).
	if strings.TrimSpace(request.Prompt) == "" {
		prompt, promptErr := r.compactPromptForRecord(record)
		if promptErr != nil {
			return nil, nil, promptErr
		}
		request.Prompt = prompt
	}
	// Compaction replays history through the same model window as a sampling
	// request, so an unbounded history can overflow while it is being
	// summarized. Bound the history to the compaction model's usable window and
	// leave headroom for the compaction instructions, prompt, tool-call
	// metadata and response framing.
	request.MaxHistoryTokens = r.compactionHistoryTokenBudget(record, params)
	replacementContext, err := r.buildCompactionReplacementContext(ctx, params, record)
	if err != nil {
		r.emitCompactionAnalyticsEvent(ctx, params.ConnectionID, record, request, nil, err, startedAt, time.Now().UTC(), activeContextTokensBefore)
		return nil, nil, err
	}
	if replacementContext != nil && replacementContext.Record != nil {
		record = replacementContext.Record
		// Rust #59531: rendering the replacement context waits on the host-owned
		// V2 roster read, and only then allocates the new window. Re-read the
		// window's history after that wait so a concurrent history replacement
		// invalidates a prepared compaction candidate instead of letting it
		// install a stale prefix over the newer history.
		if !historyProvided {
			history = compact.CloneItems(compactItemsFromSessionItems(record.Items))
			request.History = compact.CloneItems(history)
		}
	}
	hookCtx := r.compactHookContext(record, request)
	initialContext, err := r.runPreCompactHooks(ctx, hookCtx)
	if err != nil {
		r.emitCompactionAnalyticsEvent(ctx, params.ConnectionID, record, request, nil, err, startedAt, time.Now().UTC(), activeContextTokensBefore)
		return nil, nil, err
	}
	if replacementContext != nil {
		initialContext = append(append([]compact.Item(nil), replacementContext.Items...), initialContext...)
	}
	compactionItem := session.Item{
		ID:        string(newThreadID()),
		Type:      "contextCompaction",
		CreatedAt: startedAt,
		Metadata: appTurnMetadata(request.TurnID, map[string]any{
			"kind":    "context_compaction",
			"compact": true,
		}),
	}
	r.notifyContextCompactionItemStarted(request.ThreadID, request.TurnID, compactionItem)
	var backgroundCandidate *backgroundCompactionCandidate
	// Rust `async_compaction::take_ready` / `wait_for_pending` consult
	// `enabled(sess, turn_context)`, so a thread that disables automatic
	// compaction (#65473) never installs a speculative result.
	if !params.skipBackground && r.threads != nil && threadAllowsAutoCompaction(record) {
		if state := r.threads.existingAsyncCompactionState(request.ThreadID); state != nil {
			modelSlug := firstNonEmpty(strings.TrimSpace(params.Model), strings.TrimSpace(record.Metadata.Model))
			compactionHash := r.modelCompHash(modelSlug)
			authOwner := r.authOwnerRevisionSnapshot()
			candidate := state.TakeReady(history, modelSlug, compactionHash, authOwner)
			if candidate == nil && ctx.Err() == nil {
				candidate = state.WaitForPending(ctx, history, modelSlug, compactionHash, authOwner)
			}
			if installed, ok := installBackgroundCompactionCandidate(history, candidate, initialContext, authOwner); ok && len(installed) > 0 {
				backgroundCandidate = candidate
			}
		}
	}
	// Rust #59234: an upload that expired since it was recorded cannot reach
	// Responses. Only an authoritative negative availability check removes it.
	request.History = r.projectUnavailableAudioForCompaction(request.History)
	baseInstructions := ""
	if params.BaseInstructions != nil {
		baseInstructions = *params.BaseInstructions
	}
	now := time.Now().UTC()
	// Rust #51188 (`compact::assemble_compaction_history`): the replaced
	// window's recorded declaration prefix (the `additional_tools` catalog plus
	// the base-instruction developer message) opens the rebuilt history, ahead
	// of the compaction summary and the window's first user message. Capture it
	// from the history being replaced before the replacement overwrites it.
	declarationPrefix := incrementalDeclarationPrefixItems(record.Items)
	if replacementContext != nil {
		declarationPrefix = incrementalDeclarationPrefixItems(sessionItemsFromCompactItems(initialContext, now))
	}
	var compacted *compact.Result
	if backgroundCandidate != nil {
		compacted = backgroundCandidate.Result
	} else {
		baseRunner := r.compactRunnerForRecord(record, request, params.Model, r.compactProgramForAttempt(params, record), r.capturedRequestCountryForTurn(params.ThreadID, request.TurnID), "", model.SamplingKindForegroundCompaction)
		cfg, _ := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: params.ThreadID, CWD: strings.TrimSpace(record.Metadata.CWD), Model: firstNonEmpty(params.Model, record.Metadata.Model)})
		remoteOptions := &compact.RemoteOptions{
			Runner:               baseRunner,
			MaxSummaryChars:      4000,
			InitialContext:       initialContext,
			InjectBeforeLastUser: true,
			// A real runner that fails or an explicitly remote-only attempt must
			// surface the error. Only legacy hosts without any agent runner keep
			// the old local string helper compatibility path.
			FallbackToLocal:    !params.RemoteOnly && baseRunner == nil,
			FeatureSettings:    nil,
			FileAudioDurations: r.compactFileAudioDurations(params.ThreadID),
		}
		if cfg != nil {
			remoteOptions.FeatureSettings = cfg.FeatureSettings()
		}
		switch {
		case baseRunner == nil:
			remoteOptions.Runner = nil
			if request.RemoteProtocol == compact.RemoteCompactionV2 && !params.RemoteOnly {
				// No model runner is configured for this legacy host, so the
				// attempt uses the local helper rather than remote V2.
				request.RemoteProtocol = compact.RemoteCompactionUnsupported
			}
		case request.RemoteProtocol != compact.RemoteCompactionV2:
			// Unsupported custom providers take Rust's local model-summarization
			// path, not the string-concatenation fallback.
			if runner, ok := baseRunner.(*agentCompactRunner); ok {
				runner.activeContextIDs = r.activeAdditionalContextIDs(params.ThreadID)
				remoteOptions.Runner = nil
				remoteOptions.LocalModelRunner = &localModelCompactRunner{runner: runner}
			}
		default:
			if runner, ok := baseRunner.(*agentCompactRunner); ok {
				runner.activeContextIDs = r.activeAdditionalContextIDs(params.ThreadID)
			}
		}
		compactionRateLimits := func(snapshot *model.ResponsesRateLimitSnapshot) {
			if snapshot == nil {
				return
			}
			merged := r.applyRuntimeRateLimits(request.ThreadID, request.TurnID, snapshot)
			r.emitCompactionTokenCount(request.ThreadID, request.TurnID, params, merged, startedAt)
		}
		if runner, ok := baseRunner.(*agentCompactRunner); ok {
			runner.onRateLimits = compactionRateLimits
		}
		var interrupt *turn.SamplingInterrupt
		if active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, params.TurnID); active != nil {
			interrupt = active.SamplingInterrupt
		}
		if interrupt != nil {
			if _, registerErr := interrupt.Register(ctx, params.TurnID, nil); registerErr != nil {
				return nil, nil, registerErr
			}
			defer interrupt.Unregister()
		}
		compacted, err = compact.CompactRemotely(ctx, request, remoteOptions)
		// Audio rejection retries (combined budget up to three, single file at
		// most once) are owned by the remote runner's exact submitted snapshot.
		// Retrying again here would stack a second attempt on the same failure.
	}
	if err != nil {
		// Rust #53670: a terminal response.incomplete from the compaction
		// request still reports usage. Charge it (budget-only for background
		// auto compaction) before the original error is returned.
		r.recordIncompleteCompactionUsage(record, request, params, err)
		r.emitCompactionAnalyticsEvent(ctx, params.ConnectionID, record, request, nil, err, startedAt, time.Now().UTC(), activeContextTokensBefore)
		return nil, nil, err
	}
	if compacted == nil || !compacted.Succeeded() {
		return nil, nil, fmt.Errorf("context compaction did not produce a replacement history")
	}
	if len(compacted.NewHistory) == 0 {
		return nil, nil, fmt.Errorf("context compaction returned an empty replacement history")
	}
	// Rust `drain_to_completed` records the compaction response's output items
	// (marked compaction_output) and its TokenUsageRecord before the persistence
	// checkpoint. Group-1 token_count is emitted immediately when a rate-limit
	// event arrives; group-2 carries the compaction response's own usage.
	compactionUsage := compactUsageToAgentUsage(compacted.Usage)
	var compactionUsageRecord *rollout.TokenUsageRecord
	var compactionTokenInfo map[string]any
	if len(compacted.ResponseItems) > 0 || compactUsageHasTokens(compactionUsage) {
		compactionUsageRecord, compactionTokenInfo = r.recordCompactionResponseOutputs(request.ThreadID, request.TurnID, compacted, compactionUsage, startedAt)
	}
	if merged, ok := r.latestRuntimeRateLimits(request.ThreadID); ok {
		r.emitCompactionTokenCount(request.ThreadID, request.TurnID, params, merged, startedAt)
	}
	if compactionTokenInfo != nil {
		r.emitCompactionTokenState(request.ThreadID, request.TurnID, compactionTokenInfo, compactionUsageRecord)
	}
	if strings.TrimSpace(compacted.CompactionModelHash) == "" {
		compacted.CompactionModelHash = r.modelCompHash(firstNonEmpty(strings.TrimSpace(params.Model), strings.TrimSpace(record.Metadata.Model)))
	}
	compactionModelID := firstNonEmpty(params.WindowModel, record.Metadata.Model)
	compactionParams := params.ReplacementParams
	if compactionParams == nil {
		compactionParams = &turn.TurnStartParams{ThreadID: request.ThreadID, CWD: record.Metadata.CWD, Model: compactionModelID}
	}
	compactionPolicy := r.compactPolicyForTurn(compactionModelID, compactionParams, record.Metadata.Extra)
	compactionModelWindow := r.effectiveModelContextWindowForModel(compactionModelID, compactionParams)
	r.captureGuardianReviewHistory(request.ThreadID, record.Items)
	compactionItem.CreatedAt = now
	var installedRecord *session.Record
	var installedHistory []session.Item
	var installedWindowIDs autoCompactWindowIDs
	var installedWindowNumber uint64
	var usedBackground bool
	var windowAdvanced bool
	var staleCandidate bool
	var fallbackHistory []compact.Item
	var windowSnapshot *autoCompactWindowSnapshot
	installErr := func() error {
		_, ok, err := r.runtimeMutateThreadRecord(session.ThreadID(request.ThreadID), func(target *session.Record) (bool, error) {
			current := compactionLiveHistoryForInstall(target.Items, history, historyProvided)
			if backgroundCandidate != nil {
				authOwner := r.authOwnerRevisionSnapshot()
				if !backgroundPrefixMatches(current, backgroundCandidate.Prefix) ||
					(backgroundCandidate.Prefix.AuthOwnerGeneration != nil && *backgroundCandidate.Prefix.AuthOwnerGeneration != authOwner) {
					staleCandidate = true
					fallbackHistory = append([]compact.Item(nil), current...)
					return false, nil
				}
				usedBackground = true
			}
			windowNumber, windowIDs, snapshot := r.advanceAutoCompactWindowForMutation(request.ThreadID)
			windowSnapshot = &snapshot
			windowAdvanced = true
			var freshItem *session.Item
			if replacementContext != nil && replacementContext.PreparedWindowHint != nil {
				agentName := "/root"
				if path := strings.TrimSpace(target.Metadata.AgentPath); path != "" {
					agentName = path
				}
				if hint := replacementContext.PreparedWindowHint.withAgentName(agentName).render(windowIDs); hint != nil {
					if rendered, convErr := compactItemsFromInputItems([]any{hint}, request.TurnID, now); convErr == nil && len(rendered) == 1 {
						freshItem = &session.Item{}
						converted := sessionItemsFromCompactItems(rendered, now)
						if len(converted) == 1 {
							*freshItem = converted[0]
						}
					}
				}
			}
			var replacementHistory []compact.Item
			if backgroundCandidate != nil {
				initial := stripContextWindowHints(initialContext)
				if freshItem != nil {
					initial = insertContextWindowHint(initial, compactItemsFromSessionItems([]session.Item{*freshItem}), replacementContext.PreparedWindowHintIndex)
				}
				replacementHistory = compact.InstallCompactedHistoryPrefix(current, compact.CloneItems(backgroundCandidate.Result.NewHistory), backgroundCandidate.Prefix, nil, initial)
			} else {
				// A fresh replacement is built from current context with the hint
				// rendered only now, after the new window identity exists.
				replacement := compact.CloneItems(compacted.NewHistory)
				if freshItem != nil {
					replacement = replaceOrInsertContextWindowHint(replacement, compactItemsFromSessionItems([]session.Item{*freshItem}))
				} else {
					replacement = stripContextWindowHints(replacement)
				}
				items := sessionItemsFromCompactItems(replacement, now)
				items = retainGoalInstructionsAcrossCompaction(items, target.Items, userGoalInstructionIDs(history))
				replacementHistory = compactItemsFromSessionItems(items)
			}
			replacementHistory = insertRestoredCompactionContext(r, request.ThreadID, current, backgroundCandidate, replacementHistory)
			installed := sessionItemsFromCompactItems(replacementHistory, now)
			stampCompactionItemsTurnIDIfMissing(installed, request.TurnID)
			session.CheckpointSampling(installed, target.Items)
			target.Items = append(append([]session.Item(nil), installed...), compactionItem)
			if metadataErr := applyCompactionRecordMetadata(target, replacementContext, compacted, request, params, now, compactionTokenInfo, compactionUsageRecord, compactionPolicy, compactionModelWindow, windowNumber, windowIDs, declarationPrefix, baseInstructions); metadataErr != nil {
				return false, metadataErr
			}
			// A compacted replacement is a complete model-visible history. For a
			// reference-backed fork, persist it as the child's own history instead
			// of letting saveLocked strip the new replacement behind the old
			// inherited item prefix. Preserve ForkedFromID and the window lineage.
			target.HistoryBase = nil
			target.InheritedItems = 0
			target.InheritedTurns = 0
			if target.Metadata.Extra != nil {
				delete(target.Metadata.Extra, "history_base")
				delete(target.Metadata.Extra, "last_inherited_turn_id")
			}
			installedRecord = target
			installedHistory = installed
			installedWindowIDs = windowIDs
			installedWindowNumber = windowNumber
			return true, nil
		})
		if err != nil {
			return err
		}
		if !ok {
			// A background candidate may become stale between TakeReady and this
			// locked install. The closure already recorded the replacement history
			// for a foreground retry; return no error so the caller can run it.
			if staleCandidate {
				return nil
			}
			return fmt.Errorf("%w: failed to install compaction replacement", compact.ErrInvalidCompaction)
		}
		return nil
	}()
	if installErr != nil {
		if windowAdvanced && windowSnapshot != nil {
			r.restoreAutoCompactWindowSnapshot(request.ThreadID, *windowSnapshot)
		}
		return nil, nil, installErr
	}
	if installedRecord == nil {
		if staleCandidate && backgroundCandidate != nil {
			// The candidate became stale between TakeReady and the locked
			// install. Try the foreground path without reusing it, preserving
			// the merged live history captured under the mutation lock.
			followup := *params
			followup.skipBackground = true
			followup.History = fallbackHistory
			return r.compactThreadWithHistory(ctx, &followup, nil)
		}
		if windowAdvanced && windowSnapshot != nil {
			r.restoreAutoCompactWindowSnapshot(request.ThreadID, *windowSnapshot)
		}
		return nil, nil, fmt.Errorf("%w: failed to install compaction replacement", compact.ErrInvalidCompaction)
	}
	record = installedRecord
	compactedItems := installedHistory
	// A successful history replacement invalidates the prior reasoning-removal
	// report even if a post-compact hook later interrupts the turn.
	r.clearSamplingCOTRemoved(request.ThreadID)
	compactedMessage := strings.TrimSpace(compacted.Summary)
	if compactedMessage != "" && !strings.HasPrefix(compactedMessage, compact.SummaryPrefix+"\n") {
		compactedMessage = compact.SummaryPrefix + "\n" + compactedMessage
	}
	if rolloutErr := r.appendRuntimeCompactedWithWindow(request.ThreadID, request.TurnID, compactedMessage, compactedItems, compacted.ResponseID, now, installedWindowNumber, installedWindowIDs); rolloutErr != nil {
		slog.Warn("failed to persist compaction checkpoint to rollout", "thread_id", request.ThreadID, "turn_id", request.TurnID, "phase", request.Phase, "item_count", len(record.Items), "error", rolloutErr)
	}
	if replacementContext != nil {
		if rolloutErr := r.appendRuntimeCompactionBaseline(request.ThreadID, record.Metadata.WorldState, replacementContext.TurnContext, replacementContext.TurnContextPayload, now); rolloutErr != nil {
			slog.Warn("failed to persist compaction baseline to rollout", "thread_id", request.ThreadID, "turn_id", request.TurnID, "phase", request.Phase, "error", rolloutErr)
		}
	}
	// Rust's compaction checkpoint emits the applied thread settings and a
	// fresh token_count (with the locally estimated last usage) right after the
	// replacement world-state/turn-context baseline.
	if replacementContext != nil {
		r.checkpointThreadSettings(request.ThreadID)
		info, latest := r.appendCompactedTokenCount(request.ThreadID, record, replacementContext, params, startedAt, now)
		if rec := r.activeTurnRecorder(request.ThreadID, request.TurnID); rec != nil {
			rec.setTokenState(info, latest)
		}
	} else {
		r.checkpointThreadSettings(request.ThreadID)
		info, latest := r.appendCompactedTokenCount(request.ThreadID, record, nil, params, startedAt, now)
		if rec := r.activeTurnRecorder(request.ThreadID, request.TurnID); rec != nil {
			rec.setTokenState(info, latest)
		}
	}
	r.notifyContextCompactionItemCompleted(request.ThreadID, request.TurnID, compactionItem, startedAt)
	// Rust runs post-compact hooks after the replacement history, rollout
	// checkpoint, baseline, and token usage have all been persisted. A stopped
	// hook reports an error but never rolls back the installed replacement.
	if err := r.runPostCompactHooksUnlessInterrupted(ctx, hookCtx, params.ThreadID, params.TurnID); err != nil {
		r.emitCompactionAnalyticsEvent(ctx, params.ConnectionID, record, request, compacted, err, startedAt, time.Now().UTC(), activeContextTokensBefore)
		return nil, nil, err
	}
	r.emitCompactionAnalyticsEvent(ctx, params.ConnectionID, record, request, compacted, nil, startedAt, now, activeContextTokensBefore)
	// Rust c2bcb9a26b: restart Guardian review sessions after parent history
	// rewrites, seeding them with the latest reusable compaction when the
	// guardian_reuse_parent_compaction feature is enabled.
	r.resetGuardianAfterParentCompaction(request.ThreadID, compacted)
	// Rust #43796: a successful compaction retires the request-effort baseline so
	// the next sampling request re-establishes the selected effort without a
	// redundant configuration update.
	r.markReasoningEffortPinCompacted(request.ThreadID)
	if usedBackground && params.PendingUserTextTokens > 0 {
		status := r.compactTokenStatusForTurn(request.ThreadID, params.WindowModel, params.ReplacementParams)
		windowLimit := r.compactPolicyForTurn(params.WindowModel, params.ReplacementParams, record.Metadata.Extra).WindowTokens
		if status.ShouldCompact || pendingInputReachesCompactionLimit(status, windowLimit, params.PendingUserTextTokens, true) {
			followup := *params
			followup.skipBackground = true
			followup.ActiveContextTokensBefore = int64(status.ActiveContextTokens)
			// The retry must compact the freshly installed replacement window,
			// not the stale pre-compaction mid-turn history snapshot.
			followup.History = nil
			return r.compactThreadWithHistory(ctx, &followup, nil)
		}
	}
	return &ContextCompactedNotification{
		ThreadID:    request.ThreadID,
		TurnID:      request.TurnID,
		Summary:     compacted.Summary,
		ItemCount:   len(record.Items),
		Trigger:     string(request.Trigger),
		Reason:      string(request.Reason),
		Phase:       string(request.Phase),
		Status:      string(compacted.Status),
		Source:      string(compacted.Source),
		ResponseID:  compacted.ResponseID,
		Model:       compacted.Model,
		ProviderID:  compacted.ProviderID,
		CompletedAt: compacted.CompletedAt.Format(time.RFC3339Nano),
		TokenUsage:  compactUsageNotificationValue(compacted.Usage),
	}, compactedItems, nil
}

// compactionLiveHistoryForInstall reconstructs the history visible to a
// running turn while holding the thread mutation lock. The turn snapshot may
// contain items not persisted yet, and the durable record may contain items
// appended after that snapshot. Both belong to the live history: start from
// the durable record, then append only missing in-flight items in their
// original chronological order.
func compactionLiveHistoryForInstall(targetItems []session.Item, snapshot []compact.Item, snapshotIsLive bool) []compact.Item {
	current := compactItemsFromSessionItems(targetItems)
	if !snapshotIsLive || len(snapshot) == 0 {
		return current
	}
	// The turn's unpersisted items belong before anything concurrently appended
	// to the durable record after the snapshot. Keep the durable suffix, and put
	// only the missing snapshot items immediately before it.
	prefixLen := 0
	for prefixLen < len(current) && prefixLen < len(snapshot) && sameCompactionItemIdentity(&current[prefixLen], &snapshot[prefixLen]) {
		prefixLen++
	}
	if prefixLen == len(current) {
		// The durable record is a prefix of the live snapshot; append the
		// current turn's not-yet-persisted tail.
		if prefixLen < len(snapshot) {
			current = append(current, compact.CloneItems(snapshot[prefixLen:])...)
		}
		return current
	}
	if prefixLen == len(snapshot) {
		// The durable record already contains the whole snapshot plus a
		// concurrently appended suffix.
		return current
	}
	suffix := current[prefixLen:]
	missingSnapshot := snapshot[prefixLen:]
	snapshotID := func(item *compact.Item) string {
		return appTurnItemIdentity(&session.Item{
			ID:         item.ID,
			Type:       item.Type,
			Role:       item.Role,
			Text:       item.Text,
			CallID:     item.CallID,
			Data:       cloneAnyMapForRouter(item.Data),
			Metadata:   map[string]any{"turnId": item.TurnID},
			ResponseID: "",
		})
	}
	seenSnapshot := make(map[string]int, len(missingSnapshot))
	for i := range missingSnapshot {
		seenSnapshot[snapshotID(&missingSnapshot[i])]++
	}
	extraSuffix := make([]compact.Item, 0, len(suffix))
	for i := range suffix {
		key := snapshotID(&suffix[i])
		if seenSnapshot[key] > 0 {
			seenSnapshot[key]--
			continue
		}
		extraSuffix = append(extraSuffix, suffix[i])
	}
	out := make([]compact.Item, 0, len(current)+len(missingSnapshot))
	out = append(out, current[:prefixLen]...)
	out = append(out, compact.CloneItems(missingSnapshot)...)
	out = append(out, extraSuffix...)
	return out
}

func sameCompactionItemIdentity(left, right *compact.Item) bool {
	if left == nil || right == nil {
		return false
	}
	if left.ID != "" && right.ID != "" {
		return left.ID == right.ID && left.Type == right.Type
	}
	if left.CallID != "" && right.CallID != "" {
		return left.CallID == right.CallID && left.Type == right.Type
	}
	return left.Type == right.Type && left.Role == right.Role && left.TurnID == right.TurnID && compact.ItemText(left) == compact.ItemText(right)
}

func insertContextWindowHint(initialContext []compact.Item, replacement []compact.Item, index int) []compact.Item {
	if len(replacement) == 0 {
		return initialContext
	}
	if index < 0 || index > len(initialContext) {
		return compact.InsertInitialContextBeforeLastUserOrSummary(initialContext, replacement)
	}
	out := make([]compact.Item, 0, len(initialContext)+len(replacement))
	out = append(out, initialContext[:index]...)
	out = append(out, replacement...)
	out = append(out, initialContext[index:]...)
	return out
}

func replaceOrInsertContextWindowHint(history []compact.Item, replacement []compact.Item) []compact.Item {
	if len(replacement) == 0 {
		return history
	}
	out := make([]compact.Item, 0, len(history)+len(replacement))
	inserted := false
	for i := range history {
		if !isContextWindowHintCompactItem(history[i]) {
			out = append(out, history[i])
			continue
		}
		if !inserted {
			out = append(out, replacement...)
			inserted = true
		}
	}
	if inserted {
		return out
	}
	return compact.InsertInitialContextBeforeLastUserOrSummary(history, replacement)
}

func insertRestoredCompactionContext(r *RuntimeRouter, threadID string, original []compact.Item, candidate *backgroundCompactionCandidate, replacement []compact.Item) []compact.Item {
	if r == nil || len(replacement) == 0 {
		return replacement
	}
	prefixLen := len(original)
	if candidate != nil && candidate.Prefix.Len >= 0 && candidate.Prefix.Len <= len(original) {
		prefixLen = candidate.Prefix.Len
	}
	restored, replayKeys := r.restoreCompactedAdditionalContext(threadID, original[:prefixLen], original[prefixLen:], replacement)
	if len(restored) > 0 {
		replacement = compact.InsertInitialContextBeforeLastUserOrSummary(replacement, restored)
	}
	if len(replayKeys) > 0 {
		r.forgetAdditionalContextKeys(threadID, replayKeys)
	}
	return replacement
}

// applyCompactionRecordMetadata writes the compaction replacement's persisted
// state onto target. It is called inside the store/live mutation lock and must
// not re-read the thread store or call helpers that do.
func applyCompactionRecordMetadata(
	target *session.Record,
	replacementContext *compactionReplacementContext,
	compacted *compact.Result,
	request *compact.Request,
	params *runtimeCompactRequest,
	now time.Time,
	compactionTokenInfo map[string]any,
	compactionUsageRecord *rollout.TokenUsageRecord,
	policy compact.Policy,
	modelWindow int64,
	windowNumber uint64,
	windowIDs autoCompactWindowIDs,
	declarationPrefix []session.Item,
	baseInstructions string,
) error {
	if target == nil || request == nil {
		return nil
	}
	target.UpdatedAt = now
	target.RecencyAt = now
	extra := cloneAnyMap(target.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	extra["compacted_at"] = now.Format(time.RFC3339Nano)
	if request.Trigger == compact.TriggerAuto {
		extra["auto_compacted_at"] = now.Format(time.RFC3339Nano)
	}
	if compacted != nil {
		extra["compaction_summary"] = compacted.Summary
		extra["compaction_status"] = string(compacted.Status)
	}
	extra["compaction_reason"] = string(request.Reason)
	extra["compaction_trigger"] = string(request.Trigger)
	extra["compaction_phase"] = string(request.Phase)
	extra["auto_compact_fallback_delivered"] = false
	extra["token_budget_reminder_delivered"] = false
	extra["auto_compact_window_number"] = windowNumber
	if windowIDs.Current != "" {
		extra["auto_compact_context_window_id"] = windowIDs.Current
		extra["auto_compact_first_context_window_id"] = windowIDs.First
		target.Metadata.ContextWindow = json.RawMessage(`{"window_id":` + strconv.Quote(windowIDs.Current) + `}`)
	}
	if windowIDs.Previous != "" {
		extra["auto_compact_previous_context_window_id"] = windowIDs.Previous
	} else {
		delete(extra, "auto_compact_previous_context_window_id")
	}
	if _, ok := extra["auto_compact_window_prefill"]; ok && !boolFromAny(extra["auto_compact_window_prefill_server_observed"]) {
		extra["auto_compact_window_prefill"] = compact.EstimateTokens(compactItemsFromSessionItems(target.Items))
		extra["auto_compact_window_prefill_server_observed"] = false
	}
	if compactionTokenInfo != nil {
		if total, ok := compactionTokenInfo["total_token_usage"]; ok && total != nil {
			extra["total_token_usage"] = total
			if usageInfo, ok := extra["token_usage_info"].(map[string]any); ok && usageInfo != nil {
				usageInfo["total_token_usage"] = total
				extra["token_usage_info"] = usageInfo
			}
		}
	} else if compactionUsageRecord != nil {
		if total := tokenUsageBreakdownFromMetadata(compactionUsageRecord.ThreadTokenUsage); total != nil {
			totalMap := tokenUsageBreakdownRecordMap(total)
			extra["total_token_usage"] = totalMap
			if usageInfo, ok := extra["token_usage_info"].(map[string]any); ok && usageInfo != nil {
				usageInfo["total_token_usage"] = totalMap
				extra["token_usage_info"] = usageInfo
			}
		}
	}
	if compacted != nil {
		if compacted.Source != "" {
			extra["compaction_source"] = string(compacted.Source)
		}
		if strings.TrimSpace(compacted.ResponseID) != "" {
			extra["compaction_response_id"] = strings.TrimSpace(compacted.ResponseID)
		}
		if strings.TrimSpace(compacted.Model) != "" {
			extra["compaction_model"] = strings.TrimSpace(compacted.Model)
		}
		if strings.TrimSpace(compacted.CompactionModelHash) != "" {
			extra["compaction_model_hash"] = strings.TrimSpace(compacted.CompactionModelHash)
		}
		if strings.TrimSpace(compacted.ProviderID) != "" {
			extra["compaction_provider_id"] = strings.TrimSpace(compacted.ProviderID)
		}
		if compacted.Usage != nil {
			extra["compaction_token_usage"] = compactUsageMetadataMap(compacted.Usage)
		}
	}
	if request.TurnID != "" {
		extra["compacted_turn_id"] = request.TurnID
	}
	// Recompute the replacement token usage from the items already installed on
	// target. The policy was captured before taking the store mutation lock.
	items := compactItemsFromSessionItems(target.Items)
	baseTokens := 0
	if !compactedHistoryHasRecordedInstructions(target.Items) {
		baseTokens = compact.EstimateTextTokens(strings.TrimSpace(baseInstructions))
	}
	estimated := compact.EstimateTokens(items) + baseTokens
	if estimated < 0 {
		estimated = 0
	}
	lastUsage := tokenUsageMetadataMap(model.AgentUsage{TotalTokens: int64(estimated)})
	extra["last_token_usage"] = lastUsage
	extra["token_usage_boundary"] = len(items)
	extra["server_reasoning_included"] = true
	if modelWindow > 0 {
		extra["model_context_window"] = modelWindow
	}
	extra["token_usage_info"] = map[string]any{
		"total_token_usage":             extra["total_token_usage"],
		"last_token_usage":              lastUsage,
		"model_context_window":          extra["model_context_window"],
		"last_usage_includes_reasoning": true,
	}
	status := compact.Evaluate(policy, estimated)
	extra["token_status"] = compactTokenStatusMap(status)
	target.Metadata.Extra = extra
	if replacementContext != nil {
		target.Metadata.WorldState = append(json.RawMessage(nil), replacementContext.WorldState...)
		target.Metadata.TurnContext = append(json.RawMessage(nil), replacementContext.TurnContextPayload...)
		if err := recordIncrementalCatalogBaseline(target, declarationPrefix, windowNumber, params.WindowModel, params.BaseInstructions); err != nil {
			return err
		}
	} else if err := placeIncrementalCatalogBeforeCompactedHistory(target, declarationPrefix, windowNumber, params.WindowModel, params.BaseInstructions); err != nil {
		return err
	}
	return nil
}

// stampCompactionItemsTurnIDIfMissing mirrors Rust `set_turn_id_if_missing` for
// compaction replacement history: each retained item keeps its existing turn ID;
// only legacy items without one receive the compaction turn ID.
func stampCompactionItemsTurnIDIfMissing(items []session.Item, turnID string) {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" || len(items) == 0 {
		return
	}
	for i := range items {
		if sessionItemTurnIDForCompaction(&items[i]) != "" {
			continue
		}
		if items[i].Metadata == nil {
			items[i].Metadata = map[string]any{}
		}
		items[i].Metadata["turnId"] = turnID
	}
}

// resetContextWindow mirrors Rust's token-budget new_context roll-over: the
// context window accounting restarts without replacing the conversation
// history. The compaction lifecycle (item started/completed, rollout marker)
// is emitted for parity with the summarization paths.
func (r *RuntimeRouter) resetContextWindow(threadID string, turnID string) error {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return err
	}
	now := time.Now().UTC()
	compactionItem := session.Item{
		ID:        string(newThreadID()),
		Type:      "contextCompaction",
		CreatedAt: now,
		Metadata: appTurnMetadata(turnID, map[string]any{
			"kind":    "context_compaction",
			"compact": true,
		}),
	}
	r.notifyContextCompactionItemStarted(threadID, turnID, compactionItem)
	record.Items = append(record.Items, compactionItem)
	record.UpdatedAt = now
	record.RecencyAt = now
	extra := ensureRecordExtra(cloneAnyMap(record.Metadata.Extra))
	extra["compacted_at"] = now.Format(time.RFC3339Nano)
	extra["auto_compacted_at"] = now.Format(time.RFC3339Nano)
	extra["compaction_summary"] = "A new context window will start without summarizing conversation history."
	extra["compaction_reason"] = string(compact.ReasonTokenLimit)
	extra["compaction_trigger"] = string(compact.TriggerAuto)
	extra["compaction_phase"] = string(compact.PhaseMidTurn)
	extra["compaction_status"] = string(compact.StatusCompleted)
	extra["compaction_source"] = string(compact.SourceLocal)
	// Rust `Session::start_new_context_window` advances the auto-compact window
	// (`auto_compact_window.advance()`) and clears its prefill, so a reset starts
	// a genuinely new context window: its identity changes and a responses-lite
	// window re-derives its tool declarations from the current settings instead
	// of replaying the previous window's catalog (Rust #51480
	// `current_window_uses_incremental_tools`). The summarization path advances
	// the same pair in compactThreadWithHistory.
	r.advanceWindowNumber(threadID)
	r.advanceContextWindowID(threadID)
	extra["auto_compact_fallback_delivered"] = false
	extra["token_budget_reminder_delivered"] = false
	delete(extra, "auto_compact_window_prefill")
	delete(extra, "auto_compact_window_prefill_server_observed")
	// Persist the advanced window on the record so a resumed thread restores the
	// new window instead of the one the reset replaced (Rust stamps
	// window_number/window_ids on the compacted item; Go keeps the same pair on
	// the record, see compactThreadWithHistory).
	extra["auto_compact_window_number"] = r.windowNumberForThread(threadID)
	if windowID := r.contextWindowIDForThread(threadID); windowID != "" {
		extra["auto_compact_context_window_id"] = windowID
	}
	if ids := r.autoCompactWindowIDsForThread(threadID); ids.Current != "" {
		extra["auto_compact_first_context_window_id"] = ids.First
		if ids.Previous != "" {
			extra["auto_compact_previous_context_window_id"] = ids.Previous
		} else {
			delete(extra, "auto_compact_previous_context_window_id")
		}
	}
	status := compactTokenStatusFromMetadata(extra)
	status.ShouldCompact = false
	status.NewContextWindowRequired = false
	status.Reason = ""
	extra["token_status"] = compactTokenStatusMap(status)
	record.Metadata.Extra = extra
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return err
	}
	if rolloutErr := r.appendRuntimeCompacted(threadID, turnID, "A new context window will start without summarizing conversation history.", record.Items, now); rolloutErr != nil {
		slog.Warn("failed to persist context window reset checkpoint to rollout", "thread_id", threadID, "turn_id", turnID, "item_count", len(record.Items), "error", rolloutErr)
	}
	r.notifyContextCompactionItemCompleted(threadID, turnID, compactionItem)
	return nil
}

func (r *RuntimeRouter) compactEnvironmentContext(ctx context.Context, record *session.Record, request *compact.Request) ([]compact.Item, error) {
	if r == nil || request == nil {
		return nil, nil
	}
	params := &turn.TurnStartParams{ThreadID: request.ThreadID}
	if record != nil {
		params.CWD = record.Metadata.CWD
	}
	if active := r.activeRuntimeTurnStateSnapshot(request.ThreadID, request.TurnID); active != nil && active.Params != nil {
		clone := *active.Params
		params = &clone
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil, err
	}
	if !cfg.IncludeEnvironmentContext() {
		return nil, nil
	}
	current, emitNotice, err := r.environmentClockForTurn(ctx, request.ThreadID, request.TurnID, cfg)
	if err != nil {
		return nil, err
	}
	created := time.Now().UTC()
	if current != nil {
		created = current.UTC()
	}
	items := []compact.Item{}
	if emitNotice {
		// Rust records the CurrentTimeUnavailable fragment before the world
		// state section (#46006).
		if rendered := contextfrag.Render(&contextfrag.CurrentTimeUnavailable{}); rendered != nil && strings.TrimSpace(rendered.Content) != "" {
			role := contextfrag.RoleDeveloper
			if strings.TrimSpace(rendered.Role) != "" {
				role = strings.TrimSpace(rendered.Role)
			}
			items = append(items, compact.Item{
				ID:      "current-time-unavailable-" + safeIdentifier(request.TurnID),
				Type:    "message",
				Role:    role,
				Kind:    "current_time_unavailable",
				Text:    strings.TrimSpace(rendered.Content),
				Created: created,
			})
		}
	}
	perEnvironment := cfg != nil && features.Enabled(cfg.FeatureSettings(), "per_environment_context")
	filesystemFormat := sandbox.FileSystemContextFull
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "compact_filesystem_context") {
		filesystemFormat = sandbox.FileSystemContextCompact
	}
	var managedNetwork *config.NetworkRequirements
	if cfg != nil && cfg.Requirements != nil {
		managedNetwork = cfg.Requirements.Network
	}
	contextParams := r.environmentContextParams(request.ThreadID, params)
	utcEnvironmentDate := features.Enabled(cfg.FeatureSettings(), "utc_environment_date")
	// Rust renders the whole world state for a compaction window (render_full),
	// so a value that disappeared is already explicit and no unavailable marker
	// is emitted; the snapshot still records what the model will see.
	statusMode := environmentStatusModeForConfig(cfg)
	section := r.environmentWorldStateSectionForTurnWithMode(ctx, contextParams, current, localTimezoneName(), "", cfg.IncludeEnvironmentContextTime(), utcEnvironmentDate, perEnvironment, filesystemFormat, managedNetwork, statusMode)
	// No diff is rendered here, so the host roster is not read (Rust resolves it
	// only for an emitted environment fragment).
	if _, err := r.recordEnvironmentWorldStateWithMode(record, section, false, false, nil, statusMode); err != nil {
		return nil, err
	}
	text := r.turnEnvironmentContextTextWithOptionsAndMode(ctx, contextParams, current, localTimezoneName(), "", cfg.IncludeEnvironmentContextTime(), utcEnvironmentDate, environmentWorldStateRemovals{}, perEnvironment, filesystemFormat == sandbox.FileSystemContextCompact, managedNetwork, statusMode)
	return append(items, compact.Item{
		ID: "environment-context-" + safeIdentifier(request.TurnID), Type: "message", Role: "user", Kind: "environment_context", Text: text, Created: created,
	}), nil
}

func compactUsageToAgentUsage(usage *compact.Usage) model.AgentUsage {
	if usage == nil {
		return model.AgentUsage{}
	}
	return model.AgentUsage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
		TotalTokens:           usage.TotalTokens,
	}
}

func compactUsageHasTokens(usage model.AgentUsage) bool {
	return usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.TotalTokens > 0
}

func (r *RuntimeRouter) recordCompactionResponseOutputs(threadID, turnID string, compacted *compact.Result, usage model.AgentUsage, startedAt time.Time) (*rollout.TokenUsageRecord, map[string]any) {
	if r == nil || compacted == nil {
		return nil, nil
	}
	// Rust records each compaction output item as a response_item with
	// CodexHarnessMetadata::compaction_output. Keep the display-facing
	// item_completed stream untouched: only ContextCompaction is displayed.
	items := make([]session.Item, 0, len(compacted.ResponseItems))
	for i := range compacted.ResponseItems {
		item := compacted.ResponseItems[i]
		itemType := firstNonEmpty(item.Type, "message")
		if strings.EqualFold(itemType, "compaction") || strings.EqualFold(itemType, "context_compaction") {
			continue
		}
		role := strings.TrimSpace(item.Role)
		if role == "" && (strings.EqualFold(itemType, "message") || strings.EqualFold(itemType, "agent_message")) {
			role = "assistant"
		}
		data := cloneAnyMap(item.Data)
		if data == nil {
			data = map[string]any{}
		}
		harnessMetadata := map[string]any{
			"compaction_output": true,
			"client_authored":   false,
		}
		if existing, ok := data["harness_metadata"].(map[string]any); ok {
			for key, value := range existing {
				if _, set := harnessMetadata[key]; !set {
					harnessMetadata[key] = value
				}
			}
		}
		data["harness_metadata"] = harnessMetadata
		metadata := appTurnMetadata(turnID, nil)
		metadata["responseOnly"] = true
		metadata["hiddenFromThread"] = true
		metadata["compaction_output"] = true
		raw := append(json.RawMessage(nil), item.Raw...)
		if len(raw) == 0 {
			if encoded, err := json.Marshal(item.Data); err == nil && len(encoded) > 0 && string(encoded) != "null" {
				raw = encoded
			}
		}
		sessionItem := session.Item{
			ID: item.ID, Type: itemType, Role: role, Text: item.Text,
			CreatedAt: startedAt, Metadata: metadata, Data: data,
			Raw: raw, CallID: item.CallID, ResponseID: compacted.ResponseID,
		}
		items = append(items, sessionItem)
	}
	if len(items) > 0 {
		if _, err := r.runtimeAppendItemsWithRawEvents(session.ThreadID(threadID), items, false); err == nil {
			_ = r.appendRuntimeRollout(threadID, items, startedAt)
		}
	}
	now := time.Now().UTC()
	var latest *rollout.TokenUsageRecord
	if path, pathErr := r.runtimeRolloutPath(threadID); pathErr == nil && strings.TrimSpace(path) != "" {
		if lines, _, loadErr := rollout.Load(path); loadErr == nil {
			latest = rollout.LatestTokenUsageRecord(lines)
		}
	}
	turnTotal, threadTotal := recordTokenUsageLikeRust(latest, strings.TrimSpace(turnID), usage)
	record := rollout.TokenUsageRecord{
		ThreadID: threadID, TurnID: turnID, SessionID: threadID, RootTurnID: turnID,
		ResponseID: compacted.ResponseID, Model: rollout.TokenUsageModel(compacted.Model, compacted.Model),
		Usage: tokenUsageRecordMap(usage), TurnTokenUsage: tokenUsageRecordMap(turnTotal),
		ThreadTokenUsage: tokenUsageRecordMap(threadTotal),
	}
	_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenUsageRecord(record, now)
	})
	return &record, map[string]any{
		"total_token_usage":             tokenUsageBreakdownRecordMap(tokenUsageBreakdownFromAgentUsage(threadTotal)),
		"last_token_usage":              tokenUsageBreakdownRecordMap(tokenUsageBreakdownFromAgentUsage(usage)),
		"last_usage_includes_reasoning": false,
	}
}

func (r *RuntimeRouter) emitCompactionTokenState(threadID, turnID string, info map[string]any, latest *rollout.TokenUsageRecord) {
	if r == nil || len(info) == 0 {
		return
	}
	rateMap := map[string]any(nil)
	var snapshot auth.RateLimitSnapshot
	hasRate := false
	if merged, ok := r.latestRuntimeRateLimits(threadID); ok {
		snapshot = merged
		hasRate = true
		rateMap = authRateLimitToRolloutMap(merged)
	}
	now := time.Now().UTC()
	_ = r.withRuntimeRollout(strings.TrimSpace(threadID), func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(info, rateMap, now)
	})
	r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
		ThreadID: threadID, TurnID: turnID,
		TokenUsage: tokenUsageFromTokenInfoMap(info),
	})
	if hasRate {
		r.notifyRateLimitsUpdated(snapshot)
	}
	if latest != nil {
		if rec := r.activeTurnRecorder(threadID, turnID); rec != nil {
			rec.setTokenState(info, latest)
		}
	}
}

func (r *RuntimeRouter) emitCompactionTokenCount(threadID, turnID string, params *runtimeCompactRequest, rateLimits auth.RateLimitSnapshot, startedAt time.Time) {
	if r == nil {
		return
	}
	// Rust update_rate_limits emits the current TokenUsageInfo immediately.
	// During compaction this is the pre-compaction baseline (group 1).
	info := map[string]any(nil)
	if rec := r.activeTurnRecorder(threadID, turnID); rec != nil {
		rec.usageMu.Lock()
		rec.beginUsageState()
		info = cloneAnyMapForRouter(rec.latestTokenInfo)
		rec.usageMu.Unlock()
	}
	if len(info) == 0 {
		if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, false); recordErr == nil && record != nil {
			if extraInfo, ok := record.Metadata.Extra["token_usage_info"].(map[string]any); ok && len(extraInfo) > 0 {
				info = cloneAnyMapForRouter(extraInfo)
			}
		}
	}
	if len(info) == 0 {
		if path, pathErr := r.runtimeRolloutPath(threadID); pathErr == nil && strings.TrimSpace(path) != "" {
			if lines, _, loadErr := rollout.Load(path); loadErr == nil {
				for i := len(lines) - 1; i >= 0; i-- {
					line := &lines[i]
					if line.Type != "event_msg" {
						continue
					}
					var event struct {
						Type string         `json:"type"`
						Info map[string]any `json:"info"`
					}
					if json.Unmarshal(line.Payload, &event) == nil && event.Type == "token_count" && len(event.Info) > 0 {
						info = cloneAnyMapForRouter(event.Info)
						break
					}
				}
			}
		}
	}
	if len(info) == 0 {
		window := int64(258400)
		if params != nil && params.WindowModel != "" {
			if resolved := r.effectiveModelContextWindowForModel(params.WindowModel, params.ReplacementParams); resolved > 0 {
				window = resolved
			}
		}
		info = map[string]any{
			"total_token_usage":             tokenUsageRecordMap(model.AgentUsage{}),
			"last_token_usage":              tokenUsageRecordMap(model.AgentUsage{}),
			"last_usage_includes_reasoning": false,
			"model_context_window":          window,
		}
	}
	now := time.Now().UTC()
	rateMap := authRateLimitToRolloutMap(rateLimits)
	_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(info, rateMap, now)
	})
	r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
		ThreadID: threadID, TurnID: turnID,
		TokenUsage: tokenUsageFromTokenInfoMap(info),
	})
	r.notifyRateLimitsUpdated(rateLimits)
}

// appendCompactedTokenCount persists the token_count event that follows a
// compaction checkpoint. Rust recomputes local usage for the replacement window
// and reports last_usage_includes_reasoning=true with zero last input/output
// tokens while keeping the accumulated total.
func (r *RuntimeRouter) appendCompactedTokenCount(threadID string, record *session.Record, replacement *compactionReplacementContext, request *runtimeCompactRequest, startedAt time.Time, now time.Time) (map[string]any, *rollout.TokenUsageRecord) {
	if r == nil || record == nil {
		return nil, nil
	}
	configParams := &turn.TurnStartParams{ThreadID: threadID, CWD: record.Metadata.CWD, Model: record.Metadata.Model}
	if replacement != nil && replacement.RunConfig != nil {
		configParams.Model = firstNonEmpty(replacement.RunConfig.Model, record.Metadata.Model)
	}
	modelID := firstNonEmpty(configParams.Model, record.Metadata.Model)
	window := r.effectiveModelContextWindowForModel(modelID, configParams)
	total := any(tokenUsageRecordMap(model.AgentUsage{}))
	if extra := record.Metadata.Extra; extra != nil {
		if v, ok := extra["total_token_usage"]; ok {
			if breakdown := tokenUsageBreakdownFromMetadata(v); breakdown != nil {
				total = tokenUsageBreakdownRecordMap(breakdown)
			} else {
				total = v
			}
		} else if v, ok := extra["totalTokens"]; ok {
			total = tokenUsageRecordMap(model.AgentUsage{TotalTokens: int64FromAnyValue(v)})
		}
	}
	last := map[string]any{
		"input_tokens":             0,
		"cached_input_tokens":      0,
		"cache_write_input_tokens": 0,
		"output_tokens":            0,
		"reasoning_output_tokens":  0,
		"total_tokens":             0,
	}
	// Rust reports the compacted estimate as total_tokens on the zero last
	// usage (local estimate of the replacement window).
	estimated := 0
	if record.Metadata.Extra != nil {
		if raw, ok := record.Metadata.Extra["last_token_usage"]; ok {
			if m, ok := raw.(map[string]any); ok {
				estimated = int(int64FromAnyValue(firstMapValue(m, "total_tokens", "totalTokens")))
			}
		}
	}
	if estimated > 0 {
		last["total_tokens"] = estimated
	}
	if window <= 0 {
		window = 258400
	}
	info := map[string]any{
		"total_token_usage":             total,
		"last_token_usage":              last,
		"last_usage_includes_reasoning": true,
		"model_context_window":          window,
	}
	rateMap := map[string]any(nil)
	if snapshot, ok := r.latestRuntimeRateLimits(threadID); ok {
		rateMap = authRateLimitToRolloutMap(snapshot)
	}
	_ = r.withRuntimeRollout(strings.TrimSpace(threadID), func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(info, rateMap, now)
	})
	r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
		ThreadID: threadID, TurnID: request.TurnID,
		TokenUsage: tokenUsageFromTokenInfoMap(info),
	})
	if snapshot, ok := r.latestRuntimeRateLimits(threadID); ok {
		r.notifyRateLimitsUpdated(snapshot)
	}
	var latest *rollout.TokenUsageRecord
	if path, pathErr := r.runtimeRolloutPath(threadID); pathErr == nil && strings.TrimSpace(path) != "" {
		if lines, _, loadErr := rollout.Load(path); loadErr == nil {
			latest = rollout.LatestTokenUsageRecord(lines)
		}
	}
	return info, latest
}

func (r *RuntimeRouter) notifyContextCompactionItemStarted(threadID string, turnID string, item session.Item) {
	threadItem := BuildThreadItem(item)
	r.notify(NotificationItemStarted, itemStartedWithStructured(threadItem, strings.TrimSpace(threadID), strings.TrimSpace(turnID), item.CreatedAt.UTC().UnixMilli()))
}

func (r *RuntimeRouter) notifyContextCompactionItemCompleted(threadID string, turnID string, item session.Item, startedAt ...time.Time) {
	threadItem := BuildThreadItem(item)
	completedAtMS := item.CreatedAt.UTC().UnixMilli()
	startedAtMS := completedAtMS
	if len(startedAt) > 0 && !startedAt[0].IsZero() {
		startedAtMS = startedAt[0].UTC().UnixMilli()
	}
	// Rust appends an event_msg ItemCompleted(ContextCompaction) when the
	// compaction item finishes; Go's live notification already carries the
	// item, so persist the same event in the rollout here.
	if rawCore, coreTurnID, err := rollout.CoreTurnItemJSONFromSessionItem(&item); err == nil && len(rawCore) > 0 {
		if strings.TrimSpace(coreTurnID) == "" {
			coreTurnID = strings.TrimSpace(turnID)
		}
		_ = r.withRuntimeRollout(strings.TrimSpace(threadID), func(recorder *rollout.Recorder) error {
			return recorder.AppendItemCompleted(rawCore, coreTurnID, time.UnixMilli(startedAtMS).UTC(), time.UnixMilli(completedAtMS).UTC())
		})
	}
	r.notify(NotificationItemCompleted, itemCompletedWithStructured(threadItem, strings.TrimSpace(threadID), strings.TrimSpace(turnID), startedAtMS, completedAtMS))
}

func compactUsageNotificationValue(usage *compact.Usage) any {
	if usage == nil {
		return nil
	}
	return compactUsageMetadataMap(usage)
}

func compactUsageMetadataMap(usage *compact.Usage) map[string]any {
	if usage == nil {
		return nil
	}
	return map[string]any{
		"inputTokens":           usage.InputTokens,
		"cachedInputTokens":     usage.CachedInputTokens,
		"cacheWriteInputTokens": usage.CacheWriteInputTokens,
		"outputTokens":          usage.OutputTokens,
		"reasoningOutputTokens": usage.ReasoningOutputTokens,
		"totalTokens":           usage.TotalTokens,
	}
}

// compactProgramForAttempt resolves the cyber access program a compaction
// attempt uses. An attempt that fixed the program explicitly (the previous-model
// pre-turn compaction, #48224) keeps it verbatim - including an absent program;
// every other attempt follows the thread's latest turn context, which the live
// turn or the resumed rollout recorded (Rust reads
// `turn_context.cyber_access_program`).
func (r *RuntimeRouter) compactProgramForAttempt(params *runtimeCompactRequest, record *session.Record) string {
	if params != nil && params.CyberAccessProgram != nil {
		return strings.TrimSpace(*params.CyberAccessProgram)
	}
	threadID := ""
	if params != nil {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	if threadID == "" && record != nil {
		threadID = strings.TrimSpace(string(record.ID))
	}
	if r == nil || threadID == "" {
		return ""
	}
	_, _, program, ok := r.runtimePreviousTurnSettings(threadID, record)
	if !ok {
		return ""
	}
	return program
}

func (r *RuntimeRouter) compactRunnerForRecord(record *session.Record, request *compact.Request, modelOverride string, cyberAccessProgram string, requestCountry protocol.RequestCountry, promptCacheTTL string, samplingKind model.SamplingKind) compact.RemoteRunner {
	if r == nil {
		return nil
	}
	if r.services.CompactRunner != nil {
		return r.services.CompactRunner
	}
	agent := r.agentSnapshot()
	if agent == nil && record != nil && r.services.Config != nil {
		// A cold-resumed thread may reach manual or background compaction before
		// any turn has populated the shared runner. Build the real runner from
		// the recorded model/provider so compaction still talks to the model
		// instead of falling back to the local string helper.
		turnParams := &turn.TurnStartParams{
			ThreadID: string(record.ID),
			CWD:      strings.TrimSpace(record.Metadata.CWD),
			Model:    firstNonEmpty(strings.TrimSpace(modelOverride), strings.TrimSpace(record.Metadata.Model)),
		}
		if providerID := strings.TrimSpace(record.Metadata.ModelProvider); providerID != "" {
			turnParams.Config = map[string]any{"model_provider": providerID}
		}
		if built, buildErr := r.responsesAgentForTurn(turnParams); buildErr == nil && built != nil {
			r.servicesMu.Lock()
			if r.services.Agent == nil {
				r.services.Agent = built
			}
			agent = r.services.Agent
			r.servicesMu.Unlock()
		}
	}
	if agent == nil || record == nil {
		return nil
	}
	providerID := strings.TrimSpace(record.Metadata.ModelProvider)
	if providerID == "" && record.Metadata.Extra != nil {
		providerID = firstNonEmpty(
			stringFromMap(record.Metadata.Extra, "model_provider"),
			stringFromMap(record.Metadata.Extra, "modelProvider"),
			stringFromMap(record.Metadata.Extra, "provider"),
		)
	}
	compactModel := firstNonEmpty(strings.TrimSpace(modelOverride), record.Metadata.Model, defaultRemoteCompactModel)
	remoteProtocol := r.compactProtocolForProvider(providerID)
	// A provider that advertises V2 must run on a runner that can return the
	// encrypted checkpoint. Plain host/test fakes remain valid for the local
	// model-summary path, but are never silently promoted to the V2 protocol.
	if remoteProtocol == compact.RemoteCompactionV2 {
		capable, ok := agent.(model.RemoteCompactionV2Capable)
		if !ok || !capable.SupportsRemoteCompactionV2() {
			return nil
		}
	}
	compactInfo := r.modelInfoForRuntime(compactModel)
	modelHash := ""
	if compactInfo != nil {
		modelHash = strings.TrimSpace(compactInfo.CompHash)
	}
	// Rust #43796: compaction reuses the pinned request effort when it matches
	// the model, otherwise resolves the compaction model's effort without
	// mutating the live pin.
	compactionEffort := ""
	compactionMetadataEnabled := false
	compactionIncrementalTools := false
	compactionHostedTools := []any{}
	compactionBetaFeaturesHeader := ""
	compactionInstructions := ""
	var compactionFeatureSettings map[string]bool
	compactionParams := &turn.TurnStartParams{
		ThreadID: string(record.ID),
		CWD:      strings.TrimSpace(record.Metadata.CWD),
		Model:    compactModel,
	}
	cfg, _ := r.effectiveConfigForTurn(compactionParams)
	if cfg != nil {
		compactionFeatureSettings = cfg.FeatureSettings()
		compactionBetaFeaturesHeader = features.ModelClientBetaFeaturesHeader(cfg.FeatureSettings())
		if configured, err := appBaseInstructionsForConfig(cfg); err == nil {
			compactionInstructions = strings.TrimSpace(configured)
		}
		if compactionInstructions == "" {
			if info := r.modelInfoForRuntimeWithConfig(compactModel, cfg); info != nil {
				compactionInstructions = strings.TrimSpace(info.ModelInstructions(appPersonalityForTurn(cfg, compactionParams)))
			}
		}
		if compactionInstructions == "" {
			compactionInstructions = strings.TrimSpace(record.Metadata.BaseInstructions)
		}
		compactionMetadataEnabled = features.Enabled(cfg.FeatureSettings(), "executed_tool_call_metadata")
		compactionIncrementalTools = incrementalToolsEnabledForTurn(cfg, compactInfo, providerID)
		if compactionIncrementalTools {
			if hosted, hostedErr := r.hostedToolsForTurn(compactionParams); hostedErr == nil {
				for _, tool := range hosted {
					if object, ok := tool.(map[string]any); ok &&
						strings.EqualFold(strings.TrimSpace(stringFromAny(object["type"])), turn.HostedWebSearchToolType) {
						compactionHostedTools = append(compactionHostedTools, tool)
					}
				}
			}
		}
		overrideEffort, overrideAvailable := r.effortForConfigurationUpdate(string(record.ID), cfg, compactionParams, compactInfo, providerID)
		compactionEffort = r.reasoningEffortForRequestWithModel(
			string(record.ID),
			compactInfo,
			catalogModelOrigin(r.catalogModelForAppTurn(compactModel, cfg, compactionParams)),
			reasoningEffortModelSlug(compactInfo, compactModel),
			appReasoningEffortForTurn(cfg, compactionParams),
			r.reasoningEffortOverrideEnabled(string(record.ID), cfg, compactInfo, providerID),
			overrideEffort,
			overrideAvailable,
			requestEffortCompaction,
		)
	}
	compactionOutputSchema := any(nil)
	if active := r.threads.ActiveTurn(string(record.ID)); active != nil && active.Params != nil {
		compactionOutputSchema = active.Params.OutputSchema
	}
	compactionOutputSchemaStrict := !r.guardianThreadIsBasicSessionSource(record)
	return &agentCompactRunner{
		agent:              agent,
		activeContextIDs:   r.activeAdditionalContextIDs(string(record.ID)),
		remoteProtocol:     string(remoteProtocol),
		model:              compactModel,
		providerID:         firstNonEmpty(providerID, model.OpenAIProviderID),
		serviceTier:        r.remoteCompactServiceTierForRecord(record),
		modelHash:          modelHash,
		effort:             compactionEffort,
		cyberAccessProgram: strings.TrimSpace(cyberAccessProgram),
		requestCountry:     requestCountry,
		samplingKind:       samplingKind,
		onModelRequest:     r.modelRequestAttemptHook(string(record.ID), firstNonEmpty(strings.TrimSpace(record.SessionID), string(record.ID)), strings.TrimSpace(record.Metadata.CWD)),
		promptCacheTTL:     strings.TrimSpace(promptCacheTTL),
		clientMetadata:     r.compactResponsesClientMetadata(record, request, compactModel),
		sessionID:          firstNonEmpty(strings.TrimSpace(record.SessionID), strings.TrimSpace(string(record.ID))),
		// Rust #46044: compaction prompts carry the recorded Code Mode tool
		// inventory from the thread's recorder.
		executedToolCalls:               r.executedToolCallRecorder(string(record.ID)),
		executedToolCallMetadataEnabled: compactionMetadataEnabled,
		incrementalTools:                compactionIncrementalTools,
		hostedTools:                     compactionHostedTools,
		betaFeaturesHeader:              compactionBetaFeaturesHeader,
		instructions:                    firstNonEmpty(compactionInstructions, strings.TrimSpace(record.Metadata.BaseInstructions)),
		featureSettings:                 compactionFeatureSettings,
		audioBudgetEnabled:              audioBudgetAppliesForRecord(r, record, compactInfo, cfg),
		proactiveAudioTrimmingEnabled:   proactiveAudioTrimmingEnabled(cfg),
		fileAudioDurations:              r.compactFileAudioDurations(string(record.ID)),
		unavailableAudioLookup:          r.unavailableAudioLookupForCompaction(),
		// Rust #63320: the compaction attempt inherits the turn's final-answer
		// schema, sent non-strict for basic session sources.
		outputSchema:       compactionOutputSchema,
		outputSchemaStrict: &compactionOutputSchemaStrict,
	}
}

func (r *RuntimeRouter) providerSupportsRemoteCompact(providerID string) bool {
	return r.compactProtocolForProvider(providerID) == compact.RemoteCompactionV2
}

func (r *RuntimeRouter) compactProtocolForProvider(providerID string) compact.RemoteCompactionProtocol {
	providerID = strings.TrimSpace(providerID)
	values := map[string]any{}
	openAIBaseURL := ""
	if r != nil && r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			values = read.Config
			openAIBaseURL = strings.TrimSpace(stringFromMap(read.Config, "openai_base_url"))
		}
	}
	if providerID == "" {
		providerID = firstNonEmpty(stringFromMap(values, "model_provider"), model.OpenAIProviderID)
	}
	info, err := model.ProviderForConfigID(values, providerID, openAIBaseURL)
	if err != nil || info == nil {
		return compact.RemoteCompactionUnsupported
	}
	if info.SupportsRemoteCompaction() {
		return compact.RemoteCompactionV2
	}
	return compact.RemoteCompactionUnsupported
}

func (r *RuntimeRouter) compactProtocolForRecord(record *session.Record) compact.RemoteCompactionProtocol {
	if record == nil {
		return compact.RemoteCompactionUnsupported
	}
	providerID := strings.TrimSpace(record.Metadata.ModelProvider)
	if providerID == "" && record.Metadata.Extra != nil {
		providerID = firstNonEmpty(
			stringFromMap(record.Metadata.Extra, "model_provider"),
			stringFromMap(record.Metadata.Extra, "modelProvider"),
			stringFromMap(record.Metadata.Extra, "provider"),
		)
	}
	return r.compactProtocolForProvider(providerID)
}

// activeAdditionalContextIDs returns the live additional-context response-item
// IDs for a thread. Rust ActiveInputContext retains these items whole outside
// the shared compaction message budget.
func (r *RuntimeRouter) activeAdditionalContextIDs(threadID string) []string {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	r.additionalContextMu.Lock()
	defer r.additionalContextMu.Unlock()
	stored := r.additionalContext[threadID]
	if len(stored) == 0 {
		return nil
	}
	keys := make([]string, 0, len(stored))
	for key := range stored {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		if id := strings.TrimSpace(stored[key].itemID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// postTurnCompactionRemoteOnly reports whether the post-turn compaction must
// run remotely. Rust's post-turn call passes `fallback_step_context = None`
// (core/src/session/turn.rs) and compact_remote_v2 returns the attempt error
// when no fallback step context is available, so a provider with remote
// compaction surfaces the failed attempt instead of summarizing locally; Go
// keeps the local summary only when no remote runner is wired for the thread
// (Rust's RemoteCompactionSupport::Unsupported local path). Rust #49097 relies
// on that failure reaching the post-turn handler.
func (r *RuntimeRouter) postTurnCompactionRemoteOnly(threadID string) bool {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, true)
	if err != nil || record == nil {
		return false
	}
	providerID := strings.TrimSpace(record.Metadata.ModelProvider)
	if providerID == "" && record.Metadata.Extra != nil {
		providerID = firstNonEmpty(
			stringFromMap(record.Metadata.Extra, "model_provider"),
			stringFromMap(record.Metadata.Extra, "modelProvider"),
			stringFromMap(record.Metadata.Extra, "provider"),
		)
	}
	if !r.providerSupportsRemoteCompact(providerID) {
		return false
	}
	if r.services.CompactRunner != nil {
		return true
	}
	agent := r.agentSnapshot()
	if agent == nil {
		return false
	}
	_, ok := agent.(*model.ResponsesAgentRunner)
	return ok
}

func compactReasonFromStatus(status *compact.TokenStatus) compact.Reason {
	if status != nil && status.Reason != "" {
		return status.Reason
	}
	return compact.ReasonTokenLimit
}

func compactTokenLimitFromMetadata(extra map[string]any) int {
	if extra == nil {
		return 0
	}
	for _, key := range []string{"auto_compact_token_limit", "autoCompactTokenLimit", "token_limit", "tokenLimit"} {
		switch value := extra[key].(type) {
		case int:
			return value
		case int64:
			return int(value)
		case float64:
			return int(value)
		case json.Number:
			if parsed, err := value.Int64(); err == nil {
				return int(parsed)
			}
		}
	}
	return 0
}

func compactTokenStatusMap(status compact.TokenStatus) map[string]any {
	out := map[string]any{
		"activeContextTokens":      status.ActiveContextTokens,
		"autoCompactScopeTokens":   status.AutoCompactScopeTokens,
		"autoCompactScopeLimit":    status.AutoCompactScopeLimit,
		"shouldCompact":            status.ShouldCompact,
		"reason":                   string(status.Reason),
		"newContextWindowRequired": status.NewContextWindowRequired,
	}
	if status.TokensUntilCompaction != nil {
		out["tokensUntilCompaction"] = *status.TokensUntilCompaction
	}
	if status.BaseWindowTokensRemaining != nil {
		out["baseWindowTokensRemaining"] = *status.BaseWindowTokensRemaining
	}
	return out
}

func compactTokenStatusFromMetadata(extra map[string]any) compact.TokenStatus {
	raw, ok := extra["token_status"].(map[string]any)
	if !ok {
		return compact.TokenStatus{}
	}
	status := compact.TokenStatus{
		ActiveContextTokens:      intFromAny(raw["activeContextTokens"]),
		AutoCompactScopeTokens:   intFromAny(raw["autoCompactScopeTokens"]),
		AutoCompactScopeLimit:    intFromAny(raw["autoCompactScopeLimit"]),
		ShouldCompact:            boolFromAny(raw["shouldCompact"]),
		Reason:                   compact.Reason(stringFromAny(raw["reason"])),
		NewContextWindowRequired: boolFromAny(raw["newContextWindowRequired"]),
	}
	if tokens, ok := intPtrFromAny(raw["tokensUntilCompaction"]); ok {
		status.TokensUntilCompaction = tokens
	}
	if tokens, ok := intPtrFromAny(raw["baseWindowTokensRemaining"]); ok {
		status.BaseWindowTokensRemaining = tokens
	}
	return status
}

func tokenUsageMetadataMap(usage model.AgentUsage) map[string]any {
	return map[string]any{
		"inputTokens":           usage.InputTokens,
		"cachedInputTokens":     usage.CachedInputTokens,
		"cacheWriteInputTokens": usage.CacheWriteInputTokens,
		"outputTokens":          usage.OutputTokens,
		"reasoningOutputTokens": usage.ReasoningOutputTokens,
		"totalTokens":           model.AgentUsageTotalTokens(usage),
	}
}

func intFromAny(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case uint64:
		return int(v)
	case uint32:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		parsed, _ := v.Int64()
		return int(parsed)
	default:
		return 0
	}
}

func intPtrFromAny(value any) (*int, bool) {
	switch v := value.(type) {
	case int:
		return &v, true
	case int64:
		parsed := int(v)
		return &parsed, true
	case float64:
		parsed := int(v)
		return &parsed, true
	case json.Number:
		if parsed, err := v.Int64(); err == nil {
			out := int(parsed)
			return &out, true
		}
	}
	return nil, false
}

func boolFromAny(value any) bool {
	out, _ := value.(bool)
	return out
}

func stringFromAny(value any) string {
	out, _ := value.(string)
	return out
}

func appResponseMetadata(turnID string, response *model.AgentResponse, usage *model.AgentUsage, profile *turn.Profile) map[string]any {
	metadata := appTurnMetadata(turnID, map[string]any{
		"model":      "",
		"providerId": "",
	})
	if response != nil {
		metadata["model"] = response.Model
		metadata["providerId"] = response.ProviderID
		metadata["responseId"] = response.ResponseID
		metadata["response_id"] = response.ResponseID
		for key, value := range model.AgentResponseMetadata(response) {
			metadata[key] = value
		}
	}
	if usage != nil {
		if tokenUsage := tokenUsageFromAgentUsage(*usage); tokenUsage != nil {
			metadata["tokenUsage"] = map[string]any{
				"inputTokens":           tokenUsage.InputTokens,
				"cachedInputTokens":     tokenUsage.CachedInputTokens,
				"cacheWriteInputTokens": tokenUsage.CacheWriteInputTokens,
				"outputTokens":          tokenUsage.OutputTokens,
				"reasoningOutputTokens": tokenUsage.ReasoningOutputTokens,
				"totalTokens":           tokenUsage.TotalTokens,
			}
			metadata["usage"] = map[string]any{
				"input_tokens":             tokenUsage.InputTokens,
				"cached_input_tokens":      tokenUsage.CachedInputTokens,
				"cache_write_input_tokens": tokenUsage.CacheWriteInputTokens,
				"output_tokens":            tokenUsage.OutputTokens,
				"reasoning_output_tokens":  tokenUsage.ReasoningOutputTokens,
				"total_tokens":             tokenUsage.TotalTokens,
			}
		}
	}
	addAppTimingProfileMetadata(metadata, profile)
	return metadata
}

func addAppTimingProfileMetadata(metadata map[string]any, profile *turn.Profile) {
	if metadata == nil || profile == nil {
		return
	}
	metadata["timingProfile"] = appTimingProfileCamelMap(profile)
	metadata["timing_profile"] = appTimingProfileSnakeMap(profile)
}

func appTimingProfileCamelMap(profile *turn.Profile) map[string]any {
	if profile == nil {
		return nil
	}
	return map[string]any{
		"beforeFirstSamplingMs":      profile.BeforeFirstSamplingMS,
		"samplingMs":                 profile.SamplingMS,
		"betweenSamplingOverheadMs":  profile.BetweenSamplingOverheadMS,
		"toolBlockingMs":             profile.ToolBlockingMS,
		"pendingIdleAfterSamplingMs": profile.PendingIdleAfterSamplingMS,
		"samplingRequestCount":       profile.SamplingRequestCount,
		"samplingRetryCount":         profile.SamplingRetryCount,
		"toolsChangeCount":           profile.ToolsChangeCount,
		"totalMs":                    profile.TotalMS,
	}
}

func appTimingProfileSnakeMap(profile *turn.Profile) map[string]any {
	if profile == nil {
		return nil
	}
	return map[string]any{
		"before_first_sampling_ms":       profile.BeforeFirstSamplingMS,
		"sampling_ms":                    profile.SamplingMS,
		"between_sampling_overhead_ms":   profile.BetweenSamplingOverheadMS,
		"tool_blocking_ms":               profile.ToolBlockingMS,
		"pending_idle_after_sampling_ms": profile.PendingIdleAfterSamplingMS,
		"sampling_request_count":         profile.SamplingRequestCount,
		"sampling_retry_count":           profile.SamplingRetryCount,
		"tools_change_count":             profile.ToolsChangeCount,
		"total_ms":                       profile.TotalMS,
	}
}

func sessionItemsForAppToolExecution(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time) []session.Item {
	if item, ok := sessionItemForClockSleepExecution(turnID, execution, createdAt); ok {
		return []session.Item{item}
	}
	if item, ok := sessionItemForWebSearchExecution(turnID, execution, createdAt, nil); ok {
		return []session.Item{item}
	}
	if item, ok := sessionItemForStandaloneImageGenerationExecution(turnID, execution, createdAt, nil); ok {
		return []session.Item{item}
	}
	items := []session.Item{}
	if item, ok := sessionItemForAppToolCall(turnID, execution, createdAt, nil); ok {
		items = append(items, item)
	}
	if item, ok := sessionItemForAppToolOutput(turnID, execution, createdAt, nil); ok {
		items = append(items, item)
	}
	if item, ok := sessionItemForAppCollaborationPresentation(turnID, execution, createdAt, nil); ok {
		items = append(items, item)
	}
	return items
}

func sessionItemForAppCollaborationPresentation(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil || !isAppCollaborationExecution(execution) {
		return session.Item{}, false
	}
	threadID := ""
	if execution.Invocation.Context != nil {
		threadID = firstNonEmpty(stringFromAny(execution.Invocation.Context["thread_id"]), stringFromAny(execution.Invocation.Context["threadId"]))
	}
	item, ok := collaborationCompletedThreadItem(execution, threadID, turnID)
	if !ok {
		return session.Item{}, false
	}
	metadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, execution.FinishedAt)
	metadata["lifecycleNotified"] = true
	return session.Item{
		ID: item.ID, Type: item.Type, Status: item.Status, CreatedAt: time.UnixMilli(item.CreatedAt).UTC(),
		Data: cloneAnyMap(item.Data), Metadata: metadata,
	}, true
}

func sessionItemForClockSleepExecution(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time) (session.Item, bool) {
	if !isClockSleepExecution(execution) {
		return session.Item{}, false
	}
	durationMS, ok := clockSleepDurationMS(execution.Invocation)
	if !ok {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	itemCreatedAt := execution.FinishedAt
	if itemCreatedAt.IsZero() {
		itemCreatedAt = createdAt
	}
	metadata := appTimingMetadata(appTurnMetadata(turnID, nil), execution.StartedAt, execution.FinishedAt)
	delete(metadata, "durationMs")
	delete(metadata, "duration_ms")
	return session.Item{
		ID:        callID,
		Type:      "sleep",
		Text:      fmt.Sprintf("%d", durationMS),
		CreatedAt: itemCreatedAt,
		Data: map[string]any{
			"durationMs": durationMS,
		},
		Metadata: metadata,
	}, true
}

func isClockSleepExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && execution.Invocation != nil && isClockSleepInvocation(execution.Invocation)
}

func isClockSleepInvocation(invocation *tool.Invocation) bool {
	return invocation != nil && invocation.ToolName.Key() == "clock.sleep"
}

func sessionItemForWebSearchExecution(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if !isWebSearchExecution(execution) {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	action := webSearchActionForExecution(execution)
	query := webSearchQueryFromAction(action)
	itemCreatedAt := createdAt
	if execution != nil {
		if execution.FinishedAt.IsZero() && execution.Output != nil && !execution.Output.CompletedAt.IsZero() {
			itemCreatedAt = execution.Output.CompletedAt
		} else if !execution.FinishedAt.IsZero() {
			itemCreatedAt = execution.FinishedAt
		}
	}
	metadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, execution.FinishedAt)
	metadata["toolName"] = "web.run"
	results := webSearchResultsForExecution(execution)
	if execution.Output != nil {
		metadata["success"] = execution.Output.Success
		if strings.TrimSpace(execution.Output.Error) != "" {
			metadata["error"] = execution.Output.Error
		}
	}
	data := map[string]any{
		"query":  query,
		"action": action,
	}
	if results != nil {
		data["results"] = results
	}
	return session.Item{
		ID:        callID,
		Type:      "webSearch",
		Text:      query,
		CreatedAt: itemCreatedAt,
		Data:      data,
		Metadata:  metadata,
	}, true
}

func isWebSearchExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	if isWebSearchInvocation(execution.Invocation) {
		return true
	}
	if execution.Output != nil {
		if execution.Output.ToolName.Namespace == turn.WebSearchNamespace && execution.Output.ToolName.Name == turn.WebSearchRunTool {
			return true
		}
		if execution.Output.Data != nil {
			if marker, ok := execution.Output.Data["web_search"].(bool); ok && marker {
				return true
			}
		}
	}
	return false
}

func isWebSearchInvocation(invocation *tool.Invocation) bool {
	return invocation != nil && invocation.ToolName.Namespace == turn.WebSearchNamespace && invocation.ToolName.Name == turn.WebSearchRunTool
}

func sessionItemForStandaloneImageGenerationExecution(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if !isImageGenerationExecution(execution) {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	itemCreatedAt := createdAt
	if execution != nil {
		if execution.FinishedAt.IsZero() && execution.Output != nil && !execution.Output.CompletedAt.IsZero() {
			itemCreatedAt = execution.Output.CompletedAt
		} else if !execution.FinishedAt.IsZero() {
			itemCreatedAt = execution.FinishedAt
		}
	}
	data := map[string]any{
		"status": "failed",
		"result": "",
	}
	if execution != nil && execution.Output != nil {
		if execution.Output.Success {
			data["status"] = "completed"
		}
		for key, value := range execution.Output.Data {
			data[key] = value
		}
	}
	status := firstNonEmpty(stringFromMap(data, "status"), "completed")
	result := stringFromMap(data, "result")
	revisedPrompt := firstNonEmpty(stringFromMap(data, "revisedPrompt"), stringFromMap(data, "revised_prompt"), imageGenerationPromptForExecution(execution))
	data["status"] = status
	data["result"] = result
	if revisedPrompt != "" {
		data["revisedPrompt"] = revisedPrompt
		data["revised_prompt"] = revisedPrompt
	}
	metadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, execution.FinishedAt)
	metadata["toolName"] = turn.ImageGenerationNamespace + "." + turn.ImageGenerationToolName
	if execution.Output != nil {
		metadata["success"] = execution.Output.Success
		if strings.TrimSpace(execution.Output.Error) != "" {
			metadata["error"] = execution.Output.Error
		}
	}
	return session.Item{
		ID:        callID,
		Type:      "imageGeneration",
		Status:    status,
		Text:      revisedPrompt,
		CreatedAt: itemCreatedAt,
		Data:      data,
		Metadata:  metadata,
	}, true
}

func isImageGenerationExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	if isImageGenerationInvocation(execution.Invocation) {
		return true
	}
	if execution.Output != nil {
		if execution.Output.ToolName.Namespace == turn.ImageGenerationNamespace && execution.Output.ToolName.Name == turn.ImageGenerationToolName {
			return true
		}
		if execution.Output.Data != nil {
			if marker, ok := execution.Output.Data["image_generation"].(bool); ok && marker {
				return true
			}
		}
	}
	return false
}

func isImageGenerationInvocation(invocation *tool.Invocation) bool {
	return invocation != nil && invocation.ToolName.Namespace == turn.ImageGenerationNamespace && invocation.ToolName.Name == turn.ImageGenerationToolName
}

func imageGenerationPromptForExecution(execution *turn.ToolExecutionResult) string {
	if execution == nil || execution.Invocation == nil {
		return ""
	}
	var payload struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(execution.Invocation.Payload.Arguments), &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Prompt)
}

func webSearchActionForExecution(execution *turn.ToolExecutionResult) any {
	if execution != nil && execution.Output != nil && execution.Output.Data != nil {
		for _, key := range []string{"web_search_action", "webSearchAction", "action"} {
			if value, ok := execution.Output.Data[key]; ok {
				if action := threadItemWebSearchActionFromAny(value); action != nil {
					return action
				}
			}
		}
	}
	return map[string]any{"type": "other"}
}

func webSearchResultsForExecution(execution *turn.ToolExecutionResult) []any {
	if execution == nil || execution.Output == nil || execution.Output.Data == nil {
		return nil
	}
	for _, key := range []string{"web_search_results", "webSearchResults", "results"} {
		if values, ok := execution.Output.Data[key].([]any); ok {
			return append([]any(nil), values...)
		}
	}
	return nil
}

func webSearchQueryFromAction(action any) string {
	normalized := threadItemWebSearchActionFromAny(action)
	data, ok := normalized.(map[string]any)
	if !ok {
		return ""
	}
	actionType, _ := data["type"].(string)
	if actionType != "search" {
		return ""
	}
	if query := threadItemStringFromAnyMap(data, "query"); strings.TrimSpace(query) != "" {
		return strings.TrimSpace(query)
	}
	switch queries := data["queries"].(type) {
	case []string:
		if len(queries) > 0 {
			return strings.TrimSpace(queries[0])
		}
	case []any:
		for _, value := range queries {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func clockSleepDurationMS(invocation *tool.Invocation) (int64, bool) {
	if invocation == nil {
		return 0, false
	}
	var payload struct {
		DurationMS int64 `json:"duration_ms"`
	}
	if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &payload); err != nil {
		return 0, false
	}
	if payload.DurationMS <= 0 {
		return 0, false
	}
	return payload.DurationMS, true
}

func sessionItemForAppToolCall(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	callData := appToolInvocationData(execution.Invocation)
	if appToolOutputIsMCP(execution.Output) {
		if server := stringFromMap(execution.Output.Data, "server"); server != "" {
			callData["server"] = server
		}
		if toolName := stringFromMap(execution.Output.Data, "tool"); toolName != "" {
			callData["tool"] = toolName
		}
		if environmentID := stringFromMap(execution.Output.Data, "environmentId"); environmentID != "" {
			callData["environmentId"] = environmentID
		}
		markMCPToolData(callData, execution.Invocation.ToolName)
		applyMCPAppMetadata(callData, execution.Output.Data)
	}
	if appToolOutputIsDynamic(execution.Output) {
		markDynamicToolData(callData, execution.Invocation.ToolName)
	}
	if appToolOutputIsFileChange(execution.Output) {
		markFileChangeToolData(callData, execution.Output, true)
	}
	metadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, time.Time{})
	metadata["toolName"] = execution.Invocation.ToolName.Key()
	metadata["payloadKind"] = string(execution.Invocation.Payload.Kind)
	metadata["source"] = execution.Invocation.Source
	if isAppCollaborationExecution(execution) {
		metadata["hiddenFromThread"] = true
	}
	if unifiedExecExecutionEvented(execution) {
		metadata["hiddenFromThread"] = true
	}
	if hiddenApplyPatchValidationExecution(execution) {
		metadata["hiddenFromThread"] = true
	}
	return session.Item{
		ID:        "tool-call-" + safeIdentifier(turnID) + "-" + safeIdentifier(callID),
		Type:      appToolSessionItemType(execution.Invocation.Payload.Kind),
		Name:      execution.Invocation.ToolName.Key(),
		CallID:    callID,
		Text:      appToolInvocationText(execution.Invocation),
		Data:      callData,
		CreatedAt: createdAt,
		Metadata:  metadata,
	}, true
}

func sessionItemForAppToolOutput(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	outputCreatedAt := execution.Output.CompletedAt
	if outputCreatedAt.IsZero() {
		outputCreatedAt = createdAt
	}
	outputMetadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, execution.FinishedAt)
	outputMetadata["toolName"] = execution.Invocation.ToolName.Key()
	outputMetadata["payloadKind"] = string(execution.Invocation.Payload.Kind)
	outputMetadata["success"] = execution.Output.Success
	if strings.TrimSpace(execution.Output.Error) != "" {
		outputMetadata["error"] = execution.Output.Error
	}
	if isAppCollaborationExecution(execution) {
		outputMetadata["hiddenFromThread"] = true
	}
	if unifiedExecExecutionEvented(execution) {
		outputMetadata["hiddenFromThread"] = true
	}
	if hiddenApplyPatchValidationExecution(execution) {
		outputMetadata["hiddenFromThread"] = true
	}
	item := session.Item{
		ID:        "tool-output-" + safeIdentifier(turnID) + "-" + safeIdentifier(callID),
		Type:      "tool_output",
		Name:      execution.Invocation.ToolName.Key(),
		CallID:    callID,
		Text:      execution.Output.Body,
		Data:      appToolOutputData(execution.Invocation, execution.Output),
		CreatedAt: outputCreatedAt,
		Metadata:  outputMetadata,
	}
	functionOrCustom := execution.Invocation.Payload.Kind == tool.PayloadFunction ||
		execution.Invocation.Payload.Kind == tool.PayloadCustom
	if session.ItemHasInlineToolAudio(&item) {
		// Rust prepare_response_items validates and canonicalizes fresh tool
		// audio before history truncation, so an undecodable clip costs only its
		// placeholder in the budget.
		session.PrepareInlineToolAudio(&item)
	}
	if session.ItemHasInlineToolAudio(&item) {
		// Rust #61394: the audio-aware history budget and the attachment store
		// both run at the record boundary. The marker is consumed before the
		// item is persisted and never reaches the rollout.
		item.FileBackedToolAudioPending = true
		item.ProducerBoundedToolAudio = execution.Output.OutputBudgetApplied
		item.ToolAudioHistoryPolicy = execution.Invocation.Truncation
	} else {
		session.ApplyHistoryTruncationBudget(&item, execution.Invocation.Truncation, functionOrCustom)
	}
	if execution.Output.Success && execution.Output.DeliveredAssistantMessage != "" {
		mergeSessionItemHarnessMetadata(&item, map[string]any{
			"delivered_assistant_message": execution.Output.DeliveredAssistantMessage,
		})
	}
	return item, true
}

// sessionItemForAppAsyncMessage converts a send_user_message_async tool
// completion into a user-visible agent_message session item carrying the
// async delivery marker (#39312/#39319). The message stays out of the model's
// input context; only the turn items and notifications expose it.
func sessionItemForAppAsyncMessage(turnID string, execution *turn.ToolExecutionResult, createdAt time.Time, responseMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return session.Item{}, false
	}
	toolName := execution.Invocation.ToolName.Key()
	switch toolName {
	case tool.DefaultSendUserMessageAsyncToolName,
		tool.DefaultSendMessageToUserAsyncToolName,
		tool.DefaultRequestUserInputAsyncToolName:
	default:
		return session.Item{}, false
	}
	message := ""
	var questions any
	if value, ok := execution.Output.Data["async_message"].(map[string]any); ok {
		message, _ = value["message"].(string)
	}
	if value, ok := execution.Output.Data["async_questions"].(map[string]any); ok {
		message, _ = value["message"].(string)
		questions = value["questions"]
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return session.Item{}, false
	}
	callID := appToolExecutionCallID(execution, createdAt)
	metadata := appTimingMetadata(appTurnMetadata(turnID, cloneAnyMap(responseMetadata)), execution.StartedAt, execution.FinishedAt)
	metadata["toolName"] = execution.Invocation.ToolName.Key()
	metadata["delivery"] = "async"
	if questions != nil {
		// Rust #42178: structured questions ride on the async agent message so
		// the TUI can render selectable answers.
		metadata["questions"] = questions
	}
	return session.Item{
		ID:        "agent-message-" + safeIdentifier(turnID) + "-" + safeIdentifier(callID),
		Type:      "agent_message",
		Role:      "assistant",
		Text:      message,
		CreatedAt: createdAt,
		Metadata:  metadata,
	}, true
}

func unifiedExecExecutionEvented(execution *turn.ToolExecutionResult) bool {
	if execution == nil || execution.Output == nil || execution.Output.Data == nil {
		return false
	}
	evented, _ := execution.Output.Data["unified_exec_evented"].(bool)
	return evented
}

func hiddenApplyPatchValidationExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && execution.Invocation != nil &&
		execution.Invocation.ToolName.Key() == tool.DefaultApplyPatchToolName &&
		!appToolOutputIsFileChange(execution.Output)
}

func isAppCollaborationExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	if execution.Invocation != nil && appCollaborationToolName(execution.Invocation.ToolName) {
		return true
	}
	return execution.Output != nil && appCollaborationToolName(execution.Output.ToolName)
}

func appToolExecutionCallID(execution *turn.ToolExecutionResult, createdAt time.Time) string {
	if execution == nil || execution.Invocation == nil {
		return fmt.Sprintf("tool-%d", createdAt.UnixNano())
	}
	return firstNonEmpty(execution.Invocation.CallID, fmt.Sprintf("tool-%d", createdAt.UnixNano()))
}

func appTurnFromTurnRecord(record *turn.TurnRecord, items []ThreadItem, status TurnStatus, appErr *TurnError, completedAt *int64) Turn {
	if record == nil {
		return Turn{Items: []ThreadItem{}, ItemsView: TurnItemsFull, Status: status}
	}
	startedAt := record.StartedAt
	return Turn{
		ID:          record.ID,
		RootTurnID:  stringPtrIfNotEmpty(strings.TrimSpace(record.RootTurnID)),
		Items:       append([]ThreadItem(nil), items...),
		ItemsView:   TurnItemsFull,
		Status:      status,
		StartedAt:   &startedAt,
		CompletedAt: completedAt,
		Error:       appErr,
	}
}

func promptFromTurnStart(params *turn.TurnStartParams) string {
	if params == nil {
		return ""
	}
	if strings.TrimSpace(params.Prompt) != "" {
		return strings.TrimSpace(params.Prompt)
	}
	parts := make([]string, 0, len(params.Input))
	for i := range params.Input {
		if strings.TrimSpace(params.Input[i].Text) != "" {
			parts = append(parts, strings.TrimSpace(params.Input[i].Text))
		}
	}
	return strings.Join(parts, "\n")
}

func turnStartUsesStructuredUserInput(params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	for i := range params.Input {
		if strings.TrimSpace(firstNonEmpty(params.Input[i].URL, params.Input[i].Path, params.Input[i].FileID)) != "" {
			return true
		}
	}
	return false
}

func providerFromTurnStart(params *turn.TurnStartParams) string {
	if params == nil || params.Config == nil {
		return ""
	}
	for _, key := range []string{"model_provider", "modelProvider", "provider"} {
		if value, ok := params.Config[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

type appTurnRunConfig struct {
	Model string
	// ModelInfo is the model metadata captured when the turn's context window
	// started (Rust GuardianReviewContext::model_info). Guardian reviews fall
	// back to it when they reuse the parent model, so a later catalog refresh
	// cannot change the metadata of an action already being reviewed (#44574).
	ModelInfo *model.ModelInfo
	// ModelOrigin records where ModelInfo came from in the local catalog
	// (Rust #58361 CatalogModel::origin). It is kept outside the captured
	// metadata so a config override cannot erase the provenance, and only its
	// Synthetic value marks fallback metadata.
	ModelOrigin             model.ModelOrigin
	AutoReviewModelOverride string
	ToolMode                string
	// IncrementalTools is the effective incremental-tool mode for this turn's
	// context window (Rust #55692). It tags the tool-registration metric.
	IncrementalTools        bool
	DisableCodeModeFallback bool
	ProviderID              string
	Instructions            string
	// StepInstructionBase excludes plugin and skill catalogs, which are rebuilt
	// from each step's capability snapshot.
	StepInstructionBase  string
	Originator           string
	ClientMetadata       map[string]string
	SessionID            string
	ThreadSource         string
	SubagentSource       string
	ParentThreadID       string
	ParentTurnID         string
	RootTurnID           string
	InitiatingAgentPath  string
	Ephemeral            bool
	WorkspaceKind        string
	NumInputImages       int
	IsFirstTurn          bool
	ApprovalPolicy       string
	ApprovalsReviewer    string
	GuardianV2Enabled    bool
	SandboxPolicy        string
	SandboxNetworkAccess bool
	// PermissionProfileJSON is the canonical unnamed runtime profile the turn
	// ran with, persisted in the turn-context record for a cold resume
	// (Rust #53419).
	PermissionProfileJSON string
	// SandboxPolicyJSON is the canonical legacy sandbox policy object recorded
	// on the turn-context line. Rust writes {"type":"read-only"} or
	// {"type":"workspace-write",...}, while analyticsSandboxPolicy keeps the
	// underscore-separated telemetry tag.
	SandboxPolicyJSON json.RawMessage
	// DisabledPluginIDs is the turn-start plugin selection persisted in the
	// turn-context record; an empty observed list is preserved.
	DisabledPluginIDs *[]string
	// ActivePluginIDsAtTurnStart is the turn-start plugin inventory captured for
	// turn analytics (Rust #46323). nil means the inventory was not observed.
	ActivePluginIDsAtTurnStart *[]string
	CollaborationMode          string
	Personality                string
	InputItems                 []any
	// HistoryInputItemCount is the number of leading conversation history
	// items in InputItems before the turn-start context, prompt and step items.
	// Audio trimming replaces only this segment so the assembled request keeps
	// every other item in place (Rust #66469 for_prompt projection).
	HistoryInputItemCount int
	// HistoryInputOffset is the number of model-visible declaration/context
	// items before the conversation history segment in InputItems. Audio
	// trimming replaces [offset, offset+count) and keeps every other item.
	HistoryInputOffset int
	// InitialContextItems is the window prefix and model-visible context
	// (instructions, world state, skills, environment, ...) that precedes the
	// conversation in InputItems. Compaction installs this same context in the
	// replacement history (Rust #51117 build_initial_context_with_world_state).
	InitialContextItems []any
	// CommandSessionsItem is the command_sessions world-state fragment this
	// turn start emitted (nil when unchanged). Compaction installs it in the
	// replacement window (Rust #59633).
	CommandSessionsItem any
	// WriteStdinAvailable reports whether the turn's captured tool router
	// exposes write_stdin; the command_sessions section reports when polling is
	// unavailable with the current tool set.
	WriteStdinAvailable bool
	// ResponsesLiteDeclarationItems is the recorded (or freshly derived)
	// responses-lite tool declaration prefix the turn prepended to InputItems
	// for this context window (Rust #51480). It is empty for legacy windows and
	// non-lite models.
	ResponsesLiteDeclarationItems []any
	HostedTools                   []any
	SessionItems                  []session.Item
	ExtraSessionItems             func() []session.Item
	RecordExtraSessionItems       func(func([]session.Item))
	PostToolInputItems            turn.ToolPostExecutionInputItems
	PreviousResponseID            string
	// PreviousResponseFromPrewarm marks PreviousResponseID as the response a
	// startup or idle-history prewarm prepared (Rust #48812).
	PreviousResponseFromPrewarm bool
	ParallelToolCalls           bool
	ReasoningEffort             string
	ReasoningSummary            string
	// ReasoningEffortOverrideEnabled is the combined client-level gate (Rust
	// `ModelClient::reasoning_effort_override_enabled`): when false, saved
	// configuration_update items are dropped from the request copy (#46530).
	ReasoningEffortOverrideEnabled bool
	// OverrideInputItems holds trusted reasoning-effort configuration_update
	// items this turn should record after accepted input (Rust #43110).
	OverrideInputItems           []any
	ConcurrentReasoningSummaries bool
	ModelVerbosity               string
	IncludeTimingMetrics         bool
	BetaFeaturesHeader           string
	ItemIDsEnabled               bool
	PromptCacheKey               string
	PromptCacheTTL               string
	ServiceTier                  string
	// CyberAccessProgram is the turn's selected cyber access program (core
	// snake_case, empty when none was selected or the provider is not OpenAI).
	// Rust records it on the turn context and copies it into the sampling Prompt
	// (#44893); it is also persisted with the turn context so a resumed thread
	// keeps the model/program pair (#48224).
	CyberAccessProgram string
	// DirectOnlyToolNamespaces is the explicit per-turn Code Mode routing
	// override (Rust #59481). Nil inherits the thread configuration and an empty
	// non-nil slice clears it for this turn only.
	DirectOnlyToolNamespaces *[]string
	// RequestCountry is the trusted host country captured for this turn
	// (Rust #61535). The zero value omits the field.
	RequestCountry protocol.RequestCountry
	// UsageTags is the turn's usage-tag diagnostics document (Rust #46501),
	// carried on the sampling-request span as `tags_json`.
	UsageTags                       map[string]string
	Store                           bool
	AttestationProvider             codexapi.AttestationProvider
	UnifiedExecEnabled              bool
	ExecutedToolCallMetadataEnabled bool
	// ConnectorResultBodyPassthroughEnabled mirrors
	// features.connector_tool_result_passthrough. It keeps the executed-tool-call
	// recorder alive for connector-only metadata even when ordinary metadata is
	// disabled (Rust #62392).
	ConnectorResultBodyPassthroughEnabled bool
	LogAgentResponses                     bool
	ImageResizeNoticeEnabled              bool
	// MultiAgentVersion is the turn's resolved multi-agent version for turn
	// analytics (Rust #51333, `turn_context.multi_agent_version`).
	MultiAgentVersion string
	// Config is the immutable effective configuration captured when the turn
	// started. Later config reloads must not change the preferences of a
	// step that is already running (Rust #41162).
	Config *config.Config
	// ConfiguredTokenBudget holds the turn-start preferences before model-owned
	// defaults are applied. Each step resolves these against its own model.
	ConfiguredTokenBudget *config.TokenBudgetConfig
	// UseModelTokenBudgetDefaults is captured once so a config reload cannot
	// change whether later steps use model-owned token-budget defaults.
	UseModelTokenBudgetDefaults bool
	TokenBudgetFeatureEnabled   bool
	// PreparedWindowHint is the context-window hint shape and note hints
	// collected before a window identity is assigned (Rust #70036
	// PreparedInitialContext). Compaction renders it again after advancing the
	// window; ordinary turns render it immediately.
	PreparedWindowHint *preparedContextWindowHint
}

type responsesMetadataLineage struct {
	SessionID                  string
	ForkedFromThreadID         string
	ForkedFromOrdinalExclusive *uint64
	ParentThreadID             string
	SubagentHeader             string
	SubagentKind               string
	ThreadSource               string
}

func (r *RuntimeRouter) appTurnConfig(ctx context.Context, threadID string, turnID string, connectionID string, params *turn.TurnStartParams, startedAtMS int64, turnRuntime *turn.Runtime) (*appTurnRunConfig, error) {
	return r.appTurnConfigWithOptions(ctx, threadID, turnID, connectionID, params, startedAtMS, turnRuntime, true, false)
}

// appTurnConfigWithOptions builds the turn configuration. Compaction disables
// prewarm consumption: preparing its replacement context is not a sampling
// request and must not consume the next turn's prepared response. When
// freshWindow is true, world-state providers render a complete initial context
// instead of diffing against the previous window's persisted sections.
func (r *RuntimeRouter) appTurnConfigWithOptions(ctx context.Context, threadID string, turnID string, connectionID string, params *turn.TurnStartParams, startedAtMS int64, turnRuntime *turn.Runtime, consumePrewarm bool, freshWindow bool) (*appTurnRunConfig, error) {
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil, err
	}
	// Rust #70558: a real turn's SkillTurnMetrics is created at turn admission
	// so prompt injection and implicit skill reporting share the same state
	// before the first step is built. Config-only callers (synthetic tool plans,
	// compaction context) refresh an existing identity and never create an entry.
	r.refreshSkillTurnMetricsForConfig(threadID, turnID, "", cfg, params)
	// Rust 9e301c8c9a: responses_api_metadata is validated while loading config
	// (bounded entries, ASCII identifier keys, no reserved Codex keys).
	if err := codexapi.ValidateResponsesAPIMetadata(cfg.ResponsesAPIMetadata()); err != nil {
		return nil, err
	}
	modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params)
	if err != nil {
		return nil, err
	}
	modelCatalog := r.catalogModelForAppTurn(modelProviderConfig.Model, cfg, params)
	var modelInfo *model.ModelInfo
	if modelCatalog != nil {
		modelInfo = &modelCatalog.Model
	}
	baseInstructionsExplicit := params != nil && params.BaseInstructions != nil
	instructions, err := appBaseInstructionsForConfig(cfg)
	if err != nil {
		return nil, err
	}
	instructions = firstNonEmpty(turnBaseInstructions(params), instructions)
	personality := appPersonalityForTurn(cfg, params)
	if instructions == "" && !baseInstructionsExplicit {
		instructions = modelInfo.ModelInstructions(personality)
		// Rust #41744: bundled planning-tool guidance is omitted when
		// update_plan is disabled; catalog instructions are model-owned and kept.
		if instructions != "" && cfg != nil && !cfg.UpdatePlanEnabled() && modelUsesBundledInstructions(modelInfo) {
			instructions = promptctx.WithoutUpdatePlanInstructions(instructions)
		}
	}
	historyItems, previousResponseID := r.historyInputItemsForTurnWithPolicy(threadID, appModelTruncationPolicy(modelInfo))
	previousResponseFromPrewarm := false
	// Rust #46291: disabling the override feature must also recover threads
	// whose persisted history still carries configuration_update items. Only
	// the request copy is filtered; the stored history is untouched.
	if !reasoningEffortFeatureEnabled(cfg) {
		historyItems = rejectConfigurationUpdateInputItems(historyItems)
	} else {
		// Rust #55293: recovery/retry can leave adjacent effort updates; the
		// request keeps only the latest while saved history keeps all of them.
		historyItems = coalesceAdjacentReasoningEffortUpdates(historyItems)
	}
	if consumePrewarm {
		// Rust core/src/tasks/regular.rs: the first regular turn consumes the
		// session-startup websocket prewarm (its response id chains the first
		// request). A prewarm that has not finished is skipped and the turn
		// proceeds without it.
		serviceTier := ""
		if params != nil && params.ServiceTier != nil {
			serviceTier = *params.ServiceTier
		}
		settingsKey := prewarmSettingsKey(modelInfo.Slug, instructions, serviceTier)
		id, consumed, discardContinuation := r.consumeStartupPrewarmForTurn(threadID, historyItems, settingsKey, previousResponseID)
		if discardContinuation {
			// Rust #61959: the restored-history warmup dropped its continuation,
			// so generation resends the full history with no previous response.
			previousResponseID = ""
		} else if id != "" {
			previousResponseID = id
			previousResponseFromPrewarm = true
			if consumed > 0 && consumed <= len(historyItems) {
				// The prepared response already contains this prefix; send only
				// the extension so previous_response_id does not duplicate it.
				historyItems = historyItems[consumed:]
			}
		}
	}
	inputItems := append([]any(nil), historyItems...)
	historyInputItemCount := len(historyItems)
	modelWorldStateItems, err := r.modelWorldStateInputItemsWithFreshWindow(threadID, cfg, modelInfo, instructions, modelProviderConfig.ProviderID, historyItems, freshWindow)
	if err != nil {
		return nil, err
	}
	inputItems = append(inputItems, modelWorldStateItems...)
	if item, err := r.managedDeveloperInstructionsInputItem(cfg); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	configuredTokenBudget, err := cfg.TokenBudgetConfig()
	if err != nil {
		return nil, err
	}
	experimentalContextEnabled := r.experimentalContextManagementEligible(cfg, params)
	if experimentalContextEnabled {
		if configuredTokenBudget == nil {
			configuredTokenBudget = &config.TokenBudgetConfig{}
		}
		configuredTokenBudget.Enabled = true
		configuredTokenBudget.UseHistoryNotesExtension = true
	}
	featureEnabled := configuredTokenBudget.Enabled || features.Enabled(cfg.FeatureSettings(), "token_budget")
	modelDefaults := modelTokenBudgetDefaults(modelInfo)
	useModelTokenBudgetDefaults := cfg.UseModelTokenBudgetDefaults(modelDefaults, featureEnabled)
	if tools, ok := cfg.Values["tools"].(map[string]any); ok {
		if notes, ok := tools["notes"].(map[string]any); ok {
			if enabled, ok := notes["enabled"].(bool); ok && !enabled {
				useModelTokenBudgetDefaults = false
			}
		}
	}
	tokenBudget := config.ResolveTokenBudgetConfig(
		configuredTokenBudget,
		useModelTokenBudgetDefaults,
		modelDefaults,
		featureEnabled,
	)
	if tokenBudget.Enabled {
		featureEnabled = true
	}
	preparedWindowHint := r.prepareContextWindowHintForTurn(threadID, cfg, params, modelInfo, tokenBudget)
	if preparedWindowHint != nil {
		if item := preparedWindowHint.render(r.autoCompactWindowIDsForThread(threadID)); item != nil {
			inputItems = append(inputItems, item)
		}
	}
	guidanceMessage := ""
	if tokenBudget.Enabled && modelInfo != nil && (modelInfo.ContextWindow > 0 || modelInfo.MaxContextWindow > 0) &&
		modelTokenBudgetGuidanceAllowed(useModelTokenBudgetDefaults, cfg) {
		guidanceMessage = tokenBudget.GuidanceMessage
	}
	if item, err := r.contextWindowGuidanceWorldStateInputItemWithFreshWindow(
		threadID,
		guidanceMessage != "",
		guidanceMessage,
		freshWindow,
	); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	realtimeStateSessionItems := []session.Item{}
	if item, err := r.realtimeWorldStateInputItemWithFreshWindow(threadID, cfg, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
		if persisted, ok := realtimeWorldStateSessionItemForTurn(turnID, item, time.UnixMilli(startedAtMS).UTC()); ok {
			realtimeStateSessionItems = append(realtimeStateSessionItems, persisted)
		}
	}
	instructions, additionalInputItems, additionalContextItems := r.instructionsAndInputItemsWithAdditionalContext(threadID, instructions, params.AdditionalContext, cfg)
	clockNoticeSessionItems := []session.Item{}
	waitAvailable := cfg != nil && features.Enabled(cfg.FeatureSettings(), "deferred_executor")
	if item, envErr := r.environmentsInstructionsWorldStateInputItem(threadID, cfg, waitAvailable, freshWindow); envErr != nil {
		return nil, envErr
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	if items, sessions, err := r.turnEnvironmentContextInputItemForTurnWithFreshWindow(ctx, threadID, turnID, params, cfg, freshWindow); err != nil {
		return nil, err
	} else {
		inputItems = append(inputItems, items...)
		clockNoticeSessionItems = append(clockNoticeSessionItems, sessions...)
	}
	inputItems = append(inputItems, additionalInputItems...)
	// Rust #63474: encrypted SessionStart context follows the developer context
	// as standalone tool-output items.
	inputItems = append(inputItems, hookEncryptedContextInputItems(params.HookEncryptedContexts)...)
	permissionsSessionItems := []session.Item{}
	// The permissions instructions belong to the same developer message as the
	// skills catalog. Persist its world-state snapshot without appending a
	// second standalone developer item.
	if permissionsErr := r.persistPermissionsWorldStateForTurn(threadID, params, modelInfo, cfg); permissionsErr != nil {
		return nil, permissionsErr
	}
	var permissionsItems []any
	if cfg != nil && cfg.IncludePermissionsInstructions() {
		options := r.permissionPromptOptionsForTurn(threadID, params, modelInfo, cfg)
		if rendered, _ := r.permissionsInstructionsForTurn(params, cfg, options); strings.TrimSpace(rendered) != "" {
			permissionsItems = []any{modelInputTextMessage("developer", rendered)}
		}
	}
	// Rust delivers the permissions instructions inside the skills/harness
	// developer message (content_item_kinds host_skills.instructions +
	// permissions.instructions) rather than as a standalone developer item.
	collaborationModeSessionItems := []session.Item{}
	if item, err := r.collaborationModeWorldStateInputItemWithFreshWindow(threadID, params, modelInfo, cfg, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
		if persisted, ok := collaborationModeWorldStateSessionItemForTurn(turnID, item, time.UnixMilli(startedAtMS).UTC()); ok {
			collaborationModeSessionItems = append(collaborationModeSessionItems, persisted)
		}
	}
	persistentModeSessionItems := []session.Item{}
	if item, err := r.persistentModeWorldStateInputItemWithFreshWindow(
		threadID,
		params,
		turnID,
		appReasoningEffortForTurn(cfg, params),
		modelInfo,
		cfg,
		freshWindow,
	); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
		if persisted, ok := persistentModeWorldStateSessionItemForTurn(turnID, item, time.UnixMilli(startedAtMS).UTC()); ok {
			persistentModeSessionItems = append(persistentModeSessionItems, persisted)
		}
	}
	if item, err := r.multiAgentUsageHintInputItem(threadID, cfg); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	if item, err := r.multiAgentModeInputItemWithFreshWindow(threadID, cfg, params, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	if item, err := r.modelCatalogWorldStateInputItemWithFreshWindow(threadID, cfg, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	// Rust #65146: a prediction fork that disables MCP inherits the parent's
	// tool declarations. Recomputing the deferred tool list would append a
	// conflicting declaration, so the section is skipped; the fork still
	// reports MCP unavailability through its own notice.
	preserveParentToolDeclarations := r.threadMCPServersDisabled(threadID) &&
		features.Enabled(cfg.FeatureSettings(), "prediction_preserve_parent_tools")
	if item, err := r.deferredToolsWorldStateForTurnWithFreshWindow(threadID, turnRuntime, cfg, preserveParentToolDeclarations, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	// Rust #59633 publishes retained command sessions through incremental world
	// state. The turn-start section is part of the window prefix so a compaction
	// replacement re-installs it.
	writeStdinAvailable := cfg != nil && features.Enabled(cfg.FeatureSettings(), "unified_exec")
	if turnRuntime != nil {
		writeStdinAvailable = turnRuntime.ExposesTool(tool.DefaultWriteStdinToolName)
	}
	commandSessions := commandSessionsSectionResult{}
	if result, commandSessionsErr := r.commandSessionsWorldStateSection(threadID, turnID, cfg, writeStdinAvailable, time.UnixMilli(startedAtMS).UTC(), freshWindow); commandSessionsErr != nil {
		return nil, commandSessionsErr
	} else if result.Item != nil {
		inputItems = append(inputItems, result.Item)
		commandSessions = result
	}
	if item, err := r.pluginGuidanceWorldStateInputItemWithFreshWindow(threadID, modelInfo, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
	}
	var appsGuidanceItems []session.Item
	if item, err := r.appsGuidanceWorldStateInputItemWithFreshWindow(threadID, cfg, modelInfo, freshWindow); err != nil {
		return nil, err
	} else if item != nil {
		inputItems = append(inputItems, item)
		appsGuidanceItems = append(appsGuidanceItems, appsGuidanceSessionItem(turnID, item, time.UnixMilli(startedAtMS).UTC()))
	}
	recommendedPluginItems := r.recommendedPluginInputItems(threadID, cfg, modelInfo)
	inputItems = append(inputItems, r.explicitAppInputItems(threadID, params, cfg)...)
	// Rust #45716: the explicitly named connectors join the thread's selection
	// (which decides whether a later app call is explicit or implicit) and each
	// mention is reported.
	r.rememberExplicitAppMentions(ctx, threadID, turnID, connectionID, params, cfg, modelProviderConfig.Model)
	// Rust reports each explicitly mentioned plugin once per turn (the same
	// turn-input walk that tracks app mentions).
	r.rememberExplicitPluginMentions(ctx, threadID, turnID, connectionID, params, cfg, modelProviderConfig.Model)
	currentTimeState := r.newCurrentTimeReminderTurnState(threadID)
	// Rust records the accepted user input (or standalone tool output) before
	// the first sampling request, so this inference follows a user or
	// tool-output boundary.
	currentTimeState.noteUserOrToolOutputBoundary()
	currentTimeInputItems, currentTimeSessionItems, err := r.currentTimeReminderInputItems(ctx, threadID, turnID, cfg, params, time.UnixMilli(startedAtMS).UTC(), currentTimeState)
	if err != nil {
		return nil, err
	}
	inputItems = append(inputItems, currentTimeInputItems...)
	// Rust #70557: memory read-path instructions are contributed as typed
	// developer-policy fragments (kind "memories.instructions"), not appended to
	// the base instructions string. V1 is a single fragment; V2 is split at
	// UTF-8 boundaries into <=8,900-byte fragments. The first turn of a context
	// window emits them; later turns replay the recorded item from history.
	// A context window emits the memory fragment once. Later turns replay it
	// from history instead of contributing it again, which also keeps a
	// compaction's replacement context as the window's only fresh copy.
	memoryActive := memoryToolContextActive(cfg)
	memoryItem := r.memoryToolDeveloperInputItem(cfg)
	memorySessionItems := []session.Item{}
	if memoryActive && memoryItem != nil && !inputItemsContainMemoryInstructions(historyItems) {
		inputItems = append(inputItems, memoryItem)
		if item, ok := memoryToolDeveloperSessionItem(turnID, memoryItem, time.UnixMilli(startedAtMS).UTC()); ok {
			memorySessionItems = append(memorySessionItems, item)
		}
	}
	// Rust #47349 appends recommended plugins to the shared developer context
	// after every other section, so they are emitted last here as well.
	inputItems = append(inputItems, recommendedPluginItems...)
	stepInstructionBase := instructions
	instructions = r.instructionsWithPluginContextForTurn(threadID, turnID, cfg, params, instructions)
	var skillInputItems []any
	var postToolInputItems turn.ToolPostExecutionInputItems
	skillBaseInstructions := instructions
	instructions, skillInputItems, postToolInputItems, err = r.instructionsWithSkillsContextForTurn(ctx, threadID, turnID, cfg, params, instructions)
	if err != nil {
		return nil, err
	}
	if freshWindow {
		// Rust's fresh-window developer bundle carries only the skills catalog
		// (and permissions appended below). Keep Instructions separate.
		_ = skillBaseInstructions
		skillInputItems = truncateSkillDeveloperItems(skillInputItems)
	}
	if r.analyticsThreadSnapshot(threadID).IsFirstTurn {
		_ = skillBaseInstructions
		skillInputItems = truncateSkillDeveloperItems(skillInputItems)
	}
	if len(permissionsItems) > 0 {
		skillInputItems = mergePermissionsIntoSkillInstructionItems(skillInputItems, permissionsItems)
	}
	if len(skillInputItems) == 0 && len(permissionsItems) > 0 && cfg != nil && cfg.IncludeSkillInstructions() {
		// The skills catalog is delivered through `instructions` in Go; Rust
		// records the combined skills/permissions developer item even when no
		// explicit skill mention was selected.
		skillInputItems = []any{model.DeveloperMessageInputItem("<skills_instructions>\n" + strings.TrimSpace(instructions) + "\n</skills_instructions>")}
		merged := mergePermissionsIntoSkillInstructionItems(skillInputItems, permissionsItems)
		if len(merged) > 0 {
			skillInputItems = merged
		}
	}
	sessionItems := additionalContextSessionItems(turnID, additionalContextItems, time.UnixMilli(startedAtMS).UTC())
	// Rust #66370: a scheduled run can get its whole prompt from additional
	// context, so keep the prompt itself ahead of the reply. When the rendered
	// world-state item is already present (for example an unchanged context on a
	// later turn), append the display-only projection so the prompt stays visible.
	if item, ok := contextOnlyPromptSessionItem(turnID, params, time.UnixMilli(startedAtMS).UTC()); ok {
		sessionItems = append(sessionItems, item)
	}
	sessionItems = append(sessionItems, hookEncryptedContextSessionItems(turnID, params.HookEncryptedContexts, time.UnixMilli(startedAtMS).UTC())...)
	sessionItems = append(sessionItems, appsGuidanceItems...)
	sessionItems = append(sessionItems, currentTimeSessionItems...)
	sessionItems = append(sessionItems, realtimeStateSessionItems...)
	sessionItems = append(sessionItems, permissionsSessionItems...)
	sessionItems = append(sessionItems, clockNoticeSessionItems...)
	sessionItems = append(sessionItems, collaborationModeSessionItems...)
	sessionItems = append(sessionItems, persistentModeSessionItems...)
	sessionItems = append(sessionItems, skillInstructionSessionItemsForTurn(turnID, skillInputItems, time.UnixMilli(startedAtMS).UTC())...)
	if len(permissionsItems) > 0 && len(skillInputItems) == 0 {
		sessionItems = append(sessionItems, permissionsWorldStateSessionItemsForTurn(turnID, permissionsItems, time.UnixMilli(startedAtMS).UTC())...)
	}
	sessionItems = append(sessionItems, memorySessionItems...)
	if commandSessions.SessionItem.ID != "" {
		sessionItems = append(sessionItems, commandSessions.SessionItem)
	}
	var extraSessionItemsMu sync.Mutex
	extraSessionItems := []session.Item{}
	var recordExtraSessionItems func([]session.Item)
	appendExtraSessionItems := func(items []session.Item) {
		if len(items) == 0 {
			return
		}
		extraSessionItemsMu.Lock()
		extraSessionItems = append(extraSessionItems, items...)
		extraSessionItemsMu.Unlock()
		if recordExtraSessionItems != nil {
			recordExtraSessionItems(items)
		}
	}
	extraSessionItemsSnapshot := func() []session.Item {
		extraSessionItemsMu.Lock()
		defer extraSessionItemsMu.Unlock()
		return append([]session.Item(nil), extraSessionItems...)
	}
	postToolInputItems = r.currentTimePostToolInputItems(threadID, turnID, cfg, params, currentTimeState, postToolInputItems, appendExtraSessionItems)
	postToolInputItems = r.networkApprovalPostToolInputItems(threadID, turnID, postToolInputItems, appendExtraSessionItems)
	inputItems = append(inputItems, skillInputItems...)
	initialContextItems := append([]any(nil), inputItems[historyInputItemCount:]...)
	// A compaction replacement window installs fresh initial context from
	// InitialContextItems, so the freshly rendered memory fragments belong there
	// even when this turn replayed them from history instead of re-emitting.
	if memoryActive && memoryItem != nil && !inputItemsContainMemoryInstructions(initialContextItems) {
		initialContextItems = append(initialContextItems, memoryItem)
	}
	// Rust records the window-opening developer/user context as response-only
	// rollout items on the first turn (before the accepted user prompt), while
	// keeping it out of the thread-visible item list.
	if freshWindow || r.analyticsThreadSnapshot(threadID).IsFirstTurn {
		initialContextItems = ensureInitialContextInstructions(initialContextItems, instructions)
		initialSessionItems, contextErr := r.initialContextSessionItemsForTurn(turnID, initialContextItems, time.UnixMilli(startedAtMS).UTC())
		if contextErr != nil {
			return nil, contextErr
		}
		sessionItems = append(initialSessionItems, sessionItems...)
	}
	// Rust #54053: the request's client-metadata update (replacement then patch)
	// lands on the turn's own client metadata, which is then merged over the
	// configured Responses metadata.
	clientMetadata := turn.ApplyStartResponsesAPIClientMetadataUpdate(nil, turn.ResponsesAPIClientMetadataUpdate{
		Replacement:    params.ResponsesAPIMetadata,
		HasReplacement: params.ResponsesAPIMetadata != nil,
		Patch:          params.ResponsesAPIMetadataPatch,
	})
	// Rust #62072: keep the turn's own client-metadata document so a spawn from
	// this turn attributes its child even after the parent moves on.
	r.recordTurnClientMetadata(turnID, clientMetadata)
	extraMetadata := turn.MergeClientMetadata(cfg.ResponsesAPIClientMetadata(), clientMetadata)
	// Rust #63545: a TUI composer prompt without workspace_kind reports the
	// thread's project assignment instead. The inferred value stays out of the
	// client metadata that tools and child agents inherit.
	if inferred := r.inferredWorkspaceKind(connectionID, params); inferred != "" && strings.TrimSpace(extraMetadata["workspace_kind"]) == "" {
		extraMetadata = turn.MergeClientMetadata(extraMetadata, map[string]string{"workspace_kind": inferred})
	}
	serviceTier := r.appServiceTierForTurn(cfg, params, modelProviderConfig.Model)
	// Rust #41308: every subagent turn follows the root thread's service tier,
	// not just the spawn turn. Fast mode still gates ordinary tiers, and #46230
	// keeps a flex tier either way.
	if rootTier := r.subagentRootServiceTier(threadID); rootTier != "" {
		serviceTier = model.ServiceTierForConfiguredRequest(modelInfo, rootTier, cfg.FeatureSettings())
	}
	if r.hostTierInherits(threadID) {
		tier, err := r.readHostServiceTier(ctx)
		if err != nil {
			return nil, err
		}
		serviceTier = model.ServiceTierForConfiguredRequest(modelInfo, tier, cfg.FeatureSettings())
	}
	hostedTools, err := r.hostedToolsForTurn(params, turnRuntime)
	if err != nil {
		return nil, err
	}
	cwd := firstNonEmpty(turnCWD(params), r.services.DefaultCWD)
	permissionProfile, err := turnSandboxPermissionProfile(cfg, cwd, params)
	if err != nil {
		return nil, err
	}
	approvalPolicy := turnApprovalPolicyForTurn(cfg, params)
	protectedModel := autoReviewRequiredForModel(cfg, modelProviderConfig.Model)
	permissionProfile = protectedModelStartupPermissionProfile(protectedModel, permissionProfile)
	approvalsReviewer := turnApprovalsReviewerForTurn(cfg, params)
	if protectedModel {
		approvalsReviewer = string(config.ApprovalsReviewerAutoReview)
	}
	installationID := ""
	if r != nil && r.services.Config != nil {
		if codexHome := strings.TrimSpace(r.services.Config.CodexHome()); codexHome != "" {
			if id, err := install.ResolveInstallationID(codexHome); err == nil {
				installationID = id
			}
		}
	}
	lineage := r.responsesMetadataLineage(threadID)
	threadSnapshot := r.analyticsThreadSnapshot(threadID)
	historyInitialization := r.threadHistoryInitialization(threadID)
	unifiedExecEnabled := features.Enabled(cfg.FeatureSettings(), "unified_exec")
	if permissionProfile != nil && permissionProfile.Profile != nil && !permissionProfile.Profile.Disabled && runtime.GOOS != "linux" {
		unifiedExecEnabled = false
	}
	toolMode := ""
	autoReviewModelOverride := ""
	nodeReplAutoReviewRequired := false
	nodeReplDisabled := false
	if modelInfo != nil {
		toolMode = modelInfo.ToolMode
		autoReviewModelOverride = strings.TrimSpace(modelInfo.AutoReviewModelOverride)
		// Rust #42744/#43447: the model-owned Guardian computer-use policy wins
		// over the legacy node_repl_auto_review_required bit here too, so the
		// turn metadata agrees with review evidence and compaction metadata.
		nodeReplAutoReviewRequired = nodeReplAutoReviewRequiredForModel(modelInfo)
		nodeReplDisabled = modelInfo.NodeReplDisabled
	}
	toolMode = model.ResolveToolMode(toolMode, cfg.FeatureSettings())
	// Reasoning-effort overrides (Rust #43110/#43795): decide the trusted update
	// before pinning the request baseline for this context window.
	reasoningEffortOverride := r.reasoningEffortOverrideEnabled(threadID, cfg, modelInfo, modelProviderConfig.ProviderID)
	reasoningEffortModel := reasoningEffortModelSlug(modelInfo, modelProviderConfig.Model)
	overrideEffort, overrideAvailable := r.effortForConfigurationUpdate(threadID, cfg, params, modelInfo, modelProviderConfig.ProviderID)
	// Compaction renders a replacement context instead of issuing a sampling
	// request: it reuses the pinned effort and must neither retire the pin nor
	// record a new trusted configuration_update (Rust #51117, #43796).
	overrideInputItems := []any(nil)
	requestEffortUsage := requestEffortCompaction
	if consumePrewarm {
		overrideInputItems = r.reasoningEffortOverrideInputItems(threadID, reasoningEffortModel, overrideEffort, overrideAvailable, historyItems)
		requestEffortUsage = requestEffortSampling
	}
	requestReasoningEffort := r.reasoningEffortForRequestWithModel(threadID, modelInfo, catalogModelOrigin(modelCatalog), reasoningEffortModel, appReasoningEffortForTurn(cfg, params), reasoningEffortOverride, overrideEffort, overrideAvailable, requestEffortUsage)
	r.refreshSkillTurnMetricsIdentity(threadID, turnID, reasoningEffortModel, requestReasoningEffort)
	// Rust #51480: a responses-lite context window records its tool declarations
	// once and replays them unchanged. The recorded prefix is placed ahead of the
	// conversation so a resumed window never moves the declarations it already
	// sent, and the runner reuses the recorded items instead of rebuilding them.
	//
	// Rust #50540: with incremental tools the catalog lives in the window's
	// history instead. A window records its catalog and base instructions at its
	// start, and a later turn of the same window appends only added or changed
	// declarations (plus removal notices), so the declarations that were already
	// sent keep their position.
	declarationItems := []any{}
	historyInputOffset := 0
	incrementalActive := false
	if incrementalToolsEnabledForTurn(cfg, modelInfo, modelProviderConfig.ProviderID) {
		var execDefinitions *codemode.ExecDefinitions
		if features.Enabled(cfg.FeatureSettings(), "incremental_exec_tools") && turnRuntime != nil {
			execDefinitions = turnRuntime.IncrementalExecDefinitions(toolMode, cfg.DisableCodeModeInProcessFallback())
		}
		incremental, incrementalErr := r.incrementalToolCatalogForTurnWithOptions(
			threadID,
			historyItems,
			responsesLiteToolDeclarations(turnRuntime, toolMode, cfg.DisableCodeModeInProcessFallback(), hostedTools),
			instructions,
			modelProviderConfig.Model,
			turnID,
			time.UnixMilli(startedAtMS).UTC(),
			incrementalToolCatalogOptions{
				messageOverrides:           incrementalToolMessageOverrides(modelInfo.ModelMessages),
				preserveParentTools:        preserveParentToolDeclarations,
				execDefinitions:            execDefinitions,
				directToolNamespaceUpdates: features.Enabled(cfg.FeatureSettings(), "direct_tool_namespace_updates"),
			},
		)
		if incrementalErr != nil {
			return nil, incrementalErr
		}
		incrementalActive = incremental.Active
		if incremental.Active {
			if incremental.Prefix {
				declarationItems = incremental.Items
				if len(declarationItems) > 0 {
					inputItems = append(append([]any(nil), declarationItems...), inputItems...)
					initialContextItems = append(append([]any(nil), declarationItems...), initialContextItems...)
					historyInputOffset += len(declarationItems)
				}
			} else if len(incremental.Items) > 0 {
				inputItems = append(inputItems, incremental.Items...)
				initialContextItems = append(initialContextItems, incremental.Items...)
			}
		}
	}
	if !incrementalActive {
		declarationItems = r.responsesLiteWindowDeclarationItemsForTurn(threadID, historyItems, modelInfo.UseResponsesLite, features.Enabled(cfg.FeatureSettings(), "incremental_tools"), hostedTools, instructions)
		if len(declarationItems) > 0 {
			inputItems = append(append([]any(nil), declarationItems...), inputItems...)
			initialContextItems = append(append([]any(nil), declarationItems...), initialContextItems...)
			historyInputOffset += len(declarationItems)
		}
	}
	// A compaction replacement window installs fresh initial context from
	// InitialContextItems, so the freshly rendered memory fragments belong there
	// even when this turn replayed them from history instead of re-emitting.
	if memoryActive && memoryItem != nil && !inputItemsContainMemoryInstructions(initialContextItems) {
		initialContextItems = append(initialContextItems, memoryItem)
	}
	initialContextItems = ensureInitialContextInstructions(initialContextItems, instructions)
	return &appTurnRunConfig{
		Model:                   modelProviderConfig.Model,
		ModelInfo:               modelInfo,
		ModelOrigin:             catalogModelOrigin(modelCatalog),
		AutoReviewModelOverride: autoReviewModelOverride,
		ToolMode:                toolMode,
		IncrementalTools:        incrementalActive,
		DisableCodeModeFallback: cfg.DisableCodeModeInProcessFallback(),
		ProviderID:              modelProviderConfig.ProviderID,
		Instructions:            instructions,
		StepInstructionBase:     stepInstructionBase,
		Originator:              strings.TrimSpace(params.Originator),
		SessionID:               firstNonEmpty(lineage.SessionID, threadSnapshot.SessionID, threadID),
		ThreadSource:            lineage.ThreadSource,
		SubagentSource:          lineage.SubagentKind,
		ParentThreadID:          lineage.ParentThreadID,
		ParentTurnID:            strings.TrimSpace(params.ParentTurnID),
		RootTurnID:              effectiveRootTurnID(params.RootTurnID, turnID, params.ParentTurnID, lineage.SubagentHeader),
		InitiatingAgentPath:     strings.TrimSpace(params.InitiatingAgentPath),
		Ephemeral:               threadSnapshot.Ephemeral,
		WorkspaceKind:           strings.TrimSpace(extraMetadata["workspace_kind"]),
		NumInputImages:          countTurnStartInputImages(params),
		IsFirstTurn:             threadSnapshot.IsFirstTurn,
		ApprovalPolicy:          string(approvalPolicy),
		ApprovalsReviewer:       approvalsReviewer,
		GuardianV2Enabled:       guardianV2AnalyticsEnabled(cfg, modelProviderConfig.Model),
		MultiAgentVersion:       r.turnAnalyticsMultiAgentVersion(threadID, cfg),
		SandboxPolicy:           analyticsSandboxPolicy(permissionProfile, cwd),
		SandboxNetworkAccess:    analyticsSandboxNetworkAccess(permissionProfile),
		PermissionProfileJSON:   sandboxPermissionProfileJSON(permissionProfile),
		SandboxPolicyJSON:       turnContextSandboxPolicyJSON(permissionProfile),
		DisabledPluginIDs:       disabledPluginIDsPointer(r.threadDisabledPluginIDs(threadID)),
		// The inventory is captured when the turn is admitted so a later plugin
		// reconciliation cannot change what the turn started with (Rust #46323).
		ActivePluginIDsAtTurnStart:    r.turnAnalyticsPluginInventory(threadID, turnID),
		CollaborationMode:             analyticsCollaborationMode(params),
		Personality:                   analyticsOptionalModeString(personality),
		InputItems:                    inputItems,
		HistoryInputItemCount:         historyInputItemCount,
		HistoryInputOffset:            historyInputOffset,
		InitialContextItems:           initialContextItems,
		CommandSessionsItem:           commandSessions.Item,
		WriteStdinAvailable:           writeStdinAvailable,
		ResponsesLiteDeclarationItems: declarationItems,
		HostedTools:                   hostedTools,
		SessionItems:                  sessionItems,
		ExtraSessionItems:             extraSessionItemsSnapshot,
		PostToolInputItems:            postToolInputItems,
		RecordExtraSessionItems: func(record func([]session.Item)) {
			recordExtraSessionItems = record
		},
		PreviousResponseID:             previousResponseID,
		PreviousResponseFromPrewarm:    previousResponseFromPrewarm,
		ParallelToolCalls:              r.modelSupportsParallelToolCalls(modelProviderConfig.Model, params.Originator),
		ReasoningEffort:                requestReasoningEffort,
		ReasoningSummary:               turnReasoningSummary(cfg, params),
		ReasoningEffortOverrideEnabled: reasoningEffortOverride,
		OverrideInputItems:             overrideInputItems,
		ConcurrentReasoningSummaries:   features.Enabled(cfg.FeatureSettings(), "concurrent_reasoning_summaries"),
		ModelVerbosity:                 firstNonEmpty(stringConfigValue(cfg, "model_verbosity"), stringConfigValue(cfg, "modelVerbosity")),
		IncludeTimingMetrics:           appIncludeTimingMetrics(cfg),
		BetaFeaturesHeader:             features.ModelClientBetaFeaturesHeader(cfg.FeatureSettings()),
		ItemIDsEnabled:                 cfg.FeatureSettings()["item_ids"],
		PromptCacheKey:                 r.responsesPromptCacheKey(threadID, lineage, threadSnapshot.Ephemeral),
		PromptCacheTTL:                 stringPtrValue(params.PromptCacheTTL),
		ServiceTier:                    serviceTier,
		CyberAccessProgram:             appCyberAccessProgramForTurn(params, modelProviderConfig.ProviderID),
		RequestCountry:                 requestCountryForTurn(r.requestCountryForThread(threadID), params),
		DirectOnlyToolNamespaces:       cloneStringSlicePointer(params.DirectOnlyToolNamespaces),
		// Rust #46501: the span carries the usage-tag document alongside the
		// turn's resolved settings.
		UsageTags:                             UsageTagsForTurn(cfg, cfg.FeatureSettings(), modelInfo, serviceTier),
		Store:                                 modelProviderConfig.Store,
		AttestationProvider:                   r.appServerAttestationProvider(),
		UnifiedExecEnabled:                    unifiedExecEnabled,
		ExecutedToolCallMetadataEnabled:       features.Enabled(cfg.FeatureSettings(), "executed_tool_call_metadata"),
		ConnectorResultBodyPassthroughEnabled: features.Enabled(cfg.FeatureSettings(), "connector_tool_result_passthrough"),
		LogAgentResponses:                     cfg.Otel().AgentResponseLoggingEnabled(),
		ImageResizeNoticeEnabled:              features.Enabled(cfg.FeatureSettings(), "image_resize_notice"),
		Config:                                cfg,
		ConfiguredTokenBudget:                 configuredTokenBudget,
		UseModelTokenBudgetDefaults:           useModelTokenBudgetDefaults,
		TokenBudgetFeatureEnabled:             featureEnabled,
		PreparedWindowHint:                    preparedWindowHint,
		ClientMetadata: turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
			InstallationID:             installationID,
			SessionID:                  firstNonEmpty(lineage.SessionID, threadID),
			ThreadID:                   threadID,
			TurnID:                     turnID,
			WindowID:                   r.windowIDForThread(threadID),
			ContextWindowID:            r.contextWindowIDForThread(threadID),
			WindowNumber:               uint64PtrAppserver(r.windowNumberForThread(threadID)),
			RequestKind:                codexapi.ClientRequestTurn,
			ForkedFromThreadID:         lineage.ForkedFromThreadID,
			ForkedFromOrdinalExclusive: lineage.ForkedFromOrdinalExclusive,
			ParentThreadID:             lineage.ParentThreadID,
			ParentTurnID:               params.ParentTurnID,
			RootTurnID:                 effectiveRootTurnID(params.RootTurnID, turnID, params.ParentTurnID, lineage.SubagentHeader),
			SubagentHeader:             lineage.SubagentHeader,
			SubagentKind:               lineage.SubagentKind,
			ThreadSource:               lineage.ThreadSource,
			TurnTrigger:                params.TurnTrigger,
			CodexVersion:               appServerVersion(),
			SandboxMode:                permissionProfilePolicyTag(permissionProfile, cwd),
			AgentName:                  r.agentNameForThread(threadID),
			Model:                      modelProviderConfig.Model,
			ReasoningEffort:            requestReasoningEffort,
			// Rust #70026: history ingestion follows tools.history, independent
			// of notes tools and recent-note preloading.
			HistoryIngestRequested:     r.historyNotesSelectionForTurn(cfg, params).History,
			HistoryInitialization:      historyInitialization,
			AutoReviewEnabled:          autoReviewEnabledForTurn(cfg, params),
			NodeReplAutoReviewRequired: &nodeReplAutoReviewRequired,
			NodeReplDisabled:           &nodeReplDisabled,
			AnalyticsEnabled:           r.analyticsEnabledOptionForThread(threadID),
			Extra:                      extraMetadata,
			ResponsesAPIMetadata:       cfg.ResponsesAPIMetadata(),
			StartedAtMS:                startedAtMS,
			UseResponsesLite:           r.modelUsesResponsesLite(modelProviderConfig.Model),
		}),
	}, nil
}

// autoReviewEnabledForTurn mirrors Rust routes_approval_policy_to_guardian
// (Rust f2a6f2585c): auto-review is enabled when the effective approval policy
// routes to Guardian (on-request or granular) with the auto_review reviewer.
// turnReasoningSummary resolves the reasoning summary sent with the model
// request: an explicit turn/settings override wins, otherwise the effective
// `model_reasoning_summary` config value applies (Rust
// TurnContext::reasoning_summary, #43921). The model's default applies when
// neither is set.
func turnReasoningSummary(cfg *config.Config, params *turn.TurnStartParams) string {
	if params != nil && params.Summary != nil {
		if value := strings.TrimSpace(*params.Summary); value != "" {
			return value
		}
	}
	return stringConfigValue(cfg, "model_reasoning_summary")
}

func autoReviewEnabledForTurn(cfg *config.Config, params *turn.TurnStartParams) *bool {
	enabled := false
	reviewer := strings.TrimSpace(turnApprovalsReviewerForTurn(cfg, params))
	if approvalPolicyRoutesToGuardian(turnApprovalPolicyForTurn(cfg, params)) && strings.EqualFold(reviewer, string(config.ApprovalsReviewerAutoReview)) {
		enabled = true
	}
	return &enabled
}

// approvalPolicyRoutesToGuardian mirrors Rust's
// guardian::routes_approval_policy_to_guardian for the auto_review reviewer: only
// on-request and granular approval policies reach Guardian.
func approvalPolicyRoutesToGuardian(policy sandbox.AskForApproval) bool {
	return policy == sandbox.ApprovalOnRequest || policy == sandbox.ApprovalGranular
}

// turnEnvironmentContextInputItem mirrors Rust's per-turn world-state context.
// In particular, the shell reported here must be the same primary environment
// shell that exec_command will use, otherwise models can emit syntax for the
// host shell (for example a POSIX heredoc) and hand it to remote PowerShell.
//
// A stalled external clock is nonfatal once `nonfatal_clock_read_errors` is
// enabled (#46006): the environment context renders without a date and the
// CurrentTimeUnavailable notice is returned alongside it.
func (r *RuntimeRouter) turnEnvironmentContextInputItemForTurn(ctx context.Context, threadID string, turnID string, params *turn.TurnStartParams, cfg *config.Config) ([]any, []session.Item, error) {
	return r.turnEnvironmentContextInputItemForTurnWithFreshWindow(ctx, threadID, turnID, params, cfg, false)
}

func (r *RuntimeRouter) turnEnvironmentContextInputItemForTurnWithFreshWindow(ctx context.Context, threadID string, turnID string, params *turn.TurnStartParams, cfg *config.Config, freshWindow bool) ([]any, []session.Item, error) {
	if cfg != nil && !cfg.IncludeEnvironmentContext() {
		return nil, nil, nil
	}
	turnID = strings.TrimSpace(turnID)
	current, emitNotice, err := r.environmentClockForTurn(ctx, threadID, turnID, cfg)
	if err != nil {
		return nil, nil, err
	}
	params = r.environmentContextParams(threadID, params)
	shellVersion := r.powershellShellVersionForTurn(ctx, cfg, params)
	deferEnvironmentContext := false
	if params != nil {
		modelID := firstNonEmpty(strings.TrimSpace(params.Model), stringConfigValue(cfg, "model"))
		if modelInfo := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, params.Originator); modelInfo != nil {
			deferEnvironmentContext = modelInfo.DeferEnvironmentContext
		}
	}
	perEnvironment := cfg != nil && features.Enabled(cfg.FeatureSettings(), "per_environment_context")
	filesystemFormat := sandbox.FileSystemContextFull
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "compact_filesystem_context") {
		filesystemFormat = sandbox.FileSystemContextCompact
	}
	var managedNetwork *config.NetworkRequirements
	if cfg != nil && cfg.Requirements != nil {
		managedNetwork = cfg.Requirements.Network
	}
	utcEnvironmentDate := features.Enabled(cfg.FeatureSettings(), "utc_environment_date")
	statusMode := environmentStatusModeForConfig(cfg)
	section := r.environmentWorldStateSectionForTurnWithMode(ctx, params, current, localTimezoneName(), shellVersion, cfg.IncludeEnvironmentContextTime(), utcEnvironmentDate, perEnvironment, filesystemFormat, managedNetwork, statusMode)
	if deferEnvironmentContext {
		// Rust #68048: the active model's catalog entry decides whether the
		// prompt carries environment IDs only; details stay behind
		// environment_info.
		section = section.rosterSection()
	}
	// Rust reads the host roster only after the environment diff selected its
	// updates (WorldState::resolve_host_roster), so a turn whose environment
	// context did not change must not consult the agent session reader.
	subagents := ""
	subagentsLoaded := false
	loadSubagents := func() string {
		if !subagentsLoaded {
			subagentsLoaded = true
			subagents = r.environmentWorldStateSubagents(ctx, threadID)
		}
		return subagents
	}
	text := ""
	if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, true); recordErr == nil && record != nil {
		if freshWindow {
			transition, transitionErr := r.recordEnvironmentWorldStateWithMode(record, section, true, true, loadSubagents, statusMode)
			if transitionErr != nil {
				return nil, nil, transitionErr
			}
			_ = transition
			text = wrapEnvironmentContext(section.renderFullWithMode(environmentWorldStateRemovals{}, loadSubagents(), statusMode))
		} else {
			transition, transitionErr := r.recordEnvironmentWorldStateWithMode(record, section, true, true, loadSubagents, statusMode)
			if transitionErr != nil {
				return nil, nil, transitionErr
			}
			if transition.Fragment != "" {
				text = wrapEnvironmentContext(transition.Fragment)
			}
		}
	} else {
		// Without a persisted snapshot the section has no previous state, so
		// Rust renders it in full (PreviousSectionState::Absent).
		text = wrapEnvironmentContext(section.renderFullWithMode(environmentWorldStateRemovals{}, loadSubagents(), statusMode))
	}
	items := []any{}
	sessionItems := []session.Item{}
	if emitNotice {
		noticeInput, noticeSessionItems := currentTimeUnavailableNotice(turnID, time.Now().UTC())
		items = append(items, noticeInput...)
		sessionItems = append(sessionItems, noticeSessionItems...)
	}
	if text != "" {
		items = append(items, model.UserMessageInputItem(text))
	}
	return items, sessionItems, nil
}

// environmentClockForTurn mirrors Rust's environment-date clock read: an
// external clock source goes through the shared read_clock_for_context path,
// while other sources use the router's own clock. A nil time means the caller
// renders without a date.
func (r *RuntimeRouter) environmentClockForTurn(ctx context.Context, threadID string, turnID string, cfg *config.Config) (*time.Time, bool, error) {
	if cfg != nil && !cfg.IncludeEnvironmentContextTime() {
		// Rust #52164 (core/src/session/world_state.rs): with the environment
		// time disabled the date is None without a clock read, so a stalled
		// provider can neither fail the context nor emit the
		// CurrentTimeUnavailable notice.
		return nil, false, nil
	}
	if cfg != nil {
		if reminder := cfg.CurrentTimeReminder(); reminder != nil && reminder.Enabled && reminder.ClockSource == config.CurrentTimeSourceExternal {
			return r.readClockForContext(threadID, turnID, cfg)
		}
	}
	now := runtimeRouterClockTime(r)
	return &now, false, nil
}

func (r *RuntimeRouter) turnEnvironmentContextInputItem(params *turn.TurnStartParams) any {
	params = r.environmentContextParams("", params)
	return model.UserMessageInputItem(r.turnEnvironmentContextTextAt(params, runtimeRouterClockTime(r).In(time.Local), localTimezoneName(), ""))
}

// powershellShellVersionForTurn resolves the selected PowerShell executable's
// major.minor version when the under-development powershell_shell_version feature
// is enabled for a single local PowerShell environment (Rust #41232). It returns
// an empty string otherwise.
func (r *RuntimeRouter) powershellShellVersionForTurn(ctx context.Context, cfg *config.Config, params *turn.TurnStartParams) string {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "powershell_shell_version") {
		return ""
	}
	environments := r.unifiedExecEnvironmentsForTurn(params)
	if len(environments) != 1 {
		return ""
	}
	environment := environments[0]
	// Rust's single_local_environment: a remote executor's PowerShell path is
	// not runnable on the app-server host, so the version probe only applies to
	// a local environment.
	if strings.TrimSpace(environment.ExecServerURL) != "" || environment.Shell == nil || environment.Shell.Type != tool.ShellPowerShell {
		return ""
	}
	return queryPowerShellVersion(ctx, environment.Shell.Path)
}

func runtimeRouterClockTime(r *RuntimeRouter) time.Time {
	if r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.now != nil {
		if now := r.services.ThreadRouter.now(); !now.IsZero() {
			return now
		}
	}
	return time.Now()
}

func (r *RuntimeRouter) environmentContextParams(threadID string, params *turn.TurnStartParams) *turn.TurnStartParams {
	if params == nil {
		params = &turn.TurnStartParams{}
	} else {
		clone := *params
		params = &clone
	}
	if strings.TrimSpace(params.CWD) == "" && strings.TrimSpace(threadID) != "" {
		if record, err := r.threadRecord(session.ThreadID(threadID), true, true); err == nil && record != nil {
			params.CWD = strings.TrimSpace(record.Metadata.CWD)
		}
	}
	return params
}

func (r *RuntimeRouter) turnEnvironmentContextTextAt(params *turn.TurnStartParams, now time.Time, timezone string, shellVersion string) string {
	local := now.In(time.Local)
	return r.turnEnvironmentContextTextAtDate(params, &local, timezone, shellVersion)
}

// turnEnvironmentContextTextAtDate renders the environment context with an
// optional date. A nil date omits the element, which is how a nonfatal clock
// failure renders (#46006).
func (r *RuntimeRouter) turnEnvironmentContextTextAtDate(params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string) string {
	return r.turnEnvironmentContextTextAtDateWithTime(params, date, timezone, shellVersion, true)
}

// turnEnvironmentContextTextAtDateWithTime mirrors Rust's
// `include_environment_context_time` gate (#52164): with the flag off,
// core/src/session/world_state.rs:281 leaves the date as None and
// core/src/context/world_state/environment.rs:67 filters the timezone to None,
// and the renderer (environment.rs:357-368 push_optional_element) writes nothing
// for None - so both <current_date> and <timezone> disappear entirely instead of
// rendering as empty elements. An unset flag is true (core/src/config/mod.rs:4161).
func (r *RuntimeRouter) turnEnvironmentContextTextAtDateWithTime(params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool) string {
	return r.turnEnvironmentContextText(params, date, timezone, shellVersion, includeTime, environmentWorldStateRemovals{})
}

// turnEnvironmentContextText renders the environment context, reporting values
// that were visible before and are gone now as `status="unavailable"` elements
// (Rust EnvironmentsState::render_diff, #41232/#45825).
func (r *RuntimeRouter) turnEnvironmentContextText(params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, removals environmentWorldStateRemovals) string {
	return r.turnEnvironmentContextTextWithContext(context.Background(), params, date, timezone, shellVersion, includeTime, removals)
}

func (r *RuntimeRouter) turnEnvironmentContextTextWithContext(ctx context.Context, params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, removals environmentWorldStateRemovals) string {
	return r.turnEnvironmentContextTextWithOptions(ctx, params, date, timezone, shellVersion, includeTime, false, removals, false, false, nil)
}

// turnEnvironmentContextTextWithOptions renders Rust's EnvironmentsState. The
// per_environment_context feature (#61494) groups every selected environment,
// including a single one, and describes that environment's own filesystem and
// network rules. Shared managed network requirements become
// <thread_network_requirements> so they are not mistaken for an environment's
// own domains.
func (r *RuntimeRouter) turnEnvironmentContextTextWithOptions(ctx context.Context, params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, utcDate bool, removals environmentWorldStateRemovals, perEnvironment bool, compactFilesystem bool, networkRequirements *config.NetworkRequirements) string {
	return r.turnEnvironmentContextTextWithOptionsAndMode(ctx, params, date, timezone, shellVersion, includeTime, utcDate, removals, perEnvironment, compactFilesystem, networkRequirements, environmentStatusModeInline)
}

func (r *RuntimeRouter) turnEnvironmentContextTextWithOptionsAndMode(ctx context.Context, params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, utcDate bool, removals environmentWorldStateRemovals, perEnvironment bool, compactFilesystem bool, networkRequirements *config.NetworkRequirements, statusMode environmentStatusMode) string {
	filesystemFormat := sandbox.FileSystemContextFull
	if compactFilesystem {
		filesystemFormat = sandbox.FileSystemContextCompact
	}
	section := r.environmentWorldStateSectionForTurnWithMode(ctx, params, date, timezone, shellVersion, includeTime, utcDate, perEnvironment, filesystemFormat, networkRequirements, statusMode)
	threadID := ""
	if params != nil {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	return wrapEnvironmentContext(section.renderFullWithMode(removals, r.environmentWorldStateSubagents(ctx, threadID), statusMode))
}

// renderThreadNetworkRequirements ports Rust's NetworkContext::render behind
// the per_environment_context label. Domain entries keep the requirements
// map's sorted order; allow and deny entries are separate lists.
func renderThreadNetworkRequirements(requirements *config.NetworkRequirements) string {
	if requirements == nil {
		return ""
	}
	keys := make([]string, 0, len(requirements.Domains))
	for domain := range requirements.Domains {
		keys = append(keys, domain)
	}
	sort.Strings(keys)
	allowed := make([]string, 0, len(keys))
	denied := make([]string, 0, len(keys))
	for _, domain := range keys {
		switch requirements.Domains[domain] {
		case config.NetworkAllow:
			allowed = append(allowed, domain)
		case config.NetworkDeny:
			denied = append(denied, domain)
		}
	}
	var network strings.Builder
	network.WriteString(`<network enabled="true">`)
	if len(allowed) > 0 {
		fmt.Fprintf(&network, "<allowed>%s</allowed>", strings.Join(allowed, ","))
	}
	if len(denied) > 0 {
		fmt.Fprintf(&network, "<denied>%s</denied>", strings.Join(denied, ","))
	}
	network.WriteString(`</network>`)
	return "  <thread_network_requirements>" + network.String() + "</thread_network_requirements>\n"
}

func (r *RuntimeRouter) defaultEnvironmentShellName() string {
	if r != nil && r.services.Environment != nil {
		if info := r.services.Environment.defaultShell; strings.TrimSpace(info.Name) != "" {
			return strings.TrimSpace(info.Name)
		} else if strings.TrimSpace(info.Path) != "" {
			return string(tool.DetectShellType(info.Path))
		}
	}
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	return "sh"
}

func unifiedEnvironmentShellName(environment tool.UnifiedExecEnvironment, fallback string) string {
	if environment.Shell != nil && environment.Shell.Type != "" {
		return string(environment.Shell.Type)
	}
	return strings.TrimSpace(fallback)
}

func escapeEnvironmentXML(value string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(value)); err != nil {
		return value
	}
	return b.String()
}

type appTurnAnalyticsThreadSnapshot struct {
	SessionID   string
	Ephemeral   bool
	IsFirstTurn bool
}

func (r *RuntimeRouter) analyticsThreadSnapshot(threadID string) appTurnAnalyticsThreadSnapshot {
	threadID = strings.TrimSpace(threadID)
	snapshot := appTurnAnalyticsThreadSnapshot{SessionID: threadID, IsFirstTurn: true}
	if r == nil || threadID == "" {
		return snapshot
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return snapshot
	}
	if sessionID := strings.TrimSpace(record.SessionID); sessionID != "" {
		snapshot.SessionID = sessionID
	}
	snapshot.Ephemeral = runtimeRecordEphemeral(record)
	snapshot.IsFirstTurn = len(record.Items) == 0 && len(record.Metadata.RolloutTurns) == 0
	return snapshot
}

func turnApprovalsReviewerForTurn(cfg *config.Config, params *turn.TurnStartParams) string {
	if params != nil && params.ApprovalsReviewer != nil {
		if value := strings.TrimSpace(*params.ApprovalsReviewer); value != "" {
			if autoReviewProtectedModel(cfg, params) {
				// Rust 208f05b233: models listed in auto_review.required_on_models
				// always use the auto_review reviewer.
				return string(config.ApprovalsReviewerAutoReview)
			}
			// An explicit selection still has to satisfy the managed allow-list.
			if allowed, ok := requirementApprovalsReviewers(cfg); ok && !approvalsReviewerInList(allowed, value) {
				if fallback, ok := requirementApprovalsReviewerDefault(cfg); ok {
					return fallback
				}
			}
			return value
		}
	}
	value := firstNonEmpty(
		stringConfigValue(cfg, "approvals_reviewer"),
		stringConfigValue(cfg, "approvalsReviewer"),
	)
	if autoReviewProtectedModel(cfg, params) {
		return string(config.ApprovalsReviewerAutoReview)
	}
	if value != "" && !approvalsReviewerIsRequirementDefault(cfg, value) {
		return value
	}
	// Rust #65236: an unset reviewer defaults to auto_review for an eligible
	// OpenAI session. A managed allow-list still decides whether that default
	// may apply, and otherwise keeps its own default.
	reviewer := turnDefaultApprovalsReviewer(cfg, params)
	if allowed, ok := requirementApprovalsReviewers(cfg); ok && !approvalsReviewerInList(allowed, reviewer) {
		if fallback, ok := requirementApprovalsReviewerDefault(cfg); ok {
			return fallback
		}
	}
	return reviewer
}

// turnDefaultApprovalsReviewer mirrors Rust #68884 for first-party
// workspace-write sessions whose approval policy can use Guardian.
func turnDefaultApprovalsReviewer(cfg *config.Config, params *turn.TurnStartParams) string {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "guardian_approval") ||
		!approvalPolicyRoutesToGuardian(turnApprovalPolicyForTurn(cfg, params)) {
		return string(config.ApprovalsReviewerUser)
	}
	providerID := firstNonEmpty(providerFromTurnStart(params), stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
	if providerID != model.OpenAIProviderID {
		return string(config.ApprovalsReviewerUser)
	}
	provider, err := model.ProviderForConfigID(cfg.Values, providerID, stringConfigValue(cfg, "openai_base_url"))
	if err == nil && (provider.BaseURL == "" || runtimeauth.IsOpenAIAPIURL(provider.BaseURL)) && turnPermissionsAreWorkspaceWrite(cfg, params) {
		return string(config.ApprovalsReviewerAutoReview)
	}
	return string(config.ApprovalsReviewerUser)
}

// turnPermissionsAreWorkspaceWrite reports whether the turn's effective
// permission profile maps to Rust's SandboxModeRequirement::WorkspaceWrite,
// which is the permission shape Rust requires before defaulting a session to
// auto_review.
func turnPermissionsAreWorkspaceWrite(cfg *config.Config, params *turn.TurnStartParams) bool {
	cwd := ""
	if params != nil {
		cwd = strings.TrimSpace(params.CWD)
	}
	var roots []string
	if params != nil {
		roots = params.RuntimeWorkspaceRoots
		if params.Environments != nil {
			roots = []string{}
			if len(params.Environments) == 1 {
				selection := params.Environments[0]
				roots = append(roots, stringSliceFromAny(firstNonNil(selection["workspaceRoots"], selection["workspace_roots"]))...)
			}
		}
	}
	resolution, err := threadDefaultSandboxPermissionProfileWithRoots(cfg, cwd, params, roots)
	if err != nil || resolution == nil {
		return false
	}
	return permissionProfileRequiresWorkspaceWrite(resolution.Profile)
}

// permissionProfileRequiresWorkspaceWrite mirrors Rust's
// sandbox_mode_requirement_for_permission_profile for the workspace-write
// requirement: a managed profile that grants some writable file-system entry
// but not full-disk write access. A disabled full-access profile or an
// external-sandbox profile therefore does not qualify, and neither does a
// profile whose only writable entries were materialized away, such as a
// `:workspace_roots` write grant with no workspace roots.
func permissionProfileRequiresWorkspaceWrite(profile *sandbox.PermissionProfile) bool {
	if profile == nil || profile.Disabled {
		return false
	}
	if sandbox.PermissionProfileHasFullDiskWriteAccess(profile) {
		return false
	}
	for _, entry := range profile.RuntimeFileSystemEntries() {
		if strings.EqualFold(string(entry.Access), string(sandbox.FileSystemAccessWrite)) {
			return true
		}
	}
	return false
}

// requirementApprovalsReviewers returns the managed allow-list for the reviewer.
func requirementApprovalsReviewers(cfg *config.Config) ([]config.ApprovalsReviewer, bool) {
	if cfg == nil || cfg.Requirements == nil || cfg.Requirements.AllowedApprovalsReviewers == nil {
		return nil, false
	}
	return cfg.Requirements.AllowedApprovalsReviewers, true
}

// requirementApprovalsReviewerDefault is the reviewer a managed allow-list
// applies when the session's own choice is not permitted: the first allowed
// entry, matching Rust's Constrained<ApprovalsReviewer>.
func requirementApprovalsReviewerDefault(cfg *config.Config) (string, bool) {
	allowed, ok := requirementApprovalsReviewers(cfg)
	if !ok || len(allowed) == 0 {
		return "", false
	}
	return string(allowed[0]), true
}

// approvalsReviewerIsRequirementDefault reports that value is only the managed
// allow-list's own default rather than a configured selection, so an eligible
// session may still prefer auto_review when the allow-list accepts it.
func approvalsReviewerIsRequirementDefault(cfg *config.Config, value string) bool {
	fallback, ok := requirementApprovalsReviewerDefault(cfg)
	if !ok || !strings.EqualFold(strings.TrimSpace(value), fallback) {
		return false
	}
	layers := cfg.ConfigLayers()
	if len(layers) == 0 {
		return false
	}
	for _, layer := range layers {
		if layer.DisabledReason != nil {
			continue
		}
		values, _ := layer.Config.(map[string]any)
		if firstNonEmpty(stringFromAny(values["approvals_reviewer"]), stringFromAny(values["approvalsReviewer"])) != "" {
			return false
		}
	}
	return true
}

func approvalsReviewerInList(allowed []config.ApprovalsReviewer, reviewer string) bool {
	for _, candidate := range allowed {
		if strings.EqualFold(strings.TrimSpace(reviewer), string(candidate)) {
			return true
		}
	}
	return false
}

// autoReviewProtectedModel reports whether the effective turn model is listed in
// auto_review.required_on_models (Rust 208f05b233).
func autoReviewProtectedModel(cfg *config.Config, params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	model := strings.TrimSpace(params.Model)
	if model == "" && cfg != nil {
		model = stringConfigValue(cfg, "model")
	}
	return autoReviewRequiredForModel(cfg, model)
}

func analyticsSandboxPolicy(resolution *config.SandboxPermissionProfileResolution, cwd string) string {
	if resolution == nil || resolution.Profile == nil {
		return ""
	}
	profile := resolution.Profile
	if profile.Disabled {
		return "full_access"
	}
	policy := profile.SandboxPolicy
	if policy == nil {
		if profile.AllowsNetwork() {
			return "full_access"
		}
		return "read_only"
	}
	if policy.HasFullDiskWriteAccess() {
		if profile.AllowsNetwork() {
			return "full_access"
		}
		return "external_sandbox"
	}
	if len(policy.GetWritableRootsWithCWD(cwd)) == 0 {
		return "read_only"
	}
	return "workspace_write"
}

func analyticsSandboxNetworkAccess(resolution *config.SandboxPermissionProfileResolution) bool {
	return resolution != nil && resolution.Profile != nil && resolution.Profile.AllowsNetwork()
}

// guardianV2AnalyticsEnabled mirrors Rust #42144's turn analytics flag: the
// feature must be enabled and managed requirements must not force auto-review
// for this model. Rust also bypasses the requirement gate for computer-use-only
// review scopes; Go does not model a review scope yet.
func guardianV2AnalyticsEnabled(cfg *config.Config, model string) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "guardianv2") {
		return false
	}
	return !autoReviewRequiredForModel(cfg, model)
}

// autoReviewRequiredForModel mirrors Rust's auto_review_required_for_model
// (codex-rs/config/src/config_requirements.rs, Rust 208f05b233): models listed
// in auto_review.required_on_models (or their exact provider-alias suffix) must
// use the auto_review reviewer while preserving the configured approval policy.
func autoReviewRequiredForModel(cfg *config.Config, model string) bool {
	if cfg == nil || cfg.Requirements == nil {
		return false
	}
	return cfg.Requirements.AutoReviewRequiredForModel(model)
}

// permissionProfilePolicyTag mirrors Rust's permission_profile_policy_tag
// (codex-rs/core/src/sandbox_tags.rs, Rust 4ca25a2c4e): it derives the
// `sandbox_mode` turn-metadata value from the effective permission profile and
// the working directory.
func permissionProfilePolicyTag(resolution *config.SandboxPermissionProfileResolution, cwd string) string {
	if resolution == nil {
		return "danger-full-access"
	}
	return permissionProfilePolicyTagFromProfile(resolution.Profile, cwd)
}

func permissionProfilePolicyTagFromProfile(profile *sandbox.PermissionProfile, cwd string) string {
	if profile == nil {
		return "danger-full-access"
	}
	if profile.Disabled {
		return "danger-full-access"
	}
	policy := profile.SandboxPolicy
	if policy == nil {
		if profile.AllowsNetwork() {
			return "danger-full-access"
		}
		return "read-only"
	}
	if policy.HasFullDiskWriteAccess() {
		return "danger-full-access"
	}
	if len(policy.GetWritableRootsWithCWD(cwd)) == 0 {
		return "read-only"
	}
	return "workspace-write"
}

func analyticsCollaborationMode(params *turn.TurnStartParams) string {
	if params != nil && params.CollaborationMode != nil {
		switch strings.ToLower(strings.TrimSpace(stringFromAny(params.CollaborationMode["mode"]))) {
		case strings.ToLower(string(ModeKindPlan)):
			return "plan"
		}
	}
	return "default"
}

func analyticsOptionalModeString(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "none") {
		return ""
	}
	return value
}

func countTurnStartInputImages(params *turn.TurnStartParams) int {
	if params == nil {
		return 0
	}
	return countTurnUserInputImages(params.Input)
}

func countTurnSteerInputImages(params *turn.TurnSteerParams) int {
	if params == nil {
		return 0
	}
	return countTurnUserInputImages(params.Input)
}

func countTurnUserInputImages(inputs []turn.TurnUserInput) int {
	count := 0
	for i := range inputs {
		input := inputs[i]
		// Rust #45794: a file reference still counts toward the image budget and
		// resize-notice numbering even though it is never resolved locally.
		if strings.TrimSpace(input.URL) != "" || strings.TrimSpace(input.Path) != "" || strings.TrimSpace(input.FileID) != "" {
			count++
		}
	}
	return count
}

func (r *RuntimeRouter) emitCodexTurnAnalyticsEvent(ctx context.Context, connectionID string, params *turn.TurnStartParams, record *turn.TurnRecord, runConfig *appTurnRunConfig, result *turn.AgentLoopResult, status TurnStatus, startedAt time.Time, completedAt time.Time, durationMS int64, steerCount int, usedDictation *bool, turnError CodexErrorInfo, codexErrorKind *string, codexErrorSubreason *string, codexErrorHTTPStatusCode *uint16, usageLimitWindowMinutes *uint16, explicitClientInterruptRequestedAtMS *uint64, timing *turn.TimingState) {
	if r == nil || r.services.Analytics == nil || params == nil || record == nil || runConfig == nil || r.threadAnalyticsDisabled(params.ThreadID) {
		return
	}
	client, ok := r.analyticsAppServerClient(connectionID)
	if !ok {
		return
	}
	var granular *telemetry.GranularApprovalConfig
	if runConfig.ApprovalPolicy == string(sandbox.ApprovalGranular) {
		granular = (*telemetry.GranularApprovalConfig)(granularApprovalConfigForTurn(runConfig.Config, params))
	}
	event := telemetry.NewCodexTurnEvent(telemetry.CodexTurnEventInput{
		ThreadID:                             params.ThreadID,
		SessionID:                            firstNonEmpty(runConfig.SessionID, params.ThreadID),
		TurnID:                               record.ID,
		VoiceSessionID:                       stringPtrIfNotEmpty(r.voiceSessionIDForTurn(record.ID)),
		RootTurnID:                           r.analyticsRootTurnIDForEvent(params.ThreadID, record.ID, rootTurnIDForTurn(params, record.ID)),
		TurnTrigger:                          codexTurnAnalyticsTrigger(params.TurnTrigger),
		CodexTurnSource:                      codexTurnAnalyticsSource(runConfig.ClientMetadata),
		AppServerClient:                      client,
		ThreadOriginator:                     runConfig.Originator,
		Runtime:                              telemetry.CurrentRuntimeMetadata(),
		Ephemeral:                            runConfig.Ephemeral,
		ThreadSource:                         stringPtrIfNotEmpty(runConfig.ThreadSource),
		InitializationMode:                   "new",
		SubagentSource:                       stringPtrIfNotEmpty(runConfig.SubagentSource),
		ParentThreadID:                       stringPtrIfNotEmpty(runConfig.ParentThreadID),
		Model:                                stringPtrIfNotEmpty(runConfig.Model),
		ModelProvider:                        runConfig.ProviderID,
		SandboxPolicy:                        stringPtrIfNotEmpty(runConfig.SandboxPolicy),
		ReasoningEffort:                      stringPtrIfNotEmpty(analyticsOptionalModeString(runConfig.ReasoningEffort)),
		ReasoningSummary:                     stringPtrIfNotEmpty(analyticsOptionalModeString(runConfig.ReasoningSummary)),
		ServiceTier:                          runConfig.ServiceTier,
		ApprovalPolicy:                       firstNonEmpty(runConfig.ApprovalPolicy, string(sandbox.ApprovalOnRequest)),
		GranularApprovalConfig:               granular,
		ApprovalsReviewer:                    firstNonEmpty(runConfig.ApprovalsReviewer, "user"),
		GuardianV2Enabled:                    runConfig.GuardianV2Enabled,
		MultiAgentVersion:                    runConfig.MultiAgentVersion,
		SandboxNetworkAccess:                 runConfig.SandboxNetworkAccess,
		ActivePluginIDsAtTurnStart:           runConfig.ActivePluginIDsAtTurnStart,
		CollaborationMode:                    stringPtrIfNotEmpty(firstNonEmpty(runConfig.CollaborationMode, "default")),
		Personality:                          stringPtrIfNotEmpty(runConfig.Personality),
		WorkspaceKind:                        stringPtrIfNotEmpty(runConfig.WorkspaceKind),
		NumInputImages:                       runConfig.NumInputImages,
		IsFirstTurn:                          runConfig.IsFirstTurn,
		Status:                               stringPtrIfNotEmpty(string(status)),
		ExplicitClientInterruptRequestedAtMS: explicitClientInterruptRequestedAtMS,
		TurnError:                            turnError,
		CodexErrorKind:                       codexErrorKind,
		CodexErrorSubreason:                  codexErrorSubreason,
		CodexErrorHTTPStatusCode:             codexErrorHTTPStatusCode,
		UsageLimitWindowMinutes:              usageLimitWindowMinutes,
		SteerCount:                           intPtrAppserver(steerCount),
		UsedDictation:                        usedDictation,
		RunningBackgroundProcessCount:        intPtrAppserver(r.requireThreadExtras().CountBackgroundTerminals(params.ThreadID)),
		ToolCounts:                           analyticsTurnToolCounts(result),
		TokenUsage:                           analyticsTurnTokenUsage(result),
		TimingProfile:                        analyticsTurnTimingProfile(result, timing),
		DurationMS:                           uint64PtrFromNonNegativeInt64(durationMS),
		StartedAt:                            uint64PtrFromUnixSeconds(startedAt),
		CompletedAt:                          uint64PtrFromUnixSeconds(completedAt),
	})
	r.services.Analytics.TrackCodexTurnEvent(ctx, event)
}

// codexTurnAnalyticsTrigger mirrors Rust TurnMetadataState::set_turn_trigger
// followed by TurnAnalyticsMetadata::turn_trigger (Rust #42003): the trigger is
// recorded unless it is blank, and analytics reports the raw value.
func codexTurnAnalyticsTrigger(trigger string) string {
	if strings.TrimSpace(trigger) == "" {
		return ""
	}
	return trigger
}

// codexTurnAnalyticsSource mirrors Rust TurnMetadataState::codex_turn_source
// (Rust #42003). The turn metadata document already applies Responses metadata
// precedence (configured responses_api_metadata over client metadata) and is
// rebuilt with accepted steer metadata, so its `source` is the effective value.
// Values above the 128-byte Responses metadata limit are omitted.
func codexTurnAnalyticsSource(clientMetadata map[string]string) *string {
	if len(clientMetadata) == 0 {
		return nil
	}
	if raw := clientMetadata[codexapi.ClientCodexTurnMetadataHeader]; raw != "" {
		var document map[string]any
		if err := json.Unmarshal([]byte(raw), &document); err == nil {
			source, ok := document["source"].(string)
			if !ok {
				return nil
			}
			return boundedTurnAnalyticsMetadataValue(source)
		}
	}
	if source, ok := clientMetadata["source"]; ok {
		return boundedTurnAnalyticsMetadataValue(source)
	}
	return nil
}

func boundedTurnAnalyticsMetadataValue(value string) *string {
	if len(value) > 128 {
		return nil
	}
	return &value
}

func (r *RuntimeRouter) analyticsAppServerClient(connectionID string) (telemetry.CodexAppServerClientMetadata, bool) {
	if r == nil {
		return telemetry.CodexAppServerClientMetadata{}, false
	}
	info, ok := r.connectionClientInfo(connectionID)
	if !ok {
		return telemetry.CodexAppServerClientMetadata{}, false
	}
	transport := r.services.AnalyticsRPCTransport
	if transport == "" {
		transport = telemetry.AppServerRPCTransportInProcess
	}
	return telemetry.CodexAppServerClientMetadata{
		ProductClientID:       initializeOriginator(info),
		ClientName:            stringPtrIfNotEmpty(strings.TrimSpace(info.Name)),
		ClientVersion:         stringPtrIfNotEmpty(strings.TrimSpace(info.Version)),
		RPCTransport:          transport,
		ExperimentalAPIEnable: r.connectionExperimentalAPI(connectionID),
	}, true
}

func analyticsTurnToolCounts(result *turn.AgentLoopResult) *telemetry.CodexTurnToolCounts {
	counts := &telemetry.CodexTurnToolCounts{}
	if result == nil {
		return counts
	}
	for i := range result.ToolExecutions {
		execution := &result.ToolExecutions[i]
		if execution.Invocation == nil {
			continue
		}
		counts.Total++
		name := execution.Invocation.ToolName
		key := name.Key()
		switch {
		case tool.IsShellCommandToolName(name):
			counts.ShellCommand++
		case key == tool.DefaultApplyPatchToolName:
			counts.FileChange++
		case name.Namespace == turn.WebSearchNamespace && name.Name == turn.WebSearchRunTool:
			counts.WebSearch++
		case strings.HasPrefix(name.Namespace, "mcp__") || strings.HasPrefix(key, "mcp__"):
			counts.MCPToolCall++
		case name.Namespace == turn.ImageGenerationNamespace && name.Name == turn.ImageGenerationToolName:
			counts.ImageGeneration++
		case strings.Contains(key, "image_generation") || strings.Contains(key, "imageGeneration"):
			counts.ImageGeneration++
		case name.Namespace == agent.MultiAgentV2Namespace:
			counts.SubagentToolCall++
		case name.Namespace != "":
			counts.DynamicToolCall++
		}
	}
	return counts
}

func analyticsTurnTokenUsage(result *turn.AgentLoopResult) *telemetry.CodexTurnTokenUsage {
	usage := tokenUsageFromAgentLoopResult(result)
	if usage == nil {
		return nil
	}
	return &telemetry.CodexTurnTokenUsage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
		TotalTokens:           usage.TotalTokens,
	}
}

func analyticsTurnTimingProfile(result *turn.AgentLoopResult, timing *turn.TimingState) telemetry.CodexTurnTimingProfile {
	var profile *turn.Profile
	if result != nil {
		profile = result.TimingProfile
	}
	if profile == nil {
		// Rust #57201: a turn that fails before its profile is frozen still
		// reports its capture coverage. Missing capture stays null, never zero.
		report := timing.CriticalPathReportSnapshot()
		return telemetry.CodexTurnTimingProfile{
			CriticalPath: telemetry.CodexTurnCriticalPath{
				Status:            string(report.Status),
				IncompleteReasons: append([]string(nil), report.IncompleteReasons...),
			},
		}
	}
	criticalPath := telemetry.CodexTurnCriticalPath{
		Status:            string(profile.CriticalPath.Status),
		IncompleteReasons: append([]string(nil), profile.CriticalPath.IncompleteReasons...),
	}
	if profile.CriticalPath.Durations != nil {
		criticalPath.Durations = &telemetry.CodexTurnCriticalPathDurations{
			DurationMS:           profile.CriticalPath.Durations.DurationMS,
			InferenceMS:          profile.CriticalPath.Durations.InferenceMS,
			SamplingMS:           profile.CriticalPath.Durations.SamplingMS,
			CompactionMS:         profile.CriticalPath.Durations.CompactionMS,
			AutoReviewMS:         profile.CriticalPath.Durations.AutoReviewMS,
			AutoReviewOverheadMS: profile.CriticalPath.Durations.AutoReviewOverheadMS,
			UserWaitMS:           profile.CriticalPath.Durations.UserWaitMS,
			ToolsMS:              profile.CriticalPath.Durations.ToolsMS,
			OverheadMS:           profile.CriticalPath.Durations.OverheadMS,
			UnknownMS:            profile.CriticalPath.Durations.UnknownMS,
		}
	}
	return telemetry.CodexTurnTimingProfile{
		CriticalPath:              criticalPath,
		BeforeFirstSamplingMS:     profile.BeforeFirstSamplingMS,
		SamplingMS:                profile.SamplingMS,
		BetweenSamplingOverheadMS: profile.BetweenSamplingOverheadMS,
		ToolBlockingMS:            profile.ToolBlockingMS,
		AfterLastSamplingMS:       profile.PendingIdleAfterSamplingMS,
		SamplingRequestCount:      profile.SamplingRequestCount,
		SamplingRetryCount:        profile.SamplingRetryCount,
		ToolsChangeCount:          profile.ToolsChangeCount,
	}
}

func intPtrAppserver(value int) *int {
	return &value
}

func uint64PtrFromNonNegativeInt64(value int64) *uint64 {
	if value < 0 {
		return nil
	}
	out := uint64(value)
	return &out
}

func uint64PtrFromUnixSeconds(value time.Time) *uint64 {
	if value.IsZero() {
		return nil
	}
	unix := value.UTC().Unix()
	if unix < 0 {
		return nil
	}
	out := uint64(unix)
	return &out
}

func (r *RuntimeRouter) steerClientMetadata(params *turn.TurnSteerParams) map[string]string {
	if r == nil || params == nil {
		return nil
	}
	update := turn.ResponsesAPIClientMetadataUpdate{
		Replacement:    params.ResponsesAPIMetadata,
		HasReplacement: params.ResponsesAPIMetadata != nil,
		Patch:          params.ResponsesAPIMetadataPatch,
	}
	if update.Empty() {
		return nil
	}
	// Rust #54053: a steer's update lands on the running turn's current client
	// metadata, so a patch keeps the entries the turn already reports.
	current := map[string]string(nil)
	if active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, params.ExpectedTurnID); active != nil && active.RunConfig != nil {
		current = cloneStringMap(active.RunConfig.ClientMetadata)
	}
	// Rust keeps the turn's own document current so a later child spawn inherits
	// the steered attribution (Rust #62072). The update lands on the live turn
	// state under the turn lock because a spawn reads it from there.
	steeredTurnID := strings.TrimSpace(params.ExpectedTurnID)
	r.threads.UpdateTurn(strings.TrimSpace(params.ThreadID), steeredTurnID, func(active *activeRuntimeTurn) {
		active.TurnClientMetadata = turn.ApplyStartResponsesAPIClientMetadataUpdate(active.turnClientMetadataDocument(), update)
		r.recordTurnClientMetadata(steeredTurnID, active.TurnClientMetadata)
	})
	return r.activeTurnClientMetadata(params.ThreadID, params.ExpectedTurnID,
		turn.ApplyStartResponsesAPIClientMetadataUpdate(current, update))
}

// activeTurnClientMetadata rebuilds a running turn's request metadata from its
// captured settings and lineage (Rust ExecutionMetadata::from_settings): the
// caller supplies any per-request extra metadata to merge over the configured
// entries.
func (r *RuntimeRouter) activeTurnClientMetadata(threadID string, turnID string, requestMetadata map[string]string) map[string]string {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(active.Params)
	if err != nil {
		cfg = nil
	}
	extraMetadata := turn.MergeClientMetadata(nil, requestMetadata)
	if cfg != nil {
		extraMetadata = turn.MergeClientMetadata(cfg.ResponsesAPIClientMetadata(), requestMetadata)
	}
	installationID := ""
	if r.services.Config != nil {
		if codexHome := strings.TrimSpace(r.services.Config.CodexHome()); codexHome != "" {
			if id, err := install.ResolveInstallationID(codexHome); err == nil {
				installationID = id
			}
		}
	}
	modelID := ""
	// Rust ExecutionMetadata::from_settings describes the issuing step, so the
	// captured model (a mid-turn settings update) wins over the configured
	// default, including the model-owned node-REPL flags (#44242).
	if active.RunConfig != nil {
		modelID = strings.TrimSpace(active.RunConfig.Model)
	}
	if modelID == "" && cfg != nil {
		modelID = stringConfigValue(cfg, "model")
	}
	nodeReplAutoReviewRequired := false
	nodeReplDisabled := false
	if modelID != "" {
		info := r.modelInfoForRuntime(modelID)
		if cfg != nil {
			info = r.modelInfoForRuntimeWithConfig(modelID, cfg)
		}
		if info != nil {
			nodeReplAutoReviewRequired = info.NodeReplAutoReviewRequired
			nodeReplDisabled = info.NodeReplDisabled
		}
	}
	lineage := r.responsesMetadataLineage(threadID)
	parentTurnID := ""
	rootTurnID := ""
	if active.Params != nil {
		parentTurnID = active.Params.ParentTurnID
		rootTurnID = active.Params.RootTurnID
	}
	rootTurnID = effectiveRootTurnID(rootTurnID, turnID, parentTurnID, lineage.SubagentHeader)
	reasoningEffort := ""
	if active.RunConfig != nil {
		reasoningEffort = strings.TrimSpace(active.RunConfig.ReasoningEffort)
	}
	if reasoningEffort == "" {
		reasoningEffort = appReasoningEffortForTurn(cfg, active.Params)
	}
	historyInitialization := r.threadHistoryInitialization(threadID)
	// Rust #69017: the history-notes gate follows the configuration the step
	// captured, so a later thread configuration change cannot flip it.
	historyNotesConfig := cfg
	if active.RunConfig != nil && active.RunConfig.Config != nil {
		historyNotesConfig = active.RunConfig.Config
	}
	return turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
		InstallationID:             installationID,
		SessionID:                  firstNonEmpty(lineage.SessionID, threadID),
		ThreadID:                   threadID,
		TurnID:                     turnID,
		WindowID:                   r.windowIDForThread(threadID),
		RequestKind:                codexapi.ClientRequestTurn,
		ForkedFromThreadID:         lineage.ForkedFromThreadID,
		ForkedFromOrdinalExclusive: lineage.ForkedFromOrdinalExclusive,
		ParentThreadID:             lineage.ParentThreadID,
		ParentTurnID:               parentTurnID,
		RootTurnID:                 rootTurnID,
		SubagentHeader:             lineage.SubagentHeader,
		SubagentKind:               lineage.SubagentKind,
		ThreadSource:               lineage.ThreadSource,
		Model:                      modelID,
		ReasoningEffort:            reasoningEffort,
		HistoryIngestRequested:     r.historyIngestRequestedForTurn(historyNotesConfig, active.Params),
		HistoryInitialization:      historyInitialization,
		NodeReplAutoReviewRequired: &nodeReplAutoReviewRequired,
		NodeReplDisabled:           &nodeReplDisabled,
		AnalyticsEnabled:           r.analyticsEnabledOptionForThread(threadID),
		Extra:                      extraMetadata,
		ResponsesAPIMetadata:       cfg.ResponsesAPIMetadata(),
		StartedAtMS:                active.StartedAtMS,
		Workspaces:                 active.gitWorkspaces(),
		UseResponsesLite:           r.modelUsesResponsesLite(modelID),
	})
}

// turnStepSettingsProvider reports the settings that issue each sampling step of
// a running turn (Rust session::step_settings::ResolvedStepSettings): a mid-turn
// turn/settings/update is written to the active turn, so the next step's model,
// reasoning effort, and request metadata describe the new settings instead of
// the turn's initial ones.
func (r *RuntimeRouter) turnStepSettingsProvider(threadID string, turnID string) func() *turn.AgentStepSettings {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func() *turn.AgentStepSettings {
		if r == nil {
			return nil
		}
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil {
			return nil
		}
		if active.StepCapabilities != nil {
			active.StepCapabilities.refresh(r, threadID, active.Params)
		}
		settings := &turn.AgentStepSettings{}
		if active.RunConfig != nil {
			settings.Model = strings.TrimSpace(active.RunConfig.Model)
			settings.ReasoningEffort = strings.TrimSpace(active.RunConfig.ReasoningEffort)
			settings.ReasoningSummary = strings.TrimSpace(active.RunConfig.ReasoningSummary)
			settings.ServiceTier = strings.TrimSpace(active.RunConfig.ServiceTier)
			if !active.RunConfig.RequestCountry.IsOmitted() {
				country := active.RunConfig.RequestCountry
				settings.RequestCountry = &country
			}
			settings.ClientMetadata = stepTurnClientMetadata(active.RunConfig.ClientMetadata, r.modelInfoForRuntime(settings.Model), settings.Model, settings.ReasoningEffort)
		}
		if settings.Model == "" && active.Params != nil {
			settings.Model = strings.TrimSpace(active.Params.Model)
		}
		// Rust #45248: hooks report the issuing step's approval policy in the
		// hook permission-mode vocabulary.
		if cfg, err := r.effectiveConfigForTurn(active.Params); err == nil {
			settings.HookPermissionMode = hookPermissionMode(turnApprovalPolicyForTurn(cfg, active.Params))
		}
		if cfg, err := r.effectiveConfigForTurn(active.Params); err == nil && cfg != nil {
			if (active.Params != nil && active.Params.Summary != nil) ||
				stringConfigValue(cfg, "model_reasoning_summary") != "" {
				settings.ReasoningSummary = turnReasoningSummary(cfg, active.Params)
			}
			serviceTierSet := false
			if active.Params != nil &&
				(active.Params.ServiceTierForTurn != nil || active.Params.ServiceTierSet || active.Params.ServiceTier != nil) {
				serviceTierSet = true
			}
			rootTier := r.subagentRootServiceTier(threadID)
			if rootTier != "" || stringConfigValue(cfg, "service_tier") != "" || stringConfigValue(cfg, "serviceTier") != "" {
				serviceTierSet = true
			}
			if serviceTierSet {
				settings.ServiceTier = r.appServiceTierForTurn(cfg, active.Params, settings.Model)
			}
			if rootTier != "" {
				info := r.modelInfoForRuntimeWithConfig(settings.Model, cfg)
				settings.ServiceTier = model.ServiceTierForConfiguredRequest(info, rootTier, cfg.FeatureSettings())
			}
		}
		return settings
	}
}

// turnStepInputItemsProvider rebuilds the model-owned world-state sections from
// the settings captured for each sampling step. The turn-start token-budget
// preferences stay fixed, while model-owned defaults, permissions, collaboration
// instructions, and multi-agent policy are resolved again against the step's
// model (Rust #41162, #44200).
func (r *RuntimeRouter) turnStepInputItemsProvider(threadID string, turnID string, runConfig *appTurnRunConfig) turn.StepInputItemsProvider {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if r == nil || runConfig == nil {
		return nil
	}
	return func(_ context.Context, _ int, modelID string, reasoningEffort string) ([]any, error) {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			return nil, nil
		}
		info := r.modelInfoForRuntimeWithConfig(modelID, runConfig.Config)
		items, err := r.modelWorldStateInputItems(threadID, runConfig.Config, info, runConfig.Instructions, runConfig.ProviderID, nil)
		if err != nil {
			return nil, err
		}
		if commandSessions, commandSessionsErr := r.commandSessionsWorldStateSection(threadID, turnID, runConfig.Config, runConfig.WriteStdinAvailable, time.Now().UTC(), false); commandSessionsErr != nil {
			return nil, commandSessionsErr
		} else if commandSessions.Item != nil {
			items = append(items, commandSessions.Item)
			if commandSessions.SessionItem.ID != "" {
				if appendErr := r.appendWorldStateStepItem(threadID, commandSessions.SessionItem); appendErr != nil {
					return nil, appendErr
				}
			}
		}

		budget := config.ResolveTokenBudgetConfig(
			runConfig.ConfiguredTokenBudget,
			runConfig.UseModelTokenBudgetDefaults,
			modelTokenBudgetDefaults(info),
			runConfig.TokenBudgetFeatureEnabled,
		)
		contextWindowAvailable := info != nil && (info.ContextWindow > 0 || info.MaxContextWindow > 0)
		guidance := ""
		if budget != nil && budget.Enabled && contextWindowAvailable &&
			modelTokenBudgetGuidanceAllowed(runConfig.UseModelTokenBudgetDefaults, runConfig.Config) {
			guidance = budget.GuidanceMessage
		}
		if item, guidanceErr := r.contextWindowGuidanceWorldStateInputItem(threadID, guidance != "", guidance); guidanceErr != nil {
			return nil, guidanceErr
		} else if item != nil {
			items = append(items, item)
		}
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		var params *turn.TurnStartParams
		if active != nil {
			params = active.Params
		}
		// Rust #44200 builds the approval and collaboration sections from the
		// step's captured settings, so a mid-turn model switch refreshes the
		// model-owned approval prompts and collaboration instructions instead of
		// keeping the turn's initial model context.
		if params != nil {
			if permissionItems, permissionsErr := r.permissionsWorldStateInputItems(threadID, params, info, runConfig.Config); permissionsErr != nil {
				return nil, permissionsErr
			} else if len(permissionItems) > 0 {
				items = append(items, permissionItems...)
				for _, persisted := range permissionsWorldStateSessionItemsForTurn(turnID, permissionItems, time.Now().UTC()) {
					if appendErr := r.appendWorldStateStepItem(threadID, persisted); appendErr != nil {
						return nil, appendErr
					}
				}
			}
			if item, collaborationErr := r.collaborationModeWorldStateInputItem(threadID, params, info, runConfig.Config); collaborationErr != nil {
				return nil, collaborationErr
			} else if item != nil {
				items = append(items, item)
				if persisted, ok := collaborationModeWorldStateSessionItemForTurn(turnID, item, time.Now().UTC()); ok {
					if appendErr := r.appendWorldStateStepItem(threadID, persisted); appendErr != nil {
						return nil, appendErr
					}
				}
			}
		}
		if item, persistentErr := r.persistentModeWorldStateInputItem(
			threadID,
			params,
			turnID,
			reasoningEffort,
			info,
			runConfig.Config,
		); persistentErr != nil {
			return nil, persistentErr
		} else if item != nil {
			items = append(items, item)
		}
		// Rust #44200 resolves the multi-agent policy from the step's captured
		// model catalog and effective reasoning effort. Without a live turn the
		// step has no stored settings to diff against, so the sections stay put.
		if params != nil {
			if item, hintErr := r.multiAgentUsageHintInputItemForModel(threadID, runConfig.Config, info); hintErr != nil {
				return nil, hintErr
			} else if item != nil {
				items = append(items, item)
			}
			if item, modeErr := r.multiAgentModeInputItemForModel(threadID, runConfig.Config, params, info); modeErr != nil {
				return nil, modeErr
			} else if item != nil {
				items = append(items, item)
			}
		}
		if item, realtimeErr := r.realtimeWorldStateInputItem(threadID, runConfig.Config); realtimeErr != nil {
			return nil, realtimeErr
		} else if item != nil {
			items = append(items, item)
			if persisted, ok := realtimeWorldStateSessionItemForTurn(turnID, item, time.Now().UTC()); ok {
				if _, appendErr := r.runtimeAppendItem(session.ThreadID(threadID), persisted); appendErr != nil {
					return nil, appendErr
				}
			}
		}
		return items, nil
	}
}

// currentTurnModel returns the model slug selected for the named running turn's
// next step, independent of settings staged for future turns. It returns "" when
// the turn id does not match or the turn is no longer running (Rust
// CodexThread::current_turn_model, #50128).
func (r *RuntimeRouter) currentTurnModel(threadID string, expectedTurnID string) string {
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(expectedTurnID))
	if active == nil {
		return ""
	}
	if active.RunConfig != nil {
		if model := strings.TrimSpace(active.RunConfig.Model); model != "" {
			return model
		}
	}
	if active.Params != nil {
		return strings.TrimSpace(active.Params.Model)
	}
	return ""
}

// stepTurnClientMetadata refreshes the captured model, reasoning effort and
// model-owned node-REPL flags inside a turn's request metadata document while
// preserving every other entry (Rust ExecutionMetadata::apply_to writes them
// into the metadata extra, and #44242 makes the flags follow the step model).
func stepTurnClientMetadata(metadata map[string]string, info *model.ModelInfo, modelID string, reasoningEffort string) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	raw := strings.TrimSpace(metadata[codexapi.ClientCodexTurnMetadataHeader])
	if raw == "" {
		return nil
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil || len(document) == 0 {
		return nil
	}
	if trimmed := strings.TrimSpace(modelID); trimmed != "" {
		document[codexapi.ModelKey] = trimmed
	}
	if trimmed := strings.TrimSpace(reasoningEffort); trimmed != "" {
		document[codexapi.ReasoningEffortKey] = trimmed
	} else {
		delete(document, codexapi.ReasoningEffortKey)
	}
	if info != nil {
		document[codexapi.NodeReplAutoReviewRequiredKey] = info.NodeReplAutoReviewRequired
		document[codexapi.NodeReplDisabledKey] = info.NodeReplDisabled
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil
	}
	out := cloneStringMap(metadata)
	out[codexapi.ClientCodexTurnMetadataHeader] = string(encoded)
	return out
}

// responsesPromptCacheKey mirrors Rust ModelClient::prompt_cache_key plus the
// ephemeral-fork cache-affinity rule (#44862): an ephemeral root fork reuses its
// parent's session id as the Responses cache key so ChatGPT routes it to the
// parent's cache, while the fork keeps its own session/thread identity.
func (r *RuntimeRouter) responsesPromptCacheKey(threadID string, lineage responsesMetadataLineage, ephemeral bool) string {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return threadID
	}
	// Rust #39994: an internal session scopes its cache key to the source and
	// parent thread instead of its own thread id.
	if r.internalSessionThreadRegistered(threadID) {
		if record := r.runtimeRecordForThread(threadID); record != nil {
			if parentThreadID := strings.TrimSpace(string(record.ParentThreadID)); parentThreadID != "" {
				if source, ok := session.InternalSessionSourceWire(record.Metadata.Source); ok {
					return source + ":" + parentThreadID
				}
			}
		}
	}
	if !ephemeral {
		return threadID
	}
	parentThreadID := strings.TrimSpace(lineage.ForkedFromThreadID)
	if parentThreadID == "" {
		return threadID
	}
	if record := r.runtimeRecordForThread(threadID); record != nil &&
		runtimeSessionSourceIsSubagent(strings.TrimSpace(record.Metadata.Source)) {
		return threadID
	}
	parent := r.runtimeRecordForThread(parentThreadID)
	if parent == nil {
		return threadID
	}
	if sessionID := strings.TrimSpace(parent.SessionID); sessionID != "" {
		return sessionID
	}
	return threadID
}

// runtimeRecordForThread resolves an ephemeral (in-memory) thread first, then a
// persisted record.
func (r *RuntimeRouter) runtimeRecordForThread(threadID string) *session.Record {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return nil
	}
	if record, ok := r.ephemeralThreadRecord(session.ThreadID(threadID), false); ok {
		return record
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil {
		return nil
	}
	return record
}

func (r *RuntimeRouter) responsesMetadataLineage(threadID string) responsesMetadataLineage {
	threadID = strings.TrimSpace(threadID)
	lineage := responsesMetadataLineage{SessionID: threadID}
	if r == nil || threadID == "" {
		return lineage
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return lineage
	}
	if sessionID := strings.TrimSpace(record.SessionID); sessionID != "" {
		lineage.SessionID = sessionID
	}
	lineage.ThreadSource = strings.TrimSpace(record.Metadata.ThreadSource)
	source := strings.TrimSpace(record.Metadata.Source)
	lineage.SubagentHeader, lineage.SubagentKind = codexapi.ClientSubagentMetadataFromSource(source)
	if runtimeSessionSourceIsSubagent(source) || lineage.SubagentHeader != "" || lineage.SubagentKind != "" {
		lineage.ParentThreadID = firstNonEmpty(strings.TrimSpace(string(record.ParentThreadID)), runtimeParentThreadIDFromSessionSource(source))
		if lineage.ParentThreadID == "" {
			lineage.ForkedFromThreadID = strings.TrimSpace(string(record.ForkedFromID))
			lineage.ForkedFromOrdinalExclusive = forkedFromOrdinalExclusiveForRecord(record)
		}
		return lineage
	}
	lineage.ForkedFromThreadID = strings.TrimSpace(string(record.ForkedFromID))
	lineage.ForkedFromOrdinalExclusive = forkedFromOrdinalExclusiveForRecord(record)
	return lineage
}

func forkedFromOrdinalExclusiveForRecord(record *session.Record) *uint64 {
	if record == nil || record.ForkedFromID == "" || record.HistoryBase == nil {
		return nil
	}
	if record.HistoryBase.ThreadID != record.ForkedFromID {
		// A revert may carry another ancestor's physical history base. Without a
		// separately persisted logical cutoff, omit the ambiguous legacy value.
		return nil
	}
	ordinal := record.HistoryBase.EndOrdinalExclusive
	return &ordinal
}

func (r *RuntimeRouter) threadHistoryInitialization(threadID string) string {
	if r == nil {
		return ""
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ""
	}
	// Loaded ephemeral threads only carry their initialization in the in-memory
	// record; never let the Router map-miss fallback read the thread store
	// (Rust #65767/#65770).
	if record, ok := r.ephemeralThreadRecord(session.ThreadID(threadID), false); ok {
		return string(session.HistoryInitializationFromExtra(record.Metadata.Extra))
	}
	if r.services.ThreadRouter != nil {
		if initialization := r.services.ThreadRouter.historyInitializationForThread(session.ThreadID(threadID)); initialization != "" {
			return string(initialization)
		}
	}
	if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
		return string(session.HistoryInitializationFromExtra(record.Metadata.Extra))
	}
	return ""
}

func effectiveRootTurnID(rootTurnID string, turnID string, parentTurnID string, subagentHeader string) string {
	root := strings.TrimSpace(rootTurnID)
	if root != "" {
		return root
	}
	if strings.TrimSpace(subagentHeader) != "" {
		if parent := strings.TrimSpace(parentTurnID); parent != "" {
			return parent
		}
		return ""
	}
	return strings.TrimSpace(turnID)
}

func runtimeSessionSourceIsSubagent(source string) bool {
	normalized := strings.ToLower(strings.TrimSpace(source))
	return strings.HasPrefix(normalized, "subagent:") ||
		strings.HasPrefix(normalized, "subagent_") ||
		strings.HasPrefix(normalized, "subagent-")
}

func runtimeParentThreadIDFromSessionSource(source string) string {
	normalized := strings.ToLower(strings.TrimSpace(source))
	for _, prefix := range []string{"subagent_thread_spawn_", "subagent-thread-spawn-"} {
		if !strings.HasPrefix(normalized, prefix) {
			continue
		}
		rest := strings.TrimSpace(source[len(prefix):])
		if rest == "" {
			return ""
		}
		if idx := strings.LastIndex(rest, "_d"); idx > 0 {
			return rest[:idx]
		}
		if idx := strings.LastIndex(rest, "-d"); idx > 0 {
			return rest[:idx]
		}
		return rest
	}
	return ""
}

func (r *RuntimeRouter) activeRuntimeTurnStateSnapshot(threadID string, turnID string) *activeRuntimeTurn {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		return nil
	}
	return active
}

// maxRetainedTurnClientMetadata bounds the per-turn client-metadata documents a
// router keeps for spawn attribution. A stale entry is dropped so the map cannot
// grow with the turn count.
const maxRetainedTurnClientMetadata = 256

// recordTurnClientMetadata stores one turn's Responses client-metadata document
// so a spawn can attribute its child to the turn that requested it even after
// the parent advanced to a newer turn (Rust #62072 reads the invoking turn's
// live TurnMetadataState, which Go cannot reach once the turn leaves the slot).
func (r *RuntimeRouter) recordTurnClientMetadata(turnID string, document map[string]string) {
	if r == nil {
		return
	}
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return
	}
	r.turnClientMetadataMu.Lock()
	defer r.turnClientMetadataMu.Unlock()
	if r.turnClientMetadataDocs == nil {
		r.turnClientMetadataDocs = map[string]map[string]string{}
	}
	if _, exists := r.turnClientMetadataDocs[turnID]; !exists && len(r.turnClientMetadataDocs) >= maxRetainedTurnClientMetadata {
		for key := range r.turnClientMetadataDocs {
			delete(r.turnClientMetadataDocs, key)
			break
		}
	}
	r.turnClientMetadataDocs[turnID] = cloneStringMap(document)
}

// retainedTurnClientMetadata reports the stored document for one turn.
func (r *RuntimeRouter) retainedTurnClientMetadata(turnID string) map[string]string {
	if r == nil {
		return nil
	}
	r.turnClientMetadataMu.Lock()
	defer r.turnClientMetadataMu.Unlock()
	return cloneStringMap(r.turnClientMetadataDocs[strings.TrimSpace(turnID)])
}

// turnClientMetadataForChild snapshots the client attribution a child spawn
// inherits from the turn that requested it (Rust #62072). An empty turn ID means
// the parent thread's live turn. Parent review and routing intent is dropped by
// turn.ClientMetadataForChild.
func (r *RuntimeRouter) turnClientMetadataForChild(threadID string, turnID string) map[string]string {
	if r == nil || r.threads == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	turnID = strings.TrimSpace(turnID)
	if turnID != "" {
		if document := r.retainedTurnClientMetadata(turnID); len(document) > 0 {
			return turn.ClientMetadataForChild(document)
		}
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil {
		return nil
	}
	if turnID != "" && active.TurnID != turnID {
		return nil
	}
	return turn.ClientMetadataForChild(active.turnClientMetadataDocument())
}

// turnClientMetadataDocument reports the turn's own Responses client-metadata
// document: the steered map once a steer updated it, otherwise what the
// turn-start request asked for (Rust #62072).
func (a *activeRuntimeTurn) turnClientMetadataDocument() map[string]string {
	if a == nil {
		return nil
	}
	if len(a.TurnClientMetadata) > 0 {
		return a.TurnClientMetadata
	}
	return startedTurnClientMetadata(a.Params)
}

// startedTurnClientMetadata applies a turn-start request's client-metadata
// replacement and patch, mirroring Rust's turn-start seam without a live store.
func startedTurnClientMetadata(params *turn.TurnStartParams) map[string]string {
	if params == nil {
		return nil
	}
	return turn.ApplyStartResponsesAPIClientMetadataUpdate(nil, turn.ResponsesAPIClientMetadataUpdate{
		Replacement:    params.ResponsesAPIMetadata,
		HasReplacement: params.ResponsesAPIMetadata != nil,
		Patch:          params.ResponsesAPIMetadataPatch,
	})
}

// currentTurnEnvironmentSelections returns the running turn's current
// environment selections, including entries that are still starting or failed.
// It returns nil when the requested turn is no longer active (Rust #47970).
func (r *RuntimeRouter) currentTurnEnvironmentSelections(threadID string, expectedTurnID string) []map[string]any {
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(expectedTurnID))
	if active == nil || active.Params == nil {
		return nil
	}
	return cloneMapSlice(active.Params.Environments)
}

func (r *RuntimeRouter) historyInputItemsForTurn(threadID string) ([]any, string) {
	return r.historyInputItemsForTurnWithPolicy(threadID, nil)
}

func (r *RuntimeRouter) historyInputItemsForTurnWithPolicy(threadID string, policy *utils.TruncationPolicy) ([]any, string) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || strings.TrimSpace(threadID) == "" {
		return nil, ""
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, ""
	}
	previousResponseID := firstNonEmpty(record.Metadata.LastResponseID, record.Metadata.PreviousResponseID)
	items := session.InputItemsFromRecord(record, &session.HistoryBuildOptions{
		IncludeToolOutputs: true,
		CWD:                strings.TrimSpace(record.Metadata.CWD),
		TruncationPolicy:   policy,
	})
	// Rust #59234/#59268: omit confirmed rejected recordings from the request and
	// keep measured durations for the audio that remains.
	items = r.projectRejectedAudioForThread(threadID, items)
	r.resolveAudioDurations(threadID, items)
	return items, previousResponseID
}

func appModelTruncationPolicy(info *model.ModelInfo) *utils.TruncationPolicy {
	if info == nil || info.TruncationPolicy.Limit <= 0 {
		return nil
	}
	return &utils.TruncationPolicy{
		Mode:  utils.PolicyMode(info.TruncationPolicy.Mode),
		Limit: int(info.TruncationPolicy.Limit),
	}
}

// responsesLiteWindowDeclarationItemsForTurn resolves the responses-lite tool
// declaration prefix for the thread's current context window and freezes the
// decision on the thread record, mirroring Rust #51480
// (`Session::current_window_uses_incremental_tools` + `has_tool_declarations`).
//
// A context window records its `additional_tools` catalog and base-instruction
// developer message once, at window start, and every later request of that
// window replays the recorded items unchanged, so changing the incremental-tools
// setting on resume never moves declarations inside a live window. A window
// replacement - a compaction or a context reset advances the window number -
// re-derives the declarations from the current settings. Legacy windows and
// non-lite models return nil: they keep rebuilding their prefix for every
// request, exactly the shape responses-lite used before #51480.
func (r *RuntimeRouter) responsesLiteWindowDeclarationItemsForTurn(threadID string, historyItems []any, useResponsesLite bool, incrementalToolsEnabled bool, tools []any, instructions string) []any {
	if r == nil || !useResponsesLite || strings.TrimSpace(threadID) == "" {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	windowNumber := r.windowNumberForThread(threadID)
	mode, stored, changed := model.ResolveToolDeclarationWindow(extra, historyItems, windowNumber, useResponsesLite, incrementalToolsEnabled)
	items := stored
	if changed && mode == model.ToolDeclarationIncremental {
		items = model.ResponsesLiteDeclarationItems(tools, instructions, threadID)
	}
	if !changed {
		return items
	}
	if extra == nil {
		extra = map[string]any{}
	}
	extra[model.ToolDeclarationWindowNumberKey] = windowNumber
	extra[model.ToolDeclarationModeKey] = string(mode)
	extra[model.ToolDeclarationItemsKey] = items
	record.Metadata.Extra = extra
	if saveErr := r.runtimeSaveThreadRecord(record); saveErr != nil {
		// Without the frozen decision a later request would re-derive the
		// declarations mid-window; fall back to the legacy rebuild shape.
		return nil
	}
	return items
}

func modelInputTextMessage(role string, text string) map[string]any {
	role = strings.TrimSpace(role)
	if role == "" {
		role = contextfrag.RoleUser
	}
	return map[string]any{
		"type": "message",
		"role": role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": strings.TrimSpace(text),
		}},
	}
}

func (r *RuntimeRouter) instructionsAndInputItemsWithAdditionalContext(threadID string, instructions string, values map[string]turn.AdditionalContextEntry, cfg *config.Config) (string, []any, []additionalContextToolOutput) {
	developer, inputItems, persisted := r.mergeAdditionalContext(threadID, values, additionalContextToolOutputsEnabled(cfg))
	if len(developer) > 0 {
		sections := append(developer, strings.TrimSpace(instructions))
		instructions = strings.Join(nonEmpty(sections), "\n\n")
	}
	return strings.TrimSpace(instructions), inputItems, persisted
}

func (r *RuntimeRouter) recommendedPluginInputItems(threadID string, cfg *config.Config, modelInfo *model.ModelInfo) []any {
	candidates := pluginInstallRecommendationCandidates(r.pluginInstallCandidatesForTurn(threadID, cfg))
	if len(candidates) == 0 {
		return nil
	}
	plugins := make([]contextfrag.RecommendedPlugin, 0, len(candidates))
	for _, candidate := range candidates {
		plugins = append(plugins, contextfrag.RecommendedPlugin{ID: candidate.ID, Name: candidate.Name})
	}
	_, _, recommendationsIntro := pluginGuidanceForModel(modelInfo)
	rendered := contextfrag.Render(contextfrag.NewRecommendedPluginsInstructionsWithIntro(plugins, recommendationsIntro))
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil
	}
	// Rust #47349: recommendations carry the developer role (legacy rollouts
	// keep user-role matching in eventmap for compatibility).
	if item := buildRenderedMessage(rendered); item != nil {
		return []any{item}
	}
	return nil
}

func (r *RuntimeRouter) explicitAppInputItems(threadID string, params *turn.TurnStartParams, cfg *config.Config) []any {
	mentioned := plugin.CollectExplicitAppIDs(pluginUserInputFromTurn(params))
	if len(mentioned) == 0 {
		return nil
	}
	appsByID := r.appsForExplicitMentions(threadID, cfg)
	items := make([]any, 0, len(mentioned))
	for _, id := range sortedBoolKeys(mentioned) {
		app, ok := appsByID[id]
		if !ok {
			installURL := apps.ConnectorInstallURL(id, id)
			app = apps.AppEntry{ID: id, Name: id, InstallURL: &installURL}
		}
		rendered := contextfrag.Render(contextfrag.NewAppInstructions(appInstructionsData(&app)))
		if item := buildRenderedMessage(rendered); item != nil {
			items = append(items, item)
		}
	}
	return items
}

func (r *RuntimeRouter) appsForExplicitMentions(threadID string, cfg *config.Config) map[string]apps.AppEntry {
	out := map[string]apps.AppEntry{}
	if r == nil {
		return out
	}
	service := r.requireApps()
	if r.services.Plugins != nil {
		service.SetPluginConnectors(appPluginConnectorsFromCapabilities(r.pluginCapabilitiesForThread(threadID)))
	}
	var configValues map[string]any
	if cfg != nil {
		configValues = cfg.Values
		service.SetConfigValues(configValues)
	} else if r.services.Config != nil {
		read, err := r.services.Config.Read(&config.ConfigReadParams{})
		if err == nil && read != nil {
			configValues = read.Config
			service.SetConfigValues(read.Config)
		}
	}
	r.configureAppDirectoryProvider(service, configValues)
	r.configureAppAccessibleProvider(service)
	response, err := service.List(&apps.AppListParams{ThreadID: stringPtrIfNotEmpty(threadID)})
	if err != nil || response == nil {
		return out
	}
	for _, app := range response.Data {
		id := strings.TrimSpace(app.ID)
		if id == "" {
			continue
		}
		out[id] = app
	}
	return out
}

func appInstructionsData(app *apps.AppEntry) contextfrag.AppInstructionsData {
	if app == nil {
		return contextfrag.AppInstructionsData{}
	}
	description := ""
	if app.Description != nil {
		description = *app.Description
	}
	installURL := ""
	if app.InstallURL != nil {
		installURL = *app.InstallURL
	}
	return contextfrag.AppInstructionsData{
		ID:                 app.ID,
		Name:               app.Name,
		Description:        description,
		InstallURL:         installURL,
		IsAccessible:       app.IsAccessible,
		IsEnabled:          appEnabledForRuntime(app),
		PluginDisplayNames: append([]string(nil), app.PluginDisplayNames...),
	}
}

func appEnabledForRuntime(app *apps.AppEntry) bool {
	if app == nil {
		return false
	}
	if app.EnabledExplicit {
		return app.IsEnabled
	}
	if app.IsEnabled || !app.Enabled {
		return app.IsEnabled
	}
	return app.Enabled
}

func (r *RuntimeRouter) pluginInstallCandidatesForTurn(threadID string, cfg *config.Config) []plugin.DiscoverableInfo {
	return r.pluginInstallCandidatesForTurnContext(threadID, context.Background(), cfg)
}

func (r *RuntimeRouter) pluginInstallCandidatesForTurnContext(threadID string, ctx context.Context, cfg *config.Config) []plugin.DiscoverableInfo {
	if r == nil || r.services.Plugins == nil {
		return nil
	}
	// Rust #62326 opens an info-level `plugins.recommendations.load` span around
	// the recommendation work of initial context setup.
	if loadCtx, span := startRecommendationsLoadSpan(r.requestTracer(), ctx); span != nil {
		defer span.End()
		ctx = loadCtx
	}
	r.configureSuggestedPluginProviderForTurn(cfg)
	return plugin.ListDiscoverablePlugins(r.services.Plugins.DiscoverableInstallCandidatesContext(ctx), r.pluginDiscoverableConfigForTurn(threadID, cfg))
}

// startRecommendationsLoadSpan opens the recommendation load span and returns a
// context carrying it, so the two remote reads nest under it. A router without
// a tracing provider keeps the caller's context (Rust #62326).
func startRecommendationsLoadSpan(tracer *telemetry.Tracer, ctx context.Context) (context.Context, *telemetry.Span) {
	if tracer == nil {
		return ctx, nil
	}
	span := tracer.StartSpan(plugin.RecommendationsLoadSpanName, nil)
	if span == nil {
		return ctx, nil
	}
	return telemetry.WithSpan(ctx, span), span
}

func pluginInstallRecommendationCandidates(candidates []plugin.DiscoverableInfo) []plugin.DiscoverableInfo {
	out := make([]plugin.DiscoverableInfo, 0, len(candidates))
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate.ToolType) == "connector" {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

func (r *RuntimeRouter) pluginDiscoverableConfigForTurn(threadID string, cfg *config.Config) *plugin.DiscoverableConfig {
	if r == nil {
		return nil
	}
	out := &plugin.DiscoverableConfig{}
	values := map[string]any{}
	if cfg != nil && cfg.Values != nil {
		values = cfg.Values
	} else if r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil && read.Config != nil {
			values = read.Config
		}
	}
	for _, item := range disabledToolSuggestEntries(values) {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := entry["id"].(string)
		id = strings.TrimSpace(id)
		if id != "" {
			out.DisabledPluginIDs = append(out.DisabledPluginIDs, id)
		}
	}
	// Rust #44655: a plugin the thread disabled is not a recommendation
	// candidate either.
	out.DisabledPluginIDs = append(out.DisabledPluginIDs, r.threadDisabledPluginIDs(threadID)...)
	if r.services.Apps != nil {
		for id, app := range r.appsForExplicitMentions("", &config.Config{Values: values}) {
			if app.IsAccessible && strings.TrimSpace(id) != "" {
				out.LoadedAppConnectorIDs = append(out.LoadedAppConnectorIDs, id)
			}
		}
	}
	if len(out.ConfiguredPluginIDs) == 0 && len(out.DisabledPluginIDs) == 0 && len(out.LoadedAppConnectorIDs) == 0 {
		return nil
	}
	sort.Strings(out.DisabledPluginIDs)
	sort.Strings(out.LoadedAppConnectorIDs)
	return out
}

func (r *RuntimeRouter) configureSuggestedPluginProviderForTurn(cfg *config.Config) {
	if r == nil || r.services.Plugins == nil {
		return
	}
	if cfg == nil && r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			cfg = config.NewConfigFromRead(read)
		}
	}
	if !suggestedPluginsEnabledForConfig(cfg) || r.services.Config == nil {
		r.services.Plugins.SetSuggestedPluginProviderWithKey(nil, "")
		return
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil || resolved == nil || !r.services.Plugins.MarketplaceSources(features.Enabled(cfg.FeatureSettings(), "remote_plugin"), (&resolved.Auth).Mode()).Remote {
		r.services.Plugins.SetSuggestedPluginProviderWithKey(nil, "")
		return
	}
	// Remote plugin discovery is available to every Codex-backend auth mode.
	// Token-backed modes (ChatGPT OAuth and external tokens) can fetch the
	// recommendation endpoint. Modes without an access token retain cached
	// catalog discovery without sending unauthenticated requests.
	accessToken := suggestedPluginAccessTokenFromAuth(&resolved.Auth)
	if accessToken == "" {
		r.services.Plugins.SetSuggestedPluginProviderWithKey(nil, "")
		return
	}
	var client plugin.HTTPDoer
	if r.services.HTTPClient != nil {
		client = r.services.HTTPClient
	}
	baseURL := cfg.ChatGPTBaseURL()
	accountID := suggestedPluginAccountIDFromAuth(&resolved.Auth)
	productSKU := strings.TrimSpace(stringFromMapAny(cfg.Values, "apps_mcp_product_sku", "appsMcpProductSku", "appsMCPProductSKU"))
	if productSKU == "" {
		productSKU = plugin.CODEXProductSKU
	}
	// Rust #49100/#47116: the provider shares the plugin service's lazily
	// created remote connection pool, while the configured product SKU stays
	// current and participates in the cached-configuration comparison.
	provider := r.services.Plugins.NewRemotePluginProviderWithProductSKU(baseURL, accessToken, accountID, productSKU, client)
	r.services.Plugins.SetSuggestedPluginProviderWithKey(provider, suggestedPluginProviderKey(baseURL, productSKU, accountID))
}

// suggestedPluginProviderKey scopes the cached recommendation catalog to the
// plugin service endpoint, product SKU and ChatGPT account (Rust #62610
// PluginServiceCacheKey: product SKU plus PluginServiceScope).
func suggestedPluginProviderKey(baseURL string, productSKU string, accountID string) string {
	productSKU = strings.TrimSpace(productSKU)
	if productSKU == "" {
		productSKU = plugin.CODEXProductSKU
	}
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "\x00" + productSKU + "\x00" + strings.TrimSpace(accountID)
}

func suggestedPluginAccessTokenFromAuth(snapshot *auth.AuthDotJSON) string {
	if snapshot == nil || snapshot.Tokens == nil {
		return ""
	}
	return stringFromAnyMap(snapshot.Tokens, "access_token")
}

func suggestedPluginAccountIDFromAuth(snapshot *auth.AuthDotJSON) string {
	if snapshot == nil || snapshot.Tokens == nil {
		return ""
	}
	return firstNonEmpty(
		stringFromAnyMap(snapshot.Tokens, "chatgpt_account_id"),
		stringFromAnyMap(snapshot.Tokens, "account_id"),
	)
}

func stringFromAnyMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

func suggestedPluginsEnabledForConfig(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return features.PluginRecommendationsEnabled(cfg.FeatureSettings())
}

func sortedBoolKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key, value := range values {
		key = strings.TrimSpace(key)
		if key != "" && value {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// effectiveConfigForTurn builds the configuration a turn registers with. The
// registration boundary stays closed while a Guardian policy refresh loads and
// publishes, and the published policy is applied before the turn starts so it
// never registers with policy a refresh has already superseded (Rust #62496).
func (r *RuntimeRouter) effectiveConfigForTurn(params *turn.TurnStartParams) (*config.Config, error) {
	release := func() {}
	if r != nil && r.threads != nil {
		release = r.threads.BeginGuardianPolicyRegistration()
	}
	cfg, err := r.loadEffectiveConfigForTurn(params)
	release()
	if err != nil {
		return nil, err
	}
	if r != nil && r.threads != nil {
		if err := r.threads.PrepareGuardianPolicyForStartup(cfg, r.guardianPolicyLoader()); err != nil {
			return nil, err
		}
	}
	// Rust #70013: isolated sessions opt out of inherited History/Notes tools
	// and automatic recent-note preloading.
	if params != nil && r != nil && r.threadIsIsolatedByID(params.ThreadID) {
		cfg.DisableHistoryNotes()
	}
	return normalizeSearchMCPConfig(cfg), nil
}

func (r *RuntimeRouter) loadEffectiveConfigForTurn(params *turn.TurnStartParams) (*config.Config, error) {
	cfg := &config.Config{Values: map[string]any{}}
	if r == nil || r.services.Config == nil {
		applyRuntimeConfigOverrides(cfg, turnConfigOverrides(params))
		if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
			return nil, err
		}
		r.updateAnalyticsThreadProductSKU(params.ThreadID, cfg)
		return normalizeSearchMCPConfig(cfg), nil
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		applyRuntimeConfigOverrides(cfg, turnConfigOverrides(params))
		if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
			return nil, err
		}
		return normalizeSearchMCPConfig(cfg), nil
	}
	loaded, err := config.LoadWithOptions(codexHome, &config.LoadOptions{CWD: turnCWD(params)})
	if err != nil {
		return nil, err
	}
	if loaded != nil {
		cfg = loaded
	}
	r.services.Config.ApplyFeatureEnablementDefaults(cfg)
	if cfg.Requirements == nil {
		if requirements := r.services.Config.Requirements(); requirements != nil {
			cfg.Requirements = requirements.Requirements
		}
	}
	applyRuntimeConfigOverrides(cfg, turnConfigOverrides(params))
	// Rust converts the request's `config` overrides through the typed config
	// layer, so a transport-mismatched `mcp_servers` entry fails turn/start.
	if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
		return nil, err
	}
	if err := cfg.ValidateWindowsMXCRequirement(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateModelProviderSelection(); err != nil {
		return nil, err
	}
	if cfg.Requirements != nil {
		providerID := firstNonEmpty(providerFromTurnStart(params), stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
		if err := cfg.Requirements.CheckModelProvider(providerID); err != nil {
			return nil, err
		}
	}
	r.updateAnalyticsThreadProductSKU(params.ThreadID, cfg)
	return normalizeSearchMCPConfig(cfg), nil
}

func turnConfigOverrides(params *turn.TurnStartParams) map[string]any {
	if params == nil {
		return nil
	}
	return params.Config
}

func applyRuntimeConfigOverrides(cfg *config.Config, overrides map[string]any) {
	if cfg == nil || len(overrides) == 0 {
		return
	}
	if cfg.Values == nil {
		cfg.Values = map[string]any{}
	}
	configOverrides := make([]config.Override, 0, len(overrides))
	for key, value := range overrides {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		configOverrides = append(configOverrides, config.Override{
			Path:  config.CanonicalizeKey(key),
			Value: value,
		})
	}
	cfg.ApplyOverrides(configOverrides)
}

// currentTimeReminderTurnState mirrors Rust's CurrentTimeReminderState
// (core/src/session/time_reminder.rs). It keeps delivery bookkeeping only and
// lives on the router for the thread's lifetime, like Rust's per-session state.
type currentTimeReminderTurnState struct {
	mu                              sync.Mutex
	hasLast                         bool
	lastTimeUTC                     time.Time
	lastWindowID                    string
	pendingUserOrToolOutputBoundary bool
}

// newCurrentTimeReminderTurnState returns the thread's shared reminder state.
// Unlike Rust's SessionState the state is not persisted: a fresh app-server
// starts with no delivered reminder, exactly like a resumed Rust session.
func (r *RuntimeRouter) newCurrentTimeReminderTurnState(threadID string) *currentTimeReminderTurnState {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return &currentTimeReminderTurnState{}
	}
	r.currentTimeReminderMu.Lock()
	defer r.currentTimeReminderMu.Unlock()
	if r.currentTimeReminderStates == nil {
		r.currentTimeReminderStates = map[string]*currentTimeReminderTurnState{}
	}
	state := r.currentTimeReminderStates[threadID]
	if state == nil {
		state = &currentTimeReminderTurnState{}
		r.currentTimeReminderStates[threadID] = state
	}
	return state
}

// noteCurrentTimeReminderRecordedItems marks a pending user or tool-output
// boundary when one of the recorded items closes a turn (Rust
// CurrentTimeReminderState::note_recorded_items). Agent mail participates
// because Rust records it through the same history path.
func (r *RuntimeRouter) noteCurrentTimeReminderRecordedItems(threadID string, items []session.Item) {
	if r == nil || len(items) == 0 {
		return
	}
	boundary := false
	for i := range items {
		if sessionItemIsUserOrToolOutputBoundary(&items[i]) {
			boundary = true
			break
		}
	}
	if !boundary {
		return
	}
	r.newCurrentTimeReminderTurnState(threadID).noteUserOrToolOutputBoundary()
}

// sessionItemIsUserOrToolOutputBoundary mirrors Rust is_user_turn_boundary plus
// the tool-output arm of note_recorded_items. Contextual user fragments
// (environment, skills, ...) and compaction summaries are not real user turns.
func sessionItemIsUserOrToolOutputBoundary(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch strings.TrimSpace(item.Type) {
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		return true
	case "agent_message":
		return true
	case "message", "user_message", "assistant_message":
	default:
		return false
	}
	role := strings.ToLower(strings.TrimSpace(item.Role))
	if role == "" && item.Type == "user_message" {
		role = "user"
	}
	switch role {
	case "user":
		content := sessionItemBoundaryContent(item)
		if eventmap.IsContextualUserMessageContent(content) {
			return false
		}
		for _, part := range content {
			if strings.HasPrefix(part.Text, compact.SummaryPrefix+"\n") {
				return false
			}
		}
		return len(content) > 0
	case "assistant":
		for _, part := range sessionItemBoundaryContent(item) {
			if part.Kind == eventmap.ContentInputText && part.Text == `<inter_agent trigger_turn="true"/>` {
				return true
			}
		}
	}
	return false
}

func sessionItemBoundaryContent(item *session.Item) []eventmap.ContentItem {
	if item == nil {
		return nil
	}
	if len(item.Content) > 0 {
		content := make([]eventmap.ContentItem, 0, len(item.Content))
		for _, part := range item.Content {
			content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: part.Text})
		}
		return content
	}
	text := strings.TrimSpace(firstNonEmpty(item.Text, stringValueFromMap(item.Data, "text")))
	if text == "" {
		return nil
	}
	return []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: text}}
}

func (s *currentTimeReminderTurnState) noteUserOrToolOutputBoundary() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingUserOrToolOutputBoundary = true
}

// takeReminderDue mirrors Rust take_reminder_due: a new context window always
// forces delivery, after_user_or_tool_output requires a boundary unless the
// window changed, and the boundary is consumed even when the interval
// suppresses the reminder.
func (s *currentTimeReminderTurnState) takeReminderDue(windowID string, now time.Time, intervalSeconds uint64, deliveryMode config.CurrentTimeReminderDeliveryMode) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	isNewWindow := s.lastWindowID != windowID
	followsUserOrToolOutput := s.pendingUserOrToolOutputBoundary
	s.pendingUserOrToolOutputBoundary = false
	if deliveryMode == config.CurrentTimeReminderAfterUserOrToolOutput && !isNewWindow && !followsUserOrToolOutput {
		return false
	}
	reminderIsDue := isNewWindow || intervalSeconds == 0 || !s.hasLast ||
		now.UTC().Sub(s.lastTimeUTC) >= time.Duration(intervalSeconds)*time.Second
	if reminderIsDue {
		s.hasLast = true
		s.lastTimeUTC = now.UTC()
		s.lastWindowID = windowID
	}
	return reminderIsDue
}

func (r *RuntimeRouter) currentTimeReminderInputItems(ctx context.Context, threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams, createdAt time.Time, state *currentTimeReminderTurnState) ([]any, []session.Item, error) {
	if cfg == nil {
		return nil, nil, nil
	}
	reminder := resolvedClockReminderConfig(cfg, params)
	if reminder == nil || !reminder.Enabled {
		return nil, nil, nil
	}
	now := runtimeRouterClockTime(r).UTC()
	location := "UTC"
	if reminder.ClockSource == config.CurrentTimeSourceExternal {
		current, emitNotice, err := r.readClockForContext(threadID, turnID, cfg)
		if err != nil {
			return nil, nil, err
		}
		if current == nil {
			// A handled nonfatal failure: record the notice once, then skip the
			// reminder for this read (Rust continues without a clock value).
			if !emitNotice {
				return nil, nil, nil
			}
			input, sessionItems := currentTimeUnavailableNotice(turnID, createdAt)
			return input, sessionItems, nil
		}
		now = *current
		location = "external"
	}
	windowID := r.contextWindowIDForThread(threadID)
	if !state.takeReminderDue(windowID, now, reminder.ReminderIntervalSeconds, reminder.DeliveryMode) {
		return nil, nil, nil
	}
	rendered := contextfrag.Render(&contextfrag.CurrentTimeReminder{Now: now, Location: location})
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil, nil, nil
	}
	sessionItem := currentTimeReminderSessionItem(turnID, rendered, now, location, createdAt)
	return []any{modelInputTextMessage(rendered.Role, rendered.Content)}, []session.Item{sessionItem}, nil
}

// clockFailureKey identifies one reported clock failure: Rust deduplicates
// within a turn and context window, because a compacted window may no longer
// contain the earlier notice (#46006).
type clockFailureKey struct {
	turnID   string
	windowID string
}

// readClockForContext mirrors Rust Session::read_clock_for_context (#46006).
//
// On success the recorded failure is cleared so a later outage reports again. On
// failure with `nonfatal_clock_read_errors` disabled the returned error is fatal;
// with it enabled the failure is deduplicated per turn and context window, and
// `emitNotice` reports whether the caller should record the
// CurrentTimeUnavailable fragment. A nil time with no error means the caller
// continues without a clock value.
func (r *RuntimeRouter) readClockForContext(threadID string, turnID string, cfg *config.Config) (current *time.Time, emitNotice bool, err error) {
	value, readErr := r.currentTimeForConfig(cfg, threadID)
	if readErr == nil {
		r.clearClockFailure(threadID)
		return &value, false, nil
	}
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "nonfatal_clock_read_errors") {
		return nil, false, fmt.Errorf("failed to read current time: %w", readErr)
	}
	slog.Error("failed to read current time; the clock provider may be stalled",
		"thread_id", strings.TrimSpace(threadID), "turn_id", strings.TrimSpace(turnID), "error", readErr)
	return nil, r.noteClockFailure(threadID, turnID), nil
}

// noteClockFailure records a nonfatal clock failure and reports whether it is
// new for the current turn and context window (Rust's `last_clock_failure`).
func (r *RuntimeRouter) noteClockFailure(threadID string, turnID string) bool {
	if r == nil {
		return true
	}
	windowID := r.contextWindowIDForThread(threadID)
	key := clockFailureKey{turnID: strings.TrimSpace(turnID), windowID: windowID}
	r.clockFailuresMu.Lock()
	defer r.clockFailuresMu.Unlock()
	if r.clockFailures == nil {
		r.clockFailures = map[string]clockFailureKey{}
	}
	if previous, ok := r.clockFailures[threadID]; ok && previous == key && key.turnID != "" {
		return false
	}
	r.clockFailures[threadID] = key
	return true
}

// clearClockFailure mirrors Rust #46006: a successful clock read clears the
// recorded failure so a subsequent outage produces a fresh notice.
func (r *RuntimeRouter) clearClockFailure(threadID string) {
	if r == nil {
		return
	}
	r.clockFailuresMu.Lock()
	defer r.clockFailuresMu.Unlock()
	delete(r.clockFailures, threadID)
}

// currentTimeUnavailableNotice renders the nonfatal clock failure fragment as a
// model input item plus the conversation item that records it.
func currentTimeUnavailableNotice(turnID string, createdAt time.Time) ([]any, []session.Item) {
	rendered := contextfrag.Render(&contextfrag.CurrentTimeUnavailable{})
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil, nil
	}
	sessionItem := currentTimeUnavailableSessionItem(turnID, rendered, createdAt)
	return []any{modelInputTextMessage(rendered.Role, rendered.Content)}, []session.Item{sessionItem}
}

func (r *RuntimeRouter) currentTimePostToolInputItems(threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams, state *currentTimeReminderTurnState, base turn.ToolPostExecutionInputItems, appendSessionItems func([]session.Item)) turn.ToolPostExecutionInputItems {
	if cfg == nil {
		return base
	}
	reminder := resolvedClockReminderConfig(cfg, params)
	if reminder == nil || !reminder.Enabled {
		return base
	}
	return func(ctx context.Context, invocation *tool.Invocation, output *tool.Output) []any {
		items := []any{}
		if base != nil {
			items = append(items, base(ctx, invocation, output)...)
		}
		createdAt := time.Now().UTC()
		if output != nil && !output.CompletedAt.IsZero() {
			createdAt = output.CompletedAt.UTC()
		}
		if output != nil {
			// The tool output itself is the user/tool-output boundary Rust notes
			// when it records the FunctionCallOutput item.
			state.noteUserOrToolOutputBoundary()
		}
		currentInputItems, currentSessionItems, err := r.currentTimeReminderInputItems(ctx, threadID, turnID, cfg, params, createdAt, state)
		if err != nil {
			return items
		}
		if len(currentSessionItems) > 0 && appendSessionItems != nil {
			appendSessionItems(currentSessionItems)
		}
		return append(items, currentInputItems...)
	}
}

func sessionItemIsCurrentTimeReminder(item *session.Item) bool {
	if item == nil {
		return false
	}
	if stringValueFromMap(item.Data, "kind") == "current_time_reminder" {
		return true
	}
	if stringValueFromMap(item.Metadata, "kind") == "current_time_reminder" {
		return true
	}
	return false
}

func stringValueFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	text, _ := values[key].(string)
	return strings.TrimSpace(text)
}

func currentTimeReminderSessionItem(turnID string, rendered *contextfrag.RenderedFragment, now time.Time, source string, createdAt time.Time) session.Item {
	text := ""
	role := contextfrag.RoleDeveloper
	if rendered != nil {
		text = strings.TrimSpace(rendered.Content)
		if strings.TrimSpace(rendered.Role) != "" {
			role = strings.TrimSpace(rendered.Role)
		}
	}
	if createdAt.IsZero() {
		createdAt = now
	}
	return session.Item{
		ID:        "current-time-" + safeIdentifier(turnID) + "-" + strconv.FormatInt(now.Unix(), 10),
		Type:      "message",
		Role:      role,
		Text:      text,
		CreatedAt: createdAt,
		Data: map[string]any{
			"kind":            "current_time_reminder",
			"current_time_at": now.Unix(),
			"source":          source,
		},
		Metadata: appTurnMetadata(turnID, map[string]any{
			"kind": "current_time_reminder",
		}),
	}
}

// currentTimeUnavailableSessionItem records the nonfatal clock failure notice
// as conversation history (Rust records the CurrentTimeUnavailable fragment).
func currentTimeUnavailableSessionItem(turnID string, rendered *contextfrag.RenderedFragment, createdAt time.Time) session.Item {
	text := ""
	role := contextfrag.RoleDeveloper
	if rendered != nil {
		text = strings.TrimSpace(rendered.Content)
		if strings.TrimSpace(rendered.Role) != "" {
			role = strings.TrimSpace(rendered.Role)
		}
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	return session.Item{
		ID:        "current-time-unavailable-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      role,
		Text:      text,
		CreatedAt: createdAt,
		Data: map[string]any{
			"kind":   "current_time_unavailable",
			"source": "external",
		},
		Metadata: appTurnMetadata(turnID, map[string]any{
			"kind": "current_time_unavailable",
		}),
	}
}

func (r *RuntimeRouter) instructionsWithPluginContext(threadID string, cfg *config.Config, params *turn.TurnStartParams, instructions string) string {
	return r.instructionsWithPluginContextForTurn(threadID, "", cfg, params, instructions)
}

func (r *RuntimeRouter) instructionsWithPluginContextForTurn(threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams, instructions string) string {
	if r == nil || r.services.Plugins == nil {
		return strings.TrimSpace(instructions)
	}
	capabilities := r.pluginCapabilitiesForThread(threadID)
	if len(capabilities) == 0 {
		return strings.TrimSpace(instructions)
	}
	sections := []string{}
	// Generic plugin usage guidance is a world-state section (Rust #58894), so
	// it is not repeated in the base instructions. Explicit mentions still get
	// per-turn injections below.
	modelInfo := r.modelInfoForRuntimeWithConfig(params.Model, cfg)
	mentioned := plugin.CollectExplicitPluginMentions(pluginUserInputFromTurn(params), capabilities)
	if len(mentioned) > 0 {
		servers, plugins := r.turnMCPRequirementsForContext(threadID, turnID, cfg, params)
		mcpTools, _ := r.mcpRuntimeInputsForServiceWithRequirements(threadID, cfg, r.mcpServiceForThread(threadID, cfg), servers, plugins)
		appsByID := r.appsForExplicitMentions(threadID, cfg)
		for _, text := range plugin.BuildPluginInjectionsWithMessages(
			mentioned,
			pluginToolInfosForRuntime(mcpTools, capabilities),
			pluginAppInfosForRuntime(appsByID),
			features.Enabled(cfg.FeatureSettings(), "simplified_selection_hints"),
			selectedPluginMessagesForModel(modelInfo),
		) {
			rendered := contextfrag.Render(contextfrag.NewPluginInstructions(text))
			if rendered != nil && strings.TrimSpace(rendered.Content) != "" {
				sections = append(sections, rendered.Content)
			}
		}
	}
	sections = append(sections, strings.TrimSpace(instructions))
	return strings.Join(nonEmpty(sections), "\n\n")
}

func pluginToolInfosForRuntime(tools []mcp.RuntimeToolInfo, capabilities []plugin.CapabilitySummary) []plugin.ToolInfo {
	if len(tools) == 0 {
		return nil
	}
	pluginNamesByServer := map[string][]string{}
	for i := range capabilities {
		displayName := firstNonEmpty(capabilities[i].DisplayName, capabilities[i].Name, capabilities[i].ConfigName, capabilities[i].RemotePluginID)
		if strings.TrimSpace(displayName) == "" {
			continue
		}
		for _, serverName := range capabilities[i].MCPServers {
			serverName = strings.TrimSpace(serverName)
			if serverName == "" {
				continue
			}
			pluginNamesByServer[serverName] = mergeRuntimePluginDisplayNames(pluginNamesByServer[serverName], []string{displayName})
		}
	}
	out := make([]plugin.ToolInfo, 0, len(tools))
	for i := range tools {
		serverName := strings.TrimSpace(tools[i].ServerName)
		if serverName == "" {
			continue
		}
		out = append(out, plugin.ToolInfo{
			ServerName:         serverName,
			PluginDisplayNames: mergeRuntimePluginDisplayNames(tools[i].PluginDisplayNames, pluginNamesByServer[serverName]),
		})
	}
	return out
}

func pluginAppInfosForRuntime(appsByID map[string]apps.AppEntry) []plugin.AppInfo {
	if len(appsByID) == 0 {
		return nil
	}
	ids := make([]string, 0, len(appsByID))
	for id := range appsByID {
		id = strings.TrimSpace(id)
		if id != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]plugin.AppInfo, 0, len(ids))
	for _, id := range ids {
		app := appsByID[id]
		out = append(out, plugin.AppInfo{
			ID:                 id,
			DisplayName:        firstNonEmpty(strings.TrimSpace(app.Name), id),
			Enabled:            appEnabledForRuntime(&app),
			PluginDisplayNames: append([]string(nil), app.PluginDisplayNames...),
		})
	}
	return out
}

func (r *RuntimeRouter) instructionsWithSkillsContext(threadID string, cfg *config.Config, params *turn.TurnStartParams, instructions string) (string, []any, turn.ToolPostExecutionInputItems, error) {
	return r.instructionsWithSkillsContextForTurn(context.Background(), threadID, "", cfg, params, instructions)
}

func (r *RuntimeRouter) instructionsWithSkillsContextForTurn(ctx context.Context, threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams, instructions string) (string, []any, turn.ToolPostExecutionInputItems, error) {
	if r == nil || r.services.Skills == nil {
		return strings.TrimSpace(instructions), nil, nil, nil
	}
	// Rust #49584 (core/src/session/turn_context.rs): Guardian does not consume
	// skills (guardian::is_basic_session_source), so a Guardian turn builds no
	// host skill catalog and contributes no skill input items.
	if guardianTurnStart(params) {
		return strings.TrimSpace(instructions), nil, nil, nil
	}
	listParams := &SkillsListParams{}
	if params != nil {
		sessionConfig := &config.Config{Values: map[string]any{}}
		applyRuntimeConfigOverrides(sessionConfig, turnConfigOverrides(params))
		listParams.Config = skillConfigEntriesFromValues(sessionConfig.Values)
	}
	if cwd := turnCWD(params); cwd != "" {
		listParams.CWDs = []string{cwd}
	}
	// Rust #59279: repository roots read through the turn's captured
	// filesystem permissions.
	listParams.FileSystem = r.skillFileSystemForTurn(cfg, params)
	// Rust #40631: skip_host_skill_discovery bypasses host and plugin skill
	// discovery for turn setup. Go has no skill-invocation contributor registry,
	// so no extension requires host-owned skills and the feature flag alone
	// decides. Executor, orchestrator, and custom catalogs stay available.
	skipHostSkillDiscovery := cfg != nil &&
		features.Enabled(cfg.FeatureSettings(), "skip_host_skill_discovery") &&
		!requiresHostSkillDiscovery(r.services.SkillInvocationContributors)
	var skillEntries []SkillsListEntry
	systemRoot := ""
	systemRootTimedOut := false
	var configEntries []ConfigEntry
	if !skipHostSkillDiscovery {
		response, err := r.services.Skills.List(listParams)
		if err != nil {
			return "", nil, nil, err
		}
		hostWarnings := make([]string, 0, len(response.Errors))
		for _, skillErr := range response.Errors {
			hostWarnings = append(hostWarnings, fmt.Sprintf("Failed to load skill at %s: %s", skillErr.Path, skillErr.Message))
		}
		r.notifySkillWarnings(threadID, hostWarnings)
		skillEntries = cloneSkills(response.Skills)
		systemRoot = response.SystemRoot
		systemRootTimedOut = response.SystemRootTimedOut
		configEntries = cloneConfigEntries(response.effectiveConfig)
	}
	pluginSkillEntries := []SkillsListEntry(nil)
	if !skipHostSkillDiscovery && (r.services.WorkspaceCodexPluginsEnabled == nil || *r.services.WorkspaceCodexPluginsEnabled) && (cfg == nil || features.Enabled(cfg.FeatureSettings(), "plugins")) {
		var err error
		pluginSkillEntries, err = r.pluginSkillEntriesForRuntime(threadID)
		if err != nil {
			return "", nil, nil, err
		}
		pluginSkillEntries, err = r.services.Skills.applyConfigEntries(pluginSkillEntries, listParams.Config)
		if err != nil {
			return "", nil, nil, err
		}
		skillEntries = append(skillEntries, pluginSkillEntries...)
	}
	skillEntries = dedupBundledAndHostedSkills(skillEntries, configEntries, systemRoot, systemRootTimedOut)
	hostSkillEntries := cloneSkills(skillEntries)
	executorSandboxContexts, err := r.executorSkillSandboxContextsForTurn(cfg, turnCWD(params), threadID, turnID, params)
	if err != nil {
		return "", nil, nil, err
	}
	executorSkillProviders := r.executorSkillProviderForThreadWithSandbox(threadID, executorSandboxContexts)
	selectedCapabilitySkillEntries, selectedCapabilitySkillWarnings, err := r.selectedCapabilitySkillEntriesForRuntimeWithSandbox(ctx, threadID, executorSandboxContexts)
	if err != nil {
		return "", nil, nil, err
	}
	selectedCapabilitySkillEntries, err = r.services.Skills.applyConfigEntries(selectedCapabilitySkillEntries, listParams.Config)
	if err != nil {
		return "", nil, nil, err
	}
	skillEntries = append(skillEntries, selectedCapabilitySkillEntries...)
	r.notifySkillWarnings(threadID, selectedCapabilitySkillWarnings)
	hostSkillMetadata := promptHostSkillMetadataFromEntries(hostSkillEntries)
	selectedCapabilitySkillMetadata := promptSkillMetadataFromEntries(selectedCapabilitySkillEntries)
	orchestratorMetadata := []promptctx.InstructionsSkillMetadata(nil)
	orchestratorComplete := false
	if cfg == nil || cfg.OrchestratorSkillsEnabled() {
		var orchestratorWarnings []string
		orchestratorMetadata, orchestratorWarnings = r.orchestratorSkillMetadataForRuntime(threadID, turnID)
		orchestratorComplete = len(orchestratorMetadata) > 0 && len(orchestratorWarnings) == 0
		r.notifySkillWarnings(threadID, orchestratorWarnings)
	}
	customMetadata, customWarnings := r.customSkillMetadataForRuntime(ctx, turnID)
	r.notifySkillWarnings(threadID, customWarnings)
	hostCount := len(hostSkillMetadata)
	selectedCount := len(selectedCapabilitySkillMetadata)
	orchestratorCount := len(orchestratorMetadata)
	skillMetadata := append(append(append(append([]promptctx.InstructionsSkillMetadata(nil), hostSkillMetadata...), selectedCapabilitySkillMetadata...), orchestratorMetadata...), customMetadata...)
	setHostedPluginPromptSkillNames(skillMetadata, r.hostedPluginDisplayNamesForStep(threadID))
	// Re-slice the presentation-enriched catalog so every downstream surface
	// observes the same prompt labels while canonical Name values stay intact.
	hostSkillMetadata = skillMetadata[:hostCount]
	selectedCapabilitySkillMetadata = skillMetadata[hostCount : hostCount+selectedCount]
	orchestratorMetadata = skillMetadata[hostCount+selectedCount : hostCount+selectedCount+orchestratorCount]
	customMetadata = skillMetadata[hostCount+selectedCount+orchestratorCount:]
	pathlessOriginator := ""
	if params != nil {
		pathlessOriginator = params.Originator
	}
	if pathlessHostSkillDiscoveryEnabled(cfg, r.modelInfoForRuntimeWithConfigAndOriginator(firstNonEmpty(turnParamModel(params), stringConfigValue(cfg, "model")), cfg, pathlessOriginator)) {
		hostSkillMetadata = pathlessHostSkillMetadata(hostSkillEntries, append(append([]promptctx.InstructionsSkillMetadata(nil), selectedCapabilitySkillMetadata...), orchestratorMetadata...))
	}
	r.maybePromptAndInstallSkillMCPDependencies(ctx, threadID, turnID, cfg, params, skillEntries, skillMetadata)
	modelID := firstNonEmpty(turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	postToolInputItems := r.implicitSkillInvocationEventProvider(threadID, turnID, modelID, params, skillMetadata)
	if cfg != nil && !cfg.IncludeSkillInstructions() {
		skillInputItems := r.explicitSkillInputItemsForTurnWithProvider(ctx, threadID, turnID, modelID, cfg, params, skillMetadata, executorSkillProviders)
		return strings.TrimSpace(instructions), skillInputItems, postToolInputItems, nil
	}
	includeUsageInstructions := r.includeSkillsUsageInstructionsForTurn(cfg, params)
	// Rust #57500: omit descriptions from every model-visible skill catalog.
	omitSkillDescriptions := cfg != nil && features.Enabled(cfg.FeatureSettings(), "omit_skill_descriptions")
	// Rust #66369: the selected model may override the runtime feature.
	compressModelID := ""
	compressOriginator := ""
	if params != nil {
		compressModelID = strings.TrimSpace(params.Model)
		compressOriginator = params.Originator
	}
	compressModelID = firstNonEmpty(compressModelID, stringConfigValue(cfg, "model"))
	compressSkillPaths := compressSkillPathsEnabled(cfg, r.modelInfoForRuntimeWithConfigAndOriginator(compressModelID, cfg, compressOriginator))
	// Rust #57262: publish incremental skill catalogs behind their own flag.
	skillCatalogDeltas := cfg != nil && features.Enabled(cfg.FeatureSettings(), "skill_catalog_deltas")
	skillBudget := skillMetadataBudgetForConfig(cfg, r.skillContextWindowForTurn(cfg, params))
	executorMetadata := append(append(append([]promptctx.InstructionsSkillMetadata(nil), orchestratorMetadata...), selectedCapabilitySkillMetadata...), customMetadata...)
	// Rust world_state_catalogs::render_world_state_sections: the first turn
	// environment is the primary one, and every turn environment holding a
	// filesystem grant marks its rows as grant-dependent.
	primaryEnvironment, grantedEnvironmentIDs := r.skillFilesystemGrantsForTurn(threadID, turnID, params)
	hostAvailable, executorAvailable := promptctx.RenderCombinedAvailableSkills(
		hostSkillMetadata,
		executorMetadata,
		promptctx.AvailableSkillsRenderOptions{
			Budget:                   skillBudget,
			IncludeUsageInstructions: includeUsageInstructions,
			AliasScope:               threadID,
			CloudSkillsComplete:      orchestratorComplete,
			OmitDescriptions:         omitSkillDescriptions,
			CompressSkillPaths:       compressSkillPaths,
			PathlessHostSkills:       pathlessHostSkillDiscoveryEnabled(cfg, r.modelInfoForRuntimeWithConfigAndOriginator(compressModelID, cfg, compressOriginator)),
			PrimaryEnvironment:       primaryEnvironment,
			GrantedEnvironmentIDs:    grantedEnvironmentIDs,
		},
	)
	r.recordSkillCatalogRender(skillCatalogSurfaceTurnInput, skillRenderReportOf(hostAvailable))
	r.recordSkillCatalogRender(skillCatalogSurfaceExecutorWorld, skillRenderReportOf(executorAvailable))
	skillInputItems := r.explicitSkillInputItemsForTurnWithProvider(ctx, threadID, turnID, modelID, cfg, params, skillMetadata, executorSkillProviders)
	rendered := make([]string, 0, 3)
	if skillCatalogDeltas {
		hostBody, executorBody, err := r.incrementalSkillCatalogBodies(threadID, skillBudget, includeUsageInstructions, hostAvailable, executorAvailable)
		if err != nil {
			return "", nil, nil, err
		}
		rendered = append(rendered, hostBody, executorBody)
	} else {
		for _, available := range []*promptctx.AvailableSkills{hostAvailable, executorAvailable} {
			if available != nil && available.WarningMessage != nil && strings.TrimSpace(*available.WarningMessage) != "" {
				r.notify(NotificationWarning, &WarningNotification{
					ThreadID: stringPtrIfNotEmpty(threadID),
					Message:  strings.TrimSpace(*available.WarningMessage),
				})
			}
		}
		if hostAvailable != nil {
			rendered = append(rendered, hostAvailable.Body)
		}
		if executorAvailable != nil {
			rendered = append(rendered, executorAvailable.Body)
		}
	}
	rendered = append(rendered, instructions)
	return strings.Join(nonEmpty(rendered), "\n\n"), skillInputItems, postToolInputItems, nil
}

const maxManagedDeveloperInstructionsTokens = 10000

// managedDeveloperInstructionsInputItem mirrors Rust
// ManagedDeveloperInstructions (#39755): requirements-owned instructions are
// contributed as a separate developer message with the
// <managed_developer_instructions> markers, independent of ordinary developer
// instructions, and rejected when the rendered context exceeds 10,000
// estimated tokens.
func (r *RuntimeRouter) managedDeveloperInstructionsInputItem(cfg *config.Config) (any, error) {
	if r == nil || cfg == nil || cfg.Requirements == nil || cfg.Requirements.AdditionalDeveloperInstructions == nil {
		return nil, nil
	}
	instructions := strings.TrimSpace(*cfg.Requirements.AdditionalDeveloperInstructions)
	if instructions == "" {
		return nil, nil
	}
	if utils.ApproxTokensFromByteCount(len(instructions)) > maxManagedDeveloperInstructionsTokens {
		return nil, fmt.Errorf("managed developer instructions exceed the %d-token limit", maxManagedDeveloperInstructionsTokens)
	}
	return model.DeveloperMessageInputItem("<managed_developer_instructions>\n" + instructions + "\n</managed_developer_instructions>"), nil
}

func (r *RuntimeRouter) notifySkillWarnings(threadID string, warnings []string) {
	if r == nil {
		return
	}
	warnings = turnBoundedSkillWarnings(warnings)
	if len(warnings) == 0 {
		return
	}
	threadID = strings.TrimSpace(threadID)
	for _, message := range warnings {
		message = strings.TrimSpace(message)
		if message == "" {
			continue
		}
		r.skillWarningsMu.Lock()
		seen := r.skillWarnings[threadID]
		if seen == nil {
			seen = map[string]struct{}{}
			r.skillWarnings[threadID] = seen
		}
		_, duplicate := seen[message]
		if !duplicate {
			seen[message] = struct{}{}
		}
		r.skillWarningsMu.Unlock()
		if duplicate {
			continue
		}
		r.notify(NotificationWarning, &WarningNotification{ThreadID: stringPtrIfNotEmpty(threadID), Message: message})
	}
}

func turnBoundedSkillWarnings(warnings []string) []string {
	const maxWarnings = 4
	const maxBytes = 256
	out := make([]string, 0, maxWarnings)
	for _, warning := range warnings {
		if len(out) >= maxWarnings {
			break
		}
		warning = strings.TrimSpace(warning)
		if warning == "" {
			continue
		}
		if len(warning) > maxBytes {
			end := maxBytes
			for end > 0 && !utf8.RuneStart(warning[end]) {
				end--
			}
			warning = warning[:end]
		}
		out = append(out, warning)
	}
	return out
}

func nonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func (r *RuntimeRouter) pluginSkillEntriesForRuntime(threadID string) ([]SkillsListEntry, error) {
	entries, _, err := r.pluginSkillEntriesAndErrorsForRuntime(threadID)
	return entries, err
}

func (r *RuntimeRouter) pluginSkillEntriesAndErrorsForRuntime(threadID string) ([]SkillsListEntry, []SkillErrorInfo, error) {
	if r == nil || r.services.Plugins == nil {
		return nil, nil, nil
	}
	roots := r.services.Plugins.EnabledSkillRoots()
	if snapshot := r.activeStepCapabilitySnapshot(threadID); snapshot != nil {
		roots, _ = snapshot.enabledPluginSkillRoots()
	}
	roots = r.filterDisabledPluginSkillRoots(threadID, roots)
	entries := make([]SkillsListEntry, 0)
	errors := make([]SkillErrorInfo, 0)
	for _, root := range roots {
		discovered, discoveredErrors, err := discover(SkillsRoot{Path: root.Root, Scope: "plugin", PluginID: root.PluginID, RemotePluginID: root.RemotePluginID, PluginRoot: filepath.Dir(root.Root), AgentPlugin: root.AgentPlugin}, HostSkillFileSystem{})
		if err != nil {
			return nil, nil, err
		}
		errors = append(errors, discoveredErrors...)
		for _, entry := range discovered {
			prefixed := cloneSkill(entry)
			prefixPluginSkillNames(&prefixed, root.PluginNamespace)
			entries = append(entries, prefixed)
		}
	}
	return entries, errors, nil
}

// filterDisabledPluginSkillRoots drops skill roots contributed by plugins the
// thread has disabled, without modifying shared plugin state. A disabled
// selection only affects this thread's capability projection (Rust #44655).
func (r *RuntimeRouter) filterDisabledPluginSkillRoots(threadID string, roots []plugin.EnabledSkillRoot) []plugin.EnabledSkillRoot {
	if r == nil || len(roots) == 0 {
		return roots
	}
	disabled := r.threadDisabledPluginIDs(threadID)
	if len(disabled) == 0 {
		return roots
	}
	blocked := make(map[string]struct{}, len(disabled))
	for _, id := range disabled {
		if id = strings.TrimSpace(id); id != "" {
			blocked[id] = struct{}{}
		}
	}
	if len(blocked) == 0 {
		return roots
	}
	filtered := make([]plugin.EnabledSkillRoot, 0, len(roots))
	for _, root := range roots {
		if _, ok := blocked[strings.TrimSpace(root.PluginID)]; ok {
			continue
		}
		filtered = append(filtered, root)
	}
	return filtered
}

// pluginCapabilitiesForThread drops capabilities contributed by plugins the
// thread has disabled. A connector shared with an enabled plugin is still
// contributed by that enabled capability, so only connectors unique to disabled
// plugins disappear from the thread's app tool catalog (Rust #44655).
func (r *RuntimeRouter) pluginCapabilitiesForThread(threadID string) []plugin.CapabilitySummary {
	if r == nil || r.services.Plugins == nil {
		return nil
	}
	if snapshot := r.activeStepCapabilitySnapshot(threadID); snapshot != nil {
		return snapshot.capabilities()
	}
	disabled := r.threadDisabledPluginIDs(threadID)
	capabilities := filterDisabledPluginCapabilities(disabled, r.services.Plugins.EnabledCapabilities())
	return filterCanonicalDisabledConnectors(capabilities, r.canonicalDisabledConnectorIDs(disabled))
}

// filterDisabledPluginCapabilities keeps only capabilities whose plugin is not
// disabled. A connector shared with an enabled plugin is still contributed by
// that enabled capability.
func filterDisabledPluginCapabilities(disabled []string, capabilities []plugin.CapabilitySummary) []plugin.CapabilitySummary {
	if len(capabilities) == 0 {
		return capabilities
	}
	if len(disabled) == 0 {
		return capabilities
	}
	blocked := make(map[string]struct{}, len(disabled))
	for _, id := range disabled {
		if id = strings.TrimSpace(id); id != "" {
			blocked[id] = struct{}{}
		}
	}
	if len(blocked) == 0 {
		return capabilities
	}
	filtered := make([]plugin.CapabilitySummary, 0, len(capabilities))
	for _, capability := range capabilities {
		_, configBlocked := blocked[strings.TrimSpace(capability.ConfigName)]
		_, identityBlocked := blocked[strings.TrimSpace(capability.RemotePluginID)]
		if configBlocked || identityBlocked {
			continue
		}
		filtered = append(filtered, capability)
	}
	return filtered
}

// canonicalDisabledConnectorIDs resolves connector ownership from the installed
// remote-plugin cache for the current account. A stale cache from another
// authentication identity contributes no exclusions (Rust #45755).
func (r *RuntimeRouter) canonicalDisabledConnectorIDs(disabled []string) map[string]struct{} {
	if r == nil || r.services.Plugins == nil || len(disabled) == 0 {
		return nil
	}
	authIdentity := ""
	if r.services.Config != nil {
		codexHome := strings.TrimSpace(r.services.Config.CodexHome())
		authIdentity = remoteInstalledPluginsAuthIdentityKey(remoteInstalledPluginsAuthIdentityFromSnapshot(r.accountAuthSnapshot(codexHome)))
	}
	return r.services.Plugins.CanonicalAppIDsForDisabledPlugins(disabled, authIdentity)
}

// filterCanonicalDisabledConnectors removes connectors owned by a disabled
// canonical plugin even when another enabled plugin contributes the same
// connector (Rust #45755). The disabled owner's bundle need not be materialized.
func filterCanonicalDisabledConnectors(capabilities []plugin.CapabilitySummary, blocked map[string]struct{}) []plugin.CapabilitySummary {
	if len(blocked) == 0 || len(capabilities) == 0 {
		return capabilities
	}
	out := make([]plugin.CapabilitySummary, len(capabilities))
	for index := range capabilities {
		capability := capabilities[index]
		if len(capability.AppConnectors) > 0 {
			connectors := make([]string, 0, len(capability.AppConnectors))
			for _, connectorID := range capability.AppConnectors {
				if _, excluded := blocked[strings.TrimSpace(connectorID)]; !excluded {
					connectors = append(connectors, connectorID)
				}
			}
			capability.AppConnectors = connectors
		}
		if len(capability.Apps) > 0 {
			apps := make([]plugin.AppSummary, 0, len(capability.Apps))
			for _, app := range capability.Apps {
				if _, excluded := blocked[strings.TrimSpace(app.ID)]; !excluded {
					apps = append(apps, app)
				}
			}
			capability.Apps = apps
		}
		if len(capability.AppTemplates) > 0 {
			templates := make([]plugin.AppTemplateSummary, len(capability.AppTemplates))
			for templateIndex, template := range capability.AppTemplates {
				if template.CanonicalConnectorID != nil {
					if _, excluded := blocked[strings.TrimSpace(*template.CanonicalConnectorID)]; excluded {
						template.CanonicalConnectorID = nil
					}
				}
				materialized := make([]string, 0, len(template.MaterializedAppIDs))
				for _, appID := range template.MaterializedAppIDs {
					if _, excluded := blocked[strings.TrimSpace(appID)]; !excluded {
						materialized = append(materialized, appID)
					}
				}
				template.MaterializedAppIDs = materialized
				templates[templateIndex] = template
			}
			capability.AppTemplates = templates
		}
		out[index] = capability
	}
	return out
}

func (r *RuntimeRouter) selectedCapabilitySkillEntriesForRuntime(threadID string) ([]SkillsListEntry, []string, error) {
	return r.selectedCapabilitySkillEntriesForRuntimeWithSandbox(context.Background(), threadID, nil)
}

func (r *RuntimeRouter) selectedCapabilitySkillEntriesForRuntimeWithSandbox(ctx context.Context, threadID string, sandboxContexts map[string]*execserver.FileSystemSandboxContext) ([]SkillsListEntry, []string, error) {
	return r.selectedCapabilitySkillEntriesForRuntimeSnapshotWithSandbox(ctx, threadID, r.activeStepCapabilitySnapshot(threadID), sandboxContexts)
}

func (r *RuntimeRouter) selectedCapabilitySkillEntriesForRuntimeSnapshotWithSandbox(ctx context.Context, threadID string, snapshot *runtimeStepCapabilitySnapshot, sandboxContexts map[string]*execserver.FileSystemSandboxContext) ([]SkillsListEntry, []string, error) {
	if r == nil || strings.TrimSpace(threadID) == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, nil, nil
	}
	// Rust #40640: managed plugin disablement suppresses capabilities from
	// selected executor plugin roots while the root identity itself remains in
	// the thread record for filtering and resume.
	pluginsEnabled, captured := false, false
	if snapshot != nil {
		pluginsEnabled, captured = snapshot.executorPluginsEnabledForStep()
	}
	if !captured {
		pluginsEnabled = r.executorPluginsFeatureEnabledForThread(threadID)
	}
	if !pluginsEnabled {
		return nil, nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return nil, nil, err
	}
	// Rust #55322: a supplied discovery V2 inventory is the step's complete
	// executor skill catalog. It must be projected directly instead of
	// reopening host paths or falling back to legacy per-root discovery.
	if snapshot != nil && snapshot.executorCapabilityDiscoveryV2Enabled() {
		discoveryV2 := snapshot.executorCapabilityDiscoveryV2()
		entries := skillEntriesFromDiscoveryV2WithPolicy(discoveryV2, snapshot.disabledPluginIDsSnapshot(), snapshot.executorPluginEnabled)
		entries = r.bindDiscoveryV2SkillEntriesToCapturedExecutors(entries, snapshot)
		// Rust #56530: a failed or missing executor inventory makes the
		// projected skill catalog partial.
		partial := false
		for _, discovered := range discoveryV2 {
			if strings.TrimSpace(discovered.Err) != "" || discovered.Response == nil {
				partial = true
				break
			}
		}
		r.recordExecutorSkillCatalog(threadID, entries, nil, partial)
		return entries, nil, nil
	}
	selectedRoots := threadSelectedCapabilityRoots(record)
	if snapshot != nil {
		selectedRoots = snapshot.selectedRoots()
	}
	entries := make([]SkillsListEntry, 0)
	warnings := make([]string, 0)
	partial := false
	rootPluginIDs := r.executorSkillRootPluginIDsForSnapshot(threadID, snapshot)
	for _, selected := range selectedRoots {
		if selected.Location.Type != CapabilityRootLocationEnvironment {
			continue
		}
		environmentID := firstNonEmpty(strings.TrimSpace(selected.Location.EnvironmentID), "local")
		sandboxContext, sandboxErr := executorSkillSandboxContextForEnvironment(sandboxContexts, environmentID)
		if sandboxErr != nil {
			partial = true
			warnings = append(warnings, fmt.Sprintf("executor skills unavailable for environment `%s`: filesystem sandbox context is missing", environmentID))
			continue
		}
		if sandboxErr := validateExecutorSkillSandboxAvailability(sandboxContext, selected.Location.Path); sandboxErr != nil {
			partial = true
			warnings = append(warnings, "executor skills unavailable: "+sandboxErr.Error())
			continue
		}
		environmentRecord, recordOK := r.selectedCapabilityEnvironmentRecordForSnapshot(snapshot, &selected.Location)
		cacheKey := executorSkillRootCacheKey(selected) + "\x00" + executorSkillSandboxContextKey(sandboxContext) + "\x00" + environmentRecordInstanceKey(environmentRecord)
		if recordOK && environmentRecord != nil {
			cloned, catalogWarnings, catalogPartial := r.remoteSelectedSkillCatalog(ctx, threadID, cacheKey, selected, environmentRecord, sandboxContext)
			attributeExecutorSkillPluginIDs(cloned, selected.ID, rootPluginIDs)
			entries = append(entries, cloned...)
			warnings = append(warnings, catalogWarnings...)
			partial = partial || catalogPartial
			continue
		}
		if r.selectedCapabilityEnvironmentRequired(&selected.Location) {
			continue
		}
		path := capabilityRootLocalPath(selected.Location.Path)
		if strings.TrimSpace(path) == "" {
			continue
		}
		cached := r.selectedCapabilitySkillCatalog(threadID, cacheKey)
		cached.once.Do(func() {
			var discoveredErrors []SkillErrorInfo
			if sandboxContext != nil {
				cached.entries, cached.warnings, cached.err = discoverLocalEnvironmentSkillsWithSandbox(ctx, selected.Location.Path, sandboxContext)
			} else {
				cached.entries, discoveredErrors, cached.err = discover(SkillsRoot{Path: path, Scope: "environment"}, HostSkillFileSystem{})
			}
			if cached.err != nil {
				cached.partial = true
				cached.warnings = append(cached.warnings, "executor skills unavailable: "+cached.err.Error())
				cached.err = nil
			}
			applyExecutorSkillDisplayPaths(cached.entries, selected.ID)
			for _, skillErr := range discoveredErrors {
				cached.warnings = append(cached.warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", skillErr.Path, skillErr.Message))
			}
		})
		cloned := cloneSkills(cached.entries)
		attributeExecutorSkillPluginIDs(cloned, selected.ID, rootPluginIDs)
		entries = append(entries, cloned...)
		warnings = append(warnings, cached.warnings...)
		partial = partial || cached.partial
	}
	r.recordExecutorSkillCatalog(threadID, entries, warnings, partial)
	return entries, warnings, nil
}

// executorSkillRootPluginIDs maps selected capability root ids to the plugin
// whose capability root they resolve (Rust #39309 selected plugin snapshot).
// A root is attributed to a plugin when the plugin's enabled capability
// manifests under the same environment root path.
func (r *RuntimeRouter) executorSkillRootPluginIDs(threadID string) map[string]string {
	return r.executorSkillRootPluginIDsForSnapshot(threadID, nil)
}

func (r *RuntimeRouter) executorSkillRootPluginIDsForSnapshot(threadID string, snapshot *runtimeStepCapabilitySnapshot) map[string]string {
	if r == nil || r.services.Plugins == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	var roots []SelectedCapabilityRoot
	var capabilities []plugin.CapabilitySummary
	if snapshot != nil {
		roots = snapshot.selectedRoots()
		capabilities = snapshot.capabilities()
	} else {
		record, err := r.threadRecord(session.ThreadID(threadID), true, false)
		if err != nil || record == nil {
			return nil
		}
		roots = threadSelectedCapabilityRoots(record)
		capabilities = r.pluginCapabilitiesForThread(threadID)
	}
	if len(capabilities) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, selected := range roots {
		if selected.ID == "" {
			continue
		}
		if selected.Location.Type != CapabilityRootLocationEnvironment {
			continue
		}
		rootPath := capabilityRootLocalPath(selected.Location.Path)
		for _, capability := range capabilities {
			if strings.TrimSpace(capability.ConfigName) == "" {
				continue
			}
			if executorSkillCapabilityMatchesRoot(capability, selected.Location, rootPath) {
				out[strings.TrimSpace(selected.ID)] = strings.TrimSpace(capability.ConfigName)
				break
			}
		}
	}
	return out
}

func executorSkillRootCacheKey(root SelectedCapabilityRoot) string {
	raw, err := json.Marshal(root)
	if err != nil {
		return root.ID + "\x00" + root.Location.EnvironmentID + "\x00" + root.Location.Path
	}
	return string(raw)
}

func executorSkillCapabilityMatchesRoot(capability plugin.CapabilitySummary, location CapabilityRootLocation, rootPath string) bool {
	// Capability roots carry a manifest under the environment root; matching
	// by ConfigName fallback keeps local executor roots attributable when the
	// root path equals the plugin's declared root.
	if strings.TrimSpace(rootPath) == "" {
		return false
	}
	configName := strings.TrimSpace(capability.ConfigName)
	if configName == "" {
		return false
	}
	// Local plugin capability roots are commonly named after the plugin, so a
	// root whose path basename equals the plugin config name is attributed.
	base := filepath.Base(rootPath)
	return strings.EqualFold(base, configName) || strings.EqualFold(base, pluginNameFromConfigName(configName))
}

func pluginNameFromConfigName(configName string) string {
	if index := strings.Index(configName, "@"); index > 0 {
		return configName[:index]
	}
	return configName
}

func attributeExecutorSkillPluginIDs(entries []SkillsListEntry, rootID string, rootPluginIDs map[string]string) {
	if len(entries) == 0 || rootPluginIDs == nil {
		return
	}
	pluginID := rootPluginIDs[strings.TrimSpace(rootID)]
	if strings.TrimSpace(pluginID) == "" {
		return
	}
	for i := range entries {
		entries[i].PluginID = pluginID
	}
}

func (r *RuntimeRouter) selectedCapabilitySkillCatalog(threadID string, rootKey string) *runtimeSelectedSkillCatalog {
	r.selectedSkillMu.Lock()
	defer r.selectedSkillMu.Unlock()
	byRoot := r.selectedSkills[threadID]
	if byRoot == nil {
		byRoot = map[string]*runtimeSelectedSkillCatalog{}
		r.selectedSkills[threadID] = byRoot
	}
	if cached := byRoot[rootKey]; cached != nil {
		return cached
	}
	cached := &runtimeSelectedSkillCatalog{}
	byRoot[rootKey] = cached
	return cached
}

func (r *RuntimeRouter) selectedCapabilityEnvironmentRecord(location *CapabilityRootLocation) (*EnvironmentRecord, bool) {
	if r == nil || location == nil || r.services.Environment == nil {
		return nil, false
	}
	return r.services.Environment.Record(location.EnvironmentID)
}

// selectedCapabilityEnvironmentRecordForSnapshot resolves the executor
// generation captured for the current step. When the snapshot captured
// environment selections, a missing or unavailable non-local record is
// authoritative and must not fall back to a replacement executor registered
// under the same environment ID (Rust #70539).
func (r *RuntimeRouter) selectedCapabilityEnvironmentRecordForSnapshot(snapshot *runtimeStepCapabilitySnapshot, location *CapabilityRootLocation) (*EnvironmentRecord, bool) {
	if snapshot == nil || !snapshot.environmentExecutorsCaptured() {
		return r.selectedCapabilityEnvironmentRecord(location)
	}
	if location == nil || r == nil || r.services.Environment == nil {
		return nil, false
	}
	environmentID := strings.TrimSpace(location.EnvironmentID)
	if environmentID == "" || environmentID == "local" {
		return r.selectedCapabilityEnvironmentRecord(location)
	}
	record, ok := snapshot.environmentExecutor(environmentID)
	if !ok || record == nil {
		return nil, false
	}
	return record, true
}

// bindDiscoveryV2SkillEntriesToCapturedExecutors stamps the executor generation
// captured for the step onto each projected skill entry. Consumers can then
// resolve resource reads against the same generation (Rust #70539).
func (r *RuntimeRouter) bindDiscoveryV2SkillEntriesToCapturedExecutors(entries []SkillsListEntry, snapshot *runtimeStepCapabilitySnapshot) []SkillsListEntry {
	if snapshot == nil || !snapshot.environmentExecutorsCaptured() {
		return entries
	}
	bound := make([]SkillsListEntry, 0, len(entries))
	for i := range entries {
		environmentID := strings.TrimSpace(entries[i].EnvironmentID)
		if environmentID == "" {
			environmentID = "local"
		}
		record, ok := snapshot.environmentExecutor(environmentID)
		if environmentID != "local" && (!ok || record == nil) {
			continue
		}
		if ok && record != nil {
			entries[i].ExecutorInstanceID = strings.TrimSpace(record.InstanceID)
		}
		bound = append(bound, entries[i])
	}
	return bound
}

func (r *RuntimeRouter) selectedCapabilityEnvironmentRequired(location *CapabilityRootLocation) bool {
	if r == nil || location == nil || r.services.Environment == nil {
		return false
	}
	return strings.TrimSpace(location.EnvironmentID) != "" && strings.TrimSpace(location.EnvironmentID) != "local"
}

func capabilityRootLocalPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	parsed, err := url.Parse(path)
	if err == nil && parsed.Scheme == "file" {
		value := parsed.Path
		if parsed.Host != "" {
			value = "//" + parsed.Host + value
		}
		if unescaped, unescapeErr := url.PathUnescape(value); unescapeErr == nil {
			value = unescaped
		}
		if len(value) >= 3 && value[0] == '/' && value[2] == ':' {
			value = value[1:]
		}
		return filepath.FromSlash(value)
	}
	return path
}

func applyExecutorSkillDisplayPaths(entries []SkillsListEntry, selectedRootID string) {
	for i := range entries {
		if strings.TrimSpace(entries[i].DisplayPath) == "" {
			entries[i].DisplayPath = executorSkillDisplayPath(selectedRootID, entries[i].Path)
		}
		if entries[i].SourcePath == "" {
			entries[i].SourcePath = entries[i].Path
		}
		entries[i].AuthorityKind = string(skillprovider.SourceExecutor)
		entries[i].AuthorityID = strings.TrimSpace(selectedRootID)
		entries[i].ResourceID = strings.TrimSpace(entries[i].DisplayPath)
		entries[i].PackageID = executorSkillPackageID(entries[i].ResourceID)
	}
}

// skillEntriesFromDiscoveryV2 projects the step-scoped executor inventory into
// the same skill entries the prompt and skills tools consume. Plugin skills
// retain plugin attribution and remote identity; top-level environment skills
// use the synthetic `skills` root. Disabled plugins never contribute entries.
func skillEntriesFromDiscoveryV2(snapshots []execserver.ExecutorCapabilityDiscoveryV2Snapshot, disabledPluginIDs []string) []SkillsListEntry {
	return skillEntriesFromDiscoveryV2WithPolicy(snapshots, disabledPluginIDs, nil)
}

func skillEntriesFromDiscoveryV2WithPolicy(snapshots []execserver.ExecutorCapabilityDiscoveryV2Snapshot, disabledPluginIDs []string, enabled func(environmentID string, pluginID string) bool) []SkillsListEntry {
	if len(snapshots) == 0 {
		return nil
	}
	disabled := make(map[string]struct{}, len(disabledPluginIDs))
	for _, id := range disabledPluginIDs {
		if id = strings.TrimSpace(id); id != "" {
			disabled[id] = struct{}{}
		}
	}
	entries := make([]SkillsListEntry, 0)
	for _, snapshot := range snapshots {
		if snapshot.Response == nil {
			continue
		}
		authorityID := "discovery:" + firstNonEmpty(strings.TrimSpace(snapshot.EnvironmentID), "local")
		appendSkill := func(skill execserver.ExecutorSkill, pluginID string, remotePluginID string, displayName string) {
			if strings.TrimSpace(skill.Name) == "" || strings.TrimSpace(skill.Path) == "" {
				return
			}
			root := ""
			if skill.DiscoveryRoot != nil {
				root = strings.TrimSpace(skill.DiscoveryRoot.Path)
			}
			if root == "" {
				root = pathpkg.Dir(strings.ReplaceAll(skill.Path, "\\", "/"))
			}
			shortDescription := ""
			if skill.ShortDescription != nil {
				shortDescription = strings.TrimSpace(*skill.ShortDescription)
			}
			entry := SkillsListEntry{
				Name:             strings.TrimSpace(skill.Name),
				Path:             LegacyAppPathString(skill.Path),
				Scope:            "environment",
				Description:      strings.TrimSpace(skill.Description),
				ShortDescription: shortDescription,
				Enabled:          true,
				PluginID:         strings.TrimSpace(pluginID),
				RemotePluginID:   strings.TrimSpace(remotePluginID),
				Root:             root,
				EnvironmentID:    strings.TrimSpace(snapshot.EnvironmentID),
				SourcePath:       strings.TrimSpace(skill.Path),
			}
			if displayName != "" {
				prefixPluginSkillNames(&entry, displayName)
			}
			list := []SkillsListEntry{entry}
			applyExecutorSkillDisplayPaths(list, authorityID)
			entries = append(entries, list[0])
		}
		for _, plugin := range snapshot.Response.Plugins {
			pluginID := strings.TrimSpace(plugin.ID)
			if pluginID == "" {
				continue
			}
			if _, blocked := disabled[pluginID]; blocked {
				continue
			}
			if enabled != nil && !enabled(snapshot.EnvironmentID, pluginID) {
				continue
			}
			remotePluginID := ""
			if plugin.RemotePluginID != nil {
				remotePluginID = strings.TrimSpace(*plugin.RemotePluginID)
			}
			for _, skill := range plugin.Skills {
				appendSkill(skill, pluginID, remotePluginID, plugin.DisplayName)
			}
		}
		for _, skill := range snapshot.Response.Skills {
			appendSkill(skill, "", "", "")
		}
	}
	return entries
}

func executorSkillPackageID(resource string) string {
	resource = strings.TrimSpace(resource)
	if !strings.HasPrefix(resource, "skill://") {
		return ""
	}
	separator := strings.LastIndex(resource, "/")
	if separator <= len("skill://") {
		return ""
	}
	return strings.TrimRight(resource[:separator], "/")
}

func executorSkillDisplayPath(selectedRootID string, sourcePath string) string {
	selectedRootID = strings.TrimSpace(selectedRootID)
	sourcePath = strings.TrimSpace(sourcePath)
	if selectedRootID == "" || sourcePath == "" {
		return ""
	}
	path := sourcePath
	if strings.Contains(sourcePath, "://") {
		parsed, err := url.Parse(sourcePath)
		if err != nil || parsed.Scheme == "" {
			return ""
		}
		path = parsed.Path
		if path == "" {
			path = "/" + strings.TrimPrefix(parsed.Opaque, "/")
		}
	}
	path = strings.ReplaceAll(path, "\\", "/")
	path = pathpkg.Clean(path)
	if path == "." || path == "/" {
		return ""
	}
	return "skill://" + selectedRootID + "/" + strings.TrimLeft(path, "/")
}

func prefixPluginSkillNames(entry *SkillsListEntry, pluginDisplayName string) {
	if entry == nil {
		return
	}
	prefix := strings.TrimSpace(pluginDisplayName)
	if prefix == "" {
		return
	}
	if strings.TrimSpace(entry.Name) != "" && !strings.HasPrefix(entry.Name, prefix+":") {
		entry.Name = prefix + ":" + entry.Name
	}
	entry.Scope = "plugin"
	for i := range entry.Skills {
		prefixPluginSkillNames(&entry.Skills[i], prefix)
	}
}

func promptSkillMetadataFromEntries(entries []SkillsListEntry) []promptctx.InstructionsSkillMetadata {
	return promptSkillMetadataFromEntriesWithPolicy(entries, true)
}

func promptHostSkillMetadataFromEntries(entries []SkillsListEntry) []promptctx.InstructionsSkillMetadata {
	return promptSkillMetadataFromEntriesWithPolicy(entries, false)
}

func promptSkillMetadataFromEntriesWithPolicy(entries []SkillsListEntry, preferShortDescription bool) []promptctx.InstructionsSkillMetadata {
	out := make([]promptctx.InstructionsSkillMetadata, 0, len(entries))
	var walk func([]SkillsListEntry)
	walk = func(values []SkillsListEntry) {
		for _, entry := range values {
			if len(entry.Skills) > 0 {
				walk(entry.Skills)
				continue
			}
			if !entry.Enabled || strings.TrimSpace(entry.Name) == "" {
				continue
			}
			description := entry.Description
			if preferShortDescription {
				description = firstNonEmpty(entry.ShortDescription, entry.Description)
			}
			var allowImplicit *bool
			if entry.Policy != nil && entry.Policy.AllowImplicitInvocation != nil {
				value := *entry.Policy.AllowImplicitInvocation
				allowImplicit = &value
			}
			displayPath := entry.DisplayPath
			// Rust 72d937ed4d (#37144): a symlinked skill's discovery path is
			// advertised in the catalog so structured selections and linked
			// mentions that use the configured-root path still resolve.
			if strings.TrimSpace(displayPath) == "" {
				displayPath = entry.DiscoveryPath
			}
			if strings.TrimSpace(displayPath) == "" && !strings.EqualFold(strings.TrimSpace(entry.Scope), "environment") {
				displayPath = strings.ReplaceAll(entry.Path, "\\", "/")
			}
			out = append(out, promptctx.InstructionsSkillMetadata{
				Name:                    entry.Name,
				Scope:                   entry.Scope,
				Path:                    entry.Path,
				LocatorPath:             displayPath,
				LocatorKind:             promptSkillLocatorKind(entry),
				Root:                    entry.Root,
				RootOrder:               entry.RootOrder,
				HasRootOrder:            entry.HasRootOrder,
				Description:             description,
				ShortDescription:        entry.ShortDescription,
				RoutingMetadata:         promptSkillRoutingMetadata(entry.Interface),
				PluginID:                entry.PluginID,
				AgentPlugin:             entry.AgentPlugin,
				RemotePluginID:          entry.RemotePluginID,
				Contents:                entry.Contents,
				AllowImplicitInvocation: allowImplicit,
				AuthorityKind:           entry.AuthorityKind,
				AuthorityID:             entry.AuthorityID,
				PackageID:               entry.PackageID,
				ResourceID:              entry.ResourceID,
				EnvironmentID:           entry.EnvironmentID,
				Dependencies:            promptDependenciesFromSkillEntry(entry.Dependencies),
			})
		}
	}
	walk(entries)
	return out
}

func promptSkillLocatorKind(entry SkillsListEntry) string {
	switch strings.ToLower(strings.TrimSpace(entry.Scope)) {
	case "environment":
		return "executor package"
	default:
		return "file"
	}
}

func (r *RuntimeRouter) hostedPluginDisplayNamesForStep(threadID string) map[string]string {
	if r == nil {
		return nil
	}
	var capabilities []plugin.CapabilitySummary
	if snapshot := r.activeStepCapabilitySnapshot(threadID); snapshot != nil {
		capabilities = snapshot.capabilities()
	} else {
		capabilities = r.pluginCapabilitiesForThread(threadID)
	}
	out := make(map[string]string)
	for _, capability := range capabilities {
		id := strings.TrimSpace(capability.RemotePluginID)
		displayName := strings.TrimSpace(capability.DisplayName)
		if id != "" && displayName != "" {
			out[id] = displayName
		}
	}
	return out
}

// setHostedPluginPromptSkillNames mirrors Rust set_cloud_prompt_names. It
// gives generated cloud labels a readable plugin prefix without changing any
// name accepted by the skill tools. Candidate labels must be unique and must
// not collide with complete or listed/truncated canonical names.
func setHostedPluginPromptSkillNames(skills []promptctx.InstructionsSkillMetadata, displayNames map[string]string) {
	if len(displayNames) == 0 {
		return
	}
	names := make(map[string]struct{}, len(skills)*3)
	for _, skill := range skills {
		name := strings.TrimSpace(skill.Name)
		if name == "" {
			continue
		}
		names[name] = struct{}{}
		// Rust skills.list bounds names to 256 UTF-8 bytes. Go's existing
		// executor listing still uses 128, so reserve both accepted forms.
		names[truncateUTF8ForPromptName(name, 256)] = struct{}{}
		names[truncateUTF8ForPromptName(name, 128)] = struct{}{}
	}
	candidates := make(map[string]int)
	for index := range skills {
		skill := &skills[index]
		if !hostedCloudSkillMetadata(*skill) {
			continue
		}
		_, suffix, ok := generatedHostedSkillName(skill.Name)
		if !ok {
			continue
		}
		title, ok := displayNames[strings.TrimSpace(skill.RemotePluginID)]
		if !ok || !strings.ContainsFunc(title, isASCIIAlphanumeric) {
			continue
		}
		candidate := sanitizePluginPromptSlug(title) + ":" + suffix
		if _, collision := names[candidate]; collision {
			continue
		}
		if _, duplicate := candidates[candidate]; duplicate {
			candidates[candidate] = -1
		} else {
			candidates[candidate] = index
		}
	}
	for candidate, index := range candidates {
		if index >= 0 {
			skills[index].PromptName = candidate
		}
	}
}

func hostedCloudSkillMetadata(skill promptctx.InstructionsSkillMetadata) bool {
	kind := strings.ToLower(strings.TrimSpace(skill.AuthorityKind))
	return (kind == "cloud" || kind == "orchestrator") && strings.TrimSpace(skill.RemotePluginID) != ""
}

func generatedHostedSkillName(name string) (string, string, bool) {
	prefix, skill, ok := strings.Cut(strings.TrimSpace(name), ":")
	if !ok || skill == "" {
		return "", "", false
	}
	kind, hash, ok := strings.Cut(prefix, "-")
	if !ok || (kind != "dev" && kind != "app") || len(hash) != 32 {
		return "", "", false
	}
	for index := 0; index < len(hash); index++ {
		character := hash[index]
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return "", "", false
		}
	}
	return prefix, skill, true
}

func sanitizePluginPromptSlug(name string) string {
	var slug strings.Builder
	slug.Grow(len(name))
	for _, character := range name {
		if isASCIIAlphanumeric(character) {
			if character >= 'A' && character <= 'Z' {
				character += 'a' - 'A'
			}
			slug.WriteRune(character)
		} else {
			slug.WriteByte('-')
		}
	}
	value := strings.Trim(slug.String(), "-")
	if value == "" {
		return "app"
	}
	return value
}

func isASCIIAlphanumeric(character rune) bool {
	return (character >= '0' && character <= '9') || (character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z')
}

func truncateUTF8ForPromptName(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	end := limit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

// orchestratorSkillMetadataForRuntime returns the cloud (orchestrator) skill
// catalog for a thread. Discoveries that failed back off across steps and
// turns, a cancelled discovery retries immediately, and the resulting warning
// is reported at most once per turn (Rust #55957/#55968).
func (r *RuntimeRouter) orchestratorSkillMetadataForRuntime(threadID string, turnID string) ([]promptctx.InstructionsSkillMetadata, []string) {
	if r == nil {
		return nil, nil
	}
	provider := r.services.CloudSkills
	var service *mcp.MCPService
	if provider == nil {
		service = r.mcpServiceForThread(threadID, nil)
		if service == nil {
			return nil, nil
		}
	}
	scope := r.cloudSkillCatalogScope(service)
	state := r.cloudCatalogs.forThread(threadID)
	if state.skillBackoffPending(scope) {
		return nil, nil
	}
	cacheKey, cache := r.orchestratorSkillCacheForRuntime(threadID, service)
	cache.once.Do(func() {
		if provider != nil {
			var catalog skillprovider.Catalog
			catalog, cache.err = provider.List(context.Background(), skillprovider.ListQuery{TurnID: turnID})
			if cache.err == nil {
				cache.catalog = turn.OrchestratorSkillCatalogFromProviderCatalog(catalog)
			}
		} else {
			cache.catalog, cache.err = turn.LoadOrchestratorSkillCatalog(service, strings.TrimSpace(threadID))
		}
		if cache.err != nil {
			if !cloudCatalogDiscoveryCanceled(cache.err) {
				state.recordSkillFailure(scope)
			}
			return
		}
		if len(cache.catalog.Warnings) > 0 {
			state.recordSkillFailure(scope)
		} else {
			state.clearSkillBackoff()
		}
		// Rust #56530 measures the published cloud skill catalog.
		r.recordCatalogEntries(skillCatalogEntriesMetric, catalogStageCloud, len(cache.catalog.Skills), false, len(cache.catalog.Warnings))
	})
	metadata := make([]promptctx.InstructionsSkillMetadata, 0, len(cache.catalog.Skills))
	for _, skill := range cache.catalog.Skills {
		// A snapshot can keep a skill readable while hiding it from the model
		// catalog (Rust #55631 prompt_visible = false).
		if !skill.PromptVisible {
			continue
		}
		metadata = append(metadata, promptctx.InstructionsSkillMetadata{
			Name:           skill.Name,
			Scope:          "orchestrator",
			Path:           skill.MainResource,
			LocatorPath:    skill.Package,
			LocatorKind:    "orchestrator package",
			Description:    skill.Description,
			AuthorityKind:  "orchestrator",
			AuthorityID:    mcp.RuntimeCodexAppsMCPServerName,
			PackageID:      skill.Package,
			ResourceID:     skill.MainResource,
			PluginID:       skill.PluginID,
			RemotePluginID: firstNonEmpty(skill.RemotePluginID, skill.PluginID),
		})
	}
	// Partial-catalog warnings repeat with the cached discovery, so they are
	// reported once per cache generation. The discovery failure warning follows
	// Rust #55957 and is reported once per turn.
	warnings := []string(nil)
	if len(cache.catalog.Warnings) > 0 {
		r.orchestratorSkillMu.Lock()
		if !r.orchestratorWarned[cacheKey] {
			r.orchestratorWarned[cacheKey] = true
			warnings = append(warnings, cache.catalog.Warnings...)
		}
		r.orchestratorSkillMu.Unlock()
	}
	if cache.err != nil && state.shouldWarnSkillFailure(turnID) {
		warnings = append(warnings, "orchestrator skills unavailable: "+cache.err.Error())
	}
	return metadata, warnings
}

func (r *RuntimeRouter) orchestratorSkillCacheForRuntime(threadID string, service *mcp.MCPService) (string, *runtimeOrchestratorSkillCatalog) {
	resourceGeneration := uint64(0)
	if service != nil {
		resourceGeneration = service.ResourceCacheGeneration()
	}
	cacheKey := fmt.Sprintf("%s\x00%p\x00%d", strings.TrimSpace(threadID), service, resourceGeneration)
	r.orchestratorSkillMu.Lock()
	defer r.orchestratorSkillMu.Unlock()
	if r.orchestratorSkills == nil {
		r.orchestratorSkills = map[string]*runtimeOrchestratorSkillCatalog{}
	}
	if r.orchestratorWarned == nil {
		r.orchestratorWarned = map[string]bool{}
	}
	cache := r.orchestratorSkills[cacheKey]
	if cache == nil {
		cache = &runtimeOrchestratorSkillCatalog{resources: map[string]string{}}
		r.orchestratorSkills[cacheKey] = cache
	}
	return cacheKey, cache
}

func (r *RuntimeRouter) readOrchestratorSkillResourceForRuntime(threadID string, skill promptctx.InstructionsSkillMetadata) (string, error) {
	if r == nil {
		return "", errors.New("session MCP resource client is not configured")
	}
	var service *mcp.MCPService
	if r.services.CloudSkills == nil {
		service = r.mcpServiceForThread(threadID, nil)
		if service == nil {
			return "", errors.New("session MCP resource client is not configured")
		}
	}
	_, cache := r.orchestratorSkillCacheForRuntime(threadID, service)
	key := skill.PackageID + "\x00" + skill.ResourceID
	cache.resourceMu.Lock()
	if contents, ok := cache.resources[key]; ok {
		cache.resourceMu.Unlock()
		return contents, nil
	}
	cache.resourceMu.Unlock()
	var contents string
	var err error
	if provider := r.services.CloudSkills; provider != nil {
		var result skillprovider.ReadResult
		result, err = provider.Read(context.Background(), skillprovider.ReadRequest{
			Authority: skillprovider.Authority{Kind: skillprovider.SourceCloud, ID: skillprovider.FrozenCloudServerName},
			PackageID: skill.PackageID,
			Resource:  skill.ResourceID,
		})
		contents = result.Contents
	} else {
		contents, err = turn.ReadOrchestratorSkillResource(service, threadID, skill.PackageID, skill.ResourceID)
	}
	if err != nil {
		return "", err
	}
	cache.resourceMu.Lock()
	defer cache.resourceMu.Unlock()
	if cached, ok := cache.resources[key]; ok {
		return cached, nil
	}
	if len(cache.resources) < 100 && cache.resourceBytes+len(contents) <= 8*1024*1024 {
		cache.resources[key] = contents
		cache.resourceBytes += len(contents)
	}
	return contents, nil
}

func (r *RuntimeRouter) customSkillMetadataForRuntime(ctx context.Context, turnID string) ([]promptctx.InstructionsSkillMetadata, []string) {
	if r == nil || r.services.CustomSkills == nil {
		return nil, nil
	}
	catalog := r.services.CustomSkills.ListCustom(ctx, skillprovider.ListQuery{TurnID: turnID})
	metadata := make([]promptctx.InstructionsSkillMetadata, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		if !entry.Enabled || strings.TrimSpace(entry.Name) == "" || strings.TrimSpace(entry.MainResource) == "" {
			continue
		}
		var allowImplicit *bool
		if !entry.PromptVisible {
			value := false
			allowImplicit = &value
		}
		metadata = append(metadata, promptctx.InstructionsSkillMetadata{
			Name:                    entry.Name,
			Scope:                   "custom",
			Path:                    entry.MainResource,
			LocatorPath:             firstNonEmpty(entry.DisplayPath, entry.MainResource),
			LocatorKind:             "custom resource",
			Description:             firstNonEmpty(entry.ShortDescription, entry.Description),
			AllowImplicitInvocation: allowImplicit,
			AuthorityKind:           string(entry.Authority.Kind),
			AuthorityID:             entry.Authority.ID,
			PackageID:               entry.PackageID,
			ResourceID:              entry.MainResource,
			Dependencies:            promptDependenciesFromCustomSkill(entry.Dependencies),
		})
	}
	return metadata, append([]string(nil), catalog.Warnings...)
}

func promptDependenciesFromCustomSkill(dependencies []skillprovider.ToolDependency) []promptctx.InstructionsSkillDependency {
	out := make([]promptctx.InstructionsSkillDependency, 0, len(dependencies))
	for _, dependency := range dependencies {
		out = append(out, promptctx.InstructionsSkillDependency{
			Type:      dependency.Type,
			Value:     dependency.Value,
			Transport: dependency.Transport,
			Command:   dependency.Command,
			URL:       dependency.URL,
		})
	}
	return out
}

func promptSkillRoutingMetadata(value *SkillInterface) string {
	if value == nil {
		return ""
	}
	defaultPrompt := ""
	if value.DefaultPrompt != nil {
		defaultPrompt = *value.DefaultPrompt
	}
	return strings.Join(nonEmptyStrings(value.DisplayName, value.ShortDescription, defaultPrompt), " ")
}

func promptDependenciesFromSkillEntry(dependencies *SkillDependencies) []promptctx.InstructionsSkillDependency {
	if dependencies == nil {
		return nil
	}
	limit := min(len(dependencies.Tools), 32)
	out := make([]promptctx.InstructionsSkillDependency, 0, limit)
	for _, dependency := range dependencies.Tools[:limit] {
		command, url := "", ""
		if dependency.Command != nil {
			command = *dependency.Command
		}
		if dependency.URL != nil {
			url = *dependency.URL
		}
		out = append(out, promptctx.InstructionsSkillDependency{
			Type: dependency.Type, Value: dependency.Value, Description: dependency.Description,
			Transport: dependency.Transport, Command: command, URL: url,
		})
	}
	return out
}

func nonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

const skillMCPDependencyPromptID = "skill_mcp_dependency_install"

func (r *RuntimeRouter) maybePromptAndInstallSkillMCPDependencies(ctx context.Context, threadID string, turnID string, cfg *config.Config, params *turn.TurnStartParams, entries []SkillsListEntry, skills []promptctx.InstructionsSkillMetadata) {
	if r == nil || cfg == nil || !features.Enabled(cfg.FeatureSettings(), "skill_mcp_dependency_install") || !skillMCPFirstPartyOriginator(turnOriginator(params)) {
		return
	}
	selected := promptctx.CollectExplicitSkillMentions(&promptctx.ExplicitSkillMentionOptions{
		Inputs: skillMentionInputsFromTurn(params),
		Skills: skills,
	})
	selectedRuntimeSkills := runtimeSkillMetadataFromSelectedEntries(entries, selected)
	if len(selectedRuntimeSkills) == 0 || !runtimeSkillsHaveMCPDependencies(selectedRuntimeSkills) {
		// Rust #66550: a mentioned skill without MCP dependencies must not
		// trigger a lookup of the session's MCP servers.
		return
	}
	missing := mcp.CollectMissingRuntimeDependencies(selectedRuntimeSkills, r.runtimeMCPServerConfigsForSkills(cfg))
	missing = r.unpromptedSkillMCPDependencies(threadID, missing)
	if len(missing) == 0 {
		return
	}
	install := skillMCPDependencyPromptAutoApproved(cfg, params)
	if !install && turnApprovalPolicyForTurn(cfg, params) == sandbox.ApprovalNever {
		// Rust 95aada11c4 (#38205): when the approval policy is `never`,
		// skip the prompt for missing skill MCP dependencies entirely (do not
		// prompt, do not install). Full-access auto-approval above still
		// installs without a prompt.
		return
	}
	if !install {
		question := ToolRequestUserInputQuestion{
			ID:       skillMCPDependencyPromptID,
			Header:   "Install MCP servers?",
			Question: "The following MCP servers are required by the selected skills but are not installed yet: " + mcp.FormatMissingRuntimeDependencies(missing) + ". Install them now?",
			Options: []ToolRequestUserInputOption{
				{Label: "Install", Description: "Install and enable the missing MCP servers in your global config."},
				{Label: "Continue anyway", Description: "Skip installation for now and do not show again for these MCP servers in this session."},
			},
		}
		// Rust #57207: this prompt has no owning direct tool invocation, so its
		// wait cannot be attributed and must invalidate the capture.
		r.invalidateTurnCriticalPath(threadID, turnID, turn.CriticalPathReasonUnattributedUserWait)
		var response ToolRequestUserInputResponse
		err := r.requireServerRequests().Request(ctx, ServerRequestToolUserInput, &ToolRequestUserInputParams{
			ThreadID:  threadID,
			TurnID:    turnID,
			ItemID:    "mcp-deps-" + turnID,
			Questions: []ToolRequestUserInputQuestion{question},
		}, &response)
		if err == nil {
			for _, answer := range response.Answers[skillMCPDependencyPromptID].Answers {
				if answer == "Install" {
					install = true
					break
				}
			}
		}
	}
	r.recordSkillMCPDependenciesPrompted(threadID, missing)
	if install {
		r.installSkillMCPDependencies(ctx, cfg, missing)
	}
}

// runtimeSkillsHaveMCPDependencies reports whether any selected skill declares an
// MCP dependency, using the same case-insensitive match as missing dependency
// collection (Rust #66550's `mcp_dependencies`).
func runtimeSkillsHaveMCPDependencies(skills []mcp.RuntimeSkillMetadata) bool {
	for _, skill := range skills {
		for _, dependency := range skill.Dependencies {
			if strings.EqualFold(dependency.Type, "mcp") {
				return true
			}
		}
	}
	return false
}
func runtimeSkillMetadataFromSelectedEntries(entries []SkillsListEntry, selected []promptctx.InstructionsSkillMetadata) []mcp.RuntimeSkillMetadata {
	selectedPaths := make(map[string]bool, len(selected))
	for _, skill := range selected {
		selectedPaths[skill.Path] = true
	}
	out := make([]mcp.RuntimeSkillMetadata, 0, len(entries))
	var walk func([]SkillsListEntry)
	walk = func(values []SkillsListEntry) {
		for _, entry := range values {
			if len(entry.Skills) > 0 {
				walk(entry.Skills)
				continue
			}
			if !entry.Enabled || !selectedPaths[entry.Path] || strings.TrimSpace(entry.Name) == "" || entry.Dependencies == nil {
				continue
			}
			dependencies := runtimeDependenciesFromSkillDependencies(entry.Dependencies)
			if len(dependencies) == 0 {
				continue
			}
			out = append(out, mcp.RuntimeSkillMetadata{
				Name:         entry.Name,
				Dependencies: dependencies,
			})
		}
	}
	walk(entries)
	for _, skill := range selected {
		if len(skill.Dependencies) == 0 {
			continue
		}
		dependencies := make([]mcp.RuntimeDependency, 0, len(skill.Dependencies))
		for _, dependency := range skill.Dependencies {
			dependencies = append(dependencies, mcp.RuntimeDependency{
				Type:      dependency.Type,
				Value:     dependency.Value,
				Transport: dependency.Transport,
				Command:   dependency.Command,
				URL:       dependency.URL,
			})
		}
		out = append(out, mcp.RuntimeSkillMetadata{Name: skill.Name, Dependencies: dependencies})
	}
	return out
}

func turnOriginator(params *turn.TurnStartParams) string {
	if params == nil {
		return ""
	}
	return params.Originator
}

func skillMCPFirstPartyOriginator(originator string) bool {
	return originator == "codex_cli_rs" || originator == "codex-tui" || originator == "codex_vscode" || strings.HasPrefix(originator, "Codex ")
}

func skillMCPDependencyPromptAutoApproved(cfg *config.Config, params *turn.TurnStartParams) bool {
	if turnApprovalPolicyForTurn(cfg, params) != sandbox.ApprovalNever {
		return false
	}
	cwd := turnCWD(params)
	profile, err := turnSandboxPermissionProfile(cfg, cwd, params)
	if err != nil || profile == nil || profile.Profile == nil {
		return false
	}
	return profile.Profile.Disabled || profile.Profile.SandboxPolicy != nil && profile.Profile.SandboxPolicy.HasFullDiskWriteAccess()
}

func (r *RuntimeRouter) unpromptedSkillMCPDependencies(threadID string, missing map[string]mcp.RuntimeServerConfig) map[string]mcp.RuntimeServerConfig {
	if len(missing) == 0 {
		return nil
	}
	r.skillMCPPromptMu.Lock()
	defer r.skillMCPPromptMu.Unlock()
	out := make(map[string]mcp.RuntimeServerConfig, len(missing))
	for name, server := range missing {
		key := threadID + "\x00" + mcp.CanonicalRuntimeServerKey(name, server)
		if _, prompted := r.skillMCPPrompted[key]; !prompted {
			out[name] = server
		}
	}
	return out
}

func (r *RuntimeRouter) recordSkillMCPDependenciesPrompted(threadID string, missing map[string]mcp.RuntimeServerConfig) {
	r.skillMCPPromptMu.Lock()
	defer r.skillMCPPromptMu.Unlock()
	if r.skillMCPPrompted == nil {
		r.skillMCPPrompted = map[string]struct{}{}
	}
	for name, server := range missing {
		key := threadID + "\x00" + mcp.CanonicalRuntimeServerKey(name, server)
		r.skillMCPPrompted[key] = struct{}{}
	}
}

func (r *RuntimeRouter) installSkillMCPDependencies(ctx context.Context, cfg *config.Config, missing map[string]mcp.RuntimeServerConfig) {
	if r == nil || r.services.Config == nil || len(missing) == 0 {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return
	}
	servers := map[string]any{}
	if existing, ok := read.Config["mcp_servers"].(map[string]any); ok {
		servers = cloneAnyMapAppserver(existing)
	}
	added := make(map[string]mcp.RuntimeServerConfig, len(missing))
	for name, server := range missing {
		if _, exists := servers[name]; exists {
			continue
		}
		value := map[string]any{"enabled": true}
		if server.Transport == "stdio" {
			value["command"] = server.Command
		} else {
			value["url"] = server.URL
		}
		servers[name] = value
		added[name] = server
	}
	if len(added) == 0 {
		return
	}
	if _, err := r.services.Config.WriteValue(&config.ConfigValueWriteParams{KeyPath: "mcp_servers", Value: servers, MergeStrategy: config.MergeReplace}); err != nil {
		return
	}
	if cfg.Values == nil {
		cfg.Values = map[string]any{}
	}
	cfg.Values["mcp_servers"] = servers
	if r.services.MCP != nil {
		codexHome := r.services.Config.CodexHome()
		for name, server := range added {
			r.services.MCP.SetServerConfig(name, &mcp.ServerConfig{Command: server.Command, URL: server.URL, Enabled: true, Required: false, CodexHome: codexHome})
		}
		openBrowser := r.services.BrowserOpen
		if openBrowser == nil {
			openBrowser = auth.OpenBrowser
		}
		for name := range added {
			supported, err := r.services.MCP.LoginOAuthDependency(ctx, &mcp.OAuthDependencyLoginOptions{
				Name: name,
				OpenBrowser: func(target string) error {
					err := openBrowser(target)
					if err != nil {
						slog.Warn("failed to open browser for MCP skill dependency OAuth login", "server", name, "url", target, "error", err)
					}
					return err
				},
			})
			if err != nil {
				slog.Warn("failed to login to MCP dependency", "server", name, "error", err)
			} else if supported {
				slog.Debug("completed OAuth login for MCP skill dependency", "server", name)
			}
		}
		r.services.MCP.Refresh()
	}
}

func runtimeDependenciesFromSkillDependencies(dependencies *SkillDependencies) []mcp.RuntimeDependency {
	if dependencies == nil {
		return nil
	}
	out := make([]mcp.RuntimeDependency, 0, len(dependencies.Tools))
	for _, tool := range dependencies.Tools {
		out = append(out, mcp.RuntimeDependency{
			Type:      tool.Type,
			Value:     tool.Value,
			Transport: tool.Transport,
			Command:   stringPtrValue(tool.Command),
			URL:       stringPtrValue(tool.URL),
		})
	}
	return out
}

// mcpResultBodyCaptureForTurn resolves this turn's permission to retain Apps
// connector result bodies (Rust TaskKind::Regular's begin_turn, #62392): the
// feature must be enabled, the session must hold a ChatGPT runtime credential,
// and the recorder keeps the bodies under the account that serves the turn.
func (r *RuntimeRouter) mcpResultBodyCaptureForTurn(cfg *config.Config, threadID string, turnID string) *turn.McpResultBodyCapture {
	if r == nil || cfg == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	// Rust ExecutedToolCalls::refresh records the feature itself on the recorder,
	// independently of whether this account may capture, because the
	// connector-only projection is driven by the feature (Rust #62392).
	passthrough := features.Enabled(cfg.FeatureSettings(), "connector_tool_result_passthrough")
	snapshot := r.requireAccount().AuthSnapshot()
	owner := model.ConnectorResultAuthOwner(snapshot)
	if recorder := r.executedToolCallRecorder(threadID); recorder != nil {
		recorder.SetIncludeGeneralMetadata(features.Enabled(cfg.FeatureSettings(), "executed_tool_call_metadata"))
		recorder.SetResultBodyPassthrough(passthrough)
		// A turn that cannot capture still clears any earlier store, so private
		// bytes never outlive the turn that captured them.
		recorder.BeginResultBodyTurn(strings.TrimSpace(turnID), owner, passthrough && owner != "")
	}
	if !passthrough || owner == "" {
		return nil
	}
	runtimeAuth := mcp.RuntimeAuthFromSnapshot(snapshot)
	return &turn.McpResultBodyCapture{
		Enabled:         true,
		SessionAuthMode: sessionAuthModeForResultBody(snapshot),
		RuntimeAuth:     resultBodyRuntimeAuthBinding(runtimeAuth),
	}
}

// sessionAuthModeForResultBody maps a stored auth mode onto the credential class
// the MCP layer reports (Rust AuthMode).
func sessionAuthModeForResultBody(snapshot *auth.AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	switch snapshot.Mode() {
	case "chatgpt":
		return string(mcp.SessionAuthChatGPT)
	case "chatgptAuthTokens":
		return string(mcp.SessionAuthChatGPTAuthTokens)
	default:
		return ""
	}
}

// resultBodyRuntimeAuthBinding projects the MCP layer's runtime credential onto
// the turn-side capture permission.
func resultBodyRuntimeAuthBinding(runtimeAuth *mcp.RuntimeAuth) *turn.RuntimeAuthBinding {
	if runtimeAuth == nil {
		return nil
	}
	return &turn.RuntimeAuthBinding{UsesCodexBackend: runtimeAuth.UsesCodexBackend}
}

func (r *RuntimeRouter) runtimeMCPServerConfigsForSkills(cfg *config.Config) map[string]mcp.RuntimeServerConfig {
	values := map[string]any{}
	if cfg != nil && cfg.Values != nil {
		values = cfg.Values
	}
	codexHome := ""
	if r != nil && r.services.Config != nil {
		codexHome = r.services.Config.CodexHome()
	}
	var runtimeAuth *mcp.RuntimeAuth
	if r != nil {
		runtimeAuth = mcp.RuntimeAuthFromSnapshot(r.requireAccount().AuthSnapshot())
		if runtimeAuth != nil && cfg != nil {
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(codexHome, cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go"))
		}
	}
	runtimeConfig := mcp.RuntimeConfigFromValuesWithAuthRequirementsAndBinding(values, codexHome, runtimeAuth, cfg.Requirements, cfg.CloudConfigBinding())
	runtimeConfig.ApplyHTTPHeadersHelperEnvGrants(cfg.HTTPHeadersHelperEnvGrants())
	out := make(map[string]mcp.RuntimeServerConfig, len(runtimeConfig.Servers))
	for name, registration := range runtimeConfig.Servers {
		config := registration.Config
		if !config.Enabled {
			continue
		}
		transport := "stdio"
		if strings.TrimSpace(config.URL) != "" {
			transport = "streamable_http"
		}
		out[name] = mcp.RuntimeServerConfig{
			Name:      name,
			Transport: transport,
			URL:       strings.TrimSpace(config.URL),
			Command:   strings.TrimSpace(config.Command),
			Args:      append([]string(nil), config.Args...),
			Enabled:   config.Enabled,
			Required:  config.Required,
		}
	}
	return out
}

type implicitShellSkillArgs struct {
	Cmd     string `json:"cmd"`
	Command string `json:"command"`
	CWD     string `json:"cwd,omitempty"`
	Workdir string `json:"workdir,omitempty"`
}

func (r *RuntimeRouter) implicitSkillInvocationEventProvider(threadID string, turnID string, modelID string, params *turn.TurnStartParams, skills []promptctx.InstructionsSkillMetadata) turn.ToolPostExecutionInputItems {
	if len(skills) == 0 {
		return nil
	}
	baseCWD := ""
	if params != nil {
		baseCWD = strings.TrimSpace(params.CWD)
	}
	if baseCWD == "" && r != nil {
		baseCWD = strings.TrimSpace(r.services.DefaultCWD)
	}
	productClientID := ""
	if params != nil {
		productClientID = params.Originator
	}
	fallbackReasoningEffort := ""
	if params != nil && params.Effort != nil {
		fallbackReasoningEffort = strings.TrimSpace(*params.Effort)
	}
	seen := map[string]bool{}
	state := r.skillTurnMetricsFor(threadID, turnID)
	for _, skill := range promptctx.CollectExplicitSkillMentions(&promptctx.ExplicitSkillMentionOptions{
		Inputs: skillMentionInputsFromTurn(params),
		Skills: skills,
	}) {
		if key := implicitSkillInvocationSeenKey(skill); key != "" {
			seen[key] = true
			state.markSeen(key)
		}
	}
	var mu sync.Mutex
	return func(ctx context.Context, invocation *tool.Invocation, output *tool.Output) []any {
		skill := implicitSkillForToolInvocation(skills, invocation, baseCWD)
		if skill == nil {
			return nil
		}
		if implicitSkillResourceReadInvocation(invocation) && (output == nil || !output.Success) {
			// Resource-backed implicit invocations are recorded only when the
			// main resource is successfully read (Rust #38066).
			return nil
		}
		key := implicitSkillInvocationSeenKey(*skill)
		if key == "" {
			return nil
		}
		mu.Lock()
		duplicate := seen[key]
		if !duplicate {
			seen[key] = true
		}
		mu.Unlock()
		if duplicate {
			return nil
		}
		if state != nil && !state.claimInvocation(key) {
			return nil
		}
		r.trackSkillInvocationEvent(ctx, threadID, turnID, modelID, productClientID, *skill, telemetry.SkillInvocationTypeImplicit)
		if state != nil {
			state.recordPlugin(skill.PluginID)
		} else {
			r.recordSkillTurnPluginUsage(threadID, turnID, skill.PluginID)
		}
		r.emitSkillInjectionMetric(
			threadID,
			turnID,
			skill.Name,
			"ok",
			skill.PluginID,
			modelID,
			r.skillTurnReasoningEffort(threadID, turnID, fallbackReasoningEffort),
			telemetry.SkillInvocationTypeImplicit,
		)
		return nil
	}
}

func implicitSkillForToolInvocation(skills []promptctx.InstructionsSkillMetadata, invocation *tool.Invocation, baseCWD string) *promptctx.InstructionsSkillMetadata {
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil
	}
	name := invocation.ToolName.Key()
	if name == "skills.read" {
		// Resource-backed skill reads (Rust #38066): match the requested
		// package to an executor/orchestrator skill catalog entry.
		var args struct {
			Package string `json:"package"`
		}
		if strings.TrimSpace(invocation.Payload.Arguments) == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &args); err != nil {
			return nil
		}
		pkg := strings.TrimSpace(args.Package)
		if pkg == "" {
			return nil
		}
		for i := range skills {
			skill := skills[i]
			if !isResourceBackedSkill(skill) {
				continue
			}
			if skill.PackageID == pkg || skill.ResourceID == pkg || skill.LocatorPath == pkg {
				return &skill
			}
		}
		return nil
	}
	if !tool.IsShellCommandToolName(invocation.ToolName) && name != "shell" {
		return nil
	}
	var args implicitShellSkillArgs
	if strings.TrimSpace(invocation.Payload.Arguments) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &args); err != nil {
		return nil
	}
	command := strings.TrimSpace(firstNonEmpty(args.Cmd, args.Command))
	if command == "" {
		return nil
	}
	workdir := implicitSkillWorkdir(baseCWD, firstNonEmpty(args.CWD, args.Workdir))
	if strings.TrimSpace(workdir) == "" {
		return nil
	}
	return promptctx.DetectImplicitSkillInvocationForCommand(skills, command, workdir)
}

func implicitSkillResourceReadInvocation(invocation *tool.Invocation) bool {
	return invocation != nil && invocation.ToolName.Key() == "skills.read"
}

func implicitSkillWorkdir(base string, override string) string {
	base = strings.TrimSpace(base)
	raw := strings.TrimSpace(override)
	if raw == "" {
		raw = base
	}
	if raw == "" {
		if cwd, err := os.Getwd(); err == nil {
			raw = cwd
		}
	}
	if raw == "" {
		return ""
	}
	if !filepath.IsAbs(raw) && base != "" {
		raw = filepath.Join(base, raw)
	}
	if absolute, err := filepath.Abs(raw); err == nil {
		raw = absolute
	}
	return filepath.Clean(raw)
}

func implicitSkillInvocationSeenKey(skill promptctx.InstructionsSkillMetadata) string {
	if isResourceBackedSkill(skill) {
		if id := strings.TrimSpace(firstNonEmpty(skill.ResourceID, skill.PackageID, skill.LocatorPath)); id != "" {
			return "resource:" + id
		}
		return ""
	}
	if skill.Path == "" || skill.Name == "" {
		return ""
	}
	return skillInvocationScope(skill.Scope) + ":" + skill.Path + ":" + skill.Name
}

func (r *RuntimeRouter) trackSkillInvocationEvent(ctx context.Context, threadID string, turnID string, modelID string, productClientID string, skill promptctx.InstructionsSkillMetadata, invokeType string) {
	// Rust #49689: emit the OTEL `codex.skill_invocation` log for every detected
	// invocation, independent of the analytics exporter.
	if r != nil {
		if sessionTelemetry := r.sessionTelemetryForThread(threadID); sessionTelemetry != nil {
			sessionTelemetry.SkillInvocation(ctx, telemetry.SkillInvocationEvent{
				TurnID:         turnID,
				SkillName:      skill.Name,
				Scope:          skillInvocationScope(skill.Scope),
				PluginID:       skill.PluginID,
				InvocationType: invokeType,
			})
		}
	}
	if r == nil || r.services.Analytics == nil || r.threadAnalyticsDisabled(threadID) {
		return
	}
	sink, ok := r.services.Analytics.(telemetry.SkillInvocationEventSink)
	if !ok {
		return
	}
	repoRoot, repoURL := skillInvocationRepo(skill.Path)
	scope := skillInvocationScope(skill.Scope)
	if isResourceBackedSkill(skill) {
		// Resource-backed skills (Rust #38066): stable fallback ID derived from
		// the main resource, provider-scoped, no repository context.
		repoRoot = ""
		repoURL = ""
	}
	sink.TrackSkillInvocationEvent(ctx, telemetry.SkillInvocationEventRequest{
		EventType: telemetry.SkillInvocationEventType,
		SkillID:   resourceOrHostSkillInvocationID(skill, repoURL, repoRoot),
		SkillName: skill.Name,
		EventParams: telemetry.SkillInvocationEventParams{
			TurnTrigger:     r.analyticsTurnTriggerForTurn(threadID, turnID),
			ProductClientID: stringPtrIfNotEmpty(productClientID),
			SkillScope:      stringPtrIfNotEmpty(scope),
			PluginID:        stringPtrIfNotEmpty(skill.PluginID),
			RemotePluginID:  stringPtrIfNotEmpty(skill.RemotePluginID),
			ThreadID:        stringPtrIfNotEmpty(threadID),
			TurnID:          stringPtrIfNotEmpty(turnID),
			VoiceSessionID:  stringPtrIfNotEmpty(r.voiceSessionIDForTurn(turnID)),
			InvokeType:      stringPtrIfNotEmpty(invokeType),
			ModelSlug:       stringPtrIfNotEmpty(modelID),
		},
	})
}

func skillInvocationScope(scope string) string {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "repo":
		return "repo"
	case "system":
		return "system"
	case "admin":
		return "admin"
	default:
		return "user"
	}
}

// skillInvocationRepo resolves the repository root and sanitized origin URL for
// a host skill, mirroring Rust git-utils `get_git_repo_root` plus the
// `get_git_origin_url` helper extracted by #49076. Only the origin URL is read;
// the commit hash and branch that skill analytics never uses are not collected.
func skillInvocationRepo(skillPath string) (string, string) {
	current := filepath.Dir(skillPath)
	for current != "" {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			repoURL, _ := utils.GitOriginURLFromDir(current)
			// Rust git-utils `get_git_origin_url` returns a `SanitizedGitUrl`, so
			// credentials embedded in the remote never reach skill analytics
			// (Rust #40713); mirrors acceptedLineRepoHashFromRemoteURL.
			if sanitized, err := gitutil.SanitizeGitURL(repoURL); err == nil {
				repoURL = sanitized
			}
			return current, repoURL
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return "", ""
}

func skillInvocationID(repoURL string, repoRoot string, skillPath string, skillName string) string {
	resolvedPath := skillPath
	if canonical, err := filepath.EvalSymlinks(skillPath); err == nil {
		resolvedPath = canonical
	}
	prefix := "personal"
	if repoURL != "" {
		prefix = "repo_" + repoURL
		if canonicalRoot, err := filepath.EvalSymlinks(repoRoot); err == nil {
			repoRoot = canonicalRoot
		}
		if relative, err := filepath.Rel(repoRoot, resolvedPath); err == nil {
			resolvedPath = relative
		}
	}
	rawID := prefix + "_" + strings.ReplaceAll(resolvedPath, "\\", "/") + "_" + skillName
	digest := sha1.Sum([]byte(rawID))
	return fmt.Sprintf("%x", digest)
}

func (r *RuntimeRouter) explicitSkillInputItems(threadID string, params *turn.TurnStartParams, skills []promptctx.InstructionsSkillMetadata) []any {
	return r.explicitSkillInputItemsForTurn(threadID, "", "", params, skills)
}

func (r *RuntimeRouter) explicitSkillInputItemsForTurn(threadID string, turnID string, modelID string, params *turn.TurnStartParams, skills []promptctx.InstructionsSkillMetadata) []any {
	return r.explicitSkillInputItemsForTurnWithProvider(context.Background(), threadID, turnID, modelID, nil, params, skills, nil)
}

func (r *RuntimeRouter) explicitSkillInputItemsForTurnWithProvider(ctx context.Context, threadID string, turnID string, modelID string, cfg *config.Config, params *turn.TurnStartParams, skills []promptctx.InstructionsSkillMetadata, executorProviders *skillprovider.Registry) []any {
	selected := promptctx.CollectExplicitSkillMentions(&promptctx.ExplicitSkillMentionOptions{
		Inputs: skillMentionInputsFromTurn(params),
		Skills: skills,
	})
	if len(selected) == 0 {
		return nil
	}
	items := make([]any, 0, len(selected))
	reasoningEffort := ""
	if params != nil && params.Effort != nil {
		reasoningEffort = strings.TrimSpace(*params.Effort)
	}
	reasoningEffort = r.skillTurnReasoningEffort(threadID, turnID, reasoningEffort)
	for _, skill := range selected {
		item, truncated, err := r.skillInstructionsInputItemWithProvider(threadID, skill, executorProviders)
		if err != nil {
			r.emitSkillInjectionMetric(threadID, turnID, skill.Name, "error", skill.PluginID, modelID, reasoningEffort, telemetry.SkillInvocationTypeExplicit)
			if r != nil {
				r.notify(NotificationWarning, &WarningNotification{
					ThreadID: stringPtrIfNotEmpty(threadID),
					Message:  fmt.Sprintf("Failed to load skill `%s`: %s", skill.Name, err),
				})
			}
			continue
		}
		r.emitSkillInjectionMetric(threadID, turnID, skill.Name, "ok", skill.PluginID, modelID, reasoningEffort, telemetry.SkillInvocationTypeExplicit)
		r.recordSkillTurnPluginUsage(threadID, turnID, skill.PluginID)
		if item != nil {
			items = append(items, item)
			if strings.EqualFold(strings.TrimSpace(skill.LocatorKind), "file") || strings.TrimSpace(skill.LocatorKind) == "" {
				productClientID := ""
				if params != nil {
					productClientID = params.Originator
				}
				r.trackSkillInvocationEvent(context.Background(), threadID, turnID, modelID, productClientID, skill, telemetry.SkillInvocationTypeExplicit)
			}
			if truncated && r != nil {
				r.notify(NotificationWarning, &WarningNotification{
					ThreadID: stringPtrIfNotEmpty(threadID),
					Message:  promptctx.SkillMainPromptTruncatedWarning(skill.Name),
				})
			}
		}
	}
	// Rust #45716: a connector named inside a skill's instructions joins the
	// thread's connector selection and is reported as a mention.
	r.rememberSkillDerivedAppMentions(ctx, threadID, turnID, modelID, cfg, params, items, skills)
	return items
}

func sanitizeMetricTagValue(value string) string {
	const maxLength = 256
	var builder strings.Builder
	for _, ch := range value {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || strings.ContainsRune("._-/", ch) {
			builder.WriteRune(ch)
		} else {
			builder.WriteByte('_')
		}
	}
	trimmed := strings.Trim(builder.String(), "_")
	hasASCIIAlphanumeric := false
	for _, ch := range trimmed {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			hasASCIIAlphanumeric = true
			break
		}
	}
	if trimmed == "" || !hasASCIIAlphanumeric {
		return "unspecified"
	}
	if len(trimmed) > maxLength {
		return trimmed[:maxLength]
	}
	return trimmed
}

func (r *RuntimeRouter) skillInstructionsInputItem(threadID string, skill promptctx.InstructionsSkillMetadata) (any, bool, error) {
	return r.skillInstructionsInputItemWithProvider(threadID, skill, nil)
}

func (r *RuntimeRouter) skillInstructionsInputItemWithProvider(threadID string, skill promptctx.InstructionsSkillMetadata, executorProviders *skillprovider.Registry) (any, bool, error) {
	contents := skill.Contents
	if strings.TrimSpace(contents) == "" {
		if strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), "orchestrator") {
			if r == nil || r.services.MCP == nil {
				return nil, false, errors.New("session MCP resource client is not configured")
			}
			read, err := r.readOrchestratorSkillResourceForRuntime(threadID, skill)
			if err != nil {
				return nil, false, err
			}
			contents = read
		} else if strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), string(skillprovider.SourceExecutor)) {
			providers := executorProviders
			if providers == nil {
				providers = r.executorSkillProviderForThread(threadID)
			}
			if providers == nil {
				return nil, false, errors.New("executor skill provider is not configured")
			}
			result, err := providers.Read(context.Background(), skillprovider.ReadRequest{
				Authority: skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: skill.AuthorityID},
				PackageID: skill.PackageID,
				Resource:  skill.ResourceID,
			})
			if err != nil {
				return nil, false, err
			}
			contents = result.Contents
		} else if strings.TrimSpace(skill.AuthorityKind) != "" {
			if r == nil || r.services.CustomSkills == nil {
				return nil, false, fmt.Errorf("%s skill provider is not configured", skill.AuthorityKind)
			}
			result, err := r.services.CustomSkills.Read(context.Background(), skillprovider.ReadRequest{
				Authority: skillprovider.Authority{Kind: skillprovider.SourceKind(skill.AuthorityKind), ID: skill.AuthorityID},
				PackageID: skill.PackageID,
				Resource:  skill.ResourceID,
			})
			if err != nil {
				return nil, false, err
			}
			contents = result.Contents
		} else {
			data, err := os.ReadFile(skill.Path)
			if err != nil {
				return nil, false, fmt.Errorf("failed to read host skill resource %s: %w", skill.Path, err)
			}
			contents = string(data)
		}
		if strings.TrimSpace(contents) == "" {
			return nil, false, nil
		}
	}
	renderPath := firstNonEmpty(skill.LocatorPath, skill.Path)
	name := skill.Name
	truncated := false
	if promptctx.SkillPromptContentsBounded(skill) {
		name, renderPath, contents, truncated = promptctx.TruncateSkillInstructionFields(skill.Name, renderPath, contents)
	}
	var fragment *contextfrag.SkillInstructions
	if strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), string(skillprovider.SourceExecutor)) && !skill.AllowsImplicitInvocation() {
		fragment = contextfrag.NewSkillInstructionsWithExecutorResourceAccess(name, renderPath, contents, &contextfrag.ExecutorSkillResourceAccess{
			AuthorityID:  skill.AuthorityID,
			Package:      skill.PackageID,
			MainResource: skill.ResourceID,
		})
	} else {
		fragment = contextfrag.NewSkillInstructions(name, renderPath, contents)
	}
	rendered := contextfrag.Render(fragment)
	return buildRenderedMessage(rendered), truncated, nil
}

func skillMentionInputsFromTurn(params *turn.TurnStartParams) []promptctx.SkillMentionInput {
	if params == nil {
		return nil
	}
	inputs := make([]promptctx.SkillMentionInput, 0, len(params.Input)+1)
	if strings.TrimSpace(params.Prompt) != "" {
		inputs = append(inputs, promptctx.SkillMentionInput{Type: "text", Text: params.Prompt})
	}
	for _, input := range params.Input {
		inputs = append(inputs, promptctx.SkillMentionInput{
			Type: input.Type,
			Text: input.Text,
			Name: input.Name,
			Path: input.Path,
		})
	}
	return inputs
}

// buildRenderedMessage converts one rendered context fragment into a response
// message while keeping every typed content item and its positional
// classification (Rust context_manager::build_rendered_message, #40184).
func (r *RuntimeRouter) initialContextSessionItemsForTurn(turnID string, items []any, createdAt time.Time) ([]session.Item, error) {
	if len(items) == 0 {
		return nil, nil
	}
	// The fresh-window context is skills + permissions in one developer message
	// followed by one environment context user message. Exclude tool catalog
	// declarations (which have their own persistence path) and entries already
	// persisted by per-section session items.
	out := make([]session.Item, 0, len(items))
	for index, rawItem := range items {
		raw, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		role := strings.TrimSpace(stringFromAny(raw["role"]))
		text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
		if text == "" {
			continue
		}
		if role != "developer" && role != "user" {
			continue
		}
		if !inputItemLooksLikeInitialContext(role, text) {
			continue
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		metadata := appTurnMetadata(turnID, map[string]any{"hiddenFromThread": true, "responseOnly": true})
		out = append(out, session.Item{
			ID:        fmt.Sprintf("initial-context-%s-%d", safeIdentifier(turnID), index+1),
			Type:      "message",
			Role:      role,
			Text:      text,
			Content:   []session.ContentPart{{Type: defaultSessionContentTypeForRole(role), Text: text}},
			CreatedAt: createdAt,
			Data:      map[string]any{"hiddenFromThread": true, "responseOnly": true},
			Metadata:  metadata,
			Raw:       encoded,
		})
	}
	return out, nil
}

func inputItemLooksLikeInitialContext(role, text string) bool {
	if role == "developer" {
		return strings.Contains(text, "<skills_instructions>") || strings.Contains(text, "<permissions instructions>") || strings.Contains(text, "<environment_context>")
	}
	return strings.Contains(text, "<environment_context>")
}

func buildRenderedMessage(rendered *contextfrag.RenderedFragment) any {
	if rendered == nil {
		return nil
	}
	role := strings.TrimSpace(rendered.Role)
	if role == "" {
		role = contextfrag.RoleUser
	}
	content := make([]map[string]any, 0, max(1, len(rendered.ContentItems)))
	if len(rendered.ContentItems) > 0 {
		for _, item := range rendered.ContentItems {
			content = append(content, item.Wire())
		}
	} else if strings.TrimSpace(rendered.Content) != "" {
		content = append(content, map[string]any{
			"type": "input_text",
			"text": rendered.Content,
		})
	}
	if len(content) == 0 {
		return nil
	}
	item := map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
	// Preserve the harness-owned content classification as message metadata
	// (mirrors Rust `content_item_kinds` from the 2026-08-23 sync25 batch).
	if kind := strings.TrimSpace(rendered.ContentKind); kind != "" {
		kinds := make([]string, len(content))
		for i := range kinds {
			kinds[i] = kind
		}
		item["internal_chat_message_metadata_passthrough"] = map[string]any{
			"content_item_kinds": kinds,
		}
	}
	return item
}

func (r *RuntimeRouter) skillContextWindowForTurn(cfg *config.Config, params *turn.TurnStartParams) int64 {
	modelID := firstNonEmpty(turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	if strings.TrimSpace(modelID) == "" {
		return 0
	}
	// Rust #44202: the skill catalog budget reads the captured step model's
	// resolved context window (context_window, else max_context_window) before
	// the configured override, so a mid-turn model switch re-budgets the catalog.
	// The override in question is the session's: the thread captures the model
	// info overrides when it is created, so a turn-local
	// `model_context_window` never re-budgets the catalog by itself.
	info := r.modelInfoForRuntimeWithConfig(modelID, r.skillCatalogSessionConfigForTurn(cfg, params))
	if info == nil {
		return 0
	}
	contextWindow, ok := info.ResolvedContextWindow()
	if !ok {
		return 0
	}
	return contextWindow
}

func (r *RuntimeRouter) includeSkillsUsageInstructionsForTurn(cfg *config.Config, params *turn.TurnStartParams) bool {
	modelID := firstNonEmpty(turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
	return info != nil && info.IncludeSkillsUsageInstructions
}

func contextPluginSummaries(capabilities []plugin.CapabilitySummary) []contextfrag.PluginSummary {
	out := make([]contextfrag.PluginSummary, 0, len(capabilities))
	for _, capability := range capabilities {
		name := firstNonEmpty(capability.ConfigName, capability.Name)
		if strings.TrimSpace(name) == "" {
			continue
		}
		out = append(out, contextfrag.PluginSummary{
			ConfigName:  name,
			DisplayName: firstNonEmpty(capability.DisplayName, capability.Name, capability.ConfigName),
			HasSkills:   capability.HasSkills,
		})
	}
	return out
}

func pluginUserInputFromTurn(params *turn.TurnStartParams) []plugin.UserInput {
	if params == nil {
		return nil
	}
	input := make([]plugin.UserInput, 0, len(params.Input)+1)
	if strings.TrimSpace(params.Prompt) != "" {
		input = append(input, plugin.UserInput{Type: "text", Text: params.Prompt})
	}
	for _, item := range params.Input {
		input = append(input, plugin.UserInput{
			Type: item.Type,
			Text: item.Text,
			Path: item.Path,
		})
	}
	return input
}

func appBaseInstructionsForConfig(cfg *config.Config) (string, error) {
	if path := stringConfigValue(cfg, "model_instructions_file"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("failed to read model instructions file %s: %w", path, err)
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "", fmt.Errorf("model instructions file is empty: %s", path)
		}
		return text, nil
	}
	return stringConfigValue(cfg, "instructions"), nil
}

func modelConfigForAppTurn(cfg *config.Config) *model.ModelsManagerConfig {
	out := &model.ModelsManagerConfig{}
	if cfg != nil {
		out.Personality = stringConfigValue(cfg, "personality")
		out.ModelContextWindow = int64(intFromAny(cfg.Values["model_context_window"]))
		out.ModelAutoCompactTokenLimit = int64(intFromAny(cfg.Values["model_auto_compact_token_limit"]))
	}
	return out
}

// modelUsesBundledInstructions reports whether the model's instruction template
// is the bundled prompt rather than a catalog-owned template. Rust #41744 only
// strips planning guidance from Codex-owned text.
func modelUsesBundledInstructions(info *model.ModelInfo) bool {
	return info == nil || info.ModelMessages == nil || strings.TrimSpace(info.ModelMessages.InstructionsTemplate) == ""
}

func appPersonalityForTurn(cfg *config.Config, params *turn.TurnStartParams) string {
	if params != nil && params.Personality != nil {
		return strings.TrimSpace(*params.Personality)
	}
	return stringConfigValue(cfg, "personality")
}

func turnParamModel(params *turn.TurnStartParams) string {
	if params == nil {
		return ""
	}
	return strings.TrimSpace(params.Model)
}

func turnBaseInstructions(params *turn.TurnStartParams) string {
	if params == nil || params.BaseInstructions == nil {
		return ""
	}
	return strings.TrimSpace(*params.BaseInstructions)
}

func turnCWD(params *turn.TurnStartParams) string {
	if params == nil {
		return ""
	}
	return strings.TrimSpace(params.CWD)
}

func stringConfigValue(cfg *config.Config, key string) string {
	if cfg == nil || cfg.Values == nil {
		return ""
	}
	value, ok := cfg.Values[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func appIncludeTimingMetrics(cfg *config.Config) bool {
	return boolConfigValue(cfg, "include_timing_metrics") ||
		boolConfigValue(cfg, "includeTimingMetrics") ||
		boolConfigValue(cfg, "responsesapi_include_timing_metrics") ||
		boolConfigValue(cfg, "responsesapiIncludeTimingMetrics")
}

// appCyberAccessProgramForTurn mirrors Rust's turn-context construction
// (session/turn_context.rs, #44893): the per-turn selection is recorded only when
// the turn's provider is the OpenAI provider, and an unknown app-server value has
// no core program. Omission preserves the backend's automatic behavior.
func appCyberAccessProgramForTurn(params *turn.TurnStartParams, providerID string) string {
	if params == nil {
		return ""
	}
	// A client-started turn selects with the app-server wire value; an internally
	// started turn (a spawned or continued subagent) already carries the
	// initiating turn's resolved core program (Rust #44893).
	program := ""
	if params.CyberAccessProgram != nil {
		program = params.CyberAccessProgram.CoreValue()
	}
	if program == "" {
		program = strings.TrimSpace(params.CoreCyberAccessProgram)
	}
	if program == "" || strings.TrimSpace(providerID) != model.OpenAIProviderID {
		return ""
	}
	return program
}

// appCyberAccessProgramForTurnPointer fixes the current turn's program for a
// compaction attempt. The pointer is always non-nil: an empty value means the
// turn selected no program, which must not fall back to another turn's
// selection (Rust #48224).
func appCyberAccessProgramForTurnPointer(params *turn.TurnStartParams, providerID string) *string {
	program := appCyberAccessProgramForTurn(params, providerID)
	return &program
}

// appStringPointer returns a pointer to value, so an explicitly absent value is
// distinguishable from "not fixed" (see runtimeCompactRequest.CyberAccessProgram).
func appStringPointer(value string) *string { return &value }

func (r *RuntimeRouter) appServiceTierForTurn(cfg *config.Config, params *turn.TurnStartParams, modelID string) string {
	originator := ""
	if params != nil {
		originator = params.Originator
	}
	if params != nil && params.ServiceTierForTurn != nil {
		// Rust applies TurnStartOptions.service_tier to the turn's settings copy
		// after persisting the thread settings, so a per-turn override wins for
		// this turn without changing the thread's tier (turn_context.rs).
		info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
		return model.ServiceTierForSelectedRequest(info, stringPtrValue(params.ServiceTierForTurn))
	}
	settings := map[string]bool{}
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	requested := ""
	if params != nil {
		if params.ServiceTierSet && params.ServiceTier == nil {
			requested = model.ServiceTierDefaultRequestValue
		} else if params.ServiceTier != nil {
			requested = stringPtrValue(params.ServiceTier)
		}
		if params.ServiceTierSet || params.ServiceTier != nil {
			info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
			return model.ServiceTierForSelectedRequest(info, requested)
		}
	}
	value := firstNonEmpty(
		stringConfigValue(cfg, "service_tier"),
		stringConfigValue(cfg, "serviceTier"),
	)
	if value == "" {
		return ""
	}
	info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
	// Rust #46230/#51253: a configured flex tier survives policy changes, while
	// Fast and Ultra Fast each follow their own feature gate.
	return model.ServiceTierForConfiguredRequest(info, value, settings)
}

func boolConfigValue(cfg *config.Config, key string) bool {
	if cfg == nil || cfg.Values == nil {
		return false
	}
	switch value := cfg.Values[key].(type) {
	case bool:
		return value
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "1", "yes", "on":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func defaultModelForAppTurn() string {
	manager := model.NewBundledModelsManager()
	return manager.GetDefaultModel("", true, model.RefreshOffline)
}

func (r *RuntimeRouter) modelSupportsParallelToolCalls(modelID string, originator string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	info := r.requireModels().Info(&model.ModelInfoReadParams{Model: modelID, Originator: originator})
	// Rust build_prompt always sets `parallel_tool_calls: true` and the request
	// applies only the responses-lite gate (client.rs: `prompt.parallel_tool_calls
	// && !model_info.use_responses_lite`); the catalog carries no such flag.
	return info != nil && !info.UseResponsesLite
}

func (r *RuntimeRouter) modelInfoForRuntime(modelID string) *model.ModelInfo {
	return r.modelInfoForRuntimeWithConfig(modelID, nil)
}

func (r *RuntimeRouter) modelInfoForRuntimeWithConfig(modelID string, cfg *config.Config) *model.ModelInfo {
	return r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, "")
}

func (r *RuntimeRouter) modelInfoForRuntimeWithConfigAndOriginator(modelID string, cfg *config.Config, originator string) *model.ModelInfo {
	if strings.TrimSpace(modelID) == "" {
		return nil
	}
	return r.modelInfoForRuntimeWithModelsConfigAndOriginator(modelID, cfg, modelConfigForAppTurn(cfg), originator)
}

func (r *RuntimeRouter) modelInfoForRuntimeWithModelsConfig(modelID string, cfg *config.Config, modelConfig *model.ModelsManagerConfig) *model.ModelInfo {
	return r.modelInfoForRuntimeWithModelsConfigAndOriginator(modelID, cfg, modelConfig, "")
}

func (r *RuntimeRouter) modelInfoForRuntimeWithModelsConfigAndOriginator(modelID string, cfg *config.Config, modelConfig *model.ModelsManagerConfig, originator string) *model.ModelInfo {
	if strings.TrimSpace(modelID) == "" {
		return nil
	}
	var values map[string]any
	if cfg != nil {
		values = cfg.Values
	}
	if catalog := model.ModelsCatalogFromConfigValues(values); catalog != nil {
		info := model.NewStaticModelsManager(*catalog).GetModelInfo(modelID, modelConfig)
		return &info
	}
	if manager := r.modelsManagerForConfig(cfg); manager != nil {
		info := model.ModelsManagerForOriginator(manager, originator).GetModelInfo(modelID, modelConfig)
		return &info
	}
	return r.requireModels().Info(&model.ModelInfoReadParams{Model: modelID, Config: modelConfig, Originator: originator})
}

// catalogModelForRuntimeWithModelsConfigAndOriginator resolves the metadata
// together with its catalog origin (Rust #58361). Callers that snapshot model
// metadata into a runtime config use this form so provenance survives config
// overrides and later catalog refreshes.
func (r *RuntimeRouter) catalogModelForRuntimeWithModelsConfigAndOriginator(modelID string, cfg *config.Config, modelConfig *model.ModelsManagerConfig, originator string) *model.CatalogModel {
	if strings.TrimSpace(modelID) == "" {
		return nil
	}
	var values map[string]any
	if cfg != nil {
		values = cfg.Values
	}
	if catalog := model.ModelsCatalogFromConfigValues(values); catalog != nil {
		resolved := model.NewStaticModelsManager(*catalog).GetCatalogModel(modelID, modelConfig)
		return &resolved
	}
	if manager := r.modelsManagerForConfig(cfg); manager != nil {
		resolved := model.ModelsManagerForOriginator(manager, originator).GetCatalogModel(modelID, modelConfig)
		return &resolved
	}
	return r.requireModels().CatalogInfo(&model.ModelInfoReadParams{Model: modelID, Config: modelConfig, Originator: originator})
}

// catalogModelForAppTurn is modelInfoForAppTurn with the catalog origin kept.
func (r *RuntimeRouter) catalogModelForAppTurn(modelID string, cfg *config.Config, params *turn.TurnStartParams) *model.CatalogModel {
	if strings.TrimSpace(modelID) == "" {
		return nil
	}
	modelConfig := modelConfigForAppTurn(cfg)
	modelConfig.Personality = appPersonalityForTurn(cfg, params)
	originator := ""
	if params != nil {
		originator = params.Originator
	}
	return r.catalogModelForRuntimeWithModelsConfigAndOriginator(modelID, cfg, modelConfig, originator)
}

func catalogModelOrigin(catalog *model.CatalogModel) model.ModelOrigin {
	if catalog == nil {
		return ""
	}
	return catalog.Origin
}

// maybeEmitModelMetadataWarning mirrors Rust's
// Session::maybe_emit_model_warnings_for_turn: a model whose metadata was
// synthesized because no catalog entry matched emits one warning per turn, and
// the TUI hides repeats for the same slug (WarningDisplayState::should_display).
func (r *RuntimeRouter) maybeEmitModelMetadataWarning(threadID string, runConfig *appTurnRunConfig) {
	if r == nil || runConfig == nil || runConfig.ModelInfo == nil {
		return
	}
	if runConfig.ModelOrigin != model.ModelOriginSynthetic && !runConfig.ModelInfo.UsedFallbackModelMetadata {
		return
	}
	slug := strings.TrimSpace(runConfig.ModelInfo.Slug)
	if slug == "" {
		slug = strings.TrimSpace(runConfig.Model)
	}
	if slug == "" {
		return
	}
	r.notify(NotificationWarning, &WarningNotification{
		ThreadID: stringPtrIfNotEmpty(threadID),
		Message: fmt.Sprintf(
			"Model metadata for `%s` not found. Defaulting to fallback metadata; this can degrade performance and cause issues.",
			slug,
		),
	})
}

// modelInfoForAppTurn resolves a model with the turn's personality selection
// folded into the models-manager config, so an explicit `personality = "none"`
// opt-out strips the baked personality section (Rust #44946).
func (r *RuntimeRouter) modelInfoForAppTurn(modelID string, cfg *config.Config, params *turn.TurnStartParams) *model.ModelInfo {
	if strings.TrimSpace(modelID) == "" {
		return nil
	}
	modelConfig := modelConfigForAppTurn(cfg)
	modelConfig.Personality = appPersonalityForTurn(cfg, params)
	originator := ""
	if params != nil {
		originator = params.Originator
	}
	return r.modelInfoForRuntimeWithModelsConfigAndOriginator(modelID, cfg, modelConfig, originator)
}

// modelInfoForRuntimeWithPersonality resolves a model with only the personality
// selection folded in, mirroring the models-manager personality opt-out without
// changing any other effective config.
func (r *RuntimeRouter) modelInfoForRuntimeWithPersonality(modelID string, cfg *config.Config, personality string, originator string) *model.ModelInfo {
	modelConfig := modelConfigForAppTurn(cfg)
	modelConfig.Personality = strings.TrimSpace(personality)
	return r.modelInfoForRuntimeWithModelsConfigAndOriginator(modelID, cfg, modelConfig, originator)
}

// historyIngestRequestedForTurn mirrors Rust's with_window_and_fork_metadata:
// the turn's effective token-budget config asks the backend to ingest the
// request when the history-notes extension is enabled, including the
// experimental-context activation. Rust #69017 shares the same
// `Config::history_notes_enabled` gate with the tools and prompt context.
func (r *RuntimeRouter) historyIngestRequestedForTurn(cfg *config.Config, params *turn.TurnStartParams) bool {
	return r.historyNotesSelectionForTurn(cfg, params).History
}

func (r *RuntimeRouter) modelUsesResponsesLite(modelID string) bool {
	info := r.modelInfoForRuntime(modelID)
	return info != nil && info.UseResponsesLite
}

// userInputResponseItemID mirrors Rust #57538/#70194's admitted user input
// identity: a core-assigned UUID becomes the reserved `msg_input_<uuid>` id.
// A missing admission UUID has no Responses identity; an unadmitted caller
// must not mint a second identity at projection time.
func userInputResponseItemID(admittedUUID string) string {
	if trimmed := strings.TrimSpace(admittedUUID); trimmed != "" {
		return protocol.AdmittedUserInputItemID(trimmed)
	}
	return ""
}

// AdmittedToolOutputResponseItemID returns the core-assigned `fco_<uuidv7>`
// identity for the live turn whose standalone toolOutput lives in params.
func (r *RuntimeRouter) AdmittedToolOutputResponseItemID(params *turn.TurnStartParams) string {
	if r == nil || params == nil || params.ToolOutput == nil || r.services.Turns == nil {
		return ""
	}
	return strings.TrimSpace(r.services.Turns.AdmittedToolOutputResponseItemID(params))
}

func toolOutputResponseItemIDFromTurnStartWithService(params *turn.TurnStartParams, turns *turn.TurnService) string {
	if params == nil || params.ToolOutput == nil {
		return ""
	}
	if turns != nil {
		if id := strings.TrimSpace(turns.AdmittedToolOutputResponseItemID(params)); id != "" {
			return id
		}
	}
	return strings.TrimSpace(params.ToolOutputResponseItemID)
}

// newTurnItemUUID mirrors Rust's ThreadContextIds::next_turn_item_id: turn
// items always carry a UUIDv7, independent of the Responses id allocator.
func newTurnItemUUID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// unadmittedUserInputResponseItemID preserves the legacy generated `msg_<uuid>`
// shape for projections that are intentionally outside turn admission (for
// example a saved realtime transcript chunk).
func unadmittedUserInputResponseItemID() string {
	if id, err := uuid.NewV7(); err == nil {
		return "msg_" + id.String()
	}
	return "msg_" + uuid.NewString()
}

func userItemUUIDFromTurnStart(params *turn.TurnStartParams) string {
	if params == nil {
		return ""
	}
	return params.AdmittedUserItemUUID
}

func userItemUUIDFromTurnStartWithService(params *turn.TurnStartParams, turns *turn.TurnService) string {
	if params == nil {
		return ""
	}
	if turns != nil {
		return strings.TrimSpace(turns.AdmittedUserItemUUID(params))
	}
	return strings.TrimSpace(params.AdmittedUserItemUUID)
}

func userItemUUIDFromTurnSteer(params *turn.TurnSteerParams) string {
	if params == nil {
		return ""
	}
	return params.AdmittedUserItemUUID
}

func appTurnMetadata(turnID string, extra map[string]any) map[string]any {
	metadata := map[string]any{"turnId": turnID}
	for key, value := range extra {
		if value != nil && value != "" {
			metadata[key] = value
		}
	}
	return metadata
}

func sessionItemFromTurnSteer(params *turn.TurnSteerParams) (session.Item, bool) {
	if params == nil {
		return session.Item{}, false
	}
	text := firstNonEmpty(strings.TrimSpace(params.Prompt), turnUserInputsText(params.Input))
	content := sessionContentFromTurnUserInputs(params.Input)
	if strings.TrimSpace(text) == "" && len(content) == 0 {
		return session.Item{}, false
	}
	now := time.Now().UTC()
	// Rust #70194: the core-assigned admission UUID is both the bare UI item id
	// and, with the reserved prefix, the Responses message id. Client IDs remain
	// correlation metadata so identical steers never collide.
	admittedUUID := userItemUUIDFromTurnSteer(params)
	itemID := admittedUUID
	if itemID == "" {
		itemID = "steer-" + safeIdentifier(params.ExpectedTurnID) + "-" + safeIdentifier(fmt.Sprintf("%d", now.UnixNano()))
	}
	responseItemID := userInputResponseItemID(admittedUUID)
	metadata := appTurnMetadata(params.ExpectedTurnID, map[string]any{
		"clientId":            params.ClientUserMessageID,
		"client_user_message": params.ClientUserMessageID,
		"steered":             true,
	})
	if len(params.AdditionalContext) > 0 {
		metadata["additionalContext"] = additionalContextMetadata(params.AdditionalContext)
	}
	data := runtimeUserInputThreadItemData(params.Prompt, params.Input)
	if params.RealtimeHandoffProvenance != nil {
		data = attachRealtimeProvenance(data, withRealtimeHandoffTurn(params.RealtimeHandoffProvenance, params.ExpectedTurnID))
	}
	return session.Item{
		ID:             itemID,
		ResponseItemID: responseItemID,
		Type:           "message",
		Role:           "user",
		Text:           text,
		Content:        content,
		CreatedAt:      now,
		Data:           data,
		Metadata:       metadata,
	}, true
}

func (r *RuntimeRouter) inputItemsFromTurnSteer(params *turn.TurnSteerParams, noticeEnabled bool) ([]any, []additionalContextToolOutput) {
	if params == nil {
		return nil, nil
	}
	// Rust #57279: context items (including agent-namespaced tool outputs) are
	// emitted before the steered user input.
	developer, additionalItems, persisted := r.mergeAdditionalContext(params.ThreadID, params.AdditionalContext, r.turnSteerAdditionalContextToolOutputs(params.ThreadID))
	items := append([]any{}, additionalItems...)
	if instructions := strings.Join(nonEmpty(developer), "\n\n"); instructions != "" {
		items = append(items, map[string]any{
			"type": "message",
			"role": "developer",
			"content": []map[string]any{{
				"type": "input_text",
				"text": instructions,
			}},
		})
	}
	if item := userMessageInputItemFromTurnUserInputs(params.Prompt, params.Input, userInputResponseItemID(userItemUUIDFromTurnSteer(params))); item != nil {
		prepared := prepareSteerUserMessageItem(item)
		items = append(items, prepared[0])
		if noticeEnabled && len(prepared) > 1 {
			items = append(items, prepared[1])
		}
	}
	return items, persisted
}

// turnSteerAdditionalContextToolOutputs reports whether a steer should deliver
// untrusted additional context as tool outputs (Rust features.untrusted_as_tool_output).
func (r *RuntimeRouter) turnSteerAdditionalContextToolOutputs(threadID string) bool {
	if r == nil {
		return false
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err != nil || cfg == nil {
		return false
	}
	return additionalContextToolOutputsEnabled(cfg)
}

// prepareSteerUserMessageItem runs the image-preparation pipeline over a steer
// user message item and returns the prepared message plus, when a resize
// happened, the resize-notice developer fragment. The caller decides whether to
// include the notice based on the image_resize_notice feature (mirroring Rust
// prepare_response_items).
func prepareSteerUserMessageItem(item any) []any {
	message, ok := item.(map[string]any)
	if !ok {
		return []any{item}
	}
	content, _ := message["content"].([]map[string]any)
	prepared, resized := prepareUserMessageContentImages(content)
	message["content"] = prepared
	if len(resized) == 0 {
		return []any{message}
	}
	noticeImages := make([]contextfrag.ResizedImage, 0, len(resized))
	for _, resize := range resized {
		noticeImages = append(noticeImages, contextfrag.ResizedImage{
			ImageNumber:    resize.ImageNumber,
			ImageCount:     resize.ImageCount,
			SourceWidth:    int(resize.SourceWidth),
			SourceHeight:   int(resize.SourceHeight),
			PreparedWidth:  int(resize.PreparedWidth),
			PreparedHeight: int(resize.PreparedHeight),
		})
	}
	fragment := contextfrag.NewImageResizeNotice(contextfrag.ImageResizeNoticeSourceUserMessage, noticeImages)
	rendered := contextfrag.Render(fragment)
	notice := map[string]any{
		"type": "message",
		"role": "developer",
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
	return []any{message, notice}
}

func userMessageInputItemFromTurnUserInputs(prompt string, inputs []turn.TurnUserInput, responseItemID ...string) any {
	content := inputContentFromTurnUserInputs(prompt, inputs)
	if len(content) == 0 {
		return nil
	}
	item := map[string]any{
		"type":    "message",
		"role":    "user",
		"content": content,
	}
	if len(responseItemID) > 0 && strings.TrimSpace(responseItemID[0]) != "" {
		// Rust #57538: the admitted user input keeps its Responses item id.
		item["id"] = strings.TrimSpace(responseItemID[0])
	}
	// Annotate the user message with harness-owned content kinds aligned with its
	// content entries (mirrors Rust Session::response_item_from_user_input #40196:
	// user.text / user.image / user.audio written into content_item_kinds).
	if kinds := userContentItemKinds(content); len(kinds) > 0 {
		item["internal_chat_message_metadata_passthrough"] = map[string]any{
			"content_item_kinds": kinds,
		}
	}
	return item
}

// userContentItemKinds maps the user message content blocks to the harness-owned
// content-item classification (Rust ContentItemKind):
// input_image -> user.image, input_audio -> user.audio, otherwise user.text.
func userContentItemKinds(content []map[string]any) []string {
	kinds := make([]string, 0, len(content))
	for _, block := range content {
		blockType, _ := block["type"].(string)
		switch strings.TrimSpace(blockType) {
		case "input_image":
			kinds = append(kinds, "user.image")
		case "input_audio":
			kinds = append(kinds, "user.audio")
		default:
			kinds = append(kinds, "user.text")
		}
	}
	return kinds
}

// standaloneToolOutputInputItem builds a standalone function_call_output model
// input item from a turn/start toolOutput (Rust #41002). The model-facing
// ResponseItem carries only id, type, name, optional namespace, and output.
// kind, is_steer, retain and harness metadata stay on the display item.
func standaloneToolOutputInputItem(output *turn.TurnToolOutput, _ bool) any {
	return standaloneToolOutputInputItemWithID(output, "")
}

func standaloneToolOutputInputItemWithID(output *turn.TurnToolOutput, responseItemID string) any {
	if output == nil {
		return nil
	}
	item := map[string]any{
		"type":   "function_call_output",
		"name":   output.Name,
		"output": output.Output.WireValue(),
	}
	if id := strings.TrimSpace(responseItemID); id != "" {
		item["id"] = id
	}
	if namespace := strings.TrimSpace(output.Namespace); namespace != "" {
		item["namespace"] = namespace
	}
	return item
}

// standaloneToolOutputSessionItem projects a standalone toolOutput into one
// session item: model-visible Raw without request-irrelevant annotations and
// display Data carrying kind / isSteer / retention sidecar fields.
func standaloneToolOutputSessionItem(turnID string, output *turn.TurnToolOutput, responseItemID string, retainClientToolOutputs bool, createdAt time.Time) session.Item {
	if output == nil {
		return session.Item{}
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	name := strings.TrimSpace(output.Name)
	namespace := strings.TrimSpace(output.Namespace)
	responseID := strings.TrimSpace(responseItemID)
	rawPayload := standaloneToolOutputInputItemWithID(output, responseID)
	raw, _ := json.Marshal(rawPayload)
	wireOutput := output.Output.WireValue()
	data := map[string]any{
		"name":   name,
		"output": wireOutput,
	}
	if namespace != "" {
		data["namespace"] = namespace
	}
	if kind := output.KindValue(); kind != "" {
		data["kind"] = kind
	}
	if output.Retain && retainClientToolOutputs && name != "" {
		data["harness_metadata"] = json.RawMessage(`{"retain_across_windows":true}`)
	}
	return session.Item{
		ID:             firstNonEmpty(responseID, "tool-output-"+safeIdentifier(turnID)),
		ResponseItemID: responseID,
		Type:           "function_call_output",
		Name:           name,
		Namespace:      namespace,
		Text:           toolOutputBodyText(output.Output),
		CreatedAt:      createdAt,
		Data:           data,
		Metadata:       appTurnMetadata(turnID, nil),
		Raw:            raw,
	}
}

// toolOutputBodyText is the lossy display text of a FunctionCallOutputBody:
// input_text segments joined with newlines; images, audio and encrypted items
// are ignored (Rust function_call_output_content_items_to_text).
func toolOutputBodyText(body turn.TurnToolOutputBody) string {
	if body.Items == nil {
		return body.Text
	}
	segments := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		if item.Type != "" && item.Type != "input_text" {
			continue
		}
		if strings.TrimSpace(item.Text) == "" {
			continue
		}
		segments = append(segments, item.Text)
	}
	return strings.Join(segments, "\n")
}

// preparedUserMessageInputItem builds the user message input item and runs the
// Rust image-preparation pipeline (eventmap.PrepareImagePrepContentWithNotices)
// over its image content. When the image_resize_notice feature is enabled and
// at least one image was resized, a developer message carrying the
// ImageResizeNotice fragment is returned as the second value, mirroring Rust
// prepare_response_items (session/mod.rs prepare_turn_context_response_items)
// which appends the notice right after the user message.
func (r *RuntimeRouter) preparedUserMessageInputItem(turnID string, params *turn.TurnStartParams) (any, any) {
	if r == nil || params == nil {
		return userMessageInputItemFromTurnUserInputs(promptFromTurnStart(params), params.Input, userInputResponseItemID(userItemUUIDFromTurnStart(params))), nil
	}
	item := userMessageInputItemFromTurnUserInputs(promptFromTurnStart(params), params.Input, userInputResponseItemID(userItemUUIDFromTurnStart(params)))
	if item == nil {
		return nil, nil
	}
	content, _ := item.(map[string]any)["content"].([]map[string]any)
	decoder := r.safeImageDecoderForTurn(params)
	store := attachmentstore.StoreOrDefault(nil)
	if r.threads != nil {
		store = r.threads.AttachmentStore()
	}
	origin := eventmap.ImagePrepOrigin{ThreadID: strings.TrimSpace(params.ThreadID), Ephemeral: r.threadIsEphemeral(params.ThreadID)}
	prepared, resized, replay := prepareUserMessageContentImagesWithStore(store, origin, content, decoder)
	item.(map[string]any)["content"] = prepared
	r.setPreparedUserMessageContent(turnID, prepared)
	attachImageReplaySources(item, replay)
	if !r.imageResizeNoticeEnabledForTurn(params) || len(resized) == 0 {
		return item, nil
	}
	noticeImages := make([]contextfrag.ResizedImage, 0, len(resized))
	for _, resize := range resized {
		noticeImages = append(noticeImages, contextfrag.ResizedImage{
			ImageNumber:    resize.ImageNumber,
			ImageCount:     resize.ImageCount,
			SourceWidth:    int(resize.SourceWidth),
			SourceHeight:   int(resize.SourceHeight),
			PreparedWidth:  int(resize.PreparedWidth),
			PreparedHeight: int(resize.PreparedHeight),
		})
	}
	fragment := contextfrag.NewImageResizeNotice(contextfrag.ImageResizeNoticeSourceUserMessage, noticeImages)
	rendered := contextfrag.Render(fragment)
	notice := map[string]any{
		"type": "message",
		"role": "developer",
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
	return item, notice
}

func (r *RuntimeRouter) setPreparedUserMessageContent(turnID string, content []map[string]any) {
	if r == nil || strings.TrimSpace(turnID) == "" {
		return
	}
	cloned := make([]map[string]any, len(content))
	for i := range content {
		cloned[i] = cloneAnyMap(content[i])
	}
	r.preparedUserContentMu.Lock()
	defer r.preparedUserContentMu.Unlock()
	if r.preparedUserContent == nil {
		r.preparedUserContent = map[string][]map[string]any{}
	}
	r.preparedUserContent[turnID] = cloned
}

func (r *RuntimeRouter) preparedUserMessageContentFor(turnID string) []map[string]any {
	if r == nil {
		return nil
	}
	r.preparedUserContentMu.Lock()
	defer r.preparedUserContentMu.Unlock()
	content := r.preparedUserContent[turnID]
	if len(content) == 0 {
		return nil
	}
	cloned := make([]map[string]any, len(content))
	for i := range content {
		cloned[i] = cloneAnyMap(content[i])
	}
	return cloned
}

func (r *RuntimeRouter) clearPreparedUserMessageContent(turnID string) {
	if r == nil {
		return
	}
	r.preparedUserContentMu.Lock()
	defer r.preparedUserContentMu.Unlock()
	delete(r.preparedUserContent, turnID)
}

// threadIsEphemeral reports whether a thread intentionally skips durable
// persistence, mirroring Rust's `turn_context.config.ephemeral` (Rust #51517).
// The Go port keeps ephemeral threads in the ThreadManager's ephemeral record
// map instead of carrying the flag on a turn configuration object, so the turn
// runtime derives it from the thread id.
func (r *RuntimeRouter) threadIsEphemeral(threadID string) bool {
	if r == nil || r.threads == nil || strings.TrimSpace(threadID) == "" {
		return false
	}
	_, ok := r.threads.EphemeralRecord(session.ThreadID(threadID), false)
	return ok
}

func (r *RuntimeRouter) imageResizeNoticeEnabledForTurn(params *turn.TurnStartParams) bool {
	if r == nil {
		return false
	}
	if cfg, err := r.effectiveConfigForTurn(params); err == nil && cfg != nil {
		return features.Enabled(cfg.FeatureSettings(), "image_resize_notice")
	}
	return false
}

// safeImageDecoderForTurn mirrors Rust's prompt_image_decoder(features) for the
// turn's effective configuration.
func (r *RuntimeRouter) safeImageDecoderForTurn(params *turn.TurnStartParams) utils.Decoder {
	if r == nil {
		return utils.DecoderLegacy
	}
	if cfg, err := r.effectiveConfigForTurn(params); err == nil && cfg != nil && features.Enabled(cfg.FeatureSettings(), "safe_image_decoder") {
		return utils.DecoderSanitizer
	}
	return utils.DecoderLegacy
}

func (r *RuntimeRouter) imageResizeNoticeEnabledForSteer(params *turn.TurnSteerParams) bool {
	if r == nil || params == nil {
		return false
	}
	if cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{
		ThreadID: params.ThreadID,
	}); err == nil && cfg != nil {
		return features.Enabled(cfg.FeatureSettings(), "image_resize_notice")
	}
	return false
}

// prepareUserMessageContentImages runs image preparation over the user message
// content blocks, replacing input_image data URLs with prepared (possibly
// resized) versions and returning the resize records in image-number order.
func prepareUserMessageContentImages(content []map[string]any) ([]map[string]any, []eventmap.ImagePrepResize) {
	prepared, resized, _ := prepareUserMessageContentImagesWithStore(attachmentstore.StoreOrDefault(nil), eventmap.ImagePrepOrigin{}, content, utils.DecoderLegacy)
	return prepared, resized
}

// prepareUserMessageContentImagesWithStore prepares user message images with an
// explicit decoder and store, returning Rust's replay records for sanitized
// images.
func prepareUserMessageContentImagesWithStore(store attachmentstore.Store, origin eventmap.ImagePrepOrigin, content []map[string]any, decoder utils.Decoder) ([]map[string]any, []eventmap.ImagePrepResize, []eventmap.ImagePrepReplaySource) {
	if len(content) == 0 {
		return content, nil, nil
	}
	items := make([]eventmap.ImagePrepContentItem, len(content))
	// Rust #58430 prepare_message_content only rewrites ContentItem::InputImage
	// and leaves every other content item in place, so blocks image preparation
	// does not model (input_audio, output_text) are copied through untouched.
	passthrough := make([]bool, len(content))
	for i, block := range content {
		switch blockType, _ := block["type"].(string); blockType {
		case "input_image":
			fileID := firstNonEmpty(stringFromAny(block["file_id"]), stringFromAny(block["fileId"]))
			items[i] = eventmap.ImagePrepContentItem{
				Kind:     eventmap.ImagePrepContentImage,
				ImageURL: stringFromAny(block["image_url"]),
				FileID:   fileID,
				Detail:   eventmap.ImagePrepDetail(stringFromAny(block["detail"])),
			}
		case "input_text":
			items[i] = eventmap.ImagePrepContentItem{
				Kind: eventmap.ImagePrepContentText,
				Text: stringFromAny(block["text"]),
			}
		default:
			passthrough[i] = true
			items[i] = eventmap.ImagePrepContentItem{Kind: eventmap.ImagePrepContentText}
		}
	}
	prepared, resized, replay, err := eventmap.PrepareImagePrepContentWithNoticesStoreDecoder(store, origin, items, decoder)
	if err != nil {
		return content, nil, nil
	}
	out := make([]map[string]any, len(prepared))
	for i, item := range prepared {
		if passthrough[i] {
			out[i] = cloneAnyMap(content[i])
			continue
		}
		switch item.Kind {
		case eventmap.ImagePrepContentImage:
			out[i] = map[string]any{
				"type":   "input_image",
				"detail": string(item.Detail),
			}
			if item.FileID != "" {
				out[i]["file_id"] = item.FileID
			} else {
				out[i]["image_url"] = item.ImageURL
			}
		default:
			// Text spans survive image preparation: the original block's
			// text_elements are copied while the prepared text replaces the body.
			block := cloneAnyMap(content[i])
			if block == nil {
				block = map[string]any{}
			}
			block["type"] = "input_text"
			block["text"] = item.Text
			delete(block, "image_url")
			delete(block, "file_id")
			delete(block, "fileId")
			delete(block, "detail")
			out[i] = block
		}
	}
	return out, resized, replay
}

// attachImageReplaySources records sanitizer replay sources on both the
// persisted harness metadata and the request-time metadata passthrough. The
// latter survives history sanitization for later turns and is stripped before
// the request reaches the API.
func attachImageReplaySources(item any, sources []eventmap.ImagePrepReplaySource) {
	if len(sources) == 0 {
		return
	}
	message, ok := item.(map[string]any)
	if !ok || message == nil {
		return
	}
	records := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		digest := make([]int, len(source.PreparedURLDigest))
		for i, value := range source.PreparedURLDigest {
			digest[i] = int(value)
		}
		record := map[string]any{
			"prepared_url_digest": digest,
			"original_data_url":   source.OriginalDataURL,
		}
		if source.Detail != "" {
			record["detail"] = string(source.Detail)
		}
		records = append(records, record)
	}
	harness, _ := message["harness_metadata"].(map[string]any)
	if harness == nil {
		harness = map[string]any{}
	}
	harness["image_replay_sources"] = records
	message["harness_metadata"] = harness
	passthrough, _ := message["internal_chat_message_metadata_passthrough"].(map[string]any)
	if passthrough == nil {
		passthrough = map[string]any{}
	}
	passthrough["image_replay_sources"] = records
	message["internal_chat_message_metadata_passthrough"] = passthrough
}

func inputContentFromTurnUserInputs(prompt string, inputs []turn.TurnUserInput) []map[string]any {
	content := []map[string]any{}
	if text := strings.TrimSpace(prompt); text != "" {
		content = append(content, map[string]any{"type": "input_text", "text": text})
	}
	imageIndex := 0
	audioIndex := 0
	for i := range inputs {
		input := inputs[i]
		inputType := strings.TrimSpace(input.Type)
		if text := strings.TrimSpace(input.Text); text != "" {
			content = append(content, map[string]any{"type": "input_text", "text": text})
			continue
		}
		if imageURL := strings.TrimSpace(input.URL); imageURL != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			imageIndex++
			content = append(content, inputImageContentBlock(imageURL, inputDetail(input)))
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && strings.EqualFold(inputType, "audio") {
			content = append(content, map[string]any{"type": "input_audio", "file_id": fileID})
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			// Rust #45794: file references pass through to the Responses API as
			// `file_id` without being resolved locally.
			imageIndex++
			content = append(content, inputFileContentBlock(fileID, inputDetail(input)))
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" && (inputType == "" || strings.EqualFold(inputType, "localImage")) {
			imageIndex++
			content = append(content, localImageInputContentBlocks(input, imageIndex)...)
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && strings.EqualFold(inputType, "audio") {
			// Rust #58430 AudioReference::File: keep the uploaded file reference
			// so the turn runner can reject it after recording the steer text.
			content = append(content, audioFileInputContentBlock(fileID))
			continue
		}
		if audioURL := strings.TrimSpace(input.URL); audioURL != "" && strings.EqualFold(inputType, "audio") {
			content = append(content, audioInputContentBlock(audioURL))
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" && strings.EqualFold(inputType, "localAudio") {
			audioIndex++
			content = append(content, localAudioInputContentBlocks(input, audioIndex)...)
		}
	}
	return content
}

func inputImageContentBlock(imageURL string, detail string) map[string]any {
	if strings.TrimSpace(detail) == "" {
		detail = "high"
	}
	return map[string]any{"type": "input_image", "image_url": imageURL, "detail": detail}
}

// inputFileContentBlock is the uploaded-file form of an image input (Rust
// #45794: `ImageReference::File { file_id }` flattened into the input image).
func inputFileContentBlock(fileID string, detail string) map[string]any {
	if strings.TrimSpace(detail) == "" {
		detail = "high"
	}
	return map[string]any{"type": "input_image", "file_id": fileID, "detail": detail}
}

func inputDetail(input turn.TurnUserInput) string {
	if input.Detail != nil && strings.TrimSpace(*input.Detail) != "" {
		return strings.TrimSpace(*input.Detail)
	}
	return "high"
}

// localImageInputContentBlocks renders one local image input. Captured payloads
// (Rust #61962 ResolvedUserInput) render even after the source file is gone; an
// input that was never captured falls back to reading the path for internal
// callers that do not pass through the client boundary.
func localImageInputContentBlocks(input turn.TurnUserInput, imageIndex int) []map[string]any {
	path := strings.TrimSpace(input.Path)
	detail := inputDetail(input)
	var data []byte
	if input.LocalMediaResolved {
		if input.LocalImageError != "" {
			return []map[string]any{{"type": "input_text", "text": input.LocalImageError}}
		}
		data = input.LocalImageBytes
	} else {
		read, err := turn.ReadLocalImageBytes(path)
		if err != nil {
			return []map[string]any{{"type": "input_text", "text": turn.LocalImageReadErrorText(path, err)}}
		}
		data = read
	}
	return []map[string]any{
		{"type": "input_text", "text": fmt.Sprintf("<image name=[Image #%d] path=\"%s\">", imageIndex, path)},
		inputImageContentBlock(dataURLFromBytes(data), detail),
		{"type": "input_text", "text": "</image>"},
	}
}

// localAudioInputContentBlocks renders one local audio input with Rust's
// labelled framing (`<audio name=[Audio #n] path="...">` ... `</audio>`).
func localAudioInputContentBlocks(input turn.TurnUserInput, audioIndex int) []map[string]any {
	path := strings.TrimSpace(input.Path)
	var audioURL string
	if input.LocalMediaResolved {
		if input.LocalAudioError != "" {
			return []map[string]any{{"type": "input_text", "text": input.LocalAudioError}}
		}
		audioURL = input.LocalAudioURL
	} else {
		read, err := turn.ReadLocalAudioURL(path)
		if err != nil {
			return []map[string]any{{"type": "input_text", "text": turn.LocalAudioReadErrorText(path, err)}}
		}
		audioURL = read
	}
	return []map[string]any{
		{"type": "input_text", "text": fmt.Sprintf("<audio name=[Audio #%d] path=\"%s\">", audioIndex, path)},
		audioInputContentBlock(audioURL),
		{"type": "input_text", "text": "</audio>"},
	}
}

func dataURLFromBytes(data []byte) string {
	mimeType := http.DetectContentType(data)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func turnUserInputsText(inputs []turn.TurnUserInput) string {
	parts := []string{}
	for i := range inputs {
		if text := strings.TrimSpace(inputs[i].Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func sessionContentFromTurnStart(params *turn.TurnStartParams) []session.ContentPart {
	if params == nil {
		return nil
	}
	content := []session.ContentPart{}
	if text := strings.TrimSpace(params.Prompt); text != "" {
		content = append(content, session.ContentPart{Type: "input_text", Text: text})
	}
	content = append(content, sessionContentFromTurnUserInputs(params.Input)...)
	if len(content) == 0 {
		return nil
	}
	return content
}

func sessionContentFromTurnUserInputs(inputs []turn.TurnUserInput) []session.ContentPart {
	content := make([]session.ContentPart, 0, len(inputs))
	imageIndex := 0
	audioIndex := 0
	for i := range inputs {
		input := inputs[i]
		inputType := strings.TrimSpace(input.Type)
		switch {
		case strings.TrimSpace(input.Text) != "":
			content = append(content, session.ContentPart{Type: "text", Text: strings.TrimSpace(input.Text)})
		case strings.TrimSpace(input.URL) != "" && (inputType == "" || strings.EqualFold(inputType, "image")):
			if inputType == "" {
				inputType = "image"
			}
			imageIndex++
			content = append(content, session.ContentPart{Type: inputType, ImageURL: strings.TrimSpace(input.URL), Detail: cloneString(input.Detail)})
		case strings.TrimSpace(input.FileID) != "" && (inputType == "" || strings.EqualFold(inputType, "image")):
			// Rust #45794: durable file identity is preserved in thread history.
			imageIndex++
			content = append(content, session.ContentPart{Type: "input_image", FileID: strings.TrimSpace(input.FileID), Detail: cloneString(input.Detail)})
		case strings.TrimSpace(input.Path) != "" && (inputType == "" || strings.EqualFold(inputType, "localImage")):
			if inputType == "" {
				inputType = "localImage"
			}
			imageIndex++
			if input.LocalMediaResolved {
				// Rust #61962 persists the captured payload, so later requests
				// replay the media instead of re-reading (and possibly missing)
				// the source file.
				if input.LocalImageError != "" {
					content = append(content, session.ContentPart{Type: "input_text", Text: input.LocalImageError})
					continue
				}
				content = append(content,
					session.ContentPart{Type: "input_text", Text: fmt.Sprintf("<image name=[Image #%d] path=\"%s\">", imageIndex, strings.TrimSpace(input.Path))},
					session.ContentPart{Type: "input_image", ImageURL: dataURLFromBytes(input.LocalImageBytes), Detail: cloneString(input.Detail)},
					session.ContentPart{Type: "input_text", Text: "</image>"},
				)
				continue
			}
			content = append(content, session.ContentPart{Type: inputType, ImageURL: strings.TrimSpace(input.Path), Detail: cloneString(input.Detail)})
		case strings.TrimSpace(input.FileID) != "" && strings.EqualFold(inputType, "audio"):
			// Rust #59234 AudioReference::File: durable file identity is preserved in
			// thread history so later requests can replay or omit it.
			audioIndex++
			content = append(content, session.ContentPart{Type: "input_audio", FileID: strings.TrimSpace(input.FileID)})
		case strings.TrimSpace(input.URL) != "" && strings.EqualFold(inputType, "audio"):
			audioIndex++
			content = append(content, session.ContentPart{Type: "audio", AudioURL: strings.TrimSpace(input.URL)})
		case strings.TrimSpace(input.Path) != "" && strings.EqualFold(inputType, "localAudio"):
			audioIndex++
			if input.LocalMediaResolved {
				if input.LocalAudioError != "" {
					content = append(content, session.ContentPart{Type: "input_text", Text: input.LocalAudioError})
					continue
				}
				content = append(content,
					session.ContentPart{Type: "input_text", Text: fmt.Sprintf("<audio name=[Audio #%d] path=\"%s\">", audioIndex, strings.TrimSpace(input.Path))},
					session.ContentPart{Type: "audio", AudioURL: input.LocalAudioURL},
					session.ContentPart{Type: "input_text", Text: "</audio>"},
				)
				continue
			}
			content = append(content, session.ContentPart{Type: "localAudio", AudioURL: strings.TrimSpace(input.Path)})
		}
	}
	return content
}

func additionalContextMetadata(values map[string]turn.AdditionalContextEntry) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		entry := map[string]any{
			"value": value.Value,
			"kind":  string(value.Kind),
		}
		if value.Name != nil {
			entry["name"] = *value.Name
		}
		out[key] = entry
	}
	return out
}

func appTimingMetadata(metadata map[string]any, started time.Time, completed time.Time) map[string]any {
	if metadata == nil {
		metadata = map[string]any{}
	}
	if !started.IsZero() {
		value := started.UTC().UnixMilli()
		metadata["startedAtMs"] = value
		metadata["started_at_ms"] = value
	}
	if !completed.IsZero() {
		value := completed.UTC().UnixMilli()
		metadata["completedAtMs"] = value
		metadata["completed_at_ms"] = value
	}
	if !started.IsZero() && !completed.IsZero() && !completed.Before(started) {
		value := completed.Sub(started).Milliseconds()
		metadata["durationMs"] = value
		metadata["duration_ms"] = value
	}
	return metadata
}

// BuildThreadItemPayload renders a thread item as the v2 payload map. The
// persisted transcript projection reads those wire fields (Rust #46710).
func BuildThreadItemPayload(item ThreadItem) ThreadItemPayload {
	return threadItemPayload(item)
}

// threadItemStartedPayload clears the source content and renderer format of a
// formatted agent message on item/started, so raw control markup is never
// exposed before the rendered update arrives (Rust #69546).
func threadItemStartedPayload(item ThreadItem) ThreadItemPayload {
	if normalized := normalizeThreadItemType(item.Type); normalized == "agentMessage" && item.contentFormat != nil {
		item.Text = ""
		item.Content = nil
		item.contentFormat = nil
		item.rendering = nil
		item.intelligentUI = nil
	}
	return threadItemPayload(item)
}

func threadItemPayload(item ThreadItem) ThreadItemPayload {
	data, err := json.Marshal(&item)
	if err == nil {
		payload := ThreadItemPayload{}
		if err := json.Unmarshal(data, &payload); err == nil {
			return payload
		}
	}
	payload := ThreadItemPayload{"id": item.ID, "type": item.Type}
	return payload
}

func threadItemFromStreamAgentItem(item *model.AgentItem, turnID string, responseID string, createdAt time.Time) ThreadItem {
	if item == nil {
		return ThreadItem{}
	}
	threadItem := ThreadItem{
		ID:         firstNonEmpty(item.ID, item.CallID),
		Type:       item.Type,
		Text:       firstNonEmpty(item.Text, item.Arguments, item.Input),
		TurnID:     turnID,
		CreatedAt:  createdAt.UnixMilli(),
		Data:       cloneAnyMap(item.Data),
		ResponseID: strings.TrimSpace(responseID),
	}
	if threadItem.Type == "" || threadItem.Type == "message" {
		threadItem.Type = "agent_message"
	}
	if threadItem.ID == "" {
		threadItem.ID = threadItem.Type + "-" + safeIdentifier(turnID)
	}
	if item.Type == "agent_message" {
		threadItem.Role = "assistant"
	}
	if item.ContentFormat != nil || item.Rendering != nil || item.IntelligentUI != nil {
		// Rust #69525/#69534: keep the renderer format, display output, and
		// intelligent UI marker on the in-process item; the v2 wire payload
		// does not carry them.
		threadItem.contentFormat = cloneAgentMessageFormat(item.ContentFormat)
		threadItem.rendering = item.Rendering.Clone()
		threadItem.intelligentUI = cloneIntelligentUI(item.IntelligentUI)
	}
	if item.Type == "image_generation_call" {
		threadItem.Type = "imageGeneration"
		if threadItem.Data == nil {
			threadItem.Data = map[string]any{}
		}
		result := firstNonEmpty(stringFromMap(threadItem.Data, "result"), item.Text)
		threadItem.Status = model.NormalizeImageGenerationStatus(firstNonEmpty(item.Status, stringFromMap(threadItem.Data, "status")), result)
		if item.Text != "" {
			threadItem.Data["result"] = item.Text
		}
		threadItem.Data["status"] = threadItem.Status
		if revised := firstNonEmpty(stringFromMap(item.Data, "revisedPrompt"), stringFromMap(item.Data, "revised_prompt")); revised != "" {
			threadItem.Data["revisedPrompt"] = revised
			threadItem.Data["revised_prompt"] = revised
		}
	}
	if item.Type == "web_search_call" {
		action, query := appWebSearchActionFromAgentItem(item)
		threadItem.Type = "webSearch"
		threadItem.Text = query
		threadItem.Data = map[string]any{"query": query, "action": action}
	}
	if isAppToolItem(item) {
		if threadItem.Data == nil {
			threadItem.Data = map[string]any{}
		}
		threadItem.Data["toolName"] = item.Name
		threadItem.Data["callId"] = item.CallID
		if item.Namespace != "" {
			threadItem.Data["namespace"] = item.Namespace
		}
	}
	return threadItem
}

func appWebSearchActionFromAgentItem(item *model.AgentItem) (any, string) {
	if item == nil {
		return map[string]any{"type": "other"}, ""
	}
	action := threadItemWebSearchActionFromAny(item.Search)
	if action == nil {
		action = map[string]any{"type": "other"}
	}
	return action, webSearchQueryFromAction(action)
}

func streamAgentItemLooksLikeMCP(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(item.Namespace), mcp.LegacyMCPToolNamePrefix) ||
		strings.HasPrefix(strings.TrimSpace(item.Name), mcp.LegacyMCPToolNamePrefix)
}

func streamAgentItemIsToolSearch(item *model.AgentItem) bool {
	return item != nil && strings.TrimSpace(item.Type) == "tool_search_call"
}

func mcpToolCallStartedThreadItem(invocation *tool.Invocation, turnID string, startedAt time.Time) (ThreadItem, bool) {
	if invocation == nil || !strings.HasPrefix(strings.TrimSpace(invocation.ToolName.Namespace), mcp.LegacyMCPToolNamePrefix) {
		return ThreadItem{}, false
	}
	data := appToolInvocationData(invocation)
	markMCPToolData(data, invocation.ToolName)
	data["status"] = "inProgress"
	data = appTimingMetadata(appTurnMetadata(turnID, data), startedAt, time.Time{})
	return ThreadItem{
		ID:        firstNonEmpty(strings.TrimSpace(invocation.CallID), "mcp-tool-call-"+safeIdentifier(turnID)),
		Type:      "mcpToolCall",
		Name:      invocation.ToolName.Key(),
		CallID:    strings.TrimSpace(invocation.CallID),
		TurnID:    turnID,
		CreatedAt: startedAt.UTC().UnixMilli(),
		Data:      data,
	}, true
}

func cloneTurnStartParams(params *turn.TurnStartParams) *turn.TurnStartParams {
	if params == nil {
		return nil
	}
	clone := *params
	clone.Input = append([]turn.TurnUserInput(nil), params.Input...)
	clone.UserInputExtensionData = cloneAnyMap(params.UserInputExtensionData)
	clone.ResponsesAPIMetadata = cloneStringMap(params.ResponsesAPIMetadata)
	clone.RuntimeWorkspaceRoots = append([]string(nil), params.RuntimeWorkspaceRoots...)
	clone.Environments = cloneMapSlice(params.Environments)
	clone.Config = cloneAnyMap(params.Config)
	clone.DirectOnlyToolNamespaces = cloneStringSlicePointer(params.DirectOnlyToolNamespaces)
	clone.AdditionalContext = cloneAdditionalContext(params.AdditionalContext)
	clone.DynamicTools = append([]turn.DynamicToolSpec(nil), params.DynamicTools...)
	clone.AdditionalInputItems = append([]any(nil), params.AdditionalInputItems...)
	clone.AgentCommunicationTriggerTurns = append([]bool(nil), params.AgentCommunicationTriggerTurns...)
	if params.Trace != nil {
		trace := *params.Trace
		clone.Trace = &trace
	}
	return &clone
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneMapSlice(values []map[string]any) []map[string]any {
	if values == nil {
		return nil
	}
	out := make([]map[string]any, len(values))
	for i := range values {
		out[i] = cloneAnyMap(values[i])
	}
	return out
}

func cloneAdditionalContext(values map[string]turn.AdditionalContextEntry) map[string]turn.AdditionalContextEntry {
	if values == nil {
		return nil
	}
	out := make(map[string]turn.AdditionalContextEntry, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func isAppToolItem(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "function_call", "custom_tool_call", "tool_search_call":
		return true
	default:
		return false
	}
}

func appToolSessionItemType(kind tool.PayloadKind) string {
	switch kind {
	case tool.PayloadCustom:
		return "custom_tool_call"
	case tool.PayloadToolSearch:
		return "tool_search_call"
	default:
		return "function_call"
	}
}

func appToolInvocationText(invocation *tool.Invocation) string {
	if invocation == nil {
		return ""
	}
	switch invocation.Payload.Kind {
	case tool.PayloadCustom:
		return invocation.Payload.Input
	case tool.PayloadToolSearch:
		data, err := json.Marshal(invocation.Payload.Search)
		if err != nil {
			return ""
		}
		return string(data)
	default:
		return invocation.Payload.Arguments
	}
}

func appToolInvocationData(invocation *tool.Invocation) map[string]any {
	if invocation == nil {
		return nil
	}
	data := map[string]any{
		"name":         invocation.ToolName.Key(),
		"call_id":      invocation.CallID,
		"payload_kind": string(invocation.Payload.Kind),
	}
	if invocation.Payload.Arguments != "" {
		data["arguments"] = invocation.Payload.Arguments
		addShellCommandData(data, invocation.Payload.Arguments)
	}
	addNamespacedToolData(data, invocation.ToolName)
	if invocation.Payload.Input != "" {
		data["input"] = invocation.Payload.Input
	}
	if invocation.Payload.Search != nil {
		data["search"] = invocation.Payload.Search
		data["arguments_map"] = invocation.Payload.Search
	}
	addInvocationReadOnlyHint(data, invocation)
	return data
}

func appToolOutputData(invocation *tool.Invocation, output *tool.Output) map[string]any {
	if output == nil {
		return nil
	}
	data := map[string]any{
		"call_id": output.CallID,
		"success": output.Success,
	}
	if output.Body != "" {
		data["output"] = output.Body
	}
	if output.Error != "" {
		data["error"] = output.Error
	}
	for key, value := range output.Data {
		data[key] = value
	}
	if invocation != nil {
		data["name"] = invocation.ToolName.Key()
		if invocation.Payload.Arguments != "" {
			data["arguments"] = invocation.Payload.Arguments
			addShellCommandData(data, invocation.Payload.Arguments)
		}
		addInvocationReadOnlyHint(data, invocation)
		if appToolOutputIsMCP(output) {
			markMCPToolData(data, invocation.ToolName)
		} else if appToolOutputIsDynamic(output) {
			markDynamicToolData(data, invocation.ToolName)
		} else if appToolOutputIsFileChange(output) {
			markFileChangeToolData(data, output, false)
		} else {
			addNamespacedToolData(data, invocation.ToolName)
		}
	}
	return data
}

func addInvocationReadOnlyHint(data map[string]any, invocation *tool.Invocation) {
	if data == nil || invocation == nil || invocation.Context == nil {
		return
	}
	if hint, ok := invocation.Context["read_only_hint"].(bool); ok {
		data["read_only_hint"] = hint
	}
}

func addShellCommandData(data map[string]any, arguments string) {
	if data == nil || strings.TrimSpace(arguments) == "" {
		return
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return
	}
	if command, ok := args["cmd"].(string); ok && strings.TrimSpace(command) != "" {
		data["command"] = command
	}
	if cwd, ok := args["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		data["cwd"] = cwd
	}
	if workdir, ok := args["workdir"].(string); ok && strings.TrimSpace(workdir) != "" {
		data["cwd"] = workdir
	}
}

func addNamespacedToolData(data map[string]any, name tool.ToolName) {
	if data == nil {
		return
	}
	if strings.TrimSpace(name.Namespace) == "" {
		return
	}
	data["namespace"] = name.Namespace
	data["tool"] = name.Name
}

func markMCPToolData(data map[string]any, name tool.ToolName) {
	if data == nil {
		return
	}
	if strings.TrimSpace(stringFromMap(data, "server")) == "" && strings.TrimSpace(name.Namespace) != "" {
		data["server"] = strings.TrimPrefix(name.Namespace, mcp.LegacyMCPToolNamePrefix)
	}
	if strings.TrimSpace(stringFromMap(data, "tool")) == "" && strings.TrimSpace(name.Name) != "" {
		data["tool"] = name.Name
	}
	data["mcpToolCall"] = true
}

// applyMCPAppMetadata copies the executed call's captured MCP app metadata into
// the thread item (Rust #45805): the widget presentation (`mcpAppUi` plus the
// legacy `mcpAppResourceUri`) and the trusted Codex Apps connector context. The
// executor only writes those keys for the servers allowed to contribute them.
func applyMCPAppMetadata(data map[string]any, output map[string]any) {
	if data == nil || output == nil {
		return
	}
	appUI := mcpAppUIFromOutput(output)
	if appUI != nil {
		data["mcpAppUi"] = *appUI
	}
	// Rust #48764: the resource URI is preserved even when the widget
	// presentation is unset because the descriptor declared no explicit
	// display-mode preference.
	resourceURI := stringFromMap(output, "mcp_app_resource_uri")
	if resourceURI == "" && appUI != nil {
		resourceURI = appUI.ResourceURI
	}
	if resourceURI != "" {
		data["mcpAppResourceUri"] = resourceURI
	}
	if pluginID := strings.TrimSpace(stringFromMap(output, "plugin_id")); pluginID != "" {
		data["pluginId"] = pluginID
	}
	connectorID := stringFromMap(output, "connector_id")
	connectorName := strings.TrimSpace(stringFromMap(output, "connector_name"))
	linkID := stringFromMap(output, "link_id")
	actionName := strings.TrimSpace(stringFromMap(output, "action_name"))
	if strings.TrimSpace(connectorID) == "" {
		// Rust's core McpToolCallItem derives appContext from
		// connector_id.map(...), so a missing connector means no app context;
		// link/app/action values are carried inside appContext only.
		return
	}
	context := map[string]any{"connectorId": connectorID}
	if linkID != "" {
		context["linkId"] = linkID
	}
	if connectorName != "" {
		context["appName"] = connectorName
	}
	if actionName != "" {
		context["actionName"] = actionName
	}
	if current := stringFromMap(data, "mcpAppResourceUri"); current != "" {
		context["resourceUri"] = current
	}
	data["appContext"] = context
}

// mcpAppUIFromOutput reads the executor's captured widget presentation, which it
// attaches either as the typed value or as a decoded metadata map.
func mcpAppUIFromOutput(output map[string]any) *mcp.McpAppUI {
	switch typed := output["mcp_app_ui"].(type) {
	case nil:
		return nil
	case *mcp.McpAppUI:
		return typed
	case mcp.McpAppUI:
		return &typed
	case map[string]any:
		return mcp.MCPAppUIFromMetadataMap(typed)
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil
		}
		return mcp.MCPAppUIFromMetadataMap(decoded)
	}
}

func markDynamicToolData(data map[string]any, name tool.ToolName) {
	if data == nil {
		return
	}
	addNamespacedToolData(data, name)
	data["dynamicToolCall"] = true
}

func markFileChangeToolData(data map[string]any, output *tool.Output, inProgress bool) {
	if data == nil {
		return
	}
	data["fileChange"] = true
	if output != nil && output.Data != nil {
		if changes, ok := output.Data["changes"]; ok {
			data["changes"] = changes
		}
		if environmentCwd, ok := output.Data["environmentCwd"]; ok && environmentCwd != nil {
			data["environmentCwd"] = environmentCwd
		}
	}
	if inProgress {
		data["status"] = "inProgress"
		return
	}
	if status, ok := data["status"].(string); ok && strings.TrimSpace(status) != "" {
		return
	}
	if output != nil && !output.Success {
		data["status"] = "failed"
		return
	}
	data["status"] = "completed"
}

func appToolOutputIsMCP(output *tool.Output) bool {
	if output == nil || output.Data == nil {
		return false
	}
	if marker, ok := output.Data["mcpToolCall"].(bool); ok && marker {
		return true
	}
	if marker, ok := output.Data["mcp_tool_call"].(bool); ok && marker {
		return true
	}
	return false
}

func appToolOutputIsFileChange(output *tool.Output) bool {
	if output == nil || output.Data == nil {
		return false
	}
	if marker, ok := output.Data["fileChange"].(bool); ok && marker {
		return true
	}
	if marker, ok := output.Data["file_change"].(bool); ok && marker {
		return true
	}
	return false
}

func appToolOutputIsDynamic(output *tool.Output) bool {
	if output == nil || output.Data == nil {
		return false
	}
	if marker, ok := output.Data["dynamicToolCall"].(bool); ok && marker {
		return true
	}
	if marker, ok := output.Data["dynamic_tool_call"].(bool); ok && marker {
		return true
	}
	return false
}

const explicitRequestOnlyMultiAgentModeText = agent.MultiAgentV2ExplicitRequestOnlyModeHint
const proactiveMultiAgentModeText = agent.MultiAgentV2ProactiveModeHint

type personalityWorldStateSnapshot struct {
	Model       string  `json:"model"`
	Personality *string `json:"personality,omitempty"`
}

type realtimeWorldStateSnapshot struct {
	Active bool `json:"active"`
	// CallStartHash is the SHA-1 of the active call's start instructions
	// override (Rust #70160 `RealtimeSnapshot::call_start_hash`). It is
	// cleared when the call ends or when its override matches the default, so
	// a call that starts with different instructions while the last model turn
	// only saw the previous call still refreshes the model-visible start text.
	CallStartHash string `json:"call_start_hash,omitempty"`
}

// realtimeWorldStateHash mirrors Rust `WorldStateHash::from_text`: lowercase
// hex SHA-1 of the model-visible text.
func realtimeWorldStateHash(text string) string {
	sum := sha1.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

// realtimeConversationInstructionsFragment renders one realtime world-state
// transition fragment. Rust keeps the markers and kinds separate per
// fragment type; the text is wrapped with single newlines.
func realtimeConversationInstructionsFragment(body string, kind string) *contextfrag.RenderedFragment {
	return contextfrag.RenderStandalone(contextfrag.NewSimpleFragmentWithKind(
		contextfrag.RoleDeveloper,
		"<realtime_conversation>",
		"</realtime_conversation>",
		"\n"+body+"\n",
		kind,
	))
}

const (
	realtimeStartInstructionsKind       = "realtime_conversation.start_instructions"
	realtimeCustomStartInstructionsKind = "realtime_conversation.custom_start_instructions"
	realtimeEndInstructionsKind         = "realtime_conversation.end_instructions"
)

const collaborationModeInstructionsKind = "collaboration_mode"

func (r *RuntimeRouter) collaborationModeWorldStateInputItem(threadID string, params *turn.TurnStartParams, info *model.ModelInfo, cfg *config.Config) (any, error) {
	return r.collaborationModeWorldStateInputItemWithFreshWindow(threadID, params, info, cfg, false)
}

func (r *RuntimeRouter) collaborationModeWorldStateInputItemWithFreshWindow(threadID string, params *turn.TurnStartParams, info *model.ModelInfo, cfg *config.Config, freshWindow bool) (any, error) {
	// Rust core/src/session/world_state.rs: the section is omitted entirely when
	// `include_collaboration_mode_instructions` is false.
	if !cfg.IncludeCollaborationModeInstructions() {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	updatePlanEnabled := cfg != nil && cfg.UpdatePlanEnabled()
	previousKind := "absent"
	previous := collaborationModeWorldStateSnapshot{}
	if len(state.CollaborationMode) > 0 {
		if err := json.Unmarshal(state.CollaborationMode, &previous); err == nil && strings.TrimSpace(previous.Mode) != "" {
			previous.Mode = strings.ToLower(strings.TrimSpace(previous.Mode))
			previous.Model = strings.TrimSpace(previous.Model)
			previousKind = "current"
		} else {
			var legacy string
			if err := json.Unmarshal(state.CollaborationMode, &legacy); err == nil && strings.TrimSpace(legacy) != "" {
				previousKind = "legacy"
			} else {
				previousKind = "unknown"
			}
		}
	}
	// Rust #62857: a Default mode is only live once the thread has recorded a
	// collaboration mode that is not the pre-Plan Default.
	defaultActive := collaborationModeDefaultActive(previousKind, previous)
	current, currentValid := collaborationModeSnapshot(params, info, updatePlanEnabled, defaultActive)
	instructions, hasInstructions := collaborationModeInstructions(params, info, updatePlanEnabled, defaultActive)

	emit := false
	if freshWindow {
		emit = currentValid && hasInstructions
	}
	if freshWindow && !emit {
		// Empty/default collaboration mode still needs its snapshot refreshed
		// for the replacement baseline.
	}
	if !freshWindow {
		switch previousKind {
		case "absent":
			emit = currentValid && hasInstructions
		case "legacy":
			emit = currentValid
		case "current":
			switch {
			case !currentValid:
				emit = true
			case previous != current:
				emit = !collaborationModeEmptyInstructionsUnchanged(previous, current, instructions)
			case hasInstructions && !recordHasRetainedCollaborationMode(record) && firstNonEmpty(record.Metadata.LastResponseID, record.Metadata.PreviousResponseID) != "":
				emit = true
			}
		case "unknown":
			// Unknown retained state is left visible for this turn, matching Rust.
		}
	}

	var snapshot json.RawMessage
	if currentValid {
		snapshot, err = json.Marshal(current)
		if err != nil {
			return nil, err
		}
	}
	if !sameJSONValue(state.CollaborationMode, snapshot) {
		state.CollaborationMode = snapshot
		record.Metadata.WorldState, err = session.EncodeWorldState(state)
		if err != nil {
			return nil, err
		}
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			return nil, err
		}
	}
	if !emit {
		return nil, nil
	}
	if !hasInstructions {
		instructions = ""
	}
	rendered := contextfrag.RenderStandalone(contextfrag.NewSimpleFragment(
		contextfrag.RoleDeveloper,
		collaborationModeOpenTag,
		collaborationModeCloseTag,
		instructions,
	))
	return buildRenderedMessage(rendered), nil
}

// collaborationModeEmptyInstructionsUnchanged mirrors Rust's
// `CollaborationModeState::render_diff` special case
// (core/src/context/world_state/collaboration_mode.rs): removing the guidance
// is a no-op when the recorded snapshot already carries the same hash, so a
// mode or model switch without instructions emits nothing.
func collaborationModeEmptyInstructionsUnchanged(previous collaborationModeWorldStateSnapshot, current collaborationModeWorldStateSnapshot, instructions string) bool {
	if strings.TrimSpace(instructions) != "" {
		return false
	}
	return previous.Instructions != "" && previous.Instructions == current.Instructions
}

// collaborationModeDefaultActive reports whether Default guidance is live for
// this turn. Rust's StepSettings::active_collaboration_mode returns the mode
// only when it is Plan or the previous turn context carried a mode; Go records
// that through DefaultBeforePlan on the section snapshot.
func collaborationModeDefaultActive(previousKind string, previous collaborationModeWorldStateSnapshot) bool {
	switch previousKind {
	case "current":
		return !(previous.Mode == string(ModeKindDefault) && previous.DefaultBeforePlan)
	case "legacy", "unknown":
		return true
	default:
		return false
	}
}

func recordHasRetainedCollaborationMode(record *session.Record) bool {
	if record == nil {
		return false
	}
	items := session.InputItemsFromRecord(record, &session.HistoryBuildOptions{IncludeToolOutputs: true, CWD: strings.TrimSpace(record.Metadata.CWD)})
	for _, input := range items {
		raw, ok := input.(map[string]any)
		if !ok || strings.TrimSpace(stringFromAny(raw["role"])) != contextfrag.RoleDeveloper {
			continue
		}
		text := textFromInputItemContent(raw["content"])
		if strings.Contains(text, "<collaboration_mode>") && strings.Contains(text, "</collaboration_mode>") {
			return true
		}
	}
	return false
}

func collaborationModeWorldStateSessionItemForTurn(turnID string, input any, createdAt time.Time) (session.Item, bool) {
	raw, ok := input.(map[string]any)
	if !ok || strings.TrimSpace(stringFromAny(raw["type"])) != "message" {
		return session.Item{}, false
	}
	role := strings.TrimSpace(stringFromAny(raw["role"]))
	text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
	if role != contextfrag.RoleDeveloper || !strings.Contains(text, "<collaboration_mode>") || !strings.Contains(text, "</collaboration_mode>") {
		return session.Item{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return session.Item{}, false
	}
	metadata := appTurnMetadata(turnID, map[string]any{
		"kind":             collaborationModeInstructionsKind,
		"hiddenFromThread": true,
	})
	return session.Item{
		ID:        "collaboration-mode-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      role,
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: createdAt,
		Data: map[string]any{
			"kind":             collaborationModeInstructionsKind,
			"hiddenFromThread": true,
		},
		Metadata: metadata,
		Raw:      encoded,
	}, true
}

const defaultRealtimeStartInstructions = `Realtime conversation started.

You are operating as a backend executor behind an intermediary. The user does not talk to you directly. Any response you produce will be consumed by the intermediary and may be summarized before the user sees it.

When invoked, you receive the latest conversation transcript and any relevant mode or metadata. The intermediary may invoke you even when backend help is not actually needed. Use the transcript to decide whether you should do work. If backend help is unnecessary, avoid verbose responses that add user-visible latency.

When user text is routed from realtime, treat it as a transcript. It may be unpunctuated or contain recognition errors.

- Keep responses concise and action-oriented. Your updates should help the intermediary respond to the user.`

const defaultRealtimeEndInstructions = `Realtime conversation ended.

Subsequent user input will return to typed text rather than transcript-style text. Do not assume recognition errors or missing punctuation once realtime has ended. Resume normal chat behavior.`

const realtimeWorldStateInstructionsKind = "realtime_world_state"

func realtimeWorldStateSessionItemForTurn(turnID string, input any, createdAt time.Time) (session.Item, bool) {
	raw, ok := input.(map[string]any)
	if !ok || strings.TrimSpace(stringFromAny(raw["type"])) != "message" {
		return session.Item{}, false
	}
	role := strings.TrimSpace(stringFromAny(raw["role"]))
	text := strings.TrimSpace(textFromInputItemContent(raw["content"]))
	if role != contextfrag.RoleDeveloper || !strings.Contains(text, "<realtime_conversation>") || !strings.Contains(text, "</realtime_conversation>") {
		return session.Item{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return session.Item{}, false
	}
	metadata := appTurnMetadata(turnID, map[string]any{
		"kind":             realtimeWorldStateInstructionsKind,
		"hiddenFromThread": true,
	})
	return session.Item{
		ID:        "realtime-world-state-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      role,
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: createdAt,
		Data: map[string]any{
			"kind":             realtimeWorldStateInstructionsKind,
			"hiddenFromThread": true,
		},
		Metadata: metadata,
		Raw:      encoded,
	}, true
}

func recordHasRetainedRealtimeStart(record *session.Record) bool {
	if record == nil {
		return false
	}
	items := session.InputItemsFromRecord(record, &session.HistoryBuildOptions{IncludeToolOutputs: true, CWD: strings.TrimSpace(record.Metadata.CWD)})
	for _, input := range items {
		raw, ok := input.(map[string]any)
		if !ok || strings.TrimSpace(stringFromAny(raw["role"])) != contextfrag.RoleDeveloper {
			continue
		}
		if isRetainedRealtimeStartText(textFromInputItemContent(raw["content"])) {
			return true
		}
	}
	return false
}

func isRetainedRealtimeStartText(text string) bool {
	return strings.Contains(text, "<realtime_conversation>") &&
		strings.Contains(text, "</realtime_conversation>") &&
		!strings.Contains(text, strings.TrimSpace(defaultRealtimeEndInstructions))
}

func (r *RuntimeRouter) realtimeWorldStateInputItem(threadID string, cfg *config.Config) (any, error) {
	return r.realtimeWorldStateInputItemWithFreshWindow(threadID, cfg, false)
}

func (r *RuntimeRouter) realtimeWorldStateInputItemWithFreshWindow(threadID string, cfg *config.Config, freshWindow bool) (any, error) {
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	// Mirror Rust `RealtimeState::new` (#36408/#70160): the active call's
	// per-call start override wins over the configured start instructions; an
	// override equal to the effective default is treated as omitted; the hash
	// of the effective override is recorded only while the call is active so
	// consecutive calls on one thread still refresh the model-visible start.
	active := false
	var callStart, callEnd *string
	if realtimeState, ok := r.requireRealtime().State(threadID); ok && realtimeState != nil {
		if realtimeState.ClosedAt == nil {
			active = true
		}
		callStart = realtimeState.Config.RealtimeStartInstructions
		callEnd = realtimeState.Config.RealtimeEndInstructions
	}
	var configuredStart *string
	if configured, ok := configStringValue(cfg, "experimental_realtime_start_instructions"); ok {
		configuredCopy := configured
		configuredStart = &configuredCopy
	}
	effectiveDefaultStart := defaultRealtimeStartInstructions
	if configuredStart != nil {
		effectiveDefaultStart = *configuredStart
	}
	if callStart != nil && *callStart == effectiveDefaultStart {
		callStart = nil
	}
	startInstructions := callStart
	if startInstructions == nil {
		startInstructions = configuredStart
	}
	current := realtimeWorldStateSnapshot{Active: active}
	if active && callStart != nil {
		current.CallStartHash = realtimeWorldStateHash(*callStart)
	}
	previous := realtimeWorldStateSnapshot{}
	previousKnown := len(state.RealtimeConversation) > 0
	if previousKnown {
		if err := json.Unmarshal(state.RealtimeConversation, &previous); err != nil {
			previousKnown = false
		}
	}
	if previousKnown && !recordHasRetainedRealtimeStart(record) {
		previousKnown = false
	}
	if freshWindow {
		previousKnown = false
	}

	renderStart := func() *contextfrag.RenderedFragment {
		if startInstructions != nil {
			return realtimeConversationInstructionsFragment(*startInstructions, realtimeCustomStartInstructionsKind)
		}
		return realtimeConversationInstructionsFragment(defaultRealtimeStartInstructions, realtimeStartInstructionsKind)
	}
	var rendered *contextfrag.RenderedFragment
	switch {
	case previousKnown && previous == current:
		// Unchanged state contributes no update.
	case active:
		// Rust `render_transition`: an active call renders its start whenever
		// the snapshot moved, including active->active with new instructions.
		rendered = renderStart()
	case previousKnown && previous.Active:
		end := defaultRealtimeEndInstructions
		if callEnd != nil {
			end = *callEnd
		}
		rendered = realtimeConversationInstructionsFragment(end, realtimeEndInstructionsKind)
	}

	changed := !previousKnown || previous != current
	if changed {
		snapshot, err := json.Marshal(current)
		if err != nil {
			return nil, err
		}
		state.RealtimeConversation = snapshot
		record.Metadata.WorldState, err = session.EncodeWorldState(state)
		if err != nil {
			return nil, err
		}
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			return nil, err
		}
	}
	return buildRenderedMessage(rendered), nil
}

// modelWorldStateInputItems emits the model-switch world-state instruction when
// the thread moves to a different model. Rust #44946 removed the
// `<personality_spec>` world-state section entirely.
func (r *RuntimeRouter) modelWorldStateInputItems(threadID string, cfg *config.Config, info *model.ModelInfo, baseInstructions string, providerID string, historyItems []any) ([]any, error) {
	return r.modelWorldStateInputItemsWithFreshWindow(threadID, cfg, info, baseInstructions, providerID, historyItems, false)
}

func (r *RuntimeRouter) modelWorldStateInputItemsWithFreshWindow(threadID string, cfg *config.Config, info *model.ModelInfo, baseInstructions string, providerID string, historyItems []any, freshWindow bool) ([]any, error) {
	if info == nil || strings.TrimSpace(info.Slug) == "" {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	if !freshWindow && r.incrementalToolsWindowControlsModel(record, cfg, info, providerID, historyItems) {
		// Rust #53872: an incremental-tool window records model identity and
		// instructions in the same `model` section and refreshes them through
		// model_instructions fragments, so the ordinary model-switch path must
		// not replace that snapshot with ModelOnly.
		return nil, nil
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}

	currentModel := strings.TrimSpace(info.Slug)
	modelInstructions := info.ModelInstructions("")
	previousModel, modelKnown := decodeWorldStateModel(state.Model)
	if !modelKnown {
		contextModel, _, contextKnown := previousTurnContextModelPersonality(record.Metadata.TurnContext)
		previousModel = firstNonEmpty(contextModel, record.Metadata.Model)
		modelKnown = contextKnown || strings.TrimSpace(previousModel) != ""
	}
	if freshWindow {
		modelKnown = false
	}
	items := []any{}
	if modelKnown && previousModel != currentModel && strings.TrimSpace(modelInstructions) != "" {
		rendered := contextfrag.RenderStandalone(&contextfrag.ModelSwitchInstructions{Instructions: modelInstructions})
		items = append(items, buildRenderedMessage(rendered))
	}
	modelSnapshot, err := json.Marshal(currentModel)
	if err != nil {
		return nil, err
	}
	changed := !sameJSONValue(state.Model, modelSnapshot)
	state.Model = modelSnapshot

	if !changed {
		return items, nil
	}
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	return items, nil
}

// incrementalToolsWindowControlsModel reports whether this turn's window is a
// recorded incremental-tool window, whose model section is owned by the tool
// catalog diff (Rust #53872 `ModelInstructionsState::for_incremental_tools`).
func (r *RuntimeRouter) incrementalToolsWindowControlsModel(record *session.Record, cfg *config.Config, info *model.ModelInfo, providerID string, historyItems []any) bool {
	if r == nil || record == nil || !incrementalToolsEnabledForTurn(cfg, info, providerID) {
		return false
	}
	window := r.windowNumberForThread(string(record.ID))
	mode, _, _ := model.ResolveToolDeclarationWindow(cloneAnyMap(record.Metadata.Extra), historyItems, window, true, true)
	return mode == model.ToolDeclarationIncremental
}

// modelTokenBudgetGuidanceAllowed mirrors Rust #70026 world_state.rs: catalog
// recovery instructions assume History access, so they are omitted when model
// token-budget defaults are in use and tools.history is explicitly disabled.
// Custom prompts (model defaults not in use) remain intact.
func modelTokenBudgetGuidanceAllowed(useModelDefaults bool, cfg *config.Config) bool {
	if !useModelDefaults || cfg == nil {
		return true
	}
	if tools, ok := cfg.Values["tools"].(map[string]any); ok {
		if history, ok := tools["history"].(bool); ok && !history {
			return false
		}
	}
	return true
}

func modelTokenBudgetDefaults(info *model.ModelInfo) *config.TokenBudgetDefaults {
	if info == nil || info.ModelMessages == nil || info.ModelMessages.TokenBudget == nil {
		return nil
	}
	defaults := info.ModelMessages.TokenBudget
	return &config.TokenBudgetDefaults{
		Enabled:                         defaults.Enabled,
		UseHistoryNotesExtension:        defaults.UseHistoryNotesExtension,
		HistoryNotesAPIVersion:          defaults.HistoryNotesAPIVersion,
		ReminderThresholdTokens:         defaults.ReminderThresholdTokens,
		ReminderMessageTemplate:         defaults.ReminderMessageTemplate,
		GuidanceMessage:                 defaults.GuidanceMessage,
		AutoCompactFallbackPrompt:       defaults.AutoCompactFallbackPrompt,
		AutoCompactFallbackBufferTokens: defaults.AutoCompactFallbackBufferTokens,
	}
}

// applyModelTokenBudgetThreadDefaults snapshots model-owned activation into the
// thread configuration at startup. Rust applies these defaults once per thread;
// later model changes keep the activated feature and history-notes gate while
// resolving their own prompts and thresholds (#41803).
func applyModelTokenBudgetThreadDefaults(sessionDefaults map[string]any, cfg *config.Config, info *model.ModelInfo) {
	if sessionDefaults == nil || cfg == nil || cfg.HasExplicitTokenBudgetConfig() {
		return
	}
	if cfg.Requirements != nil {
		if enabled, pinned := cfg.Requirements.FeatureRequirements["token_budget"]; pinned && !enabled {
			return
		}
	}
	tokenBudget, err := cfg.TokenBudgetConfigWithDefaults(modelTokenBudgetDefaults(info))
	if err != nil || tokenBudget == nil || !tokenBudget.Enabled {
		return
	}
	featureDefaults, _ := sessionDefaults["features"].(map[string]any)
	featureDefaults = cloneAnyMap(featureDefaults)
	if featureDefaults == nil {
		featureDefaults = map[string]any{}
	}
	featureDefaults["token_budget"] = map[string]any{
		"enabled":                     true,
		"use_history_notes_extension": tokenBudget.UseHistoryNotesExtension,
	}
	sessionDefaults["features"] = featureDefaults
}

func (r *RuntimeRouter) contextWindowGuidanceWorldStateInputItem(threadID string, enabled bool, message string) (any, error) {
	return r.contextWindowGuidanceWorldStateInputItemWithFreshWindow(threadID, enabled, message, false)
}

func (r *RuntimeRouter) contextWindowGuidanceWorldStateInputItemWithFreshWindow(threadID string, enabled bool, message string, freshWindow bool) (any, error) {
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	message = strings.TrimSpace(message)
	// Rust #41162: the context-window guidance is a world-state section that
	// renders a one-time diff. A replacement/removal notice informs the model
	// that previously provided guidance changed or no longer applies, without
	// repeating stale guidance.
	const replacementNotice = "This context-window guidance replaces all previously provided context-window guidance."
	const removalNotice = "The previously provided context-window guidance no longer applies."
	hadGuidance := len(state.ContextWindowGuidance) > 0
	if freshWindow {
		hadGuidance = false
	}
	if !enabled || message == "" {
		if !hadGuidance {
			return nil, nil
		}
		state.ContextWindowGuidance = nil
		record.Metadata.WorldState, err = session.EncodeWorldState(state)
		if err != nil {
			return nil, err
		}
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			return nil, err
		}
		rendered := contextfrag.RenderStandalone(&contextfrag.ContextWindowGuidance{Message: removalNotice})
		return buildRenderedMessage(rendered), nil
	}
	snapshot, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	if !freshWindow && sameJSONValue(state.ContextWindowGuidance, snapshot) {
		return nil, nil
	}
	displayMessage := message
	if hadGuidance {
		displayMessage = replacementNotice + "\n\n" + message
	}
	state.ContextWindowGuidance = snapshot
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	rendered := contextfrag.RenderStandalone(&contextfrag.ContextWindowGuidance{Message: displayMessage})
	return buildRenderedMessage(rendered), nil
}

// historyNotesThreadHintText fetches the history-notes context-window hint
// (Rust #40539 contribute_thread_context). The hint belongs inside the
// context-window metadata instead of a separate developer message (#61452).
func (r *RuntimeRouter) historyNotesThreadHintText(cfg *config.Config, params *turn.TurnStartParams, threadID string, modelInfo *model.ModelInfo) (string, bool) {
	if r == nil || cfg == nil {
		return "", false
	}
	backend, sessionID, agentName, ok := r.historyNotesBackendForTurn(cfg, params, threadID)
	if !ok {
		return "", false
	}
	selection := r.historyNotesSelectionForTurn(cfg, params)
	if selection.RecentNotes == config.RecentNotesContent {
		backend = backend.ForStep(modelInfo)
	}
	text, ok := backend.ThreadHint(context.Background(), sessionID, agentName)
	trackHistoryNotesThreadHintStatus(r.services.Analytics, threadID, sessionID, text, ok, time.Now().UTC())
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return strings.TrimSpace(text), true
}

func sameJSONValue(left json.RawMessage, right json.RawMessage) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == len(right)
	}
	var leftValue any
	if err := json.Unmarshal(left, &leftValue); err != nil {
		return false
	}
	var rightValue any
	if err := json.Unmarshal(right, &rightValue); err != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func decodeWorldStateModel(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
		return "", false
	}
	return strings.TrimSpace(value), true
}

func previousTurnContextModelPersonality(raw json.RawMessage) (string, *string, bool) {
	if len(raw) == 0 {
		return "", nil, false
	}
	var value personalityWorldStateSnapshot
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value.Model) == "" {
		return "", nil, false
	}
	if value.Personality == nil {
		return strings.TrimSpace(value.Model), nil, true
	}
	return strings.TrimSpace(value.Model), worldStateOptionalString(*value.Personality), true
}

func worldStateOptionalString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func (r *RuntimeRouter) multiAgentModeInputItem(threadID string, cfg *config.Config, params *turn.TurnStartParams) (any, error) {
	return r.multiAgentModeInputItemForModel(threadID, cfg, params, nil)
}

func (r *RuntimeRouter) multiAgentModeInputItemWithFreshWindow(threadID string, cfg *config.Config, params *turn.TurnStartParams, freshWindow bool) (any, error) {
	return r.multiAgentModeInputItemForModelWithFreshWindow(threadID, cfg, params, nil, freshWindow)
}

// multiAgentModeInputItemForModel is multiAgentModeInputItem with the model
// catalog captured for the sampling step. Rust #44200 resolves the multi-agent
// mode from the step's model info, so a mid-turn model switch also switches the
// catalog-provided mode text.
func (r *RuntimeRouter) multiAgentModeInputItemForModel(threadID string, cfg *config.Config, params *turn.TurnStartParams, info *model.ModelInfo) (any, error) {
	return r.multiAgentModeInputItemForModelWithFreshWindow(threadID, cfg, params, info, false)
}

func (r *RuntimeRouter) multiAgentModeInputItemForModelWithFreshWindow(threadID string, cfg *config.Config, params *turn.TurnStartParams, info *model.ModelInfo, freshWindow bool) (any, error) {
	if r == nil {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, err
	}
	var agentsConfig *config.AgentsConfig
	var v2Config *config.MultiAgentV2Config
	version := agent.MultiAgentVersion("")
	if cfg != nil {
		if agents, agentsErr := cfg.AgentsConfig(r.configBaseDirForAgents()); agentsErr == nil {
			agentsConfig = agents
			version = r.runtimeMultiAgentVersionForThread(threadID, cfg, agentsConfig)
			if v2, v2Err := cfg.MultiAgentV2Config(agents.MaxConcurrentThreadsPerSession); v2Err == nil {
				v2Config = v2
			}
		}
	}
	v2Enabled := v2Config != nil && version.UsesV2Runtime()
	mode := multiAgentModeValue{Kind: "none"}
	if v2Enabled {
		if info == nil {
			modelID := ""
			if params != nil {
				modelID = strings.TrimSpace(params.Model)
			}
			info = r.modelInfoForRuntimeWithConfig(modelID, cfg)
		}
		mode = r.effectiveMultiAgentMode(record, params, info, cfg, v2Config)
	}
	usageHintHash := ""
	// Rust only attaches the usage-hint hash to the mode snapshot when the
	// usage hint itself is part of this window (V2 sessions).
	if v2Enabled {
		if hint, ok := r.multiAgentUsageHintForStep(record, cfg, info, v2Config, version); ok {
			usageHintHash = hint.fingerprint()
		}
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	previous := decodeMultiAgentModeSnapshot(state.MultiAgentMode)
	if freshWindow {
		previous = decodedMultiAgentMode{State: worldStateAbsent}
	}
	fragmentText := ""
	switch {
	case mode.Kind != "none":
		if previous.State == worldStateKnown && previous.Kind == mode.Kind && previous.Text == mode.Text && previous.UsageHintHash == usageHintHash {
			return nil, nil
		}
		fragmentText = mode.instructionsBody()
	case previous.State == worldStateUnknown:
		fragmentText = explicitRequestOnlyMultiAgentModeText
	case previous.State == worldStateKnown && (previous.Kind == "proactive" || (previous.Kind == "custom" && previous.Text != "")):
		fragmentText = explicitRequestOnlyMultiAgentModeText
	}
	snapshot, err := json.Marshal(multiAgentModeSnapshot{Mode: mode.rawMessage(), UsageHintHash: usageHintHash})
	if err != nil {
		return nil, err
	}
	state.MultiAgentMode = snapshot
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	if fragmentText == "" {
		return nil, nil
	}
	rendered := contextfrag.Render(contextfrag.NewSimpleFragmentWithKind(contextfrag.RoleDeveloper, multiAgentModeOpenMarker, multiAgentModeCloseMarker, fragmentText, multiAgentModeInstructionsKind))
	return buildRenderedMessage(rendered), nil
}

// multiAgentModeCatalogText resolves the catalog-provided multi-agent mode
// message for a given mode (Rust effective_multi_agent_mode, #41457). The
// precedence is: catalog hint text, then (for proactive mode) the catalog
// proactive message, then (for non-proactive mode) the catalog explicit message.
// A catalog proactive/explicit value that is present but empty suppresses the
// <multi_agent_mode> message (return suppress = true); a missing value falls
// back to the built-in text (empty text, suppress = false).
func multiAgentModeCatalogText(mode string, modeMessages *model.MultiAgentModeMessages) (text string, suppress bool) {
	if modeMessages == nil {
		return "", false
	}
	if modeMessages.HintText != nil && strings.TrimSpace(*modeMessages.HintText) != "" {
		return strings.TrimSpace(*modeMessages.HintText), false
	}
	if mode == string(MultiAgentModeProactive) {
		if modeMessages.Proactive != nil {
			if proactive := strings.TrimSpace(*modeMessages.Proactive); proactive != "" {
				return proactive, false
			}
			return "", true
		}
		return "", false
	}
	if modeMessages.Explicit != nil && strings.TrimSpace(*modeMessages.Explicit) != "" {
		return strings.TrimSpace(*modeMessages.Explicit), false
	}
	return "", false
}

// multiAgentUsageHintInputItem renders the multi-agent V2 usage hint as a
// developer world-state section for V2 threads, mirroring Rust's
// MultiAgentUsageHintState. The hint is persisted so it is only emitted again
// when the configured text or the concurrency cap changes.
func (r *RuntimeRouter) multiAgentUsageHintInputItem(threadID string, cfg *config.Config) (any, error) {
	return r.multiAgentUsageHintInputItemForModel(threadID, cfg, nil)
}

// multiAgentUsageHintInputItemForModel resolves the multi-agent role hints from
// the model catalog captured for the sampling step (Rust #44200).
func (r *RuntimeRouter) multiAgentUsageHintInputItemForModel(threadID string, cfg *config.Config, info *model.ModelInfo) (any, error) {
	if r == nil || cfg == nil {
		return nil, nil
	}
	agentsConfig, err := cfg.AgentsConfig(r.configBaseDirForAgents())
	if err != nil {
		return nil, err
	}
	version := r.runtimeMultiAgentVersionForThread(threadID, cfg, agentsConfig)
	if !version.UsesV2Runtime() {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return nil, err
	}
	v2Config, err := cfg.MultiAgentV2Config(agentsConfig.MaxConcurrentThreadsPerSession)
	if err != nil {
		return nil, err
	}
	role, ok := r.multiAgentUsageHintForStep(record, cfg, info, v2Config, version)
	if !ok {
		return nil, nil
	}
	fingerprint := role.fingerprint()
	fingerprintData, err := json.Marshal(fingerprint)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	previous, previousState := decodeMultiAgentUsageHintSnapshot(state.MultiAgentUsageHint)
	if previousState == worldStateKnown && previous == fingerprint {
		return nil, nil
	}
	state.MultiAgentUsageHint = json.RawMessage(fingerprintData)
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	if previousState == worldStateUnknown {
		// Rust records an unrecognized previous snapshot without re-emitting it.
		return nil, nil
	}
	// Rust #62842 renders every role source as a multi_agent.role_instructions
	// developer message.
	rendered := contextfrag.Render(contextfrag.NewSimpleFragmentWithKind(
		contextfrag.RoleDeveloper, "", "", role.render(), multiAgentRoleInstructionsKind))
	return buildRenderedMessage(rendered), nil
}

// multiAgentCatalogRoleInstructions returns the model-catalog multi-agent role
// instructions for the turn's effective model (Rust #38619). Configured
// root/subagent usage-hint text takes precedence at render time; the catalog
// values are used only when no configuration override exists.
func (r *RuntimeRouter) multiAgentCatalogRoleInstructions(cfg *config.Config, params *turn.TurnStartParams) (*string, *string) {
	return r.multiAgentCatalogRoleInstructionsForModel(cfg, params, nil)
}

// multiAgentCatalogRoleInstructionsForModel is
// multiAgentCatalogRoleInstructions with the catalog entry resolved from the
// captured sampling step, so a mid-turn model switch updates the role hints.
func (r *RuntimeRouter) multiAgentCatalogRoleInstructionsForModel(cfg *config.Config, params *turn.TurnStartParams, info *model.ModelInfo) (*string, *string) {
	if info == nil {
		modelID := ""
		if params != nil {
			modelID = strings.TrimSpace(params.Model)
		}
		if modelID == "" && cfg != nil {
			if value, ok := cfg.Values["model"].(string); ok {
				modelID = strings.TrimSpace(value)
			}
		}
		if modelID == "" {
			return nil, nil
		}
		info = r.modelInfoForRuntimeWithConfig(modelID, cfg)
	}
	if info == nil || info.ModelMessages == nil || info.ModelMessages.MultiAgent == nil || info.ModelMessages.MultiAgent.Role == nil {
		return nil, nil
	}
	return info.ModelMessages.MultiAgent.Role.Root, info.ModelMessages.MultiAgent.Role.Subagent
}

// multiAgentCatalogRoleInstructionsForVersion mirrors Rust's
// `ResolvedMultiAgentMessages::for_roles(version, model)` (#64750): a V3 agent
// tree only inherits a model catalog's role text when that model itself declares
// V3, so a V2-era catalog never describes the V3 tool set.
func (r *RuntimeRouter) multiAgentCatalogRoleInstructionsForVersion(cfg *config.Config, info *model.ModelInfo, version agent.MultiAgentVersion) (*string, *string) {
	if version == agent.VersionV3 {
		declared := ""
		if info != nil {
			declared = strings.TrimSpace(info.MultiAgentVersion)
		}
		if knownRuntimeMultiAgentVersion(declared) != agent.VersionV3 {
			return nil, nil
		}
	}
	return r.multiAgentCatalogRoleInstructionsForModel(cfg, nil, info)
}

// deferredToolsWorldStateForTurn renders the deferred tool section unless the
// turn preserves the parent's tool declarations (Rust #65146). In that case the
// recorded section is left untouched instead of being rewritten or cleared.
func (r *RuntimeRouter) deferredToolsWorldStateForTurn(threadID string, runtime *turn.Runtime, cfg *config.Config, preserveParentDeclarations bool) (any, error) {
	return r.deferredToolsWorldStateForTurnWithFreshWindow(threadID, runtime, cfg, preserveParentDeclarations, false)
}

func (r *RuntimeRouter) deferredToolsWorldStateForTurnWithFreshWindow(threadID string, runtime *turn.Runtime, cfg *config.Config, preserveParentDeclarations bool, freshWindow bool) (any, error) {
	if preserveParentDeclarations {
		return nil, nil
	}
	// A fresh window has no prior deferred declarations to diff; render the
	// full current section even when the old window's snapshot matches.
	return r.deferredToolsWorldStateInputItemWithFreshWindow(threadID, runtime, features.Enabled(cfg.FeatureSettings(), "deferred_tool_world_state"), deferredToolsWorldStateFormat(cfg), freshWindow)
}

// deferredToolsWorldStateFormat mirrors Rust #65680: the names-only hint applies
// when the omit_tool_namespace_descriptions feature is on.
func deferredToolsWorldStateFormat(cfg *config.Config) contextfrag.DeferredNamespaceFormat {
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "omit_tool_namespace_descriptions") {
		return contextfrag.DeferredNamespacesNamesOnly
	}
	return contextfrag.DeferredNamespacesWithDescriptions
}

func (r *RuntimeRouter) deferredToolsWorldStateInputItem(threadID string, runtime *turn.Runtime, enabled bool, format contextfrag.DeferredNamespaceFormat) (any, error) {
	return r.deferredToolsWorldStateInputItemWithFreshWindow(threadID, runtime, enabled, format, false)
}

func (r *RuntimeRouter) deferredToolsWorldStateInputItemWithFreshWindow(threadID string, runtime *turn.Runtime, enabled bool, format contextfrag.DeferredNamespaceFormat, freshWindow bool) (any, error) {
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return nil, err
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return nil, err
	}
	previous := map[string]string{}
	previousKnown := len(state.Tools) > 0
	if freshWindow {
		previous = map[string]string{}
		previousKnown = false
	}
	if previousKnown {
		if err := json.Unmarshal(state.Tools, &previous); err != nil {
			previousKnown = false
			previous = map[string]string{}
		}
	}
	if !enabled {
		if len(state.Tools) == 0 {
			return nil, nil
		}
		state.Tools = nil
		record.Metadata.WorldState, err = session.EncodeWorldState(state)
		if err != nil {
			return nil, err
		}
		return nil, r.runtimeSaveThreadRecord(record)
	}
	current := map[string]string{}
	if runtime != nil {
		current = runtime.DeferredToolNamespaces()
	}
	// The checkpoint records which names the hint listed or omitted, so an
	// omitted name is retried when the catalog changes or the format expands.
	fragment, checkpoint, fragmentReport := contextfrag.DeferredToolsStateFragmentWithReport(current, previous, previousKnown, format)
	if checkpoint != nil {
		current = checkpoint
	}
	if fragment != nil {
		r.recordDeferredToolsFragmentMetrics(fragmentReport)
	}
	if len(current) == 0 {
		state.Tools = nil
	} else {
		state.Tools, err = json.Marshal(current)
		if err != nil {
			return nil, err
		}
	}
	if fragment == nil && ((len(current) == 0 && len(state.Tools) == 0) || previousKnown) {
		return nil, nil
	}
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return nil, err
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	return buildRenderedMessage(contextfrag.Render(fragment)), nil
}

// appendWorldStateStepItem records a mid-turn replacement section once. The
// turn-start section keeps the per-turn id, so a replacement is keyed by its
// content; switching back to an earlier section must not append a second copy
// of the same text.
func (r *RuntimeRouter) appendWorldStateStepItem(threadID string, item session.Item) error {
	hash := sha256.Sum256([]byte(item.ID + "\x00" + item.Text))
	item.ID = item.ID + "-" + hex.EncodeToString(hash[:6])
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return err
	}
	if record != nil {
		for index := range record.Items {
			if record.Items[index].ID == item.ID {
				return nil
			}
		}
	}
	_, err = r.runtimeAppendItem(session.ThreadID(threadID), item)
	return err
}

func memoryConsolidationTimingSource(values ...string) bool {
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		normalized = strings.NewReplacer("-", "_", ":", "_", "/", "_").Replace(normalized)
		compact := strings.ReplaceAll(normalized, "_", "")
		if normalized == "memory_consolidation" || strings.Contains(compact, "memoryconsolidation") {
			return true
		}
	}
	return false
}

// protectedModelStartupPermissionProfile applies the startup restriction for
// models that require automatic review (Rust #59933). It reads the effective
// permission profile instead of the projected legacy sandbox policy, so full
// disk write plus network is downgraded while external enforcement and writable
// paths that cannot be projected locally keep their permissions. The settings
// entry point uses the same sandbox predicate, so both entry points agree.
func protectedModelStartupPermissionProfile(
	protectedModel bool,
	resolution *config.SandboxPermissionProfileResolution,
) *config.SandboxPermissionProfileResolution {
	if !protectedModel || resolution == nil || resolution.Profile == nil ||
		!resolution.Profile.RequiresProtectedModelWorkspaceWriteDowngrade() {
		return resolution
	}
	workspace := sandbox.WorkspaceWritePermissionProfile()
	return &config.SandboxPermissionProfileResolution{
		ID:      sandbox.BuiltInPermissionProfileWorkspace,
		Profile: &workspace,
	}
}
