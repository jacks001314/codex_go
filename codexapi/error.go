package codexapi

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

type APIErrorKind string

const (
	ErrorTransport             APIErrorKind = "transport"
	ErrorAPI                   APIErrorKind = "api"
	ErrorStream                APIErrorKind = "stream"
	ErrorContextWindowExceeded APIErrorKind = "contextWindowExceeded"
	ErrorQuotaExceeded         APIErrorKind = "quotaExceeded"
	// Spend-limit kinds mirror Rust #62329's APISpendLimitExceeded scopes so
	// clients can tell an API key, project, or organization limit apart from a
	// generic quota failure. All three are terminal even with Retry-After.
	ErrorAPIKeySpendLimitExceeded       APIErrorKind = "apiKeySpendLimitExceeded"
	ErrorProjectSpendLimitExceeded      APIErrorKind = "projectSpendLimitExceeded"
	ErrorOrganizationSpendLimitExceeded APIErrorKind = "organizationSpendLimitExceeded"
	ErrorGatewaySpendLimitExceeded      APIErrorKind = "gatewaySpendLimitExceeded"
	ErrorUsageNotIncluded               APIErrorKind = "usageNotIncluded"
	// ErrorSessionBudgetExceeded is the provider's terminal `budget_reached`
	// failure (Rust #59228).
	ErrorSessionBudgetExceeded       APIErrorKind = "sessionBudgetExceeded"
	ErrorRetryable                   APIErrorKind = "retryable"
	ErrorRateLimit                   APIErrorKind = "rateLimit"
	ErrorInvalidRequest              APIErrorKind = "invalidRequest"
	ErrorInvalidPrompt               APIErrorKind = "invalidPrompt"
	ErrorCyberPolicy                 APIErrorKind = "cyberPolicy"
	ErrorBioPolicy                   APIErrorKind = "bioPolicy"
	ErrorMisalignmentPolicyViolation APIErrorKind = "misalignmentPolicyViolation"
	ErrorServerOverloaded            APIErrorKind = "serverOverloaded"
	ErrorRateLimitExceeded           APIErrorKind = "rateLimitExceeded"
	// ErrorFlexUnavailable is the terminal Flex-capacity failure Rust surfaces
	// for a `flex_unavailable` error code (Rust #47967).
	ErrorFlexUnavailable APIErrorKind = "flexUnavailable"
	// ErrorPolicyCapacityUnavailable is a capacity failure on a route restricted
	// by server policy (Rust #57452). It keeps overload retry advice.
	ErrorPolicyCapacityUnavailable APIErrorKind = "policyCapacityUnavailable"
	// ErrorModelNotFound is the terminal provider failure for a
	// `model_not_found` error code (Rust #56445).
	ErrorModelNotFound APIErrorKind = "modelNotFound"
	// ErrorInvalidAudioInput is the terminal provider failure for audio
	// validation codes (Rust #58434). It surfaces as BadRequest and is never
	// retried because resending the same audio cannot succeed.
	ErrorInvalidAudioInput APIErrorKind = "invalidAudioInput"
	// ErrorWorkspaceAccessDenied is the terminal 403 failure for the
	// `invalid_workspace_selected` and `codex_workspace_access_denied` provider
	// codes (Rust #60475/#60480). The account cannot use Codex in the selected
	// workspace, so retries and compaction model fallbacks stop.
	ErrorWorkspaceAccessDenied APIErrorKind = "workspaceAccessDenied"
	// ErrorAccessProgramNotEnabled is the terminal failure for
	// `access_program_not_enabled` (Rust #60476): the provider denied the access
	// program required by the request.
	ErrorAccessProgramNotEnabled APIErrorKind = "accessProgramNotEnabled"
	// ErrorStrongSessionRequired is the terminal failure for
	// `daybreak_red_strong_session_required` (Rust #67964). The current sign-in
	// cannot authorize the requested access program, so retrying with the same
	// session cannot succeed.
	ErrorStrongSessionRequired APIErrorKind = "strongSessionRequired"
	// ErrorInferenceHookDenied is the terminal failure for a workspace
	// inference-hook denial (Rust #60511). Retries, compaction model fallbacks
	// and guardian review stop on it.
	ErrorInferenceHookDenied APIErrorKind = "inferenceHookDenied"
	// ErrorContentPolicyViolation is the terminal failure for
	// `content_policy_violation` (Rust #60479). It keeps the provider status and
	// message instead of being retried as a generic API error.
	ErrorContentPolicyViolation APIErrorKind = "contentPolicyViolation"
)

