package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// Rust parity: #65473 "Respect thread auto-compaction settings in background
// compaction". Rust keeps the policy in `compact::AutoCompactionDisabled`
// thread extension data behind `Session::allows_auto_compaction()` and consults
// it from every automatic compaction path.

func TestThreadAutoCompactionPolicyLikeRust(t *testing.T) {
	if !threadAllowsAutoCompaction(nil) {
		t.Fatal("a nil record must keep automatic compaction enabled")
	}
	plain := &session.Record{Metadata: session.Metadata{}}
	if !threadAllowsAutoCompaction(plain) {
		t.Fatal("an unmarked thread must allow automatic compaction")
	}
	markThreadAutoCompactionDisabled(plain)
	if threadAllowsAutoCompaction(plain) {
		t.Fatal("the disabled marker must turn automatic compaction off")
	}
	if plain.Metadata.Extra[autoCompactionDisabledKey] != true {
		t.Fatalf("recorded extra = %#v", plain.Metadata.Extra)
	}
	// The marker survives an empty extra map without panicking.
	empty := &session.Record{}
	markThreadAutoCompactionDisabled(empty)
	if threadAllowsAutoCompaction(empty) {
		t.Fatal("marking a record with no metadata must still disable compaction")
	}
}

// Rust thread_processor.rs inserts `AutoCompactionDisabled` into every
// prediction fork's thread extension data.
func TestPredictionForkDisablesAutoCompactionLikeRust(t *testing.T) {
	router, threadID := newPredictionMCPForkRouter(t, "gpt-6.1-sol", predictionMCPForkItems(), nil)
	result := handlePredictionMCPFork(t, router, threadID, false)
	record := loadEphemeralForkRecord(t, router, result.Thread.ID)
	if threadAllowsAutoCompaction(record) {
		t.Fatalf("prediction fork record = %#v, want automatic compaction disabled", record.Metadata.Extra)
	}
	if !router.allowsAutoCompactionForThread(result.Thread.ID) {
		return
	}
	t.Fatal("allowsAutoCompactionForThread() did not read the fork's marker")
}

// Rust `async_compaction::enabled` now includes `allows_auto_compaction()`, so a
// thread that disables automatic compaction never starts speculative work.
func TestBackgroundCompactionHonorsThreadPolicyLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	record := &session.Record{
		ID: "thread-background-policy", SessionID: "thread-background-policy",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}
	markThreadAutoCompactionDisabled(record)
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	runner := &recordingCompactRunner{summary: "unused summary"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:  NewRouter(store),
		Config:        config.NewConfigService(t.TempDir()),
		CompactRunner: runner,
	})
	t.Cleanup(func() { _ = router.Close() })
	runConfig := &appTurnRunConfig{Model: "gpt-5.4", ProviderID: model.OpenAIProviderID, Config: asyncCompactionTestConfig(65, false, 0), Instructions: "instructions"}
	history := []compact.Item{{ID: "user", Type: "message", Role: "user", Kind: "user_message", Text: "hello"}}
	if router.maybeStartBackgroundCompaction(context.Background(), "thread-background-policy", "turn-background-policy", nil, runConfig, history, compact.PhaseMidTurn, &compact.TokenStatus{ActiveContextTokens: 200_000}) {
		t.Fatal("background compaction started on a thread that disables it")
	}
	if state := router.threads.existingAsyncCompactionState("thread-background-policy"); state != nil {
		t.Fatal("a disabled thread must not keep background compaction state")
	}
	if runner.request != nil {
		t.Fatalf("background compaction request = %#v", runner.request)
	}
}

// Rust core/src/session/turn.rs gates post-turn summarization on
// `auto_summarization_enabled`, which starts with `allows_auto_compaction()`.
func TestRuntimeRouterPostTurnCompactHonorsThreadPolicyLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	runner := &recordingCompactRunner{summary: "unused summary"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:  NewRouter(store),
		Turns:         turn.NewTurnService(),
		Agent:         &postTurnCompactRuntimeAgent{usage: model.AgentUsage{InputTokens: 5000, OutputTokens: 100}},
		ThreadStatus:  NewThreadStatusManager(),
		CompactRunner: runner,
	})
	t.Cleanup(func() { _ = router.Close() })
	router.SetNotificationSink(sink)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    t.TempDir(),
		Prompt: "seed",
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read thread error = %v", err)
	}
	markThreadAutoCompactionDisabled(record)
	if err := store.Save(record); err != nil {
		t.Fatalf("Save thread error = %v", err)
	}
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "finish the turn",
		Config: map[string]any{
			"model_post_turn_compact_threshold_percent": 50,
			"model_context_window":                      10000,
		},
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)

	if runner.request != nil {
		t.Fatalf("post-turn compaction request = %#v, want none", runner.request)
	}
	record, err = store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read thread error = %v", err)
	}
	if _, ok := record.Metadata.Extra["compaction_phase"]; ok {
		t.Fatalf("compaction_phase = %#v, want none", record.Metadata.Extra["compaction_phase"])
	}
}

