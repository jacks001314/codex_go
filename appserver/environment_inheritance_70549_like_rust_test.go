package appserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func TestOfflineRemoteReplacementCannotTakeCapturedExecutorLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	const id = "remote"
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: id, ExecServerURL: "ws://localhost/original"}); err != nil {
		t.Fatal(err)
	}
	original := router.captureEnvironmentExecutorInstances([]map[string]any{{"environmentId": id, "cwd": "/remote"}})
	original[0]["config"] = environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "offline"})
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: id, ExecServerURL: "ws://localhost/replacement"}); err != nil {
		t.Fatal(err)
	}
	// An explicit captured generation never falls back to the replacement.
	if _, ok := router.environmentRecordForSelection(original[0]); !ok {
		t.Fatal("original captured executor lost after replacement")
	}
	valid := cloneAnyMap(original[0])
	valid["_executor_instance"] = "stale-instance"
	if environmentSelectionHasLiveOrCapturedExecutor(valid, manager, router) {
		t.Fatal("explicit stale executor instance was accepted via replacement registry lookup")
	}
	// Without an explicit instance, a replacement is accepted only for legacy
	// requests; inherited offline targets always carry the captured instance.
	valid["_executor_instance"] = original[0]["_executor_instance"]
	valid[runtimeEnvironmentInheritedOfflineKey] = true
	if !environmentSelectionHasLiveOrCapturedExecutor(valid, manager, router) {
		t.Fatal("captured inherited-offline executor was rejected")
	}
}

func TestPrepareNativeWorkerPreservesFullListAndMarksFailuresLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://localhost/remote"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "local-extra", ExecServerURL: "ws://localhost/local-extra"}); err != nil {
		t.Fatal(err)
	}
	local := map[string]any{"environmentId": "local", "cwd": "/local", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "local config failed"})}
	remote := map[string]any{"environmentId": "remote", "cwd": "/remote", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "offline"})}
	extra := map[string]any{"environmentId": "local-extra", "cwd": "/extra", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigReady, Config: &EnvironmentConfig{}})}
	selections := router.captureEnvironmentExecutorInstances([]map[string]any{local, remote, extra})
	prepared := router.prepareNativeWorkerSelections(selections, false)
	if len(prepared) != 3 {
		t.Fatalf("prepared = %#v, want all targets preserved with failed remote present", prepared)
	}
	for _, s := range prepared {
		id := selectionEnvironmentID(s)
		if id == "remote" || id == "local" {
			if !environmentSelectionInheritedOffline(s) {
				t.Fatalf("failed captured target %s was not marked inherited_offline: %#v", id, s)
			}
		}
		if id == "local" {
			state, _ := environmentConfigStateFromAnyMap(s)
			if state.Kind != EnvironmentConfigFailed || state.Error != "local config failed" {
				t.Fatalf("failed local state lost its cause: %#v", s)
			}
		}
	}
	// Without an offline remote, a failed local target is still dropped.
	onlyLocal := router.captureEnvironmentExecutorInstances([]map[string]any{local, extra})
	dropped := router.prepareNativeWorkerSelections(onlyLocal, false)
	if len(dropped) != 1 || selectionEnvironmentID(dropped[0]) != "local-extra" {
		t.Fatalf("failed local without offline remote = %#v, want only local-extra", dropped)
	}
}

