package appserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"testing"

	"codex_go/config"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/turn"
)

func stepToolPlanCatalog() model.ModelsResponse {
	return model.ModelsResponse{Models: []model.ModelInfo{
		{
			Slug:                       "turn-model",
			DisplayName:                "Turn Model",
			Visibility:                 model.VisibilityList,
			SupportedInAPI:             true,
			ApplyPatchToolType:         "freeform",
			ToolMode:                   model.ToolModeDirect,
			ExperimentalSupportedTools: []string{"clock"},
		},
		{
			Slug:           "step-model",
			DisplayName:    "Step Model",
			Visibility:     model.VisibilityList,
			SupportedInAPI: true,
			ToolMode:       model.ToolModeCodeModeOnly,
		},
	}}
}

func stepToolPlanTestRouter(t *testing.T) *RuntimeRouter {
	t.Helper()
	return NewRuntimeRouter(RuntimeServices{
		Models: model.NewModelService(model.NewStaticModelsManager(stepToolPlanCatalog())),
	})
}

// Rust #44242 plans a later sampling step from that step's captured settings.
// The Go host keeps the turn's assembled tool options and re-derives only the
// model-dependent half for the step's model, leaving the turn's template alone.
func TestStepToolRegistryOptionsFollowTheStepModelLikeRust(t *testing.T) {
	router := stepToolPlanTestRouter(t)
	cwd := t.TempDir()
	threadID, turnID := "thread-step-plan", "turn-step-plan"
	template := turn.DefaultToolRegistryOptions(cwd)
	template.Model = "turn-model"
	template.ToolMode = model.ToolModeDirect
	template.EnableApplyPatch = true
	template.ExperimentalSupportedTools = []string{"clock"}
	router.rememberTurnToolOptions(threadID, turnID, cwd, &turn.TurnStartParams{ThreadID: threadID, Model: "turn-model"}, nil, template)

	planForStep := router.stepToolPlanForTurn(threadID, turnID)
	if planForStep == nil {
		t.Fatalf("stepToolPlanForTurn() = nil, want a plan builder")
	}
	restored, err := planForStep("turn-model")
	if err != nil || restored == nil || restored.Router == nil {
		t.Fatalf("turn-model step plan = %#v, %v; want the turn plan restored", restored, err)
	}
	if restored.Router.ToolMode() != model.ToolModeDirect {
		t.Fatalf("restored router tool mode = %q, want the turn plan", restored.Router.ToolMode())
	}
	inputs, ok := router.rememberedTurnToolInputs(threadID, turnID)
	if !ok {
		t.Fatalf("rememberedTurnToolInputs() = missing, want the turn's inputs")
	}
	options, hostedTools, err := router.stepToolRegistryOptions(inputs, "step-model")
	if err != nil {
		t.Fatalf("stepToolRegistryOptions() error = %v", err)
	}
	if options.Model != "step-model" {
		t.Fatalf("step options model = %q, want the step model", options.Model)
	}
	if options.ToolMode != model.ToolModeCodeModeOnly {
		t.Fatalf("step options tool mode = %q, want %q", options.ToolMode, model.ToolModeCodeModeOnly)
	}
	if options.EnableApplyPatch {
		t.Fatalf("step options still advertise apply_patch for a model without apply_patch_tool_type")
	}
	if len(options.ExperimentalSupportedTools) != 0 {
		t.Fatalf("step experimental tools = %#v, want the step catalog's entries", options.ExperimentalSupportedTools)
	}
	if len(hostedTools) != 0 {
		t.Fatalf("step hosted tools = %#v, want none without a config", hostedTools)
	}
	if template.Model != "turn-model" || template.ToolMode != model.ToolModeDirect || !template.EnableApplyPatch || len(template.ExperimentalSupportedTools) != 1 {
		t.Fatalf("turn template mutated by the step rebuild: %#v", template)
	}

	plan, err := router.buildStepToolPlan(inputs, "step-model")
	if err != nil {
		t.Fatalf("buildStepToolPlan() error = %v", err)
	}
	if plan == nil || plan.Router == nil {
		t.Fatalf("buildStepToolPlan() = %#v, want a rebuilt router", plan)
	}
	if !plan.ReplaceHostedTools {
		t.Fatalf("step plan does not replace the turn's hosted tools")
	}
	if plan.Router.ToolMode() != model.ToolModeCodeModeOnly {
		t.Fatalf("rebuilt router tool mode = %q, want %q", plan.Router.ToolMode(), model.ToolModeCodeModeOnly)
	}
}

