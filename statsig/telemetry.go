package statsig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"codex_go/metrics"
	"codex_go/network"
	"codex_go/runtimeauth"
)

const (
	statsigUpdateCountMetric    = "codex.statsig.update.count"
	statsigUpdateDurationMetric = "codex.statsig.update.duration"
)

// statsigHTTPError preserves the response status without retaining a response
// body or URL. Rust #65760 walks the error chain for StatusCode in exactly the
// same way when it labels failed bootstrap and refresh updates.
type statsigHTTPError struct {
	status     int
	statusText string
}

func (e *statsigHTTPError) Error() string {
	if e == nil {
		return "Statsig request failed"
	}
	if e.statusText != "" {
		return "Statsig request returned " + e.statusText
	}
	return fmt.Sprintf("Statsig request returned HTTP %d", e.status)
}

// statsigTransportError marks a request failure after url.Error has been
// stripped, keeping endpoint credentials out of logs while retaining the
// structured cause for timeout and policy classification.
type statsigTransportError struct{ err error }

func (e *statsigTransportError) Error() string {
	if e == nil || e.err == nil {
		return "send Statsig request failed"
	}
	return "send Statsig request: " + e.err.Error()
}

func (e *statsigTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type statsigInvalidResponseError struct {
	message string
	err     error
}

func (e *statsigInvalidResponseError) Error() string {
	if e == nil || e.message == "" {
		return "invalid Statsig response"
	}
	return e.message
}

func (e *statsigInvalidResponseError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func classifyStatsigUpdateFailure(err error) (string, int) {
	if err == nil {
		return "", 0
	}
	if network.IsPolicyError(err) {
		return "policy", 0
	}
	var registration *runtimeauth.RegistrationError
	if errors.As(err, &registration) {
		return "auth", registration.Status
	}
	for _, authErr := range []error{
		runtimeauth.ErrUnavailable,
		runtimeauth.ErrUnsupported,
		runtimeauth.ErrUnsupportedResourceSelect,
		runtimeauth.ErrChanged,
		runtimeauth.ErrRefreshFailed,
		runtimeauth.ErrKeyGeneration,
		runtimeauth.ErrInvalidEndpoint,
		runtimeauth.ErrInvalidRequest,
		runtimeauth.ErrTransport,
		runtimeauth.ErrInvalidResponse,
	} {
		if errors.Is(err, authErr) {
			return "auth", 0
		}
	}
	var statusErr *statsigHTTPError
	if errors.As(err, &statusErr) {
		return "http", statusErr.status
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", 0
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", 0
	}
	var transportErr *statsigTransportError
	if errors.As(err, &transportErr) {
		return "network", 0
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return "invalid_response", 0
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return "invalid_response", 0
	}
	var invalidResponse *statsigInvalidResponseError
	if errors.As(err, &invalidResponse) {
		return "invalid_response", 0
	}
	if errors.Is(err, errNoEvaluationUpdates) {
		return "no_values", 0
	}
	if errors.Is(err, errStatsigWaitingForAuth) {
		// Rust #67338 labels the deferred credential path waiting_auth rather
		// than a generic failure so it is distinguishable from a real error.
		return "waiting_auth", 0
	}
	return "other", 0
}

func recordStatsigUpdate(operation string, duration time.Duration, err error) {
	category, status := classifyStatsigUpdateFailure(err)
	result := "success"
	if category == "timeout" {
		result = "timeout"
	} else if err != nil {
		result = "error"
	}
	tags := map[string]string{
		"operation":        operation,
		"result":           result,
		"failure_category": "none",
	}
	if err != nil {
		tags["failure_category"] = category
		tags["http_status"] = "none"
		if status > 0 {
			tags["http_status"] = strconv.Itoa(status)
		}
	}
	metrics.Counter(statsigUpdateCountMetric, 1, tags)
	metrics.RecordDuration(statsigUpdateDurationMetric, duration, tags)
}
