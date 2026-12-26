package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

// TestCompactionReplacementKeepsMemoryFragmentsOnceLikeRust verifies the
// memory read-path fragments are reinstalled in a compaction replacement window
// (Rust build_initial_context_with_world_state contributes thread context to
// the replacement) and a later turn replays them exactly once.
func TestCompactionReplacementKeepsMemoryFragmentsOnceLikeRust(t *testing.T) {
	codexHome := memoryTestConfigDir(t, "[features]\nmemories = true\n[memories]\nuse_memories = true\n",
		config.MemoryVersionV1, "v1\n\ncompaction conventions: use tabs\n")
	home := t.TempDir()
	store := session.NewStore(home)
	cwd := t.TempDir()
	const threadID = "thread-memory-compaction"

	created := time.Now().UTC()
	record := &session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: created, UpdatedAt: created, RecencyAt: created,
		Metadata: session.Metadata{
			CWD: cwd, Model: "gpt-test",
			BaseInstructions: "Base instructions.",
			Extra:            map[string]any{},
		},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "first request", CreatedAt: created},
			{ID: "a1", Type: "agent_message", Role: "assistant", Text: "first answer", CreatedAt: created},
		},
	}
	if err := store.Save(record); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	agent := newRecordingRuntimeAgent("post-compaction answer")
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(codexHome),
		DefaultCWD:   cwd,
	})
	router.SetNotificationSink(sink)

	firstStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
	if firstStart.Error != nil {
		t.Fatalf("thread start error: %+v", firstStart.Error)
	}
	// Seed one turn with memory so the thread history carries the fragment.
	firstTurn := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: "seed"}))
	if firstTurn.Error != nil {
		t.Fatalf("first turn error: %+v", firstTurn.Error)
	}
	firstRequest := waitForRuntimeAgentRequest(t, agent)
	if parts := memoryInstructionInputItems(t, firstRequest.InputItems); len(parts) != 1 {
		t.Fatalf("first turn memory fragments = %d, want 1", len(parts))
	}
	waitForTurnCompletedStatus(t, sink, firstTurn.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)

	latest, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	replacement, err := router.buildCompactionReplacementContext(context.Background(), &runtimeCompactRequest{
		ThreadID: threadID, TurnID: "compact-memory", ReplacementModel: "gpt-test",
		ReplacementParams: &turn.TurnStartParams{ThreadID: threadID, Model: "gpt-test", CWD: cwd},
	}, latest)
	if err != nil {
		t.Fatalf("buildCompactionReplacementContext() error = %v", err)
	}
	replacementInputs := make([]any, 0, len(replacement.Items))
	for i := range replacement.Items {
		var decoded map[string]any
		if err := json.Unmarshal(replacement.Items[i].Raw, &decoded); err == nil {
			replacementInputs = append(replacementInputs, decoded)
		}
	}
	parts := memoryInstructionInputItems(t, replacementInputs)
	if len(parts) != 1 {
		t.Fatalf("compaction replacement memory fragments = %d, want 1", len(parts))
	}
	if !strings.Contains(parts[0], "compaction conventions: use tabs") {
		t.Fatalf("compaction replacement memory fragment lost the summary: %q", parts[0])
	}
	if strings.Contains(string(replacement.Items[0].Raw), "compaction conventions") {
		t.Fatalf("memory fragment must not be the window's base instructions: %s", replacement.Items[0].Raw)
	}

	// Install the replacement and run a later turn: the memory fragment is
	// replayed from history exactly once.
	latest.Items = sessionItemsFromCompactItems(replacement.Items, time.Now().UTC())
	if err := store.Save(latest); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	after := router.Handle(requestWithParams(t, IntID(3), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: "after compaction"}))
	if after.Error != nil {
		t.Fatalf("post-compaction turn error: %+v", after.Error)
	}
	afterRequest := waitForRuntimeAgentRequest(t, agent)
	if parts := memoryInstructionInputItems(t, afterRequest.InputItems); len(parts) != 1 {
		t.Fatalf("post-compaction memory fragments = %d, want 1:\n%#v", len(parts), afterRequest.InputItems)
	}
	if got := strings.Count(inputItemText(afterRequest.InputItems), "compaction conventions: use tabs"); got != 1 {
		t.Fatalf("post-compaction summary count = %d, want 1", got)
	}
	waitForTurnCompletedStatus(t, sink, after.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)
}
