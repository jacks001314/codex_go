package appserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

// Mirrors Rust #64002: cancellation can detach startup after admission but
// before the user item is recorded. The parked input remains with the registered
// turn, so cleanup records it and the startup path cannot add a duplicate.
func TestRuntimeTurnInitialInputSurvivesSuspensionRaceLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	cwd := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		DefaultCWD:   cwd,
	})
	defer router.Close()
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	const (
		turnID = "turn-suspended-startup"
		prompt = "input retained across suspension"
	)
	params := &turn.TurnStartParams{ThreadID: threadID, CWD: cwd, Prompt: prompt}
	ctx, cancel := context.WithCancel(context.Background())
	if err := router.registerTrackedActiveRuntimeTurn(threadID, turnID, cancel, time.Now().UTC().UnixMilli(), params); err != nil {
		t.Fatalf("registerTrackedActiveRuntimeTurn() error = %v", err)
	}
	if !router.parkRuntimeTurnInitialInput(threadID, turnID, params) {
		t.Fatal("initial input was not parked with the active turn")
	}
	router.armRuntimeTurnInitialInputPersistence(ctx, threadID, turnID)

	// SuspendAgentTree cancels the active task directly; cleanup must still own
	// and record the parked submission after the task detaches.
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		record, err := store.Read(session.ThreadID(threadID), true, true)
		if err != nil {
			t.Fatalf("Read thread error = %v", err)
		}
		if record != nil {
			prompts := 0
			for _, item := range record.Items {
				if item.Text == prompt {
					prompts++
				}
			}
			if prompts == 1 {
				break
			}
			if prompts > 1 {
				t.Fatalf("suspended prompt recorded %d times: %#v", prompts, record.Items)
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("suspended initial input was not recorded by cleanup")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if router.persistRuntimeTurnInitialInput(threadID, turnID, params, time.Now()) {
		t.Fatal("startup path recorded an input already claimed by cleanup")
	}
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read final thread error = %v", err)
	}
	prompts := 0
	for _, item := range record.Items {
		if item.Text == prompt {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("final prompt count = %d, want 1: %#v", prompts, record.Items)
	}
	router.clearActiveRuntimeTurn(threadID, turnID)
}

// Rust #64002 also parks an explicitly empty input when the submission only
// carries additional context. Cleanup must record that context before startup
// can lose ownership, and the startup path must not record it a second time.
func TestRuntimeTurnContextOnlyInputSurvivesSuspensionRaceLikeRust(t *testing.T) {
	for _, test := range []struct {
		name     string
		features string
		kind     turn.AdditionalContextKind
		wantType string
		wantRole string
	}{
		{name: "untrusted message", features: "[features]\nuntrusted_as_tool_output = false\n", kind: turn.AdditionalContextUntrusted, wantType: "message", wantRole: "user"},
		{name: "untrusted tool output", features: "[features]\nuntrusted_as_tool_output = true\n", kind: turn.AdditionalContextUntrusted, wantType: "function_call_output"},
		{name: "application message", features: "[features]\nuntrusted_as_tool_output = true\n", kind: turn.AdditionalContextApplication, wantType: "message", wantRole: "developer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			router, _, _, store := newAdditionalContextTestRouter(t, test.features)
			defer router.Close()
			cwd := t.TempDir()
			threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
			if threadStart.Error != nil {
				t.Fatalf("thread start error: %+v", threadStart.Error)
			}
			threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
			record, err := store.Read(session.ThreadID(threadID), true, true)
			if err != nil {
				t.Fatalf("Read thread before rollout error = %v", err)
			}
			recorder, err := router.services.ThreadRouter.newThreadRolloutRecorder(record, time.Now().UTC())
			if err != nil || recorder == nil {
				t.Fatalf("newThreadRolloutRecorder() = %#v, %v", recorder, err)
			}
			rolloutPath := recorder.Path()
			if err := recorder.Close(); err != nil {
				t.Fatalf("close initial rollout recorder error = %v", err)
			}
			const (
				turnID       = "turn-context-only-suspended-startup"
				contextKey   = "browser_info"
				contextValue = "context retained across suspension"
			)
			params := &turn.TurnStartParams{
				ThreadID: threadID,
				CWD:      cwd,
				AdditionalContext: map[string]turn.AdditionalContextEntry{
					contextKey: {Kind: test.kind, Value: contextValue},
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			if err := router.registerTrackedActiveRuntimeTurn(threadID, turnID, cancel, time.Now().UTC().UnixMilli(), params); err != nil {
				t.Fatalf("registerTrackedActiveRuntimeTurn() error = %v", err)
			}
			if !router.parkRuntimeTurnInitialInput(threadID, turnID, params) {
				t.Fatal("context-only input was not parked with the active turn")
			}
			router.armRuntimeTurnInitialInputPersistence(ctx, threadID, turnID)

			cancel()
			deadline := time.Now().Add(2 * time.Second)
			for {
				record, err = store.Read(session.ThreadID(threadID), true, true)
				if err != nil {
					t.Fatalf("Read thread error = %v", err)
				}
				contexts := contextSessionItemCount(record, contextValue)
				if contexts == 1 {
					break
				}
				if contexts > 1 {
					t.Fatalf("suspended context recorded %d times: %#v", contexts, record.Items)
				}
				if time.Now().After(deadline) {
					t.Fatal("suspended context-only input was not recorded by cleanup")
				}
				time.Sleep(10 * time.Millisecond)
			}

			if router.persistRuntimeTurnInitialInput(threadID, turnID, params, time.Now()) {
				t.Fatal("startup path recorded context already claimed by cleanup")
			}
			router.additionalContextMu.Lock()
			stored, ok := router.additionalContext[threadID][contextKey]
			router.additionalContextMu.Unlock()
			if !ok || stored.value != contextValue {
				t.Fatalf("retained context = %#v, want %q", stored, contextValue)
			}
			record, err = store.Read(session.ThreadID(threadID), true, true)
			if err != nil {
				t.Fatalf("Read final thread error = %v", err)
			}
			if contexts := contextSessionItemCount(record, contextValue); contexts != 1 {
				t.Fatalf("final context count = %d, want 1: %#v", contexts, record.Items)
			}
			for _, item := range record.Items {
				if !strings.Contains(item.Text, contextValue) {
					continue
				}
				if item.Type != test.wantType || item.Role != test.wantRole {
					t.Fatalf("context item type/role = %q/%q, want %q/%q: %#v", item.Type, item.Role, test.wantType, test.wantRole, item)
				}
			}
			cold, err := rollout.RecordFromPath(rolloutPath, false)
			if err != nil {
				t.Fatalf("reload rollout error = %v", err)
			}
			if contexts := contextSessionItemCount(cold, contextValue); contexts != 1 {
				t.Fatalf("cold context count = %d, want 1: %#v", contexts, cold.Items)
			}
			if !router.persistRuntimeTurnAdditionalContext(threadID, turnID, params, time.Now()) {
				t.Fatal("idempotent context persistence retry reported no durable input")
			}
			retried, err := store.Read(session.ThreadID(threadID), true, true)
			if err != nil {
				t.Fatalf("Read retried thread error = %v", err)
			}
			if contexts := contextSessionItemCount(retried, contextValue); contexts != 1 {
				t.Fatalf("retried context count = %d, want 1: %#v", contexts, retried.Items)
			}
			cold, err = rollout.RecordFromPath(rolloutPath, false)
			if err != nil {
				t.Fatalf("reload retried rollout error = %v", err)
			}
			if contexts := contextSessionItemCount(cold, contextValue); contexts != 1 {
				t.Fatalf("retried cold context count = %d, want 1: %#v", contexts, cold.Items)
			}
			router.clearActiveRuntimeTurn(threadID, turnID)
		})
	}
}

func TestRuntimeTurnStartupClaimsSubmissionWithoutEarlyContextPersistenceLikeRust(t *testing.T) {
	router, _, _, store := newAdditionalContextTestRouter(t, "[features]\nuntrusted_as_tool_output = true\n")
	defer router.Close()
	cwd := t.TempDir()
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read thread before rollout error = %v", err)
	}
	recorder, err := router.services.ThreadRouter.newThreadRolloutRecorder(record, time.Now().UTC())
	if err != nil || recorder == nil {
		t.Fatalf("newThreadRolloutRecorder() = %#v, %v", recorder, err)
	}
	rolloutPath := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatalf("close initial rollout recorder error = %v", err)
	}
	const (
		turnID       = "turn-context-only-startup-wins"
		prompt       = "prompt persisted by startup owner"
		contextValue = "context persisted by startup owner"
	)
	params := &turn.TurnStartParams{
		ThreadID: threadID,
		CWD:      cwd,
		Prompt:   prompt,
		AdditionalContext: map[string]turn.AdditionalContextEntry{
			"browser_info": {Kind: turn.AdditionalContextUntrusted, Value: contextValue},
		},
	}
	if err := router.registerTrackedActiveRuntimeTurn(threadID, turnID, func() {}, time.Now().UTC().UnixMilli(), params); err != nil {
		t.Fatalf("registerTrackedActiveRuntimeTurn() error = %v", err)
	}
	if !router.parkRuntimeTurnInitialInput(threadID, turnID, params) {
		t.Fatal("context-only input was not parked with the active turn")
	}
	if !router.persistRuntimeTurnInitialPrompt(threadID, turnID, params, time.Now()) {
		t.Fatal("startup owner did not persist the prompt")
	}
	if router.persistPendingRuntimeTurnInput(threadID, turnID) {
		t.Fatal("cleanup reclaimed input already owned by startup")
	}
	record, err = store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read final thread error = %v", err)
	}
	if contexts := contextSessionItemCount(record, contextValue); contexts != 0 {
		t.Fatalf("startup context count = %d, want deferred persistence: %#v", contexts, record.Items)
	}
	if prompts := contextSessionItemCount(record, prompt); prompts != 1 {
		t.Fatalf("startup prompt count = %d, want 1: %#v", prompts, record.Items)
	}
	cold, err := rollout.RecordFromPath(rolloutPath, false)
	if err != nil {
		t.Fatalf("reload rollout error = %v", err)
	}
	if contexts := contextSessionItemCount(cold, contextValue); contexts != 0 {
		t.Fatalf("cold startup context count = %d, want deferred persistence: %#v", contexts, cold.Items)
	}
	if prompts := contextSessionItemCount(cold, prompt); prompts != 1 {
		t.Fatalf("cold startup prompt count = %d, want 1: %#v", prompts, cold.Items)
	}
	router.clearActiveRuntimeTurn(threadID, turnID)
}

func contextSessionItemCount(record *session.Record, value string) int {
	if record == nil {
		return 0
	}
	count := 0
	for _, item := range record.Items {
		if strings.Contains(item.Text, value) {
			count++
		}
	}
	return count
}
