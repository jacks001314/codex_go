package model

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"codex_go/codexapi"
)

// TestShouldReportFirstWebsocketRetryRequiresALongServerWaitLikeRust ports Rust
// #65572's `first_websocket_rate_limit_notice_requires_a_long_sampling_delay`:
// only a server-directed Retry-After of at least ten seconds on an overload or
// HTTP 429 makes a first reconnect worth announcing.
func TestShouldReportFirstWebsocketRetryRequiresALongServerWaitLikeRust(t *testing.T) {
	limit := func(status int) *codexapi.APIError {
		return &codexapi.APIError{Kind: codexapi.ErrorRetryable, Status: status}
	}
	delay := 10 * time.Second
	advice, ok := codexapi.NewRetryAfter(delay)
	if !ok {
		t.Fatal("NewRetryAfter() rejected a valid delay")
	}
	rateLimited := limit(http.StatusTooManyRequests)
	if shouldReportFirstWebsocketRetry(rateLimited, delay) {
		t.Fatal("a headerless HTTP 429 reported the first reconnect")
	}
	withAdvice := rateLimited.WithRetryAfter(advice)
	if !shouldReportFirstWebsocketRetry(withAdvice, delay) {
		t.Fatal("an HTTP 429 with a ten-second Retry-After was not reported")
	}
	if shouldReportFirstWebsocketRetry(withAdvice, delay-time.Millisecond) {
		t.Fatal("a wait below ten seconds was reported")
	}
	overloaded := (&codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Status: http.StatusServiceUnavailable}).WithRetryAfter(advice)
	if !shouldReportFirstWebsocketRetry(overloaded, delay) {
		t.Fatal("an overload with a ten-second Retry-After was not reported")
	}
	for name, other := range map[string]error{
		"service unavailable": limit(http.StatusServiceUnavailable).WithRetryAfter(advice),
		"quota exceeded":      (&codexapi.APIError{Kind: codexapi.ErrorQuotaExceeded}).WithRetryAfter(advice),
	} {
		if shouldReportFirstWebsocketRetry(other, delay) {
			t.Fatalf("%s reported the first reconnect", name)
		}
	}
	// The remaining advice shrinks with time, so a wait that has already
	// elapsed is no longer long enough to report.
	immediate, ok := codexapi.NewRetryAfter(0)
	if !ok {
		t.Fatal("NewRetryAfter(0) rejected an expired deadline")
	}
	elapsed := rateLimited.WithRetryAfter(immediate)
	if shouldReportFirstWebsocketRetry(elapsed, codexapi.RetryDelay(elapsed)) {
		t.Fatal("an elapsed Retry-After reported the first reconnect")
	}
}

// TestRunStreamingSuppressesQuickFirstWebsocketRetryLikeRust covers the release
// behavior: a first reconnect on the WebSocket transport stays quiet for a short
// server-directed wait, while the same failure without WebSockets is reported.
func TestRunStreamingSuppressesQuickFirstWebsocketRetryLikeRust(t *testing.T) {
	shortWait := func() error {
		advice, ok := codexapi.NewRetryAfter(time.Second)
		if !ok {
			t.Fatal("NewRetryAfter() rejected a valid delay")
		}
		return (&codexapi.APIError{Kind: codexapi.ErrorRetryable, Status: http.StatusTooManyRequests}).WithRetryAfter(advice)
	}
	run := func(websockets bool) []ResponsesStreamEvent {
		var events []ResponsesStreamEvent
		runner := &ResponsesAgentRunner{
			SupportsWebsockets: websockets,
			Provider: &APIProvider{
				Name:              "OpenAI",
				StreamMaxRetries:  1,
				StreamIdleTimeout: 30 * time.Second,
			},
			HTTPClient: connectionRetryHTTPDoer(func(*http.Request) (*http.Response, error) {
				return nil, shortWait()
			}),
			StreamHandler: func(event *ResponsesStreamEvent) {
				if event.Kind == ResponsesStreamEventRetrying {
					events = append(events, *event)
				}
			},
		}
		if _, err := runner.runStreaming(context.Background(), &AgentRequest{ThreadID: "thread-first-retry", TurnID: "turn-first-retry"}, &responsesAgentRequest{Stream: true}); err == nil {
			t.Fatal("runStreaming() error = nil, want the exhausted retry budget")
		}
		return events
	}

	if events := run(true); len(events) != 0 {
		t.Fatalf("websocket retry events = %+v, want the first reconnect suppressed", events)
	}
	reported := run(false)
	if len(reported) != 1 || reported[0].RetryAttempt != 1 || reported[0].RetryHTTPStatus == nil || *reported[0].RetryHTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("non-websocket retry events = %+v, want the first reconnect reported", reported)
	}
	if reported[0].RetryServerOverloaded {
		t.Fatal("a rate-limited reconnect marked the notice as a typed overload")
	}
}

// TestRunStreamingReportsLaterWebsocketRetriesLikeRust keeps the suppression
// scoped to the first reconnect: a second failure is always announced.
func TestRunStreamingReportsLaterWebsocketRetriesLikeRust(t *testing.T) {
	var attempts int
	var events []ResponsesStreamEvent
	advice, ok := codexapi.NewRetryAfter(time.Second)
	if !ok {
		t.Fatal("NewRetryAfter() rejected a valid delay")
	}
	runner := &ResponsesAgentRunner{
		SupportsWebsockets: true,
		Provider: &APIProvider{
			Name:              "OpenAI",
			StreamMaxRetries:  2,
			StreamIdleTimeout: 30 * time.Second,
		},
		HTTPClient: connectionRetryHTTPDoer(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, (&codexapi.APIError{Kind: codexapi.ErrorRetryable, Status: http.StatusTooManyRequests}).WithRetryAfter(advice)
		}),
		StreamHandler: func(event *ResponsesStreamEvent) {
			if event.Kind == ResponsesStreamEventRetrying {
				events = append(events, *event)
			}
		},
	}
	if _, err := runner.runStreaming(context.Background(), &AgentRequest{ThreadID: "thread-later-retry", TurnID: "turn-later-retry"}, &responsesAgentRequest{Stream: true}); err == nil {
		t.Fatal("runStreaming() error = nil, want the exhausted retry budget")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want the initial attempt and both retries", attempts)
	}
	if len(events) != 1 || events[0].RetryAttempt != 2 {
		t.Fatalf("retry events = %+v, want only the second reconnect", events)
	}
}

// TestRunStreamingLongOverloadWaitMarksTypedNoticeLikeRust covers the long-wait
// exception: the first reconnect is announced and keeps its typed overload so
// the app server can report a busy server instead of a dropped stream.
func TestRunStreamingLongOverloadWaitMarksTypedNoticeLikeRust(t *testing.T) {
	advice, ok := codexapi.NewRetryAfter(10 * time.Second)
	if !ok {
		t.Fatal("NewRetryAfter() rejected a valid delay")
	}
	overloaded := (&codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Status: http.StatusServiceUnavailable}).WithRetryAfter(advice)
	if got := shouldReportFirstWebsocketRetry(overloaded, codexapi.RetryDelay(overloaded)); got != true {
		t.Fatalf("shouldReportFirstWebsocketRetry() = %v, want the long overload wait reported", got)
	}
	if !responsesStreamErrorIsServerOverloaded(overloaded) {
		t.Fatal("responsesStreamErrorIsServerOverloaded() = false for a typed overload")
	}
	if responsesStreamErrorIsServerOverloaded(&url.Error{Op: "Post", Err: errors.New("boom")}) {
		t.Fatal("responsesStreamErrorIsServerOverloaded() = true for a plain transport error")
	}
}