// Rust core/src/session/turn.rs keeps the mid-turn roll-over (and the
// `new_context` reset it may carry) behind `auto_compaction_enabled`.
func TestMidTurnRollOverHonorsThreadPolicyLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	record := &session.Record{
		ID: "thread-mid-turn-policy", SessionID: "thread-mid-turn-policy",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}
	markThreadAutoCompactionDisabled(record)
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	runner := &recordingCompactRunner{summary: "unused summary"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:  NewRouter(store),
		Config:        config.NewConfigService(t.TempDir()),
		CompactRunner: runner,
	})
	t.Cleanup(func() { _ = router.Close() })
	runConfig := &appTurnRunConfig{
		Model:      "gpt-5.4",
		ProviderID: model.OpenAIProviderID,
		Config: &config.Config{Values: map[string]any{
			"model_auto_compact_token_limit":   1000,
			"model_context_window":             1000,
			"model_auto_compact_token_percent": 100,
		}},
	}
	router.requestNewContextWindow("thread-mid-turn-policy")
	compaction := router.midTurnSamplingCompaction(
		"thread-mid-turn-policy", "turn-mid-turn-policy", "", &turn.TurnStartParams{ThreadID: "thread-mid-turn-policy", Model: "gpt-5.4"}, runConfig, now,
		&session.LiveThreadItems{}, nil,
	)
	if compaction == nil {
		t.Fatal("midTurnSamplingCompaction() returned no callback")
	}
	result, err := compaction(&turn.SamplingCompactionContext{
		Context:  context.Background(),
		Response: &model.AgentResponse{Usage: model.AgentUsage{InputTokens: 900_000, OutputTokens: 10}},
		Result:   &turn.AgentLoopResult{},
	})
	if err != nil {
		t.Fatalf("mid-turn compaction error = %v", err)
	}
	if result != nil {
		t.Fatalf("mid-turn compaction result = %#v, want none", result)
	}
	if runner.request != nil {
		t.Fatalf("mid-turn compaction request = %#v, want none", runner.request)
	}
	// Rust short-circuits `auto_compaction_enabled && ... &&
	// take_new_context_window_request()`, so a disabled thread leaves the reset
	// request pending instead of consuming it.
	if !router.takeNewContextWindowRequest("thread-mid-turn-policy") {
		t.Fatal("a disabled thread consumed the pending new_context reset")
	}
}

// Rust new_context_window.rs refuses the tool with a model-visible error when
// the thread disables automatic compaction.
func TestNewContextWindowRefusalHonorsThreadPolicyLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	record := &session.Record{
		ID: "thread-new-context-policy", SessionID: "thread-new-context-policy",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	cfg := &config.Config{Values: map[string]any{"features": map[string]any{"token_budget": true}}}

	allowed := router.newContextWindowRequesterForTurn("thread-new-context-policy", cfg)
	if allowed == nil {
		t.Fatal("new_context requester is missing for an allowed thread")
	}
	if err := allowed(); err != nil {
		t.Fatalf("allowed request error = %v", err)
	}
	if !router.takeNewContextWindowRequest("thread-new-context-policy") {
		t.Fatal("an allowed thread must record the new_context request")
	}

	record, err := store.Read(session.ThreadID("thread-new-context-policy"), true, true)
	if err != nil {
		t.Fatalf("Read thread error = %v", err)
	}
	markThreadAutoCompactionDisabled(record)
	if err := store.Save(record); err != nil {
		t.Fatalf("Save thread error = %v", err)
	}
	refused := router.newContextWindowRequesterForTurn("thread-new-context-policy", cfg)
	if refused == nil {
		t.Fatal("new_context requester is missing for a disabled thread")
	}
	if err := refused(); err == nil || err.Error() != newContextWindowDisabledMessage {
		t.Fatalf("refused request error = %v, want %q", err, newContextWindowDisabledMessage)
	}
	if router.takeNewContextWindowRequest("thread-new-context-policy") {
		t.Fatal("a disabled thread must not record the new_context request")
	}
}
