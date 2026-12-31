package turn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex_go/codexapi"
	"codex_go/eventmap"
	"codex_go/model"
	"codex_go/protocol"
	"codex_go/state"
	"codex_go/tool"
	"github.com/google/uuid"
)

type AgentLoopOptions struct {
	Agent                   model.AgentRunner
	Dispatcher              *ToolDispatcher
	SteerMailbox            *SteerMailbox
	MaxTurns                int
	Now                     func() time.Time
	ExecutedToolCalls       *ExecutedToolCallRecorder
	ToolRegistrationMetrics ToolRegistrationMetricSink
	// TurnMetrics receives the per-sampling-request timings, including the
	// pre-sampling overhead (Rust #64799).
	TurnMetrics            SamplingDurationMetricSink
	ToolRegistrationCounts func() tool.RegistrationCounts
	// DeferMailboxPreemption mirrors the `features.defer_mailbox_preemption`
	// gate (#47913, UnderDevelopment, default off): when set, a response keeps
	// its remaining tool calls even after a commentary/partial-answer boundary
	// completed while inter-agent mail is queued. The default keeps Rust's
	// behavior, where the sampling request stops at that boundary and the queued
	// mail reaches the next request (#49262, #51249).
	DeferMailboxPreemption bool
}

type SamplingFollowUpContext struct {
	Response     *model.AgentResponse
	Usage        model.AgentUsage
	Iteration    int
	HasToolCalls bool
}

type SamplingFollowUp func(*SamplingFollowUpContext) []any

// CompletionHookContext describes a response that has reached the turn's
// completion boundary. The hook runs after ordinary follow-up and mailbox
// input have been exhausted, matching Rust's Stop/SubagentStop placement.
type CompletionHookContext struct {
	Response       *model.AgentResponse
	Iteration      int
	Model          string
	PermissionMode string
	StopHookActive bool
	// PromptInput is the turn's first sampling request input, so a completion
	// hook can describe the prompt the model was asked to answer. It is nil on
	// the follow-up iterations a Stop hook's continuation produces, matching
	// Rust's first-attempt capture in `run_legacy_after_agent_hook`.
	PromptInput []any
}

// CompletionHookResult controls whether a terminal response is accepted or
// sampled again with hook-supplied user input.
type CompletionHookResult struct {
	Continue   []any
	ShouldStop bool
}

// CompletionHook runs Stop/SubagentStop at the final sampling boundary.
type CompletionHook func(context.Context, *CompletionHookContext) (*CompletionHookResult, error)

// SamplingSettlement settles one completed response's accounting before its
// tool calls are dispatched (Rust #61577/#61958: the terminal response is
// billed before `SessionBudgetExceeded` can fail the turn). An error is
// terminal for the reporting turn, but the loop keeps the response's output,
// usage and tool-call history in its result so the caller can persist them
// before reporting the failure.
type SamplingSettlement func(*SamplingFollowUpContext) error

// StepInputItemsProvider supplies request-scoped context that must be rebuilt
// from the model captured for each sampling step. The returned items join the
// turn's input history so later steps continue to see the same world-state
// transition exactly once.
type StepInputItemsProvider func(ctx context.Context, iteration int, modelID string, reasoningEffort string) ([]any, error)

// SamplingCompactionContext carries the state of an in-flight sampling
// iteration to a mid-turn compaction callback.
type SamplingCompactionContext struct {
	// Context is the sampling loop context; cancelled turns must not launch new
	// speculative work.
	Context      context.Context
	Response     *model.AgentResponse
	Usage        model.AgentUsage
	Iteration    int
	HasToolCalls bool
	// Result is the agent loop's in-progress result. The callback may read
	// the accumulated responses, tool executions, and input items to build
	// the compaction request.
	Result *AgentLoopResult
}

// SamplingCompactionResult describes a mid-turn roll-over compaction.
type SamplingCompactionResult struct {
	// Compacted reports whether the callback compacted the conversation.
	Compacted bool
	// ResetWindow reports a context-window reset that does not replace the
	// conversation history (Rust's token-budget new_context tool). The loop
	// keeps the sampled responses and pending tool calls when set.
	ResetWindow bool
	// InputItems replaces the in-memory conversation items the loop continues
	// with after the compaction.
	InputItems []any
	// PreviousResponseID restarts the conversation after the compaction.
	// Empty starts a fresh stored response for the compacted history.
	PreviousResponseID string
}

// SamplingCompaction is invoked while a turn still needs follow-up and the
// caller's compaction policy reports the token limit is reached. It mirrors
// Rust's mid-turn roll-over: the turn's history is compacted in place and the
// sampling loop continues against the compacted context instead of executing
// the pending tool calls.
type SamplingCompaction func(*SamplingCompactionContext) (*SamplingCompactionResult, error)
type AssistantMessageCallback func(response *model.AgentResponse, iteration int, hasToolCalls bool)
type ClientMetadataTransform func(map[string]string) map[string]string
type WarningCallback func(message string)
type TokenUsageCallback func(usage model.AgentUsage)

// IncompleteResponseUsageCallback receives the usage a terminal incomplete
// response reported (Rust #53670). The loop invokes it immediately before it
// returns that response's terminal error, so the spend a response reported
// before it stopped is still accounted for even though the turn fails.
type IncompleteResponseUsageCallback func(usage model.AgentUsage)

type AgentLoop struct {
	agent                   model.AgentRunner
	dispatcher              *ToolDispatcher
	steerMailbox            *SteerMailbox
	now                     func() time.Time
	executedToolCalls       *ExecutedToolCallRecorder
	toolRegistrationMetrics ToolRegistrationMetricSink
	turnMetrics             SamplingDurationMetricSink
	toolRegistrationCounts  func() tool.RegistrationCounts
	deferMailboxPreemption  bool
}

// AgentStepSettings are the execution settings that issue one sampling step
// (Rust session::step_settings::ResolvedStepSettings as the loop observes it).
// The loop asks for them before every step after the first, so a mid-turn
// turn/settings/update applies to the following step instead of only to the
// next turn.
type AgentStepSettings struct {
	Model            string
	ReasoningEffort  string
	ReasoningSummary string
	ServiceTier      string
	ClientMetadata   map[string]string
	// RequestCountry replaces the trusted host country for later sampling steps.
	// Nil preserves the current value (Rust #61535 TurnSettingsUpdate).
	RequestCountry *protocol.RequestCountry
	// HookPermissionMode is the step's effective approval policy in the hook
	// vocabulary (Rust #45248 hook_permission_mode(step_context.settings)).
	HookPermissionMode string
}

// ContinuedSamplingCallback runs after a sampling response and its completed
// items have been observed, when the turn will issue another model request.
// Hosts use it to publish per-response token_count events at the same boundary
// as Rust's send_token_count_event after in-flight tools drain.
type ContinuedSamplingCallback func(response *model.AgentResponse, ctx *ContinuedSamplingContext)

// ContinuedSamplingContext describes the response whose sampling step is
// ending and why another model request follows.
type ContinuedSamplingContext struct {
	Iteration    int
	HasToolCalls bool
}

// AudioTrimResult describes the model-visible history rewrite produced for one
// sampling request. HistoryOffset/HistoryItemCount address the conversation
// history segment inside the assembled input; Items are its replacement. The
// loop keeps declarations, initial context, current prompt, post-prompt items
// and request-scoped step items outside that segment intact.
type AudioTrimResult struct {
	HistoryOffset         int
	HistoryItemCount      int
	Items                 []any
	ResetPreviousResponse bool
	// DiscardWebsocketContinuation requests a full-input WebSocket frame for
	// the retried request (Rust discard_websocket_continuation("audio_retry")).
	DiscardWebsocketContinuation bool
}

// SamplingAudioRecoveryInfo carries the exact outbound request state to an
// audio rejection handler. HistoryOffset/HistoryItemCount address only the
// conversation history segment inside Submission; PostPromptItemCount records
// how many trailing items are request-only post-prompt items.
type SamplingAudioRecoveryInfo struct {
	Submission          []any
	HistoryOffset       int
	HistoryItemCount    int
	PostPromptItemCount int
	PreviousResponseID  string
	CanRetry            bool
	OutputStarted       bool
	RetryCount          int
	// FinalInputItems is the exact model-visible input of the last submitted
	// attempt (including any trimmed history and post-prompt items). Hosts use
	// it to attribute a terminal audio rejection after retries.
	FinalInputItems []any
}

// PreSamplingAudioTrimCallback may install an audio-only checkpoint before one
// sampling request. It receives the assembled input items and may return a
// history-only replacement for this sampling request.
type PreSamplingAudioTrimCallback func(context.Context, int, []any) (*AudioTrimResult, error)

// AudioRejectionRecovery installs a recovery checkpoint after a provider audio
// rejection. A non-nil replacement means another sampling attempt has a
// smaller input and should be issued. removedRejectedInline is true when a
// terminal recording rejection deleted the inline occurrence and the turn
// must still fail.
type AudioRejectionRecovery func(context.Context, error, SamplingAudioRecoveryInfo) (replacement *AudioTrimResult, removedRejectedInline bool, err error)

