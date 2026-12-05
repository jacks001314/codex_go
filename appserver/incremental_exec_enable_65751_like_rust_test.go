package appserver

import (
	"testing"
	"time"

	"codex_go/codemode"
	"codex_go/session"
)

func TestIncrementalExecFeatureEnableReusesWindowDeclarationLikeRust(t *testing.T) {
	const threadID = "thread-incremental-exec-enable"
	router, _ := newResponsesLiteDeclarationRouter(t, threadID)
	created := time.Now().UTC()
	definitions := incrementalCatalogLikeRust("Stable exec declaration.")
	if _, err := router.incrementalToolCatalogForTurnWithModel(threadID, nil, definitions, "Base instructions.", "gpt-test", "turn-1", created); err != nil {
		t.Fatal(err)
	}

	history := incrementalHistoryItems(t, router, threadID)
	exec := &codemode.ExecDefinitions{
		Entries:          []codemode.ExecDefinition{{Key: "Tool: tools.echo", Description: "### `echo`\nEcho a value."}},
		HelperSignatures: "text(value: string)",
		Advertised:       true,
	}
	result, err := router.incrementalToolCatalogForTurnWithExec(
		threadID,
		history,
		definitions,
		"Base instructions.",
		"gpt-test",
		"turn-2",
		created.Add(time.Minute),
		nil,
		false,
		exec,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Active || result.Prefix || len(result.Items) != 0 || len(result.SessionItems) != 0 {
		t.Fatalf("enable result = %#v, want no declaration or developer message", result)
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
	if !ok || !snapshot.WithExec || snapshot.Exec["Tool: tools.echo"] == "" {
		t.Fatalf("recorded snapshot = %#v raw=%s", snapshot, state.TopLevelTools)
	}
}
