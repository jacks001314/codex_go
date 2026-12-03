package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// Mirrors the stored-path contract: the rollout recorder writes a thread's
// rollout at the path the thread recorded at start, even when the creating
// caller's timestamp differs (which previously produced a file the record did
// not point at, so the thread looked unmaterialized).
func TestRuntimeRouterThreadRolloutRecorderHonorsStoredPathLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	threadRouter := NewRouter(store)
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		ThreadStatus: NewThreadStatusManager(),
	})
	started := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{}))
	if started.Error != nil {
		t.Fatalf("thread start error: %+v", started.Error)
	}
	threadID := started.Result.(*ThreadStartResponse).Thread.ID
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("read started thread error: %v", err)
	}
	storedPath, _ := record.Metadata.Extra["rollout_path"].(string)
	if strings.TrimSpace(storedPath) == "" {
		t.Fatal("thread start did not record a rollout path")
	}
	// A caller-provided timestamp in a later second must not relocate the file.
	if err := threadRouter.createThreadRollout(record, time.Now().UTC().Add(5*time.Second)); err != nil {
		t.Fatalf("create started rollout error: %v", err)
	}
	if _, err := os.Stat(storedPath); err != nil {
		t.Fatalf("rollout was not written at the recorded path: %v", err)
	}

	// A cold router resumes the thread: it is materialized, so the resume must
	// not report "no rollout found".
	cold := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ThreadStatus: NewThreadStatusManager(),
	})
	resumed := cold.Handle(requestWithParams(t, IntID(2), MethodThreadResume, ThreadResumeParams{
		ThreadID: threadID, ExcludeTurns: true,
	}))
	if resumed.Error != nil {
		t.Fatalf("cold resume error: %+v", resumed.Error)
	}
}

// Mirrors Rust's `apply_requested_spawn_agent_model_overrides`: a requested spawn
// model is resolved against the catalog for the active multi-agent backend, its
// effort is validated against that model, and a model-only request adopts the
// model's default reasoning level.
func TestRuntimeAgentControllerResolvesSpawnModelOverridesLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "parent-model", ModelProvider: "openai"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerForTurn(router, "parent", "parent-turn", "root-turn", "", "", parent.Metadata.CWD, 4, agent.VersionV2, nil).(*runtimeAgentController)

	target, ok := firstSpawnAgentCatalogPreset(controller)
	if !ok {
		t.Skip("the catalog has no picker-visible V2 spawn model")
	}

	// An unknown model reports Rust's error with the picker-visible candidates.
	err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{Model: stringPtr("missing-model")})
	if err == nil || !strings.HasPrefix(err.Error(), "Unknown model `missing-model` for spawn_agent. Available models: ") {
		t.Fatalf("unknown model error = %v", err)
	}

	// A model-only request adopts the catalog model and its default level.
	args := &agent.SpawnAgentArgs{Model: stringPtr(target.Model)}
	if err := controller.resolveSpawnModelOverrides(args); err != nil {
		t.Fatal(err)
	}
	if args.Model == nil || *args.Model != target.Model {
		t.Fatalf("resolved model = %#v, want %q", args.Model, target.Model)
	}
	if level := strings.TrimSpace(target.DefaultReasoningLevel); level != "" {
		if args.ReasoningEffort == nil || *args.ReasoningEffort != level {
			t.Fatalf("default reasoning effort = %#v, want %q", args.ReasoningEffort, level)
		}
	}

	// An unsupported effort is rejected with Rust's message.
	if unsupported := firstEffortNotSupported(target.SupportedReasoningLevels); unsupported != "" {
		err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{
			Model:           stringPtr(target.Model),
			ReasoningEffort: stringPtr(unsupported),
		})
		want := "Reasoning effort `" + unsupported + "` is not supported for model `" + target.Model +
			"`. Supported reasoning efforts: " + strings.Join(target.SupportedReasoningLevels, ", ")
		if err == nil || err.Error() != want {
			t.Fatalf("unsupported effort error = %v, want %q", err, want)
		}
	}
	// A supported effort is applied as requested.
	if len(target.SupportedReasoningLevels) > 0 {
		supported := strings.TrimSpace(target.SupportedReasoningLevels[0])
		args := &agent.SpawnAgentArgs{Model: stringPtr(target.Model), ReasoningEffort: stringPtr(supported)}
		if err := controller.resolveSpawnModelOverrides(args); err != nil {
			t.Fatalf("supported effort rejected: %v", err)
		}
		if args.ReasoningEffort == nil || *args.ReasoningEffort != supported {
			t.Fatalf("resolved effort = %#v, want %q", args.ReasoningEffort, supported)
		}
	}
}

