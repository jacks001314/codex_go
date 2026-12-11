package appserver

import (
	"errors"
	"net/http"
	"time"

	"codex_go/codexapi"
	"codex_go/model"
)

// terminalRetryDeadlineFormat is Rust #66969's `%Y-%m-%d %H:%M:%S UTC`
// rendering of the absolute retry deadline.
const terminalRetryDeadlineFormat = "2006-01-02 15:04:05 UTC"

// terminalRetryFallbackAdvice is Rust #66969's advice for a terminal rate limit
// that arrived without usable retry timing.
const terminalRetryFallbackAdvice = ". Try again later. If this keeps happening, check your provider's rate limits."

// terminalTurnErrorMessage ports Rust #66969's `terminal_error_event`: when a
// provider's HTTP 429 ends the request, the retry-limit error alone does not
// tell the user when to try again, so the message gains retry guidance. The
// guidance lives in the message (not in the rendering) because the error is
// replayed from history on resume, which is also why the deadline is absolute.
func terminalTurnErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if !terminalRateLimitError(err) {
		return message
	}
	if deadline, ok := terminalRetryDeadline(err); ok {
		return message + ". Try again at " + deadline.Format(terminalRetryDeadlineFormat) + "."
	}
	return message + terminalRetryFallbackAdvice
}

// terminalRateLimitError reports Rust's `CodexErrorDetails::RetryLimit` carrying
// a 429. Go models that carrier as the retryable kind with the provider status
// attached; a 429 the Responses endpoint returns without a recognized
// usage-limit body stays an unexpected-status response, which Rust folds into
// the same retry-limit error, so both shapes count.
func terminalRateLimitError(err error) bool {
	var apiErr *codexapi.APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		details := apiErr.Details()
		return details.Kind == codexapi.ErrorRetryable && details.Status == http.StatusTooManyRequests
	}
	var responsesErr *model.ResponsesAPIError
	if errors.As(err, &responsesErr) && responsesErr != nil {
		return responsesErr.StatusCode == http.StatusTooManyRequests
	}
	return false
}

// terminalRetryDeadline returns the absolute UTC deadline Rust shows, rounded up
// to the next whole second. Expired advice is not usable: Rust filters a zero
// delay and falls back to the generic advice.
func terminalRetryDeadline(err error) (time.Time, bool) {
	retryAfter, ok := codexapi.RetryAfterInfo(err)
	if !ok || retryAfter.RemainingDelay() <= 0 {
		return time.Time{}, false
	}
	return roundUpToWholeSecond(retryAfter.Deadline().UTC()), true
}

// roundUpToWholeSecond mirrors Rust's `duration_round_up(TimeDelta::seconds(1))`.
func roundUpToWholeSecond(value time.Time) time.Time {
	truncated := value.Truncate(time.Second)
	if truncated.Equal(value) {
		return truncated
	}
	return truncated.Add(time.Second)
}
