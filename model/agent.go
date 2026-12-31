package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"codex_go/codexapi"
	"codex_go/network"
	"codex_go/protocol"
	"codex_go/sandbox"
)

var ErrInvalidAgentRequest = errors.New("invalid agent request")

type AgentTaskKind string

const (
	AgentTaskRegular AgentTaskKind = "regular"
	AgentTaskReview  AgentTaskKind = "review"
)

type AgentRequest struct {
	Prompt string
	// PromptResponseItemID is the core-assigned Responses message id for a
	// shorthand Prompt (Rust #70194). Empty keeps the legacy prompt shape.
	PromptResponseItemID string
	// Instructions carries the response's base instructions. When
	// InstructionsSpecified is true an empty value is authoritative and
	// suppresses both the default BaseInstructions and the synthesized
	// BaseInstructionsFragment (Rust Prompt.base_instructions can be
	// explicitly empty when history already carries the fragment).
	Instructions string
	// InstructionsSpecified distinguishes an explicitly empty Instructions
	// value from the zero-value request default.
	InstructionsSpecified bool
	InputItems            []any
	// PostPromptInputItems are appended to the model input after the prompt's
	// user message (and after InputItems when there is no prompt). Rust #43110
	// records trusted reasoning-effort configuration updates after accepted
	// input so they follow the user message in the request.
	PostPromptInputItems []any
	Tools                []any
	// GuardianReplayTool is the namespace declaration a Guardian review replays so
	// OpenAI Responses can decrypt one historical encrypted MCP call (Rust #66308).
	// Its presence forces the deferred-declaration layout and rejects providers
	// other than OpenAI.
	GuardianReplayTool map[string]any
	// IncrementalTools reports an incremental-tool context window (Rust
	// #59832 StepContext::incremental_tools_enabled). Regular OpenAI Responses
	// fold their catalog into `additional_tools` history items once the window
	// recorded declarations, while hosted web search stays in top-level tools.
	IncrementalTools bool
	// PrewarmTools mirrors Rust #47635: the startup prewarm captures the turn's
	// step tools (including MCP discovery) concurrently with the websocket
	// handshake and sends the generate=false warmup with those tools. Prewarm
	// calls it at most once, after dialing a fresh socket.
	PrewarmTools func(ctx context.Context) []any
	Model        string
	// UnifiedImageBudget mirrors Rust's unified_image_budget_enabled: request
	// image preparation ignores each image detail hint and applies the
	// original-detail budget instead.
	UnifiedImageBudget bool
	// SafeImageDecoder mirrors the `safe_image_decoder` feature: request image
	// preparation decodes and re-encodes images through the sanitizer.
	SafeImageDecoder bool
	ProviderID       string
	// UserAgent overrides the transport default for this request. Interactive
	// clients use it to preserve their process and terminal identity.
	UserAgent string
	// Endpoint selects the Responses-compatible backend route. The zero value
	// is the standard /responses route; Guardian callers may opt into /guardian.
	Endpoint ResponsesEndpoint
	// RoutingAffinity is the transport-only routing pin captured with the
	// reviewed parent response (Rust #57710). Only a Guardian reviewer request
	// carries it, and it is never projected into prompts, history, or
	// serialized metadata.
	RoutingAffinity *network.RoutingAffinity
	TaskKind        AgentTaskKind
	ThreadID        string
	// SessionID is the session (rollout) identity that Rust passes to
	// ResponsesOptions::session_id. Go keeps one rollout per thread, so an
	// empty value falls back to ThreadID (see addSessionIdentityHeaders).
	SessionID          string
	TurnID             string
	Originator         string
	Store              bool
	PreviousResponseID string
	// DiscardWebsocketContinuation forces the next WebSocket generation onto a
	// full-input frame without previous_response_id, matching Rust's
	// ModelClientSession::discard_websocket_continuation("audio_retry").
	DiscardWebsocketContinuation bool
	// PreviousResponseFromPrewarm reports that PreviousResponseID was prepared
	// by a session startup or idle-history prewarm. Rust #48812 tags the
	// websocket continuation of that request with after_prewarm.
	PreviousResponseFromPrewarm bool
	// PrewarmInputMode labels a Prewarm call as "base" (startup), "history"
	// (idle-thread warmup, Rust #48812), or "restored_history" (cold-resume
	// image warmup, Rust #61959). It only affects prewarm telemetry.
	PrewarmInputMode string
	// IncludeUsageAttribution keeps the backend's per-item usage attribution
	// in the stream. Rust #63219 excludes it by default and retains it only for
	// threads whose raw-event subscriptions need it for accounting.
	IncludeUsageAttribution bool
	ParallelToolCalls       bool
	ReasoningEffort         string
	ReasoningSummary        string
	// DropReasoningEffortUpdates mirrors Rust ModelClient's request-time filter
	// (#46530): when reasoning-effort updates are unsupported for the effective
	// model or provider, saved configuration_update items are removed from the
	// request copy only (persisted history is unchanged).
	DropReasoningEffortUpdates   bool
	ConcurrentReasoningSummaries bool
	ModelVerbosity               string
	IncludeTimingMetrics         bool
	BetaFeaturesHeader           string
	ItemIDsEnabled               bool
	ServiceTier                  string
	PromptCacheKey               string
	// PromptCacheTTL requests a minimum prompt-cache lifetime for this turn
	// ("30m" or "12h"). It maps to prompt_cache_options.ttl and is omitted when
	// empty (Rust #59480).
	PromptCacheTTL string
	// Ephemeral mirrors Rust's `turn_context.config.ephemeral`: the thread
	// intentionally skips durable persistence, so every attachment upload made
	// while preparing this request carries that intent (Rust #51517).
	Ephemeral bool
	// RequiredCyberAccessPrograms is the host-installed per-thread requirement
	// (Rust #59754). Every request must resolve to one of these explicit
	// programs; an empty slice leaves the thread unconstrained.
	RequiredCyberAccessPrograms []string
	// CyberAccessProgram is the turn's selected cyber access program (core
	// snake_case, empty when the turn selected none). It reaches the request body
	// only for a ChatGPT-authenticated account (Rust #44893 / for_auth).
	CyberAccessProgram string
	// RequestCountry is the trusted host country carried on Codex-backend
	// Responses requests (Rust #61535). The zero value omits the field.
	RequestCountry protocol.RequestCountry
	// SamplingKind labels this generation's Pre/PostModelRequest hook pairs as
	// ordinary sampling or foreground/background compaction (Rust #61562).
	// Empty means sampling.
	SamplingKind SamplingKind
	// RequestID identifies one model generation across harness retries and
	// model fallback (Rust #61587). The Responses runner generates one when
	// empty so every attempt of this Run reports the same id.
	RequestID string
	// OnModelRequest observes each provider attempt's Pre/PostModelRequest
	// lifecycle (Rust #61562). The Responses runner pairs the hooks per attempt;
	// other runners leave it unused.
	OnModelRequest ModelRequestHook
	// OnInputPrepared observes the complete model-visible input immediately
	// before the provider runner receives it. Hosts use it to durably record the
	// first request's harness-authored prefix in the same order as Rust.
	OnInputPrepared func(input []any) error
	// modelRequestHooks carries the per-Run hook state shared by retries.
	modelRequestHooks *modelRequestHooks
	ClientMetadata    map[string]string
	// RefreshClientMetadata lets a turn swap its workspace snapshot into the
	// request metadata right before the WebSocket generation frame is built, after
	// the handshake and the prewarm frame used the initial one (Rust #65158). It
	// returns nil when the document needs no refresh.
	RefreshClientMetadata func(map[string]string) map[string]string
	// ToolResultsForInput selects the Apps result bodies for this request's
	// physical input (Rust sampling_result_bodies, #62392). The runner calls it
	// after the input layout, bounding and metadata scoping are final, and only
	// for a first-party ChatGPT request against the Codex gateway that may carry
	// internal metadata. It must return attachments whose indexes address that
	// same slice.
	// owner names the credential instance serving the request, so a captured
	// body is only reused for the account and mode that captured it.
	ToolResultsForInput func(input []any, owner string) []ToolResultAttachment
	// ScopeToolResultsForInput projects executed-tool metadata for the request
	// copy (Rust scope_request_metadata, #62392). The runner applies it to the
	// physical input before encoding, so a connector-only projection never
	// reaches persisted history. Nil leaves the metadata untouched.
	ScopeToolResultsForInput func(input []any) []any
	// ToolResults carries optional Apps result bodies for executed-tool rows in
	// this request's input (Rust ResponsesOptions::tool_results, #62388). The
	// bodies are spliced into the encoded request only for the resolved
	// endpoint, stay out of diagnostics, and are dropped for a redirect that
	// preserves the body. Codex's default request construction supplies none.
	ToolResults []ToolResultAttachment
	// OmitRequestBodyFromLogs suppresses the encoded JSON body in request
	// diagnostics while keeping the wire payload and byte count unchanged
	// (Rust #64003's EncodedJsonBody::omit_from_logs).
	OmitRequestBodyFromLogs bool
	// Trace is the W3C trace context of the request that started this turn
	// (Rust's `request_trace`): the websocket payload carries it so the model
	// call stays inside the caller's trace.
	Trace               *protocol.W3CTraceContext
	AttestationProvider codexapi.AttestationProvider
	OutputSchema        any
	// OutputSchemaStrict carries Rust's `output_schema_strict` (#63320): nil
	// keeps the strict default, while a compaction on a basic session source
	// sends the guardian verdict format non-strict.
	OutputSchemaStrict           *bool
	StreamHandler                ResponsesStreamHandler
	DisableHostedImageGeneration bool
	PermissionProfile            *sandbox.PermissionProfile
	// OnConversationItem, when non-nil, receives conversation items that a
	// sampling request records in live history while it is running. Rust #49119
	// records the content-filter guidance with `sess.record_conversation_items`
	// before the retry is issued, so the retried request carries it; Go's retry
	// loop owns the request body, so the item is appended to the attempt input
	// here and handed to the caller for recording.
	OnConversationItem func(item any)
	// OnWireInputBounded, when non-nil, receives the original and bounded wire
	// copies when the outgoing-message soft cap changed executed-tool-call
	// metadata. Rust uses the same hook to invalidate a Code Mode cell's
	// completeness after the wire copy loses calls or arguments (#47957).
	OnWireInputBounded func(original, bounded []any)
	// Preempt, when non-nil, carries the sampling request's preemption signal
	// (Rust #48141's `StepContext::preempt`): closing it interrupts request
	// setup, the response stream and the retry backoff so the queued user input
	// reaches the model without waiting for the unfinished response. A
	// preempted request returns a response with Preempted set and no output.
	Preempt <-chan struct{}
	// InterruptOnCancel mirrors Rust #57864's `features.interrupt_on_cancel`:
	// when a Responses Lite turn is cancelled the request tells the server to
	// interrupt the response and drains the terminal event (bounded by one
	// second) instead of abandoning the socket. The completed part keeps its
	// usage accounting and the connection stays reusable.
	InterruptOnCancel bool
	// completionObserved, when set, reports that this attempt's stream parsed
	// its `response.completed` event. It closes the race between a steer and a
	// completion the producer already accepted (Rust #61958's consumer_dropped
	// / settlement_started ordering).
	completionObserved func()
}

