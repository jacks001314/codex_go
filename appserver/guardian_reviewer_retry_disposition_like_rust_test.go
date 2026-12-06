package appserver

import (
	"context"
	"errors"
	"testing"

	"codex_go/codexapi"
	"codex_go/model"
	"codex_go/state"
)

// Rust #65328: an attached reviewer keeps the session it already populated for a
// retryable failure, even when the attempt budget runs out, so the next review
// continues the same reviewer thread instead of replaying what it gathered.
func TestGuardianRetryableFailureKeepsTheReviewerSessionLikeRust(t *testing.T) {
	action := state.Action{Type: "command", Command: "ls", CWD: t.TempDir()}

	t.Run("retry reconnects with the same reviewer thread", func(t *testing.T) {
		var previousIDs []string
		calls := 0
		agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
			calls++
			previousIDs = append(previousIDs, request.PreviousResponseID)
			if calls == 1 {
				return nil, &codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Status: 503, Message: "overloaded"}
			}
			return &model.AgentResponse{Message: guardianDecisionDurationAssessment, ResponseID: "second-verdict"}, nil
		})
		session := &guardianSessionRunner{agent: agent, previous: "committed-review-response"}
		reviewer := &modelGuardianReviewer{agent: session, store: state.NewReviewStore()}

		decision, _, err := reviewer.Review(context.Background(), "thread-retry-session", "turn", "call", action)
		if err != nil {
			t.Fatalf("review error = %v", err)
		}
		if decision != state.DecisionApproved {
			t.Fatalf("decision = %q, want the retried approval", decision)
		}
		if calls != 2 {
			t.Fatalf("agent calls = %d, want one retryable failure plus the retry", calls)
		}
		if len(previousIDs) != 2 || previousIDs[0] != "committed-review-response" || previousIDs[1] != "committed-review-response" {
			t.Fatalf("review parent ids = %#v, want the same reviewer thread for both attempts", previousIDs)
		}
		if got := session.reviewHistoryCheckpoint().previous; got != "second-verdict" {
			t.Fatalf("committed reviewer checkpoint = %q, want second-verdict", got)
		}
	})

	t.Run("exhausted budget still leaves reusable context", func(t *testing.T) {
		calls := 0
		agent := guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
			calls++
			return nil, &codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Status: 503, Message: "overloaded"}
		})
		session := &guardianSessionRunner{agent: agent, previous: "committed-review-response", priorReview: true, completedReviews: 2}
		reviewer := &modelGuardianReviewer{agent: session, store: state.NewReviewStore()}

		decision, _, err := reviewer.Review(context.Background(), "thread-retry-budget", "turn", "call", action)
		if err != nil {
			t.Fatalf("review error = %v", err)
		}
		if decision != state.DecisionDenied {
			t.Fatalf("decision = %q, want a failed-closed denial", decision)
		}
		if calls != guardianMaxReviewAttempts {
			t.Fatalf("agent calls = %d, want %d", calls, guardianMaxReviewAttempts)
		}
		if got := session.reviewHistoryCheckpoint().previous; got != "committed-review-response" {
			t.Fatalf("reviewer checkpoint = %q, want the reusable session kept", got)
		}
		kind, prior := session.reviewSessionAttribution()
		if kind != "trunk_reused" || prior == nil || !*prior {
			t.Fatalf("attribution = %q/%v, want the retained session", kind, prior)
		}
	})
}

// Rust #65328: a non-retryable failure discards the attached reviewer session,
// so the next review starts from a fresh trunk instead of the failed attempt.
func TestGuardianNonRetryableFailureDiscardsTheReviewerSessionLikeRust(t *testing.T) {
	calls := 0
	agent := guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
		calls++
		return nil, &codexapi.APIError{Kind: codexapi.ErrorCyberPolicy, Status: 400, Message: "blocked by policy"}
	})
	session := &guardianSessionRunner{agent: agent, previous: "committed-review-response", priorReview: true, completedReviews: 2}
	reviewer := &modelGuardianReviewer{agent: session, store: state.NewReviewStore()}

	decision, _, err := reviewer.Review(context.Background(), "thread-non-retryable", "turn", "call", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("review error = %v", err)
	}
	if decision != state.DecisionDenied {
		t.Fatalf("decision = %q, want a failed-closed denial", decision)
	}
	if calls != 1 {
		t.Fatalf("agent calls = %d, want no retry for a non-retryable failure", calls)
	}
	if got := session.reviewHistoryCheckpoint().previous; got != "" {
		t.Fatalf("reviewer checkpoint = %q, want the session discarded", got)
	}
	kind, prior := session.reviewSessionAttribution()
	if kind != "trunk_new" || prior == nil || *prior {
		t.Fatalf("attribution = %q/%v, want a fresh trunk", kind, prior)
	}
	if session.completedReviews != 0 {
		t.Fatalf("completed reviews = %d, want 0 after discarding", session.completedReviews)
	}
}

// An unclassified session failure carries no retry decision, so the reviewer
// keeps the session and its admitted transcript (Rust #54264). Only a provider
// classification the retry policy rejects forces the discard.
func TestGuardianUnclassifiedSessionFailureKeepsTheReviewerSessionLikeRust(t *testing.T) {
	agent := guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
		return nil, errors.New("guardian inference failed")
	})
	session := &guardianSessionRunner{agent: agent, previous: "committed-review-response"}
	reviewer := &modelGuardianReviewer{agent: session, store: state.NewReviewStore()}

	decision, _, err := reviewer.Review(context.Background(), "thread-unclassified", "turn", "call", state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("review error = %v", err)
	}
	if decision != state.DecisionDenied {
		t.Fatalf("decision = %q, want a failed-closed denial", decision)
	}
	if got := session.reviewHistoryCheckpoint().previous; got != "committed-review-response" {
		t.Fatalf("reviewer checkpoint = %q, want the session kept", got)
	}
}
