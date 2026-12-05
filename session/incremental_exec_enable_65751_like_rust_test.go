package session

import (
	"strings"
	"testing"

	"codex_go/codemode"
)

func TestIncrementalExecEnablingReusesMatchingDeclarationLikeRust(t *testing.T) {
	definitions := incrementalExecCatalogForTest("exec v1")
	hashes, err := TopLevelToolsHashes(definitions)
	if err != nil {
		t.Fatal(err)
	}
	exec := &codemode.ExecDefinitions{
		Entries:          []codemode.ExecDefinition{{Key: "Tool: tools.echo", Description: "### `echo`\necho v1"}},
		HelperSignatures: "text(value: string)",
		Advertised:       true,
	}
	snapshot, updates, err := TopLevelToolsUpdatesWithExec(
		definitions,
		TopLevelToolsSnapshot{Tools: hashes},
		true,
		ResolveIncrementalToolMessages(nil),
		exec,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 0 {
		t.Fatalf("updates = %#v, want unchanged declaration reuse", updates)
	}
	if !snapshot.WithExec || snapshot.Exec["Tool: tools.echo"] == "" || snapshot.ExecHelpers == nil {
		t.Fatalf("snapshot = %#v, want recorded granular baseline", snapshot)
	}
}

func TestIncrementalExecEnablingChangedDeclarationSendsFullCatalogLikeRust(t *testing.T) {
	previousDefinitions := incrementalExecCatalogForTest("exec v1")
	previous, err := TopLevelToolsHashes(previousDefinitions)
	if err != nil {
		t.Fatal(err)
	}
	current := incrementalExecCatalogForTest("exec v2")
	exec := &codemode.ExecDefinitions{
		Entries:          []codemode.ExecDefinition{{Key: "Tool: tools.echo", Description: "### `echo`\necho v2"}},
		HelperSignatures: "text(value: string)",
		Advertised:       true,
	}
	_, updates, err := TopLevelToolsUpdatesWithExec(current, TopLevelToolsSnapshot{Tools: previous}, true, ResolveIncrementalToolMessages(nil), exec)
	if err != nil {
		t.Fatal(err)
	}
	items := MergeWorldStateUpdates(updates)
	if len(items) != 2 {
		t.Fatalf("items = %#v, want hint plus full exec declaration", items)
	}
	if encoded := marshalTopLevelTestItem(t, items[1]); !strings.Contains(encoded, `"name":"exec"`) || !strings.Contains(encoded, "exec v2") {
		t.Fatalf("full declaration = %s", encoded)
	}
}

func TestIncrementalExecEntryChangesStayGranularLikeRust(t *testing.T) {
	definitions := incrementalExecCatalogForTest("exec stable")
	hashes, err := TopLevelToolsHashes(definitions)
	if err != nil {
		t.Fatal(err)
	}
	helper := worldStateJSONHash("text(value: string)")
	previous := TopLevelToolsSnapshot{
		Tools:       hashes,
		Exec:        map[string]string{"Tool: tools.echo": worldStateJSONHash("### `echo`\necho v1")},
		ExecHelpers: &helper,
		WithExec:    true,
	}
	exec := &codemode.ExecDefinitions{
		Entries:          []codemode.ExecDefinition{{Key: "Tool: tools.echo", Description: "### `echo`\necho v2"}},
		HelperSignatures: "text(value: string)",
		Advertised:       true,
	}
	_, updates, err := TopLevelToolsUpdatesWithExec(definitions, previous, true, ResolveIncrementalToolMessages(nil), exec)
	if err != nil {
		t.Fatal(err)
	}
	items := MergeWorldStateUpdates(updates)
	if len(items) != 1 {
		t.Fatalf("items = %#v, want one granular developer message", items)
	}
	encoded := marshalTopLevelTestItem(t, items[0])
	if !strings.Contains(encoded, "Each replaces its earlier version") || !strings.Contains(encoded, "echo v2") || strings.Contains(encoded, `"additional_tools"`) {
		t.Fatalf("granular update = %s", encoded)
	}
}

func TestIncrementalExecSnapshotRoundTripsLikeRust(t *testing.T) {
	helper := "helper-hash"
	want := TopLevelToolsSnapshot{
		Tools:       map[string]string{"functions.exec": "exec-hash"},
		Exec:        map[string]string{"Tool: tools.echo": "echo-hash"},
		ExecHelpers: &helper,
		WithExec:    true,
	}
	raw, err := EncodeTopLevelToolsExecSnapshot(want)
	if err != nil {
		t.Fatal(err)
	}
	got, _, ok := DecodeTopLevelToolsSnapshotState(raw)
	if !ok || !got.WithExec || got.Tools["functions.exec"] != "exec-hash" || got.Exec["Tool: tools.echo"] != "echo-hash" || got.ExecHelpers == nil || *got.ExecHelpers != helper {
		t.Fatalf("round trip = %#v raw=%s", got, raw)
	}
}

func TestIncrementalExecHashesSurviveTemporaryExecUnavailabilityLikeRust(t *testing.T) {
	helper := "helper-hash"
	previous := TopLevelToolsSnapshot{
		Tools:       map[string]string{"functions.exec": "exec-hash"},
		Exec:        map[string]string{"Tool: tools.echo": "echo-hash"},
		ExecHelpers: &helper,
		WithExec:    true,
	}
	next, _, err := TopLevelToolsUpdatesWithExec(nil, previous, true, ResolveIncrementalToolMessages(nil), &codemode.ExecDefinitions{})
	if err != nil {
		t.Fatal(err)
	}
	if !next.WithExec || next.Exec["Tool: tools.echo"] != "echo-hash" {
		t.Fatalf("snapshot = %#v, want retained exec entry hashes", next)
	}
	if next.ExecHelpers != nil {
		t.Fatalf("helper hash = %v, want cleared while exec is unavailable", next.ExecHelpers)
	}
}

func incrementalExecCatalogForTest(description string) []any {
	return []any{map[string]any{
		"type": "namespace",
		"name": "functions",
		"tools": []any{map[string]any{
			"type":        "custom",
			"name":        "exec",
			"description": description,
		}},
	}}
}