type AgentUsage struct {
	InputTokens           int64
	CachedInputTokens     int64
	CacheWriteInputTokens int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	TotalTokens           int64

	// CodexRolloutBudgetUnits is the provider-reported number of units
	// consumed from the shared rollout budget. It is an internal-only value
	// parsed from the completed Responses API usage and must not be serialized
	// into protocol, JSON schema, or TypeScript representations (mirrors Rust
	// TokenUsage.codex_rollout_budget_units with skip_serializing/skip).
	CodexRolloutBudgetUnits json.Number `json:"-"`
}

type AgentItem struct {
	ID                    string
	Type                  string
	Text                  string
	Role                  string
	Name                  string
	Namespace             string
	CallID                string
	Arguments             string
	EncryptedFunctionArgs *[]string `json:"encrypted_function_args,omitempty"`
	Input                 string
	Status                string
	Execution             string
	Search                map[string]any
	Data                  map[string]any
	// ContentTokenCount is the producer-supplied native content-token count
	// for a completed assistant message, including any sampled footer.
	// It is completion telemetry only: it never enters stored items or model
	// requests, so it is excluded from JSON.
	ContentTokenCount *uint64 `json:"-"`
	// ContentFormat labels assistant text that needs renderer processing
	// before display (Rust #69525 AgentMessageItem.content_format). It is
	// in-process only: it never enters stored items or model requests.
	ContentFormat *protocol.AgentMessageFormat `json:"-"`
	// Rendering holds renderer-provided display output stored alongside the
	// original assistant message (Rust #69525 AgentMessageItem.rendering).
	// It is in-process only and never changes the text sent back to the model.
	Rendering *protocol.RenderedAgentMessage `json:"-"`
	// IntelligentUI mirrors Rust ThreadItemPayload::AgentMessage.intelligent_ui;
	// in-process only and never persisted or serialized on the wire.
	IntelligentUI *protocol.IntelligentUI `json:"-"`

	// Locally observed metadata is intentionally private so JSON input cannot
	// forge warehouse-only executed-tool records.
	executedToolCalls []ExecutedToolCall
	// cellID associates the recorded tool calls with the originating Code Mode
	// cell shared across its exec and wait outputs (Rust #41058). Input cannot
	// forge this field.
	cellID string
	// toolCallsComplete reports whether the host retained the cell's complete
	// ordered call inventory. Arguments may be truncated independently.
	toolCallsComplete *bool
}

