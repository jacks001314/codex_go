package appserver

import (
	"encoding/json"
	"testing"
)

// Rust #69503 resumes a metadata listing inside a turn only when both the
// cursor's anchor and its source rollout match. A replacement turn can reuse a
// discarded turn's ordinal, so the anchor alone cannot identify its facts.
func TestThreadMetadataResumesTurnOnlyForMatchingSourceRolloutLikeRust(t *testing.T) {
	harness := newTurnMetadataHistoryHarness(t,
		turnMetadataHistoryTurn{id: "turn-1", queries: metadataQueries("turn-1", 20)},
		turnMetadataHistoryTurn{id: "turn-2", queries: metadataQueries("turn-2", 3)},
	)
	harness.waitForMetadata(t, "turn-1", "turn-2")

	first := harness.metadataList(t, 2, ThreadMetadataListParams{ThreadID: harness.threadID, Limit: intPtr(1)})
	if first.Error != nil {
		t.Fatalf("thread/metadata/list error = %+v", first.Error)
	}
	page := first.Result.(*ThreadMetadataListResponse)
	if len(page.Data) != 1 || page.Data[0].TurnID != "turn-2" || page.NextCursor == nil {
		t.Fatalf("first page = %+v, want one turn-2 record and a continuation cursor", page)
	}
	if got := page.Data[0].Record.Queries; len(got) != 1 || got[0] != "turn-2 query 0" {
		t.Fatalf("first record queries = %v, want turn-2 query 0", got)
	}

	var cursor turnMetadataCursor
	if err := json.Unmarshal([]byte(*page.NextCursor), &cursor); err != nil {
		t.Fatalf("decode cursor %q: %v", *page.NextCursor, err)
	}
	if cursor.Anchor == nil || cursor.After == nil {
		t.Fatalf("cursor = %+v, want an anchor and a fact continuation", cursor)
	}
	if cursor.Rollout == nil || *cursor.Rollout != harness.threadID {
		t.Fatalf("cursor rollout = %v, want %q", cursor.Rollout, harness.threadID)
	}

	resumed := harness.metadataList(t, 3, ThreadMetadataListParams{
		ThreadID: harness.threadID, Limit: intPtr(1), Cursor: page.NextCursor,
	})
	if resumed.Error != nil {
		t.Fatalf("resumed thread/metadata/list error = %+v", resumed.Error)
	}
	resumedPage := resumed.Result.(*ThreadMetadataListResponse)
	if len(resumedPage.Data) != 1 {
		t.Fatalf("resumed page = %+v, want one record", resumedPage)
	}
	if got := resumedPage.Data[0].Record.Queries; len(got) != 1 || got[0] != "turn-2 query 1" {
		t.Fatalf("resumed record queries = %v, want turn-2 query 1", got)
	}

	// A replacement rollout reusing the discarded turn's ordinal keeps the
	// anchor, but its facts cannot continue the old rollout's page.
	other := "replacement-rollout"
	mismatch := turnMetadataCursor{Anchor: cursor.Anchor, After: cursor.After, Rollout: &other}
	encoded, err := mismatch.encode()
	if err != nil {
		t.Fatalf("encode mismatched cursor: %v", err)
	}
	restarted := harness.metadataList(t, 4, ThreadMetadataListParams{
		ThreadID: harness.threadID, Limit: intPtr(1), Cursor: encoded,
	})
	if restarted.Error != nil {
		t.Fatalf("restarted thread/metadata/list error = %+v", restarted.Error)
	}
	restartedPage := restarted.Result.(*ThreadMetadataListResponse)
	if len(restartedPage.Data) != 1 {
		t.Fatalf("restarted page = %+v, want one record", restartedPage)
	}
	if got := restartedPage.Data[0].Record.Queries; len(got) != 1 || got[0] != "turn-2 query 0" {
		t.Fatalf("restarted record queries = %v, want the turn restarted at turn-2 query 0", got)
	}
}
