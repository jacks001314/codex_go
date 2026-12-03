package appserver

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

// Rust #65356: analytics record a provider subreason only when it explains the
// turn's terminal failure.
func TestTurnAnalyticsErrorFieldsRecordProviderSubreasonLikeRust(t *testing.T) {
	matched := turnAnalyticsErrorFieldsFromAPIError(&codexapi.APIError{
		Kind:      codexapi.ErrorModelNotFound,
		Status:    http.StatusBadRequest,
		Message:   "The model does not exist",
		Subreason: codexapi.SubreasonModelNotInAccessibleCatalog,
	})
	if matched.TurnError != "modelNotFound" {
		t.Fatalf("codex error info = %q, want modelNotFound", matched.TurnError)
	}
	if matched.Subreason == nil || *matched.Subreason != "model_not_in_accessible_catalog" {
		t.Fatalf("subreason = %#v, want model_not_in_accessible_catalog", matched.Subreason)
	}

	// A subreason that does not explain this failure is dropped.
	mismatched := turnAnalyticsErrorFieldsFromAPIError(&codexapi.APIError{
		Kind:      codexapi.ErrorModelNotFound,
		Status:    http.StatusBadRequest,
		Message:   "The model does not exist",
		Subreason: codexapi.SubreasonUnsupportedValue,
	})
	if mismatched.Subreason != nil {
		t.Fatalf("mismatched subreason = %q, want none", *mismatched.Subreason)
	}
	if got := turnAnalyticsErrorFieldsFromAPIError(nil); got.Subreason != nil {
		t.Fatalf("nil error subreason = %q, want none", *got.Subreason)
	}
	wrapped := turnAnalyticsErrorFieldsFromError(fmt.Errorf("turn failed: %w", &codexapi.APIError{
		Kind:      codexapi.ErrorModelNotFound,
		Status:    http.StatusBadRequest,
		Message:   "The model does not exist",
		Subreason: codexapi.SubreasonModelNotInAccessibleCatalog,
	}))
	if wrapped.Subreason == nil || *wrapped.Subreason != "model_not_in_accessible_catalog" {
		t.Fatalf("wrapped subreason = %#v, want model_not_in_accessible_catalog", wrapped.Subreason)
	}
}

// TestTurnErrorSubreasonMatchesRustReducer pins the three arms of Rust's
// reducer match, including the `other` arm that the unsupported-value producer
// needs and the 429 requirement of the route rate-limit arm.
func TestTurnErrorSubreasonMatchesRustReducer(t *testing.T) {
	tooManyRequests := uint16(http.StatusTooManyRequests)
	internalServerError := uint16(http.StatusInternalServerError)
	for _, tc := range []struct {
		name      string
		info      CodexErrorInfo
		status    *uint16
		subreason codexapi.CodexErrorSubreason
		want      string
	}{
		{
			name:      "model not in accessible catalog",
			info:      "modelNotFound",
			subreason: codexapi.SubreasonModelNotInAccessibleCatalog,
			want:      "model_not_in_accessible_catalog",
		},
		{
			name:      "unsupported value under other",
			info:      "other",
			subreason: codexapi.SubreasonUnsupportedValue,
			want:      "unsupported_value",
		},
		{
			name:      "route rate limit under a 429",
			info:      "responseTooManyFailedAttempts",
			status:    &tooManyRequests,
			subreason: codexapi.SubreasonRouteRateLimitExceeded,
			want:      "route_rate_limit_exceeded",
		},
		{
			// The shape the retry-limit carrier actually produces.
			name:      "route rate limit under the carrying 429 object",
			info:      codexErrorInfoWithHTTPStatus("responseTooManyFailedAttempts", &tooManyRequests),
			status:    &tooManyRequests,
			subreason: codexapi.SubreasonRouteRateLimitExceeded,
			want:      "route_rate_limit_exceeded",
		},
		{
			name:      "route rate limit under the carrying 500 object",
			info:      codexErrorInfoWithHTTPStatus("responseTooManyFailedAttempts", &internalServerError),
			status:    &internalServerError,
			subreason: codexapi.SubreasonRouteRateLimitExceeded,
		},
		{
			name:      "model not found under a carrying object",
			info:      codexErrorInfoWithHTTPStatus("modelNotFound", &tooManyRequests),
			status:    &tooManyRequests,
			subreason: codexapi.SubreasonModelNotInAccessibleCatalog,
		},
		{
			name:      "route rate limit without a 429",
			info:      "responseTooManyFailedAttempts",
			status:    &internalServerError,
			subreason: codexapi.SubreasonRouteRateLimitExceeded,
		},
		{
			name:      "route rate limit without a status",
			info:      "responseTooManyFailedAttempts",
			subreason: codexapi.SubreasonRouteRateLimitExceeded,
		},
		{
			name:      "unsupported value under another kind",
			info:      "badRequest",
			subreason: codexapi.SubreasonUnsupportedValue,
		},
		{
			name: "no subreason",
			info: "modelNotFound",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := turnErrorSubreason(tc.info, tc.status, tc.subreason)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("subreason = %q, want none", *got)
			case tc.want != "" && (got == nil || *got != tc.want):
				t.Fatalf("subreason = %#v, want %q", got, tc.want)
			}
		})
	}
}

