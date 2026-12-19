package appserver

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/session"
)

// Rust #69224 (`codex-rs/core/tests/suite/scenarios_incremental_tools_resume.rs`):
// direct namespaces withdraw by name and return by name only while their
// complete declaration survives in history and no compaction is pending.

func directNamespaceMemberForTest(name string, description string) map[string]any {
	return map[string]any{
		"type":        "function",
		"name":        name,
		"description": description,
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

func directNamespaceCatalogForTest(members ...map[string]any) []any {
	tools := make([]any, 0, len(members))
	for _, member := range members {
		tools = append(tools, member)
	}
	return []any{map[string]any{
		"type":        "namespace",
		"name":        "books",
		"description": "Book tools.",
		"tools":       tools,
	}}
}

func directNamespaceMembersFromItem(t *testing.T, item any) []string {
	t.Helper()
	catalog, ok := item.(map[string]any)
	if !ok {
		t.Fatalf("item = %#v, want an additional_tools object", item)
	}
	tools, _ := catalog["tools"].([]any)
	names := []string{}
	for _, tool := range tools {
		namespace, _ := tool.(map[string]any)
		if namespace["name"] != "books" {
			continue
		}
		members, _ := namespace["tools"].([]any)
		for _, member := range members {
			spec, _ := member.(map[string]any)
			names = append(names, stringFromAny(spec["name"]))
		}
	}
	return names
}

func directNamespaceRecordCatalogCount(record *session.Record) int {
	count := 0
	for i := range record.Items {
		if record.Items[i].Type == "additional_tools" {
			count++
		}
	}
	return count
}

func TestDirectToolNamespaceUpdatesRequireRetainedCompleteDeclarationLikeRust(t *testing.T) {
	const threadID = "thread-direct-namespace-updates"
	store := session.NewStore(t.TempDir())
	created := time.Now().UTC()
	if err := store.Create(&session.Record{
		ID: session.ThreadID(threadID), SessionID: threadID,
		CreatedAt: created, UpdatedAt: created, RecencyAt: created,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	newRouter := func() *RuntimeRouter {
		return NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	}
	router := newRouter()
	instructions := "Use the available tools."
	title := directNamespaceMemberForTest("title", "Read the title.")
	notes := directNamespaceMemberForTest("notes", "Read the notes.")
	baseline := incrementalCatalogLikeRust("Run a command.", incrementalToolSearchLikeRust())
	withCatalog := func(members ...map[string]any) []any {
		return append(append([]any{}, baseline...), directNamespaceCatalogForTest(members...)...)
	}
	initial := withCatalog(title, notes)
	options := incrementalToolCatalogOptions{directToolNamespaceUpdates: true}
	turn := func(definitions []any, turnID string) incrementalToolCatalogResult {
		t.Helper()
		history := incrementalHistoryItems(t, router, threadID)
		result, err := router.incrementalToolCatalogForTurnWithOptions(threadID, history, definitions, instructions, "gpt-5.4", turnID, created, options)
		if err != nil {
			t.Fatalf("%s: incrementalToolCatalogForTurnWithOptions: %v", turnID, err)
		}
		return result
	}

	first := turn(initial, "turn-1")
	if !first.Active || !first.Prefix || len(first.SessionItems) != 2 || first.SessionItems[0].Type != "additional_tools" {
		t.Fatalf("window start = %#v", first)
	}

	second := turn(baseline, "turn-2")
	if len(second.SessionItems) != 1 ||
		second.SessionItems[0].Text != "<tools>\nRemoved direct tool namespaces (disabled, don't search):\n- books\n</tools>" ||
		!reflect.DeepEqual(sessionItemContentItemKinds(&second.SessionItems[0]), []string{session.DirectNamespacesRemovedKind}) {
		t.Fatalf("disconnect = %#v", second.SessionItems)
	}

	// A fresh router over the same store resumes the withdrawal checkpoint.
	router = newRouter()
	third := turn(baseline, "turn-3")
	if !third.Active || len(third.SessionItems) != 0 {
		t.Fatalf("resumed disconnect = %#v", third)
	}

	fourth := turn(initial, "turn-4")
	if len(fourth.SessionItems) != 1 ||
		fourth.SessionItems[0].Text != "<tools>\nRestored direct tool namespaces (call directly again):\n- books\n</tools>" ||
		!reflect.DeepEqual(sessionItemContentItemKinds(&fourth.SessionItems[0]), []string{session.DirectNamespacesRestoredKind}) {
		t.Fatalf("reconnect after resume = %#v", fourth.SessionItems)
	}
	record, err := router.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		t.Fatalf("threadRecord error = %v", err)
	}
	if got := directNamespaceRecordCatalogCount(record); got != 1 {
		t.Fatalf("additional_tools recorded after name-only restore = %d, want 1", got)
	}

	fifth := turn(baseline, "turn-5")
	if len(fifth.SessionItems) != 1 || sessionItemContentItemKinds(&fifth.SessionItems[0])[0] != session.DirectNamespacesRemovedKind {
		t.Fatalf("second disconnect = %#v", fifth.SessionItems)
	}

	updated := withCatalog(title, directNamespaceMemberForTest("notes", "Read private notes."))
	sixth := turn(updated, "turn-6")
	if len(sixth.SessionItems) != 2 || sixth.SessionItems[0].Text != session.ToolUpdateHint || sixth.SessionItems[1].Type != "additional_tools" {
		t.Fatalf("changed reconnect = %#v", sixth.SessionItems)
	}
	if names := directNamespaceMembersFromItem(t, sixth.Items[1]); !reflect.DeepEqual(names, []string{"title", "notes"}) {
		t.Fatalf("changed reconnect members = %#v", names)
	}

	seventh := turn(baseline, "turn-7")
	if len(seventh.SessionItems) != 1 || sessionItemContentItemKinds(&seventh.SessionItems[0])[0] != session.DirectNamespacesRemovedKind {
		t.Fatalf("disconnect revised = %#v", seventh.SessionItems)
	}

	partial := withCatalog(title)
	eighth := turn(partial, "turn-8")
	if len(eighth.SessionItems) != 2 || eighth.SessionItems[1].Type != "additional_tools" {
		t.Fatalf("partial reconnect = %#v", eighth.SessionItems)
	}
	if names := directNamespaceMembersFromItem(t, eighth.Items[1]); !reflect.DeepEqual(names, []string{"title"}) {
		t.Fatalf("partial reconnect members = %#v", names)
	}
	for i := range eighth.SessionItems {
		if incrementalDeclarationContainsKind(&eighth.SessionItems[i], session.DirectNamespacesRestoredKind) {
			t.Fatalf("partial reconnect emitted a restored notice: %#v", eighth.SessionItems)
		}
	}

	ninth := turn(baseline, "turn-9")
	if len(ninth.SessionItems) != 1 || sessionItemContentItemKinds(&ninth.SessionItems[0])[0] != session.DirectNamespacesRemovedKind {
		t.Fatalf("disconnect before compaction = %#v", ninth.SessionItems)
	}

	// Compaction rebuilds the window without the books declaration, dropping its
	// withdrawal checkpoint; the next reconnect sends full definitions.
	router.advanceWindowNumber(threadID)
	record, err = router.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		t.Fatalf("threadRecord before compaction error = %v", err)
	}
	record.Items = []session.Item{
		{ID: "summary", Type: "message", Role: "user", Text: "Compacted summary.", CreatedAt: created},
		{ID: "u10", Type: "message", Role: "user", Text: "Continue in the new window.", CreatedAt: created},
	}
	rebuilt := declarationPrefixSessionItemsLikeRust(t, baseline, instructions, threadID, created)
	latest := instructions
	if err := placeIncrementalCatalogBeforeCompactedHistory(record, rebuilt, router.windowNumberForThread(threadID), "gpt-5.4", &latest); err != nil {
		t.Fatalf("placeIncrementalCatalogBeforeCompactedHistory: %v", err)
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatal(err)
	}
	var topLevel map[string]any
	if err := json.Unmarshal(state.TopLevelTools, &topLevel); err != nil {
		t.Fatalf("decode top-level snapshot: %v", err)
	}
	if _, hasWithdrawn := topLevel["withdrawn"]; hasWithdrawn {
		t.Fatalf("compaction kept lost withdrawal checkpoints: %s", state.TopLevelTools)
	}
	if err := router.runtimeSaveThreadRecord(record); err != nil {
		t.Fatalf("runtimeSaveThreadRecord: %v", err)
	}

	tenth := turn(partial, "turn-10")
	if len(tenth.SessionItems) != 2 || tenth.SessionItems[1].Type != "additional_tools" {
		t.Fatalf("post-compaction reconnect = %#v", tenth.SessionItems)
	}
	if names := directNamespaceMembersFromItem(t, tenth.Items[1]); !reflect.DeepEqual(names, []string{"title"}) {
		t.Fatalf("post-compaction reconnect members = %#v", names)
	}
	for i := range tenth.SessionItems {
		if incrementalDeclarationContainsKind(&tenth.SessionItems[i], session.DirectNamespacesRestoredKind) {
			t.Fatalf("post-compaction reconnect emitted a restored notice: %#v", tenth.SessionItems)
		}
	}
}

func TestDirectToolNamespaceUpdatesPendingCompactionSendsFullDeclarationsLikeRust(t *testing.T) {
	const threadID = "thread-direct-namespace-pending-compaction"
	store := session.NewStore(t.TempDir())
	created := time.Now().UTC()
	if err := store.Create(&session.Record{
		ID: session.ThreadID(threadID), SessionID: threadID,
		CreatedAt: created, UpdatedAt: created, RecencyAt: created,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	t.Cleanup(func() { _ = router.Close() })
	instructions := "Use the available tools."
	baseline := incrementalCatalogLikeRust("Run a command.", incrementalToolSearchLikeRust())
	initial := append(append([]any{}, baseline...), directNamespaceCatalogForTest(
		directNamespaceMemberForTest("title", "Read the title."),
		directNamespaceMemberForTest("notes", "Read the notes."),
	)...)
	options := incrementalToolCatalogOptions{directToolNamespaceUpdates: true}
	turn := func(definitions []any, turnID string) incrementalToolCatalogResult {
		t.Helper()
		history := incrementalHistoryItems(t, router, threadID)
		result, err := router.incrementalToolCatalogForTurnWithOptions(threadID, history, definitions, instructions, "gpt-5.4", turnID, created, options)
		if err != nil {
			t.Fatalf("%s: incrementalToolCatalogForTurnWithOptions: %v", turnID, err)
		}
		return result
	}

	if first := turn(initial, "turn-1"); !first.Prefix {
		t.Fatalf("window start = %#v", first)
	}
	if second := turn(baseline, "turn-2"); len(second.SessionItems) != 1 || sessionItemContentItemKinds(&second.SessionItems[0])[0] != session.DirectNamespacesRemovedKind {
		t.Fatalf("disconnect = %#v", second.SessionItems)
	}

	state := router.threads.asyncCompactionState(threadID)
	if state == nil {
		t.Fatal("asyncCompactionState() returned nil")
	}
	if !state.MaybeStart(context.Background(), backgroundCompactionInput{
		History:        []compact.Item{{ID: "user", Type: "message", Role: "user", Kind: "user_message", Text: "hello"}},
		ModelSlug:      "gpt-5.4",
		CompactionHash: "compaction-hash",
	}, nil, func(ctx context.Context, _ backgroundCompactionInput) (*backgroundCompactionCandidate, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}) {
		t.Fatal("MaybeStart() did not launch the pending compaction")
	}
	if !state.isPending() {
		t.Fatal("async compaction state is not pending after MaybeStart()")
	}

	reconnected := turn(initial, "turn-3")
	if len(reconnected.SessionItems) != 2 || reconnected.SessionItems[1].Type != "additional_tools" {
		t.Fatalf("pending compaction reconnect = %#v", reconnected.SessionItems)
	}
	if names := directNamespaceMembersFromItem(t, reconnected.Items[1]); !reflect.DeepEqual(names, []string{"title", "notes"}) {
		t.Fatalf("pending compaction reconnect members = %#v", names)
	}
	for i := range reconnected.SessionItems {
		if incrementalDeclarationContainsKind(&reconnected.SessionItems[i], session.DirectNamespacesRestoredKind) {
			t.Fatalf("pending compaction reconnect emitted a restored notice: %#v", reconnected.SessionItems)
		}
	}
}

func TestDirectToolNamespaceUpdatesSuppressedByRemovedNamespacesHeaderLikeRust(t *testing.T) {
	const threadID = "thread-direct-namespace-header-override"
	store := session.NewStore(t.TempDir())
	created := time.Now().UTC()
	if err := store.Create(&session.Record{
		ID: session.ThreadID(threadID), SessionID: threadID,
		CreatedAt: created, UpdatedAt: created, RecencyAt: created,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4"},
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	instructions := "Use the available tools."
	initial := directNamespaceCatalogForTest(directNamespaceMemberForTest("title", "Read the title."))
	custom := "Unavailable namespaces:"
	options := incrementalToolCatalogOptions{
		directToolNamespaceUpdates: true,
		messageOverrides:           &session.IncrementalToolMessageOverrides{RemovedNamespacesHeader: &custom},
	}

	history := incrementalHistoryItems(t, router, threadID)
	if first, err := router.incrementalToolCatalogForTurnWithOptions(threadID, history, initial, instructions, "gpt-5.4", "turn-1", created, options); err != nil || !first.Prefix {
		t.Fatalf("window start = %#v, err = %v", first, err)
	}
	history = incrementalHistoryItems(t, router, threadID)
	second, err := router.incrementalToolCatalogForTurnWithOptions(threadID, history, nil, instructions, "gpt-5.4", "turn-2", created, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.SessionItems) != 1 || second.SessionItems[0].Text != "Unavailable namespaces:\n- books" ||
		!reflect.DeepEqual(sessionItemContentItemKinds(&second.SessionItems[0]), []string{session.ToolCatalogRemovedDefinitionKind}) {
		t.Fatalf("override removal = %#v", second.SessionItems)
	}
	record, err := router.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		t.Fatalf("threadRecord error = %v", err)
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _, ok := session.DecodeTopLevelToolsSnapshotState(state.TopLevelTools)
	if !ok || len(snapshot.Withdrawn) != 0 {
		t.Fatalf("override snapshot = %#v, want no direct withdrawal checkpoints", snapshot)
	}
}

func TestCompactionPrunesLostDirectNamespaceWithdrawalsLikeRust(t *testing.T) {
	created := time.Now().UTC()
	snapshot, err := session.EncodeTopLevelToolsSnapshotState(session.TopLevelToolsSnapshot{
		Tools:     map[string]string{},
		Withdrawn: map[string]string{"books": "books-hash", "maps": "maps-hash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	worldState, err := session.EncodeWorldState(&session.WorldState{TopLevelTools: snapshot})
	if err != nil {
		t.Fatal(err)
	}
	record := &session.Record{
		ID:       "thread-direct-prune",
		Metadata: session.Metadata{Model: "gpt-5.4", WorldState: worldState, Extra: map[string]any{}},
		Items:    []session.Item{{ID: "summary", Type: "message", Role: "user", Text: "summary", CreatedAt: created}},
	}
	booksPrefix := declarationPrefixSessionItemsLikeRust(t, []any{
		map[string]any{"type": "namespace", "name": "books", "description": "Book tools.", "tools": []any{
			directNamespaceMemberForTest("read", "Read a book."),
		}},
	}, "Use the available tools.", "thread-direct-prune", created)
	if err := placeIncrementalCatalogBeforeCompactedHistory(record, booksPrefix, 1, "gpt-5.4", nil); err != nil {
		t.Fatal(err)
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatal(err)
	}
	pruned, _, ok := session.DecodeTopLevelToolsSnapshotState(state.TopLevelTools)
	if !ok || !reflect.DeepEqual(pruned.Withdrawn, map[string]string{"books": "books-hash"}) {
		t.Fatalf("pruned snapshot = %#v raw=%s", pruned, state.TopLevelTools)
	}

	// No surviving declaration drops every withdrawal checkpoint and keeps the
	// flat ToolsOnly snapshot.
	record.Metadata.WorldState = worldState
	record.Items = []session.Item{{ID: "summary", Type: "message", Role: "user", Text: "summary", CreatedAt: created}}
	otherPrefix := declarationPrefixSessionItemsLikeRust(t, []any{
		map[string]any{"type": "namespace", "name": "functions", "description": "Built-in tools", "tools": []any{
			directNamespaceMemberForTest("exec_command", "Run a command."),
		}},
	}, "Use the available tools.", "thread-direct-prune", created)
	if err := placeIncrementalCatalogBeforeCompactedHistory(record, otherPrefix, 1, "gpt-5.4", nil); err != nil {
		t.Fatal(err)
	}
	state, err = session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(state.TopLevelTools, &object); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if _, hasWithdrawn := object["withdrawn"]; hasWithdrawn {
		t.Fatalf("lost withdrawals stayed in the snapshot: %s", state.TopLevelTools)
	}
	var flat map[string]string
	if err := json.Unmarshal(state.TopLevelTools, &flat); err != nil {
		t.Fatalf("ToolsOnly snapshot = %s", state.TopLevelTools)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(state.TopLevelTools)), "{") || flat["functions"] == "" {
		t.Fatalf("ToolsOnly snapshot = %s", state.TopLevelTools)
	}
}
