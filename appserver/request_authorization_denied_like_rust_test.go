package appserver

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// TestTurnAnalyticsErrorFieldsRecordRequestAuthorizationDeniedLikeRust covers
// Rust #65570's analytics half: an unexpected 403 that carries the
// request_authorization_denied subreason reports it, a matching subreason under
// any other terminal error or status does not.
func TestTurnAnalyticsErrorFieldsRecordRequestAuthorizationDeniedLikeRust(t *testing.T) {
	forbidden := &model.ResponsesAPIError{StatusCode: 403, Subreason: codexapi.SubreasonRequestAuthorizationDenied}
	fields := turnAnalyticsErrorFieldsFromError(forbidden)
	if kind := codexErrorInfoKind(fields.TurnError); kind != "httpConnectionFailed" {
		t.Fatalf("turn error = %#v, want httpConnectionFailed", fields.TurnError)
	}
	if fields.CodexErrorKind == nil || *fields.CodexErrorKind != "unexpected_status" {
		t.Fatalf("kind = %#v, want unexpected_status", fields.CodexErrorKind)
	}
	if fields.HTTPStatusCode == nil || *fields.HTTPStatusCode != 403 {
		t.Fatalf("http status = %#v, want 403", fields.HTTPStatusCode)
	}
	if fields.Subreason == nil || *fields.Subreason != "request_authorization_denied" {
		t.Fatalf("subreason = %#v, want request_authorization_denied", fields.Subreason)
	}

	wrapped := turnAnalyticsErrorFieldsFromError(fmt.Errorf("turn failed: %w", forbidden))
	if wrapped.Subreason == nil || *wrapped.Subreason != "request_authorization_denied" {
		t.Fatalf("wrapped subreason = %#v, want request_authorization_denied", wrapped.Subreason)
	}

	// The same producer subreason on a terminal 401 is not the 403 denial.
	unauthorized := turnAnalyticsErrorFieldsFromError(&model.ResponsesAPIError{StatusCode: 401, Subreason: codexapi.SubreasonRequestAuthorizationDenied})
	if unauthorized.Subreason != nil {
		t.Fatalf("401 subreason = %q, want none", *unauthorized.Subreason)
	}
	if unauthorized.HTTPStatusCode == nil || *unauthorized.HTTPStatusCode != 401 {
		t.Fatalf("401 http status = %#v, want 401", unauthorized.HTTPStatusCode)
	}

	// A completed turn reports no terminal error, so no subreason survives.
	if got := turnErrorSubreason(nil, nil, codexapi.SubreasonRequestAuthorizationDenied); got != nil {
		t.Fatalf("completed-turn subreason = %q, want none", *got)
	}
}

// TestRuntimeRouterTurnAnalyticsRecordsRequestAuthorizationDeniedLikeRust checks
// that a terminal coded denial reaches the turn analytics event.
func TestRuntimeRouterTurnAnalyticsRecordsRequestAuthorizationDeniedLikeRust(t *testing.T) {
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
		Agent: &apiErrorRuntimeAgent{err: &model.ResponsesAPIError{
			StatusCode: 403,
			Body:       `{"detail":"The request could not be authorized"}`,
			Subreason:  codexapi.SubreasonRequestAuthorizationDenied,
		}},
		ThreadStatus: NewThreadStatusManager(),
		Analytics:    analyticsSink,
		DefaultCWD:   t.TempDir(),
	})
	router.SetNotificationSink(sink)

	initialize := requestWithParams(t, IntID(1), MethodInitialize, InitializeParams{
		ClientInfo: ClientInfo{Name: "codex-tui", Version: "1.2.3"},
	})
	initialize.ConnectionID = "conn-request-authorization-denied"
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
		Prompt:   "request authorization denial analytics",
	})
	turnStart.ConnectionID = "conn-request-authorization-denied"
	response := router.Handle(turnStart)
	if response.Error != nil {
		t.Fatalf("turn start error: %+v", response.Error)
	}
	turnID := response.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusFailed)

	event := waitForCodexTurnEvent(t, analyticsSink, turnID)
	params := event.EventParams
	if kind := codexErrorInfoKind(params.TurnError); kind != "httpConnectionFailed" {
		t.Fatalf("analytics turn error = %#v, want httpConnectionFailed", params.TurnError)
	}
	if params.CodexErrorHTTPStatusCode == nil || *params.CodexErrorHTTPStatusCode != 403 {
		t.Fatalf("analytics http status = %#v, want 403", params.CodexErrorHTTPStatusCode)
	}
	if params.CodexErrorSubreason == nil || *params.CodexErrorSubreason != "request_authorization_denied" {
		t.Fatalf("analytics subreason = %#v, want request_authorization_denied", params.CodexErrorSubreason)
	}
}
