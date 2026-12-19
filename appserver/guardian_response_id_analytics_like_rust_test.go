package appserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/turn"
)

func guardianResponseIDPlan(reconsiderDenials bool) guardianReviewPlan {
	plan := guardianReviewPlan{Selection: model.ApprovalReviewModel{Model: "gpt-5-guardian"}}
	if reconsiderDenials {
		plan.Prepared = &guardianReviewerPreparedOptions{Config: &config.Config{Values: map[string]any{
			"features": map[string]any{guardianDenialReconsiderationFeatureKey: true},
		}}}
	}
	return plan
}

func newGuardianResponseIDAnalyticsHarness(t *testing.T, agent model.AgentRunner, plan guardianReviewPlan) (*modelGuardianReviewer, *recordingTurnEventSink, string, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(`model = "gpt-5"`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := newRecordingTurnEventSink()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:          NewRouter(store),
		Config:                config.NewConfigService(home),
		Turns:                 turn.NewTurnService(),
		ThreadStatus:          NewThreadStatusManager(),
		Analytics:             sink,
		DefaultCWD:            home,
		AnalyticsRPCTransport: telemetry.AppServerRPCTransportInProcess,
	})
	initialize := requestWithParams(t, IntID(1), MethodInitialize, InitializeParams{
		ClientInfo: ClientInfo{Name: "codex-tui", Version: "1.2.3"},
	})
	initialize.ConnectionID = "connection-guardian-response-id"
	if response := router.Handle(initialize); response.Error != nil {
		t.Fatalf("initialize error: %+v", response.Error)
	}
	const (
		threadID = "thread-guardian-response-id"
		turnID   = "turn-guardian-response-id"
	)
	params := &turn.TurnStartParams{ThreadID: threadID, CWD: home}
	if err := router.registerActiveRuntimeTurn(threadID, turnID, func() {}, 1, params); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { router.clearActiveRuntimeTurn(threadID, turnID) })
	router.updateActiveRuntimeTurnAnalytics(threadID, turnID, initialize.ConnectionID, &appTurnRunConfig{Model: "gpt-5-guardian"})

	reviewer, ok := newModelGuardianReviewer(agent).(*modelGuardianReviewer)
	if !ok {
		t.Fatal("newModelGuardianReviewer() did not return a model reviewer")
	}
	reviewer.notify = router.notifyGuardianReviewEvent
	reviewer.reviewPlan = func(string, string) guardianReviewPlan { return plan }
	reviewer.contextMode = func(string, string) state.GuardianContextMode {
		return state.GuardianContextModeThreadOwned
	}
	return reviewer, sink, threadID, turnID
}

func nextGuardianReviewAnalyticsEvent(t *testing.T, sink *recordingTurnEventSink) telemetry.GuardianReviewEventRequest {
	t.Helper()
	select {
	case event := <-sink.guardianReview:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Guardian review analytics")
		return telemetry.GuardianReviewEventRequest{}
	}
}

func assertGuardianReviewAnalyticsResponseID(t *testing.T, event telemetry.GuardianReviewEventRequest, wantOutcome, wantResponseID string) {
	t.Helper()
	if event.EventParams.Outcome == nil || *event.EventParams.Outcome != wantOutcome {
		t.Fatalf("outcome = %#v, want %q", event.EventParams.Outcome, wantOutcome)
	}
	if event.EventParams.GuardianResponseID == nil || *event.EventParams.GuardianResponseID != wantResponseID {
		t.Fatalf("guardian_response_id = %#v, want %q", event.EventParams.GuardianResponseID, wantResponseID)
	}
}

