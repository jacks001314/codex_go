package appserver

import (
	"testing"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

func dynamicToolCatalogNames(tools []turn.DynamicToolSpec) []string {
	names := make([]string, 0, len(tools))
	for _, spec := range tools {
		names = append(names, dynamicToolNameForTest(spec))
	}
	return names
}

func countDynamicToolsUpdatedEntries(t *testing.T, router *RuntimeRouter, threadID string) int {
	t.Helper()
	path, err := router.services.ThreadRouter.findThreadRolloutPath(session.ThreadID(threadID), false)
	if err != nil {
		t.Fatalf("findThreadRolloutPath() error = %v", err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("rollout.Load() error = %v", err)
	}
	count := 0
	for i := range lines {
		if lines[i].Type == "dynamic_tools_updated" {
			count++
		}
	}
	return count
}

func dynamicToolNamespaceForTest(name string, toolNames ...string) turn.DynamicToolSpec {
	tools := make([]turn.DynamicToolFunctionSpec, 0, len(toolNames))
	for _, toolName := range toolNames {
		tools = append(tools, turn.DynamicToolFunctionSpec{
			Name:        toolName,
			Description: "Check " + toolName + ".",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		})
	}
	return turn.DynamicToolSpec{
		Type:      "namespace",
		Namespace: &turn.DynamicToolNamespaceSpec{Name: name, Description: "Tools for " + name + ".", Tools: tools},
	}
}

func TestReplaceThreadDynamicToolsSkipsRedundantCatalogLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, managedProviderRequirements)
	router := newManagedProviderRouter(t, home)
	router.services.AllowPersistentDynamicToolUpdates = true
	threadID := startManagedProviderThread(t, router)

	first := []turn.DynamicToolSpec{
		dynamicToolForAppServerTest("alpha"),
		dynamicToolForAppServerTest("beta"),
	}
	if err := router.ReplaceThreadDynamicTools(threadID, first); err != nil {
		t.Fatalf("ReplaceThreadDynamicTools() error = %v", err)
	}
	if got := countDynamicToolsUpdatedEntries(t, router, threadID); got != 1 {
		t.Fatalf("history entries after first replace = %d, want 1", got)
	}

	reordered := []turn.DynamicToolSpec{first[1], first[0]}
	if err := router.ReplaceThreadDynamicTools(threadID, reordered); err != nil {
		t.Fatalf("ReplaceThreadDynamicTools(reordered) error = %v", err)
	}
	if got := countDynamicToolsUpdatedEntries(t, router, threadID); got != 1 {
		t.Fatalf("history entries after reordered replace = %d, want 1", got)
	}
	record, err := router.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil {
		t.Fatalf("threadRecord() error = %v", err)
	}
	if names := dynamicToolCatalogNames(dynamicToolsFromRecordMetadata(record.Metadata)); len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("persisted catalog order = %v, want [alpha beta]", names)
	}
}

func TestReplaceThreadDynamicToolsWritesOnNameCollisionLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, managedProviderRequirements)
	router := newManagedProviderRouter(t, home)
	router.services.AllowPersistentDynamicToolUpdates = true
	threadID := startManagedProviderThread(t, router)

	// "a-b" and "a_b" share the normalized Code Mode identifier "a_b"; Code
	// Mode runs the first match, so reordering them changes behavior.
	first := []turn.DynamicToolSpec{
		dynamicToolForAppServerTest("a-b"),
		dynamicToolForAppServerTest("a_b"),
	}
	if err := router.ReplaceThreadDynamicTools(threadID, first); err != nil {
		t.Fatalf("ReplaceThreadDynamicTools() error = %v", err)
	}
	reordered := []turn.DynamicToolSpec{first[1], first[0]}
	if err := router.ReplaceThreadDynamicTools(threadID, reordered); err != nil {
		t.Fatalf("ReplaceThreadDynamicTools(reordered) error = %v", err)
	}
	if got := countDynamicToolsUpdatedEntries(t, router, threadID); got != 2 {
		t.Fatalf("history entries after colliding reorder = %d, want 2", got)
	}
}

func TestDynamicToolCatalogsStayOrderedOnRepeatedNamespaceLikeRust(t *testing.T) {
	// Validation rejects repeated namespace names, but a persisted catalog may
	// still carry them, so the comparison must fall back to the ordered form.
	first := []turn.DynamicToolSpec{
		dynamicToolNamespaceForTest("deploy", "start", "stop"),
		dynamicToolNamespaceForTest("deploy", "restart", "status"),
	}
	reordered := []turn.DynamicToolSpec{first[1], first[0]}
	if dynamicToolCatalogsEquivalent(first, reordered) {
		t.Fatal("reordered repeated namespaces compared equal")
	}
	sameOrder := []turn.DynamicToolSpec{
		dynamicToolNamespaceForTest("deploy", "start", "stop"),
		dynamicToolNamespaceForTest("deploy", "restart", "status"),
	}
	if !dynamicToolCatalogsEquivalent(first, sameOrder) {
		t.Fatal("identical repeated namespaces compared unequal")
	}
}

func TestDynamicToolCatalogsIgnoreOrderWithoutCollisionsLikeRust(t *testing.T) {
	first := []turn.DynamicToolSpec{
		dynamicToolNamespaceForTest("deploy", "start", "stop"),
		dynamicToolForAppServerTest("alpha"),
	}
	reordered := []turn.DynamicToolSpec{
		dynamicToolForAppServerTest("alpha"),
		dynamicToolNamespaceForTest("deploy", "stop", "start"),
	}
	if !dynamicToolCatalogsEquivalent(first, reordered) {
		t.Fatal("unambiguous reorder compared unequal")
	}
}

func TestDynamicToolsWriteStaysPendingAfterFailedFlushLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, managedProviderRequirements)
	router := newManagedProviderRouter(t, home)
	router.services.AllowPersistentDynamicToolUpdates = true
	threadID := startManagedProviderThread(t, router)

	persisted := []turn.DynamicToolSpec{dynamicToolForAppServerTest("alpha")}
	if router.claimDynamicToolCatalogWrite(threadID, persisted, persisted) {
		t.Fatal("identical catalog claimed a write")
	}
	replacement := []turn.DynamicToolSpec{dynamicToolForAppServerTest("beta")}
	if !router.claimDynamicToolCatalogWrite(threadID, persisted, replacement) {
		t.Fatal("changed catalog skipped the write")
	}
	// The flush failed without settling, so restoring the previous catalog
	// still writes: the failed entry may already be in history.
	if !router.claimDynamicToolCatalogWrite(threadID, persisted, persisted) {
		t.Fatal("restored catalog after failed flush skipped the write")
	}
	router.settleDynamicToolCatalogWrite(threadID)
	if router.claimDynamicToolCatalogWrite(threadID, persisted, persisted) {
		t.Fatal("settled catalog claimed a redundant write")
	}
}