// CodexErrorSubreason is a producer-supplied reason retained for diagnostics
// (Rust #65356). It refines an APIErrorKind without replacing it, and turn
// analytics records it only when it explains the turn's terminal failure.
type CodexErrorSubreason string

const (
	// SubreasonModelNotInAccessibleCatalog marks a model-not-found failure whose
	// HTTP 400 named a model outside the accessible catalog.
	SubreasonModelNotInAccessibleCatalog CodexErrorSubreason = "model_not_in_accessible_catalog"
	// SubreasonUnsupportedValue marks an HTTP 400 invalid-request failure whose
	// provider code was `unsupported_value`.
	SubreasonUnsupportedValue CodexErrorSubreason = "unsupported_value"
	// SubreasonRouteRateLimitExceeded marks a route-specific HTTP 429 that
	// exhausted its retries.
	SubreasonRouteRateLimitExceeded CodexErrorSubreason = "route_rate_limit_exceeded"
	// SubreasonRequestAuthorizationDenied marks a provider's explicit refusal to
	// authorize the request: an HTTP 403 whose body carried
	// `request_authorization_denied` (Rust #65570). It refines the ordinary
	// unexpected-status failure, so retries and reporting stay unchanged.
	SubreasonRequestAuthorizationDenied CodexErrorSubreason = "request_authorization_denied"
)

// AudioInputErrorKind identifies which audio validation constraint the provider
// reported (Rust protocol::error::AudioInputErrorKind).
type AudioInputErrorKind string

const (
	AudioInputRecording        AudioInputErrorKind = "recording"
	AudioInputRecordingTooLong AudioInputErrorKind = "recordingTooLong"
	AudioInputCombinedTooLarge AudioInputErrorKind = "combinedTooLarge"
	AudioInputUnknownSizeLimit AudioInputErrorKind = "unknownSizeLimit"
)

// AudioInputErrorKindFor classifies an audio validation failure the way
// codex-api/src/error.rs does: only audio_too_large can distinguish combined,
// duration, or recording-size limits, and only its exact messages qualify.
func AudioInputErrorKindFor(code string, message string) AudioInputErrorKind {
	if code != "audio_too_large" {
		return AudioInputRecording
	}
	message = strings.TrimSpace(message)
	switch message {
	case "The combined audio input is too large.":
		return AudioInputCombinedTooLarge
	case "The audio input is too long.":
		return AudioInputRecordingTooLong
	case "The audio input is too large.":
		return AudioInputRecording
	}
	if strings.HasPrefix(message, "Audio duration ") && strings.HasSuffix(message, ".") {
		inner := strings.TrimSuffix(strings.TrimPrefix(message, "Audio duration "), ".")
		if durationText, limitText, ok := strings.Cut(inner, " exceeds maximum duration of "); ok {
			duration, okDuration := positiveFiniteFloat(durationText)
			limit, okLimit := positiveFiniteFloat(limitText)
			if okDuration && okLimit && duration > limit {
				return AudioInputRecordingTooLong
			}
		}
	}
	if strings.HasPrefix(message, "Audio must be less than ") && strings.HasSuffix(message, " MB in size.") {
		inner := strings.TrimSuffix(strings.TrimPrefix(message, "Audio must be less than "), " MB in size.")
		if _, ok := positiveFiniteFloat(inner); ok {
			return AudioInputRecording
		}
	}
	return AudioInputUnknownSizeLimit
}

func positiveFiniteFloat(text string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0, false
	}
	return value, true
}

// NewCombinedTooLargeAudioError builds the terminal error used when an audio
// budget trim cannot be installed because automatic compaction is disabled.
func NewCombinedTooLargeAudioError(message string) *APIError {
	if strings.TrimSpace(message) == "" {
		message = "The combined audio input is too large."
	}
	return &APIError{
		Kind:                ErrorInvalidAudioInput,
		Message:             message,
		AudioValidationCode: "audio_too_large",
		AudioInputErrorKind: string(AudioInputCombinedTooLarge),
	}
}