func (i *AgentItem) MarshalJSON() ([]byte, error) {
	if i == nil {
		return []byte("null"), nil
	}
	switch strings.ToLower(strings.TrimSpace(i.Type)) {
	case "function_call":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID                    string    `json:"id,omitempty"`
			Type                  string    `json:"type"`
			Status                string    `json:"status,omitempty"`
			EncryptedContent      *string   `json:"encrypted_content,omitempty"`
			Name                  string    `json:"name"`
			Namespace             string    `json:"namespace,omitempty"`
			Arguments             string    `json:"arguments"`
			EncryptedFunctionArgs *[]string `json:"encrypted_function_args,omitempty"`
			CallID                string    `json:"call_id"`
		}{
			ID:                    i.ID,
			Type:                  i.Type,
			Status:                firstAgentItemValue(i.Status, stringValueFromAgentItemMap(i.Data, "status")),
			EncryptedContent:      agentItemEncryptedContent(i.Data),
			Name:                  i.Name,
			Namespace:             i.Namespace,
			Arguments:             i.Arguments,
			EncryptedFunctionArgs: cloneAgentStringSlicePtr(i.EncryptedFunctionArgs),
			CallID:                firstAgentItemValue(i.CallID, i.ID),
		})
	case "custom_tool_call":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string  `json:"id,omitempty"`
			Type             string  `json:"type"`
			Status           string  `json:"status,omitempty"`
			EncryptedContent *string `json:"encrypted_content,omitempty"`
			CallID           string  `json:"call_id"`
			Name             string  `json:"name"`
			Namespace        string  `json:"namespace,omitempty"`
			Input            string  `json:"input"`
		}{
			ID:               i.ID,
			Type:             i.Type,
			Status:           i.Status,
			EncryptedContent: agentItemEncryptedContent(i.Data),
			CallID:           firstAgentItemValue(i.CallID, i.ID),
			Name:             i.Name,
			Namespace:        i.Namespace,
			Input:            i.Input,
		})
	case "tool_search_call":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string  `json:"id,omitempty"`
			Type             string  `json:"type"`
			CallID           *string `json:"call_id"`
			Status           string  `json:"status,omitempty"`
			EncryptedContent *string `json:"encrypted_content,omitempty"`
			Execution        string  `json:"execution"`
			Arguments        any     `json:"arguments"`
		}{
			ID:               i.ID,
			Type:             i.Type,
			CallID:           optionalAgentItemString(firstAgentItemValue(i.CallID, i.ID)),
			Status:           i.Status,
			EncryptedContent: agentItemEncryptedContent(i.Data),
			Execution:        firstAgentItemValue(i.Execution, "client"),
			Arguments:        agentItemSearchArguments(i),
		})
	case "web_search_call":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string         `json:"id,omitempty"`
			Type             string         `json:"type"`
			Status           string         `json:"status,omitempty"`
			EncryptedContent *string        `json:"encrypted_content,omitempty"`
			Action           map[string]any `json:"action,omitempty"`
		}{
			ID:               i.ID,
			Type:             i.Type,
			Status:           i.Status,
			EncryptedContent: agentItemEncryptedContent(i.Data),
			Action:           cloneAgentItemMap(i.Search),
		})
	case "reasoning":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string                          `json:"id,omitempty"`
			Type             string                          `json:"type"`
			Summary          []responsesReasoningSummary     `json:"summary"`
			Content          []responsesReasoningTextContent `json:"content,omitempty"`
			EncryptedContent *string                         `json:"encrypted_content"`
		}{
			ID:               i.ID,
			Type:             "reasoning",
			Summary:          agentReasoningSummary(i.Data),
			Content:          agentReasoningContent(i.Data),
			EncryptedContent: agentReasoningEncryptedContent(i.Data),
		})
	case "image_generation_call":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string  `json:"id,omitempty"`
			Type             string  `json:"type"`
			Status           string  `json:"status"`
			EncryptedContent *string `json:"encrypted_content,omitempty"`
			RevisedPrompt    string  `json:"revised_prompt,omitempty"`
			Result           string  `json:"result"`
		}{
			ID:               i.ID,
			Type:             "image_generation_call",
			Status:           firstAgentItemValue(i.Status, stringValueFromAgentItemMap(i.Data, "status")),
			EncryptedContent: agentItemEncryptedContent(i.Data),
			RevisedPrompt:    stringValueFromAgentItemMap(i.Data, "revised_prompt", "revisedPrompt"),
			Result:           firstAgentItemValue(stringValueFromAgentItemMap(i.Data, "result"), i.Text),
		})
	case "compaction":
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string `json:"id,omitempty"`
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
		}{
			ID:               i.ID,
			Type:             "compaction",
			EncryptedContent: agentItemEncryptedContentString(i.Data),
		})
	case "", "agent_message":
		phase := stringValueFromAgentItemMap(i.Data, "phase", "messagePhase", "message_phase")
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID               string                       `json:"id,omitempty"`
			Type             string                       `json:"type"`
			Role             string                       `json:"role"`
			Phase            string                       `json:"phase,omitempty"`
			Status           string                       `json:"status,omitempty"`
			EncryptedContent *string                      `json:"encrypted_content,omitempty"`
			Content          []responsesAgentContentBlock `json:"content"`
		}{
			ID:               i.ID,
			Type:             "message",
			Role:             "assistant",
			Phase:            phase,
			Status:           firstAgentItemValue(i.Status, stringValueFromAgentItemMap(i.Data, "status")),
			EncryptedContent: agentItemEncryptedContent(i.Data),
			Content:          agentMessageContentBlocks(i),
		})
	default:
		return marshalAgentItemWithExecutedToolCalls(i, struct {
			ID   string `json:"id,omitempty"`
			Type string `json:"type"`
			Text string `json:"text,omitempty"`
		}{ID: i.ID, Type: i.Type, Text: i.Text})
	}
}

