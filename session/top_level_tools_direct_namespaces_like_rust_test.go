package session

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"codex_go/codemode"
)

// Rust #69224 (`codex-rs/core/src/context/world_state/top_level_tools_tests.rs`):
// the opt-in direct namespace updates withdraw whole namespaces by name and
// restore them by name only when the namespace matches the withdrawal
// checkpoint and its latest retained declaration is complete and identical.

func directNamespaceRestoredNotice(names ...string) map[string]any {
	return liteDeveloperMessage(
		"<tools>\nRestored direct tool namespaces (call directly again):\n- "+strings.Join(names, "\n- ")+"\n</tools>",
		DirectNamespacesRestoredKind,
	)
}

func directNamespaceRemovedNotice(names ...string) map[string]any {
	return liteDeveloperMessage(
		"<tools>\nRemoved direct tool namespaces (disabled, don't search):\n- "+strings.Join(names, "\n- ")+"\n</tools>",
		DirectNamespacesRemovedKind,
	)
}

func directNamespaceUpdatesForTest(t *testing.T, definitions []any, previous TopLevelToolsSnapshot, previousKnown bool, direct DirectToolNamespaceUpdates, execDefinitions *codemode.ExecDefinitions) (TopLevelToolsSnapshot, []any) {
	t.Helper()
	snapshot, updates, err := TopLevelToolsUpdatesForTurn(definitions, previous, previousKnown, ResolveIncrementalToolMessages(nil), direct, execDefinitions)
	if err != nil {
		t.Fatalf("TopLevelToolsUpdatesForTurn: %v", err)
	}
	return snapshot, MergeWorldStateUpdates(updates)
}

// Rust `name_only_return_requires_the_latest_retained_declaration_for_each_namespace`.
func TestDirectToolNamespaceNameOnlyReturnRequiresLatestRetainedDeclarationLikeRust(t *testing.T) {
	books := liteNamespace("books", []any{liteDeclaration("read")})
	maps := liteNamespace("maps", []any{liteDeclaration("locate")})
	title := liteDeclaration("title")
	title["description"] = "Show the revised title."
	revised := liteNamespace("library", []any{title, liteDeclaration("notes")})
	partial := liteNamespace("library", []any{title})
	initialLibrary := liteNamespace("library", []any{liteDeclaration("title"), liteDeclaration("notes")})

	before, _ := directNamespaceUpdatesForTest(t, []any{books, maps, revised}, TopLevelToolsSnapshot{}, false, DirectToolNamespaceUpdates{}, nil)
	emptyDirect := PrepareDirectToolNamespaceUpdates(TopLevelToolsSnapshot{}, false, nil, nil)
	withdrawn, removal := directNamespaceUpdatesForTest(t, nil, before, true, emptyDirect, nil)
	if len(withdrawn.Withdrawn) != 3 || withdrawn.Withdrawn["books"] == "" || withdrawn.Withdrawn["maps"] == "" || withdrawn.Withdrawn["library"] == "" {
		t.Fatalf("withdrawn checkpoints = %#v, want every removed namespace", withdrawn.Withdrawn)
	}
	if !sameWorldStateJSON(t, []any{directNamespaceRemovedNotice("books", "library", "maps")}, removal) {
		t.Fatalf("withdrawal updates = %#v", removal)
	}

	// The latest library delta exactly matches the returning subset, but notes
	// was also active at withdrawal. A search supersedes books. Only maps can
	// return by name.
	history := []any{
		map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{books, maps, initialLibrary}},
		map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{partial}},
		map[string]any{
			"type":      "tool_search_output",
			"call_id":   "find-books",
			"status":    "completed",
			"execution": "client",
			"tools":     []any{liteNamespace("books", []any{liteDeclaration("borrow")})},
		},
	}
	returning := []any{books, maps, partial}
	direct := PrepareDirectToolNamespaceUpdates(withdrawn, true, returning, history)
	if !reflect.DeepEqual(direct.Retained, []bool{false, true, true}) {
		t.Fatalf("retained declarations = %#v, want only maps and library retained", direct.Retained)
	}
	next, updates := directNamespaceUpdatesForTest(t, returning, withdrawn, true, direct, nil)
	want := []any{
		liteDeveloperMessage(ToolUpdateHint, ToolCatalogUpdateHintKind),
		liteAdditionalTools([]any{books, partial}),
		directNamespaceRestoredNotice("maps"),
	}
	if !sameWorldStateJSON(t, want, updates) {
		t.Fatalf("returning updates = %#v, want %#v", updates, want)
	}
	if len(next.Withdrawn) != 0 {
		t.Fatalf("restored checkpoints = %#v, want none", next.Withdrawn)
	}
	if _, repeat := directNamespaceUpdatesForTest(t, returning, next, true, direct, nil); len(repeat) != 0 {
		t.Fatalf("repeat updates = %#v, want none", repeat)
	}
}

