package model

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"codex_go/codexapi"
	contextfrag "codex_go/context"
	"codex_go/network"
	"codex_go/protocol"
)

// Rust 5a0d0929e2: connection failures during sampling are retried with
// exponential delays from 5s to 60s so the stream stays alive while the
// provider becomes reachable again.
const initialConnectionRetryDelay = 5 * time.Second
const maxConnectionRetryDelay = 60 * time.Second

// responsesLongRetryWait is Rust #65572's LONG_RETRY_WAIT: a first WebSocket
// reconnect notice is withheld unless the server directed at least this long.
const responsesLongRetryWait = 10 * time.Second

type ResponsesStreamEventKind string

const (
	ResponsesStreamEventHeaders       ResponsesStreamEventKind = "response.headers"
	ResponsesStreamEventServerModel   ResponsesStreamEventKind = "response.server_model"
	ResponsesStreamEventRateLimits    ResponsesStreamEventKind = "response.rate_limits"
	ResponsesStreamEventModelsETag    ResponsesStreamEventKind = "response.models_etag"
	ResponsesStreamEventModelETag     ResponsesStreamEventKind = "response.model_etag"
	ResponsesStreamEventReasoning     ResponsesStreamEventKind = "response.server_reasoning_included"
	ResponsesStreamEventTimingMetrics ResponsesStreamEventKind = "responsesapi.websocket_timing"
	ResponsesStreamEventModelReroute  ResponsesStreamEventKind = "response.model_reroute"
	ResponsesStreamEventModelVerify   ResponsesStreamEventKind = "response.model_verification"
	ResponsesStreamEventModeration    ResponsesStreamEventKind = "response.turn_moderation_metadata"
	// ResponsesStreamEventGuardianAssessment carries action-bound Guardian
	// evidence from a `response.metadata` event (Rust #57757). It is
	// request-scoped evidence: it never enters conversation history and does not
	// authorize a tool by itself.
	ResponsesStreamEventGuardianAssessment        ResponsesStreamEventKind = "response.guardian_assessment"
	ResponsesStreamEventSafetyBuffer              ResponsesStreamEventKind = "response.safety_buffering"
	ResponsesStreamEventCreated                   ResponsesStreamEventKind = "response.created"
	ResponsesStreamEventOutputAdded               ResponsesStreamEventKind = "response.output_item.added"
	ResponsesStreamEventOutputDone                ResponsesStreamEventKind = "response.output_item.done"
	ResponsesStreamEventOutputText                ResponsesStreamEventKind = "response.output_text.delta"
	ResponsesStreamEventToolInputDelta            ResponsesStreamEventKind = "response.tool_call_input.delta"
	ResponsesStreamEventPlanDelta                 ResponsesStreamEventKind = "response.plan.delta"
	ResponsesStreamEventReasoningSummaryTextDelta ResponsesStreamEventKind = "response.reasoning_summary_text.delta"
	ResponsesStreamEventReasoningTextDelta        ResponsesStreamEventKind = "response.reasoning_text.delta"
	ResponsesStreamEventReasoningSummaryPartAdded ResponsesStreamEventKind = "response.reasoning_summary_part.added"
	ResponsesStreamEventCompleted                 ResponsesStreamEventKind = "response.completed"
	ResponsesStreamEventRetrying                  ResponsesStreamEventKind = "response.retrying"
)

type ResponsesStreamEvent struct {
	Kind            ResponsesStreamEventKind
	RetryAttempt    uint64
	RetryMax        uint64
	RetryError      string
	RetryDelay      time.Duration
	RetryHTTPStatus *uint16
	RetryStatus     string
	// RetryServerOverloaded reports a long first WebSocket retry whose error is
	// a typed server overload, which the notice preserves instead of reporting a
	// generic stream disconnect (Rust #65572).
	RetryServerOverloaded bool
	ResponseID            string
	RequestID             string
	Model                 string
	TurnState             string
	ModelsETag            string
	// ModelETag is the per-model refresh hint from x-model-etag (Rust #69310).
	ModelETag string
	// RoutingAffinity is the handshake pin of the connection that produced
	// this event. It never leaves the transport: RuntimeRouter keeps it beside
	// the parent response id for Guardian routing only (Rust #57710).
	RoutingAffinity    *network.RoutingAffinity
	Headers            map[string]string
	RateLimit          *ResponsesRateLimitSnapshot
	TimingMetrics      map[string]any
	Reasoning          *bool
	Reroute            *ResponsesModelReroute
	Verification       *ResponsesModelVerification
	ModerationMetadata any
	GuardianAssessment *ResponsesGuardianAssessment
	SafetyBuffering    *ResponsesSafetyBuffering
	Item               *AgentItem
	RawItem            json.RawMessage
	Delta              string
	ItemID             string
	CallID             string
	// ContentFormat labels an assistant text delta with the renderer format
	// of its message (Rust #69525 AgentMessageContentDeltaEvent.content_format).
	// The turn loop sets it from the step's selected renderer.
	ContentFormat  *protocol.AgentMessageFormat
	PlanDelta      *ResponsesPlanDelta
	ReasoningDelta *ResponsesReasoningDelta
	ReasoningPart  *ResponsesReasoningPart
	Usage          *AgentUsage
	UsageMetadata  *ResponseUsageMetadata
	// ReasoningRemovals reports the replayed reasoning items the API dropped.
	// Nil means the response did not report input transformations at all.
	ReasoningRemovals *ReasoningRemovals
	EndTurn           *bool
	RawType           string
}