// A step only rebuilds when the turn actually captured tool inputs and the
// step's model differs from the turn's; otherwise the turn plan stands.
func TestStepToolPlanRequiresTheTurnsOwnToolInputsLikeRust(t *testing.T) {
	router := stepToolPlanTestRouter(t)
	if plan, err := router.stepToolPlanForTurn("thread-without-inputs", "turn-1")("step-model"); err != nil || plan != nil {
		t.Fatalf("plan without turn inputs = %#v, %v; want the turn plan kept", plan, err)
	}

	cwd := t.TempDir()
	threadID := "thread-other-turn"
	template := turn.DefaultToolRegistryOptions(cwd)
	router.rememberTurnToolOptions(threadID, "turn-1", cwd, &turn.TurnStartParams{ThreadID: threadID, Model: "turn-model"}, nil, template)
	if plan, err := router.stepToolPlanForTurn(threadID, "turn-2")("step-model"); err != nil || plan != nil {
		t.Fatalf("plan from another turn's inputs = %#v, %v; want the turn plan kept", plan, err)
	}
}

func TestStepToolPlanRebuildsSearchMCPFromCapturedConfigLikeRust(t *testing.T) {
	router := stepToolPlanTestRouter(t)
	cwd := t.TempDir()
	threadID, turnID := "thread-search-step", "turn-search-step"
	cfg := &config.Config{Values: map[string]any{
		"use_search_mcp": true,
		"web_search":     "live",
		"features":       map[string]any{"apps": true},
		"tools": map[string]any{"web_search": map[string]any{
			"allowed_domains": []any{"step.example"},
		}},
	}}
	template := turn.DefaultToolRegistryOptions(cwd)
	template.Model = "turn-model"
	template.MCPSearch = &mcp.SearchMCPOptions{UseSearchMCP: &[]bool{false}[0], WebSearchMode: "cached"}
	router.rememberTurnToolOptions(threadID, turnID, cwd, &turn.TurnStartParams{ThreadID: threadID, Model: "turn-model"}, cfg, template)
	inputs, ok := router.rememberedTurnToolInputs(threadID, turnID)
	if !ok {
		t.Fatal("remembered inputs missing")
	}
	options, _, err := router.stepToolRegistryOptions(inputs, "step-model")
	if err != nil {
		t.Fatalf("stepToolRegistryOptions() error = %v", err)
	}
	if options.MCPSearch == nil || options.MCPSearch.UseSearchMCP == nil || !*options.MCPSearch.UseSearchMCP {
		t.Fatalf("step MCPSearch = %#v, want captured config selection", options.MCPSearch)
	}
	if options.MCPSearch.WebSearchMode != "live" || !reflect.DeepEqual(options.MCPSearch.AllowedDomains, []string{"step.example"}) {
		t.Fatalf("step MCPSearch = %#v", options.MCPSearch)
	}
	if template.MCPSearch == options.MCPSearch || template.MCPSearch.WebSearchMode != "cached" {
		t.Fatal("step rebuild mutated the turn-start MCPSearch template")
	}
}