func cloneAgentStringSlicePtr(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	cloned := append([]string{}, (*value)...)
	return &cloned
}

func agentItemEncryptedContent(data map[string]any) *string {
	for _, key := range []string{"encrypted_content", "encryptedContent"} {
		if value, ok := data[key].(string); ok {
			return &value
		}
	}
	return nil
}

func agentItemEncryptedContentString(data map[string]any) string {
	if value := agentItemEncryptedContent(data); value != nil {
		return *value
	}
	return ""
}

func agentMessageContentBlocks(item *AgentItem) []responsesAgentContentBlock {
	if item != nil {
		if blocks, ok := item.Data["outputContent"].([]responsesAgentContentBlock); ok {
			return append([]responsesAgentContentBlock(nil), blocks...)
		}
		if raw, ok := item.Data["outputContent"]; ok {
			switch values := raw.(type) {
			case []any:
				encoded, err := json.Marshal(values)
				if err == nil {
					var blocks []responsesAgentContentBlock
					if json.Unmarshal(encoded, &blocks) == nil {
						return blocks
					}
				}
			}
		}
	}
	text := ""
	if item != nil {
		text = item.Text
	}
	return []responsesAgentContentBlock{{Type: "output_text", Text: text}}
}

func marshalAgentItemWithExecutedToolCalls(item *AgentItem, value any) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil || item == nil {
		return encoded, err
	}
	// Rust #46081: a completeness marker always carries an explicit call list,
	// using [] for an empty inventory.
	if len(item.executedToolCalls) == 0 && item.cellID == "" && item.toolCallsComplete == nil {
		return encoded, err
	}
	var object map[string]any
	if err := json.Unmarshal(encoded, &object); err != nil {
		return nil, err
	}
	calls := item.executedToolCalls
	if calls == nil {
		calls = []ExecutedToolCall{}
	}
	metadata := map[string]any{executedToolCallsField: calls}
	if item.cellID != "" {
		metadata["cell_id"] = item.cellID
	}
	if item.toolCallsComplete != nil {
		metadata["tool_calls_complete"] = *item.toolCallsComplete
	}
	object[internalChatMessageMetadataPassthroughField] = metadata
	return json.Marshal(object)
}