// terminalProviderStreamError recognizes Rust's `parse_terminal_provider_error`
// (codex-api/src/error.rs, #47967/#56445/#58434) for streamed errors: an error
// object whose `code` is `flex_unavailable`, `model_not_found` or one of the
// audio validation codes, either as the SSE event's top-level `error` field or
// as the `response.error` payload of a `response.failed` event.
func terminalProviderStreamError(data []byte) (*codexapi.APIError, bool) {
	var payload struct {
		Error    *responsesAgentAPIErrorBody `json:"error"`
		Response struct {
			Error *responsesAgentAPIErrorBody `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false
	}
	for _, body := range []*responsesAgentAPIErrorBody{payload.Error, payload.Response.Error} {
		if apiErr := terminalProviderError(body, 0); apiErr != nil {
			return apiErr, true
		}
	}
	return nil, false
}

// streamErrorEvent classifies a standalone SSE `error` event like Rust's
// `parse_error_event` (Rust #62356/#62354): recognized terminal provider and
// policy codes end the stream immediately, while unknown notifications stay
// non-terminal. Errors nested in `response.failed` use responseFailedError.
func streamErrorEvent(data []byte) error {
	if apiErr, ok := terminalProviderStreamError(data); ok {
		return apiErr
	}
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	rawError := bytes.TrimSpace(payload.Error)
	if len(rawError) == 0 || string(rawError) == "null" {
		return nil
	}
	var body responsesFailedErrorBody
	if err := json.Unmarshal(rawError, &body); err != nil || body.Code == nil {
		return nil
	}
	switch strings.TrimSpace(*body.Code) {
	case "insufficient_quota", "credit_balance_exhausted",
		"usage_not_included", "invalid_prompt",
		"misalignment_policy_violation", "cyber_policy", "bio_policy",
		"api_key_spend_limit_exceeded", "organization_spend_limit_exceeded",
		"project_spend_limit_exceeded", "policy_capacity_unavailable",
		"server_is_overloaded":
	default:
		return nil
	}
	wrapped := append([]byte(`{"response":{"error":`), rawError...)
	wrapped = append(wrapped, []byte(`}}`)...)
	return responseFailedError(wrapped)
}

// spendLimitError classifies Rust #62329's scoped spend-limit provider codes.
// A statusless streamed error or HTTP 429 is terminal; another status keeps the
// caller's generic classification.
func spendLimitError(code string, status int) *codexapi.APIError {
	var kind codexapi.APIErrorKind
	var message string
	switch code {
	case "api_key_spend_limit_exceeded":
		kind, message = codexapi.ErrorAPIKeySpendLimitExceeded, "Your API key has reached its spend limit."
	case "project_spend_limit_exceeded":
		kind, message = codexapi.ErrorProjectSpendLimitExceeded, "Your API project has reached its spend limit."
	case "organization_spend_limit_exceeded":
		kind, message = codexapi.ErrorOrganizationSpendLimitExceeded, "Your API organization has reached its spend limit."
	default:
		return nil
	}
	if status != 0 && status != http.StatusTooManyRequests {
		return nil
	}
	return &codexapi.APIError{Kind: kind, Status: status, Message: message}
}

// terminalProviderError maps provider error codes that end a turn without
// retries, preserving the provider message and any eligible HTTP status.
// Status 0 means the error arrived streamed, without a status.
func terminalProviderError(body *responsesAgentAPIErrorBody, status int) *codexapi.APIError {
	if body == nil {
		return nil
	}
	code := responseErrorCode(body)
	if audioValidationErrorCodes[code] {
		// Rust #58434: audio validation failures are terminal on a statusless
		// error or an HTTP 400, keep the provider message, and fall back to a
		// fixed copy when it is absent or blank.
		if status != 0 && status != http.StatusBadRequest {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = AudioInputFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Status: status, Message: message, AudioValidationCode: code, AudioInputErrorKind: string(codexapi.AudioInputErrorKindFor(code, message))}
	}
	switch code {
	case "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded":
		// Rust #62329: scoped spend limits are terminal on a statusless
		// streamed error or an HTTP 429 and name the exhausted scope.
		if apiErr := spendLimitError(code, status); apiErr != nil {
			return apiErr
		}
	case "budget_reached":
		// Rust #59228: a provider budget stop is terminal for a statusless
		// streamed error or an HTTP 400; retry advice and later completion
		// events are ignored.
		if status != 0 && status != http.StatusBadRequest {
			return nil
		}
		return &codexapi.APIError{Kind: codexapi.ErrorSessionBudgetExceeded, Status: status}
	case "flex_unavailable":
		if status != 0 && status != http.StatusTooManyRequests {
			return nil
		}
		if status == 0 {
			status = http.StatusTooManyRequests
		}
		return &codexapi.APIError{Kind: codexapi.ErrorFlexUnavailable, Status: status, Message: strings.TrimSpace(body.Message)}
	case "model_not_found":
		switch status {
		case 0, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		default:
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = "model_not_found"
		}
		// Rust #65356: a 400 whose body names a model outside the accessible
		// catalog keeps that reason so turn analytics can separate it from other
		// model-not-found failures.
		apiErr := &codexapi.APIError{Kind: codexapi.ErrorModelNotFound, Status: status, Message: message}
		if status == http.StatusBadRequest &&
			strings.TrimSpace(body.Subreason) == string(codexapi.SubreasonModelNotInAccessibleCatalog) {
			apiErr = apiErr.WithSubreason(codexapi.SubreasonModelNotInAccessibleCatalog)
		}
		return apiErr
	case "inference_hook_denied":
		// Rust #60511: a workspace inference-hook denial is terminal on a
		// statusless streamed error or an HTTP 403 and keeps the provider
		// message.
		if status != 0 && status != http.StatusForbidden {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = InferenceHookDeniedFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorInferenceHookDenied, Status: status, Message: message}
	case "context_length_exceeded":
		// Rust #60482: a context-length failure is typed on the same 400 the
		// HTTP path classifies, and also on a statusless streamed error, so both
		// transports compact instead of retrying. A 503 keeps the generic
		// retryable path.
		if status != 0 && status != http.StatusBadRequest {
			return nil
		}
		return &codexapi.APIError{Kind: codexapi.ErrorContextWindowExceeded, Status: status, Message: strings.TrimSpace(body.Message)}
	case "invalid_access_program", "unsupported_access_program":
		// Rust #60481: a statusless streamed rejection names the access
		// program the model cannot use, and is terminal.
		if status != 0 {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = AccessProgramUnsupportedFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorInvalidRequest, Status: status, Message: message}
	case "content_policy_violation":
		// Rust #60479: content-policy refusals are terminal on a statusless
		// streamed error or an HTTP 400 and keep their provider message.
		if status != 0 && status != http.StatusBadRequest {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = ContentPolicyFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorContentPolicyViolation, Status: status, Message: message}
	case "access_program_not_enabled":
		// Rust #60476: an HTTP 403 keeps its response details in the API
		// bridge; the statusless streamed form is terminal here.
		if status != 0 {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = AccessProgramNotEnabledFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorAccessProgramNotEnabled, Status: status, Message: message}
	case "daybreak_red_strong_session_required":
		// Rust #67964: the statusless streamed form is terminal here; an HTTP
		// 403 keeps its response details in the API bridge.
		if status != 0 {
			return nil
		}
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = StrongSessionGuidance
		}
		return &codexapi.APIError{Kind: codexapi.ErrorStrongSessionRequired, Status: status, Message: message}
	}
	return nil
}

// ResponseUsageMetadata mirrors Rust protocol::ResponseUsageMetadata (#41087):
// per-response usage metadata reported by the upstream service. Amount stays a
// string so high-precision values survive without numeric conversion.
type ResponseUsageMetadata struct {
	Amount   *string         `json:"amount"`
	Metadata json.RawMessage `json:"metadata"`
}

type ResponsesModelReroute struct {
	FromModel string
	ToModel   string
	Reason    string
}

type ResponsesModelVerification struct {
	Verifications []string
}

type ResponsesSafetyBuffering struct {
	Model           string
	UseCases        []string
	Reasons         []string
	ShowBufferingUI bool
	FasterModel     *string
}

type ResponsesPlanDelta struct {
	ItemID string
	Delta  string
}

type ResponsesReasoningDelta struct {
	ItemID       string
	Delta        string
	SummaryIndex *int
	ContentIndex *int
}

type ResponsesReasoningPart struct {
	ItemID       string
	SummaryIndex int
}

type ResponsesStreamHandler func(event *ResponsesStreamEvent)

type ResponsesRateLimitSnapshot struct {
	LimitID              string                         `json:"limitId,omitempty"`
	HasLimitID           bool                           `json:"-"`
	LimitName            string                         `json:"limitName,omitempty"`
	NormalModelSlug      string                         `json:"normalModelSlug,omitempty"`
	Primary              *ResponsesRateLimitWindow      `json:"primary,omitempty"`
	Secondary            *ResponsesRateLimitWindow      `json:"secondary,omitempty"`
	Credits              *ResponsesCreditsSnapshot      `json:"credits,omitempty"`
	IndividualLimit      *ResponsesSpendControlSnapshot `json:"individualLimit,omitempty"`
	SpendControlReached  *bool                          `json:"spendControlReached,omitempty"`
	PlanType             string                         `json:"planType,omitempty"`
	RateLimitReachedType string                         `json:"rateLimitReachedType,omitempty"`
}

type ResponsesSpendControlSnapshot struct {
	Unit             string `json:"unit,omitempty"`
	Limit            string `json:"limit"`
	Used             string `json:"used"`
	RemainingPercent int32  `json:"remainingPercent"`
	ResetsAt         int64  `json:"resetsAt"`
}

type ResponsesRateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int64  `json:"windowDurationMins,omitempty"`
	ResetsAt           *int64  `json:"resetsAt,omitempty"`
}

type ResponsesCreditsSnapshot struct {
	HasCredits bool    `json:"hasCredits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance,omitempty"`
}

type responsesSSEEvent struct {
	Event string
	Data  []byte
}

// responsesSSECompletedEvent reports whether a parsed frame carries the
// terminal `response.completed` event. Providers that omit the SSE event name
// put the type in the JSON payload instead.
func responsesSSECompletedEvent(sse *responsesSSEEvent) bool {
	if sse == nil {
		return false
	}
	if strings.TrimSpace(sse.Event) == "response.completed" {
		return true
	}
	var payload struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(sse.Data, &payload); err != nil {
		return false
	}
	return strings.TrimSpace(payload.Type) == "response.completed"
}

var errResponsesStreamFailed = errors.New("response.failed event received")

type responsesStreamAccumulator struct {
	rateLimits            []ResponsesRateLimitSnapshot
	responseID            string
	serverModel           string
	items                 []AgentItem
	messages              []string
	usage                 AgentUsage
	hasUsage              bool
	timingMetrics         map[string]any
	functionCallArgDeltas map[string]string
	customToolInputDeltas map[string]string
	declaredCustomTools   map[string]struct{}
	routingAffinity       *network.RoutingAffinity
	// safetyBufferingTreatment carries the response-side safety-buffering
	// headers: the HTTP response headers for a streamed response, or the JSON
	// `headers` of each WebSocket event (Rust's `safety_buffering_for_event`).
	safetyBufferingTreatment safetyBufferingTreatment
}

func newResponsesStreamAccumulator(request *AgentRequest) *responsesStreamAccumulator {
	return &responsesStreamAccumulator{declaredCustomTools: declaredCustomResponseTools(request)}
}

func (r *ResponsesAgentRunner) runStreaming(ctx context.Context, request *AgentRequest, apiRequest *responsesAgentRequest) (*AgentResponse, error) {
	maxRetries := r.streamMaxRetries()
	connectionRetryDelay := initialConnectionRetryDelay
	connectionRetries := uint64(0)
	for attempt := uint64(0); ; attempt++ {
		fields := responsesRequestDiagnosticFields(request, apiRequest)
		fields["stream_attempt"] = attempt + 1
		fields["stream_max_retries"] = maxRetries
		responsesDiagnostic("sampling.start", fields)
		// Rust #61562: each opened response stream pairs its own hooks, and
		// #61587 keeps the request id stable while the attempt number rises.
		attemptHooks := request.beginModelRequestAttempt(ctx, request.Model)
		response, err := r.runStreamingOncePreemptible(ctx, request, apiRequest)
		if hookErr := attemptHooks.finish(ctx, response, err); hookErr != nil && err == nil {
			// Rust #61580: the provider attempt ended, so its unsuccessful
			// accounting is terminal and is never retried.
			response = nil
			err = hookErr
		}
		if err != nil && errors.Is(err, errResponsesSamplingPreempted) {
			// Rust #48141: a signaled step yields the request instead of
			// consuming a retry, and the connection state is dropped so the
			// replacement request sends full history.
			r.dropConnectionForRequest(request)
			return preemptedAgentResponse(request), nil
		}
		if err == nil {
			responsesDiagnostic("sampling.completed", map[string]any{"thread_id": request.ThreadID, "turn_id": request.TurnID, "stream_attempt": attempt + 1, "response_id": response.ResponseID})
			return response, nil
		}
		// Rust 5a0d0929e2 + da898490fc (#38601): connection failures get an
		// unbounded reconnect window (5-60s exponential) that does not consume
		// the bounded stream retry budget, for regular sampling on non-Bedrock
		// providers while the unbounded_connection_retries feature is enabled.
		if r.unboundedConnectionRetriesEnabled() && isResponsesConnectionFailure(err) && !r.providerIsAmazonBedrock() {
			connectionRetries++
			responsesDiagnostic("sampling.connection_retry", map[string]any{"thread_id": request.ThreadID, "turn_id": request.TurnID, "delay_ms": connectionRetryDelay.Milliseconds()})
			recordResponsesRetry("sampling", connectionRetries, connectionRetryDelay, "stream")
			emitResponsesStreamEvent(combinedResponsesStreamHandler(r.StreamHandler, request.StreamHandler), &ResponsesStreamEvent{
				Kind:        ResponsesStreamEventRetrying,
				RetryError:  "Reconnecting... waiting for network",
				RetryDelay:  connectionRetryDelay,
				RetryMax:    maxRetries,
				RetryStatus: "connection_failed",
			})
			if preempted, err := sleepWithContextPreemptible(ctx, request.Preempt, connectionRetryDelay); err != nil {
				return nil, err
			} else if preempted {
				r.dropConnectionForRequest(request)
				return preemptedAgentResponse(request), nil
			}
			connectionRetryDelay *= 2
			if connectionRetryDelay > maxConnectionRetryDelay {
				connectionRetryDelay = maxConnectionRetryDelay
			}
			continue
		}
		retryable := isRetryableResponsesStreamError(err)
		responsesDiagnostic("sampling.failed", map[string]any{"thread_id": request.ThreadID, "turn_id": request.TurnID, "stream_attempt": attempt + 1, "error": err.Error(), "error_kind": responsesDiagnosticErrorKind(err), "retryable": retryable, "retry_budget_remaining": attempt < maxRetries})
		if isContentFilterStreamError(err) {
			// Rust #49119: every sampling block appends the resolved developer
			// guidance to the conversation before the retry decision, so the next
			// request carries it (and the guidance survives an exhausted budget).
			// Rust rebuilds the retried prompt from session history; Go's retry
			// loop owns the request body, so the item joins the attempt input
			// here and is handed to the caller for live-history recording.
			if item := r.contentFilterGuidanceInputItem(request); item != nil {
				apiRequest.Input = append(append([]any(nil), apiRequest.Input...), item)
				if request.OnConversationItem != nil {
					request.OnConversationItem(item)
				}
			}
		}
		if attempt >= maxRetries || !retryable {
			return nil, err
		}
		delay, requested := codexapi.RetryDelayInfo(err)
		if !requested {
			delay = responsesRetryDelay(nil, attempt+1)
		}
		recordResponsesRetry("sampling", attempt+1, delay, "stream")
		// Rust #65572: the first WebSocket reconnect stays quiet so transient
		// blips do not surface, unless the server directed a long wait that would
		// otherwise look like a frozen turn.
		firstWebsocketRetry := attempt == 0 && r.responsesWebSocketEnabled()
		longFirstWait := firstWebsocketRetry && shouldReportFirstWebsocketRetry(err, delay)
		if !firstWebsocketRetry || longFirstWait {
			emitResponsesStreamEvent(combinedResponsesStreamHandler(r.StreamHandler, request.StreamHandler), &ResponsesStreamEvent{
				Kind:                  ResponsesStreamEventRetrying,
				RetryAttempt:          attempt + 1,
				RetryMax:              maxRetries,
				RetryError:            err.Error(),
				RetryDelay:            delay,
				RetryHTTPStatus:       responsesStreamErrorHTTPStatus(err),
				RetryServerOverloaded: longFirstWait && responsesStreamErrorIsServerOverloaded(err),
			})
		}
		if preempted, err := sleepWithContextPreemptible(ctx, request.Preempt, delay); err != nil {
			return nil, err
		} else if preempted {
			// Rust #48141: interrupting the retry backoff preserves the original
			// input for the replacement request.
			r.dropConnectionForRequest(request)
			return preemptedAgentResponse(request), nil
		}
	}
}

// errResponsesSamplingPreempted is the internal marker for a sampling request
// that new user input interrupted (Rust #48141). It never escapes the runner:
// the preempted step becomes an empty, "needs follow-up" response.
var errResponsesSamplingPreempted = errors.New("responses sampling preempted")

// preemptedAgentResponse mirrors Rust's signaled-step result: no assistant
// output, and the turn continues with the queued input.
func preemptedAgentResponse(request *AgentRequest) *AgentResponse {
	response := &AgentResponse{Preempted: true}
	if request != nil {
		response.ProviderID = strings.TrimSpace(request.ProviderID)
		response.Model = strings.TrimSpace(request.Model)
	}
	return response
}

// runStreamingOncePreemptible mirrors Rust #48141's `try_run_sampling_request`:
// the stream future is raced against the request's preemption signal, and a
// preemption cancels the in-flight request so its transport is abandoned.
// Rust #61958 adds one exception: when the stream already observed its
// `response.completed` event, the step keeps that completion so its usage and
// output are settled before the steer opens the follow-up request.
func (r *ResponsesAgentRunner) runStreamingOncePreemptible(ctx context.Context, request *AgentRequest, apiRequest *responsesAgentRequest) (*AgentResponse, error) {
	if request == nil || request.Preempt == nil {
		return r.runStreamingOnce(ctx, request, apiRequest)
	}
	select {
	case <-request.Preempt:
		return nil, errResponsesSamplingPreempted
	default:
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The wrapper records whether the terminal event reached the consumer
	// before the steer arrived; that completion owns a bill the turn must
	// settle instead of discarding (Rust #61958).
	clone := *request
	var completed atomic.Bool
	clone.completionObserved = func() { completed.Store(true) }
	type outcome struct {
		response *AgentResponse
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		response, err := r.runStreamingOnce(streamCtx, &clone, apiRequest)
		done <- outcome{response: response, err: err}
	}()
	// Rust biases this select toward the dropped consumer, so a steer that is
	// already pending wins over a ready stream.
	select {
	case <-request.Preempt:
		cancel()
		return nil, errResponsesSamplingPreempted
	default:
	}
	select {
	case result := <-done:
		// The steer and the terminal event can become ready together; Rust's
		// biased select prefers the dropped consumer, so a completion observed
		// after the steer still yields a drained preemption.
		markResponsePreemptedIfSteered(request.Preempt, result.response)
		return result.response, result.err
	case <-request.Preempt:
		if completed.Load() {
			result := <-done
			markResponsePreemptedIfSteered(request.Preempt, result.response)
			return result.response, result.err
		}
		cancel()
		return nil, errResponsesSamplingPreempted
	}
}

// markResponsePreemptedIfSteered keeps a response the stream already completed
// when new user input interrupted the step: its bill and output are settled
// and the turn continues from the queued input (Rust #61958).
func markResponsePreemptedIfSteered(preempt <-chan struct{}, response *AgentResponse) {
	if response == nil || preempt == nil {
		return
	}
	select {
	case <-preempt:
	default:
		return
	}
	response.Preempted = true
	response.Drained = true
}

// sleepWithContextPreemptible waits for the retry backoff, reporting true when
// new user input interrupted it (Rust #48141's retry-backoff preemption).
func sleepWithContextPreemptible(ctx context.Context, preempt <-chan struct{}, delay time.Duration) (bool, error) {
	if preempt == nil {
		return false, sleepWithContext(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-preempt:
		return true, nil
	case <-timer.C:
		return false, nil
	}
}

// isResponsesConnectionFailure reports whether err is a transport-level
// connection failure (dial refused, no route, DNS, TLS handshake), mirroring
// Rust TransportError::Connection. It never inspects request URLs.
func isResponsesConnectionFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		switch opErr.Op {
		case "dial", "connect":
			return true
		}
		if opErr.Err != nil {
			return errors.Is(opErr.Err, syscall.ECONNREFUSED) ||
				errors.Is(opErr.Err, syscall.ECONNRESET) ||
				errors.Is(opErr.Err, syscall.EHOSTUNREACH) ||
				errors.Is(opErr.Err, syscall.ENETUNREACH) ||
				errors.Is(opErr.Err, syscall.ETIMEDOUT)
		}
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		isTLSCertificateError(err) {
		return true
	}
	// A local Responses proxy may serialize a transport failure across a
	// process boundary and return only its text. Preserve Rust's
	// TransportError::Connection classification for the canonical Windows
	// WSAECONNRESET message instead of spending the bounded stream budget and
	// ending the turn. Keep this deliberately narrow so provider/application
	// errors containing generic words such as "connection" do not retry
	// forever.
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "existing connection was forcibly closed by the remote host") &&
		(strings.Contains(message, "wsasend") || strings.Contains(message, "wsarecv"))
}

func isTLSCertificateError(err error) bool {
	if err == nil {
		return false
	}
	var certErr x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return true
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return true
	}
	return false
}

func (r *ResponsesAgentRunner) providerIsAmazonBedrock() bool {
	return r != nil && r.Provider != nil && strings.EqualFold(r.Provider.Name, AmazonBedrockProviderName)
}

// unboundedConnectionRetriesEnabled reports whether connection failures may
// keep sampling alive with the unbounded reconnect window. nil (unset) means
// the stable feature default: enabled.
func (r *ResponsesAgentRunner) unboundedConnectionRetriesEnabled() bool {
	if r == nil || r.UnboundedConnectionRetries == nil {
		return true
	}
	return *r.UnboundedConnectionRetries
}

func responsesStreamErrorHTTPStatus(err error) *uint16 {
	var status int
	var apiError *codexapi.APIError
	if errors.As(err, &apiError) && apiError != nil {
		status = apiError.Status
	}
	var responsesError *ResponsesAPIError
	if status == 0 && errors.As(err, &responsesError) && responsesError != nil {
		status = responsesError.StatusCode
	}
	if status <= 0 || status > 65535 {
		return nil
	}
	value := uint16(status)
	return &value
}

// requestServiceTier reports the service tier the request carries, which Rust
// reads from the session telemetry's inference-request metadata.
func requestServiceTier(request *AgentRequest) string {
	if request == nil {
		return ""
	}
	return strings.TrimSpace(request.ServiceTier)
}

// requestReasoningEffort reports the reasoning effort the request carries, which
// Rust reads from the session telemetry's inference-request metadata.
func requestReasoningEffort(request *AgentRequest) string {
	if request == nil {
		return ""
	}
	return strings.TrimSpace(request.ReasoningEffort)
}

func (r *ResponsesAgentRunner) runStreamingOnce(ctx context.Context, request *AgentRequest, apiRequest *responsesAgentRequest) (*AgentResponse, error) {
	// Rust instruments the client's stream call with `stream_request`
	// (core/src/session/turn.rs); the span carries the request's diagnostics
	// while the stream is opened.
	streamCtx, streamSpan := r.telemetryTracerFor().StartSpan(ctx, nil, StreamRequestSpanName, nil)
	defer streamSpan.End()
	httpResponse, err := r.doResponsesHTTPRequestWithRetry(streamCtx, request, apiRequest, "text/event-stream", r.requestMaxRetries())
	receivedAt := time.Now()
	if err != nil {
		return nil, err
	}
	defer httpResponse.Body.Close()
	responsesDiagnostic("sampling.headers", map[string]any{
		"thread_id":    request.ThreadID,
		"turn_id":      request.TurnID,
		"http_status":  httpResponse.StatusCode,
		"request_id":   responseHeaderValue(httpResponse.Header, responsesRequestIDHeader, responsesOAIRequestIDHeader),
		"trace_id":     responseHeaderValue(httpResponse.Header, "x-trace-id"),
		"server_model": responseHeaderValue(httpResponse.Header, responsesOpenAIModelHeader, responsesXOpenAIModelHeader),
	})
	// The handler is built before the status check because a usage-limit error
	// still refreshes the client's rate-limit snapshot from its headers.
	handler := r.streamHandlerWithModelRefresh(combinedResponsesStreamHandler(r.StreamHandler, request.StreamHandler), requestModel(request))
	if httpResponse.StatusCode < 200 || httpResponse.StatusCode >= 300 {
		responseBody, readErr := io.ReadAll(io.LimitReader(httpResponse.Body, 16<<20))
		if readErr != nil {
			return nil, readErr
		}
		apiErr := responsesHTTPError(r.providerName(), httpResponse.StatusCode, httpResponse.Header, responseBody, receivedAt)
		setResponsesAPIErrorURL(apiErr, httpResponse)
		emitUsageLimitErrorHeaderEvents(handler, httpResponse.Header, apiErr)
		return nil, apiErr
	}
	r.rememberTurnStateFromHeaders(request, httpResponse.Header)
	emitResponsesHeaderEvents(handler, httpResponse.Header)
	// Rust derives the safety-buffering treatment from the response headers once
	// per stream and threads it into every event.
	treatment, _ := safetyBufferingTreatmentFromHeaders(httpResponse.Header)
	response, err := parseResponsesStreamWithTreatment(streamCtx, newIdleTimeoutReader(httpResponse.Body, r.streamIdleTimeout()), request, r.ProviderID, handler, r.Metrics, r.Telemetry, treatment)
	if err != nil {
		return nil, err
	}
	if responsesStreamChunked(httpResponse) {
		// Rust #68027: response.completed can precede the HTTP/1.1 terminator.
		// Consume a late [DONE] plus terminator so the socket returns to the pool.
		drainResponsesStreamBody(httpResponse.Body)
	}
	return applyResponsesHeaderMetadata(response, httpResponse.Header), nil
}

const (
	responsesFinalChunkTimeout = 100 * time.Millisecond
	responsesFinalChunkLimit   = int64(len("data: [DONE]\r\n\r\n"))
)

// responsesStreamChunked reports whether HTTP/1.1 framed the response as
// chunked, the only case where a late terminator can remain after completion.
func responsesStreamChunked(response *http.Response) bool {
	if response == nil {
		return false
	}
	for _, encoding := range response.TransferEncoding {
		if strings.EqualFold(strings.TrimSpace(encoding), "chunked") {
			return true
		}
	}
	return false
}

// drainResponsesStreamBody mirrors Rust #68027: after the event channel closes,
// read at most one [DONE] marker's worth of late bytes and stop after 100 ms.
// Bytes already buffered by the SSE parser were consumed from the connection
// earlier, so only newly read body bytes count toward the limit. The caller's
// deferred Close unblocks the read when the timeout wins.
func drainResponsesStreamBody(body io.Reader) {
	if body == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		remaining := responsesFinalChunkLimit
		buffer := make([]byte, int(remaining+1))
		for remaining >= 0 {
			limit := int64(len(buffer))
			if remaining+1 < limit {
				limit = remaining + 1
			}
			read, err := body.Read(buffer[:limit])
			if int64(read) > remaining {
				return
			}
			remaining -= int64(read)
			if err != nil || read == 0 {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(responsesFinalChunkTimeout):
	}
}

// shouldReportFirstWebsocketRetry mirrors Rust #65572's
// `should_report_first_websocket_retry`: a first WebSocket reconnect is only
// announced when the server directed a Retry-After wait of at least ten seconds
// for a typed overload or an HTTP 429.
func shouldReportFirstWebsocketRetry(err error, delay time.Duration) bool {
	if _, ok := codexapi.RetryAfterInfo(err); !ok {
		return false
	}
	if delay < responsesLongRetryWait {
		return false
	}
	if responsesStreamErrorIsServerOverloaded(err) {
		return true
	}
	status := responsesStreamErrorHTTPStatus(err)
	return status != nil && *status == 429
}

// responsesStreamErrorIsServerOverloaded reports Rust's
// `CodexErrorDetails::ServerOverloaded` classification.
func responsesStreamErrorIsServerOverloaded(err error) bool {
	var apiErr *codexapi.APIError
	return errors.As(err, &apiErr) && apiErr.Kind == codexapi.ErrorServerOverloaded
}

func isRetryableResponsesStreamError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrUsageAccountingFailed) {
		// Rust #61580: retrying inference cannot settle an accounting failure.
		return false
	}
	if IsResponseIncompleteError(err) {
		// Rust #53451: a response that hit a limit of its own (for example
		// `max_output_tokens`) is terminal, so the stream must not spend a retry
		// on it.
		return false
	}
	var apiError *codexapi.APIError
	if errors.As(err, &apiError) {
		details := apiError.Details()
		switch details.Kind {
		case codexapi.ErrorRetryable:
			// Rust #65356: a retry-limit carrier that reports the 429 it arrived
			// with is CodexErr::RetryLimit, whose retry policy is server-directed
			// rather than unconditional.
			if details.Status == http.StatusTooManyRequests {
				return retryAdvicePresent(err)
			}
			return true
		case codexapi.ErrorServerOverloaded, codexapi.ErrorPolicyCapacityUnavailable:
			// Rust #49441/#57452: `CodexErr::retry_delay` answers
			// `server_retry_delay()` for both overload kinds, so they retry only
			// while the server supplied retry advice. A headerless failure is
			// terminal at this layer; the request layer still spends its own budget
			// on the 5xx.
			return retryAdvicePresent(err)
		case codexapi.ErrorRateLimitExceeded:
			// Rust #45602: `slow_down` (and `rate_limit_exceeded`) are retryable
			// rate limits, so the stream retries them even without a 5xx status.
			return true
		case codexapi.ErrorContextWindowExceeded, codexapi.ErrorQuotaExceeded,
			// Rust #62329: scoped spend limits never retry, even when the
			// provider supplies Retry-After.
			codexapi.ErrorAPIKeySpendLimitExceeded, codexapi.ErrorProjectSpendLimitExceeded,
			codexapi.ErrorOrganizationSpendLimitExceeded,
			codexapi.ErrorUsageNotIncluded, codexapi.ErrorSessionBudgetExceeded,
			codexapi.ErrorInvalidRequest,
			codexapi.ErrorInvalidPrompt, codexapi.ErrorInvalidAudioInput,
			codexapi.ErrorCyberPolicy, codexapi.ErrorBioPolicy,
			codexapi.ErrorFlexUnavailable, codexapi.ErrorModelNotFound,
			// Rust #60475/#60476/#60479/#60480: workspace access denials,
			// access-program rejections and content-policy refusals are
			// terminal, so the stream spends no retry on them.
			codexapi.ErrorWorkspaceAccessDenied, codexapi.ErrorAccessProgramNotEnabled,
			codexapi.ErrorStrongSessionRequired,
			codexapi.ErrorContentPolicyViolation, codexapi.ErrorInferenceHookDenied:
			return false
		default:
			return details.Status >= http.StatusInternalServerError
		}
	}
	var apiErr *ResponsesAPIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusTooManyRequests {
			// Rust #49441: the 429 the Responses endpoint returns without a
			// recognized usage-limit body is `CodexErr::RetryLimit`, whose
			// `retry_delay` arm is the server advice too; a headerless 429 stays
			// terminal here.
			return retryAdvicePresent(err)
		}
		return apiErr.StatusCode == http.StatusRequestTimeout || apiErr.StatusCode >= 500
	}
	return true
}

// retryAdvicePresent reports whether err carries server retry advice, mirroring
// `CodexErr::server_retry_delay()` being `Some` (Rust #49441): the advice counts
// even after it has elapsed (`RetryAfter::remaining_delay` saturates at zero and
// stays present), so the presence of the deadline - not its size - gates the
// retry.
func retryAdvicePresent(err error) bool {
	_, advised := codexapi.RetryDelayInfo(err)
	return advised
}

func combinedResponsesStreamHandler(handlers ...ResponsesStreamHandler) ResponsesStreamHandler {
	active := make([]ResponsesStreamHandler, 0, len(handlers))
	for _, handler := range handlers {
		if handler != nil {
			active = append(active, handler)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return func(event *ResponsesStreamEvent) {
		for _, handler := range active {
			handler(event)
		}
	}
}

// streamHandlerWithModelRefresh triggers the catalog refresh a models ETag
// hint asks for while still forwarding every event to the caller (Rust #69310).
// A per-model hint is compared against the model slug this step requested.
func (r *ResponsesAgentRunner) streamHandlerWithModelRefresh(handler ResponsesStreamHandler, modelSlug string) ResponsesStreamHandler {
	if r == nil || r.ModelsManager == nil {
		return handler
	}
	return func(event *ResponsesStreamEvent) {
		if event != nil {
			switch event.Kind {
			case ResponsesStreamEventModelsETag:
				go r.ModelsManager.RefreshIfNewETag(CatalogETagHint(event.ModelsETag))
			case ResponsesStreamEventModelETag:
				go r.ModelsManager.RefreshIfNewETag(ModelETagHintFor(modelSlug, event.ModelETag))
			}
		}
		if handler != nil {
			handler(event)
		}
	}
}

func parseResponsesStream(ctx context.Context, reader io.Reader, request *AgentRequest, providerID string, handler ResponsesStreamHandler) (*AgentResponse, error) {
	return parseResponsesStreamWithMetrics(ctx, reader, request, providerID, handler, nil, nil)
}

// parseResponsesStreamWithMetrics mirrors parseResponsesStream and also records
// the per-event codex.sse_event metrics and diagnostic records (Rust's
// SessionTelemetry::log_sse_event with the watcher's per-event duration).
func parseResponsesStreamWithMetrics(ctx context.Context, reader io.Reader, request *AgentRequest, providerID string, handler ResponsesStreamHandler, metrics MetricsSink, telemetrySink SessionTelemetrySink) (*AgentResponse, error) {
	return parseResponsesStreamWithTreatment(ctx, reader, request, providerID, handler, metrics, telemetrySink, safetyBufferingTreatment{})
}

// parseResponsesStreamWithTreatment is `parseResponsesStreamWithMetrics` with the
// response's safety-buffering treatment (Rust threads the same value into
// `process_sse_with_treatment`).
func parseResponsesStreamWithTreatment(ctx context.Context, reader io.Reader, request *AgentRequest, providerID string, handler ResponsesStreamHandler, metrics MetricsSink, telemetrySink SessionTelemetrySink, treatment safetyBufferingTreatment) (*AgentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if reader == nil {
		return nil, errors.New("responses stream body is nil")
	}
	accumulator := newResponsesStreamAccumulator(request)
	accumulator.safetyBufferingTreatment = treatment
	parser := newResponsesSSEParser(reader)
	// Rust's turn loop wraps the streamed events in `receiving_stream`, with one
	// `handle_responses` (the per-event span record_responses names) and one
	// `receiving` span per event.
	tracer := telemetryTracerFor(telemetrySink)
	streamCtx, receivingStreamSpan := tracer.StartSpan(ctx, nil, ReceivingStreamSpanName, nil)
	defer receivingStreamSpan.End()
	// Rust measures the response's time to first token from the streaming
	// consumer's start to the first output item (client.rs `ttft_ms`).
	streamStartedAt := time.Now()
	var ttftMillis *int64
	for {
		if err := streamCtx.Err(); err != nil {
			return nil, err
		}
		eventStartedAt := time.Now()
		eventCtx, handleResponsesSpan := tracer.StartSpan(streamCtx, receivingStreamSpan, HandleResponsesSpanName, handleResponsesSpanAttributes(request))
		receivingCtx, receivingSpan := tracer.StartSpan(eventCtx, handleResponsesSpan, ReceivingSpanName, nil)
		sse, err := parser.Next()
		if err != nil {
			receivingSpan.End()
			if errors.Is(err, io.EOF) {
				handleResponsesSpan.End()
				break
			}
			// Rust's failed branch reports the unknown kind when the event never
			// parsed (including the idle timeout).
			recordSSEEvent(metrics, telemetrySink, receivingCtx, sseEventTelemetry{
				Kind:     sseUnknownKind,
				Duration: time.Since(eventStartedAt),
				Err:      err,
			})
			// Rust's streaming consumer reports the same failure once on the
			// `response.completed` event kind (see_event_completed_failed).
			if telemetrySink != nil {
				telemetrySink.RecordSSEEventCompletedFailed(receivingCtx, err.Error())
			}
			handleResponsesSpan.End()
			return nil, err
		}
		var streamedEvent *ResponsesStreamEvent
		// Rust #61958: the producer marks the settlement as started as soon as
		// it accepts the terminal event, before the consumer can observe the
		// steer. Go reports the same point here.
		if request != nil && request.completionObserved != nil && responsesSSECompletedEvent(sse) {
			request.completionObserved()
		}
		done, err := accumulator.apply(sse, func(event *ResponsesStreamEvent) {
			streamedEvent = event
			if handler != nil {
				handler(event)
			}
		})
		// Rust's log_sse_event routes by event content, so the failure record
		// carries the parsed payload (response.failed) or a fixed parse message
		// (an unparsable response.output_item.done) instead of Go's error text.
		recordKind, recordKindKnown := sseEventRecordKind(sse)
		record := sseEventTelemetry{
			Kind:      recordKind,
			KindKnown: recordKindKnown,
			Success:   err == nil,
			Duration:  time.Since(eventStartedAt),
			Err:       err,
		}
		if message := rustSSEEventFailureMessage(sse, err); message != "" {
			record.Success = false
			record.Message = message
		}
		recordSSEEvent(metrics, telemetrySink, receivingCtx, record)
		recordResponsesSpan(handleResponsesSpan, streamedEvent)
		if streamedEvent != nil && streamedEvent.Kind == ResponsesStreamEventOutputAdded && ttftMillis == nil {
			elapsed := time.Since(streamStartedAt).Milliseconds()
			ttftMillis = &elapsed
		}
		if streamedEvent != nil && streamedEvent.Kind == ResponsesStreamEventCompleted && telemetrySink != nil {
			completedRecord := SSECompletedRecord{
				TTFTMillis:        ttftMillis,
				ServiceTier:       requestServiceTier(request),
				ReasoningEffort:   requestReasoningEffort(request),
				ReasoningRemovals: streamedEvent.ReasoningRemovals,
			}
			if streamedEvent.Usage != nil {
				completedRecord.Usage = *streamedEvent.Usage
				completedRecord.UsageReported = true
			}
			telemetrySink.RecordSSEEventCompleted(ctx, completedRecord)
		}
		receivingSpan.End()
		handleResponsesSpan.End()
		if err != nil {
			return nil, err
		}
		if done {
			return accumulator.agentResponse(request, providerID)
		}
	}
	return nil, errors.New("stream closed before response.completed")
}

type idleTimeoutReader struct {
	reader  io.Reader
	timeout time.Duration
}

func newIdleTimeoutReader(reader io.Reader, timeout time.Duration) io.Reader {
	if reader == nil || timeout <= 0 {
		return reader
	}
	return &idleTimeoutReader{reader: reader, timeout: timeout}
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	type readResult struct {
		n   int
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		n, err := r.reader.Read(p)
		done <- readResult{n: n, err: err}
	}()
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case result := <-done:
		return result.n, result.err
	case <-timer.C:
		return 0, fmt.Errorf("responses stream idle timeout after %s", r.timeout)
	}
}

const (
	responsesRequestIDHeader      = "x-request-id"
	responsesOAIRequestIDHeader   = "x-oai-request-id"
	responsesOpenAIModelHeader    = "openai-model"
	responsesXOpenAIModelHeader   = "x-openai-model"
	responsesCodexTurnStateHeader = "x-codex-turn-state"
	responsesModelsETagHeader     = "x-models-etag"
	responsesModelETagHeader      = "x-model-etag"
	responsesReasoningHeader      = "x-reasoning-included"
)

// emitUsageLimitErrorHeaderEvents mirrors Rust's `map_api_error`: a 429
// usage-limit error keeps the response's rate-limit headers on
// `UsageLimitReachedError.rate_limits`, and the turn loop then refreshes the
// session's snapshot from them (`sess.update_rate_limits`). Go has no error-side
// carrier, so it emits the same header-derived events its success path emits.
func emitUsageLimitErrorHeaderEvents(handler ResponsesStreamHandler, headers http.Header, err error) {
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) {
		return
	}
	switch apiErr.Kind {
	case codexapi.ErrorRateLimit, codexapi.ErrorGatewaySpendLimitExceeded:
	case codexapi.ErrorAPIKeySpendLimitExceeded, codexapi.ErrorProjectSpendLimitExceeded, codexapi.ErrorOrganizationSpendLimitExceeded:
	default:
		return
	}
	snapshot := usageLimitActiveSnapshot(headers)
	if snapshot == nil {
		return
	}
	snapshot.RateLimitReachedType = usageLimitRateLimitReachedType(headers)
	if apiErr.Kind != codexapi.ErrorRateLimit && !snapshot.hasData() && snapshot.RateLimitReachedType == "" {
		return
	}
	emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
		Kind:      ResponsesStreamEventRateLimits,
		RateLimit: snapshot,
		RawType:   string(ResponsesStreamEventRateLimits),
	})
}

func emitResponsesHeaderEvents(handler ResponsesStreamHandler, headers http.Header) {
	emitResponsesStreamEvent(handler, responsesHeadersEvent(headers))
	if headers == nil {
		return
	}
	if model := responseHeaderValue(headers, responsesOpenAIModelHeader, responsesXOpenAIModelHeader); model != "" {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:    ResponsesStreamEventServerModel,
			Model:   model,
			RawType: string(ResponsesStreamEventServerModel),
		})
	}
	for _, snapshot := range parseResponsesRateLimits(headers) {
		rateLimit := snapshot
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:      ResponsesStreamEventRateLimits,
			RateLimit: &rateLimit,
			RawType:   string(ResponsesStreamEventRateLimits),
		})
	}
	if headerExists(headers, responsesReasoningHeader) {
		included := true
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:      ResponsesStreamEventReasoning,
			Reasoning: &included,
			RawType:   string(ResponsesStreamEventReasoning),
		})
	}
	if hint, ok := responsesModelRefreshHint(headers); ok {
		emitResponsesStreamEvent(handler, responsesETagHintEvent(hint))
	}
}

// responsesModelRefreshHint mirrors Rust #69310's `model_refresh_hint`: the
// full catalog hint wins when a server sends both scopes.
func responsesModelRefreshHint(headers http.Header) (ModelsETagHint, bool) {
	if etag := strings.TrimSpace(responseHeaderValue(headers, responsesModelsETagHeader)); etag != "" {
		return CatalogETagHint(etag), true
	}
	if etag := strings.TrimSpace(responseHeaderValue(headers, responsesModelETagHeader)); etag != "" {
		return ModelsETagHint{ModelETag: etag}, true
	}
	return ModelsETagHint{}, false
}

func responsesETagHintEvent(hint ModelsETagHint) *ResponsesStreamEvent {
	if hint.catalogETag() != "" {
		return &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventModelsETag,
			ModelsETag: hint.Catalog,
			RawType:    string(ResponsesStreamEventModelsETag),
		}
	}
	return &ResponsesStreamEvent{
		Kind:      ResponsesStreamEventModelETag,
		ModelETag: hint.ModelETag,
		RawType:   string(ResponsesStreamEventModelETag),
	}
}

func responsesHeadersEvent(headers http.Header) *ResponsesStreamEvent {
	if len(headers) == 0 {
		return nil
	}
	return &ResponsesStreamEvent{
		Kind:      ResponsesStreamEventHeaders,
		RequestID: responseHeaderValue(headers, responsesRequestIDHeader, responsesOAIRequestIDHeader),
		Model:     responseHeaderValue(headers, responsesOpenAIModelHeader, responsesXOpenAIModelHeader),
		TurnState: responseHeaderValue(headers, responsesCodexTurnStateHeader),
		Headers:   cloneResponseHeaders(headers),
		RawType:   string(ResponsesStreamEventHeaders),
	}
}

func (r *ResponsesAgentRunner) rememberTurnStateFromHeaders(request *AgentRequest, headers http.Header) {
	if r == nil || r.turnState == nil {
		return
	}
	turnID := turnStateRequestTurnID(request)
	if turnID == "" {
		return
	}
	turnState := responseHeaderValue(headers, codexapi.ClientCodexTurnStateHeader)
	r.turnState.mu.Lock()
	defer r.turnState.mu.Unlock()
	if r.turnState.turnID != turnID {
		r.turnState.turnID = turnID
		r.turnState.value = ""
	}
	if r.turnState.value == "" && turnState != "" {
		r.turnState.value = turnState
	}
}

func headerExists(headers http.Header, name string) bool {
	if headers == nil {
		return false
	}
	_, ok := headers[http.CanonicalHeaderKey(name)]
	if ok {
		return true
	}
	for key := range headers {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func responseHeaderValue(headers http.Header, names ...string) string {
	for _, name := range names {
		value := strings.TrimSpace(headers.Get(name))
		if value != "" {
			return value
		}
	}
	return ""
}

func cloneResponseHeaders(headers http.Header) map[string]string {
	out := map[string]string{}
	for key, values := range headers {
		name := strings.ToLower(strings.TrimSpace(key))
		value := responseHeaderValues(values)
		if name != "" && value != "" {
			out[name] = value
		}
	}
	return out
}

func responseHeaderValues(values []string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, ", ")
}

type responsesRateLimitEventWindowWire struct {
	UsedPercent *float64 `json:"used_percent"`
	WindowMins  *int64   `json:"window_minutes"`
	ResetAt     *int64   `json:"reset_at"`
}

type responsesRateLimitEventDetailsWire struct {
	Primary   *responsesRateLimitEventWindowWire `json:"primary"`
	Secondary *responsesRateLimitEventWindowWire `json:"secondary"`
}

type responsesRateLimitEventCreditsWire struct {
	HasCredits *bool   `json:"has_credits"`
	Unlimited  *bool   `json:"unlimited"`
	Balance    *string `json:"balance"`
}

type responsesRateLimitEventWire struct {
	Type             *string                             `json:"type"`
	PlanType         *string                             `json:"plan_type"`
	RateLimits       *responsesRateLimitEventDetailsWire `json:"rate_limits"`
	Credits          *responsesRateLimitEventCreditsWire `json:"credits"`
	MeteredLimitName *string                             `json:"metered_limit_name"`
	LimitName        *string                             `json:"limit_name"`
}

// parseResponsesRateLimitEvent mirrors Rust `parse_rate_limit_event`: it
// strictly decodes `codex.rate_limits` payloads and returns nil when a
// required field is missing or has the wrong JSON type.
func parseResponsesRateLimitEvent(data []byte) *ResponsesRateLimitSnapshot {
	var event responsesRateLimitEventWire
	if err := json.Unmarshal(data, &event); err != nil || event.Type == nil || *event.Type != "codex.rate_limits" {
		return nil
	}
	var primary, secondary *ResponsesRateLimitWindow
	if event.RateLimits != nil {
		if event.RateLimits.Primary != nil {
			window, ok := parseResponsesRateLimitEventWindow(event.RateLimits.Primary)
			if !ok {
				return nil
			}
			primary = window
		}
		if event.RateLimits.Secondary != nil {
			window, ok := parseResponsesRateLimitEventWindow(event.RateLimits.Secondary)
			if !ok {
				return nil
			}
			secondary = window
		}
	}
	var credits *ResponsesCreditsSnapshot
	if event.Credits != nil {
		if event.Credits.HasCredits == nil || event.Credits.Unlimited == nil {
			return nil
		}
		credits = &ResponsesCreditsSnapshot{HasCredits: *event.Credits.HasCredits, Unlimited: *event.Credits.Unlimited}
		if event.Credits.Balance != nil {
			balance := *event.Credits.Balance
			credits.Balance = &balance
		}
	}
	limitID := "codex"
	if event.MeteredLimitName != nil {
		limitID = normalizeResponsesLimitID(*event.MeteredLimitName)
	} else if event.LimitName != nil {
		limitID = normalizeResponsesLimitID(*event.LimitName)
	}
	planType := ""
	if event.PlanType != nil {
		planType = normalizeResponsesPlanType(*event.PlanType)
	}
	return &ResponsesRateLimitSnapshot{
		LimitID:    limitID,
		HasLimitID: true,
		Primary:    primary,
		Secondary:  secondary,
		Credits:    credits,
		PlanType:   planType,
	}
}

func parseResponsesRateLimitEventWindow(wire *responsesRateLimitEventWindowWire) (*ResponsesRateLimitWindow, bool) {
	if wire == nil || wire.UsedPercent == nil {
		return nil, false
	}
	used := *wire.UsedPercent
	if math.IsInf(used, 0) || math.IsNaN(used) {
		return nil, false
	}
	var windowMinutes *int64
	if wire.WindowMins != nil {
		value := *wire.WindowMins
		windowMinutes = &value
	}
	var resetAt *int64
	if wire.ResetAt != nil {
		value := *wire.ResetAt
		resetAt = &value
	}
	return &ResponsesRateLimitWindow{UsedPercent: used, WindowDurationMins: windowMinutes, ResetsAt: resetAt}, true
}

func normalizeResponsesPlanType(value string) string {
	switch value {
	case "free", "go", "plus", "pro", "prolite", "promax", "team",
		"self_serve_business_prolite", "self_serve_business_usage_based",
		"business", "ent26", "hc_consumption", "law", "finserv",
		"enterprise_cbp_automation", "enterprise_cbp_usage_based",
		"enterprise", "edu", "edu_plus", "edu_pro", "sci", "sci_plus":
		return value
	default:
		return "unknown"
	}
}

func parseResponsesRateLimits(headers http.Header) []ResponsesRateLimitSnapshot {
	snapshots := []ResponsesRateLimitSnapshot{}
	if snapshot := parseResponsesRateLimit(headers, "codex"); snapshot != nil {
		snapshots = append(snapshots, *snapshot)
	}
	limitIDs := responseRateLimitIDs(headers)
	for _, limitID := range limitIDs {
		if limitID == "codex" {
			continue
		}
		snapshot := parseResponsesRateLimit(headers, limitID)
		if snapshot != nil && snapshot.hasData() {
			snapshots = append(snapshots, *snapshot)
		}
	}
	return snapshots
}

func parseResponsesRateLimit(headers http.Header, limitID string) *ResponsesRateLimitSnapshot {
	normalized := normalizeResponsesLimitID(limitID)
	if normalized == "" {
		normalized = "codex"
	}
	prefix := "x-" + strings.ReplaceAll(normalized, "_", "-")
	limitName := strings.TrimSpace(responseHeaderValue(headers, prefix+"-limit-name"))
	snapshot := &ResponsesRateLimitSnapshot{
		LimitID:    normalized,
		HasLimitID: true,
		LimitName:  limitName,
		Primary:    parseResponsesRateLimitWindow(headers, prefix+"-primary"),
		Secondary:  parseResponsesRateLimitWindow(headers, prefix+"-secondary"),
		Credits:    parseResponsesCredits(headers),
	}
	return snapshot
}

func (s *ResponsesRateLimitSnapshot) hasData() bool {
	return s != nil && (s.Primary != nil || s.Secondary != nil || s.Credits != nil)
}

func parseResponsesRateLimitWindow(headers http.Header, prefix string) *ResponsesRateLimitWindow {
	used, ok := responseHeaderFloat(headers, prefix+"-used-percent")
	if !ok {
		return nil
	}
	windowDuration := responseHeaderInt64Pointer(headers, prefix+"-window-minutes")
	resetsAt := responseHeaderInt64Pointer(headers, prefix+"-reset-at")
	hasData := used != 0 || (windowDuration != nil && *windowDuration != 0) || resetsAt != nil
	if !hasData {
		return nil
	}
	return &ResponsesRateLimitWindow{
		UsedPercent:        used,
		WindowDurationMins: windowDuration,
		ResetsAt:           resetsAt,
	}
}

func parseResponsesCredits(headers http.Header) *ResponsesCreditsSnapshot {
	hasCredits, ok := responseHeaderBool(headers, "x-codex-credits-has-credits")
	if !ok {
		return nil
	}
	unlimited, ok := responseHeaderBool(headers, "x-codex-credits-unlimited")
	if !ok {
		return nil
	}
	var balance *string
	if value := responseHeaderValue(headers, "x-codex-credits-balance"); value != "" {
		balance = &value
	}
	return &ResponsesCreditsSnapshot{
		HasCredits: hasCredits,
		Unlimited:  unlimited,
		Balance:    balance,
	}
}

func responseRateLimitIDs(headers http.Header) []string {
	seen := map[string]bool{}
	for key := range headers {
		name := strings.ToLower(strings.TrimSpace(key))
		if !strings.HasSuffix(name, "-primary-used-percent") || !strings.HasPrefix(name, "x-") {
			continue
		}
		limitName := strings.TrimPrefix(strings.TrimSuffix(name, "-primary-used-percent"), "x-")
		limitID := normalizeResponsesLimitID(limitName)
		if limitID != "" {
			seen[limitID] = true
		}
	}
	out := make([]string, 0, len(seen))
	for limitID := range seen {
		out = append(out, limitID)
	}
	sort.Strings(out)
	return out
}

func normalizeResponsesLimitID(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
}

func responseHeaderFloat(headers http.Header, name string) (float64, bool) {
	raw := responseHeaderValue(headers, name)
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return 0, false
	}
	return value, true
}

func responseHeaderInt64Pointer(headers http.Header, name string) *int64 {
	raw := responseHeaderValue(headers, name)
	if raw == "" {
		return nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &value
}

func responseHeaderBool(headers http.Header, name string) (bool, bool) {
	raw := responseHeaderValue(headers, name)
	switch {
	case strings.EqualFold(raw, "true") || raw == "1":
		return true, true
	case strings.EqualFold(raw, "false") || raw == "0":
		return false, true
	default:
		return false, false
	}
}

// maxSSEEventBytes bounds a single SSE event. Providers send the whole item in
// response.output_item.done, so a large tool result arrives as one data line;
// this is a safety net against unbounded buffering, not a protocol rule.
const maxSSEEventBytes = 128 << 20

var errSSEEventTooLarge = errors.New("responses: SSE event exceeds size limit")

func newResponsesSSEParser(reader io.Reader) *responsesSSEParser {
	return &responsesSSEParser{
		reader:        bufio.NewReaderSize(reader, 64*1024),
		maxEventBytes: maxSSEEventBytes,
	}
}

// responsesSSEParser decodes the text/event-stream framing. It reads lines
// through a bufio.Reader instead of bufio.Scanner so a single large event does
// not hit the scanner token limit: a 32 MiB item in one "data:" line is a
// normal provider response, not an error.
type responsesSSEParser struct {
	reader        *bufio.Reader
	line          []byte
	event         string
	data          bytes.Buffer
	maxEventBytes int
}

func (p *responsesSSEParser) Next() (*responsesSSEEvent, error) {
	for {
		blank, err := p.nextLine()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return nil, err
			}
			if event := p.flush(); event != nil {
				return event, nil
			}
			return nil, io.EOF
		}
		if blank {
			if event := p.flush(); event != nil {
				return event, nil
			}
		}
	}
}

// nextLine reads one SSE line. "data" values are appended straight into the
// event buffer instead of being reassembled as a line first: a provider can
// send the whole output item in one multi-megabyte data line, and buffering it
// twice would double both the allocation and the resident heap for that frame.
// The return value reports a blank line, which terminates the pending event.
func (p *responsesSSEParser) nextLine() (bool, error) {
	p.line = p.line[:0]
	first := true
	inData := false
	inEvent := false
	for {
		fragment, err := p.reader.ReadSlice('\n')
		last := !errors.Is(err, bufio.ErrBufferFull)
		body := fragment
		if last {
			body = bytes.TrimSuffix(body, []byte{'\n'})
			body = bytes.TrimSuffix(body, []byte{'\r'})
		}
		switch {
		case first && last && len(body) == 0:
			return true, err
		case first:
			first = false
			field, value := splitSSEField(body)
			switch string(field) {
			case "data":
				inData = true
				if p.data.Len() > 0 {
					p.data.WriteByte('\n')
				}
				_, _ = p.data.Write(value)
				if limitErr := p.dataLimitError(); limitErr != nil {
					return false, limitErr
				}
			case "event":
				inEvent = true
				p.line = append(p.line, value...)
			default:
				// Comments and unsupported fields are ignored; their value is
				// not needed, so a long line is never buffered.
			}
		case inData:
			_, _ = p.data.Write(body)
			if limitErr := p.dataLimitError(); limitErr != nil {
				return false, limitErr
			}
		case inEvent:
			p.line = append(p.line, body...)
		}
		if last {
			if inEvent {
				p.event = string(p.line)
			}
			if cap(p.line) > 1<<20 {
				// A pathological event name must not stay resident.
				p.line = nil
			}
			return false, err
		}
	}
}

// splitSSEField splits "field: value" into its parts. A line with no colon is
// a field with an empty value, which is how SSE treats it.
func splitSSEField(line []byte) ([]byte, []byte) {
	index := bytes.IndexByte(line, ':')
	if index < 0 {
		return line, nil
	}
	field := line[:index]
	value := line[index+1:]
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	return field, value
}

func (p *responsesSSEParser) dataLimitError() error {
	limit := p.maxEventBytes
	if limit > 0 && p.data.Len() > limit {
		return fmt.Errorf("%w: %d bytes > %d", errSSEEventTooLarge, p.data.Len(), limit)
	}
	return nil
}

func (p *responsesSSEParser) flush() *responsesSSEEvent {
	if p.event == "" && p.data.Len() == 0 {
		return nil
	}
	// Hand the buffer to the event rather than copying it: the next frame
	// writes into a fresh buffer, so the payload is copied once, not twice.
	event := &responsesSSEEvent{
		Event: p.event,
		Data:  p.data.Bytes(),
	}
	p.event = ""
	p.data = bytes.Buffer{}
	return event
}

func (a *responsesStreamAccumulator) apply(sse *responsesSSEEvent, handler ResponsesStreamHandler) (bool, error) {
	if sse == nil {
		return false, nil
	}
	rawType := strings.TrimSpace(sse.Event)
	if rawType == "" && len(bytes.TrimSpace(sse.Data)) > 0 {
		rawType = streamEventType(sse.Data)
	}
	if rawType == "" || rawType == "[DONE]" {
		return false, nil
	}
	if len(bytes.TrimSpace(sse.Data)) == 0 {
		if rawType == string(ResponsesStreamEventCreated) {
			emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
				Kind:            ResponsesStreamEventCreated,
				RoutingAffinity: a.routingAffinity,
				RawType:         rawType,
			})
		}
		return false, nil
	}
	a.emitServerModelMetadata(sse.Data, handler)
	if rawType == "codex.rate_limits" {
		if snapshot := parseResponsesRateLimitEvent(sse.Data); snapshot != nil {
			a.rateLimits = append(a.rateLimits, *snapshot)
			emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
				Kind:      ResponsesStreamEventRateLimits,
				RateLimit: snapshot,
				RawType:   rawType,
			})
		}
		return false, nil
	}
	if rawType == "codex.response.metadata" {
		if hint, ok := modelsETagHintFromCodexResponseMetadata(sse.Data); ok {
			emitResponsesStreamEvent(handler, responsesETagHintEvent(hint))
		}
	}
	if rawType == "response.metadata" {
		a.emitMetadataEvents(sse.Data, handler)
	}
	// Rust calls `safety_buffering_for_event` for every event: a payload can carry
	// its own top-level `safety_buffering` field on any event kind, not only on a
	// metadata event.
	if buffering := safetyBufferingFromStreamMetadata(sse.Data, a.safetyBufferingTreatment); buffering != nil {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:            ResponsesStreamEventSafetyBuffer,
			SafetyBuffering: buffering,
			RawType:         string(ResponsesStreamEventSafetyBuffer),
		})
	}
	switch rawType {
	case "error":
		// Rust #47967/#62356: recognized error events end the turn as soon as
		// they arrive instead of waiting for more output or a completion event.
		if apiErr := streamErrorEvent(sse.Data); apiErr != nil {
			return false, apiErr
		}
	case string(ResponsesStreamEventTimingMetrics):
		metrics := responsesTimingMetricsFromEventData(sse.Data)
		if len(metrics) > 0 {
			a.timingMetrics = cloneMapAny(metrics)
			emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
				Kind:          ResponsesStreamEventTimingMetrics,
				TimingMetrics: cloneMapAny(metrics),
				RawType:       rawType,
			})
		}
	case "response.created":
		responseID := responseIDFromEventData(sse.Data)
		a.responseID = firstNonEmptyResponseValue(a.responseID, responseID)
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:            ResponsesStreamEventCreated,
			ResponseID:      a.responseID,
			RoutingAffinity: a.routingAffinity,
			RawType:         rawType,
		})
	case "response.output_item.added":
		item, rawItem, err := agentItemAndRawFromStreamEventData(sse.Data, len(a.items), true)
		if err != nil {
			return false, err
		}
		a.applyToolInputDeltas(item)
		if item != nil && item.EncryptedFunctionArgs != nil {
			a.recordAgentItem(item)
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventOutputAdded,
			ResponseID: a.responseID,
			Item:       item,
			RawItem:    rawItem,
			ItemID:     agentItemID(item),
			CallID:     agentItemCallID(item),
			RawType:    rawType,
		})
	case "response.output_item.done":
		item, rawItem, err := agentItemAndRawFromStreamEventData(sse.Data, len(a.items), false)
		if err != nil {
			return false, err
		}
		a.applyToolInputDeltas(item)
		a.releaseToolInputDeltas(item)
		if item != nil {
			a.recordAgentItem(item)
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventOutputDone,
			ResponseID: a.responseID,
			Item:       item,
			RawItem:    rawItem,
			ItemID:     agentItemID(item),
			CallID:     agentItemCallID(item),
			RawType:    rawType,
		})
	case "response.output_text.delta":
		delta, itemID := outputTextDeltaFields(sse.Data)
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventOutputText,
			ResponseID: a.responseID,
			Delta:      delta,
			ItemID:     itemID,
			RawType:    rawType,
		})
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		delta, itemID, callID := a.appendToolInputDelta(rawType, sse.Data)
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventToolInputDelta,
			ResponseID: a.responseID,
			Delta:      delta,
			ItemID:     itemID,
			CallID:     callID,
			RawType:    rawType,
		})
	case "response.plan.delta", "response.plan_text.delta":
		plan := planDeltaFromStreamEventData(sse.Data)
		if plan == nil {
			return false, nil
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:       ResponsesStreamEventPlanDelta,
			ResponseID: a.responseID,
			Delta:      plan.Delta,
			ItemID:     plan.ItemID,
			PlanDelta:  plan,
			RawType:    rawType,
		})
	case "response.reasoning_summary_text.delta":
		reasoning := reasoningSummaryDeltaFromStreamEventData(sse.Data)
		if reasoning == nil {
			return false, nil
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:           ResponsesStreamEventReasoningSummaryTextDelta,
			ResponseID:     a.responseID,
			Delta:          reasoning.Delta,
			ItemID:         reasoning.ItemID,
			ReasoningDelta: reasoning,
			RawType:        rawType,
		})
	case "response.reasoning_text.delta":
		reasoning := reasoningTextDeltaFromStreamEventData(sse.Data)
		if reasoning == nil {
			return false, nil
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:           ResponsesStreamEventReasoningTextDelta,
			ResponseID:     a.responseID,
			Delta:          reasoning.Delta,
			ItemID:         reasoning.ItemID,
			ReasoningDelta: reasoning,
			RawType:        rawType,
		})
	case "response.reasoning_summary_part.added":
		part := reasoningPartFromStreamEventData(sse.Data)
		if part == nil {
			return false, nil
		}
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:          ResponsesStreamEventReasoningSummaryPartAdded,
			ResponseID:    a.responseID,
			ItemID:        part.ItemID,
			ReasoningPart: part,
			RawType:       rawType,
		})
	case "response.completed", "response.incomplete":
		// Rust #48508: an interrupted incomplete response is completion with
		// `end_turn: false`, preserving items and token usage so the turn can
		// continue; every other incomplete reason stays an error.
		interrupted := rawType == "response.incomplete"
		if interrupted && responseIncompleteReason(sse.Data) != "interrupted" {
			return false, responseIncompleteError(sse.Data)
		}
		items, err := completedAgentItemsFromStreamEventData(sse.Data, len(a.items))
		if err != nil {
			return false, err
		}
		for i := range items {
			a.applyToolInputDeltas(&items[i])
			a.releaseToolInputDeltas(&items[i])
			a.recordAgentItem(&items[i])
		}
		usage, hasUsage := usageFromStreamEventData(sse.Data)
		usageMetadata, hasUsageMetadata := usageMetadataFromStreamEventData(sse.Data)
		reasoningRemovals := reasoningRemovalsFromStreamEventData(sse.Data)
		a.responseID = firstNonEmptyResponseValue(a.responseID, responseIDFromEventData(sse.Data))
		if hasUsage {
			a.usage = usage
			a.hasUsage = true
		}
		endTurn := endTurnFromStreamEventData(sse.Data)
		if interrupted {
			endTurn = responsesBoolPointer(false)
		}
		event := &ResponsesStreamEvent{
			Kind:              ResponsesStreamEventCompleted,
			ResponseID:        a.responseID,
			RawType:           rawType,
			EndTurn:           endTurn,
			ReasoningRemovals: reasoningRemovals,
		}
		if hasUsage {
			usageCopy := usage
			event.Usage = &usageCopy
		}
		if hasUsageMetadata {
			event.UsageMetadata = usageMetadata
		}
		emitResponsesStreamEvent(handler, event)
		return true, nil
	case "response.failed":
		return false, responseFailedError(sse.Data)
	}
	return false, nil
}

// contentFilterStreamError is the typed content-filter block Rust models as
// `CodexErrorDetails::ContentFilter` (Rust #49119, upstream 8bd5a136ff). It
// keeps the stream retry budget and the public copy Rust renders for that
// detail; the response stream maps `reason: content_filter` onto it so the
// retry loop can append recovery guidance.
type contentFilterStreamError struct{}

func (contentFilterStreamError) Error() string {
	return "stream disconnected before completion: Incomplete response returned, reason: content_filter"
}

// isContentFilterStreamError reports whether err is the content-filter block.
func isContentFilterStreamError(err error) bool {
	var contentFilter contentFilterStreamError
	return errors.As(err, &contentFilter)
}

// ResponseIncompleteError is the typed incomplete response Rust models as
// `ApiError::ResponseIncomplete` / `CodexErrorDetails::ResponseIncomplete`
// (#53451). It preserves the server-provided reason, stops stream processing
// immediately, and is terminal: it neither spends the stream retry budget nor
// lets compaction fall back to the selected model. Only the content-filter
// reason keeps its own retryable type (Rust #49119).
//
// Rust #53670 (`protocol/src/error.rs::ResponseIncompleteError`, filled in
// `codex-api/src/sse/responses.rs::process_responses_event`) also carries the
// response id and the usage the server reported on the terminal event, so a
// caller can account for a response that stopped before the model finished.
// Both are read off the event's `response` object, and a usage that is missing
// or malformed is ignored instead of estimated.
type ResponseIncompleteError struct {
	Reason string
	// ResponseID is the id of the response that stopped early, empty when the
	// terminal event carried none (Rust's `response_id: Option<String>`).
	ResponseID string
	// Usage is the usage the server reported on the terminal event, nil when it
	// was absent, null or malformed (Rust's `token_usage: Option<TokenUsage>`).
	Usage *AgentUsage
}

func (e ResponseIncompleteError) Error() string {
	return "Incomplete response returned, reason: " + e.Reason
}

// IsResponseIncompleteError reports whether err is an incomplete response
// (Rust's `CodexErrorDetails::ResponseIncomplete`), the terminal class
// compaction must not retry with another model (Rust
// `compact_model_fallback::should_retry_with_current_model`).
func IsResponseIncompleteError(err error) bool {
	var incomplete ResponseIncompleteError
	return errors.As(err, &incomplete)
}

func responseIncompleteError(data []byte) error {
	if reason := responseIncompleteReason(data); reason == "content_filter" {
		return contentFilterStreamError{}
	} else {
		return ResponseIncompleteError{
			Reason:     reason,
			ResponseID: responseIDFromEventData(data),
			Usage:      responseIncompleteUsage(data),
		}
	}
}

// responseIncompleteUsage mirrors Rust #53670's
// `serde_json::from_value::<ResponseCompletedUsage>(usage.clone()).ok()`: the
// usage reported on a terminal incomplete event is kept only when the event
// carries a `response.usage` object that decodes like the completed response's
// usage. Missing, null, malformed or wrongly typed usage yields nil - Rust
// ignores it rather than estimating one from the partial response.
func responseIncompleteUsage(data []byte) *AgentUsage {
	var payload struct {
		Response struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	return responseCompletedUsageFromJSON(payload.Response.Usage)
}

// responseCompletedUsageFromJSON decodes a `response.usage` object the way
// Rust's `ResponseCompletedUsage` derive does: `input_tokens`, `output_tokens`
// and `total_tokens` are required integers; the two details objects are
// optional (a JSON null is absent, like Rust's `Option`), but when present
// they must satisfy their own derive; `codex_rollout_budget_units` is an
// optional JSON number. A missing required member, a member of the wrong JSON
// type or a non-object all fail the decode, so the caller keeps nil. Reported
// values are copied verbatim - no member is estimated or defaulted.
func responseCompletedUsageFromJSON(raw json.RawMessage) *AgentUsage {
	object, present, ok := jsonOptionalObject(raw)
	if !ok || !present {
		return nil
	}
	inputTokens, ok := jsonRequiredInt(object["input_tokens"])
	if !ok {
		return nil
	}
	outputTokens, ok := jsonRequiredInt(object["output_tokens"])
	if !ok {
		return nil
	}
	totalTokens, ok := jsonRequiredInt(object["total_tokens"])
	if !ok {
		return nil
	}
	usage := &AgentUsage{
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		TotalTokens:  totalTokens,
	}
	if details, present, ok := jsonOptionalObject(object["input_tokens_details"]); !ok {
		return nil
	} else if present {
		// Rust `ResponseCompletedInputTokensDetails`: `cached_tokens` is
		// required and `cache_write_tokens` defaults to zero.
		cachedTokens, ok := jsonRequiredInt(details["cached_tokens"])
		if !ok {
			return nil
		}
		usage.CachedInputTokens = cachedTokens
		if cacheWriteTokens, present, ok := jsonOptionalInt(details["cache_write_tokens"]); !ok {
			return nil
		} else if present {
			usage.CacheWriteInputTokens = cacheWriteTokens
		}
	}
	if details, present, ok := jsonOptionalObject(object["output_tokens_details"]); !ok {
		return nil
	} else if present {
		reasoningTokens, ok := jsonRequiredInt(details["reasoning_tokens"])
		if !ok {
			return nil
		}
		usage.ReasoningOutputTokens = reasoningTokens
	}
	if units, present, ok := jsonOptionalNumber(object["codex_rollout_budget_units"]); !ok {
		return nil
	} else if present {
		usage.CodexRolloutBudgetUnits = units
	}
	return usage
}

// jsonOptionalObject decodes an optional JSON object member: an absent or null
// member reports not present (Rust's `Option`), a member that is not an object
// fails the decode.
func jsonOptionalObject(raw json.RawMessage) (map[string]json.RawMessage, bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullLiteral) {
		return nil, false, true
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return nil, false, false
	}
	return object, true, true
}

// jsonRequiredInt decodes a required JSON integer member, failing on a missing,
// null, non-integral or non-numeric member the way Rust's `i64` derive does.
func jsonRequiredInt(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if !jsonNumberLiteral(trimmed) {
		return 0, false
	}
	var value int64
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return 0, false
	}
	return value, true
}

// jsonOptionalInt decodes an optional JSON integer member whose Rust field
// carries `#[serde(default)]`: an absent member reports not present, while a
// present member must still be an integer (Rust rejects a JSON null for it).
func jsonOptionalInt(raw json.RawMessage) (int64, bool, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, false, true
	}
	value, ok := jsonRequiredInt(raw)
	if !ok {
		return 0, false, false
	}
	return value, true, true
}

// jsonOptionalNumber decodes an optional JSON number member as Rust's
// `Option<serde_json::Number>`: an absent or null member reports not present,
// anything that is not a JSON number fails.
func jsonOptionalNumber(raw json.RawMessage) (json.Number, bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullLiteral) {
		return "", false, true
	}
	if !jsonNumberLiteral(trimmed) {
		return "", false, false
	}
	var number json.Number
	if err := json.Unmarshal(trimmed, &number); err != nil {
		return "", false, false
	}
	return number, true, true
}

// jsonNullLiteral is the JSON null a decoded member can hold.
var jsonNullLiteral = []byte("null")

// jsonNumberLiteral reports whether raw opens a JSON number literal. Go's
// decoder accepts a quoted number for a `json.Number` target where Rust's
// `serde_json` rejects it, and decodes a JSON null into an integer target
// without an error, so the literal is checked before every numeric decode.
func jsonNumberLiteral(trimmed []byte) bool {
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullLiteral) {
		return false
	}
	if trimmed[0] == '-' {
		return true
	}
	return trimmed[0] >= '0' && trimmed[0] <= '9'
}

