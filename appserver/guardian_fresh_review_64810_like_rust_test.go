package appserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"codex_go/mcp"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/turn"
)

// Rust #64810: a hook rewrite keeps the call id, so a retained score for that
// id describes the original action and must not replace the fresh review.
func TestGuardianReviewRequiresFreshReviewFromContextLikeRust(t *testing.T) {
	current := state.ServingAuthorization{RetainedContextComplete: true, PolicyFingerprint: "model|policy"}
	reviewer, calls := servingAssessmentReviewer(t, &state.ServingAssessment{Authorization: current}, current)
	ctx := withGuardianRequireSynchronousReview(context.Background())
	decision, reason, err := reviewer.Review(ctx, "thread-fresh", "turn-fresh", "call-fresh", state.Action{Type: "command", Command: "ls", CWD: "/tmp"})
	if err != nil || decision != state.DecisionApproved {
		t.Fatalf("Review() = %v, %q, %v; want approved", decision, reason, err)
	}
	if *calls != 1 {
		t.Fatalf("reviewer samples = %d, want the synchronous review", *calls)
	}
}

type freshReviewCapturingReviewer struct {
	calls     int
	syncFlags []bool
}

func (r *freshReviewCapturingReviewer) Review(ctx context.Context, _, _, _ string, _ state.Action) (state.ReviewDecision, string, error) {
	r.calls++
	r.syncFlags = append(r.syncFlags, guardianRequireSynchronousReviewFromContext(ctx))
	return state.DecisionApproved, "", nil
}