// SetExecutedToolCallCell associates the recorded tool calls with the Code
// Mode cell shared across its exec and wait outputs (Rust #41058).
func (i *AgentItem) SetExecutedToolCallCell(cellID string) {
	if i != nil {
		i.cellID = strings.TrimSpace(cellID)
	}
}

// SetExecutedToolCallsComplete marks whether the host retained the cell's
// complete ordered call inventory. Arguments may be truncated independently
// (Rust #51892).
func (i *AgentItem) SetExecutedToolCallsComplete(complete bool) {
	if i != nil {
		value := complete
		i.toolCallsComplete = &value
	}
}

// ClearExecutedToolCallsComplete discards a completion claim when the host
// cannot retain the cell's full evidence (Rust's
// `ResponseItem::clear_tool_calls_complete`).
func (i *AgentItem) ClearExecutedToolCallsComplete() {
	if i != nil {
		i.toolCallsComplete = nil
	}
}

type responsesReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesReasoningTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type AgentResponse struct {
	ResponseID string
	// SampledThroughSequence is the highest persisted history identity included
	// in the regular inference request that produced this response. It is
	// internal harness state and never serialized to storage as model output.
	SampledThroughSequence *uint64 `json:"-"`
	Message                string
	Items                  []AgentItem
	Usage                  AgentUsage
	Model                  string
	ProviderID             string
	RequestID              string
	ServerModel            string
	TurnState              string
	ModelsETag             string
	Headers                map[string]string
	RateLimits             []ResponsesRateLimitSnapshot
	ReasoningIncluded      *bool
	TimingMetrics          map[string]any
	// Preempted reports that the sampling request was interrupted by new user
	// input before it produced a response (Rust #48141's
	// `SamplingRequestResult { needs_follow_up: true }` for a signaled step). The
	// turn continues with the queued input instead of treating the step as a
	// failure.
	Preempted bool
	// Drained reports that a preempted Responses Lite WebSocket stream was
	// interrupted gracefully and drained to its terminal event (Rust #55969).
	// Items and ResponseID are the completed parts the server retained, so the
	// turn records them and continues from ResponseID instead of resending full
	// history.
	Drained bool
	// Canceled reports that the turn was cancelled while sampling and the
	// upstream response was interrupted (Rust #57864). Items and Usage are the
	// completed part the server retained; the turn still ends as aborted but
	// the usage is accounted for.
	Canceled bool
	// RoutingAffinity is the routing pin from the WebSocket handshake that
	// produced this response, kept so a Guardian review of it can reuse the
	// same edge route (Rust #57710's ResponseStream::routing_affinity).
	RoutingAffinity *network.RoutingAffinity
}

