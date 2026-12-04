package tool

import (
	"context"
	"strings"
	"testing"
)

// matchAwareHooks reports a configured PostToolUse match and records whether a
// payload ever reached the runner.
type matchAwareHooks struct {
	matches       bool
	postCalls     int
	lastPostInput any
	lastPostBody  any
}

func (h *matchAwareHooks) RunPreToolUse(context.Context, *Invocation, *PreToolUsePayload) (*PreToolUseHookOutcome, error) {
	return nil, nil
}

func (h *matchAwareHooks) RunPostToolUse(_ context.Context, _ *Invocation, payload *PostToolUsePayload) (*PostToolUseHookOutcome, error) {
	h.postCalls++
	if payload != nil {
		h.lastPostInput = payload.ToolInput
		h.lastPostBody = payload.ToolResponse
	}
	return nil, nil
}

func (h *matchAwareHooks) MatchesPostToolUse(*Invocation, *HookToolName, []string) bool {
	return h.matches
}

// TestDispatchSkipsUnmatchedPostToolUsePayloadLikeRust mirrors Rust #65714: a
// function tool whose call matches no PostToolUse hook never builds a payload,
// so its output is never converted into hook input, and a matched call still
// receives the full payload.
func TestDispatchSkipsUnmatchedPostToolUsePayloadLikeRust(t *testing.T) {
	newRouter := func() *Router {
		registry := NewRegistry()
		if err := registry.Register(NewExecutorFunc(Spec{Name: PlainName("read_file")}, func(context.Context, *Invocation) (*Output, error) {
			return &Output{Success: true, Body: strings.Repeat("x", 32)}, nil
		})); err != nil {
			t.Fatalf("register: %v", err)
		}
		return NewRouter(registry)
	}
	invocation := &Invocation{
		CallID:   "call-unmatched",
		ToolName: PlainName("read_file"),
		Payload:  Payload{Kind: PayloadFunction, Arguments: `{"path":"a.txt"}`},
	}

	unmatched := &matchAwareHooks{}
	if _, err := newRouter().DispatchWithHooks(context.Background(), invocation, unmatched); err != nil {
		t.Fatalf("DispatchWithHooks() error = %v", err)
	}
	if unmatched.postCalls != 0 {
		t.Fatalf("post tool use calls = %d, want none for an unmatched hook", unmatched.postCalls)
	}

	matched := &matchAwareHooks{matches: true}
	if _, err := newRouter().DispatchWithHooks(context.Background(), invocation, matched); err != nil {
		t.Fatalf("DispatchWithHooks() error = %v", err)
	}
	if matched.postCalls != 1 {
		t.Fatalf("post tool use calls = %d, want one", matched.postCalls)
	}
	if input, ok := matched.lastPostInput.(map[string]any); !ok || input["path"] != "a.txt" {
		t.Fatalf("post tool use input = %#v", matched.lastPostInput)
	}
	if body, ok := matched.lastPostBody.(string); !ok || body != strings.Repeat("x", 32) {
		t.Fatalf("post tool use response = %#v", matched.lastPostBody)
	}
}

// TestDefaultPostToolUsePayloadRequiresSuccessLikeRust keeps a failed call from
// producing hook input even when a PostToolUse hook would match.
func TestDefaultPostToolUsePayloadRequiresSuccessLikeRust(t *testing.T) {
	executor := NewExecutorFunc(Spec{Name: PlainName("read_file")}, func(context.Context, *Invocation) (*Output, error) {
		return &Output{Success: false, Body: "boom"}, nil
	})
	invocation := &Invocation{
		CallID:   "call-failed",
		ToolName: PlainName("read_file"),
		Payload:  Payload{Kind: PayloadFunction, Arguments: `{"path":"a.txt"}`},
	}
	if _, ok := postToolUsePayload(executor, invocation, &Output{Success: false, Body: "boom"}, &matchAwareHooks{matches: true}); ok {
		t.Fatal("postToolUsePayload() built a payload for a failed call")
	}
	if payload, ok := postToolUsePayload(executor, invocation, &Output{Success: true, Body: "ok"}, &matchAwareHooks{matches: true}); !ok || payload == nil {
		t.Fatal("postToolUsePayload() = nil, want the matched payload")
	}
}