func TestDirectToolNamespaceRoundTripKeepsExecBaselineLikeRust(t *testing.T) {
	execTool := map[string]any{
		"type":        "custom",
		"name":        "exec",
		"description": "Execute tools.",
		"format":      map[string]any{"type": "grammar", "syntax": "lark", "definition": "grammar"},
	}
	execNamespace := map[string]any{
		"type": "namespace", "name": "functions", "description": "",
		"tools": []any{execTool},
	}
	visible := map[string]any{
		"type": "namespace", "name": "functions", "description": "",
		"tools": []any{execTool, liteDeclaration("wait")},
	}
	hidden := map[string]any{
		"type": "namespace", "name": "functions", "description": "",
		"tools": []any{liteDeclaration("wait")},
	}
	other := liteNamespace("other", []any{liteDeclaration("lookup")})

	baseline, _ := directNamespaceUpdatesForTest(t, []any{other}, TopLevelToolsSnapshot{}, false, DirectToolNamespaceUpdates{}, nil)
	withdrawn, removal := directNamespaceUpdatesForTest(
		t, nil, baseline, true,
		PrepareDirectToolNamespaceUpdates(TopLevelToolsSnapshot{}, false, nil, nil), nil,
	)
	if len(withdrawn.Withdrawn) != 1 || withdrawn.Withdrawn["other"] == "" {
		t.Fatalf("withdrawn checkpoints = %#v", withdrawn.Withdrawn)
	}
	if !sameWorldStateJSON(t, []any{directNamespaceRemovedNotice("other")}, removal) {
		t.Fatalf("withdrawal updates = %#v", removal)
	}
	history := []any{map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{other}}}
	direct := PrepareDirectToolNamespaceUpdates(withdrawn, true, []any{other}, history)
	restored, restoredUpdates := directNamespaceUpdatesForTest(t, []any{other}, withdrawn, true, direct, nil)
	if !sameWorldStateJSON(t, []any{directNamespaceRestoredNotice("other")}, restoredUpdates) {
		t.Fatalf("restored updates = %#v", restoredUpdates)
	}
	if len(restored.Withdrawn) != 0 {
		t.Fatalf("restored checkpoints = %#v, want none", restored.Withdrawn)
	}

	// Host policy can allow wait before it allows exec. The empty exec catalog
	// remains a known baseline even if a direct namespace was withdrawn.
	waiting, _ := directNamespaceUpdatesForTest(t, []any{hidden}, TopLevelToolsSnapshot{}, false, DirectToolNamespaceUpdates{}, &codemode.ExecDefinitions{})
	if !waiting.WithExec || waiting.ExecHelpers != nil {
		t.Fatalf("waiting snapshot = %#v, want a known empty exec baseline", waiting)
	}
	_, readyUpdates := directNamespaceUpdatesForTest(t, []any{visible}, waiting, true, DirectToolNamespaceUpdates{}, &codemode.ExecDefinitions{Advertised: true})
	expected := []any{
		liteDeveloperMessage(ToolUpdateHint, ToolCatalogUpdateHintKind),
		liteAdditionalTools([]any{execNamespace}),
	}
	if !sameWorldStateJSON(t, expected, readyUpdates) {
		t.Fatalf("ready updates = %#v, want %#v", readyUpdates, expected)
	}

	before, _ := directNamespaceUpdatesForTest(t, []any{hidden, other}, TopLevelToolsSnapshot{}, false, DirectToolNamespaceUpdates{}, &codemode.ExecDefinitions{})
	waitingDirect := PrepareDirectToolNamespaceUpdates(TopLevelToolsSnapshot{}, false, []any{hidden}, nil)
	checkpoint, checkpointUpdates := directNamespaceUpdatesForTest(t, []any{hidden}, before, true, waitingDirect, &codemode.ExecDefinitions{})
	if checkpoint.Withdrawn["other"] == "" {
		t.Fatalf("withdrawal checkpoint = %#v, want an entry for other", checkpoint.Withdrawn)
	}
	if !sameWorldStateJSON(t, []any{directNamespaceRemovedNotice("other")}, checkpointUpdates) {
		t.Fatalf("withdrawal updates = %#v", checkpointUpdates)
	}
	if !checkpoint.WithExec || len(checkpoint.Exec) != 0 {
		t.Fatalf("checkpoint snapshot = %#v, want a retained empty exec baseline", checkpoint)
	}

	raw, err := EncodeTopLevelToolsSnapshotState(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	restoredCheckpoint, _, ok := DecodeTopLevelToolsSnapshotState(raw)
	if !ok || !restoredCheckpoint.WithExec || restoredCheckpoint.Withdrawn["other"] == "" {
		t.Fatalf("round trip checkpoint = %#v raw=%s", restoredCheckpoint, raw)
	}
	readyDirect := PrepareDirectToolNamespaceUpdates(TopLevelToolsSnapshot{}, false, []any{visible}, nil)
	current, restoredExecUpdates := directNamespaceUpdatesForTest(t, []any{visible}, restoredCheckpoint, true, readyDirect, &codemode.ExecDefinitions{Advertised: true})
	if !sameWorldStateJSON(t, expected, restoredExecUpdates) {
		t.Fatalf("restored exec updates = %#v, want %#v", restoredExecUpdates, expected)
	}
	if _, repeat := directNamespaceUpdatesForTest(t, []any{visible}, current, true, readyDirect, &codemode.ExecDefinitions{Advertised: true}); len(repeat) != 0 {
		t.Fatalf("repeat exec updates = %#v, want none", repeat)
	}

	// A withdrawal without a granular baseline must not force a second full
	// declaration, and it does not establish an exec baseline on its own.
	whole := PrepareDirectToolNamespaceUpdates(TopLevelToolsSnapshot{}, false, []any{visible}, nil)
	wholeCheckpoint, wholeUpdates := directNamespaceUpdatesForTest(t, []any{visible}, before, true, whole, nil)
	wantWhole := append(append([]any{}, expected...), directNamespaceRemovedNotice("other"))
	if !sameWorldStateJSON(t, wantWhole, wholeUpdates) {
		t.Fatalf("whole catalog updates = %#v, want %#v", wholeUpdates, wantWhole)
	}
	if wholeCheckpoint.WithExec || wholeCheckpoint.Exec != nil {
		t.Fatalf("whole catalog snapshot = %#v, want no exec baseline from a withdrawal alone", wholeCheckpoint)
	}
	raw, err = EncodeTopLevelToolsSnapshotState(wholeCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	var encoded map[string]any
	if err := json.Unmarshal(raw, &encoded); err != nil {
		t.Fatalf("decode encoded snapshot: %v", err)
	}
	if _, hasExec := encoded["exec"]; hasExec {
		t.Fatalf("withdrawal alone serialized an exec baseline: %s", raw)
	}
	restoredWhole, _, ok := DecodeTopLevelToolsSnapshotState(raw)
	if !ok || restoredWhole.Withdrawn["other"] == "" {
		t.Fatalf("whole round trip = %#v raw=%s", restoredWhole, raw)
	}
	if _, wholeRestoredUpdates := directNamespaceUpdatesForTest(t, []any{visible}, restoredWhole, true, readyDirect, &codemode.ExecDefinitions{Advertised: true}); len(wholeRestoredUpdates) != 0 {
		t.Fatalf("restored whole updates = %#v, want none", wholeRestoredUpdates)
	}
}

func TestDirectToolNamespaceSnapshotRoundTripsLikeRust(t *testing.T) {
	withdrawnOnly := TopLevelToolsSnapshot{
		Tools:     map[string]string{"books": "header", "books.read": "read"},
		Withdrawn: map[string]string{"library": "digest"},
	}
	raw, err := EncodeTopLevelToolsSnapshotState(withdrawnOnly)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if _, hasExec := object["exec"]; hasExec {
		t.Fatalf("withdrawal alone serialized an exec baseline: %s", raw)
	}
	decoded, _, ok := DecodeTopLevelToolsSnapshotState(raw)
	if !ok || decoded.WithExec || decoded.Exec != nil || decoded.Withdrawn["library"] != "digest" || decoded.Tools["books.read"] != "read" {
		t.Fatalf("withdrawn round trip = %#v raw=%s", decoded, raw)
	}

	helper := "helper-hash"
	withExec := withdrawnOnly
	withExec.WithExec = true
	withExec.Exec = map[string]string{}
	withExec.ExecHelpers = &helper
	raw, err = EncodeTopLevelToolsSnapshotState(withExec)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, ok = DecodeTopLevelToolsSnapshotState(raw)
	if !ok || !decoded.WithExec || decoded.Exec == nil || len(decoded.Exec) != 0 || decoded.ExecHelpers == nil || *decoded.ExecHelpers != helper || decoded.Withdrawn["library"] != "digest" {
		t.Fatalf("exec round trip = %#v raw=%s", decoded, raw)
	}

	flat, err := EncodeTopLevelToolsSnapshotState(TopLevelToolsSnapshot{Tools: map[string]string{"functions": "header"}})
	if err != nil {
		t.Fatal(err)
	}
	var bare map[string]string
	if err := json.Unmarshal(flat, &bare); err != nil || bare["functions"] != "header" {
		t.Fatalf("tools-only snapshot = %s", flat)
	}
}

func TestDirectToolNamespacePruneWithdrawalsLikeRust(t *testing.T) {
	snapshot := TopLevelToolsSnapshot{
		Tools:     map[string]string{},
		Withdrawn: map[string]string{"books": "b", "maps": "m", "library": "l"},
	}
	history := []any{
		map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{
			liteNamespace("books", []any{liteDeclaration("read")}),
		}},
		map[string]any{"type": "tool_search_output", "tools": []any{
			liteNamespace("maps", []any{liteDeclaration("locate")}),
		}},
		map[string]any{"type": "message", "role": "developer", "content": []any{
			map[string]any{"type": "input_text", "text": "library"},
		}},
	}
	pruned := PruneTopLevelToolsWithdrawals(snapshot, history)
	if !reflect.DeepEqual(pruned.Withdrawn, map[string]string{"books": "b"}) {
		t.Fatalf("pruned withdrawals = %#v, want only books", pruned.Withdrawn)
	}

	none := PruneTopLevelToolsWithdrawals(TopLevelToolsSnapshot{Tools: map[string]string{}, Withdrawn: map[string]string{"maps": "m"}}, nil)
	raw, err := EncodeTopLevelToolsSnapshotState(none)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if _, hasWithdrawn := object["withdrawn"]; hasWithdrawn {
		t.Fatalf("empty withdrawals stayed in the snapshot: %s", raw)
	}
}