// Mirrors Rust's configured subagent defaults: `agents.default_subagent_model`
// and `agents.default_subagent_reasoning_effort` supply the requested model and
// effort when the spawn tool omits them, and the configured effort is validated
// like a requested one.
func TestRuntimeAgentControllerSpawnUsesConfiguredSubagentDefaultsLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "parent-model", ModelProvider: "openai"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
	})
	controller := newRuntimeAgentControllerForTurn(router, "parent", "parent-turn", "root-turn", "", "", parent.Metadata.CWD, 4, agent.VersionV2, nil).(*runtimeAgentController)
	target, ok := firstSpawnAgentCatalogPreset(controller)
	if !ok || len(target.SupportedReasoningLevels) == 0 {
		t.Skip("the catalog has no picker-visible V2 spawn model with reasoning levels")
	}
	level := strings.TrimSpace(target.SupportedReasoningLevels[0])
	configTOML := "[agents]\ndefault_subagent_model = \"" + target.Model + "\"\ndefault_subagent_reasoning_effort = \"" + level + "\"\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configTOML), 0o600); err != nil {
		t.Fatalf("WriteFile config error = %v", err)
	}
	// The defaults come from the invoking turn's effective configuration.
	if err := router.threads.RegisterTurn("parent", "parent-turn", func() {}, now.UnixMilli(), &turn.TurnStartParams{ThreadID: "parent"}); err != nil {
		t.Fatal(err)
	}
	args := &agent.SpawnAgentArgs{}
	if err := controller.resolveSpawnModelOverrides(args); err != nil {
		t.Fatal(err)
	}
	if args.Model == nil || *args.Model != target.Model {
		t.Fatalf("configured default model = %#v, want %q", args.Model, target.Model)
	}
	if args.ReasoningEffort == nil || *args.ReasoningEffort != level {
		t.Fatalf("configured default effort = %#v, want %q", args.ReasoningEffort, level)
	}
	// An explicit tool argument still wins over the configured default.
	override := "missing-model"
	err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{Model: &override})
	if err == nil || !strings.Contains(err.Error(), "Unknown model `missing-model`") {
		t.Fatalf("explicit override error = %v", err)
	}
}

// firstSpawnAgentCatalogPreset returns the first picker-visible preset that the
// V2 backend accepts (Rust's spawn-agent model filter).
func firstSpawnAgentCatalogPreset(controller *runtimeAgentController) (model.ModelPreset, bool) {
	manager := controller.modelsManagerForSpawn()
	if manager == nil {
		return model.ModelPreset{}, false
	}
	for _, preset := range manager.ListModels(model.RefreshOffline) {
		if model.ModelPresetShowInPicker(preset) && model.ModelPresetSupportsMultiAgentBackend(preset, string(agent.VersionV2)) {
			return preset, true
		}
	}
	return model.ModelPreset{}, false
}

func firstEffortNotSupported(supported []string) string {
	for _, candidate := range []string{"ultra", "max", "xhigh", "high", "medium", "low", "minimal", "none"} {
		found := false
		for _, level := range supported {
			if strings.TrimSpace(level) == candidate {
				found = true
				break
			}
		}
		if !found {
			return candidate
		}
	}
	return ""
}