type AgentLoopRequest struct {
	// SamplingInterrupt is installed only for an opted-in V2 child.
	SamplingInterrupt *SamplingInterrupt
	Prompt            string
	// PromptResponseItemID is the core-assigned Responses id for a shorthand
	// Prompt (Rust #70194). Empty keeps the plain model.UserMessageInputItem id.
	PromptResponseItemID    string
	Instructions            string
	Model                   string
	ToolMode                string
	DisableCodeModeFallback bool
	// InterruptOnCancel asks a cancelled Responses Lite sampling request to
	// interrupt upstream and drain its terminal event (Rust #57864).
	InterruptOnCancel bool
	ProviderID        string
	TaskKind          model.AgentTaskKind
	ThreadID          string
	// SessionID is the Responses session identity, which differs from ThreadID
	// for host-owned internal sessions that reuse their parent session
	// (Rust #39994). Empty keeps the thread-id fallback.
	SessionID string
	TurnID    string
	// Ephemeral mirrors Rust's `turn_context.config.ephemeral`: the thread
	// intentionally skips durable persistence, so attachment uploads made while
	// preparing this turn's requests carry that intent (Rust #51517).
	Ephemeral  bool
	Originator string
	UserAgent  string
	// RequiredCyberAccessPrograms is the host-installed per-thread requirement
	// (Rust #59754): every model request must send one of these programs.
	RequiredCyberAccessPrograms []string
	InputItems                  []any
	// PostPromptInputItems are appended after the prompt's user message (and
	// after InputItems when there is no prompt) for the first sampling request,
	// then folded into the turn's input for later iterations. Rust records
	// trusted reasoning-effort configuration updates after accepted input.
	PostPromptInputItems []any
	SteerMailbox         *SteerMailbox
	// TurnTrigger and RealtimeHandoffProvenance classify the turn's initial input
	// for tool attribution (Rust #65370). Both stay in memory.
	TurnTrigger               string
	RealtimeHandoffProvenance map[string]any `json:"-"`
	Tools                     []any
	// ToolsForStep rebuilds the tool list when a later sampling step selects a
	// different model. It lets model-catalog Code Mode messages follow mid-turn
	// model changes (Rust #47118).
	ToolsForStep func(model string) []any
	// UnifiedImageBudget is the turn-start unified_image_budget_enabled value;
	// UnifiedImageBudgetForModel refreshes it per sampling step.
	UnifiedImageBudget bool
	// UnifiedImageBudgetForModel reports unified_image_budget_enabled for the
	// model of the sampling step, so request image preparation follows it.
	UnifiedImageBudgetForModel func(model string) bool
	// IncludeUsageAttribution keeps per-item usage attribution in the stream
	// (threads with raw-event subscriptions, Rust #63219).
	IncludeUsageAttribution bool
	// SafeImageDecoder carries the safe_image_decoder feature into every
	// sampling request.
	SafeImageDecoder   bool
	HostedTools        []any
	Store              bool
	PreviousResponseID string
	// PreviousResponseFromPrewarm marks PreviousResponseID as the response a
	// prewarm prepared, so only the first sampling request is tagged
	// after_prewarm (Rust #48812).
	PreviousResponseFromPrewarm bool
	ParallelToolCalls           bool
	ReasoningEffort             string
	ReasoningSummary            string
	// DropReasoningEffortUpdates removes saved configuration_update items from
	// the request copy when the effective model/provider does not support them
	// (Rust #46530).
	DropReasoningEffortUpdates   bool
	ConcurrentReasoningSummaries bool
	ModelVerbosity               string
	IncludeTimingMetrics         bool
	BetaFeaturesHeader           string
	ItemIDsEnabled               bool
	ServiceTier                  string
	// UsageTags carries the turn's scalar-only usage diagnostics document (Rust
	// core::feedback_config::usage_tags, #46501); the sampling-request span
	// records it as the `tags_json` field.
	UsageTags      map[string]string
	PromptCacheKey string
	// PromptCacheTTL requests a per-turn minimum prompt-cache lifetime ("30m"
	// or "12h"); empty omits prompt_cache_options (Rust #59480).
	PromptCacheTTL string
	// CyberAccessProgram is the turn's selected cyber access program (core
	// snake_case, empty when none was selected or the provider is not OpenAI).
	// Rust carries it on the turn context and copies it into every Prompt
	// (#44893), so it reaches the request body only for a ChatGPT account.
	CyberAccessProgram string
	// RequestCountry is the trusted host country captured for this turn's
	// Responses requests (Rust #61535).
	RequestCountry          protocol.RequestCountry
	ClientMetadata          map[string]string
	ClientMetadataTransform ClientMetadataTransform
	// RefreshClientMetadata refreshes the request metadata right before a WebSocket
	// generation frame is built, so same-turn Git results published during
	// connection setup still reach the model (Rust #65158).
	RefreshClientMetadata ClientMetadataTransform
	// Trace is the W3C trace context of the request that started this turn
	// (Rust's `request_trace`), forwarded to every model request the turn makes.
	Trace *protocol.W3CTraceContext
	// CWD is the turn's working directory, reported on the sampling-request span
	// like Rust's `run_sampling_request` instrumentation.
	CWD string
	// OnModelRequest observes each sampling request attempt (Rust #55144).
	// Output is diagnostic only and cannot veto the request or alter context.
	OnModelRequest ModelRequestHook
	// OnInputPrepared receives the first sampling request after its prompt and
	// harness-owned declaration prefix have been assembled.
	OnInputPrepared func(input []any) error
	// Tracer, when set, opens the turn loop's spans (Rust's per-turn
	// instrumentation).
	Tracer SpanTracer
	// StepSettings, when set, refreshes the model, reasoning effort, and client
	// metadata of every step after the first (Rust Session::update_step_settings
	// reaching a later sampling step).
	StepSettings func() *AgentStepSettings
	// StepSettingsContext awaits host I/O at later step boundaries. It takes
	// precedence over StepSettings and can abort capture with ctx cancellation.
	StepSettingsContext func(context.Context) (*AgentStepSettings, error)
	// SamplingStepContext captures host settings shared by sampling and its tools.
	SamplingStepContext func(context.Context, string, string) context.Context
	// ProjectModelItem attaches host metadata from the issuing sampling step.
	ProjectModelItem func(context.Context, *model.AgentItem)
	// StepInputItems, when set, rebuilds request-scoped context for the model
	// selected for this step (Rust context/world_state built from StepContext).
	StepInputItems               StepInputItemsProvider
	AttestationProvider          codexapi.AttestationProvider
	OutputSchema                 any
	DisableHostedImageGeneration bool
	PostToolInputItems           ToolPostExecutionInputItems
	OnToolStarted                ToolStartedCallback
	OnToolCallRecorded           ToolCallRecordedCallback
	OnToolCompleted              ToolCompletedCallback
	EmitCodeModeNestedLifecycle  bool
	OnCodeModeNotify             CodeModeNotifyCallback
	OnWarning                    WarningCallback
	Timing                       *TimingState
	// CriticalPathTiming enables direct-tool dependency-path capture for this
	// root-agent turn (Rust #57201, default-off feature).
	CriticalPathTiming bool
	SamplingFollowUp   SamplingFollowUp
	CompletionHook     CompletionHook
	SamplingSettlement SamplingSettlement
	SamplingCompaction SamplingCompaction
	// AudioHistoryOffset/Count identify the assembled history segment replaced
	// by audio-only checkpoints. Count is zero for the full pre-post-prompt input.
	AudioHistoryOffset    int
	AudioHistoryItemCount int
	// PreSamplingAudioTrim is the host audio-budget hook (#66469). It may
	// replace the request history with an audio-trimmed checkpoint before a
	// sampling request is assembled.
	PreSamplingAudioTrim PreSamplingAudioTrimCallback
	// PrepareAudioRecovery captures the exact outbound submission before each
	// sampling attempt so rejection recovery never reads live history that may
	// have moved on (Rust compact_audio::Recovery::prepare).
	PrepareAudioRecovery func(submission []any)
	// RecoverAudioRejection handles a provider audio rejection before output
	// starts (Rust #66469 compact_audio::Recovery). canRetry is false when the
	// step was preempted or mailbox delivery interrupted the attempt.
	RecoverAudioRejection AudioRejectionRecovery
	// WorkerSelfStop enables Rust #65025's V3 worker self-stop: a worker that
	// targets itself with interrupt_agent finishes its tool batch and skips the
	// automatic model follow-up unless a send_message call in that batch failed.
	// Pending input can still request another model step.
	WorkerSelfStop bool
	// SamplingCheckpoint returns the highest persisted history identity visible
	// before a regular inference request. It is captured before dispatch, so
	// input appended while the request runs remains pending (Rust #59404).
	SamplingCheckpoint func() (uint64, bool)
	OnAssistantMessage AssistantMessageCallback
	// OnCompletedResponseItem receives every completed model response item.
	// Hosts use it for opt-in telemetry that must observe a final answer before
	// it is folded into the turn result (Rust #47649).
	OnCompletedResponseItem func(model.AgentItem)
	// OnCompletedResponseItemWithContext, when set, receives every completed
	// response item together with the response that produced it. Hosts use it
	// to record each completed response item at the same boundary as Rust
	// (Rust stream/events output_item_done -> record_completed_response_item),
	// before tool calls dispatch and before the turn boundary.
	OnCompletedResponseItemWithContext func(model.AgentItem, CompletedResponseItemContext)
	// OnCompletedResponse, when set, receives each non-canceled completed model
	// response after all of its item callbacks have run. Hosts use it to persist
	// the per-response TokenUsageRecord at Rust's record_observed_response_completed
	// boundary, before tools run or the next sampling request starts.
	OnCompletedResponse func(response *model.AgentResponse, ctx CompletedResponseItemContext)
	// OnContinuedSampling runs when a completed response will be followed by
	// another model request, after the response's tools have finished. Hosts use
	// it to emit the deferred token_count event at Rust's end-of-step boundary.
	OnContinuedSampling             ContinuedSamplingCallback
	OnTokenUsage                    TokenUsageCallback
	StreamHandler                   model.ResponsesStreamHandler
	ExecutedToolCallMetadataEnabled bool
	// ConnectorResultBodyPassthroughEnabled mirrors
	// features.connector_tool_result_passthrough. It keeps the executed-tool-call
	// recorder alive for connector-only metadata even when ordinary metadata is
	// disabled (Rust #62392).
	ConnectorResultBodyPassthroughEnabled bool
	OnSteerCommitted                      func(count int)
	// OnSteerInputItems, when set, receives the items a steer delivered as they
	// are admitted into the running turn. Rust records admitted input in the
	// hook runtime before it reaches a sampling request (`hook_runtime`), so the
	// host persists the same items here.
	OnSteerInputItems func(items []any)
	// ValidateSteerInput vets the items a steer delivered before they join the
	// conversation. Returning an error fails the turn, mirroring Rust
	// run_hooks_and_record_inputs(...)? on steered input (#58430).
	ValidateSteerInput func(items []any) error
	// InstructionsProvider, when set, supplies the instructions for each model
	// request so a long turn can refresh them between steps. An empty result
	// means the instructions were cleared (Rust #44675).
	InstructionsProvider func() string
	// PreSamplingValidation, when set, runs before every sampling request of the
	// turn; a non-nil error fails the turn before its model request (Rust #51157
	// validates required environment skills there, as a fatal error). It mirrors
	// Rust's `run_turn` placement: the step's world state is recorded first and
	// the check runs immediately before inference.
	PreSamplingValidation AgentPreSamplingValidation
	// CheckWorkBudget refuses new model work once the shared rollout budget is
	// exhausted (Rust RolloutBudget::check_start, #61582). It runs before every
	// generation request and again before a completed response's tools start.
	CheckWorkBudget func() error
	// SettleBeforeToolDispatch charges the completed response and collects its
	// follow-up context before any of its tool calls run. It mirrors Rust's
	// `responses.process_mode = "after_complete_response"` (#61577); streaming
	// keeps the follow-up after dispatch.
	SettleBeforeToolDispatch bool
	// OnIncompleteResponseUsage receives the usage a terminal incomplete
	// response reported, before the loop returns that response's error (Rust
	// #53670 `Session::record_incomplete_response_usage`). The model layer
	// only carries a usage the server actually reported, so the callback is
	// skipped for a missing or malformed usage instead of charging an
	// estimate made up from the partial response.
	OnIncompleteResponseUsage IncompleteResponseUsageCallback
	// IncrementalTools reports the effective incremental-tool mode for this
	// sampling request (Rust #55692 `current_window_uses_incremental_tools`).
	// The registration metric labels it, and prompt construction already used
	// the same decision.
	IncrementalTools bool
}

// CompletedResponseItemContext describes the completed model response that
// produced a response item. It lets hosts persist the same response identity,
// usage, sampling checkpoint, and drained state that the final turn projection
// uses without waiting for the whole turn to finish.
type CompletedResponseItemContext struct {
	Response               *model.AgentResponse
	ResponseIndex          int
	ItemIndex              int
	SampledThroughSequence *uint64
	Drained                bool
}

// AgentPreSamplingValidation is the pre-sampling gate of a turn, invoked with
// the sampling iteration before every model request (Rust #51157).
type AgentPreSamplingValidation func(ctx context.Context, iteration int) error