func TestDirectToolNamespaceHeaderOverridesLikeRust(t *testing.T) {
	blank := " "
	tooLong := strings.Repeat("x", 513)
	fallback := ResolveIncrementalToolMessages(&IncrementalToolMessageOverrides{
		AddedDirectToolNamespacesHeader:   &tooLong,
		RemovedDirectToolNamespacesHeader: &blank,
	})
	if fallback.AddedDirectToolNamespacesHeader != directNamespacesRestoredHeader || fallback.RemovedDirectToolNamespacesHeader != directNamespacesRemovedHeader {
		t.Fatalf("fallback headers = %#v", fallback)
	}
	added := "Catalog namespaces added:"
	removed := "Catalog namespaces removed:"
	custom := ResolveIncrementalToolMessages(&IncrementalToolMessageOverrides{
		AddedDirectToolNamespacesHeader:   &added,
		RemovedDirectToolNamespacesHeader: &removed,
	})
	if custom.AddedDirectToolNamespacesHeader != added || custom.RemovedDirectToolNamespacesHeader != removed {
		t.Fatalf("custom headers = %#v", custom)
	}
	notice := directToolNamespaceNotice(custom.RemovedDirectToolNamespacesHeader, []string{"books"}, DirectNamespacesRemovedKind)
	encoded, err := json.Marshal(notice)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "Catalog namespaces removed:\\n- books") || !strings.Contains(string(encoded), DirectNamespacesRemovedKind) {
		t.Fatalf("custom notice = %s", encoded)
	}
}
