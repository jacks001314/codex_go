package appserver

import (
	"context"
	"testing"

	"codex_go/model"
	"codex_go/turn"
)

func TestMessageFileEnvironmentStaysWithIssuingStep(t *testing.T) {
	const threadID, turnID = "file-environment-thread", "file-environment-turn"
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	for _, id := range []string{"first", "second"} {
		if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: id, ExecServerURL: "ws://localhost/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	first := map[string]any{"environmentId": "first", "cwd": `C:\work`, "workspaceRoots": []string{`C:\work\repo`}}
	second := map[string]any{"environmentId": "second", "cwd": "/other"}
	if err := router.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{
		ThreadID: threadID, Environments: []map[string]any{first},
	}); err != nil {
		t.Fatal(err)
	}
	capture := router.runtimeSamplingStepContext(threadID, turnID)
	firstStep := capture(context.Background(), "test-model", "")
	router.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
		active.Params.Environments = []map[string]any{second}
	})
	secondStep := capture(context.Background(), "test-model", "")
	for _, tc := range []struct {
		step          context.Context
		id, cwd, root string
	}{{secondStep, "second", "/other", "/other"}, {firstStep, "first", `C:\work`, `C:\work\repo`}} {
		item := model.AgentItem{Type: "agent_message"}
		projectAgentItemFileEnvironment(tc.step, &item)
		got := agentItemMessageFileEnvironment(item)
		if got == nil || got.EnvironmentID != tc.id || got.CWD == nil || *got.CWD != tc.cwd || len(got.WorkspaceRoots) != 1 || got.WorkspaceRoots[0] != tc.root {
			t.Fatalf("message environment = %+v, want %s %s %s", got, tc.id, tc.cwd, tc.root)
		}
	}
	router.threads.UpdateTurn(threadID, turnID, func(active *activeRuntimeTurn) {
		active.Params.Environments = []map[string]any{first, second}
	})
	if got := router.messageFileEnvironmentForTurn(threadID, turnID); got != nil {
		t.Fatalf("ambiguous file environment = %+v", got)
	}
}