type APIError struct {
	Kind    APIErrorKind `json:"kind"`
	Status  int          `json:"status,omitempty"`
	Message string       `json:"message,omitempty"`
	// UsageLimitWindowMinutes is the server-selected window responsible for a
	// usage-limit failure, when the response carried one. Rust #48174 preserves
	// it on UsageLimitReachedError and reports it in turn/compaction analytics;
	// other error kinds leave it unset.
	UsageLimitWindowMinutes *uint16 `json:"usageLimitWindowMinutes,omitempty"`
	// The remaining usage-limit evidence mirrors Rust's UsageLimitReachedError
	// fields (#48174). They select the recovery copy Rust renders for the
	// failure and are unset for every other error kind.
	UsageLimitPlanType             *string    `json:"usageLimitPlanType,omitempty"`
	UsageLimitResetsAt             *time.Time `json:"usageLimitResetsAt,omitempty"`
	UsageLimitLimitName            *string    `json:"usageLimitLimitName,omitempty"`
	UsageLimitPromoMessage         *string    `json:"usageLimitPromoMessage,omitempty"`
	UsageLimitRateLimitReachedType *string    `json:"usageLimitRateLimitReachedType,omitempty"`
	// Subreason is the producer-supplied diagnostic reason Rust keeps beside the
	// error kind (Rust #65356). It stays unset for every failure that does not
	// supply one.
	Subreason CodexErrorSubreason `json:"subreason,omitempty"`
	// Misalignment carries the optional public explanation and continuation
	// instruction for a misalignment policy block (Rust #40952). It is exposed
	// to live clients but never serialized into rollout storage.
	Misalignment *MisalignmentDetails `json:"-"`
	// AudioValidationCode keeps the provider code behind an invalid-audio
	// failure so the host can tell a per-recording rejection from a request-wide
	// size failure (Rust #59234 per_recording = code != "audio_too_large").
	AudioValidationCode string `json:"audioValidationCode,omitempty"`
	// AudioInputErrorKind is the exact scope classified from the code and
	// message (Rust AudioInputErrorKind).
	AudioInputErrorKind string `json:"audioInputErrorKind,omitempty"`
	// Delay is retained for compatibility. New code should use WithRetryDelay
	// and RetryDelay so retry metadata remains independent from error details.
	Delay time.Duration `json:"delay,omitempty"`

	details       *APIErrorDetails
	retryAfter    RetryAfter
	hasRetryAfter bool
}

type APIErrorDetails struct {
	Kind                           APIErrorKind
	Status                         int
	Message                        string
	Subreason                      CodexErrorSubreason
	UsageLimitWindowMinutes        *uint16
	UsageLimitPlanType             *string
	UsageLimitResetsAt             *time.Time
	UsageLimitLimitName            *string
	UsageLimitPromoMessage         *string
	UsageLimitRateLimitReachedType *string
}

// MisalignmentDetails mirrors the customer-facing misalignment block details
// supplied by the Responses API (Rust MisalignmentErrorDetails).
type MisalignmentDetails struct {
	ErrorType           *string            `json:"errorType,omitempty"`
	DetailedExplanation *string            `json:"detailedExplanation,omitempty"`
	Steer               *MisalignmentSteer `json:"steer,omitempty"`
	// ReviewTarget is the opaque server-issued block target (Rust #51217). Its
	// presence alone does not enable target-based continuation.
	ReviewTarget *string `json:"reviewTarget,omitempty"`
}