func AgentResponseMetadata(response *AgentResponse) map[string]any {
	metadata := map[string]any{}
	if response == nil {
		return metadata
	}
	if strings.TrimSpace(response.Model) != "" {
		metadata["model"] = response.Model
	}
	if strings.TrimSpace(response.ProviderID) != "" {
		metadata["providerId"] = response.ProviderID
		metadata["provider_id"] = response.ProviderID
	}
	if strings.TrimSpace(response.ResponseID) != "" {
		metadata["responseId"] = response.ResponseID
		metadata["response_id"] = response.ResponseID
	}
	if strings.TrimSpace(response.RequestID) != "" {
		metadata["requestId"] = response.RequestID
		metadata["request_id"] = response.RequestID
	}
	if strings.TrimSpace(response.ServerModel) != "" {
		metadata["serverModel"] = response.ServerModel
		metadata["server_model"] = response.ServerModel
	}
	if strings.TrimSpace(response.TurnState) != "" {
		metadata["turnState"] = response.TurnState
		metadata["turn_state"] = response.TurnState
	}
	if strings.TrimSpace(response.ModelsETag) != "" {
		metadata["modelsETag"] = response.ModelsETag
		metadata["models_etag"] = response.ModelsETag
	}
	if len(response.Headers) > 0 {
		headers := cloneStringMap(response.Headers)
		metadata["responseHeaders"] = headers
		metadata["response_headers"] = cloneStringMap(headers)
	}
	if len(response.RateLimits) > 0 {
		rateLimits := append([]ResponsesRateLimitSnapshot(nil), response.RateLimits...)
		metadata["rateLimits"] = rateLimits
		metadata["rate_limits"] = append([]ResponsesRateLimitSnapshot(nil), rateLimits...)
	}
	if response.ReasoningIncluded != nil {
		metadata["reasoningIncluded"] = *response.ReasoningIncluded
		metadata["reasoning_included"] = *response.ReasoningIncluded
	}
	if len(response.TimingMetrics) > 0 {
		metadata["timingMetrics"] = cloneMapAny(response.TimingMetrics)
		metadata["timing_metrics"] = cloneMapAny(response.TimingMetrics)
	}
	return metadata
}