// Mirrors Rust #46075: a spawn builds the child from the invoking step's captured
// settings (model, effective reasoning effort, reasoning summary) rather than the
// parent thread record's older values, so a mid-turn settings update reaches
// subagents. Explicit spawn overrides still win.
func TestRuntimeAgentControllerSpawnUsesCapturedStepSettingsLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4-old", ModelProvider: "openai"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	defer router.Close()

	// The invoking turn's captured settings, as a mid-turn settings update leaves them.
	effort, summary := "high", "concise"
	captured := &turn.TurnStartParams{ThreadID: "parent", Model: "gpt-5.4", Effort: &effort, Summary: &summary}
	if err := router.threads.RegisterTurn("parent", "parent-turn", func() {}, now.UnixMilli(), captured); err != nil {
		t.Fatal(err)
	}
	controller := newRuntimeAgentControllerForTurn(router, "parent", "parent-turn", "root-turn", "delegated", "", parent.Metadata.CWD, 4, agent.VersionV2, nil).(*runtimeAgentController)
	message := "do the work"
	child, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "worker", Message: &message})
	if err != nil {
		t.Fatal(err)
	}
	childRecord, err := store.Read(session.ThreadID(child.AgentID), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if childRecord.Metadata.Model != "gpt-5.4" {
		t.Fatalf("child model = %q, want the captured step model", childRecord.Metadata.Model)
	}
	active := router.threads.ActiveTurn(child.AgentID)
	if active == nil || active.Params == nil {
		t.Fatalf("child turn was not started: %#v", active)
	}
	if stringPtrValue(active.Params.Effort) != "high" || stringPtrValue(active.Params.Summary) != "concise" {
		t.Fatalf("child settings = effort %q summary %q, want the captured step settings",
			stringPtrValue(active.Params.Effort), stringPtrValue(active.Params.Summary))
	}

	// An explicit spawn override still wins over the captured settings.
	override := "low"
	// gpt-5.4-mini is retired from the bundled catalog (#44250), so the override
	// names a model the catalog still advertises.
	overrideModel := "gpt-6-luna"
	second, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{
		ResolvedRole:    "worker",
		Message:         &message,
		ReasoningEffort: &override,
		Model:           &overrideModel,
	})
	if err != nil {
		t.Fatal(err)
	}
	secondRecord, err := store.Read(session.ThreadID(second.AgentID), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if secondRecord.Metadata.Model != overrideModel {
		t.Fatalf("override model = %q, want %q", secondRecord.Metadata.Model, overrideModel)
	}
	secondActive := router.threads.ActiveTurn(second.AgentID)
	if secondActive == nil || stringPtrValue(secondActive.Params.Effort) != "low" {
		t.Fatalf("override effort = %#v, want low", secondActive)
	}
}

func TestRuntimeAgentControllerPersistsSpawnMetadataAndGraph(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-parent", ModelProvider: "openai"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	graph := agent.NewMemoryStore()
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), SpawnGraph: graph})
	runtimeController := newRuntimeAgentController(router, "parent", parent.Metadata.CWD, 1).(*runtimeAgentController)
	controller := agent.ToolController(runtimeController)
	// A requested spawn model must exist in the catalog (Rust's
	// find_spawn_agent_model_name), so use a real preset rather than a fake slug.
	preset, ok := firstSpawnAgentCatalogPreset(runtimeController)
	if !ok {
		t.Skip("the catalog has no picker-visible V2 spawn model")
	}
	modelID := preset.Model
	result, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{Model: &modelID, ResolvedRole: "reviewer", NicknameCandidates: []string{"Sage"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentID == "" || result.Nickname == nil || *result.Nickname != "Sage" {
		t.Fatalf("result = %+v", result)
	}
	record, err := store.Read(session.ThreadID(result.AgentID), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if record.ParentThreadID != "parent" || record.Metadata.AgentRole != "reviewer" || record.Metadata.AgentNickname != "Sage" || record.Metadata.Model != modelID || record.Metadata.ModelProvider != "openai" || record.Metadata.ThreadSource != "subAgentThreadSpawn" {
		t.Fatalf("record = %+v", record)
	}
	children, err := graph.ListThreadSpawnChildren("parent", nil)
	if err != nil || len(children) != 1 || children[0] != result.AgentID {
		t.Fatalf("children = %#v, err=%v", children, err)
	}
	_, err = controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "reviewer", NicknameCandidates: []string{"Scout"}})
	if !errors.Is(err, agent.ErrAgentLimitReached) {
		t.Fatalf("second spawn error = %v", err)
	}
	// V1 wait_agent only returns final statuses and otherwise blocks until the
	// timeout, so assert the current (pending_init) status directly instead.
	if status := runtimeController.status(result.AgentID); status.Kind != agent.AgentMessageStatusPendingInit {
		t.Fatalf("status = %+v", status)
	}
	closed, err := controller.CloseAgent(context.Background(), &agent.CloseAgentArgs{Target: result.AgentID})
	if err != nil || closed.PreviousStatus.Kind != agent.AgentMessageStatusPendingInit {
		t.Fatalf("closed = %+v, err=%v", closed, err)
	}
	closedFilter := agent.ThreadSpawnEdgeClosed
	closedChildren, err := graph.ListThreadSpawnChildren("parent", &closedFilter)
	if err != nil || len(closedChildren) != 1 || closedChildren[0] != result.AgentID {
		t.Fatalf("closed children = %#v, err=%v", closedChildren, err)
	}
	resumed, err := controller.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: result.AgentID})
	if err != nil || resumed.Status.Kind != agent.AgentMessageStatusPendingInit {
		t.Fatalf("resumed = %+v, err=%v", resumed, err)
	}
	metadata, ok := router.agentRegistry.MetadataForThread(result.AgentID)
	if !ok || metadata.Role != "reviewer" || metadata.Nickname != "Sage" {
		t.Fatalf("restored metadata = %+v, ok=%v", metadata, ok)
	}
	if _, err := controller.CloseAgent(context.Background(), &agent.CloseAgentArgs{Target: result.AgentID}); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "reviewer", NicknameCandidates: []string{"Scout"}}); err != nil {
		t.Fatalf("spawn after close error = %v", err)
	}
}

