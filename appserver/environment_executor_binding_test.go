package appserver

import "testing"

func TestInheritedExecutorSurvivesWorkspaceOverride(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{}, "")
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	const id = "remote"
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: id, ExecServerURL: "ws://localhost/parent"}); err != nil {
		t.Fatal(err)
	}
	parent := router.captureEnvironmentExecutorInstances([]map[string]any{{"environmentId": id, "cwd": "/parent"}})
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: id, ExecServerURL: "ws://localhost/replacement"}); err != nil {
		t.Fatal(err)
	}
	childSelections := []map[string]any{{"environmentId": id, "cwd": "/child"}}
	child := router.captureEnvironmentExecutorInstances(router.carryEnvironmentExecutorInstances(parent, childSelections))
	got, ok := router.environmentRecordForSelection(child[0])
	if !ok || got.ExecServerURL != "ws://localhost/parent" || environmentSelectionCWD(child[0]) != "/child" {
		t.Fatalf("child executor or workspace changed: %v %#v", got, child[0])
	}
	if sameEnvironmentAttachment(parent[0], child[0]) {
		t.Fatal("parent workspace configuration would be installed for the child")
	}
	fresh := router.captureEnvironmentExecutorInstances(childSelections)
	got, ok = router.environmentRecordForSelection(fresh[0])
	if !ok || got.ExecServerURL != "ws://localhost/replacement" {
		t.Fatalf("fresh selection did not resolve the replacement: %v", got)
	}
}
