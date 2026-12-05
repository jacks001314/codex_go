package appserver

import (
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/tool"
	"codex_go/turn"
)

// Rust #65829 publishes get_goal/create_goal/update_goal as the `goals`
// namespace instead of plain function tools.
func TestGoalToolSpecsUseGoalsNamespaceLikeRust(t *testing.T) {
	specs := tool.GoalToolSpecs(tool.ExposureDeferredModelOnly)
	if len(specs) != 3 {
		t.Fatalf("goal specs = %d, want 3", len(specs))
	}
	wantNames := []string{tool.GoalGetToolName, tool.GoalCreateToolName, tool.GoalUpdateToolName}
	for i, spec := range specs {
		if spec.Name.Namespace != tool.GoalNamespace || spec.Name.Name != wantNames[i] {
			t.Fatalf("goal spec[%d] name = %#v, want %s.%s", i, spec.Name, tool.GoalNamespace, wantNames[i])
		}
		if spec.NamespaceDescription != "Tools in the goals namespace." {
			t.Fatalf("goal spec[%d] namespace description = %q", i, spec.NamespaceDescription)
		}
		if spec.Exposure != tool.ExposureDeferredModelOnly {
			t.Fatalf("goal spec[%d] exposure = %q", i, spec.Exposure)
		}
	}
}

func TestGoalNamespaceSerializesLikeRust(t *testing.T) {
	tools := model.ResponsesToolsFromSpecs(tool.GoalToolSpecs(tool.ExposureModelVisible))
	if len(tools) != 1 {
		t.Fatalf("serialized goal tools = %#v, want one namespace", tools)
	}
	namespace, ok := tools[0].(map[string]any)
	if !ok || namespace["type"] != "namespace" || namespace["name"] != "goals" {
		t.Fatalf("serialized goal namespace = %#v", tools[0])
	}
	if namespace["description"] != "Tools in the goals namespace." {
		t.Fatalf("serialized goal namespace description = %#v", namespace["description"])
	}
	children, ok := namespace["tools"].([]map[string]any)
	if !ok || len(children) != 3 {
		t.Fatalf("serialized goal children = %#v", namespace["tools"])
	}
	var names []string
	for _, child := range children {
		names = append(names, child["name"].(string))
		if child["type"] != "function" {
			t.Fatalf("goal child = %#v", child)
		}
	}
	if strings.Join(names, ",") != "create_goal,get_goal,update_goal" {
		t.Fatalf("goal child names = %v", names)
	}
}