// Mirrors Rust #50082: a fresh V2 subagent inherits the parent's client-defined
// dynamic tools when the disabled-by-default `multi_agent_v2_dynamic_tools`
// feature is enabled. V1 or a disabled feature inherits nothing.
func TestRuntimeAgentControllerSpawnInheritsDynamicToolsLikeRust(t *testing.T) {
	dynamicTools := []json.RawMessage{json.RawMessage(`{"type":"function","name":"echo","description":"Echo","parameters":{"type":"object","properties":{}}}`)}
	for _, testCase := range []struct {
		name        string
		version     agent.MultiAgentVersion
		featureOn   bool
		wantInherit bool
	}{
		{name: "v2 feature on", version: agent.VersionV2, featureOn: true, wantInherit: true},
		{name: "v2 feature off", version: agent.VersionV2, featureOn: false, wantInherit: false},
		{name: "v1 feature on", version: agent.VersionV1, featureOn: true, wantInherit: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			store := session.NewStore(t.TempDir())
			now := time.Now().UTC()
			parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
				Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4", ModelProvider: "openai", DynamicTools: dynamicTools}}
			if err := store.Create(parent); err != nil {
				t.Fatal(err)
			}
			router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Config: config.NewConfigService(home)})
			if testCase.featureOn {
				if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\nmulti_agent_v2_dynamic_tools = true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			controller := newRuntimeAgentControllerForTurn(router, "parent", "parent-turn", "root-turn", "", "", parent.Metadata.CWD, 4, testCase.version, nil).(*runtimeAgentController)
			if err := router.threads.RegisterTurn("parent", "parent-turn", func() {}, now.UnixMilli(), &turn.TurnStartParams{ThreadID: "parent"}); err != nil {
				t.Fatal(err)
			}
			forkTurns := "none"
			child, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "worker", ForkTurns: &forkTurns})
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.Read(session.ThreadID(child.AgentID), false, false)
			if err != nil {
				t.Fatal(err)
			}
			inherited := len(record.Metadata.DynamicTools) == 1
			if inherited != testCase.wantInherit {
				t.Fatalf("inherited=%t (tools=%#v), want %t", inherited, record.Metadata.DynamicTools, testCase.wantInherit)
			}
		})
	}
}

func TestRuntimeAgentControllerReportsNotFound(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentController(router, "parent", t.TempDir(), 1)
	resumed, err := controller.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: "missing"})
	if err != nil || resumed.Status.Kind != agent.AgentMessageStatusNotFound {
		t.Fatalf("resumed = %+v, err=%v", resumed, err)
	}
	// Rust #47252 propagates the thread lookup for an unknown close target
	// instead of reporting a successful no-op close.
	if closed, err := controller.CloseAgent(context.Background(), &agent.CloseAgentArgs{Target: "missing"}); err == nil {
		t.Fatalf("closing an unknown agent returned %+v, want an error", closed)
	}
}

