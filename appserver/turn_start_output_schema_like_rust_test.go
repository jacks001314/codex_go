package appserver

import (
	"sync"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

type turnStartLifecycleRecorder struct {
	mu     sync.Mutex
	inputs []TurnStartInput
}

func (r *turnStartLifecycleRecorder) OnTurnStart(input TurnStartInput) {
	r.mu.Lock()
	defer r.mu.Unlock()
	clone := input
	clone.CollaborationMode = cloneAnyMap(input.CollaborationMode)
	r.inputs = append(r.inputs, clone)
}

func (r *turnStartLifecycleRecorder) snapshot() []TurnStartInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]TurnStartInput(nil), r.inputs...)
}

// TestTurnStartInputReportsOutputSchemaLikeRust mirrors Rust #69508
// `TurnStartInput.has_output_schema`: extensions receive whether a JSON Schema
// constrains the turn's final assistant message, alongside the session,
// thread, and turn extension stores.
func TestTurnStartInputReportsOutputSchemaLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	threadIDs := []session.ThreadID{"thread-turn-start-schema-off", "thread-turn-start-schema-on"}
	for i, threadID := range threadIDs {
		sessionID := "session-turn-start-schema-off"
		if i == 1 {
			sessionID = "session-turn-start-schema-on"
		}
		if err := store.Create(&session.Record{ID: threadID, SessionID: sessionID}); err != nil {
			t.Fatalf("Create(%s) error = %v", threadID, err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		SteerMailbox: turn.NewSteerMailbox(),
		DefaultCWD:   t.TempDir(),
	})
	recorder := &turnStartLifecycleRecorder{}
	router.RegisterTurnStartContributor(recorder)

	schema := map[string]any{"type": "object"}
	for i, outputSchema := range []any{nil, schema} {
		response := router.Handle(requestWithInternalParams(MethodTurnStart, turn.TurnStartParams{
			ThreadID:          string(threadIDs[i]),
			Prompt:            "hello",
			OutputSchema:      outputSchema,
			CollaborationMode: map[string]any{"mode": "default"},
		}))
		if response.Error != nil {
			t.Fatalf("turn/start = %+v", response.Error)
		}
	}

	inputs := recorder.snapshot()
	if len(inputs) != 2 {
		t.Fatalf("turn-start lifecycle inputs = %d, want 2", len(inputs))
	}
	if inputs[0].HasOutputSchema {
		t.Fatalf("turn without output schema reported HasOutputSchema = true")
	}
	if !inputs[1].HasOutputSchema {
		t.Fatalf("turn with output schema reported HasOutputSchema = false")
	}
	for _, input := range inputs {
		if input.TurnID == "" || input.SessionStore == nil || input.ThreadStore == nil || input.TurnStore == nil {
			t.Fatalf("turn-start input context = %#v", input)
		}
		if input.CollaborationMode["mode"] != "default" {
			t.Fatalf("collaboration mode = %#v", input.CollaborationMode)
		}
	}
}