func TestReadyEnvironmentIDsForTurnExactSubsetLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://localhost/remote"}); err != nil {
		t.Fatal(err)
	}
	params := &turn.TurnStartParams{Environments: []map[string]any{
		{"environmentId": "local", "cwd": "/local", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "local failed"})},
		{"environmentId": "remote", "cwd": "/remote"},
	}}
	ready, failures := router.readyEnvironmentIDsForTurn(params)
	if len(ready) != 1 || ready[0] != "remote" {
		t.Fatalf("ready ids = %v, want only remote; failures = %v", ready, failures)
	}
	if failures["local"] != "local failed" {
		t.Fatalf("failures = %v, want local failure reason", failures)
	}
	allFailed := &turn.TurnStartParams{Environments: []map[string]any{
		{"environmentId": "local", "cwd": "/local", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "local failed"})},
	}}
	ready, _ = router.readyEnvironmentIDsForTurn(allFailed)
	if ready == nil || len(ready) != 0 {
		t.Fatalf("all-failed ready ids = %#v, want non-nil empty slice", ready)
	}
	ready, _ = router.readyEnvironmentIDsForTurn(&turn.TurnStartParams{})
	if len(ready) != 1 || ready[0] != "local" {
		t.Fatalf("implicit local ready ids = %v, want [local]", ready)
	}
	if ready, failures := router.readyEnvironmentIDsForTurnWithNilEnvironment(); ready != nil || failures != nil {
		t.Fatalf("nil environment manager ready ids = %v %v, want nil nil", ready, failures)
	}
}

func (r *RuntimeRouter) readyEnvironmentIDsForTurnWithNilEnvironment() ([]string, map[string]string) {
	router := NewRuntimeRouter(RuntimeServices{})
	defer router.Close()
	return router.readyEnvironmentIDsForTurn(&turn.TurnStartParams{Environments: []map[string]any{{"environmentId": "remote", "cwd": "/remote"}}})
}

func TestColdWakeInheritedOfflineRejectsReadyAndKeepsFailedLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	selections := []map[string]any{
		{"environmentId": "remote", "cwd": "/remote", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigReady, Config: &EnvironmentConfig{}}), runtimeEnvironmentInheritedOfflineKey: true},
		{"environmentId": "from-thread", "cwd": "/thread", runtimeEnvironmentInheritedOfflineKey: true},
		{"environmentId": "failed", "cwd": "/failed", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigFailed, Error: "original cause"}), runtimeEnvironmentInheritedOfflineKey: true},
	}
	out := router.prepareNativeWorkerSelections(selections, true)
	for _, s := range out[:2] {
		state, _ := environmentConfigStateFromAnyMap(s)
		if state.Kind != EnvironmentConfigFailed || state.Error != environmentResumeVerificationError {
			t.Fatalf("cold wake %s state = %#v, want verification failure", selectionEnvironmentID(s), state)
		}
	}
	failed, _ := environmentConfigStateFromAnyMap(out[2])
	if failed.Kind != EnvironmentConfigFailed || failed.Error != "original cause" {
		t.Fatalf("cold wake failed state = %#v, want original cause preserved", failed)
	}
}

