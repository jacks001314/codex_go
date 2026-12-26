package appserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"codex_go/codexapi"
	"codex_go/model"
	"codex_go/retainedctx"
	"codex_go/state"
	"codex_go/utils"
)

func guardianSenderRetainedContextForTest(delivery, text string) *retainedctx.RetainedContext {
	contextValue := &retainedctx.RetainedContext{}
	contextValue.RecordSenderUserMessages(&retainedctx.HarnessMetadata{SenderUserMessages: &retainedctx.SenderUserMessages{
		ReceiverTurnID: "turn-1", ReceiverMessageID: delivery, Text: text,
	}})
	return contextValue
}

func guardianPromptContainsSender(request *model.AgentRequest, text string) bool {
	if strings.Contains(request.Prompt, text) {
		return true
	}
	for _, item := range request.InputItems {
		if strings.Contains(fmt.Sprint(item), text) {
			return true
		}
	}
	return false
}

// #70342: a reused reviewer omits a sender snapshot only when reviewer history
// proves that exact delivery ID was admitted. Replay with the same ID stays
// suppressed; identical text from a different delivery is sent again.
func TestGuardianReusedReviewerDeduplicatesSenderByDeliveryIDLikeRust(t *testing.T) {
	cwd := t.TempDir()
	current := guardianSenderRetainedContextForTest("delivery-1", "Only use staging.\n")
	var mu sync.Mutex
	var requests []*model.AgentRequest
	agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		mu.Lock()
		copied := *request
		copied.InputItems = append([]any(nil), request.InputItems...)
		requests = append(requests, &copied)
		mu.Unlock()
		return &model.AgentResponse{ResponseID: fmt.Sprintf("resp-%d", len(requests)), Message: guardianDecisionDurationAssessment}, nil
	})
	reviewer := newGuardianActorReviewer(t, agent)
	reviewer.retainedContext = func(string, string) *retainedctx.RetainedContext {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	action := state.Action{Type: "command", Command: "echo hi", CWD: cwd}
	for index := 0; index < 2; index++ {
		if decision := reviewGuardianActor(t, reviewer, "thread-sender", action); decision != state.DecisionApproved {
			t.Fatalf("review %d = %s, want approved", index, decision)
		}
	}
	mu.Lock()
	current = guardianSenderRetainedContextForTest("delivery-2", "Only use staging.\n")
	mu.Unlock()
	if decision := reviewGuardianActor(t, reviewer, "thread-sender", action); decision != state.DecisionApproved {
		t.Fatalf("third review = %s, want approved", decision)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(requests))
	}
	if !guardianPromptContainsSender(requests[0], "Only use staging.") {
		t.Fatalf("first review lost sender evidence:\n%s", requests[0].Prompt)
	}
	if guardianPromptContainsSender(requests[1], "Only use staging.") {
		t.Fatalf("same delivery ID was resent:\n%s", requests[1].Prompt)
	}
	if !guardianPromptContainsSender(requests[2], "Only use staging.") {
		t.Fatalf("identical text from a new delivery ID was suppressed:\n%s", requests[2].Prompt)
	}
	if requests[2].PreviousResponseID != "resp-2" {
		t.Fatalf("follow-up parent = %q, want reused reviewer response", requests[2].PreviousResponseID)
	}
}