// Mirrors Rust #47244: resume_agent reuses an existing runtime or restores a
// missing thread from its rollout, then returns the recovered status and
// metadata instead of reporting NotFound.
func TestRuntimeAgentControllerResumeRestoresMissingThreadFromRolloutLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(t.TempDir())
	threadRouter := NewRouter(store)
	now := time.Now().UTC()
	parent := &session.Record{
		ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), AgentPath: "/root"},
	}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	child := &session.Record{
		ID: "restored-child", SessionID: "parent", ParentThreadID: "parent",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			CWD: parent.Metadata.CWD, Model: "gpt-5.4", ModelProvider: "openai",
			ThreadSource: "subAgentThreadSpawn", AgentPath: "/root/worker",
			AgentNickname: "Sage", AgentRole: "reviewer", AgentDepth: 1,
			RolloutTurns: []session.TurnSnapshot{{ID: "child-turn", Status: string(TurnStatusCompleted)}},
		},
		Items: []session.Item{{
			ID: "child-message", Type: "message", Role: "assistant", Text: "restored reply",
			CreatedAt: now, Metadata: map[string]any{"turnId": "child-turn"},
		}},
	}
	if err := threadRouter.createThreadRollout(child, now); err != nil {
		t.Fatalf("createThreadRollout() error = %v", err)
	}
	if _, err := store.Read(session.ThreadID(child.ID), true, false); !errors.Is(err, session.ErrThreadNotFound) {
		t.Fatalf("store unexpectedly contains restored child before resume: %v", err)
	}

	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		Config:       config.NewConfigService(home),
	})
	controller := newRuntimeAgentController(router, "parent", parent.Metadata.CWD, 4)
	resumed, err := controller.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: string(child.ID)})
	if err != nil {
		t.Fatalf("ResumeAgent() error = %v", err)
	}
	if resumed.Status.Kind != agent.AgentMessageStatusCompleted {
		t.Fatalf("resumed status = %+v", resumed.Status)
	}
	restored, err := store.Read(session.ThreadID(child.ID), true, false)
	if err != nil {
		t.Fatalf("restored child was not persisted: %v", err)
	}
	if restored.ParentThreadID != "parent" || restored.Metadata.AgentPath != "/root/worker" || restored.Metadata.AgentNickname != "Sage" || restored.Metadata.AgentRole != "reviewer" {
		t.Fatalf("restored child metadata = %+v", restored)
	}
	metadata, ok := router.agentRegistry.MetadataForThread(string(child.ID))
	if !ok || metadata.Path != "/root/worker" || metadata.Nickname != "Sage" || metadata.Role != "reviewer" {
		t.Fatalf("restored agent registry metadata = %+v, ok=%v", metadata, ok)
	}
}

// TestRuntimeAgentControllerPropagatesTurnTriggerLikeRust covers Rust #44659:
// delegated work inherits the initiating turn's trigger so usage can be
// attributed to that turn.
func TestRuntimeAgentControllerPropagatesTurnTriggerLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir()}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerForTurn(router, "parent", "parent-turn", "root-turn", "delegated", "", parent.Metadata.CWD, 4, agent.VersionV1, nil).(*runtimeAgentController)
	if controller.turnTrigger != "delegated" {
		t.Fatalf("controller turn trigger = %q", controller.turnTrigger)
	}
	message := "do the work"
	child, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "worker", Message: &message})
	if err != nil {
		t.Fatal(err)
	}
	active := router.threads.ActiveTurn(child.AgentID)
	if active == nil || active.Params == nil {
		t.Fatalf("child turn was not started: %#v", active)
	}
	if active.Params.TurnTrigger != "delegated" || active.Params.RootTurnID != "root-turn" || active.Params.ParentTurnID != "parent-turn" {
		t.Fatalf("child turn params = %#v", active.Params)
	}
}

// TestRuntimeAgentControllerV2SpawnCarriesInternalInputLikeRust verifies the
// in-process params channel: V2 spawn delivers the inter-agent communication
// item (AdditionalInputItems is internal-only and not part of the JSON wire).
func TestRuntimeAgentControllerV2SpawnCarriesInternalInputLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir()}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerWithVersion(router, "parent", parent.Metadata.CWD, 4, agent.VersionV2).(*runtimeAgentController)
	message := "v2 work"
	child, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "worker", Message: &message})
	if err != nil {
		t.Fatal(err)
	}
	active := router.threads.ActiveTurn(child.AgentID)
	if active == nil || active.Params == nil || len(active.Params.AdditionalInputItems) == 0 {
		t.Fatalf("v2 child turn params = %#v", active)
	}
}

func TestRootTurnIDForTurnMatchesRust(t *testing.T) {
	if got := rootTurnIDForTurn(&turn.TurnStartParams{RootTurnID: "root-1"}, "turn-2"); got != "root-1" {
		t.Fatalf("inherited root = %q, want root-1", got)
	}
	if got := rootTurnIDForTurn(&turn.TurnStartParams{}, "turn-2"); got != "turn-2" {
		t.Fatalf("root fallback = %q, want own turn id", got)
	}
	if got := rootTurnIDForTurn(nil, "turn-3"); got != "turn-3" {
		t.Fatalf("nil params root = %q, want own turn id", got)
	}
}

