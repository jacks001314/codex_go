package state

import (
	"context"
	"testing"

	"codex_go/rollout"
)

// Rust #69503 keys a turn's cached metadata to its source rollout as well as
// its completion ordinal. Only a readable segment of the requested thread's
// own rollout chain may read the shared cache, so forked children and subagent
// rollouts never inherit their ancestors' facts.
func TestListThreadHistoryMetadataSourcesFollowSegmentEligibilityLikeRust(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	runtime, err := InitStateRuntime(ctx, mustSQLiteConfig(t, home), "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	standalonePath := writePaginatedHistoryFixture(t, home, "metadata-standalone", nil, []historyFixtureTurn{
		{ID: "standalone-turn", Items: []historyFixtureItem{{ID: "standalone-item", Type: "userMessage", Text: "hi"}}},
	})
	if err := runtime.ReconcileRollout(ctx, standalonePath, false); err != nil {
		t.Fatal(err)
	}
	standalone, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "metadata-standalone", PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true,
	})
	if err != nil {
		t.Fatalf("standalone ListThreadHistoryTurns() error = %v", err)
	}
	if len(standalone.Turns) != 1 {
		t.Fatalf("standalone turns = %d, want 1", len(standalone.Turns))
	}
	source := standalone.Turns[0].MetadataSource()
	if source == nil || source.RolloutID != "metadata-standalone" || source.Position <= 0 {
		t.Fatalf("standalone metadata source = %+v, want its own rollout and completion ordinal", source)
	}

	parentPath := writePaginatedHistoryFixture(t, home, "metadata-parent", nil, []historyFixtureTurn{
		{ID: "parent-turn", Items: []historyFixtureItem{{ID: "parent-item", Type: "userMessage", Text: "parent"}}},
	})
	if err := runtime.ReconcileRollout(ctx, parentPath, false); err != nil {
		t.Fatal(err)
	}
	base := paginatedHistoryBase(t, ctx, runtime, "metadata-parent", parentPath)
	childPath := writePaginatedHistoryFixtureWithParams(t, home, "metadata-child", func(params *rollout.CreateParams) {
		params.ForkedFromID = "metadata-parent"
	}, base, []historyFixtureTurn{
		{ID: "child-turn", Items: []historyFixtureItem{{ID: "child-item", Type: "userMessage", Text: "child"}}},
	})
	if err := runtime.ReconcileRollout(ctx, childPath, false); err != nil {
		t.Fatal(err)
	}
	forked, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "metadata-child", PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true,
	})
	if err != nil {
		t.Fatalf("forked ListThreadHistoryTurns() error = %v", err)
	}
	if got := historyTurnIDs(forked.Turns); !equalStrings(got, []string{"child-turn", "parent-turn"}) {
		t.Fatalf("forked turns = %v, want child then inherited parent", got)
	}
	for _, turn := range forked.Turns {
		if source := turn.MetadataSource(); source != nil {
			t.Fatalf("forked %s metadata source = %+v, want none", turn.TurnID, source)
		}
	}

	subagentPath := writePaginatedHistoryFixtureWithParams(t, home, "metadata-subagent", func(params *rollout.CreateParams) {
		params.Source = "subagent_review"
	}, nil, []historyFixtureTurn{
		{ID: "subagent-turn", Items: []historyFixtureItem{{ID: "subagent-item", Type: "userMessage", Text: "review"}}},
	})
	if err := runtime.ReconcileRollout(ctx, subagentPath, false); err != nil {
		t.Fatal(err)
	}
	subagent, err := runtime.ListThreadHistoryTurns(ctx, ThreadHistoryListTurnsParams{
		ThreadID: "metadata-subagent", PageSize: 10, SortDirection: ThreadHistorySortDesc,
		ItemsView: ThreadHistoryItemsNotLoaded, IncludeSources: true,
	})
	if err != nil {
		t.Fatalf("subagent ListThreadHistoryTurns() error = %v", err)
	}
	if len(subagent.Turns) != 1 || subagent.Turns[0].MetadataSource() != nil {
		t.Fatalf("subagent metadata source = %+v, want none", subagent.Turns)
	}
}