// #70342: failed model calls do not commit pending delivery metadata. A stale
// authorization rollback also restores the prior ledger, so the retry still
// carries the sender snapshot.
func TestGuardianSenderDeliveryCommitsOnlyAdmittedHistoryLikeRust(t *testing.T) {
	cwd := t.TempDir()
	current := guardianSenderRetainedContextForTest("delivery-fail", "Only use staging.\n")
	var mu sync.Mutex
	calls := 0
	var prompts []string
	authorization := state.ServingAuthorization{PolicyFingerprint: "policy-a", RetainedContextComplete: true}
	agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		mu.Lock()
		try := calls
		calls++
		prompts = append(prompts, request.Prompt)
		mu.Unlock()
		if try < 2 {
			return nil, &codexapi.APIError{Kind: codexapi.ErrorRateLimitExceeded, Message: "slow down"}
		}
		return &model.AgentResponse{ResponseID: "accepted", Message: guardianDecisionDurationAssessment}, nil
	})
	reviewer := newGuardianActorReviewer(t, agent)
	reviewer.retainedContext = func(string, string) *retainedctx.RetainedContext {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	reviewer.servingAuthorization = func(string, string) state.ServingAuthorization {
		mu.Lock()
		defer mu.Unlock()
		return authorization
	}
	action := state.Action{Type: "command", Command: "echo hi", CWD: cwd}
	if decision := reviewGuardianActor(t, reviewer, "thread-failure", action); decision != state.DecisionApproved {
		t.Fatalf("after failed attempt = %s, want approved on retry", decision)
	}
	mu.Lock()
	if calls != 3 || len(prompts) != 3 {
		t.Fatalf("calls = %d, prompts = %d, want two failures then success", calls, len(prompts))
	}
	for index := 0; index < 3; index++ {
		if !strings.Contains(prompts[index], "Only use staging.") {
			t.Fatalf("attempt %d lost sender after failed attempts: %q", index, prompts[index])
		}
	}
	mu.Unlock()
	if decision := reviewGuardianActor(t, reviewer, "thread-failure", action); decision != state.DecisionApproved {
		t.Fatalf("follow-up review = %s, want approved", decision)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 4 || strings.Contains(prompts[3], "Only use staging.") {
		t.Fatalf("committed follow-up resent sender: calls=%d prompt=%q", calls, prompts[3])
	}
}

// #70342: a completed parse-invalid response already admitted the input into
// reusable reviewer history. The parse retry does not send that complete source
// again, while a cancelled/aborted pre-admission request leaves it pending.
func TestGuardianSenderParseRetryKeepsAdmissionLikeRust(t *testing.T) {
	cwd := t.TempDir()
	current := guardianSenderRetainedContextForTest("delivery-parse", "Only use staging.\n")
	var mu sync.Mutex
	calls := 0
	var prompts []string
	agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		mu.Lock()
		try := calls
		calls++
		prompts = append(prompts, request.Prompt)
		mu.Unlock()
		if try == 0 {
			return &model.AgentResponse{ResponseID: "parse-invalid", Message: "not json"}, nil
		}
		return &model.AgentResponse{ResponseID: "valid", Message: guardianDecisionDurationAssessment}, nil
	})
	reviewer := newGuardianActorReviewer(t, agent)
	reviewer.retainedContext = func(string, string) *retainedctx.RetainedContext {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	if decision := reviewGuardianActor(t, reviewer, "thread-parse", state.Action{Type: "command", Command: "echo hi", CWD: cwd}); decision != state.DecisionApproved {
		t.Fatalf("parse retry decision = %s, want approved", decision)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 || !strings.Contains(prompts[0], "Only use staging.") || strings.Contains(prompts[1], "Only use staging.") {
		t.Fatalf("parse retry sender delivery wrong: calls=%d prompts=%q", calls, prompts)
	}
}

// #70342: reset/drop invalidates the per-thread committed history; reusing the
// same delivery ID after a fresh session must deliver the source again.
func TestGuardianSenderHistoryClearedOnSessionLifecycleLikeRust(t *testing.T) {
	cwd := t.TempDir()
	current := guardianSenderRetainedContextForTest("delivery-reset", "Only use staging.\n")
	var mu sync.Mutex
	var prompts []string
	agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		mu.Lock()
		prompts = append(prompts, request.Prompt)
		mu.Unlock()
		return &model.AgentResponse{ResponseID: fmt.Sprintf("resp-%d", len(prompts)), Message: guardianDecisionDurationAssessment}, nil
	})
	reviewer := newGuardianActorReviewer(t, agent)
	reviewer.retainedContext = func(string, string) *retainedctx.RetainedContext { return current }
	action := state.Action{Type: "command", Command: "echo hi", CWD: cwd}
	reviewGuardianActor(t, reviewer, "thread-reset", action)
	reviewGuardianActor(t, reviewer, "thread-reset", action)
	reviewer.existingSessionFor("thread-reset").ResetForParentHistoryReset()
	dropGuardianRetainedOmissions(reviewer, "thread-reset")
	reviewGuardianActor(t, reviewer, "thread-reset", action)
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 3 || !strings.Contains(prompts[0], "Only use staging.") ||
		strings.Contains(prompts[1], "Only use staging.") || !strings.Contains(prompts[2], "Only use staging.") {
		t.Fatalf("history reset did not redeliver sender: %q", prompts)
	}
}

func dropGuardianRetainedOmissions(reviewer *modelGuardianReviewer, threadID string) {
	deleteGuardianRetainedOmissions(reviewer, threadID)
}

// #70342: sender snapshots keep their capture budget; a fixed review must not
// reject or suppress a large complete sender snapshot.
func TestGuardianFixedReviewAdmitsLargeSenderSnapshotLikeRust(t *testing.T) {
	cwd := t.TempDir()
	large := "Only use staging.\n" + strings.Repeat("x", utils.ApproxBytesForTokens(1200))
	current := guardianSenderRetainedContextForTest("delivery-large", large)
	var calls int
	agent := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		calls++
		if !strings.Contains(request.Prompt, "Only use staging.") {
			t.Fatalf("large sender snapshot was not delivered:\n%s", request.Prompt)
		}
		return &model.AgentResponse{ResponseID: "large-ok", Message: guardianDecisionDurationAssessment}, nil
	})
	reviewer := newGuardianActorReviewer(t, agent)
	reviewer.retainedContext = func(string, string) *retainedctx.RetainedContext { return current }
	if decision := reviewGuardianActor(t, reviewer, "thread-large", state.Action{Type: "command", Command: "echo hi", CWD: cwd}); decision != state.DecisionApproved {
		t.Fatalf("large sender review = %s, want approved", decision)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want one review", calls)
	}
}
