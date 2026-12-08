package appserver

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"codex_go/apps"
	"codex_go/config"
	"codex_go/mcp"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/turn"
)

// recordingConversationStore is a host-attached conversation approval store used
// to pin Rust #65348's reuse, save and failure paths.
type recordingConversationStore struct {
	mu       sync.Mutex
	grants   map[mcp.MCPToolApprovalKey]bool
	failSave bool
	saves    int
}

func newRecordingConversationStore(keys ...mcp.MCPToolApprovalKey) *recordingConversationStore {
	store := &recordingConversationStore{grants: map[mcp.MCPToolApprovalKey]bool{}}
	for _, key := range keys {
		store.grants[key] = true
	}
	return store
}

func (s *recordingConversationStore) Contains(threadID string, key mcp.MCPToolApprovalKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grants[key]
}

func (s *recordingConversationStore) Save(ctx context.Context, threadID string, key mcp.MCPToolApprovalKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSave {
		return errors.New("durable acknowledgement failed")
	}
	s.saves++
	s.grants[key] = true
	return nil
}

func conversationApprovalKey() mcp.MCPToolApprovalKey {
	return mcp.MCPToolApprovalKey{Server: "codex_apps", Tool: "search", ConnectorID: "connector", LinkID: "link"}
}

func newConversationApprovalRouter(t *testing.T, threadID string, store mcp.MCPToolApprovalStore) *RuntimeRouter {
	t.Helper()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(t.TempDir())),
		ThreadExtras: NewThreadExtraService(),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetMCPToolApprovalStore(threadID, store)
	return router
}

func conversationApprovalRequest(key mcp.MCPToolApprovalKey, store mcp.MCPToolApprovalStore) *mcp.MCPToolApprovalRequest {
	grant := key
	return &mcp.MCPToolApprovalRequest{
		Server:               key.Server,
		Tool:                 key.Tool,
		ConnectorID:          key.ConnectorID,
		LinkID:               key.LinkID,
		ApprovalMode:         apps.AppToolApprovalAuto,
		SessionKey:           &grant,
		AllowSessionRemember: true,
		ConversationGrant:    &grant,
		ConversationStore:    store,
		CallID:               "call-1",
	}
}

func conversationApprovalHandler(threadID string, router *RuntimeRouter, responder tool.UserInputCallIDResponder) *appserverMCPToolApprovalHandler {
	return &appserverMCPToolApprovalHandler{
		router:         router,
		threadID:       threadID,
		turnID:         "turn-1",
		responder:      responder,
		approvalPolicy: sandbox.ApprovalOnRequest,
	}
}

// Mirrors Rust #65348: a conversation grant recorded for the thread's pinned
// store approves the call without prompting the user again.
func TestMCPConversationGrantIsReusedLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant"
	key := conversationApprovalKey()
	store := newRecordingConversationStore(key)
	router := newConversationApprovalRouter(t, threadID, store)
	handler := conversationApprovalHandler(threadID, router, func(context.Context, string, *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		t.Fatalf("reused conversation grant still prompted the user")
		return nil, nil
	})

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, store))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalApprove {
		t.Fatalf("decision = %v, want approve", outcome.Decision)
	}
}

// Mirrors Rust #65348: choosing the session option on a grant-capable prompt
// saves the grant through the store instead of the in-memory session map.
func TestMCPConversationGrantIsSavedLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant-save"
	key := conversationApprovalKey()
	store := newRecordingConversationStore()
	router := newConversationApprovalRouter(t, threadID, store)
	handler := conversationApprovalHandler(threadID, router, func(_ context.Context, _ string, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		if len(args.Questions) != 1 {
			t.Fatalf("prompt questions = %d, want 1", len(args.Questions))
		}
		questionID := args.Questions[0].ID
		if !hasPrefix(questionID, mcp.MCPConversationGrantQuestionIDPrefix) {
			t.Fatalf("question id = %q, want the conversation grant prefix", questionID)
		}
		return &tool.UserInputResponse{Answers: map[string]string{questionID: mcp.MCPToolApprovalAcceptForSession}}, nil
	})

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, store))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalApproveForSession {
		t.Fatalf("decision = %v, want approve-for-session", outcome.Decision)
	}
	if !store.Contains(threadID, key) {
		t.Fatalf("conversation grant was not saved: %#v", store.grants)
	}
	if router.mcpToolApprovalRemembered(threadID, key) {
		t.Fatalf("grant-capable approval was also remembered as a session approval")
	}
}

// Mirrors Rust #65348: a failed save stops the call before the MCP handoff.
func TestMCPConversationGrantSaveFailureStopsCallLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant-failure"
	key := conversationApprovalKey()
	store := newRecordingConversationStore()
	store.failSave = true
	router := newConversationApprovalRouter(t, threadID, store)
	handler := conversationApprovalHandler(threadID, router, func(_ context.Context, _ string, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		questionID := args.Questions[0].ID
		return &tool.UserInputResponse{Answers: map[string]string{questionID: mcp.MCPToolApprovalAcceptForSession}}, nil
	})

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, store))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalDeny {
		t.Fatalf("decision = %v, want deny", outcome.Decision)
	}
	if outcome.Message != mcp.MCPToolApprovalGrantSaveFailedMessage {
		t.Fatalf("message = %q, want %q", outcome.Message, mcp.MCPToolApprovalGrantSaveFailedMessage)
	}
}