// TestRuntimeRouterTurnAnalyticsRecordsProviderSubreasonLikeRust checks that a
// terminal model-not-found failure reaches the analytics event with its
// subreason.
func TestRuntimeRouterTurnAnalyticsRecordsProviderSubreasonLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-5\"\n"), 0o600); err != nil {
		t.Fatalf("write config error = %v", err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	analyticsSink := newRecordingTurnEventSink()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		Agent: &apiErrorRuntimeAgent{err: &codexapi.APIError{
			Kind:      codexapi.ErrorModelNotFound,
			Status:    http.StatusBadRequest,
			Message:   "The model does not exist",
			Subreason: codexapi.SubreasonModelNotInAccessibleCatalog,
		}},
		ThreadStatus: NewThreadStatusManager(),
		Analytics:    analyticsSink,
		DefaultCWD:   t.TempDir(),
	})
	router.SetNotificationSink(sink)

	initialize := requestWithParams(t, IntID(1), MethodInitialize, InitializeParams{
		ClientInfo: ClientInfo{Name: "codex-tui", Version: "1.2.3"},
	})
	initialize.ConnectionID = "conn-subreason-analytics"
	if response := router.Handle(initialize); response.Error != nil {
		t.Fatalf("initialize error: %+v", response.Error)
	}
	threadStart := router.Handle(requestWithParams(t, IntID(2), MethodThreadStart, ThreadStartParams{
		CWD: t.TempDir(),
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := requestWithParams(t, IntID(3), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "provider subreason analytics",
	})
	turnStart.ConnectionID = "conn-subreason-analytics"
	response := router.Handle(turnStart)
	if response.Error != nil {
		t.Fatalf("turn start error: %+v", response.Error)
	}
	turnID := response.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusFailed)

	event := waitForCodexTurnEvent(t, analyticsSink, turnID)
	params := event.EventParams
	logPtr := func(value *string) string {
		if value == nil {
			return "<nil>"
		}
		return *value
	}
	t.Logf("params kind=%s sub=%s http=%v", logPtr(params.CodexErrorKind), logPtr(params.CodexErrorSubreason), params.CodexErrorHTTPStatusCode)
	if params.TurnError != "modelNotFound" {
		t.Fatalf("analytics turn error = %#v, want modelNotFound", params.TurnError)
	}
	if params.CodexErrorSubreason == nil || *params.CodexErrorSubreason != "model_not_in_accessible_catalog" {
		t.Fatalf("analytics subreason = %#v, want model_not_in_accessible_catalog", params.CodexErrorSubreason)
	}
}

// Rust #65356: the retry-limit carrier that reports its 429 records the route
// rate-limit reason under the responseTooManyFailedAttempts terminal error.
func TestTurnAnalyticsErrorFieldsRecordRouteRateLimitSubreasonLikeRust(t *testing.T) {
	fields := turnAnalyticsErrorFieldsFromAPIError(&codexapi.APIError{
		Kind:      codexapi.ErrorRetryable,
		Status:    http.StatusTooManyRequests,
		Message:   "Too many requests for this route",
		Subreason: codexapi.SubreasonRouteRateLimitExceeded,
	})
	// The carrying shape is {"responseTooManyFailedAttempts": {"httpStatusCode": 429}}.
	if got := codexErrorInfoKind(fields.TurnError); got != "responseTooManyFailedAttempts" {
		t.Fatalf("turn error = %q, want responseTooManyFailedAttempts", got)
	}
	if fields.CodexErrorKind == nil || *fields.CodexErrorKind != "retry_limit" {
		t.Fatalf("kind = %#v, want retry_limit", fields.CodexErrorKind)
	}
	if fields.HTTPStatusCode == nil || *fields.HTTPStatusCode != uint16(http.StatusTooManyRequests) {
		t.Fatalf("http status = %#v, want 429", fields.HTTPStatusCode)
	}
	if fields.Subreason == nil || *fields.Subreason != "route_rate_limit_exceeded" {
		t.Fatalf("subreason = %#v, want route_rate_limit_exceeded", fields.Subreason)
	}

	// The same carrier without the 429 drops the reason.
	withoutStatus := turnAnalyticsErrorFieldsFromAPIError(&codexapi.APIError{
		Kind:      codexapi.ErrorRetryable,
		Message:   "Too many requests for this route",
		Subreason: codexapi.SubreasonRouteRateLimitExceeded,
	})
	if withoutStatus.Subreason != nil {
		t.Fatalf("subreason = %q, want none", *withoutStatus.Subreason)
	}
}