func TestResumeInheritedOfflineVerifiesExecutorWorkspaceConfigOriginPermissionsAndRootsLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://localhost/original"}); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC()
	root := "root"
	child := "child"
	for _, rec := range []*session.Record{
		{ID: session.ThreadID(root), SessionID: root, CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "/work"}},
		{ID: session.ThreadID(child), SessionID: child, ParentThreadID: session.ThreadID(root), CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "/work"}},
	} {
		if err := store.Create(rec); err != nil {
			t.Fatal(err)
		}
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager, ThreadRouter: NewRouter(store)})
	defer router.Close()
	readOnly := sandbox.ReadOnlyPermissionProfile()
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(readOnly)
	if err != nil {
		t.Fatal(err)
	}
	rootSelection := router.captureEnvironmentExecutorInstances([]map[string]any{{
		"environmentId": "remote", "cwd": "/remote", "workspaceRoots": []string{"/remote"},
		"config": map[string]any{"state": "ready", "config": map[string]any{
			"allow_login_shell": false, "permission_profile": profileJSON, "permission_profile_id": "read-only",
			"selectedCapabilityRoots": []any{map[string]any{"id": "root-a", "location": map[string]any{"type": "environment", "environmentId": "remote", "path": "/remote/a"}}},
		}},
	}})[0]
	childSelection := cloneAnyMap(rootSelection)
	childSelection[runtimeEnvironmentInheritedOfflineKey] = true
	if updated, changed := router.resumeInheritedOfflineEnvironmentSelections(child, []map[string]any{childSelection}, []map[string]any{rootSelection}); changed || !strings.HasPrefix(updated[0]["config"].(map[string]any)["state"].(string), "ready") {
		t.Fatalf("matching resume degraded: changed=%v updated=%#v", changed, updated[0]["config"])
	}
	// Each mismatch disables only the affected target; local remains available.
	local := map[string]any{"environmentId": "local", "cwd": "/work"}
	mutations := map[string]func(map[string]any){
		"executor": func(m map[string]any) {
			m[runtimeEnvironmentExecutorInstanceKey] = "different-executor-instance"
		},
		"workspace": func(m map[string]any) {
			m["cwd"] = "/different"
		},
		"config_origin": func(m map[string]any) {
			delete(m, "config")
		},
		"permissions": func(m map[string]any) {
			cfg := cloneAnyMap(m["config"].(map[string]any)["config"].(map[string]any))
			cfg["permission_profile_id"] = "workspace-write"
			m["config"] = map[string]any{"state": "ready", "config": cfg}
		},
		"roots": func(m map[string]any) {
			cfg := cloneAnyMap(m["config"].(map[string]any)["config"].(map[string]any))
			cfg["selectedCapabilityRoots"] = []any{map[string]any{"id": "root-b", "location": map[string]any{"type": "environment", "environmentId": "remote", "path": "/remote/b"}}}
			m["config"] = map[string]any{"state": "ready", "config": cfg}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			owner := cloneAnyMap(rootSelection)
			mutate(owner)
			out, changed := router.resumeInheritedOfflineEnvironmentSelections(child, []map[string]any{cloneAnyMap(childSelection), cloneAnyMap(local)}, []map[string]any{owner})
			if !changed {
				t.Fatalf("%s mismatch was accepted", name)
			}
			state, _ := environmentConfigStateFromAnyMap(out[0])
			if state.Kind != EnvironmentConfigFailed || state.Error != environmentResumeVerificationError {
				t.Fatalf("%s mismatch state = %#v", name, state)
			}
			if selectionEnvironmentID(out[1]) != "local" || environmentSelectionInheritedOffline(out[1]) {
				t.Fatalf("%s mismatch disabled local: %#v", name, out[1])
			}
		})
	}
	if out, changed := router.resumeInheritedOfflineEnvironmentSelections(child, []map[string]any{cloneAnyMap(childSelection)}, nil); !changed {
		t.Fatalf("missing owner was accepted: %#v", out)
	}
}

func TestEnvironmentAttachSkipsDeregisteredInheritedOfflineButValidatesNewLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "new-env", ExecServerURL: "ws://localhost/new"}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	oldOffline := map[string]any{"environmentId": "old-offline", "cwd": "/old", runtimeEnvironmentInheritedOfflineKey: true}
	newSelection := map[string]any{"environmentId": "new-env", "cwd": "/new"}
	if err := router.validateTurnEnvironmentSelectionsForAttach([]map[string]any{oldOffline, newSelection}, []map[string]any{oldOffline}, "new-env"); err != nil {
		t.Fatalf("attach with retained offline target = %v", err)
	}
	bad := map[string]any{"environmentId": "unknown-new", "cwd": "/bad"}
	if err := router.validateTurnEnvironmentSelectionsForAttach([]map[string]any{oldOffline, bad}, []map[string]any{oldOffline}, "unknown-new"); err == nil {
		t.Fatal("attach accepted unknown newly appended environment")
	}
}

func TestReadyIDsReachToolRegistryLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://localhost/remote"}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager, DefaultCWD: t.TempDir()})
	defer router.Close()
	params := &turn.TurnStartParams{ThreadID: "t", Environments: []map[string]any{{"environmentId": "remote", "cwd": "/remote"}}}
	options := turn.DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = selectedEnvironmentIDs(params)
	options.ReadyEnvironmentIDs, options.EnvironmentFailures = router.readyEnvironmentIDsForTurn(params)
	registry, err := turn.BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
	if !ok || spec.InputSchema == nil {
		t.Fatal("exec_command missing")
	}
	_ = context.Background
	_ = sandbox.FileSystemContextFull
}