// Rust #69199: the analytics event carries the Responses id of the verdict
// selected for the review, and only when the review records an assessment
// outcome. A cached approval or cancellation must not attribute the decision
// to a superseded sampled verdict.
func TestGuardianReviewAnalyticsRecordsSelectedResponseIDLikeRust(t *testing.T) {
	t.Run("approval reports the sampled verdict", func(t *testing.T) {
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			return &model.AgentResponse{ResponseID: "verdict", Message: guardianReconsiderationAssessment("allow", "ok")}, nil
		}), guardianResponseIDPlan(false))
		decision, _, err := reviewer.Review(context.Background(), threadID, turnID, "call-approval", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionApproved {
			t.Fatalf("Review() = %q, err=%v, want approved", decision, err)
		}
		assertGuardianReviewAnalyticsResponseID(t, nextGuardianReviewAnalyticsEvent(t, sink), "allow", "verdict")
	})

	t.Run("denial reports the sampled verdict", func(t *testing.T) {
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			return &model.AgentResponse{ResponseID: "first-denial", Message: guardianReconsiderationAssessment("deny", "risky")}, nil
		}), guardianResponseIDPlan(false))
		decision, _, err := reviewer.Review(context.Background(), threadID, turnID, "call-denial", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionDenied {
			t.Fatalf("Review() = %q, err=%v, want denied", decision, err)
		}
		assertGuardianReviewAnalyticsResponseID(t, nextGuardianReviewAnalyticsEvent(t, sink), "deny", "first-denial")
	})

	t.Run("reconsideration reports the selected response", func(t *testing.T) {
		calls := 0
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			calls++
			if calls == 1 {
				return &model.AgentResponse{ResponseID: "first-denial", Message: guardianReconsiderationAssessment("deny", "first")}, nil
			}
			return &model.AgentResponse{ResponseID: "second-allow", Message: guardianReconsiderationAssessment("allow", "second")}, nil
		}), guardianResponseIDPlan(true))
		decision, _, err := reviewer.Review(context.Background(), threadID, turnID, "call-reconsidered", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionApproved {
			t.Fatalf("Review() = %q, err=%v, want the reconsidered approval", decision, err)
		}
		assertGuardianReviewAnalyticsResponseID(t, nextGuardianReviewAnalyticsEvent(t, sink), "allow", "second-allow")
	})

	t.Run("failed reconsideration keeps the original denial response", func(t *testing.T) {
		calls := 0
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			calls++
			if calls == 1 {
				return &model.AgentResponse{ResponseID: "first-denial", Message: guardianReconsiderationAssessment("deny", "first")}, nil
			}
			return &model.AgentResponse{ResponseID: "failed-reconsideration", Message: "not an assessment"}, nil
		}), guardianResponseIDPlan(true))
		decision, _, err := reviewer.Review(context.Background(), threadID, turnID, "call-reconsideration-failed", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionDenied {
			t.Fatalf("Review() = %q, err=%v, want the original denial", decision, err)
		}
		assertGuardianReviewAnalyticsResponseID(t, nextGuardianReviewAnalyticsEvent(t, sink), "deny", "first-denial")
	})

	t.Run("cancelled verdict reports no response id", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(agentCtx context.Context, _ *model.AgentRequest) (*model.AgentResponse, error) {
			calls++
			if calls == 1 {
				return &model.AgentResponse{ResponseID: "first-denial", Message: guardianReconsiderationAssessment("deny", "first")}, nil
			}
			cancel()
			<-agentCtx.Done()
			return nil, agentCtx.Err()
		}), guardianResponseIDPlan(true))
		decision, _, err := reviewer.Review(ctx, threadID, turnID, "call-cancelled", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionAborted {
			t.Fatalf("Review() = %q, err=%v, want aborted", decision, err)
		}
		event := nextGuardianReviewAnalyticsEvent(t, sink)
		if event.EventParams.Outcome != nil || event.EventParams.GuardianResponseID != nil {
			t.Fatalf("cancelled review analytics = outcome %#v, response id %#v; want both unset", event.EventParams.Outcome, event.EventParams.GuardianResponseID)
		}
	})

	t.Run("failed review reports no response id", func(t *testing.T) {
		reviewer, sink, threadID, turnID := newGuardianResponseIDAnalyticsHarness(t, guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			return nil, errors.New("guardian inference failed")
		}), guardianResponseIDPlan(false))
		decision, _, err := reviewer.Review(context.Background(), threadID, turnID, "call-failed", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil || decision != state.DecisionDenied {
			t.Fatalf("Review() = %q, err=%v, want a failed-closed denial", decision, err)
		}
		if event := nextGuardianReviewAnalyticsEvent(t, sink); event.EventParams.GuardianResponseID != nil {
			t.Fatalf("failed review guardian_response_id = %#v, want unset", event.EventParams.GuardianResponseID)
		}
	})
}