// Mirrors Rust #65348: a grant recorded against a store the thread no longer
// pins is rejected instead of reused.
func TestMCPConversationGrantScopeChangeIsRejectedLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant-scope"
	key := conversationApprovalKey()
	pinned := newRecordingConversationStore(key)
	router := newConversationApprovalRouter(t, threadID, pinned)
	handler := conversationApprovalHandler(threadID, router, func(context.Context, string, *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		t.Fatal("scope-changed grant still prompted the user")
		return nil, nil
	})
	replaced := newRecordingConversationStore(key)

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, replaced))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalDeny {
		t.Fatalf("decision = %v, want deny", outcome.Decision)
	}
	if outcome.Message != mcp.MCPToolApprovalGrantScopeChangedMessage {
		t.Fatalf("message = %q, want %q", outcome.Message, mcp.MCPToolApprovalGrantScopeChangedMessage)
	}
}

// newAutoReviewGrantRouter builds the auto-review turn shape Rust #66269 uses:
// the reviewer routes MCP calls to Guardian, which can defer to the user.
func newAutoReviewGrantRouter(t *testing.T, threadID string, store mcp.MCPToolApprovalStore) *RuntimeRouter {
	t.Helper()
	home := t.TempDir()
	cwd := t.TempDir()
	configText := "model = \"gpt-5.4\"\napprovals_reviewer = \"auto_review\"\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configText), 0o600); err != nil {
		t.Fatalf("WriteFile config error = %v", err)
	}
	reviewer := &fakeGuardianReviewer{decision: state.DecisionAskUser, reason: guardianInputBudgetMessage}
	router := NewRuntimeRouter(RuntimeServices{
		DefaultCWD:       cwd,
		Config:           config.NewConfigService(home),
		GuardianReviewer: reviewer,
	})
	t.Cleanup(func() { _ = router.Close() })
	params := &turn.TurnStartParams{ThreadID: threadID, CWD: cwd, Model: "gpt-5.4"}
	if err := router.threads.RegisterTurn(threadID, "turn-1", nil, 0, params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	router.SetMCPToolApprovalStore(threadID, store)
	return router
}

// Mirrors Rust #66269: when MCP auto review is disabled for the active model,
// the approval falls back to the user and a session approval is still saved as
// a conversation grant.
func TestMCPConversationGrantSurvivesAutoReviewHumanFallbackLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant-fallback"
	key := conversationApprovalKey()
	store := newRecordingConversationStore()
	router := newAutoReviewGrantRouter(t, threadID, store)
	handler := conversationApprovalHandler(threadID, router, func(_ context.Context, _ string, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		if len(args.Questions) != 1 {
			t.Fatalf("prompt questions = %d, want 1", len(args.Questions))
		}
		questionID := args.Questions[0].ID
		if !hasPrefix(questionID, mcp.MCPConversationGrantQuestionIDPrefix) {
			t.Fatalf("question id = %q, want the conversation grant prefix", questionID)
		}
		return &tool.UserInputResponse{Answers: map[string]string{questionID: mcp.MCPToolApprovalAcceptForSession}}, nil
	})

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, store))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalApproveForSession {
		t.Fatalf("decision = %v, want approve-for-session", outcome.Decision)
	}
	if !store.Contains(threadID, key) {
		t.Fatalf("human fallback approval did not save the conversation grant: %#v", store.grants)
	}
}

// Mirrors Rust #66269's strict half: a turn that must be auto-reviewed cannot
// offer or save a conversation grant.
func TestMCPConversationGrantSkipsStrictAutoReviewLikeRust(t *testing.T) {
	threadID := "thread-conversation-grant-strict"
	key := conversationApprovalKey()
	store := newRecordingConversationStore()
	router := newAutoReviewGrantRouter(t, threadID, store)
	router.markTurnStrictAutoReview(threadID, "turn-1")
	handler := conversationApprovalHandler(threadID, router, func(_ context.Context, _ string, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		questionID := args.Questions[0].ID
		if hasPrefix(questionID, mcp.MCPConversationGrantQuestionIDPrefix) {
			t.Fatalf("strict auto review offered a conversation grant: %q", questionID)
		}
		return &tool.UserInputResponse{Answers: map[string]string{questionID: mcp.MCPToolApprovalAcceptForSession}}, nil
	})

	outcome, err := handler.ApproveMCPToolCall(context.Background(), conversationApprovalRequest(key, store))
	if err != nil {
		t.Fatalf("ApproveMCPToolCall() error = %v", err)
	}
	if outcome.Decision != mcp.MCPToolApprovalApproveForSession {
		t.Fatalf("decision = %v, want approve-for-session", outcome.Decision)
	}
	if store.Contains(threadID, key) {
		t.Fatalf("strict auto review saved a conversation grant")
	}
}

func hasPrefix(value string, prefix string) bool {
	return len(value) >= len(prefix) && value[:len(prefix)] == prefix
}