// ModelRequestHookEvent describes one model request lifecycle milestone.
// ThreadID, TurnID and CWD are supplied by the turn; Kind, RequestID,
// AttemptNumber and ResponseID come from the model attempt that reported it
// (Rust #61562/#61587).
type ModelRequestHookEvent struct {
	Phase         string
	Status        string
	Kind          string
	RequestID     string
	AttemptNumber int
	ResponseID    string
	Error         string
	Model         string
	ThreadID      string
	TurnID        string
	CWD           string
	Usage         *model.AgentUsage
}

// ModelRequestHook is one model request callback. Pre events are
// observation-only; a post event may fail with a terminal accounting error.
type ModelRequestHook func(ctx context.Context, event ModelRequestHookEvent) error

// bridgeModelRequestHook adapts the model attempt hook to the turn event by
// adding the thread, turn and cwd the model layer does not carry (Rust
// #61562's ModelRequestHookInput).
func bridgeModelRequestHook(hook ModelRequestHook, threadID, turnID, cwd string) model.ModelRequestHook {
	if hook == nil {
		return nil
	}
	return func(ctx context.Context, event model.ModelRequestHookEvent) error {
		var usage *model.AgentUsage
		if event.Usage != nil {
			value := *event.Usage
			usage = &value
		}
		return hook(ctx, ModelRequestHookEvent{
			Phase:         event.Phase,
			Status:        event.Status,
			Kind:          string(event.Kind),
			RequestID:     event.RequestID,
			AttemptNumber: event.AttemptNumber,
			ResponseID:    event.ResponseID,
			Error:         event.Error,
			Model:         event.Model,
			ThreadID:      threadID,
			TurnID:        turnID,
			CWD:           cwd,
			Usage:         usage,
		})
	}
}

type AgentLoopResult struct {
	SamplingInterrupted bool
	Response            *model.AgentResponse
	Responses           []*model.AgentResponse
	ToolExecutions      []ToolExecutionResult
	InputItems          []any
	SteerInputItems     []any
	// SteerClientUserMessageIDs stays aligned with SteerInputItems. Entries carry
	// the host-only client correlation id for steered user input.
	SteerClientUserMessageIDs []string
	InitialInputCount         int
	Usage                     model.AgentUsage
	Iterations                int
	TimingProfile             *Profile
	SamplingFollowUps         int
	// SettledResponses counts the completed responses whose bill the sampling
	// settlement already posted (Rust #61958's posted charge). The caller must
	// not charge those responses again when the turn ends without a retained
	// response.
	SettledResponses int
	Compactions      int
	// SamplingError is a terminal accounting failure discovered after a
	// response completed (Rust #61958 `SessionBudgetExceeded` /
	// `UsageAccountingFailed` from `record_rollout_budget_usage`). The turn's
	// output and usage in this result are already settled; the caller persists
	// them and then fails the turn with this error instead of discarding the
	// completed response.
	SamplingError error
	// SampledThroughSequence is the highest input prefix acknowledged by a
	// completed regular request during this turn.
	SampledThroughSequence *uint64
	// ReasoningIncluded is the last server-reported reasoning-inclusion flag of
	// the turn's sampling requests. Rust #55991 seeds token accounting from the
	// model's Responses Lite setting and lets server events override it; the
	// host persists this value so a later resume does not re-estimate retained
	// reasoning the server already counted.
	ReasoningIncluded *bool
}

// postPromptInputItemsForIteration only supplies the turn-level post-prompt
// items to the first sampling request. Later iterations already carry them in
// the accumulated input history, so re-sending them would duplicate the items.
// alignedSteerClientUserMessageIDs pads older or partial results so every
// steer input index has a stable metadata slot.
func alignedSteerClientUserMessageIDs(steer *SteerDrainResult) []string {
	if steer == nil {
		return nil
	}
	out := make([]string, len(steer.InputItems))
	copy(out, steer.ClientUserMessageIDs)
	return out
}

func postPromptInputItemsForIteration(items []any, iteration int) []any {
	if iteration == 0 {
		return items
	}
	return nil
}

// firstPromptInputSnapshot mirrors the first sampling request's model input: the
// recorded items, the turn's user message, then the post-prompt items. Rust reads
// the same prompt when it captures the legacy notify messages.
func promptUserMessageInputItem(prompt string, id string) any {
	if strings.TrimSpace(id) == "" {
		return model.UserMessageInputItem(prompt)
	}
	return model.UserMessageInputItemWithID(prompt, id)
}

func firstPromptInputSnapshot(inputItems []any, prompt string, promptResponseItemID string, postPrompt []any) []any {
	snapshot := make([]any, 0, len(inputItems)+1+len(postPrompt))
	snapshot = append(snapshot, inputItems...)
	if message := promptUserMessageInputItem(prompt, promptResponseItemID); message != nil {
		snapshot = append(snapshot, message)
	}
	snapshot = append(snapshot, postPrompt...)
	return snapshot
}

// responseStreamEventAcceptedOutput mirrors Rust sampling_output: created,
// moderation, guardian, and reasoning-summary-part events are provisional.
// Content deltas, completed items, completion, and non-empty tool calls mark
// output as accepted and make audio recovery unsafe.
func responseStreamEventAcceptedOutput(event *model.ResponsesStreamEvent) bool {
	if event == nil {
		return false
	}
	switch event.Kind {
	case model.ResponsesStreamEventServerModel,
		model.ResponsesStreamEventModelVerify,
		model.ResponsesStreamEventSafetyBuffer,
		model.ResponsesStreamEventReasoning,
		model.ResponsesStreamEventRateLimits,
		model.ResponsesStreamEventModelsETag,
		model.ResponsesStreamEventCreated,
		model.ResponsesStreamEventModeration,
		model.ResponsesStreamEventGuardianAssessment,
		model.ResponsesStreamEventReasoningSummaryPartAdded:
		return false
	case model.ResponsesStreamEventCompleted, model.ResponsesStreamEventOutputDone:
		return true
	case model.ResponsesStreamEventOutputAdded:
		if event.Item == nil {
			return false
		}
		switch event.Item.Type {
		case "function_call":
			return event.Item.Arguments != ""
		case "custom_tool_call":
			return event.Item.Input != ""
		default:
			return agentItemRecordsTTFT(event.Item)
		}
	case model.ResponsesStreamEventOutputText,
		model.ResponsesStreamEventToolInputDelta,
		model.ResponsesStreamEventReasoningSummaryTextDelta,
		model.ResponsesStreamEventReasoningTextDelta:
		return event.Delta != ""
	default:
		return false
	}
}

// replaceSamplingHistorySegment rewrites only the conversation history segment
// of a sampling input. Declarations, context, prompt, post-prompt and step
// items around that segment keep their exact position and payload.
func replaceSamplingHistorySegment(inputItems []any, historyOffset int, historyItemCount int, history []any) []any {
	if historyOffset < 0 {
		historyOffset = 0
	}
	if historyOffset > len(inputItems) {
		historyOffset = len(inputItems)
	}
	if historyItemCount < 0 {
		historyItemCount = 0
	}
	if historyOffset+historyItemCount > len(inputItems) {
		historyItemCount = len(inputItems) - historyOffset
	}
	replacement := make([]any, 0, len(inputItems)-historyItemCount+len(history))
	replacement = append(replacement, inputItems[:historyOffset]...)
	replacement = append(replacement, history...)
	replacement = append(replacement, inputItems[historyOffset+historyItemCount:]...)
	return replacement
}

func (r *AgentLoopResult) ModelResponses() []*model.AgentResponse {
	if r == nil {
		return nil
	}
	out := make([]*model.AgentResponse, 0, len(r.Responses)+1)
	seen := map[*model.AgentResponse]struct{}{}
	for _, response := range r.Responses {
		if response == nil {
			continue
		}
		if _, ok := seen[response]; ok {
			continue
		}
		seen[response] = struct{}{}
		out = append(out, response)
	}
	if r.Response != nil {
		if _, ok := seen[r.Response]; !ok {
			out = append(out, r.Response)
		}
	}
	return out
}

