package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/session"
)

// Rust #65287: V1 agent tools must not use a thread id to reach an agent owned by
// another session. Ownership is the session root of the target's parent lineage,
// so a live or unloaded foreign agent is reported as not found instead of being
// sent input, waited on, closed or resumed.
func TestV1AgentToolsEnforceSessionOwnershipLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	completed := []session.TurnSnapshot{{ID: "turn-1", Status: "completed"}}
	cwd := t.TempDir()
	records := []*session.Record{
		{ID: "own-root", SessionID: "own-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
			Metadata: session.Metadata{CWD: cwd, Model: "model", ModelProvider: "openai", AgentPath: "/root"}},
		{ID: "own-child", SessionID: "own-child", ParentThreadID: "own-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
			Metadata: session.Metadata{CWD: cwd, Model: "model", ModelProvider: "openai", AgentPath: "/root/worker", AgentDepth: 1, RolloutTurns: completed}},
		{ID: "foreign-root", SessionID: "foreign-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
			Metadata: session.Metadata{CWD: cwd, Model: "model", ModelProvider: "openai", AgentPath: "/root"}},
		{ID: "foreign-child", SessionID: "foreign-child", ParentThreadID: "foreign-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
			Metadata: session.Metadata{CWD: cwd, Model: "model", ModelProvider: "openai", AgentPath: "/root/worker", AgentDepth: 1, RolloutTurns: completed}},
	}
	for _, record := range records {
		if err := store.Create(record); err != nil {
			t.Fatalf("create %s: %v", record.ID, err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerForTurn(router, "own-root", "turn-1", "root-turn", "", "", cwd, 4, agent.VersionV1, nil).(*runtimeAgentController)

	if controller.rootID != "own-root" {
		t.Fatalf("controller session root = %q, want own-root", controller.rootID)
	}
	if !controller.ownsAgent("own-child") {
		t.Fatal("own child must belong to the controller session")
	}
	for _, foreign := range []string{"foreign-root", "foreign-child"} {
		if controller.ownsAgent(foreign) {
			t.Fatalf("%s must not belong to the controller session", foreign)
		}
	}

	// send_input reports a foreign agent as not found instead of starting a turn.
	message := "cross session"
	sent, err := controller.SendInput(context.Background(), &agent.SendInputArgs{Target: "foreign-child", Message: &message})
	if err != nil {
		t.Fatalf("send input error = %v", err)
	}
	if sent.SubmissionID != "" {
		t.Fatalf("submission id = %q, want the foreign agent to be rejected", sent.SubmissionID)
	}

	// wait_agent only observes the caller's own agents, so a foreign completed
	// agent is never reported as a completed agent.
	waited, err := controller.WaitAgent(context.Background(), &agent.WaitAgentArgs{Targets: []string{"own-child", "foreign-child"}})
	if err != nil {
		t.Fatalf("wait error = %v", err)
	}
	// Rust reports an unauthorized target as NotFound rather than exposing its
	// real status.
	if status := waited.Status["foreign-child"]; status.Kind != agent.AgentMessageStatusNotFound {
		t.Fatalf("foreign wait status = %#v, want notFound", status.Kind)
	}
	if status, ok := waited.Status["own-child"]; !ok || status.Kind != agent.AgentMessageStatusCompleted {
		t.Fatalf("wait status = %#v, want own-child completed", waited.Status)
	}

	// close_agent and resume_agent reject the foreign agent as well.
	if _, err := controller.CloseAgent(context.Background(), &agent.CloseAgentArgs{Target: "foreign-child"}); err == nil {
		t.Fatal("close of a foreign agent must fail")
	}
	resumed, err := controller.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: "foreign-child"})
	if err != nil {
		t.Fatalf("resume error = %v", err)
	}
	if resumed.Status.Kind != agent.AgentMessageStatusNotFound {
		t.Fatalf("resume status = %#v, want notFound", resumed.Status.Kind)
	}
}
