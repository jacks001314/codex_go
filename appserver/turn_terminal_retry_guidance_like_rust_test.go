package appserver

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// Rust #66969 (618c41b905) adds retry guidance to terminal 429 errors: the
// retry-limit error alone does not tell the user when to try again, and the
// message is replayed on resume, so a usable retry delay becomes an absolute UTC
// deadline and a missing one becomes generic advice.
func TestTerminalRateLimitErrorCarriesRetryGuidanceLikeRust(t *testing.T) {
	// A sub-second remainder must round up, matching Rust's
	// `duration_round_up(TimeDelta::seconds(1))`.
	deadline := time.Now().UTC().Add(60 * time.Second).Truncate(time.Second).Add(400 * time.Millisecond)
	withAdvice := (&codexapi.APIError{
		Kind:    codexapi.ErrorRetryable,
		Status:  http.StatusTooManyRequests,
		Message: "Rate limit reached.",
	}).WithRetryAfter(codexapi.NewRetryAfterAt(deadline))
	message := terminalTurnErrorMessage(withAdvice)
	wantSuffix := ". Try again at " + deadline.Truncate(time.Second).Add(time.Second).Format(terminalRetryDeadlineFormat) + "."
	if !strings.HasSuffix(message, wantSuffix) {
		t.Fatalf("terminal 429 message = %q, want suffix %q", message, wantSuffix)
	}
	if !strings.HasPrefix(message, withAdvice.Error()) {
		t.Fatalf("terminal 429 message = %q, want the original error text %q", message, withAdvice.Error())
	}

	// Expired advice stays valid advice for retries, but it cannot name a future
	// deadline, so Rust falls back to the generic guidance.
	expired := (&codexapi.APIError{
		Kind:    codexapi.ErrorRetryable,
		Status:  http.StatusTooManyRequests,
		Message: "Rate limit reached.",
	}).WithRetryAfter(codexapi.NewRetryAfterAt(time.Now().UTC().Add(-2 * time.Second)))
	if got := terminalTurnErrorMessage(expired); !strings.HasSuffix(got, terminalRetryFallbackAdvice) {
		t.Fatalf("expired advice message = %q, want suffix %q", got, terminalRetryFallbackAdvice)
	}

	// A 429 the Responses endpoint returns without a recognizable usage-limit
	// body is Rust's retry-limit error without retry timing (the WebSocket case).
	noTiming := &model.ResponsesAPIError{StatusCode: http.StatusTooManyRequests, Message: "rate limited"}
	if got := terminalTurnErrorMessage(noTiming); !strings.HasSuffix(got, terminalRetryFallbackAdvice) {
		t.Fatalf("429 without timing message = %q, want suffix %q", got, terminalRetryFallbackAdvice)
	}

	// Only a retry-limit 429 gains advice: other kinds that also arrive with a
	// 429 (a usage limit, an overload) keep their own copy, and a non-429 status
	// is never a rate limit.
	for _, unchanged := range []error{
		&codexapi.APIError{Kind: codexapi.ErrorRateLimit, Status: http.StatusTooManyRequests, Message: "usage limit"},
		&codexapi.APIError{Kind: codexapi.ErrorRetryable, Status: http.StatusInternalServerError, Message: "boom"},
		&model.ResponsesAPIError{StatusCode: http.StatusServiceUnavailable, Message: "unavailable"},
		&codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Status: http.StatusTooManyRequests, Message: "at capacity"},
	} {
		if got := terminalTurnErrorMessage(unchanged); got != unchanged.Error() {
			t.Fatalf("message for %#v = %q, want %q", unchanged, got, unchanged.Error())
		}
	}

	if got := terminalTurnErrorMessage(nil); got != "" {
		t.Fatalf("nil error message = %q, want empty", got)
	}
}

// A failed turn publishes and persists the guided message, so an interrupted
// turn resumed later replays the same advice.
func TestTerminalRateLimitTurnErrorNotificationCarriesRetryGuidanceLikeRust(t *testing.T) {
	router, threadID, sink := newTerminalRateLimitRouter(t)
	started, err := router.requireTurns().Start(&turn.TurnStartParams{ThreadID: threadID, Originator: "test"})
	if err != nil {
		t.Fatalf("turn start: %v", err)
	}
	turnID := strings.TrimSpace(started.Turn.ID)
	deadline := time.Now().UTC().Add(90 * time.Second)
	rateLimit := (&codexapi.APIError{
		Kind:    codexapi.ErrorRetryable,
		Status:  http.StatusTooManyRequests,
		Message: "Rate limit reached.",
	}).WithRetryAfter(codexapi.NewRetryAfterAt(deadline))

	router.finishTurnWithError(threadID, turnID, time.Now().Add(-time.Second).UnixMilli(), rateLimit)

	var failure *ErrorNotification
	for _, notification := range sink.List() {
		if notification.Method != NotificationError {
			continue
		}
		params, ok := notification.Params.(*ErrorNotification)
		if !ok || params == nil {
			continue
		}
		failure = params
	}
	if failure == nil {
		t.Fatalf("no error notification for the failed turn: %+v", sink.List())
	}
	wantSuffix := ". Try again at " + roundUpToWholeSecond(deadline).Format(terminalRetryDeadlineFormat) + "."
	if !strings.HasSuffix(failure.Error.Message, wantSuffix) {
		t.Fatalf("failure message = %q, want suffix %q", failure.Error.Message, wantSuffix)
	}
	if failure.WillRetry {
		t.Fatalf("failure = %#v, want a terminal failure", failure)
	}
}

func newTerminalRateLimitRouter(t *testing.T) (*RuntimeRouter, string, *NotificationBuffer) {
	t.Helper()
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(t.TempDir())),
		Turns:        turn.NewTurnService(),
		Agent:        newRecordingRuntimeAgent("ok"),
		ThreadStatus: NewThreadStatusManager(),
		Models:       model.NewModelService(nil),
		Config:       config.NewConfigService(t.TempDir()),
	})
	router.SetNotificationSink(sink)
	t.Cleanup(func() { _ = router.Close() })
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if start.Error != nil {
		t.Fatalf("thread/start error: %+v", start.Error)
	}
	return router, start.Result.(*ThreadStartResponse).Thread.ID, sink
}