type MisalignmentSteer struct {
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	switch e.Kind {
	case ErrorTransport:
		// Rust's CodexErr::ConnectionFailed displays `Connection failed: {source}`,
		// where the source is the transport error.
		return "Connection failed: " + e.Message
	case ErrorAPI:
		return fmt.Sprintf("api error %d: %s", e.Status, e.Message)
	case ErrorStream:
		// Rust's CodexErrorDetails::Stream.
		return "stream disconnected before completion: " + e.Message
	case ErrorContextWindowExceeded:
		// Rust's CodexErrorDetails::ContextWindowExceeded. The iOS input-limit
		// classifier matches this message's ASCII prefix.
		return "Codex ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."
	case ErrorQuotaExceeded:
		return "Quota exceeded. Check your plan and billing details."
	case ErrorAPIKeySpendLimitExceeded:
		return "Your API key has reached its spend limit."
	case ErrorProjectSpendLimitExceeded:
		return "Your API project has reached its spend limit."
	case ErrorOrganizationSpendLimitExceeded:
		return "Your API organization has reached its spend limit."
	case ErrorGatewaySpendLimitExceeded:
		return e.Message
	case ErrorUsageNotIncluded:
		return "To use Codex with your ChatGPT plan, upgrade to Plus: https://chatgpt.com/explore/plus."
	case ErrorSessionBudgetExceeded:
		return "budget reached"
	case ErrorRetryable:
		// Rust maps ApiError::Retryable onto CodexErr::Stream, whose display is
		// the stream copy.
		return "stream disconnected before completion: " + e.Message
	case ErrorRateLimit:
		// Rust's CodexErr::UsageLimitReached displays only the usage-limit copy
		// (`#[error("{0}")]` over UsageLimitReachedError's Display), and the
		// app-server reports that string as the turn error message.
		return e.Message
	case ErrorInvalidRequest:
		// Rust's CodexErrorDetails::InvalidRequest(String) displays the message.
		return e.Message
	case ErrorInvalidPrompt:
		// Rust's CodexErrorDetails::InvalidPrompt displays the provider message.
		return e.Message
	case ErrorCyberPolicy:
		return e.Message
	case ErrorBioPolicy:
		return e.Message
	case ErrorMisalignmentPolicyViolation:
		return e.Message
	case ErrorRateLimitExceeded:
		return "rate limit exceeded: " + e.Message
	case ErrorServerOverloaded:
		return "Selected model is at capacity. Please try a different model."
	case ErrorPolicyCapacityUnavailable:
		return "Policy-restricted capacity is unavailable. Please try again later."
	case ErrorFlexUnavailable:
		// Rust's CodexErr display for CodexErrorDetails::FlexUnavailable.
		return "Flex capacity unavailable."
	case ErrorModelNotFound:
		// Rust's CodexErrorDetails::ModelNotFound displays the provider message
		// and falls back to the error code when it is blank.
		if strings.TrimSpace(e.Message) == "" {
			return "model_not_found"
		}
		return e.Message
	case ErrorInvalidAudioInput:
		// Rust's CodexErrorDetails::InvalidAudioInput displays the provider
		// message verbatim; classification supplies the fallback text.
		return e.Message
	case ErrorWorkspaceAccessDenied, ErrorAccessProgramNotEnabled, ErrorStrongSessionRequired, ErrorContentPolicyViolation, ErrorInferenceHookDenied:
		// Rust's CodexErrorDetails::WorkspaceAccessDenied,
		// AccessProgramNotEnabled and ContentPolicyViolation all display the
		// provider message verbatim, matching #[error("{0}")].
		return e.Message
	default:
		return e.Message
	}
}

func NewAPIErrorWithDetails(details APIErrorDetails) *APIError {
	return &APIError{
		Kind:                           details.Kind,
		Status:                         details.Status,
		Message:                        details.Message,
		Subreason:                      details.Subreason,
		UsageLimitWindowMinutes:        details.UsageLimitWindowMinutes,
		UsageLimitPlanType:             details.UsageLimitPlanType,
		UsageLimitResetsAt:             details.UsageLimitResetsAt,
		UsageLimitLimitName:            details.UsageLimitLimitName,
		UsageLimitPromoMessage:         details.UsageLimitPromoMessage,
		UsageLimitRateLimitReachedType: details.UsageLimitRateLimitReachedType,
		details:                        &details,
	}
}