// Rust #65757 defers the goal namespace only while the model and tool policy
// can still reach it through tool_search.
func TestGoalToolsDeferByDefaultLikeRust(t *testing.T) {
	searchModel := &model.ModelInfo{SupportsSearchTool: true}
	plainModel := &model.ModelInfo{}
	toolSearchAllowed := []string{"tool_search", "shell"}
	withoutToolSearch := []string{"shell"}
	for _, tc := range []struct {
		name    string
		cfg     *config.Config
		info    *model.ModelInfo
		params  *turn.TurnStartParams
		allowed *[]string
		want    bool
	}{
		{name: "default on", cfg: &config.Config{Values: map[string]any{}}, info: searchModel, want: true},
		{name: "feature off", cfg: &config.Config{Values: map[string]any{"features": map[string]any{"defer_goal_tools": false}}}, info: searchModel},
		{name: "model without search", cfg: &config.Config{Values: map[string]any{}}, info: plainModel},
		{name: "missing model", cfg: &config.Config{Values: map[string]any{}}},
		{name: "allowlist keeps tool search", cfg: &config.Config{Values: map[string]any{}}, info: searchModel, allowed: &toolSearchAllowed, want: true},
		{name: "allowlist drops tool search", cfg: &config.Config{Values: map[string]any{}}, info: searchModel, allowed: &withoutToolSearch},
		{name: "dynamic tool shadows search", cfg: &config.Config{Values: map[string]any{}}, info: searchModel, params: &turn.TurnStartParams{DynamicTools: []turn.DynamicToolSpec{{Name: "tool_search"}}}},
		{name: "dynamic namespace shadows search", cfg: &config.Config{Values: map[string]any{}}, info: searchModel, params: &turn.TurnStartParams{DynamicTools: []turn.DynamicToolSpec{{Namespace: &turn.DynamicToolNamespaceSpec{Name: "tool_search"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goalToolsDeferredForTurn(tc.cfg, tc.info, tc.params, tc.allowed); got != tc.want {
				t.Fatalf("goalToolsDeferredForTurn = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGoalToolExecutorsUseDeferredNamespaceLikeRust(t *testing.T) {
	router, _, threadID := newGoalToolTestRouter(t)
	executors := router.goalToolExecutorsForTurnWithExposure(
		&config.Config{Values: map[string]any{}},
		threadID,
		"turn-1",
		tool.ExposureDeferredModelOnly,
	)
	if len(executors) != 3 {
		t.Fatalf("goal executors = %d, want 3", len(executors))
	}
	for _, executor := range executors {
		spec := executor.Spec()
		if spec.Name.Namespace != "goals" || spec.Exposure != tool.ExposureDeferredModelOnly {
			t.Fatalf("goal executor spec = %#v", spec)
		}
	}
}

// Rust #65757 end to end: deferred goal tools are indexed by native
// tool_search, appear as a deferred namespace in the hint inventory, and are
// reachable; disabling defer_goal_tools keeps them direct and registers no
// search tool for them.
func TestDeferredGoalToolsRegisterToolSearchLikeRust(t *testing.T) {
	router, _, threadID := newGoalToolTestRouter(t)
	deferred := router.goalToolExecutorsForTurnWithExposure(
		&config.Config{Values: map[string]any{}},
		threadID,
		"turn-1",
		tool.ExposureDeferredModelOnly,
	)
	options := turn.DefaultToolRegistryOptions(t.TempDir())
	options.ExtraTools = deferred
	options.EnableToolSearch = true
	// Keep the deferred catalog limited to the goal tools so tool_search exists
	// only because of them.
	options.EnableAgents = false
	registry, err := turn.BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry(deferred) error = %v", err)
	}
	search, ok := registry.Lookup(tool.PlainName(tool.ToolSearchName))
	if !ok {
		t.Fatal("deferred goal tools did not register tool_search")
	}
	info := tool.CollectToolNamespacesInfo(registry, nil, registry.ModelVisibleSpecs())
	goals, ok := info[tool.GoalNamespace]
	if !ok {
		t.Fatalf("tool inventory = %#v, want a goals namespace", info)
	}
	for _, name := range []string{tool.GoalGetToolName, tool.GoalCreateToolName, tool.GoalUpdateToolName} {
		function, ok := goals.Functions[name]
		if !ok || !function.Deferred || function.Direct {
			t.Fatalf("goal function %s inventory = %#v", name, function)
		}
	}
	output, err := search.Execute(t.Context(), &tool.Invocation{
		ToolName: tool.PlainName(tool.ToolSearchName),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"query":"goal"}`},
	})
	if err != nil {
		t.Fatalf("tool_search Execute() error = %v", err)
	}
	for _, name := range []string{"get_goal", "create_goal", "update_goal"} {
		if !strings.Contains(output.Body, name) {
			t.Fatalf("tool_search output missing %s: %s", name, output.Body)
		}
	}

	direct := router.goalToolExecutorsForTurnWithExposure(
		&config.Config{Values: map[string]any{}},
		threadID,
		"turn-1",
		tool.ExposureModelVisible,
	)
	options = turn.DefaultToolRegistryOptions(t.TempDir())
	options.ExtraTools = direct
	options.EnableToolSearch = true
	options.EnableAgents = false
	directRegistry, err := turn.BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry(direct) error = %v", err)
	}
	if _, ok := directRegistry.Lookup(tool.PlainName(tool.ToolSearchName)); ok {
		t.Fatal("direct goal tools must not register tool_search")
	}
}
