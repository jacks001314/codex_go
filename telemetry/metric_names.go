package telemetry

import (
	"sort"

	"codex_go/metrics"
)

// Metric names emitted by Codex, mirroring codex-rs/otel/src/metrics/names.rs.
// Keep the values byte-for-byte identical to Rust: they are the OTLP instrument
// names and the Statsig-disabled list matches on exact strings.
// ReasoningItemsRemovedBoundaries are Rust's fixed removal-count buckets.
var ReasoningItemsRemovedBoundaries = []float64{0, 1, 2, 4, 8, 16, 32, 64, 128, 256}

const (
	ToolCallCountMetric    = "codex.tool.call"
	ToolCallDurationMetric = "codex.tool.call.duration_ms"
	// ExecCommandDurationTotalMetric and ExecCommandCountMetric are the paired
	// Statsig-exported counters for the built-in exec_command handler interval,
	// including shell setup through exit or the first yield (Rust #62507).
	ExecCommandDurationTotalMetric             = "codex.exec_command.duration_total_ms"
	ExecCommandCountMetric                     = "codex.exec_command.calls"
	ToolCallUnifiedExecMetric                  = "codex.tool.unified_exec"
	ArtifactOperationStartedMetric             = "codex.artifact.operation.started"
	ArtifactOperationExpectedOutputCountMetric = "codex.artifact.operation.expected_output_count"
	ProcessStartMetric                         = "codex.process.start"
	// AdditionalContextCountMetric counts submitted additional-context entries,
	// including entries that did not change, by kind and truncation status. The
	// `name` tag appears only when the entry supplies one; opaque source keys
	// never become tags (Rust #58144).
	AdditionalContextCountMetric = "codex.additional_context"
	// AdditionalContextValueBytesMetric measures UTF-8 value bytes before and
	// after the truncation limit, excluding message wrappers and including the
	// truncation marker after truncation.
	AdditionalContextValueBytesMetric = "codex.additional_context.value_bytes"
	// ExecServerClientRequestCountMetric counts caller-side exec-server RPC
	// attempts, including local admission and transport failures.
	ExecServerClientRequestCountMetric          = metrics.ExecServerClientRequestCountMetric
	APICallCountMetric                          = "codex.api_request"
	APICallDurationMetric                       = "codex.api_request.duration_ms"
	SSEEventCountMetric                         = "codex.sse_event"
	SSEEventDurationMetric                      = "codex.sse_event.duration_ms"
	WebSocketRequestCountMetric                 = "codex.websocket.request"
	WebSocketRequestDurationMetric              = "codex.websocket.request.duration_ms"
	WebSocketEventCountMetric                   = "codex.websocket.event"
	WebSocketEventDurationMetric                = "codex.websocket.event.duration_ms"
	ResponsesAPIOverheadDurationMetric          = "codex.responses_api_overhead.duration_ms"
	ResponsesAPIInferenceTimeDurationMetric     = "codex.responses_api_inference_time.duration_ms"
	ResponsesAPIEngineIAPITTFTDurationMetric    = "codex.responses_api_engine_iapi_ttft.duration_ms"
	ResponsesAPIEngineServiceTTFTDurationMetric = "codex.responses_api_engine_service_ttft.duration_ms"
	ResponsesAPIEngineIAPITBTDurationMetric     = "codex.responses_api_engine_iapi_tbt.duration_ms"
	ResponsesAPIEngineServiceTBTDurationMetric  = "codex.responses_api_engine_service_tbt.duration_ms"
	// ReasoningReplayCountMetric classifies every completed response's
	// reasoning-replay report (Rust #61017). The `report` tag distinguishes an
	// unavailable report, a report with no removals, a prefix mismatch, and
	// other reported removals.
	ReasoningReplayCountMetric = "codex.responses.reasoning_replay"
	// ReasoningItemsRemovedMetric observes the reported removals per completed
	// response and bounded reason, including zero observations.
	ReasoningItemsRemovedMetric                 = "codex.responses.reasoning_items_removed"
	TurnE2EDurationMetric                       = "codex.turn.e2e_duration_ms"
	TurnTTFTDurationMetric                      = "codex.turn.ttft.duration_ms"
	TurnTTFMDurationMetric                      = "codex.turn.ttfm.duration_ms"
	TurnNetworkProxyMetric                      = "codex.turn.network_proxy"
	TurnMemoryMetric                            = "codex.turn.memory"
	TurnToolCallMetric                          = "codex.turn.tool.call"
	TurnTokenUsageMetric                        = "codex.turn.token_usage"
	TurnCostMicroUSDMetric                      = "codex.turn.cost_microusd"
	TurnUnifiedExecRunningProcessesMetric       = "codex.turn.unified_exec.running_processes"
	GuardianReviewCountMetric                   = "codex.guardian.review"
	GuardianReviewReconsiderationMetric         = "codex.guardian.review.reconsideration"
	GuardianReviewReconsiderationDurationMetric = "codex.guardian.review.reconsideration_duration_ms"
	GuardianReviewDurationMetric                = "codex.guardian.review.duration_ms"
	GuardianReviewTTFTDurationMetric            = "codex.guardian.review.ttft.duration_ms"
	GuardianReviewTokenUsageMetric              = "codex.guardian.review.token_usage"
	GuardianReviewAttemptCountMetric            = "codex.guardian.review.attempt_count"
	GuardianReviewRetryOutcomeMetric            = "codex.guardian.review.retry_outcome"
	GuardianReviewRetryWaitMetric               = "codex.guardian.review.retry_wait_ms"
	GuardianReviewRetryMetric                   = "codex.guardian.review.retry"
	GuardianReviewRouteMetric                   = "codex.guardian.review.route"
	// GuardianReviewTruncationMetric counts one accepted Guardian review input
	// per component and disposition (omitted or truncated), while
	// GuardianReviewTruncationBytesMetric reports that input's original,
	// retained and omitted byte totals (Rust #65313,
	// core/src/guardian/input_budget.rs::finalize).
	GuardianReviewTruncationMetric      = "codex.guardian.review.truncation"
	GuardianReviewTruncationBytesMetric = "codex.guardian.review.truncation.bytes"
	// GuardianV2FastDecisionMetric counts Guardian v2 decisions that skipped the
	// synchronous review, tagged by decision and reason (Rust #41666's
	// `codex.guardian_v2.fast_decision`).
	GuardianV2FastDecisionMetric = "codex.guardian_v2.fast_decision"
	// GuardianHousekeeperOutputViolationMetric counts the routing answers the
	// Guardian v3 housekeeper had to repair, tagged by reason (Rust #65610
	// HousekeeperSampler::record_output_violation).
	GuardianHousekeeperOutputViolationMetric = "codex.guardian_v3.housekeeper.output_violation"
	// GuardianHousekeeperSkippedOriginalsMetric counts the originals a Guardian
	// v3 housekeeper reply or route skipped, tagged by reason (Rust #65777
	// HousekeeperSampler::record_skipped).
	GuardianHousekeeperSkippedOriginalsMetric = "codex.guardian_v3.housekeeper.skipped_originals"

	GuardianContextRequestTokensMetric   = "codex.guardian.context.request_tokens"
	GuardianContextSectionCostMetric     = "codex.guardian.context.section_cost"
	GoalCreatedMetric                    = "codex.goal.created"
	GoalResumedMetric                    = "codex.goal.resumed"
	GoalCompletedMetric                  = "codex.goal.completed"
	GoalBudgetLimitedMetric              = "codex.goal.budget_limited"
	GoalUsageLimitedMetric               = "codex.goal.usage_limited"
	GoalBlockedMetric                    = "codex.goal.blocked"
	GoalTokenCountMetric                 = "codex.goal.token_count"
	GoalDurationSecondsMetric            = "codex.goal.duration_s"
	PluginInstallElicitationSentMetric   = "codex.plugins.install_elicitation.sent"
	PluginInstallSuggestionMetric        = "codex.plugins.install_suggestion"
	CuratedPluginsStartupSyncMetric      = "codex.plugins.startup_sync"
	CuratedPluginsStartupSyncFinalMetric = "codex.plugins.startup_sync.final"
	HookRunMetric                        = "codex.hooks.run"
	HookRunDurationMetric                = "codex.hooks.run.duration_ms"

	// StartupPhaseDurationMetric measures coarse startup phases, tagged by
	// low-cardinality phase and status.
	StartupPhaseDurationMetric = "codex.startup.phase.duration_ms"
	// StartupPrewarmDurationMetric measures the total runtime of a startup
	// prewarm attempt until it completes, tagged by final status.
	StartupPrewarmDurationMetric = "codex.startup_prewarm.duration_ms"
	// StartupPrewarmAgeAtFirstTurnMetric measures the age of the startup prewarm
	// attempt when the first real turn resolves it, tagged by outcome.
	// StartupPrewarmWebsocketCheckMetric counts the warmup's cached-WebSocket
	// check, tagged by outcome and input mode (Rust #48812).
	StartupPrewarmWebsocketCheckMetric = "codex.startup_prewarm.websocket_check"
	// ShellSnapshotDurationMetric measures one shell-snapshot capture attempt
	// (Rust core/src/shell_snapshot.rs), tagged by version and success. The v2
	// exec-server sample also carries purpose, attempt, shell and sandbox plus
	// the bounded failure reason (Rust #43454).
	ShellSnapshotDurationMetric = "codex.shell_snapshot.duration_ms"
	// ShellSnapshotCountMetric counts shell-snapshot capture attempts, tagged by
	// version, success, the v2 diagnostic labels and the failure reason when one
	// failed.
	ShellSnapshotCountMetric = "codex.shell_snapshot"
	// ShellSnapshotCommandMetric counts one eligible command preparation that
	// considered the session's shell snapshot (Rust #51347
	// core/src/tools/runtimes/unified_exec/snapshot_metrics.rs), tagged by
	// version, the snapshot availability state and whether the replay wrapper
	// was selected (`used`) or normal shell startup was used (`fallback`).
	ShellSnapshotCommandMetric = "codex.shell_snapshot.command"
	// ShellSnapshotCommandWaitMetric measures how long that preparation waited
	// for the snapshot before the command started, with the same tags.
	ShellSnapshotCommandWaitMetric              = "codex.shell_snapshot.wait_ms"
	StartupPrewarmAgeAtFirstTurnMetric          = "codex.startup_prewarm.age_at_first_turn_ms"
	ThreadStartedMetric                         = "codex.thread.started"
	ThreadSkillsEnabledTotalMetric              = "codex.thread.skills.enabled_total"
	ThreadSkillsKeptTotalMetric                 = "codex.thread.skills.kept_total"
	ThreadSkillsDescriptionTruncatedCharsMetric = "codex.thread.skills.description_truncated_chars"
	ThreadSkillsTruncatedMetric                 = "codex.thread.skills.truncated"
	// ThreadToolsNamespacesTotalMetric and ThreadToolsFragmentBytesMetric
	// measure the deferred tool namespace block before and after its 4 KiB cap,
	// tagged by stage (before/after) and kind (snapshot/delta) (Rust #47873).
	ThreadToolsNamespacesTotalMetric = "codex.thread.tools.namespaces_total"
	ThreadToolsFragmentBytesMetric   = "codex.thread.tools.fragment_bytes"

	// GuardianTurnBlockingDurationMetric measures, per turn, the union of the
	// thread's pending approval waits the turn serviced, tagged by outcome
	// (completed/aborted) (Rust #55591, ext/guardian-reviewer/src/blocking.rs).
	GuardianTurnBlockingDurationMetric = "codex.guardian.turn.blocking_ms"
	// GuardianDecisionDurationMetric measures the complete Guardian approval
	// decision -- fast decisions, preparation and cancellation alongside the
	// model review that GuardianReviewDurationMetric covers (Rust #51330,
	// f5fa209bb0, ext/guardian-reviewer/src/routing.rs).
	GuardianDecisionDurationMetric = "codex.guardian.decision.duration_ms"
	// GuardianDenialLimitReachedMetric counts the turn interruptions automatic
	// approval review caused by reaching the turn's denial limit (Rust #51334,
	// ext/guardian-reviewer/src/review.rs `codex.guardian.denial_limit_reached`).
	GuardianDenialLimitReachedMetric = "codex.guardian.denial_limit_reached"
	// MultiAgentWaitDurationMetric measures a completed multi-agent wait, tagged
	// by the outcome the wait observed (Rust #51332,
	// core/src/tools/handlers/multi_agents_v2/wait.rs).
	MultiAgentWaitDurationMetric = "codex.multi_agent.wait.duration_ms"
	// MultiAgentResultDeliveryMetric counts terminal sub-agent results handed to
	// their parent thread, tagged by the delivery outcome (Rust #51331,
	// core/src/agent/control/completion.rs).
	MultiAgentResultDeliveryMetric = "codex.multi_agent.result_delivery"
	// MultiAgentSpawnFailureMetric counts failed multi-agent spawns, tagged by
	// the reason, the bounded failure origin (`detail`) and the error's semantic
	// kind (`error_kind`) plus the fork mode and multi-agent version (Rust
	// #51355, otel/src/metrics/names.rs `MULTI_AGENT_SPAWN_FAILURE_METRIC`, whose
	// classifications were added in otel/src/events/session_telemetry.rs).
	MultiAgentSpawnFailureMetric = "codex.multi_agent.spawn.failure"
	// MultiAgentSpawnPhaseDurationMetric measures successful multi-agent spawn
	// phases, tagged by bounded fork/version/history/product dimensions (Rust
	// #47984, otel/src/metrics/names.rs
	// MULTI_AGENT_SPAWN_PHASE_DURATION_METRIC).
	MultiAgentSpawnPhaseDurationMetric = "codex.multi_agent.spawn.phase.duration_ms"
	// MultiAgentSpawnedMetric counts successful subagent spawns (Rust #62567,
	// otel/src/metrics/names.rs MULTI_AGENT_SPAWNED_METRIC).
	MultiAgentSpawnedMetric = "codex.multi_agent.spawned"
	// MultiAgentTurnLifecycleMetric counts child turn attempt starts and their
	// single outcome (Rust #62567 MULTI_AGENT_TURN_LIFECYCLE_METRIC).
	MultiAgentTurnLifecycleMetric = "codex.multi_agent.turn.lifecycle"
	// MultiAgentStopAcceptedMetric counts accepted close_agent/interrupt_agent
	// calls, including stops of idle or unloaded targets (Rust #62567
	// MULTI_AGENT_STOP_ACCEPTED_METRIC).
	MultiAgentStopAcceptedMetric = "codex.multi_agent.stop_accepted"
)

// GuardianHousekeeperDescriptionBytesMetric measures one UTF-8 byte length per
// channel description the housekeeper model generated, before filtering,
// deduplication or truncation (Rust #65727
// HousekeeperSampler::record_description_bytes).
const GuardianHousekeeperDescriptionBytesMetric = "codex.guardian_v3.housekeeper.description_bytes"

// ConversationTurnCountMetric mirrors config.rs's local
// CONVERSATION_TURN_COUNT_METRIC.
const ConversationTurnCountMetric = "codex.conversation.turn.count"

// AdditionalContextValueBytesBuckets mirrors Rust
// ADDITIONAL_CONTEXT_VALUE_BYTES_BUCKETS (#63843): logarithmic byte buckets
// through 4 MiB, with a 40 KiB boundary near the truncation cap.
var AdditionalContextValueBytesBuckets = additionalContextValueBytesBuckets()

func additionalContextValueBytesBuckets() []float64 {
	buckets := append(metrics.ContextLogBuckets(22), 40*1024)
	sort.Float64s(buckets)
	out := buckets[:0]
	for _, bucket := range buckets {
		if len(out) == 0 || out[len(out)-1] != bucket {
			out = append(out, bucket)
		}
	}
	return out
}