func TestRuntimeAgentControllerV1DepthLimitMatchesRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir()}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	root := newRuntimeAgentController(router, "parent", parent.Metadata.CWD, 4).(*runtimeAgentController)
	child, err := root.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	childRecord, err := store.Read(session.ThreadID(child.AgentID), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if childRecord.Metadata.AgentDepth != 1 {
		t.Fatalf("child agent depth = %d, want 1", childRecord.Metadata.AgentDepth)
	}
	// A depth-1 agent cannot spawn or resume (Rust default max_depth = 1).
	childController := newRuntimeAgentControllerForTurn(router, child.AgentID, "", "", "", "", childRecord.Metadata.CWD, 4, agent.VersionV1, nil).(*runtimeAgentController)
	if _, err := childController.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "nested"}); !errors.Is(err, agent.ErrAgentDepthLimitReached) {
		t.Fatalf("nested spawn error = %v", err)
	}
	if _, err := childController.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: child.AgentID}); !errors.Is(err, agent.ErrAgentDepthLimitReached) {
		t.Fatalf("nested resume error = %v", err)
	}
	// V2 ignores max_depth and relies on concurrency slots.
	v2 := newRuntimeAgentControllerWithVersion(router, child.AgentID, childRecord.Metadata.CWD, 4, agent.VersionV2).(*runtimeAgentController)
	if _, err := v2.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{ResolvedRole: "nested"}); err != nil {
		t.Fatalf("V2 nested spawn should ignore depth limit: %v", err)
	}
}

func TestRuntimeAgentControllerV2InterruptMissingTargetReturnsError(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller, ok := newRuntimeAgentControllerWithVersion(router, "parent", t.TempDir(), 1, agent.VersionV2).(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime agent controller does not implement V2ToolController")
	}
	result, err := controller.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: "missing"})
	if err == nil || !strings.Contains(err.Error(), "live agent path `/root/missing` not found") {
		t.Fatalf("InterruptAgent() result=%#v error=%v", result, err)
	}
}

func TestRuntimeAgentControllerAppliesV2SubagentDeveloperInstructions(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir(), Instructions: "parent instructions"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerWithVersion(router, "parent", parent.Metadata.CWD, 2, agent.VersionV2)
	empty := ""
	result, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{DeveloperInstructions: &empty})
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Load(session.ThreadID(result.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if record.Metadata.Instructions != "" || record.Metadata.MultiAgentVersion != string(agent.VersionV2) {
		t.Fatalf("child metadata = %#v", record.Metadata)
	}

	inherited, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{})
	if err != nil {
		t.Fatal(err)
	}
	inheritedRecord, err := store.Load(session.ThreadID(inherited.AgentID))
	if err != nil || inheritedRecord.Metadata.Instructions != "parent instructions" {
		t.Fatalf("inherited child = %#v, %v", inheritedRecord, err)
	}
}