// responseIncompleteReason reports the response's incomplete reason, defaulting
// to `unknown` exactly like Rust's `process_responses_event`.
func responseIncompleteReason(data []byte) string {
	reason := "unknown"
	var payload struct {
		Response struct {
			IncompleteDetails struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &payload) == nil {
		if value := strings.TrimSpace(payload.Response.IncompleteDetails.Reason); value != "" {
			reason = value
		}
	}
	return reason
}

// contentFilterGuidanceInputItem resolves the content-filter recovery guidance
// for the request's model and renders it as the developer message Rust records
// after each block (Rust #49119). The catalog override follows
// context.ResolveContentFilterGuidance; the content_item_kinds annotation obeys
// the same feature gate as every other request item.
func (r *ResponsesAgentRunner) contentFilterGuidanceInputItem(request *AgentRequest) any {
	var catalog *string
	if request != nil {
		if info := r.modelInfoForRequest(request.Model); info.ModelMessages != nil {
			catalog = info.ModelMessages.ContentFilterGuidance
		}
	}
	rendered := contextfrag.Render(contextfrag.NewContentFilterGuidance(contextfrag.ResolveContentFilterGuidance(catalog)))
	if rendered == nil {
		return nil
	}
	item := map[string]any{
		"type": "message",
		"role": rendered.Role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
	if kind := strings.TrimSpace(rendered.ContentKind); kind != "" {
		item[internalChatMessageMetadataPassthroughField] = map[string]any{
			"content_item_kinds": []string{kind},
		}
	}
	gated := r.gateContentItemKinds([]any{item})
	if len(gated) != 1 {
		return nil
	}
	return gated[0]
}

func responsesBoolPointer(value bool) *bool { return &value }

func (a *responsesStreamAccumulator) recordAgentItem(item *AgentItem) {
	if a == nil || item == nil {
		return
	}
	key := agentItemRecordKey(item)
	if key != "" {
		for i := range a.items {
			if agentItemRecordKey(&a.items[i]) == key {
				a.items[i] = mergeStreamAgentItem(a.items[i], *item)
				a.rebuildMessages()
				return
			}
		}
	}
	if item.Type == "agent_message" && strings.TrimSpace(item.Text) != "" {
		for i := range a.items {
			if a.items[i].Type != "agent_message" || strings.TrimSpace(a.items[i].Text) != strings.TrimSpace(item.Text) {
				continue
			}
			existingKey := agentItemRecordKey(&a.items[i])
			if isGeneratedAgentMessageID(existingKey) || isGeneratedAgentMessageID(key) || key == "" || existingKey == "" {
				merged := mergeStreamAgentItem(a.items[i], *item)
				if isGeneratedAgentMessageID(existingKey) && key != "" && !isGeneratedAgentMessageID(key) {
					merged.ID = item.ID
				}
				a.items[i] = merged
				a.rebuildMessages()
				return
			}
		}
	}
	a.items = append(a.items, *item)
	if item.Type == "agent_message" && strings.TrimSpace(item.Text) != "" {
		a.messages = append(a.messages, item.Text)
	}
}

func (a *responsesStreamAccumulator) rebuildMessages() {
	if a == nil {
		return
	}
	a.messages = a.messages[:0]
	for i := range a.items {
		if a.items[i].Type == "agent_message" && strings.TrimSpace(a.items[i].Text) != "" {
			a.messages = append(a.messages, a.items[i].Text)
		}
	}
}

func agentItemRecordKey(item *AgentItem) string {
	if item == nil {
		return ""
	}
	if isToolAgentItemType(item.Type) && strings.TrimSpace(item.CallID) != "" {
		return "call:" + strings.TrimSpace(item.CallID)
	}
	return firstNonEmptyResponseValue(item.ID, item.CallID)
}

func isToolAgentItemType(itemType string) bool {
	switch itemType {
	case "function_call", "custom_tool_call", "tool_search_call", "web_search_call":
		return true
	default:
		return false
	}
}

func mergeStreamAgentItem(existing AgentItem, incoming AgentItem) AgentItem {
	merged := incoming
	if existing.ID != "" {
		merged.ID = existing.ID
	}
	if firstNonEmptyResponseValue(stringValueFromAgentItemMap(incoming.Data, "encrypted_content", "encryptedContent"), "") == "" {
		if existingEncrypted := agentItemEncryptedContent(existing.Data); existingEncrypted != nil {
			if merged.Data == nil {
				merged.Data = map[string]any{}
			}
			merged.Data["encrypted_content"] = *existingEncrypted
			merged.Data["encryptedContent"] = *existingEncrypted
		}
	}
	if merged.Type != "" && existing.Type != "" && strings.EqualFold(strings.TrimSpace(incoming.Type), "message") && strings.EqualFold(strings.TrimSpace(existing.Type), "compaction") {
		merged.Type = existing.Type
	}
	if merged.CallID == "" {
		merged.CallID = existing.CallID
	}
	if existing.Namespace != "" && merged.Namespace == "" {
		merged.Namespace = existing.Namespace
		merged.Name = existing.Name
	}
	if merged.Name == "" {
		merged.Name = existing.Name
	}
	if merged.Arguments == "" {
		merged.Arguments = existing.Arguments
	}
	if merged.EncryptedFunctionArgs == nil {
		merged.EncryptedFunctionArgs = cloneAgentStringSlicePtr(existing.EncryptedFunctionArgs)
	}
	if merged.Input == "" {
		merged.Input = existing.Input
	}
	if merged.Text == "" {
		merged.Text = existing.Text
	}
	if merged.Status == "" {
		merged.Status = existing.Status
	}
	if merged.Execution == "" {
		merged.Execution = existing.Execution
	}
	if len(merged.Search) == 0 && len(existing.Search) > 0 {
		merged.Search = cloneResponseSearch(existing.Search)
	}
	if len(merged.Data) == 0 && len(existing.Data) > 0 {
		merged.Data = cloneMapAny(existing.Data)
	}
	return merged
}

func isGeneratedAgentMessageID(value string) bool {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "agent-message-") {
		return false
	}
	suffix := strings.TrimPrefix(value, "agent-message-")
	if suffix == "" {
		return false
	}
	for _, ch := range suffix {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func (a *responsesStreamAccumulator) appendToolInputDelta(rawType string, data []byte) (string, string, string) {
	delta := jsonStringField(data, "delta")
	itemID := firstNonEmptyResponseValue(jsonStringField(data, "item_id"), jsonStringField(data, "itemId"))
	callID := firstNonEmptyResponseValue(jsonStringField(data, "call_id"), jsonStringField(data, "callId"))
	if a == nil || delta == "" {
		return delta, itemID, callID
	}
	keys := uniqueNonEmptyResponseValues(itemID, callID)
	if len(keys) == 0 {
		return delta, itemID, callID
	}
	switch rawType {
	case "response.function_call_arguments.delta":
		if a.functionCallArgDeltas == nil {
			a.functionCallArgDeltas = map[string]string{}
		}
		for _, key := range keys {
			a.functionCallArgDeltas[key] += delta
		}
	case "response.custom_tool_call_input.delta":
		if a.customToolInputDeltas == nil {
			a.customToolInputDeltas = map[string]string{}
		}
		for _, key := range keys {
			a.customToolInputDeltas[key] += delta
		}
	}
	return delta, itemID, callID
}

func (a *responsesStreamAccumulator) applyToolInputDeltas(item *AgentItem) {
	if a == nil || item == nil {
		return
	}
	a.restoreDeclaredCustomToolCall(item)
	switch item.Type {
	case "function_call":
		if accumulated := accumulatedToolInputDelta(a.functionCallArgDeltas, item.ID, item.CallID); accumulated != "" {
			item.Arguments = accumulated
		} else if item.Name == "apply_patch" {
			item.Arguments = firstNonEmptyResponseValue(
				accumulatedToolInputDelta(a.customToolInputDeltas, item.ID, item.CallID),
				soleAccumulatedToolInputDelta(a.customToolInputDeltas),
				soleAccumulatedToolInputDelta(a.functionCallArgDeltas),
			)
		}
	case "custom_tool_call":
		if accumulated := accumulatedToolInputDelta(a.customToolInputDeltas, item.ID, item.CallID); accumulated != "" {
			item.Input = accumulated
		} else if item.Name == "apply_patch" || a.isDeclaredCustomTool(item) {
			item.Input = firstNonEmptyResponseValue(
				item.Input,
				accumulatedToolInputDelta(a.functionCallArgDeltas, item.ID, item.CallID),
				soleAccumulatedToolInputDelta(a.customToolInputDeltas),
				soleAccumulatedToolInputDelta(a.functionCallArgDeltas),
			)
		}
	}
}

// releaseToolInputDeltas drops the accumulated argument buffers once the item
// they belong to is complete. The completed item already carries the applied
// payload; keeping the delta copies would hold every tool argument alive until
// the response finishes (Rust #57563 releases completed-item payloads as soon
// as they are delivered).
func (a *responsesStreamAccumulator) releaseToolInputDeltas(item *AgentItem) {
	if a == nil || item == nil {
		return
	}
	for _, key := range uniqueNonEmptyResponseValues(item.ID, item.CallID) {
		delete(a.functionCallArgDeltas, key)
		delete(a.customToolInputDeltas, key)
	}
}

func (a *responsesStreamAccumulator) restoreDeclaredCustomToolCall(item *AgentItem) {
	if item == nil || item.Type != "function_call" || !a.isDeclaredCustomTool(item) {
		return
	}
	item.Type = "custom_tool_call"
	item.Input = firstNonEmptyResponseValue(
		accumulatedToolInputDelta(a.customToolInputDeltas, item.ID, item.CallID),
		item.Input,
		item.Arguments,
		accumulatedToolInputDelta(a.functionCallArgDeltas, item.ID, item.CallID),
		soleAccumulatedToolInputDelta(a.customToolInputDeltas),
		soleAccumulatedToolInputDelta(a.functionCallArgDeltas),
	)
	item.Arguments = ""
}

func (a *responsesStreamAccumulator) isDeclaredCustomTool(item *AgentItem) bool {
	if a == nil || item == nil || len(a.declaredCustomTools) == 0 {
		return false
	}
	_, ok := a.declaredCustomTools[responseToolDeclarationKey(item.Namespace, item.Name)]
	return ok
}

func declaredCustomResponseTools(request *AgentRequest) map[string]struct{} {
	if request == nil {
		return nil
	}
	declared := map[string]struct{}{}
	collectCustomResponseTools(declared, request.Tools)
	for _, input := range request.InputItems {
		item, ok := responseToolDefinitionMap(input)
		if !ok || !strings.EqualFold(strings.TrimSpace(responseToolString(item["type"])), "additional_tools") {
			continue
		}
		collectCustomResponseTools(declared, responseToolDefinitionSlice(item["tools"]))
	}
	if len(declared) == 0 {
		return nil
	}
	return declared
}

func collectCustomResponseTools(declared map[string]struct{}, tools []any) {
	for _, value := range tools {
		item, ok := responseToolDefinitionMap(value)
		if !ok || !strings.EqualFold(strings.TrimSpace(responseToolString(item["type"])), "custom") {
			continue
		}
		key := responseToolDeclarationKey(responseToolString(item["namespace"]), responseToolString(item["name"]))
		if key != "" {
			declared[key] = struct{}{}
		}
	}
}

func responseToolDefinitionMap(value any) (map[string]any, bool) {
	if item, ok := value.(map[string]any); ok {
		return item, true
	}
	normalized, ok := normalizeResponsesInputValue(value)
	if !ok {
		return nil, false
	}
	item, ok := normalized.(map[string]any)
	return item, ok
}

func responseToolDefinitionSlice(value any) []any {
	if tools, ok := value.([]any); ok {
		return tools
	}
	normalized, ok := normalizeResponsesInputValue(value)
	if !ok {
		return nil
	}
	tools, _ := normalized.([]any)
	return tools
}

func responseToolDeclarationKey(namespace string, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return strings.TrimSpace(namespace) + "\x00" + name
}

func soleAccumulatedToolInputDelta(values map[string]string) string {
	unique := ""
	for _, value := range values {
		if value == "" || value == unique {
			continue
		}
		if unique != "" {
			return ""
		}
		unique = value
	}
	return unique
}

func accumulatedToolInputDelta(values map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := values[key]; value != "" {
			return value
		}
	}
	return ""
}

func (a *responsesStreamAccumulator) emitMetadataEvents(data []byte, handler ResponsesStreamHandler) {
	if reroute := modelRerouteFromStreamMetadata(data); reroute != nil {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:    ResponsesStreamEventModelReroute,
			Reroute: reroute,
			RawType: string(ResponsesStreamEventModelReroute),
		})
	}
	if verification := modelVerificationFromStreamMetadata(data); verification != nil {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:         ResponsesStreamEventModelVerify,
			Verification: verification,
			RawType:      string(ResponsesStreamEventModelVerify),
		})
	}
	if metadata, ok := turnModerationMetadataFromStreamMetadata(data); ok {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:               ResponsesStreamEventModeration,
			ModerationMetadata: metadata,
			RawType:            string(ResponsesStreamEventModeration),
		})
	}
	if assessment := guardianAssessmentFromStreamMetadata(data); assessment != nil {
		emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
			Kind:               ResponsesStreamEventGuardianAssessment,
			GuardianAssessment: assessment,
			RawType:            string(ResponsesStreamEventGuardianAssessment),
		})
	}
}