// The rewrite flag must both discard the retained assessment and reach the
// reviewer as a synchronous-review requirement, even when the recorded native
// call already carries the rewritten arguments.
func TestGuardianNativeReviewFlagsHookRewriteLikeRust(t *testing.T) {
	const threadID, turnID = "thread-hook-flag", "turn-hook-flag"
	recorder := &freshReviewCapturingReviewer{}
	router := NewRuntimeRouter(RuntimeServices{GuardianReviewer: recorder})
	if err := router.registerActiveRuntimeTurn(threadID, turnID, func() {}, time.Now().UnixMilli(), &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatalf("registerActiveRuntimeTurn() error = %v", err)
	}
	router.recordGuardianServingAssessment(threadID, turnID, "action", state.ServingAssessment{
		Authorization: router.guardianServingAuthorization(threadID, turnID),
	})
	recorded := json.RawMessage(`{"type":"function_call","call_id":"action","namespace":"team","name":"send_message","arguments":"{\"target\":\"/root\"}"}`)
	invocation := &tool.Invocation{
		CallID:           "action",
		ToolName:         tool.NamespacedName("team", "send_message"),
		Payload:          tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"target":"/root"}`},
		Source:           "direct_plaintext_message",
		NativeCall:       recorded,
		HookRewroteInput: true,
	}
	review := router.nativeToolGuardianReview(threadID, turnID)
	if review == nil {
		t.Fatal("nativeToolGuardianReview() = nil")
	}
	if err := review(context.Background(), invocation); err != nil {
		t.Fatalf("review error = %v", err)
	}
	if recorder.calls != 1 || len(recorder.syncFlags) != 1 || !recorder.syncFlags[0] {
		t.Fatalf("reviewer calls=%d syncFlags=%v, want one synchronous review", recorder.calls, recorder.syncFlags)
	}
	if got := router.guardianServingAssessmentFor(threadID, turnID, "action"); got != nil {
		t.Fatalf("rewritten invocation kept its serving assessment: %#v", got)
	}
}

func elicit6410Request(liveCallID string, sensitive bool) *mcp.MCPElicitationRequest {
	meta := map[string]any{
		"codex_request_type":  "approval_request",
		"codex_approval_kind": "mcp_tool_call",
		"tool_name":           "search",
		"tool_params":         map[string]any{"query": "release notes"},
	}
	if liveCallID != "" {
		meta["callId"] = liveCallID
	}
	if sensitive {
		meta["codex_sensitive_action"] = true
	}
	return &mcp.MCPElicitationRequest{
		ServerName:      "docs",
		ThreadID:        "thread-1",
		TurnID:          "turn-1",
		ElicitationID:   "elicitation-1",
		Method:          "elicitation/create",
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Meta:            meta,
	}
}

// Rust #64810: an elicitation without a live approval context cannot reuse a
// call score, and a sensitive action always runs the synchronous review.
func TestMCPElicitationRequiresFreshReviewWithoutApprovalContextLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		liveCallID string
		sensitive  bool
		wantSync   bool
	}{
		{name: "missing approval context", wantSync: true},
		{name: "live approval context", liveCallID: "call-1", wantSync: false},
		{name: "sensitive action with approval context", liveCallID: "call-1", sensitive: true, wantSync: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service := mcp.NewMCPService(nil)
			if testCase.liveCallID != "" {
				release := service.RegisterToolInvocation("docs", testCase.liveCallID, mcp.MCPInvocationMetadata{
					ServerName: "docs",
					ToolName:   "search",
					Arguments:  map[string]any{"query": "release notes"},
					ThreadID:   "thread-1",
					TurnID:     "turn-1",
				})
				defer release()
			}
			var syncFlags []bool
			reviewer := guardianReviewerFunc(func(ctx context.Context, _, _, _ string, _ state.Action) (state.ReviewDecision, string, error) {
				syncFlags = append(syncFlags, guardianRequireSynchronousReviewFromContext(ctx))
				return state.DecisionApproved, "", nil
			})
			response, err := (&appserverMCPElicitationHandler{service: service, reviewer: reviewer}).
				HandleMCPElicitation(context.Background(), elicit6410Request(testCase.liveCallID, testCase.sensitive))
			if err != nil {
				t.Fatalf("HandleMCPElicitation() error = %v", err)
			}
			if response == nil || response.Action != mcp.MCPElicitationActionAccept {
				t.Fatalf("response = %#v, want an accept", response)
			}
			if len(syncFlags) != 1 || syncFlags[0] != testCase.wantSync {
				t.Fatalf("synchronous review flags = %v, want %v", syncFlags, testCase.wantSync)
			}
		})
	}
}

// The dispatch context carries the rewrite to every approval that shares it,
// including MCP tool approvals, so the outcome must be a fresh review.
func TestReviewApprovalWithGuardianHonorsHookRewriteContextLikeRust(t *testing.T) {
	const threadID, turnID, callID = "thread-ctx-rewrite", "turn-ctx-rewrite", "call-ctx-rewrite"
	recorder := &freshReviewCapturingReviewer{}
	router := NewRuntimeRouter(RuntimeServices{GuardianReviewer: recorder})
	if err := router.registerActiveRuntimeTurn(threadID, turnID, func() {}, time.Now().UnixMilli(), &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatalf("registerActiveRuntimeTurn() error = %v", err)
	}
	router.recordGuardianServingAssessment(threadID, turnID, callID, state.ServingAssessment{
		Authorization: router.guardianServingAuthorization(threadID, turnID),
	})
	outcome := router.reviewApprovalWithGuardian(tool.WithHookRewroteInput(context.Background()), threadID, turnID, callID, state.Action{Type: "mcp_tool_call", Server: "docs", ToolName: "search"})
	if !outcome.Approved {
		t.Fatalf("outcome = %#v, want an approval from the fresh review", outcome)
	}
	if recorder.calls != 1 || len(recorder.syncFlags) != 1 || !recorder.syncFlags[0] {
		t.Fatalf("reviewer calls=%d syncFlags=%v, want one synchronous review", recorder.calls, recorder.syncFlags)
	}
	if got := router.guardianServingAssessmentFor(threadID, turnID, callID); got != nil {
		t.Fatalf("rewritten call kept its serving assessment: %#v", got)
	}
}