func TestRuntimeAgentControllerChildInheritsTurnEnvironmentSelectionsLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "/primary"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	selections := []map[string]any{
		{"environmentId": "remote-primary", "cwd": "/primary"},
		{"environmentId": "local", "cwd": "/local"},
	}
	controller := newRuntimeAgentControllerWithEnvironmentSelections(router, "parent", parent.Metadata.CWD, 2, agent.VersionV2, selections)
	result, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{})
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Load(session.ThreadID(result.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	persisted := environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
	if len(persisted) != 2 || persisted[0]["environmentId"] != "remote-primary" || persisted[1]["environmentId"] != "local" {
		t.Fatalf("persisted environments = %#v", persisted)
	}
	params := &turn.TurnStartParams{ThreadID: result.AgentID}
	router.inheritTurnEnvironmentSelections(params)
	if len(params.Environments) != 2 || params.Environments[0]["cwd"] != "/primary" {
		t.Fatalf("inherited environments = %#v", params.Environments)
	}
}

func TestRuntimeAgentControllerAttributesChildTurnsToParentTurn(t *testing.T) {
	controller := newRuntimeAgentControllerForTurn(nil, "parent-thread", "parent-turn", "root-turn", "", "", t.TempDir(), 1, agent.VersionV1, nil)
	runtimeController, ok := controller.(*runtimeAgentController)
	if !ok {
		t.Fatalf("controller = %T", controller)
	}
	if runtimeController.parentID != "parent-thread" || runtimeController.parentTurnID != "parent-turn" || runtimeController.rootTurnID != "root-turn" {
		t.Fatalf("parent provenance = thread %q turn %q root %q", runtimeController.parentID, runtimeController.parentTurnID, runtimeController.rootTurnID)
	}
}

func TestEffectiveRootTurnIDPropagatesRootLikeRust(t *testing.T) {
	cases := []struct {
		name           string
		rootTurnID     string
		turnID         string
		parentTurnID   string
		subagentHeader string
		want           string
	}{
		{name: "explicit root", rootTurnID: "root-1", turnID: "turn-2", parentTurnID: "turn-1", subagentHeader: "review", want: "root-1"},
		{name: "root turn", turnID: "root-1", want: "root-1"},
		{name: "subagent without root falls back to parent", turnID: "turn-2", parentTurnID: "turn-1", subagentHeader: "review", want: "turn-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveRootTurnID(tc.rootTurnID, tc.turnID, tc.parentTurnID, tc.subagentHeader); got != tc.want {
				t.Fatalf("effectiveRootTurnID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRuntimeAgentControllerV2RegistersCanonicalPathAndImplementsTools(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", SessionID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: t.TempDir()}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller, ok := newRuntimeAgentControllerWithVersion(router, "parent", parent.Metadata.CWD, 2, agent.VersionV2).(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime controller does not implement V2ToolController")
	}
	message := "encrypted payload"
	spawned, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker", Message: &message})
	if err != nil {
		t.Fatal(err)
	}
	if spawned.TaskName != "/root/worker" {
		t.Fatalf("task name = %q", spawned.TaskName)
	}
	metadata, ok := router.runtimeAgentRegistry("parent").MetadataForThread(spawned.AgentID)
	if !ok || metadata.Path != "/root/worker" {
		t.Fatalf("registry metadata = %#v/%t", metadata, ok)
	}
	live, err := controller.ListAgents(context.Background(), &agent.ListAgentsArgs{})
	listed := agent.ListedAgentsFromLive(live)
	if err != nil || len(listed) != 2 || listed[0].AgentName != "/root" || listed[1].AgentName != "/root/worker" {
		t.Fatalf("listed = %#v, err=%v", listed, err)
	}
}

func TestRuntimeAgentControllerFullHistoryForkDropsInheritedCurrentTimeReminders(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{
		ID:        "parent",
		SessionID: "parent",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: t.TempDir(), Model: "gpt-parent"},
		Items: []session.Item{
			{ID: "reminder-1", Type: "message", Role: "developer", Text: "<current_time_reminder>\nIt is 12:00 UTC.\n</current_time_reminder>", CreatedAt: now, Data: map[string]any{"kind": "current_time_reminder", "current_time_at": now.Unix()}},
			{ID: "user-1", Type: "message", Role: "user", Text: "hello", CreatedAt: now},
		},
	}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentControllerWithVersion(router, "parent", parent.Metadata.CWD, 2, agent.VersionV2)
	result, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Read(session.ThreadID(result.AgentID), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(child.Items) != 1 || child.Items[0].ID != "user-1" {
		t.Fatalf("forked items = %#v, want inherited user item without current-time reminder", child.Items)
	}
}

func TestRuntimeAgentControllerRootServiceTierForSpawnLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	root := &session.Record{
		ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-root", ServiceTier: "priority"},
	}
	if err := store.Create(root); err != nil {
		t.Fatal(err)
	}
	child := &session.Record{
		ID: "child", SessionID: "child", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-child"},
	}
	if err := store.Create(child); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	controller := newRuntimeAgentController(router, "child", root.Metadata.CWD, 1).(*runtimeAgentController)
	if got := controller.rootServiceTierForSpawn(); got != "priority" {
		t.Fatalf("rootServiceTierForSpawn() = %q, want priority", got)
	}

	// A root thread without a configured service tier yields no inherited tier.
	plainRoot := &session.Record{
		ID: "plain-root", SessionID: "plain-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-plain"},
	}
	if err := store.Create(plainRoot); err != nil {
		t.Fatal(err)
	}
	plainChild := &session.Record{
		ID: "plain-child", SessionID: "plain-child", ParentThreadID: "plain-root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-plain-child"},
	}
	if err := store.Create(plainChild); err != nil {
		t.Fatal(err)
	}
	plainCtrl := newRuntimeAgentController(router, "plain-child", root.Metadata.CWD, 1).(*runtimeAgentController)
	if got := plainCtrl.rootServiceTierForSpawn(); got != "" {
		t.Fatalf("rootServiceTierForSpawn(no tier) = %q, want empty", got)
	}
}

func TestRuntimeRouterSubagentRootServiceTierLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	root := &session.Record{
		ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-root", ServiceTier: "priority"},
	}
	if err := store.Create(root); err != nil {
		t.Fatal(err)
	}
	child := &session.Record{
		ID: "child", SessionID: "child", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-child", ServiceTier: ""},
	}
	if err := store.Create(child); err != nil {
		t.Fatal(err)
	}
	grandchild := &session.Record{
		ID: "grandchild", SessionID: "grandchild", ParentThreadID: "child", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-grandchild", ServiceTier: "flex"},
	}
	if err := store.Create(grandchild); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	// A subagent (any depth) inherits the root thread's tier, ignoring its own.
	if got := router.subagentRootServiceTier("child"); got != "priority" {
		t.Fatalf("subagentRootServiceTier(child) = %q, want priority", got)
	}
	if got := router.subagentRootServiceTier("grandchild"); got != "priority" {
		t.Fatalf("subagentRootServiceTier(grandchild) = %q, want priority", got)
	}
	// The root thread itself is not a subagent and never inherits a root tier.
	if got := router.subagentRootServiceTier("root"); got != "" {
		t.Fatalf("subagentRootServiceTier(root) = %q, want empty", got)
	}
}