func NewAgentLoop(options *AgentLoopOptions) *AgentLoop {
	if options == nil {
		options = &AgentLoopOptions{}
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &AgentLoop{
		agent:                   options.Agent,
		dispatcher:              options.Dispatcher,
		steerMailbox:            options.SteerMailbox,
		now:                     now,
		executedToolCalls:       options.ExecutedToolCalls,
		toolRegistrationMetrics: options.ToolRegistrationMetrics,
		turnMetrics:             options.TurnMetrics,
		toolRegistrationCounts:  options.ToolRegistrationCounts,
		deferMailboxPreemption:  options.DeferMailboxPreemption,
	}
}

func (l *AgentLoop) Run(ctx context.Context, request *AgentLoopRequest) (*AgentLoopResult, error) {
	if l == nil || l.agent == nil {
		return nil, errors.New("agent loop runner is nil")
	}
	if request == nil {
		return nil, model.ErrInvalidAgentRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result := &AgentLoopResult{
		InputItems:        append([]any(nil), request.InputItems...),
		InitialInputCount: len(request.InputItems),
	}
	timing := request.Timing
	if timing == nil {
		timing = NewTimingState()
	}
	// Enable once: turn-runtime callers may already have started capture before
	// the agent loop runs, and re-enabling would reset the recorded path.
	if request.CriticalPathTiming && !timing.CriticalPathCaptureEnabled() {
		timing.EnableCriticalPath()
	}
	timing.MarkTurnStarted(l.now())
	prompt := strings.TrimSpace(request.Prompt)
	promptAppended := false
	postPromptItems := request.PostPromptInputItems
	postPromptAppended := false
	previousResponseID := strings.TrimSpace(request.PreviousResponseID)
	clientMetadata := transformClientMetadata(request.ClientMetadata, request.ClientMetadataTransform)
	refreshClientMetadata := request.RefreshClientMetadata
	stopHookActive := false
	// A replacement compaction discards the pending tool calls that triggered it
	// and asks the model to plan again from the compacted history. If that fresh
	// request is still above the proactive token limit, compacting it again before
	// dispatching any tool makes no progress and can loop forever. Require one
	// successful post-compaction tool batch before another replacement compaction.
	postCompactionToolProgressRequired := false
	// Rust records the legacy notify messages from the turn's first prompt, so a
	// Stop hook's continuation never rewrites them.
	var firstPromptInput []any
	continueFromCompletionHook := func(hookCtx context.Context, response *model.AgentResponse, iteration int, stepModel string, permissionMode string) (bool, error) {
		if request.CompletionHook == nil {
			return false, nil
		}
		completion, err := request.CompletionHook(hookCtx, &CompletionHookContext{
			Response:       response,
			Iteration:      iteration,
			Model:          stepModel,
			PermissionMode: permissionMode,
			StopHookActive: stopHookActive,
			PromptInput:    firstPromptInput,
		})
		if err != nil {
			return false, err
		}
		if completion == nil || len(completion.Continue) == 0 || completion.ShouldStop {
			return false, nil
		}
		result.InputItems = append(result.InputItems, completion.Continue...)
		stopHookActive = true
		return true, nil
	}
	for iteration := 0; ; iteration++ {
		if request.SamplingInterrupt.Requested() {
			result.SamplingInterrupted = true
			notifyContinuedSampling(request, nil, 0, false)
			return result, nil
		}
		// Rust session/turn.rs accepts mailbox delivery for the current turn
		// whenever a sampling request reported needs_follow_up: the turn is
		// continuing, so mail queued after a terminal-looking item is consumed by
		// this turn instead of waiting for a later one.
		if iteration > 0 {
			l.steerMailbox.AcceptMailboxDeliveryForCurrentTurn(request.ThreadID, request.TurnID)
		}
		// The step's captured settings refresh the step first, so a mid-turn
		// settings update applies here (Rust Session::update_step_settings); a
		// steer's own metadata then wins for the keys it defines, and later
		// steps keep it because the steer path records it on the turn.
		stepModel := strings.TrimSpace(request.Model)
		stepReasoningEffort := request.ReasoningEffort
		stepReasoningSummary := request.ReasoningSummary
		stepServiceTier := request.ServiceTier
		stepRequestCountry := request.RequestCountry
		stepHookPermissionMode := ""
		if iteration > 0 && (request.StepSettings != nil || request.StepSettingsContext != nil) {
			var settings *AgentStepSettings
			if request.StepSettingsContext != nil {
				var err error
				settings, err = request.StepSettingsContext(ctx)
				if err != nil {
					return nil, err
				}
			} else {
				settings = request.StepSettings()
			}
			if settings != nil {
				if modelID := strings.TrimSpace(settings.Model); modelID != "" {
					stepModel = modelID
				}
				stepReasoningEffort = settings.ReasoningEffort
				stepReasoningSummary = settings.ReasoningSummary
				stepServiceTier = settings.ServiceTier
				if settings.RequestCountry != nil {
					stepRequestCountry = *settings.RequestCountry
				}
				if mode := strings.TrimSpace(settings.HookPermissionMode); mode != "" {
					stepHookPermissionMode = mode
				}
				if len(settings.ClientMetadata) > 0 {
					clientMetadata = transformClientMetadata(settings.ClientMetadata, request.ClientMetadataTransform)
				}
			}
		}
		// Rust #61583: an exhausted shared budget no longer admits turn input,
		// so queued mail stays pending instead of reopening the turn.
		var steer *SteerDrainResult
		var steerErr error
		canTakeInput := workBudgetAllowsNewWork(request)
		if canTakeInput {
			steer, steerErr = drainSteerChecked(l.steerMailbox, request)
			if steerErr != nil {
				return nil, steerErr
			}
		}
		drainedInput := steer != nil && len(steer.InputItems) > 0
		if steer != nil {
			if len(steer.InputItems) > 0 {
				// Rust #65370: the drained input carries the attribution it was admitted
				// with, and injected input has none, so it stays ambiguous.
				if steer.InputOrigin.recordedInput() {
					l.dispatcher.RecordInputOrigin(steer.InputOrigin)
				} else {
					l.dispatcher.RecordInputOrigin(unknownInputOrigin)
				}
				result.InputItems = append(result.InputItems, steer.InputItems...)
				result.SteerInputItems = append(result.SteerInputItems, steer.InputItems...)
				result.SteerClientUserMessageIDs = append(result.SteerClientUserMessageIDs, alignedSteerClientUserMessageIDs(steer)...)
				if request.OnSteerInputItems != nil {
					request.OnSteerInputItems(steer.InputItems)
				}
				if count := userMessageInputItemCount(steer.InputItems); count > 0 && request.OnSteerCommitted != nil {
					request.OnSteerCommitted(count)
				}
			}
			if len(steer.ClientMetadata) > 0 {
				clientMetadata = transformClientMetadata(steer.ClientMetadata, request.ClientMetadataTransform)
			}
		}
		l.dispatcher.SetStepModel(stepModel)
		l.dispatcher.SetStepSettings(stepModel, stepReasoningEffort, stepHookPermissionMode)
		if request.StepInputItems != nil {
			items, err := request.StepInputItems(ctx, iteration, stepModel, stepReasoningEffort)
			if err != nil {
				return nil, err
			}
			if len(items) > 0 {
				result.InputItems = append(result.InputItems, items...)
			}
		}
		discardWebsocketContinuation := false
		inputItems := append([]any(nil), result.InputItems...)
		if iteration > 0 && len(inputItems) == 0 {
			if userMessage := promptUserMessageInputItem(prompt, request.PromptResponseItemID); userMessage != nil {
				inputItems = append(inputItems, userMessage)
			}
		}
		// Rust #66469: proactive audio trimming runs after the sampling input
		// has been assembled for this iteration, including drained steer and
		// request-scoped step context. The host may install an audio-only
		// checkpoint and return the trimmed input for this sampling request.
		if request.PreSamplingAudioTrim != nil {
			trimmed, trimErr := request.PreSamplingAudioTrim(ctx, iteration, append([]any(nil), inputItems...))
			if trimErr != nil {
				return nil, trimErr
			}
			if trimmed != nil {
				// Only the outbound sampling request uses the audio-trimmed
				// history. Context before HistoryOffset, the current prompt,
				// post-prompt items and step items around it stay intact. The
				// turn-level result retains the full history prefix plus any
				// responses/tools recorded afterwards.
				inputItems = replaceSamplingHistorySegment(inputItems, trimmed.HistoryOffset, trimmed.HistoryItemCount, trimmed.Items)
				if trimmed.ResetPreviousResponse {
					previousResponseID = ""
				}
				if trimmed.DiscardWebsocketContinuation {
					discardWebsocketContinuation = true
				}
			}
		}
		var executedToolCallAttachment *ExecutedToolCallAttachment
		if l.executedToolCalls != nil {
			inputItems, executedToolCallAttachment = l.executedToolCalls.AttachPendingToPrompt(inputItems)
		} else {
			// Capture is disabled for this turn: direct records already in
			// history must not reach inference (Rust #45185).
			StripDirectCallMetadata(inputItems)
		}
		// Rust #51157: required environment skills are validated after the step's
		// world state is recorded and before inference, so a missing skill fails
		// the turn without a model request.
		if request.PreSamplingValidation != nil {
			if err := request.PreSamplingValidation(ctx, iteration); err != nil {
				return nil, err
			}
		}
		// Rust #61582: a rollout budget exhausted by another thread in the tree
		// (or by a previous turn) refuses the generation before it is sent.
		if request.CheckWorkBudget != nil {
			if err := request.CheckWorkBudget(); err != nil {
				return nil, err
			}
		}
		// Rust #48135: an instant-interrupt sampling request owns a preemption
		// signal whose watcher cancels it as soon as the turn's queued input
		// holds a user message. The signal reaches every code-mode call this
		// request issues through the step context, including calls received later
		// in the same response.
		stepPreempt, stopStepPreempt := l.dispatcher.BeginStepPreempt(l.steerMailbox)
		// Rust #70124 (StepSelection::AfterSteerCheck): a steer can arrive after
		// the queue was drained but while the step was still being prepared. Only
		// a continuation whose drain left nothing behind rechecks for one, so the
		// opening prompt is always sent first: even a context-only opener must
		// send its prompt before a late steer can end the turn.
		if stepPreempt != nil && iteration > 0 && canTakeInput && !drainedInput && stepPreempt.Cancelled() {
			// Pick up the steer before opening a request that would be
			// interrupted immediately. Nothing was sent, so the abandoned attempt
			// must not consume an iteration.
			if stopStepPreempt != nil {
				stopStepPreempt()
			}
			iteration--
			continue
		}
		sampling := timing.BeginSampling(l.now(), l.turnMetrics)
		// Rust #65370: the attempt freezes the attribution captured with the history
		// it sends, so input admitted after this point reaches the next attempt.
		l.dispatcher.FreezeInputOrigin()
		// Rust #50964: before each sampling request the client compares the full
		// model-visible tool list with the list retained from the previous request
		// (`ModelClientSession::inference_tools_changed`) and, when it changed, the
		// turn profile counts it (`TurnTimingState::record_tools_change`). The
		// retained list survives turns and connection resets, so the first request
		// only establishes the baseline.
		if tracker, ok := l.agent.(model.InferenceToolTracker); ok && tracker.InferenceToolsChanged(request.ThreadID, request.Tools) {
			timing.RecordToolsChange()
		}
		instructions := request.Instructions
		if request.InstructionsProvider != nil {
			instructions = request.InstructionsProvider()
		}
		// Rust instruments the sampling request with `run_sampling_request`, so the
		// client's spans and records land inside the turn's span tree.
		stepCtx, samplingSpan := startSamplingRequestSpan(ctx, request, stepModel)
		if request.SamplingStepContext != nil {
			stepCtx = request.SamplingStepContext(stepCtx, stepModel, stepReasoningEffort)
		}
		// Rust #69525: the renderer selected for this step labels its streamed
		// assistant text and completed agent messages. The step context is
		// shared by every retry of this sampling request.
		rendererFormat := AgentMessageRendererFormat(stepCtx)
		// Rust #49262: `codex.sampling` brackets the sampling phase and ends
		// before the step's tools drain, so a blocked tool does not keep
		// sampling open.
		samplingPhaseSpan := startTurnPhaseSpan(ctx, request, samplingSpan, SamplingPhaseSpanName, TurnPhaseSampling, request.ThreadID, request.TurnID)
		samplingPhaseEnded := false
		endSamplingPhaseSpan := func() {
			if samplingPhaseEnded {
				return
			}
			samplingPhaseEnded = true
			if samplingPhaseSpan != nil {
				samplingPhaseSpan.End()
			}
		}
		if stepPreempt != nil {
			stepCtx = tool.WithCodeModePreempt(stepCtx, stepPreempt)
		}
		// Rust #55644: the sampling request also subscribes to the turn's input
		// activity, so a waiting tool (clock.sleep) ends early when input is
		// queued, including an injection queued before the tool call started.
		stepActivity, stopStepActivity := l.dispatcher.BeginStepActivity(l.steerMailbox)
		if stepActivity != nil {
			stepCtx = tool.WithStepActivity(stepCtx, stepActivity)
		}
		// Rust #65025: the self-stop signal belongs to one sampling attempt, so a
		// retried or later step cannot inherit an earlier worker's stop.
		var workerSelfStop *tool.WorkerSelfStop
		if request.WorkerSelfStop {
			workerSelfStop = tool.NewWorkerSelfStop()
			stepCtx = tool.WithWorkerSelfStop(stepCtx, workerSelfStop)
		}
		// Rust keeps `run_sampling_request` open until the step's in-flight tool
		// futures have been drained, so the step's tool spans (mcp.tools.call and
		// the tool records) nest under it. endSamplingRequestSpan closes the span
		// exactly once on every path that leaves the step.
		samplingSpanEnded := false
		endSamplingRequestSpan := func() {
			if samplingSpanEnded {
				return
			}
			samplingSpanEnded = true
			endSamplingPhaseSpan()
			if stopStepPreempt != nil {
				stopStepPreempt()
				stopStepPreempt = nil
			}
			if stopStepActivity != nil {
				stopStepActivity()
				stopStepActivity = nil
			}
			if samplingSpan != nil {
				samplingSpan.End()
			}
		}
		if samplingSpan != nil {
			// The turn's tool dispatches and code-mode calls propagate this span's
			// W3C carrier (Rust reads it from the current span), and the dispatch
			// context keeps the span itself so spans opened during it parent to the
			// sampling request implicitly.
			ctx = withSpanTraceContext(ctx, samplingSpan)
			stepCtx = withSpanTraceContext(stepCtx, samplingSpan)
		}
		var toolRegistrationCounts tool.RegistrationCounts
		if l.toolRegistrationCounts != nil {
			toolRegistrationCounts = l.toolRegistrationCounts()
		}
		recordToolRegistrationMetrics(l.toolRegistrationMetrics, toolRegistrationCounts, request.ToolMode, request.IncrementalTools)
		stepTools := request.Tools
		if iteration > 0 && request.ToolsForStep != nil {
			stepTools = request.ToolsForStep(stepModel)
		}
		unifiedImageBudget := request.UnifiedImageBudget
		if request.UnifiedImageBudgetForModel != nil {
			unifiedImageBudget = request.UnifiedImageBudgetForModel(stepModel)
		}
		postPromptForIteration := postPromptInputItemsForIteration(postPromptItems, iteration)
		if iteration == 0 {
			firstPromptInput = firstPromptInputSnapshot(inputItems, prompt, request.PromptResponseItemID, postPromptForIteration)
		}
		var sampledThrough *uint64
		if request.SamplingCheckpoint != nil {
			if sequence, ok := request.SamplingCheckpoint(); ok {
				value := sequence
				sampledThrough = &value
			}
		}
		sampleCtx := stepCtx
		toolCtx := stepCtx
		streamHandler := combineResponsesStreamHandlers(request.StreamHandler, timingStreamHandler(timing, l.now))
		// Rust #69546: render a completed agent message before publishing its
		// completion. The result is retained for the accepted response too.
		// The wrapper order is boundary -> label -> renderer -> project -> raw
		// so the renderer sees the step format and the boundary retains the
		// rendered completion while still suppressing events after an interrupt.
		renderedAtStream := map[string]renderedAgentMessageResult{}
		agentRenderIndex := 0
		if project := request.ProjectModelItem; project != nil {
			next := streamHandler
			streamHandler = func(event *model.ResponsesStreamEvent) {
				if event != nil && (event.Kind == model.ResponsesStreamEventOutputAdded || event.Kind == model.ResponsesStreamEventOutputDone) {
					project(stepCtx, event.Item)
				}
				if next != nil {
					next(event)
				}
			}
		}
		if rendererFormat != nil {
			next := streamHandler
			streamHandler = func(event *model.ResponsesStreamEvent) {
				if event != nil && event.Kind == model.ResponsesStreamEventOutputDone && agentMessageAgentItem(event.Item) {
					rendered := &renderedAgentMessageResult{}
					renderCompletedAgentMessage(toolCtx, event.Item, rendered)
					event.Item.Rendering = rendered.rendering.Clone()
					key := responseAgentMessageRenderKey(event.Item, agentRenderIndex)
					agentRenderIndex++
					renderedAtStream[key] = *rendered
				}
				if next != nil {
					next(event)
				}
			}
		}
		if rendererFormat != nil {
			next := streamHandler
			streamHandler = func(event *model.ResponsesStreamEvent) {
				labelAgentMessageFormat(event, rendererFormat)
				if next != nil {
					next(event)
				}
			}
		}
		// Rust #66469: a retryable request holds only provisional events until
		// content, a completed item, or completion is accepted. Keep that state
		// per sampling iteration; transport retries share one iteration.
		var audioOutputStarted atomic.Bool
		var audioOutputMu sync.Mutex
		var boundary *sampledItemBoundary
		var cancelSample context.CancelFunc
		if request.SamplingInterrupt != nil {
			sampleCtx, cancelSample = context.WithCancel(stepCtx)
			boundary = &sampledItemBoundary{stop: request.SamplingInterrupt, cancel: cancelSample}
			var registerErr error
			toolCtx, registerErr = request.SamplingInterrupt.Register(stepCtx, request.TurnID, boundary.interrupt)
			if registerErr != nil {
				cancelSample()
				endSamplingRequestSpan()
				return nil, registerErr
			}
			streamHandler = boundary.handler(streamHandler)
			toolCtx = context.WithValue(toolCtx, itemBoundaryToolsKey{}, true)
		}
		if request.RecoverAudioRejection != nil {
			next := streamHandler
			streamHandler = func(event *model.ResponsesStreamEvent) {
				if event != nil && responseStreamEventAcceptedOutput(event) {
					audioOutputMu.Lock()
					audioOutputStarted.Store(true)
					audioOutputMu.Unlock()
				}
				if next != nil {
					next(event)
				}
			}
		}
		var response *model.AgentResponse
		var err error
		audioRetries := 0
		for {
			renderedAtStream = map[string]renderedAgentMessageResult{}
			agentRenderIndex = 0
			submission := append([]any(nil), inputItems...)
			if len(postPromptForIteration) > 0 {
				submission = append(submission, postPromptForIteration...)
			}
			if request.PrepareAudioRecovery != nil {
				request.PrepareAudioRecovery(submission)
			}
			response, err = l.agent.Run(sampleCtx, &model.AgentRequest{
				Prompt:                       prompt,
				PromptResponseItemID:         request.PromptResponseItemID,
				Instructions:                 instructions,
				InputItems:                   inputItems,
				PostPromptInputItems:         postPromptForIteration,
				Tools:                        append([]any(nil), stepTools...),
				IncrementalTools:             request.IncrementalTools,
				Model:                        stepModel,
				UnifiedImageBudget:           unifiedImageBudget,
				SafeImageDecoder:             request.SafeImageDecoder,
				IncludeUsageAttribution:      request.IncludeUsageAttribution,
				ProviderID:                   request.ProviderID,
				TaskKind:                     request.TaskKind,
				ThreadID:                     request.ThreadID,
				SessionID:                    request.SessionID,
				TurnID:                       request.TurnID,
				Ephemeral:                    request.Ephemeral,
				Originator:                   request.Originator,
				UserAgent:                    request.UserAgent,
				Store:                        request.Store,
				PreviousResponseID:           previousResponseID,
				DiscardWebsocketContinuation: discardWebsocketContinuation,
				PreviousResponseFromPrewarm:  iteration == 0 && request.PreviousResponseFromPrewarm && audioRetries == 0,
				ParallelToolCalls:            request.ParallelToolCalls,
				ReasoningEffort:              stepReasoningEffort,
				ReasoningSummary:             stepReasoningSummary,
				DropReasoningEffortUpdates:   request.DropReasoningEffortUpdates,
				ConcurrentReasoningSummaries: request.ConcurrentReasoningSummaries,
				ModelVerbosity:               request.ModelVerbosity,
				IncludeTimingMetrics:         request.IncludeTimingMetrics,
				BetaFeaturesHeader:           request.BetaFeaturesHeader,
				ItemIDsEnabled:               request.ItemIDsEnabled,
				ServiceTier:                  stepServiceTier,
				PromptCacheKey:               request.PromptCacheKey,
				PromptCacheTTL:               request.PromptCacheTTL,
				CyberAccessProgram:           request.CyberAccessProgram,
				RequestCountry:               stepRequestCountry,
				// Rust #61562/#61587: the model runner pairs Pre/PostModelRequest
				// hooks per opened response stream. One sampling iteration is one
				// generation, so its request id stays stable across retries.
				SamplingKind:                model.SamplingKindSampling,
				RequestID:                   uuid.NewString(),
				OnModelRequest:              bridgeModelRequestHook(request.OnModelRequest, request.ThreadID, request.TurnID, request.CWD),
				OnInputPrepared:             request.OnInputPrepared,
				RequiredCyberAccessPrograms: append([]string(nil), request.RequiredCyberAccessPrograms...),
				ClientMetadata:              cloneStringMap(clientMetadata),
				RefreshClientMetadata:       refreshClientMetadata,
				ToolResultsForInput: func(input []any, owner string) []model.ToolResultAttachment {
					if l == nil || l.executedToolCalls == nil {
						return nil
					}
					return l.executedToolCalls.ResultBodyAttachments(owner, input)
				},
				ScopeToolResultsForInput: func(input []any) []any {
					if l == nil || l.executedToolCalls == nil {
						return input
					}
					return l.executedToolCalls.ScopeToolResultsForInput(input)
				},
				Trace:                        request.Trace,
				AttestationProvider:          request.AttestationProvider,
				OutputSchema:                 request.OutputSchema,
				DisableHostedImageGeneration: request.DisableHostedImageGeneration,
				StreamHandler:                streamHandler,
				OnWireInputBounded: func(original, bounded []any) {
					if l.executedToolCalls != nil {
						l.executedToolCalls.InvalidateWireInventoryLoss(original, bounded)
					}
				},
				// Rust #48141: new user input preempts the unfinished sampling
				// request so the queued input reaches the model without waiting.
				Preempt: stepPreempt.Done(),
				// Rust #57864: a cancelled Responses Lite turn interrupts the
				// upstream response and drains its completed part.
				InterruptOnCancel: request.InterruptOnCancel,
				// Rust #49119: a sampling block records its recovery guidance into
				// the conversation before the retry is issued. The model layer
				// appends the item to the retried request; recording it here keeps
				// the turn's input items (and therefore the persisted history and
				// the next iteration's request) in step.
				OnConversationItem: func(item any) {
					if item == nil {
						return
					}
					result.InputItems = append(result.InputItems, item)
				},
			})
			if err == nil || request.RecoverAudioRejection == nil {
				break
			}
			audioOutputMu.Lock()
			started := audioOutputStarted.Load()
			audioOutputMu.Unlock()
			canRetry := !stepPreempt.Cancelled() && !l.steerMailbox.HasPendingMailboxItems(request.ThreadID, request.TurnID)
			recoveryInfo := SamplingAudioRecoveryInfo{
				Submission:          submission,
				HistoryOffset:       request.AudioHistoryOffset,
				HistoryItemCount:    request.AudioHistoryItemCount,
				PostPromptItemCount: len(postPromptForIteration),
				PreviousResponseID:  previousResponseID,
				CanRetry:            canRetry && !started,
				OutputStarted:       started,
				RetryCount:          audioRetries,
				FinalInputItems:     submission,
			}
			if recoveryInfo.HistoryItemCount == 0 && len(inputItems) > 0 {
				recoveryInfo.HistoryOffset = 0
				recoveryInfo.HistoryItemCount = len(inputItems) - len(postPromptForIteration)
				if recoveryInfo.HistoryItemCount < 0 {
					recoveryInfo.HistoryItemCount = 0
				}
			}
			replacement, removedRejectedInline, recoveryErr := request.RecoverAudioRejection(sampleCtx, err, recoveryInfo)
			if recoveryErr != nil {
				err = recoveryErr
				break
			}
			if replacement != nil && !started {
				inputItems = replaceSamplingHistorySegment(inputItems, replacement.HistoryOffset, replacement.HistoryItemCount, replacement.Items)
				if replacement.ResetPreviousResponse {
					previousResponseID = ""
				}
				discardWebsocketContinuation = replacement.DiscardWebsocketContinuation
				audioOutputStarted.Store(false)
				audioRetries++
				timing.RecordSamplingRetry()
				continue
			}
			_ = removedRejectedInline
			break
		}
		if cancelSample != nil {
			cancelSample()
		}
		if request.SamplingInterrupt.Requested() {
			response = boundary.retain(response)
			err = nil
		}
		if project := request.ProjectModelItem; project != nil && response != nil {
			for i := range response.Items {
				project(stepCtx, &response.Items[i])
			}
		}
		formatAgentMessageItems(response, rendererFormat)
		if response != nil {
			renderCtx := stepCtx
			if request.SamplingInterrupt.Requested() {
				var cancelRender context.CancelFunc
				renderCtx, cancelRender = context.WithCancel(stepCtx)
				cancelRender()
			}
			renderResponseAgentMessages(renderCtx, response, renderedAtStream)
		}
		sampling.CloseAt(l.now())
		if response != nil && sampledThrough != nil {
			value := *sampledThrough
			response.SampledThroughSequence = &value
			if result.SampledThroughSequence == nil || value > *result.SampledThroughSequence {
				result.SampledThroughSequence = &value
			}
		}

		if err != nil {
			endSamplingRequestSpan()
			// Rust #53670 (session/turn.rs `try_run_sampling_request`): a
			// terminal incomplete response still reports the usage it consumed,
			// and that usage is accounted for before the original error is
			// returned - the error itself is never replaced. Rust charges an
			// already-received terminal error even when cancellation raced it;
			// the sampling call has already returned here, so the accounting
			// below runs for whichever response failed the step.
			if request.OnIncompleteResponseUsage != nil {
				var incomplete model.ResponseIncompleteError
				if errors.As(err, &incomplete) && incomplete.Usage != nil {
					request.OnIncompleteResponseUsage(*incomplete.Usage)
				}
			}
			return nil, err
		}
		if response.Canceled {
			// Rust #57864: a cancelled Responses Lite request interrupts the
			// upstream response; whatever it completed is still charged, and
			// the turn ends as aborted.
			endSamplingRequestSpan()
			if request.OnIncompleteResponseUsage != nil {
				request.OnIncompleteResponseUsage(response.Usage)
			}
			if err := stepCtx.Err(); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}
		if response.Preempted {
			if l.steerMailbox.HasPendingMailboxItems(request.ThreadID, request.TurnID) {
				emitMailboxPreemptionEvent(stepCtx, request, request.ThreadID, request.TurnID)
			}
			endSamplingRequestSpan()
			if !response.Drained {
				// A signaled step produced no assistant output: the turn
				// continues with the queued input (drained at the top of the
				// next iteration), and the replacement request sends full
				// history.
				previousResponseID = ""
				notifyContinuedSampling(request, response, iteration, false)
				continue
			}
			// Rust #55969: an interrupted Responses Lite WebSocket stream is
			// drained rather than abandoned. Completed items stay in the
			// transcript, buffered tool calls are cancelled before dispatch
			// (their output is recorded as aborted), and the response ID is
			// kept so the follow-up request can continue incrementally.
			result.Responses = append(result.Responses, response)
			result.Usage = addAgentUsage(result.Usage, response.Usage)
			if request.OnTokenUsage != nil {
				request.OnTokenUsage(result.Usage)
			}
			// Rust #61958: a completion observed before the steer still pays its
			// bill, and a turn-scoped accounting failure keeps the drained items
			// and usage in the result.
			if request.SamplingSettlement != nil {
				result.SettledResponses++
				if settleErr := request.SamplingSettlement(&SamplingFollowUpContext{Response: response, Usage: response.Usage, Iteration: iteration, HasToolCalls: false}); settleErr != nil {
					result.SamplingError = settleErr
					return result, nil
				}
			}
			if responseID := strings.TrimSpace(response.ResponseID); responseID != "" {
				previousResponseID = responseID
			}
			if prompt != "" && !promptAppended {
				if userMessage := promptUserMessageInputItem(prompt, request.PromptResponseItemID); userMessage != nil {
					result.InputItems = append(result.InputItems, userMessage)
					promptAppended = true
				}
			}
			prompt = ""
			if !postPromptAppended && len(postPromptItems) > 0 {
				for _, item := range postPromptItems {
					if item != nil {
						result.InputItems = append(result.InputItems, item)
					}
				}
				postPromptAppended = true
			}
			responseIndex := len(result.Responses) - 1
			for i := range response.Items {
				item := response.Items[i]
				notifyCompletedResponseItem(request, item, response, responseIndex, i, true)
				result.InputItems = append(result.InputItems, &item)
				if isToolAgentItem(&item) {
					result.InputItems = append(result.InputItems, abortedToolCallOutputItem(&item))
				}
			}
			notifyCompletedResponse(request, response, responseIndex, iteration, true, true)
			// Rust #62639: a final answer retained during the drain can defer
			// queue-only mail. Recheck the boundary instead of reopening the turn
			// solely because the stream was interrupted; user steering still
			// reopens the current turn.
			if responseDefersMailboxDelivery(response) && !l.steerMailbox.HasPendingUserInput(request.ThreadID, request.TurnID) {
				l.steerMailbox.SetMailboxDeliveryPhase(request.ThreadID, request.TurnID, state.MailboxNextTurn)
			}
			mailboxPreempted := l.steerMailbox.AcceptsMailboxDeliveryForCurrentTurn(request.ThreadID, request.TurnID) &&
				(l.steerMailbox.HasPendingMailboxItems(request.ThreadID, request.TurnID) || l.steerMailbox.HasPendingUserInput(request.ThreadID, request.TurnID))
			if mailboxPreempted {
				notifyContinuedSampling(request, response, iteration, false)
				continue
			}
			// Only queue-only mail waits, so the drained response answered the
			// turn. Keep its usage and run the same follow-up hook a completed
			// response gets before finishing.
			if request.SamplingFollowUp != nil {
				followUp := request.SamplingFollowUp(&SamplingFollowUpContext{Response: response, Usage: result.Usage, Iteration: iteration, HasToolCalls: false})
				if len(followUp) > 0 {
					result.InputItems = append(result.InputItems, followUp...)
					result.SamplingFollowUps++
					notifyContinuedSampling(request, response, iteration, false)
					endSamplingRequestSpan()
					continue
				}
			}
			if continueSampling, completionErr := continueFromCompletionHook(stepCtx, response, iteration, stepModel, stepHookPermissionMode); completionErr != nil {
				endSamplingRequestSpan()
				return nil, completionErr
			} else if continueSampling {
				notifyContinuedSampling(request, response, iteration, false)
				endSamplingRequestSpan()
				continue
			}
			result.Response = response
			profile := timing.CompleteProfile(l.now())
			result.TimingProfile = &profile
			endSamplingRequestSpan()
			return result, nil
		}
		if l.executedToolCalls != nil {
			l.executedToolCalls.CommitAttachment(executedToolCallAttachment)
		}
		recordResponseTiming(timing, response, l.now())
		result.Response = response
		result.Responses = append(result.Responses, response)
		if response.ReasoningIncluded != nil {
			included := *response.ReasoningIncluded
			result.ReasoningIncluded = &included
		}
		responseIndex := len(result.Responses) - 1
		for i := range response.Items {
			notifyCompletedResponseItem(request, response.Items[i], response, responseIndex, i, false)
		}
		result.Usage = addAgentUsage(result.Usage, response.Usage)
		if request.OnTokenUsage != nil {
			request.OnTokenUsage(result.Usage)
		}
		notifyCompletedResponse(request, response, responseIndex, iteration, len(toolAgentItems(response)) > 0, false)
		result.Iterations = iteration + 1
		if responseID := strings.TrimSpace(response.ResponseID); responseID != "" {
			previousResponseID = responseID
		}
		if prompt != "" && !promptAppended {
			if userMessage := promptUserMessageInputItem(prompt, request.PromptResponseItemID); userMessage != nil {
				result.InputItems = append(result.InputItems, userMessage)
				promptAppended = true
			}
		}
		prompt = ""
		if !postPromptAppended && len(postPromptItems) > 0 {
			for _, item := range postPromptItems {
				if item != nil {
					result.InputItems = append(result.InputItems, item)
				}
			}
			postPromptAppended = true
		}
		for i := range response.Items {
			if !isToolAgentItem(&response.Items[i]) {
				item := response.Items[i]
				// An item that did not resolve to a local tool dispatch cannot
				// later establish Code Mode completeness by reusing its ID
				// (Rust #45185 observe_non_dispatched_call).
				if l.executedToolCalls != nil {
					l.executedToolCalls.ObserveNonDispatchedCall(&item)
				}
				result.InputItems = append(result.InputItems, &item)
			}
		}

		toolItems := toolAgentItems(response)
		// Rust #61958: the completed response's bill is settled before any of
		// its buffered tools may start, and a turn-scoped accounting failure
		// keeps the response's output and usage in this result.
		if request.SamplingSettlement != nil {
			result.SettledResponses++
			if settleErr := request.SamplingSettlement(&SamplingFollowUpContext{Response: response, Usage: response.Usage, Iteration: iteration, HasToolCalls: len(toolItems) > 0}); settleErr != nil {
				result.SamplingError = settleErr
				// Refused calls still publish aborted outputs so the persisted
				// tool-call history stays complete for the next turn.
				l.abortPendingToolItems(result, toolItems, "aborted before handler start: usage accounting failed")
				notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
				endSamplingRequestSpan()
				return result, nil
			}
		}
		if request.SamplingInterrupt.Requested() {
			l.abortInterruptedToolItems(result, toolItems)
			result.SamplingInterrupted = true
			notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
			profile := timing.CompleteProfile(l.now())
			result.TimingProfile = &profile
			endSamplingRequestSpan()
			return result, nil
		}
		// Rust #61577: after_complete_response settles usage and synchronous
		// post-hooks before releasing the response's tool calls. Go already
		// holds the completed response here, so the follow-up (usage
		// accounting and budget reminders) runs once before dispatch.
		toolFollowUpSettled := false
		if len(toolItems) > 0 && request.SettleBeforeToolDispatch && request.SamplingFollowUp != nil {
			followUp := request.SamplingFollowUp(&SamplingFollowUpContext{Response: response, Usage: result.Usage, Iteration: iteration, HasToolCalls: true})
			if len(followUp) > 0 {
				result.InputItems = append(result.InputItems, followUp...)
				result.SamplingFollowUps++
			}
			toolFollowUpSettled = true
		}
		// Rust #61582/#61577: the response that exhausts the shared budget must
		// not start its buffered tools. Refused calls still publish aborted
		// outputs so the tool-call history stays complete; the turn then fails
		// with SessionBudgetExceeded after its accepted items are persisted.
		if request.CheckWorkBudget != nil {
			if err := request.CheckWorkBudget(); err != nil {
				l.abortPendingToolItems(result, toolItems, "aborted before handler start: rollout budget exhausted")
				// Rust TurnWork::accept_response fails the turn here, after the
				// accepted items are persisted, so a crossing final response ends
				// in SessionBudgetExceeded instead of completing.
				result.SamplingError = err
				notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
				endSamplingRequestSpan()
				return result, nil
			}
		}
		if request.OnAssistantMessage != nil && responseHasAssistantMessage(response) {
			request.OnAssistantMessage(response, iteration, len(toolItems) > 0)
		}
		// Rust #51249 (session/stream_events_utils.rs): a completed assistant
		// message that carries the turn's user-visible answer switches the
		// turn's mailbox delivery phase to the next turn, so late child mail
		// waits there instead of extending an answer that was already shown.
		// Commentary and partial-answer fragments keep the current turn open; a
		// queued user message keeps it open too.
		if responseDefersMailboxDelivery(response) && !l.steerMailbox.HasPendingUserInput(request.ThreadID, request.TurnID) {
			l.steerMailbox.SetMailboxDeliveryPhase(request.ThreadID, request.TurnID, state.MailboxNextTurn)
		}
		// Rust #49262 (`codex.mailbox_preemption`): a completed assistant
		// commentary/partial-answer message or reasoning item is the boundary at
		// which queued inter-agent mail reaches the model without waiting for the
		// rest of the response. The host cuts the response off here (its planned
		// tool calls are not dispatched, matching the Rust snapshot for the
		// non-deferred case in tests/suite/scenarios_mailbox_preemption_tests.rs),
		// emits the trace-safe event, and the next iteration drains the mail.
		if !l.deferMailboxPreemption && responsePreemptsForMailboxMail(response) && l.steerMailbox.HasPendingMailboxItems(request.ThreadID, request.TurnID) {
			emitMailboxPreemptionEvent(stepCtx, request, request.ThreadID, request.TurnID)
			notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
			endSamplingRequestSpan()
			continue
		}
		if len(toolItems) > 0 && request.SamplingCompaction != nil && workBudgetAllowsNewWork(request) && !postCompactionToolProgressRequired {
			// Rust #49262/#59245: the automatic compaction runs in its own
			// `codex.compaction` phase span and timing segment.
			compactionSpan := startTurnPhaseSpan(ctx, request, samplingSpan, CompactionPhaseSpanName, TurnPhaseCompaction, request.ThreadID, request.TurnID)
			compactionTiming := timing.BeginCompaction(l.now())
			compacted, err := request.SamplingCompaction(&SamplingCompactionContext{
				Context:      ctx,
				Response:     response,
				Usage:        result.Usage,
				Iteration:    iteration,
				HasToolCalls: true,
				Result:       result,
			})
			compactionTiming.CloseAt(l.now())
			if compactionSpan != nil {
				compactionSpan.End()
			}
			if err != nil {
				endSamplingRequestSpan()
				return nil, err
			}
			if compacted != nil && compacted.Compacted {
				if !compacted.ResetWindow {
					// The compacted history supersedes every response sampled
					// before the compaction, so drop them and let the turn's
					// persisted items start at the post-compaction boundary
					// (Rust replaces the pre-compaction history with the
					// summary).
					result.InputItems = compacted.InputItems
					result.Response = nil
					result.Responses = nil
					result.ToolExecutions = nil
					previousResponseID = compacted.PreviousResponseID
					postCompactionToolProgressRequired = true
				}
				result.Compactions++
				if request.SamplingInterrupt.Requested() {
					result.SamplingInterrupted = true
					notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
					endSamplingRequestSpan()
					return result, nil
				}
				notifyContinuedSampling(request, response, iteration, len(toolItems) > 0)
				endSamplingRequestSpan()
				continue
			}
		}
		if len(toolItems) == 0 && request.SamplingInterrupt.Unregister() {
			result.SamplingInterrupted = true
			notifyContinuedSampling(request, response, iteration, false)
			endSamplingRequestSpan()
			return result, nil
		}
		if len(toolItems) == 0 && request.SamplingFollowUp != nil {
			followUp := request.SamplingFollowUp(&SamplingFollowUpContext{Response: response, Usage: result.Usage, Iteration: iteration, HasToolCalls: len(toolItems) > 0})
			if len(followUp) > 0 {
				result.InputItems = append(result.InputItems, followUp...)
				result.SamplingFollowUps++
				notifyContinuedSampling(request, response, iteration, false)
				endSamplingRequestSpan()
				continue
			}
		}
		if len(toolItems) == 0 {
			// Rust InputQueue::get_pending_input only drains the turn's pending
			// input while the turn still accepts mailbox delivery (#48982): once
			// the response carried the turn's final answer the phase is NextTurn,
			// so queued child mail stays for a later turn instead of reopening the
			// finalized answer with one more sampling request. A steered user
			// message reopens the phase (SteerMailbox::Enqueue), so explicit
			// same-turn work still continues the turn here.
			if l.steerMailbox.AcceptsMailboxDeliveryForCurrentTurn(request.ThreadID, request.TurnID) &&
				workBudgetAllowsNewWork(request) {
				steer, steerErr := drainSteerChecked(l.steerMailbox, request)
				if steerErr != nil {
					endSamplingRequestSpan()
					return nil, steerErr
				}
				if steer != nil && (len(steer.InputItems) > 0 || len(steer.ClientMetadata) > 0) {
					result.InputItems = append(result.InputItems, steer.InputItems...)
					result.SteerInputItems = append(result.SteerInputItems, steer.InputItems...)
					result.SteerClientUserMessageIDs = append(result.SteerClientUserMessageIDs, alignedSteerClientUserMessageIDs(steer)...)
					if len(steer.InputItems) > 0 && request.OnSteerInputItems != nil {
						request.OnSteerInputItems(steer.InputItems)
					}
					if len(steer.ClientMetadata) > 0 {
						clientMetadata = transformClientMetadata(steer.ClientMetadata, request.ClientMetadataTransform)
					}
					if count := userMessageInputItemCount(steer.InputItems); count > 0 && request.OnSteerCommitted != nil {
						request.OnSteerCommitted(count)
					}
					notifyContinuedSampling(request, response, iteration, false)
					endSamplingRequestSpan()
					continue
				}
			}
		}
		if len(toolItems) == 0 {
			if continueSampling, completionErr := continueFromCompletionHook(stepCtx, response, iteration, stepModel, stepHookPermissionMode); completionErr != nil {
				endSamplingRequestSpan()
				return nil, completionErr
			} else if continueSampling {
				notifyContinuedSampling(request, response, iteration, false)
				endSamplingRequestSpan()
				continue
			}
			profile := timing.CompleteProfile(l.now())
			result.TimingProfile = &profile
			endSamplingRequestSpan()
			return result, nil
		}
		if l.dispatcher == nil {
			endSamplingRequestSpan()
			return nil, errors.New("agent requested tool calls but tool dispatcher is nil")
		}
		for i := range toolItems {
			item := toolItems[i]
			result.InputItems = append(result.InputItems, &item)
		}
		// Rust #49262: sampling has ended by now; the step's tools drain inside
		// their own `codex.tool_blocking` phase span. The span is not entered, so
		// the dispatch still runs under the sampling-request span.
		endSamplingPhaseSpan()
		toolBlockingSpan := startTurnPhaseSpan(ctx, request, samplingSpan, ToolBlockingPhaseSpanName, TurnPhaseToolBlocking, request.ThreadID, request.TurnID)
		batch := l.dispatcher.BatchTiming()
		toolBlocking := timing.BeginToolBlocking(l.now(), batch)
		executions, err := l.dispatcher.ExecuteToolItemsWithBatch(toolCtx, toolItems, batch)
		toolBlocking.CloseAt(l.now())
		if toolBlockingSpan != nil {
			toolBlockingSpan.End()
		}
		endSamplingRequestSpan()
		if err != nil {
			// The completed model response and its usage remain part of the
			// turn when a tool is cancelled. In particular, cancelling an
			// approval aborts the turn only after Rust has recorded the tool call
			// and token usage. Let the host persist that partial result before it
			// records the interruption boundary.
			if errors.Is(err, context.Canceled) || errors.Is(err, tool.ErrToolCancelled) {
				l.abortPendingToolItems(result, toolItems, "aborted by user")
			}
			notifyContinuedSampling(request, response, iteration, true)
			return result, err
		}
		result.ToolExecutions = append(result.ToolExecutions, executions...)
		postCompactionToolProgressRequired = false
		for i := range executions {
			if executions[i].Response != nil {
				result.InputItems = append(result.InputItems, executions[i].Response)
			}
			if len(executions[i].InputItems) > 0 {
				result.InputItems = append(result.InputItems, executions[i].InputItems...)
			}
		}
		if request.SamplingInterrupt.Unregister() {
			result.SamplingInterrupted = true
			notifyContinuedSampling(request, response, iteration, true)
			return result, nil
		}
		if request.SamplingFollowUp != nil && !toolFollowUpSettled {
			followUp := request.SamplingFollowUp(&SamplingFollowUpContext{Response: response, Usage: result.Usage, Iteration: iteration, HasToolCalls: true})
			if len(followUp) > 0 {
				result.InputItems = append(result.InputItems, followUp...)
				result.SamplingFollowUps++
			}
		}
		// Rust #65025: the worker goes idle after this batch unless a send in it
		// failed. Queued input still opens another model request.
		if workerSelfStop != nil && workerSelfStop.StopsFollowUp() && !l.hasPendingTurnInput(request) {
			notifyContinuedSampling(request, response, iteration, true)
			profile := timing.CompleteProfile(l.now())
			result.TimingProfile = &profile
			return result, nil
		}
		notifyContinuedSampling(request, response, iteration, true)
	}
}

// hasPendingTurnInput mirrors Rust InputQueue::has_pending_input for a V3
// worker's self-stop: queued user input or accepted mail keeps the turn open.
func notifyCompletedResponseItem(request *AgentLoopRequest, item model.AgentItem, response *model.AgentResponse, responseIndex int, itemIndex int, drained bool) {
	if request == nil {
		return
	}
	sampled := (*uint64)(nil)
	if response != nil && response.SampledThroughSequence != nil {
		value := *response.SampledThroughSequence
		sampled = &value
	}
	if request.OnCompletedResponseItemWithContext != nil {
		request.OnCompletedResponseItemWithContext(item, CompletedResponseItemContext{
			Response:               response,
			ResponseIndex:          responseIndex,
			ItemIndex:              itemIndex,
			SampledThroughSequence: sampled,
			Drained:                drained,
		})
	}
	if request.OnCompletedResponseItem != nil {
		request.OnCompletedResponseItem(item)
	}
}

// notifyCompletedResponse reports a completed response after all of its item
// callbacks have run. Rust records the response-level usage observation at the
// same boundary (ResponseEvent::Completed -> record_observed_response_completed).
func notifyCompletedResponse(request *AgentLoopRequest, response *model.AgentResponse, responseIndex int, iteration int, hasToolCalls bool, drained bool) {
	if request == nil || response == nil || request.OnCompletedResponse == nil {
		return
	}
	sampled := (*uint64)(nil)
	if response.SampledThroughSequence != nil {
		value := *response.SampledThroughSequence
		sampled = &value
	}
	request.OnCompletedResponse(response, CompletedResponseItemContext{
		Response:               response,
		ResponseIndex:          responseIndex,
		ItemIndex:              -1,
		SampledThroughSequence: sampled,
		Drained:                drained,
	})
}

// notifyContinuedSampling reports that another model request will follow the
// completed response. Rust defers token_count until pending tools resolve, so
// the host flushes usage-derived progress at this step boundary.
func notifyContinuedSampling(request *AgentLoopRequest, response *model.AgentResponse, iteration int, hasToolCalls bool) {
	if request == nil || request.OnContinuedSampling == nil {
		return
	}
	request.OnContinuedSampling(response, &ContinuedSamplingContext{Iteration: iteration, HasToolCalls: hasToolCalls})
}

func (l *AgentLoop) hasPendingTurnInput(request *AgentLoopRequest) bool {
	if l == nil || l.steerMailbox == nil || request == nil {
		return false
	}
	if !workBudgetAllowsNewWork(request) {
		return false
	}
	return l.steerMailbox.HasPending(request.ThreadID, request.TurnID)
}

// mailboxPreemptionEventName mirrors the tracing event name Rust emits when a
// sampling request stops to deliver queued inter-agent mail (Rust #49262).
const mailboxPreemptionEventName = "codex.mailbox_preemption"

// responseDefersMailboxDelivery reports whether the response completed an
// assistant message that carries the turn's user-visible answer, which defers
// mailbox delivery to the next turn
// (eventmap.CompletedItemDefersMailboxDeliveryToNextTurn, Rust #51249).
// Commentary and partial-answer fragments and every non-message item do not
// defer.
func responseDefersMailboxDelivery(response *model.AgentResponse) bool {
	if response == nil {
		return false
	}
	for i := range response.Items {
		item := &response.Items[i]
		if isToolAgentItem(item) {
			continue
		}
		if eventmap.CompletedItemDefersMailboxDeliveryToNextTurn(mailboxDeliveryItem(item), false) {
			return true
		}
	}
	return false
}

// responsePreemptsForMailboxMail mirrors
// core/src/session/turn.rs::preempt_for_mailbox_mail (#49262, extended by
// #51249): a completed reasoning item, or an assistant message whose phase is
// commentary or partial_answer, is a boundary where queued mailbox mail may
// preempt the rest of the response and reach the next model request. An untagged
// or final_answer assistant message already answers the turn and does not
// preempt, and neither do mail items (Rust ResponseItem::AgentMessage) nor tool
// calls.
func responsePreemptsForMailboxMail(response *model.AgentResponse) bool {
	if response == nil {
		return false
	}
	for i := range response.Items {
		item := &response.Items[i]
		switch strings.TrimSpace(item.Type) {
		case "reasoning":
			return true
		case "agent_message", "message", "":
			switch agentItemPhase(item) {
			case "commentary", "partial_answer":
				return true
			}
		}
	}
	return false
}

// agentItemPhase reads the message phase a model response item carries (Rust
// ResponseItem::Message::phase).
func agentItemPhase(item *model.AgentItem) string {
	if item == nil || len(item.Data) == 0 {
		return ""
	}
	for _, key := range []string{"phase", "messagePhase", "message_phase"} {
		if value, ok := item.Data[key]; ok {
			if phase := strings.TrimSpace(fmt.Sprint(value)); phase != "" {
				return phase
			}
		}
	}
	return ""
}

// mailboxDeliveryItem adapts a model-visible item to the event map's response
// item so the loop can reuse Rust's deferral predicate. Only assistant messages
// convert; every other kind falls through to the predicate's non-message arm.
func mailboxDeliveryItem(item *model.AgentItem) *eventmap.ResponseItem {
	if item == nil {
		return nil
	}
	switch strings.TrimSpace(item.Type) {
	case "agent_message", "message", "":
	default:
		return nil
	}
	return &eventmap.ResponseItem{
		Kind:    eventmap.ResponseMessage,
		ID:      item.ID,
		Role:    "assistant",
		Phase:   agentItemPhase(item),
		Content: []eventmap.ContentItem{{Kind: eventmap.ContentOutputText, Text: item.Text}},
	}
}

// emitMailboxPreemptionEvent records Rust's `codex.mailbox_preemption` event
// (target `codex_otel.trace_safe`, INFO, conversation.id/turn.id) on the span the
// sampling request opened. A tracer without the trace-event sink drops it, the
// way Rust's tracing layer drops an event that has no enclosing span.
func emitMailboxPreemptionEvent(ctx context.Context, request *AgentLoopRequest, threadID string, turnID string) {
	if request == nil {
		return
	}
	emitter, ok := request.Tracer.(TraceEventEmitter)
	if !ok {
		return
	}
	emitter.EmitTraceSafeEvent(ctx, mailboxPreemptionEventName, map[string]string{
		"conversation.id": strings.TrimSpace(threadID),
		"turn.id":         strings.TrimSpace(turnID),
	})
}

func userMessageInputItemCount(items []any) int {
	count := 0
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if ok && strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["type"])), "message") && strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["role"])), "user") {
			count++
		}
	}
	return count
}

