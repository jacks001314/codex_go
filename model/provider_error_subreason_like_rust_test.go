package model

import (
	"errors"
	"net/http"
	"testing"

	"codex_go/codexapi"
)

// Rust #65356: a matching HTTP 400 model-not-found error carries the
// `model_not_in_accessible_catalog` subreason. Other statuses, a blank
// subreason and every other provider code keep none.
func TestResponsesHTTPErrorRecordsModelNotFoundSubreasonLikeRust(t *testing.T) {
	body := []byte(`{"error":{"code":"model_not_found","message":"The model does not exist","subreason":"model_not_in_accessible_catalog"}}`)
	err := responsesHTTPError("OpenAI", http.StatusBadRequest, http.Header{}, body)
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		t.Fatalf("error = %#v, want an API error", err)
	}
	if apiErr.Kind != codexapi.ErrorModelNotFound {
		t.Fatalf("kind = %q, want modelNotFound", apiErr.Kind)
	}
	if got := apiErr.ErrorSubreason(); got != codexapi.SubreasonModelNotInAccessibleCatalog {
		t.Fatalf("subreason = %q, want model_not_in_accessible_catalog", got)
	}
	// The analytics path reads Details(), so the snapshot has to carry it too.
	if got := apiErr.Details().Subreason; got != codexapi.SubreasonModelNotInAccessibleCatalog {
		t.Fatalf("details subreason = %q, want model_not_in_accessible_catalog", got)
	}

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "other status keeps no subreason",
			status: http.StatusNotFound,
			body:   string(body),
		},
		{
			name:   "missing subreason keeps none",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"model_not_found","message":"The model does not exist"}}`,
		},
		{
			name:   "unknown subreason keeps none",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"model_not_found","message":"The model does not exist","subreason":"other_reason"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := responsesHTTPError("OpenAI", tc.status, http.Header{}, []byte(tc.body))
			var apiErr *codexapi.APIError
			if !errors.As(err, &apiErr) || apiErr == nil {
				t.Fatalf("error = %#v, want an API error", err)
			}
			if got := apiErr.ErrorSubreason(); got != "" {
				t.Fatalf("subreason = %q, want none", got)
			}
		})
	}
}

// Rust #65356: a 400 invalid-request error whose provider code is
// `unsupported_value` keeps that subreason on the InvalidRequest it maps to, so
// turn analytics can separate it from other invalid requests.
func TestResponsesHTTPErrorRecordsUnsupportedValueSubreasonLikeRust(t *testing.T) {
	body := []byte(`{"error":{"type":"invalid_request_error","code":"unsupported_value","param":"reasoning.effort","message":"Unsupported value for reasoning.effort"}}`)
	err := responsesHTTPError("OpenAI", http.StatusBadRequest, http.Header{}, body)
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		t.Fatalf("error = %#v, want an API error", err)
	}
	if apiErr.Kind != codexapi.ErrorInvalidRequest {
		t.Fatalf("kind = %q, want invalidRequest", apiErr.Kind)
	}
	if got := apiErr.Details().Subreason; got != codexapi.SubreasonUnsupportedValue {
		t.Fatalf("subreason = %q, want unsupported_value", got)
	}
	// Rust keeps body_text as the InvalidRequest message.
	if apiErr.Message != string(body) {
		t.Fatalf("message = %q, want the response body", apiErr.Message)
	}

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "other provider code keeps none",
			status: http.StatusBadRequest,
			body:   `{"error":{"type":"invalid_request_error","code":"other_code","message":"nope"}}`,
		},
		{
			name:   "other provider type keeps none",
			status: http.StatusBadRequest,
			body:   `{"error":{"type":"server_error","code":"unsupported_value","message":"nope"}}`,
		},
		{
			name:   "other status keeps none",
			status: http.StatusUnprocessableEntity,
			body:   string(body),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := responsesHTTPError("OpenAI", tc.status, http.Header{}, []byte(tc.body))
			var apiErr *codexapi.APIError
			if errors.As(err, &apiErr) && apiErr != nil && apiErr.ErrorSubreason() != "" {
				t.Fatalf("subreason = %q, want none", apiErr.ErrorSubreason())
			}
		})
	}
}

// Rust #65356: a route-specific 429 that is not a usage limit becomes the
// retry-limit carrier with the route_rate_limit_exceeded reason, and keeps
// Retry-After so the request can recover.
func TestResponsesHTTPErrorRecordsRouteRateLimitSubreasonLikeRust(t *testing.T) {
	body := []byte(`{"error":{"code":"route_rate_limit_exceeded","message":"Too many requests for this route"}}`)
	err := responsesHTTPError("OpenAI", http.StatusTooManyRequests, http.Header{}, body)
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		t.Fatalf("error = %#v, want an API error", err)
	}
	if apiErr.Kind != codexapi.ErrorRetryable || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("kind=%q status=%d, want retryable 429", apiErr.Kind, apiErr.Status)
	}
	if got := apiErr.Details().Subreason; got != codexapi.SubreasonRouteRateLimitExceeded {
		t.Fatalf("subreason = %q, want route_rate_limit_exceeded", got)
	}
	// Rust's RetryLimit is RetryPolicy::ServerDirected, so a headerless 429 stays
	// terminal while a Retry-After keeps it retryable.
	if isRetryableResponsesStreamError(err) {
		t.Fatalf("headerless route rate limit must not retry")
	}
	withAdvice := responsesHTTPError("OpenAI", http.StatusTooManyRequests, http.Header{"Retry-After": []string{"7"}}, body)
	if !isRetryableResponsesStreamError(withAdvice) {
		t.Fatalf("route rate limit with Retry-After must retry")
	}
	if _, ok := codexapi.RetryDelayInfo(withAdvice); !ok {
		t.Fatalf("route rate limit must keep its Retry-After advice")
	}

	// A 429 the provider does not name as a route limit keeps no subreason.
	plain := responsesHTTPError("OpenAI", http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"code":"other_limit","message":"nope"}}`))
	var plainErr *codexapi.APIError
	if errors.As(plain, &plainErr) && plainErr != nil && plainErr.ErrorSubreason() != "" {
		t.Fatalf("subreason = %q, want none", plainErr.ErrorSubreason())
	}
}

// Rust #65356: a wrapped WebSocket 400 invalid_request_error carrying the
// unsupported_value provider code keeps that reason, while an untyped wrapped
// 400 keeps the pre-existing generic handling.
func TestWebsocketErrorEventRecordsUnsupportedValueSubreasonLikeRust(t *testing.T) {
	event := map[string]any{
		"type":   "error",
		"status": float64(http.StatusBadRequest),
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    "unsupported_value",
			"param":   "reasoning.effort",
			"message": "Unsupported value for reasoning.effort",
		},
	}
	apiErr := websocketErrorEventAPIError(event)
	if apiErr == nil {
		t.Fatalf("error = nil, want an API error")
	}
	if apiErr.Kind != codexapi.ErrorInvalidRequest || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("kind=%q status=%d, want invalidRequest 400", apiErr.Kind, apiErr.Status)
	}
	if got := apiErr.Details().Subreason; got != codexapi.SubreasonUnsupportedValue {
		t.Fatalf("subreason = %q, want unsupported_value", got)
	}

	untyped := map[string]any{
		"type":   "error",
		"status": float64(http.StatusBadRequest),
		"error":  map[string]any{"type": "invalid_request_error", "message": "Model does not support image inputs"},
	}
	if got := websocketErrorEventAPIError(untyped); got != nil {
		t.Fatalf("untyped wrapped 400 = %#v, want the generic handling", got)
	}
}