func (e *APIError) Details() APIErrorDetails {
	if e == nil {
		return APIErrorDetails{}
	}
	if e.details != nil {
		return *e.details
	}
	return APIErrorDetails{
		Kind:                           e.Kind,
		Status:                         e.Status,
		Message:                        e.Message,
		Subreason:                      e.Subreason,
		UsageLimitWindowMinutes:        e.UsageLimitWindowMinutes,
		UsageLimitPlanType:             e.UsageLimitPlanType,
		UsageLimitResetsAt:             e.UsageLimitResetsAt,
		UsageLimitLimitName:            e.UsageLimitLimitName,
		UsageLimitPromoMessage:         e.UsageLimitPromoMessage,
		UsageLimitRateLimitReachedType: e.UsageLimitRateLimitReachedType,
	}
}

// ErrorSubreason returns the producer-supplied diagnostic reason, when the
// failure recorded one (Rust CodexErr::subreason).
func (e *APIError) ErrorSubreason() CodexErrorSubreason {
	if e == nil {
		return ""
	}
	if e.details != nil && e.details.Subreason != "" {
		return e.details.Subreason
	}
	return e.Subreason
}

// WithSubreason retains the producer-supplied diagnostic reason (Rust
// CodexErr::with_subreason).
func (e *APIError) WithSubreason(subreason CodexErrorSubreason) *APIError {
	if e != nil {
		e.Subreason = subreason
		if e.details != nil {
			e.details.Subreason = subreason
		}
	}
	return e
}

func (e *APIError) WithRetryDelay(delay time.Duration) *APIError {
	if e != nil && delay >= 0 {
		if retryAfter, ok := NewRetryAfter(delay); ok {
			e.retryAfter = retryAfter
			e.hasRetryAfter = true
		}
	}
	return e
}

// WithRetryAfter retains an already captured server deadline.
func (e *APIError) WithRetryAfter(retryAfter RetryAfter) *APIError {
	if e != nil {
		e.retryAfter = retryAfter
		e.hasRetryAfter = true
	}
	return e
}

// RequestedRetryAfter returns the captured server deadline.
func (e *APIError) RequestedRetryAfter() (RetryAfter, bool) {
	if e == nil {
		return RetryAfter{}, false
	}
	if e.hasRetryAfter {
		return e.retryAfter, true
	}
	if e.Delay > 0 {
		if retryAfter, ok := NewRetryAfter(e.Delay); ok {
			return retryAfter, true
		}
	}
	return RetryAfter{}, false
}

func (e *APIError) RequestedRetryDelay() (time.Duration, bool) {
	retryAfter, ok := e.RequestedRetryAfter()
	if !ok {
		return 0, false
	}
	return retryAfter.RemainingDelay(), true
}

type retryDelayProvider interface {
	RequestedRetryDelay() (time.Duration, bool)
}

type retryAfterProvider interface {
	RequestedRetryAfter() (RetryAfter, bool)
}

// RetryAfterInfo returns the captured server deadline from the first wrapped
// error that carries one.
func RetryAfterInfo(err error) (RetryAfter, bool) {
	for err != nil {
		if provider, ok := err.(retryAfterProvider); ok {
			return provider.RequestedRetryAfter()
		}
		type unwrapper interface{ Unwrap() error }
		wrapped, ok := err.(unwrapper)
		if !ok {
			return RetryAfter{}, false
		}
		err = wrapped.Unwrap()
	}
	return RetryAfter{}, false
}

func RetryDelayInfo(err error) (time.Duration, bool) {
	if retryAfter, ok := RetryAfterInfo(err); ok {
		return retryAfter.RemainingDelay(), true
	}
	for err != nil {
		if provider, ok := err.(retryDelayProvider); ok {
			return provider.RequestedRetryDelay()
		}
		type unwrapper interface{ Unwrap() error }
		wrapped, ok := err.(unwrapper)
		if !ok {
			return 0, false
		}
		err = wrapped.Unwrap()
	}
	return 0, false
}

func RetryDelay(err error) time.Duration {
	delay, _ := RetryDelayInfo(err)
	return delay
}

func NewAPIError(status int, message string) *APIError {
	return NewAPIErrorWithDetails(APIErrorDetails{Kind: ErrorAPI, Status: status, Message: message})
}

func NewRateLimitError(message string) *APIError {
	return NewAPIErrorWithDetails(APIErrorDetails{Kind: ErrorRateLimit, Message: message})
}