type AgentRunner interface {
	Run(ctx context.Context, request *AgentRequest) (*AgentResponse, error)
}

// RemoteCompactionV2Capable is implemented by runners that can execute a
// Responses remote compaction V2 request and return an encrypted compaction
// checkpoint. Production ResponsesAgentRunner reports support when its
// provider and model are configured for V2; test or host fakes opt in only
// when they implement the protocol.
type RemoteCompactionV2Capable interface {
	SupportsRemoteCompactionV2() bool
}

type UnavailableAgentRunner struct{ Err error }

func (r *UnavailableAgentRunner) Run(ctx context.Context, request *AgentRequest) (*AgentResponse, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if r != nil && r.Err != nil {
		return nil, r.Err
	}
	return nil, errors.New("model-backed agent is unavailable")
}

type LocalAgentRunner struct{}

func NewLocalAgentRunner() *LocalAgentRunner {
	return &LocalAgentRunner{}
}

func (r *LocalAgentRunner) Run(ctx context.Context, request *AgentRequest) (*AgentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request == nil {
		return nil, ErrInvalidAgentRequest
	}
	prompt := strings.TrimSpace(request.Prompt)
	if prompt == "" {
		return nil, errors.New("prompt is required")
	}
	message := LocalAgentMessage(prompt)
	itemID := "agent-message-1"
	responseID := "resp-local"
	if request.TurnID != "" {
		itemID = "agent-message-" + strings.TrimPrefix(request.TurnID, "turn-")
		responseID = "resp-" + request.TurnID
	}
	inputTokens := estimateTokens(prompt)
	outputTokens := estimateTokens(message)
	return &AgentResponse{
		ResponseID: responseID,
		Message:    message,
		Items: []AgentItem{{
			ID:   itemID,
			Type: "agent_message",
			Text: message,
		}},
		Usage: AgentUsage{
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			TotalTokens:  inputTokens + outputTokens,
		},
		Model:      request.Model,
		ProviderID: request.ProviderID,
	}, nil
}