func (a *responsesStreamAccumulator) emitServerModelMetadata(data []byte, handler ResponsesStreamHandler) {
	model := serverModelFromStreamEventData(data)
	if model == "" || model == a.serverModel {
		return
	}
	a.serverModel = model
	emitResponsesStreamEvent(handler, &ResponsesStreamEvent{
		Kind:    ResponsesStreamEventServerModel,
		Model:   model,
		RawType: string(ResponsesStreamEventServerModel),
	})
}

func modelRerouteFromStreamMetadata(data []byte) *ResponsesModelReroute {
	value := streamMetadataValue(data, "model_reroute", "modelReroute", "reroute")
	payload, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	fromModel := stringFromAnyMap(payload, "from_model", "fromModel")
	toModel := stringFromAnyMap(payload, "to_model", "toModel")
	reason := stringFromAnyMap(payload, "reason")
	if fromModel == "" && toModel == "" && reason == "" {
		return nil
	}
	return &ResponsesModelReroute{FromModel: fromModel, ToModel: toModel, Reason: reason}
}

func modelVerificationFromStreamMetadata(data []byte) *ResponsesModelVerification {
	value := streamMetadataValue(data, "model_verification", "modelVerification", "verification")
	if value == nil {
		value = streamMetadataValue(data, "verifications")
	}
	verifications := stringSliceFromAny(value)
	if len(verifications) == 0 {
		if payload, ok := value.(map[string]any); ok {
			verifications = stringSliceFromAny(firstAnyFromMap(payload, "verifications", "verification"))
		}
	}
	if len(verifications) == 0 {
		return nil
	}
	return &ResponsesModelVerification{Verifications: verifications}
}