func TestStepToolPlanSearchModelSwitchFailFallbackAndTemplateIsolationLikeRust(t *testing.T) {
	// The Search model selector gets a deep copy of the step MCP tools. On a
	// failed listing the step keeps the original definition while the
	// remembered turn template remains untouched for the next step's retry.
	router := stepToolPlanTestRouter(t)
	cwd := t.TempDir()
	threadID, turnID := "thread-search-model-step", "turn-search-model-step"
	cfg := &config.Config{Values: map[string]any{
		"use_search_mcp": true,
		"web_search":     "live",
		"features":       map[string]any{"apps": true},
	}}
	template := turn.DefaultToolRegistryOptions(cwd)
	template.Model = "turn-model"
	template.MCPTools = []mcp.RuntimeToolInfo{
		{ServerName: mcp.RuntimeCodexAppsMCPServerName, ConnectorID: mcp.SearchMCPConnectorID, HostOwnedApps: true, Tool: mcp.RuntimeTool{Name: "search_service.web_run", InputSchema: map[string]any{"properties": map[string]any{"query": map[string]any{"type": "string"}}}}},
	}
	router.rememberTurnToolOptions(threadID, turnID, cwd, &turn.TurnStartParams{ThreadID: threadID, Model: "turn-model"}, cfg, template)
	inputs, ok := router.rememberedTurnToolInputs(threadID, turnID)
	if !ok {
		t.Fatal("remembered inputs missing")
	}
	options, _, err := router.stepToolRegistryOptions(inputs, "step-model")
	if err != nil {
		t.Fatalf("stepToolRegistryOptions() error = %v", err)
	}
	if len(options.MCPTools) != 1 || options.MCPTools[0].Tool.Name != "search_service.web_run" {
		t.Fatalf("step MCP tools = %#v", options.MCPTools)
	}
	// Even when no live selector changes the definition, the step must own a
	// deep copy so later mutation cannot modify the turn template.
	options.MCPTools[0].Tool.InputSchema["properties"].(map[string]any)["n_results"] = map[string]any{"type": "integer"}
	if _, changed := template.MCPTools[0].Tool.InputSchema["properties"].(map[string]any)["n_results"]; changed {
		t.Fatalf("step MCP schema mutation leaked into turn template: %#v", template.MCPTools[0].Tool.InputSchema)
	}
}

func TestHostedToolsRestoreUsesCapturedConfigSnapshotLikeRust(t *testing.T) {
	home := writeConfig(t, "use_search_mcp = true\nfeatures.apps = true\nweb_search = \"live\"\nmodel_catalog_json = "+strconv.Quote(writeStepToolPlanCatalog(t))+"\n")
	router := NewRuntimeRouter(RuntimeServices{
		Config:     config.NewConfigService(home),
		Models:     model.NewModelService(model.NewStaticModelsManager(stepToolPlanCatalog())),
		HTTPClient: noNetworkHTTPDoer{},
	})
	captured := &config.Config{Values: map[string]any{
		"use_search_mcp":  true,
		"web_search":      "live",
		"features":        map[string]any{"apps": false},
		"model_providers": map[string]any{"custom": map[string]any{"name": "Custom", "base_url": "https://example.test/v1"}},
		"model_provider":  "custom",
	}}
	params := &turn.TurnStartParams{Model: "turn-model", CWD: t.TempDir()}
	hosted, err := router.hostedToolsForTurnWithConfig(captured, params)
	if err != nil {
		t.Fatalf("hostedToolsForTurnWithConfig() error = %v", err)
	}
	if !hostedToolsContainWebSearch(hosted) {
		t.Fatalf("captured config hosted tools = %#v, want native web_search", hosted)
	}
	current, err := router.hostedToolsForTurn(params)
	if err != nil {
		t.Fatalf("hostedToolsForTurn() error = %v", err)
	}
	if hostedToolsContainWebSearch(current) {
		t.Fatalf("current config hosted tools = %#v, search MCP should hide native search", current)
	}

	inputs := rememberedTurnToolInputs{params: *params, cfg: captured, options: turn.DefaultToolRegistryOptions(params.CWD)}
	restored, err := router.restoreTurnToolPlan(inputs)
	if err != nil {
		t.Fatalf("restoreTurnToolPlan() error = %v", err)
	}
	if !hostedToolsContainWebSearch(restored.HostedTools) {
		t.Fatalf("restoreTurnToolPlan() hosted tools = %#v, want captured native web_search", restored.HostedTools)
	}
}

func writeStepToolPlanCatalog(t *testing.T) string {
	t.Helper()
	encoded, err := json.Marshal(stepToolPlanCatalog())
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	path := t.TempDir() + "/models.json"
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	return path
}

func hostedToolsContainWebSearch(tools []any) bool {
	for _, raw := range tools {
		toolMap, ok := raw.(map[string]any)
		if ok && toolMap["type"] == "web_search" {
			return true
		}
	}
	return false
}

type noNetworkHTTPDoer struct{}

func (noNetworkHTTPDoer) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected network")
}