func transformClientMetadata(metadata map[string]string, transform ClientMetadataTransform) map[string]string {
	out := cloneStringMap(metadata)
	if transform != nil {
		out = transform(out)
	}
	return out
}

func combineResponsesStreamHandlers(handlers ...model.ResponsesStreamHandler) model.ResponsesStreamHandler {
	active := make([]model.ResponsesStreamHandler, 0, len(handlers))
	for _, handler := range handlers {
		if handler != nil {
			active = append(active, handler)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return func(event *model.ResponsesStreamEvent) {
		for _, handler := range active {
			handler(event)
		}
	}
}

func responseHasAssistantMessage(response *model.AgentResponse) bool {
	if response == nil {
		return false
	}
	if strings.TrimSpace(response.Message) != "" {
		return true
	}
	for i := range response.Items {
		itemType := strings.TrimSpace(response.Items[i].Type)
		if (itemType == "" || itemType == "message" || itemType == "agent_message") && strings.TrimSpace(response.Items[i].Text) != "" {
			return true
		}
	}
	return false
}

func ResponseAssistantMessages(response *model.AgentResponse) []model.AgentItem {
	if response == nil {
		return nil
	}
	out := []model.AgentItem{}
	for i := range response.Items {
		item := response.Items[i]
		itemType := strings.TrimSpace(item.Type)
		if (itemType == "" || itemType == "message" || itemType == "agent_message") && strings.TrimSpace(item.Text) != "" {
			out = append(out, item)
		}
	}
	if len(out) == 0 && strings.TrimSpace(response.Message) != "" {
		out = append(out, model.AgentItem{Type: "agent_message", Text: response.Message})
	}
	return out
}

func recordResponseTiming(timing *TimingState, response *model.AgentResponse, now time.Time) {
	if timing == nil || response == nil {
		return
	}
	hasMessage := strings.TrimSpace(response.Message) != ""
	if !hasMessage {
		for i := range response.Items {
			if response.Items[i].Type == "" || response.Items[i].Type == "agent_message" {
				if strings.TrimSpace(response.Items[i].Text) != "" {
					hasMessage = true
					break
				}
			}
		}
	}
	if hasMessage {
		timing.RecordTTFT(now)
		timing.RecordTTFM(now)
	}
}

func timingStreamHandler(timing *TimingState, now func() time.Time) model.ResponsesStreamHandler {
	if timing == nil {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return func(event *model.ResponsesStreamEvent) {
		if responseStreamEventRecordsTTFT(event) {
			timing.RecordTTFT(now())
		}
	}
}

func responseStreamEventRecordsTTFT(event *model.ResponsesStreamEvent) bool {
	if event == nil {
		return false
	}
	switch event.Kind {
	case model.ResponsesStreamEventOutputText,
		model.ResponsesStreamEventReasoningSummaryTextDelta,
		model.ResponsesStreamEventReasoningTextDelta:
		return true
	case model.ResponsesStreamEventOutputAdded, model.ResponsesStreamEventOutputDone:
		return agentItemRecordsTTFT(event.Item)
	default:
		return false
	}
}

func agentItemRecordsTTFT(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "", "message", "agent_message", "reasoning":
		return strings.TrimSpace(item.Text) != ""
	case "function_call", "custom_tool_call", "tool_search_call", "web_search_call":
		return true
	case "image_generation_call":
		return true
	default:
		return false
	}
}

// drainSteerChecked drains the mailbox and lets the host reject the delivered
// input before it joins the conversation (Rust #58430: uploaded audio is
// rejected inside the turn runner). A rejection fails the turn.
// workBudgetAllowsNewWork reports whether the shared rollout budget still
// admits new work (Rust RolloutBudget::can_receive_turn_input and
// Session::inline_compaction_allowed, #61583).
func workBudgetAllowsNewWork(request *AgentLoopRequest) bool {
	if request == nil || request.CheckWorkBudget == nil {
		return true
	}
	return request.CheckWorkBudget() == nil
}

func drainSteerChecked(mailbox *SteerMailbox, request *AgentLoopRequest) (*SteerDrainResult, error) {
	steer := drainSteer(mailbox, request)
	if steer == nil || request == nil || request.ValidateSteerInput == nil || len(steer.InputItems) == 0 {
		return steer, nil
	}
	if err := request.ValidateSteerInput(steer.InputItems); err != nil {
		return nil, err
	}
	return steer, nil
}

func drainSteer(mailbox *SteerMailbox, request *AgentLoopRequest) *SteerDrainResult {
	if mailbox == nil && request != nil {
		mailbox = request.SteerMailbox
	}
	if mailbox == nil || request == nil {
		return nil
	}
	return mailbox.DrainWithMetadata(&SteerDrainParams{ThreadID: request.ThreadID, TurnID: request.TurnID})
}

func addAgentUsage(left model.AgentUsage, right model.AgentUsage) model.AgentUsage {
	left.InputTokens += right.InputTokens
	left.CachedInputTokens += right.CachedInputTokens
	left.CacheWriteInputTokens += right.CacheWriteInputTokens
	left.OutputTokens += right.OutputTokens
	left.ReasoningOutputTokens += right.ReasoningOutputTokens
	left.TotalTokens += model.AgentUsageTotalTokens(right)
	return left
}

func toolAgentItems(response *model.AgentResponse) []model.AgentItem {
	if response == nil {
		return nil
	}
	out := make([]model.AgentItem, 0, len(response.Items))
	for i := range response.Items {
		if isToolAgentItem(&response.Items[i]) {
			out = append(out, response.Items[i])
		}
	}
	return out
}

// abortPendingToolItems records a completed response's tool calls in the turn
// history and publishes aborted outputs for them without starting a handler.
// Used when the response's settlement fails or the shared budget refuses new
// work: the persisted history stays complete and the next request remains
// valid (Rust #61577/#61582/#61958).
func (l *AgentLoop) abortPendingToolItems(result *AgentLoopResult, toolItems []model.AgentItem, reason string) {
	if result == nil || len(toolItems) == 0 {
		return
	}
	for i := range toolItems {
		result.InputItems = append(result.InputItems, &toolItems[i])
	}
	if l.dispatcher != nil {
		executions := l.dispatcher.AbortToolItems(toolItems, reason)
		result.ToolExecutions = append(result.ToolExecutions, executions...)
		for i := range executions {
			if executions[i].Response != nil {
				result.InputItems = append(result.InputItems, executions[i].Response)
			}
			if len(executions[i].InputItems) > 0 {
				result.InputItems = append(result.InputItems, executions[i].InputItems...)
			}
		}
		return
	}
	for i := range toolItems {
		result.InputItems = append(result.InputItems, abortedToolCallOutputItem(&toolItems[i]))
	}
}

func isToolAgentItem(item *model.AgentItem) bool {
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

// abortedToolCallOutputItem answers a tool call that was completed by the
// server during a mailbox drain but cancelled before dispatch (Rust #55969's
// `ToolCallRuntime::aborted_response`). The call is already in server history,
// so resume needs a paired output even though the tool never ran.
func abortedToolCallOutputItem(item *model.AgentItem) map[string]any {
	callID := ""
	if item != nil {
		callID = firstNonEmpty(item.CallID, item.ID)
	}
	return map[string]any{
		"type":    "function_call_output",
		"call_id": callID,
		"output":  "aborted before dispatch",
	}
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