// ResponsesGuardianAssessment is the serving-side assessment a response may
// carry outside model-visible items (Rust #57757). Consumers must validate the
// response, the completed action and the current authorization before using a
// low-risk result; it does not grant permission to execute.
type ResponsesGuardianAssessment struct {
	ResponseID     string
	ItemID         string
	RequiresReview bool
}

// guardianAssessmentFromStreamMetadata decodes Rust's
// `parse_guardian_assessment`: the event carries `response_id`, and its
// metadata object holds `guardian: {item_id, requires_review}`. A missing,
// malformed or empty assessment stays unavailable.
func guardianAssessmentFromStreamMetadata(data []byte) *ResponsesGuardianAssessment {
	if !bytes.Contains(data, []byte("guardian")) {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	responseID, ok := payload["response_id"].(string)
	if !ok || responseID == "" {
		return nil
	}
	metadata, ok := payload["metadata"].(map[string]any)
	if !ok {
		return nil
	}
	guardian, ok := metadata["guardian"].(map[string]any)
	if !ok {
		return nil
	}
	itemID, ok := guardian["item_id"].(string)
	if !ok || itemID == "" {
		return nil
	}
	requiresReview, ok := guardian["requires_review"].(bool)
	if !ok {
		return nil
	}
	return &ResponsesGuardianAssessment{ResponseID: responseID, ItemID: itemID, RequiresReview: requiresReview}
}

func turnModerationMetadataFromStreamMetadata(data []byte) (any, bool) {
	// Rust codex-api responses.rs turn_moderation_metadata(): the key is
	// `openai_chatgpt_moderation_metadata` on a `response.metadata` event.
	value := streamMetadataValue(data, "openai_chatgpt_moderation_metadata")
	if value == nil {
		return nil, false
	}
	return value, true
}

func safetyBufferingFromStreamMetadata(data []byte, treatment safetyBufferingTreatment) *ResponsesSafetyBuffering {
	// Rust calls this for every event, but only a handful actually carry the
	// field. Scanning for the key keeps a multi-megabyte item event from being
	// decoded into a map (and a second copy of its text) for nothing.
	if !bytes.Contains(data, []byte("safety_buffering")) && !bytes.Contains(data, []byte(`"metadata"`)) {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	// Rust 9558d830f6: a present top-level `safety_buffering` field is the
	// authoritative value, including when it is null or malformed.
	if value, ok := payload["safety_buffering"]; ok {
		parsed, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		return safetyBufferingFromPayload(parsed, treatment)
	}
	// Fallback: typed `response.metadata` events whose metadata object declares
	// `"type": "safety_buffering"` carry the payload directly on the metadata.
	metadata := streamMetadataObject(payload)
	if metadata == nil {
		return nil
	}
	if text, _ := metadata["type"].(string); text != "safety_buffering" {
		return nil
	}
	return safetyBufferingFromPayload(metadata, treatment)
}

// safetyBufferingFromPayload mirrors Rust's `SafetyBuffering` deserialization
// plus `ResponsesStreamEvent::safety_buffering`: both wire arrays are required,
// the payload's own wire `retry_model` wins, and the response's header treatment
// supplies the model only when the payload omits it. Rust marks
// `show_buffering_ui` as `#[serde(skip)]` and always sets it, so a delivered
// payload always asks the UI to show.
func safetyBufferingFromPayload(payload map[string]any, treatment safetyBufferingTreatment) *ResponsesSafetyBuffering {
	useCases, useCasesOK := jsonStringArrayField(payload, "use_cases", "useCases")
	reasons, reasonsOK := jsonStringArrayField(payload, "reasons")
	if !useCasesOK || !reasonsOK {
		return nil
	}
	fasterModel, fasterModelPresent, fasterModelOK := jsonOptionalStringField(payload, "retry_model", "faster_model", "fasterModel")
	if !fasterModelOK {
		return nil
	}
	if !fasterModelPresent {
		fasterModel = cloneStringPointer(treatment.fasterModel)
	}
	buffering := &ResponsesSafetyBuffering{
		Model:           stringFromAnyMap(payload, "model"),
		UseCases:        useCases,
		Reasons:         reasons,
		ShowBufferingUI: true,
		FasterModel:     fasterModel,
	}
	return buffering
}

// jsonStringArrayField mirrors a required `Vec<String>` field: the key must be
// present and hold an array whose elements are all strings.
func jsonStringArrayField(payload map[string]any, keys ...string) ([]string, bool) {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok {
			continue
		}
		values, ok := value.([]any)
		if !ok {
			return nil, false
		}
		out := make([]string, 0, len(values))
		for _, item := range values {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	}
	return nil, false
}

// jsonOptionalStringField mirrors an `Option<String>` field: absent means the
// field was omitted, present with null means an explicit null (which suppresses
// the treatment fallback), and any other non-string value makes the whole
// payload invalid.
func jsonOptionalStringField(payload map[string]any, keys ...string) (*string, bool, bool) {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok {
			continue
		}
		if value == nil {
			return nil, true, true
		}
		text, ok := value.(string)
		if !ok {
			return nil, true, false
		}
		return &text, true, true
	}
	return nil, false, true
}

func streamMetadataObject(payload map[string]any) map[string]any {
	if metadata, ok := payload["metadata"].(map[string]any); ok {
		return metadata
	}
	if response, ok := payload["response"].(map[string]any); ok {
		if metadata, ok := response["metadata"].(map[string]any); ok {
			return metadata
		}
	}
	return nil
}

func (a *responsesStreamAccumulator) agentResponse(request *AgentRequest, providerID string) (*AgentResponse, error) {
	if a == nil {
		return nil, errors.New("responses stream accumulator is nil")
	}
	message := strings.TrimSpace(strings.Join(a.messages, "\n\n"))
	if message == "" && len(a.items) == 0 {
		return nil, errors.New("responses stream did not contain assistant text or tool calls")
	}
	usage := a.usage
	if !a.hasUsage {
		outputTokens := estimateTokens(message)
		usage = AgentUsage{OutputTokens: outputTokens, TotalTokens: outputTokens}
	}
	return &AgentResponse{
		ResponseID:      a.responseID,
		Message:         message,
		Items:           append([]AgentItem(nil), a.items...),
		RateLimits:      append([]ResponsesRateLimitSnapshot(nil), a.rateLimits...),
		Usage:           usage,
		Model:           requestModel(request),
		ProviderID:      firstNonEmptyResponseValue(providerID, requestProviderID(request)),
		TimingMetrics:   cloneMapAny(a.timingMetrics),
		RoutingAffinity: a.routingAffinity,
	}, nil
}

func responsesTimingMetricsFromEventData(data []byte) map[string]any {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	value := firstAnyFromMap(payload, "timing_metrics", "timingMetrics")
	metrics, ok := value.(map[string]any)
	if !ok || len(metrics) == 0 {
		return nil
	}
	return cloneMapAny(metrics)
}

// agentItemAndRawFromStreamEventData decodes one streamed output item together
// with the raw JSON it came from. Stream handlers need both, and decoding the
// same multi-megabyte payload twice is pure overhead, so the raw item is
// returned from the only decode instead of being re-extracted by the caller.
func agentItemAndRawFromStreamEventData(data []byte, index int, allowEmptyMessage bool) (*AgentItem, json.RawMessage, error) {
	var payload struct {
		Item json.RawMessage `json:"item"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, nil, fmt.Errorf("failed to decode responses stream output item: %w", err)
	}
	rawItem := payload.Item
	if len(rawItem) == 0 || bytes.Equal(bytes.TrimSpace(rawItem), []byte("null")) {
		return nil, nil, nil
	}
	var output responsesAgentOutputItem
	if err := json.Unmarshal(rawItem, &output); err != nil {
		return nil, nil, fmt.Errorf("failed to decode responses stream output item: %w", err)
	}
	item, err := agentItemFromResponseOutput(&output, rawItem, index, allowEmptyMessage)
	if err != nil {
		return nil, nil, err
	}
	return item, rawItem, nil
}

func completedAgentItemsFromStreamEventData(data []byte, index int) ([]AgentItem, error) {
	var payload struct {
		Response struct {
			Output []json.RawMessage `json:"output"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("failed to decode responses completed output: %w", err)
	}
	if len(payload.Response.Output) == 0 {
		return nil, nil
	}
	items := make([]AgentItem, 0, len(payload.Response.Output))
	for i, rawItem := range payload.Response.Output {
		if len(rawItem) == 0 {
			continue
		}
		var output responsesAgentOutputItem
		if err := json.Unmarshal(rawItem, &output); err != nil {
			return nil, fmt.Errorf("failed to decode responses completed output item: %w", err)
		}
		item, err := agentItemFromResponseOutput(&output, rawItem, index+i, false)
		if err != nil {
			return nil, err
		}
		if item != nil {
			items = append(items, *item)
		}
	}
	return items, nil
}

func agentItemFromResponseOutput(output *responsesAgentOutputItem, rawItem json.RawMessage, index int, allowEmptyMessage bool) (*AgentItem, error) {
	if output == nil {
		return nil, nil
	}
	if item, ok := reasoningAgentItemFromRaw(rawItem, index); ok {
		return item, nil
	}
	if item, ok := compactionAgentItem(output, index); ok {
		return item, nil
	}
	if item, ok := toolCallAgentItem(output, index); ok {
		return item, nil
	}
	if item, ok := imageGenerationAgentItem(output, index); ok {
		return item, nil
	}
	if output.Type != "" && output.Type != "message" {
		return nil, nil
	}
	if output.Role != "" && output.Role != "assistant" {
		return nil, nil
	}
	text := strings.TrimSpace(output.text())
	if text == "" && !allowEmptyMessage {
		return nil, nil
	}
	id := output.ID
	if id == "" {
		id = fmt.Sprintf("agent-message-%d", index+1)
	}
	data := map[string]any{}
	if phase := strings.TrimSpace(output.Phase); phase != "" {
		data["phase"] = phase
	}
	if status := strings.TrimSpace(output.Status); status != "" {
		data["status"] = status
	}
	if output.EncryptedContent != nil {
		data["encrypted_content"] = *output.EncryptedContent
		data["encryptedContent"] = *output.EncryptedContent
	}
	if len(output.Content) > 0 {
		data["outputContent"] = append([]responsesAgentContentBlock(nil), output.Content...)
	}
	return &AgentItem{
		ID: id, Type: "agent_message", Text: text, Data: data,
		ContentTokenCount: contentTokenCountFromInternalMetadata(output.InternalMetadata),
	}, nil
}

// contentTokenCountFromInternalMetadata reads the producer-supplied native
// content-token count leniently: malformed metadata is unavailable, not fatal
// (Rust #59041 deserializes it with DefaultOnError).
func contentTokenCountFromInternalMetadata(raw json.RawMessage) *uint64 {
	if len(raw) == 0 {
		return nil
	}
	var envelope struct {
		ContentTokenCount json.RawMessage `json:"content_token_count"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.ContentTokenCount) == 0 {
		return nil
	}
	literal := strings.TrimSpace(string(envelope.ContentTokenCount))
	if literal == "" || literal[0] < '0' || literal[0] > '9' {
		// encoding/json also accepts a quoted numeric string for json.Number;
		// serde's u64 does not, so reject anything that is not a bare number.
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(envelope.ContentTokenCount, &number); err != nil {
		return nil
	}
	value, err := number.Int64()
	if err != nil || value < 0 {
		return nil
	}
	count := uint64(value)
	return &count
}

func reasoningAgentItemFromRaw(raw json.RawMessage, index int) (*AgentItem, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	// Probe the discriminator before decoding the whole item: a large
	// assistant message must not be turned into a map just to learn it is not
	// a reasoning item.
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Type != "reasoning" {
		return nil, false
	}
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, false
	}
	id := stringFromAnyMap(item, "id")
	if id == "" {
		id = fmt.Sprintf("reasoning-%d", index+1)
	}
	summary := reasoningTextsFromAny(item["summary"])
	content := reasoningTextsFromAny(item["content"])
	data := map[string]any{}
	if summary != nil {
		data["summary"] = summary
	}
	if content != nil {
		data["reasoningContent"] = content
		data["content"] = content
	}
	if encrypted, ok := item["encrypted_content"].(string); ok {
		data["encryptedContent"] = encrypted
		data["encrypted_content"] = encrypted
	}
	text := strings.TrimSpace(strings.Join(append(append([]string{}, summary...), content...), "\n"))
	return &AgentItem{ID: id, Type: "reasoning", Text: text, Data: data}, true
}

func reasoningTextsFromAny(value any) []string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []string{typed}
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, entry := range typed {
			switch value := entry.(type) {
			case string:
				if strings.TrimSpace(value) != "" {
					out = append(out, value)
				}
			case map[string]any:
				if text := stringFromAnyMap(value, "text"); text != "" {
					out = append(out, text)
				}
			}
		}
		if out == nil {
			return []string{}
		}
		return out
	default:
		return nil
	}
}

func planDeltaFromStreamEventData(data []byte) *ResponsesPlanDelta {
	delta := jsonStringField(data, "delta")
	if delta == "" {
		return nil
	}
	return &ResponsesPlanDelta{
		ItemID: firstNonEmptyResponseValue(jsonStringField(data, "item_id"), jsonStringField(data, "itemId")),
		Delta:  delta,
	}
}

func reasoningSummaryDeltaFromStreamEventData(data []byte) *ResponsesReasoningDelta {
	delta := jsonStringField(data, "delta")
	index, ok := jsonIntField(data, "summary_index", "summaryIndex")
	if delta == "" || !ok {
		return nil
	}
	return &ResponsesReasoningDelta{
		ItemID:       firstNonEmptyResponseValue(jsonStringField(data, "item_id"), jsonStringField(data, "itemId")),
		Delta:        delta,
		SummaryIndex: &index,
	}
}

func reasoningTextDeltaFromStreamEventData(data []byte) *ResponsesReasoningDelta {
	delta := jsonStringField(data, "delta")
	index, ok := jsonIntField(data, "content_index", "contentIndex")
	if delta == "" || !ok {
		return nil
	}
	return &ResponsesReasoningDelta{
		ItemID:       firstNonEmptyResponseValue(jsonStringField(data, "item_id"), jsonStringField(data, "itemId")),
		Delta:        delta,
		ContentIndex: &index,
	}
}

func reasoningPartFromStreamEventData(data []byte) *ResponsesReasoningPart {
	index, ok := jsonIntField(data, "summary_index", "summaryIndex")
	if !ok {
		return nil
	}
	return &ResponsesReasoningPart{
		ItemID:       firstNonEmptyResponseValue(jsonStringField(data, "item_id"), jsonStringField(data, "itemId")),
		SummaryIndex: index,
	}
}

func usageFromStreamEventData(data []byte) (AgentUsage, bool) {
	var payload struct {
		Response struct {
			Usage *responsesAgentAPIUsage `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.Response.Usage == nil {
		return AgentUsage{}, false
	}
	usage := usageFromResponses(payload.Response.Usage, "")
	return usage, true
}

func usageMetadataFromStreamEventData(data []byte) (*ResponseUsageMetadata, bool) {
	var payload struct {
		Response struct {
			UsageMetadata *ResponseUsageMetadata `json:"usage_metadata"`
			Usage         json.RawMessage        `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false
	}
	metadata := payload.Response.UsageMetadata
	if len(payload.Response.Usage) > 0 && !bytes.Equal(payload.Response.Usage, []byte("null")) {
		if metadata == nil {
			metadata = &ResponseUsageMetadata{}
		}
		metadata.Metadata = payload.Response.Usage
	}
	if metadata == nil {
		return nil, false
	}
	return metadata, true
}

// ReasoningRemovalReason is one bounded category of replayed reasoning removal
// the API reports (Rust #61017).
type ReasoningRemovalReason string

const (
	ReasoningRemovalOrganizationMismatch ReasoningRemovalReason = "organization_mismatch"
	ReasoningRemovalEndUserMismatch      ReasoningRemovalReason = "end_user_mismatch"
	ReasoningRemovalModelMismatch        ReasoningRemovalReason = "model_mismatch"
	ReasoningRemovalPrefixMismatch       ReasoningRemovalReason = "prefix_mismatch"
	ReasoningRemovalTurnBoundary         ReasoningRemovalReason = "turn_boundary"
	ReasoningRemovalOther                ReasoningRemovalReason = "other"
)

// AllReasoningRemovalReasons lists every metric category, including the bucket
// that groups unrecognized API reasons.
var AllReasoningRemovalReasons = []ReasoningRemovalReason{
	ReasoningRemovalOrganizationMismatch,
	ReasoningRemovalEndUserMismatch,
	ReasoningRemovalModelMismatch,
	ReasoningRemovalPrefixMismatch,
	ReasoningRemovalTurnBoundary,
	ReasoningRemovalOther,
}

// ReasoningRemovals carries the reasoning items the API removed from the
// replayed input, counted by bounded reason. An empty report means the response
// described its input transformations without removals; a nil report means the
// response did not describe them at all.
type ReasoningRemovals struct {
	Counts map[ReasoningRemovalReason]int64
}

// HasPrefixMismatch reports whether the API removed reasoning because the
// replayed prefix no longer matched.
func (r *ReasoningRemovals) HasPrefixMismatch() bool {
	if r == nil {
		return false
	}
	return r.Counts[ReasoningRemovalPrefixMismatch] > 0
}

// reasoningRemovalsFromStreamEventData parses the diagnostic
// `input_transformations` report of a completed response. Missing, null, or
// malformed reports stay unavailable so they never fail a valid response.
func reasoningRemovalsFromStreamEventData(data []byte) *ReasoningRemovals {
	var payload struct {
		Response struct {
			InputTransformations json.RawMessage `json:"input_transformations"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	raw := bytes.TrimSpace(payload.Response.InputTransformations)
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var transformations []struct {
		Type   string `json:"type"`
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &transformations); err != nil {
		return nil
	}
	counts := map[ReasoningRemovalReason]int64{}
	for _, transformation := range transformations {
		if transformation.Type != "reasoning" || transformation.Action != "removed" {
			continue
		}
		counts[reasoningRemovalReasonFromAPI(transformation.Reason)]++
	}
	return &ReasoningRemovals{Counts: counts}
}

// reasoningRemovalReasonFromAPI maps the provider's reason string onto a
// bounded metric category.
func reasoningRemovalReasonFromAPI(reason string) ReasoningRemovalReason {
	switch ReasoningRemovalReason(reason) {
	case ReasoningRemovalOrganizationMismatch:
		return ReasoningRemovalOrganizationMismatch
	case ReasoningRemovalEndUserMismatch:
		return ReasoningRemovalEndUserMismatch
	case ReasoningRemovalModelMismatch:
		return ReasoningRemovalModelMismatch
	case ReasoningRemovalPrefixMismatch:
		return ReasoningRemovalPrefixMismatch
	case ReasoningRemovalTurnBoundary:
		return ReasoningRemovalTurnBoundary
	default:
		return ReasoningRemovalOther
	}
}

func responseIDFromEventData(data []byte) string {
	var payload struct {
		Response struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Response.ID)
}

func endTurnFromStreamEventData(data []byte) *bool {
	var payload struct {
		Response struct {
			EndTurn *bool `json:"end_turn"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	return payload.Response.EndTurn
}

// streamEventType reads the event discriminator without decoding the rest of
// the payload, which may be a whole multi-megabyte output item.
func streamEventType(data []byte) string {
	var payload struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	return payload.Type
}

func streamMetadataValue(data []byte, keys ...string) any {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	candidates := []any{payload}
	if metadata, ok := payload["metadata"].(map[string]any); ok {
		candidates = append(candidates, metadata)
	}
	if response, ok := payload["response"].(map[string]any); ok {
		candidates = append(candidates, response)
		if metadata, ok := response["metadata"].(map[string]any); ok {
			candidates = append(candidates, metadata)
		}
	}
	for _, candidate := range candidates {
		for _, key := range keys {
			data, ok := candidate.(map[string]any)
			if !ok {
				continue
			}
			value, ok := data[key]
			if ok {
				return value
			}
		}
	}
	return nil
}

func firstAnyFromMap(data map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := data[key]; ok {
			return value
		}
	}
	return nil
}

func stringFromAnyMap(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := data[key]; ok {
			if text, ok := value.(string); ok {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func stringSliceFromAny(value any) []string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []string{strings.TrimSpace(typed)}
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				out = append(out, strings.TrimSpace(text))
			}
		}
		return out
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var decoded []string
		if err := json.Unmarshal(data, &decoded); err == nil {
			return decoded
		}
		return nil
	}
}

func boolFromAny(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		text := strings.TrimSpace(typed)
		return strings.EqualFold(text, "true") || text == "1"
	default:
		return false
	}
}

func stringPtrFromAny(value any) *string {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return nil
	}
	text = strings.TrimSpace(text)
	return &text
}

func serverModelFromStreamEventData(data []byte) string {
	var payload struct {
		Headers  map[string]any `json:"headers"`
		Response struct {
			Headers map[string]any `json:"headers"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	if model := stringFromHeaderMap(payload.Response.Headers, responsesOpenAIModelHeader, responsesXOpenAIModelHeader); model != "" {
		return model
	}
	return stringFromHeaderMap(payload.Headers, responsesOpenAIModelHeader, responsesXOpenAIModelHeader)
}

// modelsETagHintFromCodexResponseMetadata reads the model refresh hint from a
// codex.response.metadata WebSocket event (Rust #38251/#69310). The full
// catalog hint wins when both scopes are present.
func modelsETagHintFromCodexResponseMetadata(data []byte) (ModelsETagHint, bool) {
	var payload struct {
		Headers map[string]any `json:"headers"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ModelsETagHint{}, false
	}
	if etag := strings.TrimSpace(stringFromHeaderMap(payload.Headers, responsesModelsETagHeader)); etag != "" {
		return CatalogETagHint(etag), true
	}
	if etag := strings.TrimSpace(stringFromHeaderMap(payload.Headers, responsesModelETagHeader)); etag != "" {
		return ModelsETagHint{ModelETag: etag}, true
	}
	return ModelsETagHint{}, false
}

func stringFromHeaderMap(headers map[string]any, names ...string) string {
	if len(headers) == 0 {
		return ""
	}
	for _, name := range names {
		for key, value := range headers {
			if !strings.EqualFold(key, name) {
				continue
			}
			switch typed := value.(type) {
			case string:
				if strings.TrimSpace(typed) != "" {
					return strings.TrimSpace(typed)
				}
			case []any:
				for _, item := range typed {
					text, _ := item.(string)
					if strings.TrimSpace(text) != "" {
						return strings.TrimSpace(text)
					}
				}
			}
		}
	}
	return ""
}

// responsesFailedErrorBody mirrors Rust's `sse::responses_error::Error` (#48229):
// the `response.error` object of a `response.failed` event. Every field keeps
// Rust's type - including the ones this classification does not read - because a
// malformed value anywhere makes Rust's `serde_json::from_value::<Error>` fail
// and the whole event degrade to the stream-error fallback.
type responsesFailedErrorBody struct {
	Type         *string         `json:"type"`
	Code         *string         `json:"code"`
	Message      *string         `json:"message"`
	PlanType     *string         `json:"plan_type"`
	ResetsAt     *int64          `json:"resets_at"`
	Misalignment json.RawMessage `json:"misalignment"`
}

func responseFailedError(data []byte) error {
	var payload struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return errResponsesStreamFailed
	}
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	// A missing, null or non-object `response` carries no `error` field, which is
	// Rust's `Value::get("error")` returning None.
	if len(payload.Response) == 0 || json.Unmarshal(payload.Response, &envelope) != nil {
		return errResponsesStreamFailed
	}
	rawError := bytes.TrimSpace(envelope.Error)
	if len(rawError) == 0 || string(rawError) == "null" {
		return errResponsesStreamFailed
	}
	// Rust #50418: a streamed `response.failed` may carry retry advice in the
	// nested `error.headers`, parsed with the HTTP Retry-After rules and
	// preferred over rate-limit message advice (falling back when absent or
	// invalid). Flex failures remain terminal and ignore it.
	retryAfter, hasRetryAfter := responsesFailedRetryAfterFromRawError(rawError)
	// Rust checks the Flex shape with `Value::get("code")` before decoding the
	// strict error body, so a Flex-capacity failure ends the turn even when
	// another field is malformed (Rust #47967, #48229).
	if code, message, ok := audioInputErrorBody(rawError); ok {
		// Rust #58434: audio validation failures are terminal and keep the
		// provider message (falling back when it is absent or blank).
		return &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, Message: message, AudioValidationCode: code, AudioInputErrorKind: string(codexapi.AudioInputErrorKindFor(code, message))}
	}
	if _, message, ok := flexUnavailableErrorBody(rawError); ok {
		return &codexapi.APIError{
			Kind:    codexapi.ErrorFlexUnavailable,
			Status:  http.StatusTooManyRequests,
			Message: message,
		}
	}
	// Rust #56445: a statusless `model_not_found` failure ends the turn without
	// retries and preserves the provider message.
	if _, message, ok := modelNotFoundErrorBody(rawError); ok {
		return &codexapi.APIError{Kind: codexapi.ErrorModelNotFound, Message: message}
	}
	var errBody responsesFailedErrorBody
	if err := json.Unmarshal(rawError, &errBody); err != nil {
		if hasRetryAfter {
			return (&codexapi.APIError{
				Kind:    codexapi.ErrorRetryable,
				Message: errResponsesStreamFailed.Error(),
			}).WithRetryAfter(retryAfter)
		}
		return errResponsesStreamFailed
	}
	code := ""
	if errBody.Code != nil {
		code = strings.TrimSpace(*errBody.Code)
	}
	message := ""
	if errBody.Message != nil {
		message = strings.TrimSpace(*errBody.Message)
	}
	responsesDiagnostic("response.failed", map[string]any{"code": code, "message": message})
	switch code {
	case "context_length_exceeded":
		return &codexapi.APIError{
			Kind:    codexapi.ErrorContextWindowExceeded,
			Status:  http.StatusBadRequest,
			Message: message,
		}
	case "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded":
		// Rust #62329: failed responses carry the same scoped spend-limit
		// classification as streamed error events.
		return spendLimitError(code, 0)
	case "insufficient_quota", "credit_balance_exhausted":
		// Rust #45602: exhausted credit balances and spend limits are quota
		// exhaustion, so they terminate without retries like insufficient_quota.
		return &codexapi.APIError{Kind: codexapi.ErrorQuotaExceeded, Message: message}
	case "usage_not_included":
		return &codexapi.APIError{Kind: codexapi.ErrorUsageNotIncluded, Message: message}
	case "cyber_policy":
		return &codexapi.APIError{Kind: codexapi.ErrorCyberPolicy, Message: fallbackPolicyMessage(message, CyberPolicyFallbackMessage)}
	case "bio_policy":
		// Rust #46306: streaming bio-policy failures keep their own
		// classification, with the server message preserved and a
		// biological-risk fallback when it is missing or blank.
		if strings.TrimSpace(message) == "" {
			message = BioPolicyFallbackMessage
		}
		return &codexapi.APIError{Kind: codexapi.ErrorBioPolicy, Status: http.StatusBadRequest, Message: message}
	case "misalignment_policy_violation":
		if strings.TrimSpace(message) == "" {
			message = "This request was blocked due to a misalignment policy violation."
		}
		return &codexapi.APIError{Kind: codexapi.ErrorMisalignmentPolicyViolation, Status: http.StatusBadRequest, Message: message, Misalignment: parseMisalignmentDetails(errBody.Misalignment)}
	case "invalid_prompt":
		if errBody.Message == nil {
			return &codexapi.APIError{Kind: codexapi.ErrorInvalidPrompt, Message: InvalidPromptFallbackMessage}
		}
		// Rust's SSE classifier only substitutes a message when the field is
		// missing; an explicitly empty or blank message is preserved verbatim.
		return &codexapi.APIError{Kind: codexapi.ErrorInvalidPrompt, Message: *errBody.Message}
	case "policy_capacity_unavailable":
		policyCapacity := &codexapi.APIError{Kind: codexapi.ErrorPolicyCapacityUnavailable, Message: message}
		if hasRetryAfter {
			return policyCapacity.WithRetryAfter(retryAfter)
		}
		return policyCapacity
	case "server_is_overloaded":
		overloaded := &codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Message: message}
		if hasRetryAfter {
			return overloaded.WithRetryAfter(retryAfter)
		}
		return overloaded
	}
	// Rust #45602: `slow_down` is a retryable rate limit, not a terminal server
	// overload.
	if code == "rate_limit_exceeded" || code == "slow_down" {
		retryable := &codexapi.APIError{Kind: codexapi.ErrorRateLimitExceeded, Message: message}
		// Rust #50418: a valid Retry-After header beats message advice; an
		// absent or invalid header falls back to the plaintext duration.
		if hasRetryAfter {
			return retryable.WithRetryAfter(retryAfter)
		}
		if delay, ok := responseFailedRetryDelay(code, message); ok {
			if retryAfter, ok := codexapi.NewRetryAfter(delay); ok {
				return retryable.WithRetryAfter(retryAfter)
			}
		}
		return retryable
	}
	// Rust's fallback arm reports an unclassified failure as retryable; a
	// malformed payload never reaches here (it degrades to the sentinel above).
	retryable := &codexapi.APIError{Kind: codexapi.ErrorRetryable, Message: message}
	if hasRetryAfter {
		return retryable.WithRetryAfter(retryAfter)
	}
	if delay, ok := responseFailedRetryDelay(code, message); ok {
		if retryAfter, ok := codexapi.NewRetryAfter(delay); ok {
			return retryable.WithRetryAfter(retryAfter)
		}
	}
	return retryable
}

// responsesFailedRetryAfterFromRawError extracts Retry-After advice from a
// streamed `response.failed` error object (Rust #50418). It mirrors
// `RetryAfter::from_headers(json_headers_to_http_headers(error.headers))`: the
// nested `headers` object is mapped through the shared JSON header conversion
// and then parsed with the HTTP Retry-After rules.
func responsesFailedRetryAfterFromRawError(rawError []byte) (codexapi.RetryAfter, bool) {
	var envelope struct {
		Headers map[string]any `json:"headers"`
	}
	if err := json.Unmarshal(rawError, &envelope); err != nil {
		return codexapi.RetryAfter{}, false
	}
	if len(envelope.Headers) == 0 {
		return codexapi.RetryAfter{}, false
	}
	return responsesRequestedRetryAfter(jsonHeadersToHTTPHeaders(envelope.Headers), time.Now())
}

// responsesRetryAfterFromHeaderValue mirrors Rust's `RetryAfter::from_header`:
// a non-empty all-ASCII-digit value is a delay in seconds; otherwise the value
// is parsed as an HTTP date and its remaining (never negative) delay is used.
// Any other value is invalid and reports no advice.
func responsesRetryAfterFromHeaderValue(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if asciiDigitsOnly(value) {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return 0, false
		}
		// Rust's `Instant::checked_add` rejects a delay that cannot be
		// represented; Go's Duration is nanoseconds, so reject the same way.
		if seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delay := when.Sub(now)
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

func asciiDigitsOnly(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}

// flexUnavailableErrorBody recognizes Rust's `parse_flex_unavailable`
// (`Value::get("code") == "flex_unavailable"`) without requiring the rest of the
// error object to decode.
func flexUnavailableErrorBody(rawError []byte) (string, string, bool) {
	var body struct {
		Code    *string `json:"code"`
		Message *string `json:"message"`
	}
	if err := json.Unmarshal(rawError, &body); err != nil || body.Code == nil || *body.Code != "flex_unavailable" {
		return "", "", false
	}
	if body.Message == nil {
		return "", "", true
	}
	return *body.Code, strings.TrimSpace(*body.Message), true
}

// modelNotFoundErrorBody recognizes Rust's statusless `model_not_found`
// provider error without requiring the rest of the error object to decode.
func modelNotFoundErrorBody(rawError []byte) (string, string, bool) {
	var body struct {
		Code    *string `json:"code"`
		Message *string `json:"message"`
	}
	if err := json.Unmarshal(rawError, &body); err != nil || body.Code == nil || *body.Code != "model_not_found" {
		return "", "", false
	}
	message := "model_not_found"
	if body.Message != nil && strings.TrimSpace(*body.Message) != "" {
		message = strings.TrimSpace(*body.Message)
	}
	return *body.Code, message, true
}

// audioValidationErrorCodes are the provider codes Rust classifies as terminal
// invalid audio input (codex-api/src/error.rs, #58434).
var audioValidationErrorCodes = map[string]bool{
	"audio_too_large":           true,
	"audio_too_short":           true,
	"invalid_audio":             true,
	"invalid_audio_data":        true,
	"invalid_audio_format":      true,
	"missing_audio_sample_rate": true,
}

// audioInputErrorBody recognizes Rust's audio validation codes without
// requiring the rest of the error object to decode, and applies the fixed
// fallback copy when the provider message is absent or blank (Rust #58434).
func audioInputErrorBody(rawError []byte) (string, string, bool) {
	var body struct {
		Code    *string `json:"code"`
		Message *string `json:"message"`
	}
	if err := json.Unmarshal(rawError, &body); err != nil || body.Code == nil || !audioValidationErrorCodes[*body.Code] {
		return "", "", false
	}
	message := AudioInputFallbackMessage
	if body.Message != nil && strings.TrimSpace(*body.Message) != "" {
		message = strings.TrimSpace(*body.Message)
	}
	return *body.Code, message, true
}

func parseMisalignmentDetails(raw json.RawMessage) *codexapi.MisalignmentDetails {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "" || string(raw) == "null" {
		return nil
	}
	var details struct {
		ErrorType           *string `json:"error_type"`
		DetailedExplanation *string `json:"detailed_explanation"`
		Steer               *struct {
			Message string `json:"message"`
		} `json:"steer"`
		// ReviewTarget is the opaque server-issued block target (Rust #51217).
		// It is echoed verbatim only on an explicit continuation.
		ReviewTarget *string `json:"review_target"`
	}
	if err := json.Unmarshal(raw, &details); err != nil {
		return nil
	}
	out := &codexapi.MisalignmentDetails{
		ErrorType:           details.ErrorType,
		DetailedExplanation: details.DetailedExplanation,
		ReviewTarget:        details.ReviewTarget,
	}
	if details.Steer != nil {
		out.Steer = &codexapi.MisalignmentSteer{Message: details.Steer.Message}
	}
	return out
}

var responseFailedRetryDelayPattern = regexp.MustCompile(`(?i)try again in\s*(\d+(?:\.\d+)?)\s*(s|ms|seconds?)`)

func responseFailedRetryDelay(code, message string) (time.Duration, bool) {
	// Rust #45602: `slow_down` carries retry timing like a rate limit.
	if code != "rate_limit_exceeded" && code != "slow_down" {
		return 0, false
	}
	matches := responseFailedRetryDelayPattern.FindStringSubmatch(message)
	if len(matches) != 3 {
		return 0, false
	}
	value, err := strconv.ParseFloat(matches[1], 64)
	if err != nil {
		return 0, false
	}
	if strings.EqualFold(matches[2], "ms") {
		// Rust casts the parsed value to u64 (saturating) before from_millis;
		// clamp so the Go Duration cannot overflow.
		millis := value * float64(time.Millisecond)
		if millis > float64(math.MaxInt64) {
			return time.Duration(math.MaxInt64), true
		}
		if millis < 0 {
			millis = 0
		}
		return time.Duration(millis), true
	}
	// Rust #50418: `Duration::try_from_secs_f64` rejects negative, non-finite
	// and unrepresentable plaintext durations instead of panicking.
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	if value > float64(math.MaxInt64)/float64(time.Second) {
		return 0, false
	}
	return time.Duration(value * float64(time.Second)), true
}

func responseErrorCode(errBody *responsesAgentAPIErrorBody) string {
	if errBody == nil || errBody.Code == nil {
		return ""
	}
	switch code := errBody.Code.(type) {
	case string:
		return strings.TrimSpace(code)
	default:
		return strings.TrimSpace(fmt.Sprint(code))
	}
}

// outputTextDeltaFields decodes the two fields an output_text delta carries in
// one pass. Decoding the event twice would allocate the delta string twice.
func outputTextDeltaFields(data []byte) (string, string) {
	var payload struct {
		Delta  string `json:"delta"`
		ItemID string `json:"item_id"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", ""
	}
	return payload.Delta, payload.ItemID
}

func jsonStringField(data []byte, key string) string {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	value, _ := payload[key].(string)
	return value
}

func jsonIntField(data []byte, keys ...string) (int, bool) {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return 0, false
	}
	for _, key := range keys {
		value, ok := payload[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case float64:
			if typed < 0 || typed > float64(int(^uint(0)>>1)) || math.Trunc(typed) != typed {
				return 0, false
			}
			return int(typed), true
		case int:
			if typed < 0 {
				return 0, false
			}
			return typed, true
		case json.Number:
			parsed, err := strconv.ParseInt(string(typed), 10, 0)
			if err != nil || parsed < 0 {
				return 0, false
			}
			return int(parsed), true
		case string:
			parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 0)
			if err != nil || parsed < 0 {
				return 0, false
			}
			return int(parsed), true
		}
	}
	return 0, false
}

func agentItemID(item *AgentItem) string {
	if item == nil {
		return ""
	}
	return item.ID
}

func agentItemCallID(item *AgentItem) string {
	if item == nil {
		return ""
	}
	return item.CallID
}

func emitResponsesStreamEvent(handler ResponsesStreamHandler, event *ResponsesStreamEvent) {
	if handler != nil && event != nil {
		handler(event)
	}
}