func TestRuntimeRouterRemoteCompactServiceTierLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	root := &session.Record{
		ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-test", ServiceTier: "priority"},
	}
	if err := store.Create(root); err != nil {
		t.Fatal(err)
	}
	child := &session.Record{
		ID: "child", SessionID: "child", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-test", ServiceTier: ""},
	}
	if err := store.Create(child); err != nil {
		t.Fatal(err)
	}
	unsupported := &session.Record{
		ID: "unsupported", SessionID: "unsupported", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-plain", ServiceTier: ""},
	}
	if err := store.Create(unsupported); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Models: model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{
			{Slug: "gpt-test", DisplayName: "gpt-test", Visibility: model.VisibilityVisible, SupportedInAPI: true, ServiceTiers: []string{"priority"}},
			{Slug: "gpt-plain", DisplayName: "gpt-plain", Visibility: model.VisibilityVisible, SupportedInAPI: true},
		}})),
	})
	// A subagent's compaction follows the root tier when the model supports it.
	childRecord, err := store.Read(session.ThreadID("child"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := router.remoteCompactServiceTierForRecord(childRecord); got != "priority" {
		t.Fatalf("remoteCompactServiceTierForRecord(child) = %q, want priority", got)
	}
	// A root with no configured tier overrides nothing.
	rootRecord, err := store.Read(session.ThreadID("root"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := router.remoteCompactServiceTierForRecord(rootRecord); got != "priority" {
		t.Fatalf("remoteCompactServiceTierForRecord(root) = %q, want priority", got)
	}
	// An unsupported tier is dropped.
	unsupportedRecord, err := store.Read(session.ThreadID("unsupported"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := router.remoteCompactServiceTierForRecord(unsupportedRecord); got != "" {
		t.Fatalf("remoteCompactServiceTierForRecord(unsupported) = %q, want empty", got)
	}
}

// Rust #51493 (child and grandchild threads): a parent selection whose
// configuration is still pending is inherited verbatim when the child spawns,
// and again when the child spawns a grandchild. The pending attachment must not
// be resolved away or dropped at an inheritance boundary, so the same
// environment stays pending all the way down.
func TestRuntimeAgentControllerPendingEnvironmentConfigReachesGrandchildrenLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	parent := &session.Record{ID: "parent", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "/primary"}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	selections := []map[string]any{{
		"environmentId": "remote-primary",
		"cwd":           "/primary",
		"config":        environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigPending}),
	}}

	parentController := newRuntimeAgentControllerWithEnvironmentSelections(router, "parent", parent.Metadata.CWD, 4, agent.VersionV2, selections)
	child, err := parentController.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{})
	if err != nil {
		t.Fatal(err)
	}
	childRecord, err := store.Load(session.ThreadID(child.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	childSelections := environmentSelectionsFromAny(childRecord.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
	assertPendingSelectionLikeRust(t, "child", childSelections)

	childController := newRuntimeAgentControllerWithEnvironmentSelections(router, child.AgentID, childRecord.Metadata.CWD, 4, agent.VersionV2, childSelections)
	grandchild, err := childController.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{})
	if err != nil {
		t.Fatal(err)
	}
	grandchildRecord, err := store.Load(session.ThreadID(grandchild.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	assertPendingSelectionLikeRust(t, "grandchild", environmentSelectionsFromAny(grandchildRecord.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey]))

	// Turn start inherits the same pending attachment instead of resolving it.
	params := &turn.TurnStartParams{ThreadID: grandchild.AgentID}
	router.inheritTurnEnvironmentSelections(params)
	assertPendingSelectionLikeRust(t, "grandchild turn", params.Environments)
}

func assertPendingSelectionLikeRust(t *testing.T, name string, selections []map[string]any) {
	t.Helper()
	if len(selections) != 1 || selectionEnvironmentID(selections[0]) != "remote-primary" {
		t.Fatalf("%s selections = %#v", name, selections)
	}
	state, err := environmentConfigStateFromAnyMap(selections[0])
	if err != nil {
		t.Fatalf("%s selection state: %v", name, err)
	}
	if state.Kind != EnvironmentConfigPending {
		t.Fatalf("%s selection state = %q, want pending", name, state.Kind)
	}
}