func AgentUsageTotalTokens(usage AgentUsage) int64 {
	if usage.TotalTokens != 0 {
		return usage.TotalTokens
	}
	return usage.InputTokens + usage.OutputTokens
}

func LocalAgentMessage(prompt string) string {
	firstLine := strings.TrimSpace(prompt)
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = strings.TrimSpace(firstLine[:idx])
	}
	if firstLine == "" {
		firstLine = "prompt"
	}
	return "Go Codex exec stub received: " + firstLine
}

func estimateTokens(value string) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	return int64(len(strings.Fields(value)))
}

func firstAgentItemValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func optionalAgentItemString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func stringValueFromAgentItemMap(values map[string]any, keys ...string) string {
	if values == nil {
		return ""
	}
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case string:
			if strings.TrimSpace(typed) != "" {
				return strings.TrimSpace(typed)
			}
		}
	}
	return ""
}

func cloneAgentItemMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func agentItemSearchArguments(item *AgentItem) map[string]any {
	if item == nil {
		return nil
	}
	if item.Search != nil {
		return cloneAgentItemMap(item.Search)
	}
	if strings.TrimSpace(item.Arguments) == "" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(item.Arguments), &out); err != nil {
		return nil
	}
	return out
}

func agentReasoningSummary(data map[string]any) []responsesReasoningSummary {
	values := agentStringSliceFromData(data, "summary")
	out := make([]responsesReasoningSummary, 0, len(values))
	for _, value := range values {
		out = append(out, responsesReasoningSummary{Type: "summary_text", Text: value})
	}
	if out == nil {
		return []responsesReasoningSummary{}
	}
	return out
}

func agentReasoningContent(data map[string]any) []responsesReasoningTextContent {
	values := agentStringSliceFromData(data, "reasoningContent", "content")
	out := make([]responsesReasoningTextContent, 0, len(values))
	for _, value := range values {
		out = append(out, responsesReasoningTextContent{Type: "reasoning_text", Text: value})
	}
	return out
}

func agentReasoningEncryptedContent(data map[string]any) *string {
	for _, key := range []string{"encrypted_content", "encryptedContent"} {
		if value, ok := data[key].(string); ok {
			return &value
		}
	}
	return nil
}

func agentStringSliceFromData(data map[string]any, keys ...string) []string {
	for _, key := range keys {
		value, ok := data[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case []string:
			return append([]string(nil), typed...)
		case []any:
			out := make([]string, 0, len(typed))
			for _, item := range typed {
				if text, ok := item.(string); ok {
					out = append(out, text)
				}
			}
			return out
		case string:
			if strings.TrimSpace(typed) != "" {
				return []string{typed}
			}
		}
	}
	return nil
}
