package appserver

// Mirrors Rust #68048: the active model's defer_environment_context field
// controls both the prompt content (environment IDs instead of inline facts)
// and the availability of the environment_info tool.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/tool"
	"codex_go/turn"
)

func newEnvironmentDeferralTestRouter(t *testing.T, modelID string, deferContext bool) (*RuntimeRouter, string) {
	t.Helper()
	cwd := t.TempDir()
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "/bin/sh"}, cwd)
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "local", ExecServerURL: "ws://127.0.0.1:1"}); err != nil {
		t.Fatalf("EnvironmentManager.Add() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		Config:      config.NewConfigService(t.TempDir()),
		Environment: manager,
		DefaultCWD:  cwd,
		Models: model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
			Slug:                    modelID,
			ToolMode:                model.ToolModeDirect,
			DeferEnvironmentContext: deferContext,
			ContextWindow:           200000,
		}}})),
	})
	t.Cleanup(func() { _ = router.Close() })
	return router, cwd
}

func environmentContextText(t *testing.T, items []any) string {
	t.Helper()
	return strings.Join(messageInputTextsForRole(items, "user"), "\n")
}

func TestEnvironmentContextDeferralFollowsModelCatalogLikeRust(t *testing.T) {
	router, cwd := newEnvironmentDeferralTestRouter(t, "defer-env-model", true)
	params := &turn.TurnStartParams{
		ThreadID:     "thread-defer-env",
		CWD:          cwd,
		Model:        "defer-env-model",
		Environments: []map[string]any{{"environmentId": "local"}},
	}
	cfg := &config.Config{Values: map[string]any{}}

	items, _, err := router.turnEnvironmentContextInputItemForTurn(context.Background(), params.ThreadID, "turn-defer", params, cfg)
	if err != nil {
		t.Fatalf("turnEnvironmentContextInputItemForTurn() error = %v", err)
	}
	text := environmentContextText(t, items)
	if !strings.Contains(text, `<environment_context><environment id="local"/></environment_context>`) {
		t.Fatalf("deferred environment context = %q", text)
	}
	if strings.Contains(text, "<cwd>") || strings.Contains(text, "<shell>") {
		t.Fatalf("deferred environment context leaked inline facts: %q", text)
	}

	// The same turn under a model without the field keeps the inline layout.
	router.services.Models = model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug:          "inline-env-model",
		ToolMode:      model.ToolModeDirect,
		ContextWindow: 200000,
	}}}))
	params.Model = "inline-env-model"
	items, _, err = router.turnEnvironmentContextInputItemForTurn(context.Background(), params.ThreadID, "turn-inline", params, cfg)
	if err != nil {
		t.Fatalf("inline turnEnvironmentContextInputItemForTurn() error = %v", err)
	}
	text = environmentContextText(t, items)
	if !strings.Contains(text, "<cwd>") {
		t.Fatalf("inline environment context missing cwd: %q", text)
	}
	if strings.Contains(text, `<environment id="local"/>`) {
		t.Fatalf("inline environment context kept the roster: %q", text)
	}
}

func TestEnvironmentInfoToolFollowsModelDeferralLikeRust(t *testing.T) {
	router, cwd := newEnvironmentDeferralTestRouter(t, "defer-env-model", true)
	params := &turn.TurnStartParams{
		ThreadID:     "thread-defer-tool",
		CWD:          cwd,
		Model:        "defer-env-model",
		Environments: []map[string]any{{"environmentId": "local"}},
	}
	toolRouter, err := router.toolRouterForTurn(cwd, params, "turn-defer-tool")
	if err != nil {
		t.Fatalf("toolRouterForTurn() error = %v", err)
	}
	output, err := toolRouter.Dispatch(context.Background(), &tool.Invocation{
		CallID:   "environment-info",
		ToolName: tool.PlainName("environment_info"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"environment_id":"local"}`},
	})
	if err != nil {
		t.Fatalf("environment_info dispatch error = %v", err)
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(output.Body), &info); err != nil {
		t.Fatalf("environment_info body = %q: %v", output.Body, err)
	}
	// An unreachable executor starts in the "starting" state; the model-facing
	// status must never leak the snapshot's "available" spelling.
	if info["id"] != "local" || info["status"] == "" || info["status"] == "available" || info["cwd"] == "" {
		t.Fatalf("environment_info = %#v", info)
	}

	router.services.Models = model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug:          "inline-env-model",
		ToolMode:      model.ToolModeDirect,
		ContextWindow: 200000,
	}}}))
	params.Model = "inline-env-model"
	inlineRouter, err := router.toolRouterForTurn(cwd, params, "turn-inline-tool")
	if err != nil {
		t.Fatalf("inline toolRouterForTurn() error = %v", err)
	}
	if _, ok := inlineRouter.Registry().Spec(tool.PlainName("environment_info")); ok {
		t.Fatal("environment_info registered for a model that keeps environment context inline")
	}
}

func TestEnvironmentRosterDiffLikeRust(t *testing.T) {
	roster := environmentWorldStateSection{Roster: []string{"local"}}
	current, fragment := roster.renderDiff(environmentWorldStateSection{}, false, nil)
	if fragment != `<environment id="local"/>` {
		t.Fatalf("initial roster fragment = %q", fragment)
	}
	if _, unchanged := current.renderDiff(current, true, nil); unchanged != "" {
		t.Fatalf("unchanged roster re-rendered: %q", unchanged)
	}
	inline := environmentWorldStateSection{Environments: map[string]environmentWorldStateEnvironment{
		"local": {CWD: "/workspace", Status: environmentStatusAvailable},
	}}
	if _, rerendered := inline.renderDiff(current, true, nil); !strings.Contains(rerendered, "<cwd>") {
		t.Fatalf("inline snapshot after roster = %q", rerendered)
	}
}
