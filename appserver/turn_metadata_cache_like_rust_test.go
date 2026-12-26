package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"codex_go/state"
)

// Rust #66364 (`app-server/src/turn_metadata/cache_tests.rs` and
// `turn_metadata_extractors/extraction_tests.rs`) publishes a turn's staged facts
// only when the batches arrived without a gap and the completion still matches
// indexed history. These tests pin the same three guarantees on the Go cache.

func TestTurnMetadataCachePublishesOnlyContinuousWritesLikeRust(t *testing.T) {
	ctx := context.Background()
	config, err := state.NewSqliteConfig(t.TempDir())
	if err != nil {
		t.Fatalf("NewSqliteConfig() error = %v", err)
	}
	cache := &TurnMetadataCache{sqlite: config}
	t.Cleanup(func() { _ = cache.Close() })

	gap, failed, good := "rollout-gap", "rollout-failed", "rollout-good"
	turn := func() *turnMetadataActiveTurn { return &turnMetadataActiveTurn{id: "turn"} }
	active := map[string]*turnMetadataActiveTurn{gap: turn(), failed: turn(), good: turn()}
	search := []byte(`{"type":"webSearch","id":"search","query":"one","action":{"type":"search","queries":["one"]}}`)
	update := func(rollout string, start, end uint64) state.TurnChange {
		return state.TurnChange{
			Rollout:         rollout,
			StartByteOffset: start,
			EndByteOffset:   end,
			Changes: []state.TurnChangeOrdinal{{
				Ordinal: 1,
				Items: []state.ThreadHistoryItemChange{{
					TurnID: "turn", ItemID: "search", ItemType: "webSearch", ItemJSON: search,
				}},
			}},
		}
	}
	// A byte gap abandons the active turn, so a skipped replacement can never be
	// mistaken for a continuation.
	cache.apply(nil, active, update(gap, 1, 2))
	cache.apply(nil, active, update(failed, 0, 1))
	// Reusing the same ordinal violates the turn's uniqueness on the second write.
	cache.apply(nil, active, update(failed, 1, 2))
	cache.apply(nil, active, update(good, 0, 1))
	if len(active) != 1 || active[good] == nil {
		t.Fatalf("active rollouts = %v, want only %s", turnMetadataActiveRollouts(active), good)
	}

	staged := active[good]
	if err := cache.save(ctx, good, staged, nil, &turnMetadataCompletion{end: 3}); err != nil {
		t.Fatalf("save(good) error = %v", err)
	}
	next := &turnMetadataActiveTurn{id: "next"}
	if err := cache.save(ctx, failed, next, nil, &turnMetadataCompletion{end: 5}); err != nil {
		t.Fatalf("save(failed) error = %v", err)
	}
	// Both rollouts staged the same turn ID, so a delayed completion must fail
	// whether that turn was already published or its prefix was discarded.
	for _, rollout := range []string{good, failed} {
		if err := cache.save(ctx, rollout, staged, nil, &turnMetadataCompletion{end: 6}); err == nil {
			t.Fatalf("delayed completion for %s was accepted", rollout)
		}
	}

	db, err := cache.writer(ctx)
	if err != nil {
		t.Fatalf("writer() error = %v", err)
	}
	var version int64
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read cache format: %v", err)
	}
	if version != turnMetadataCacheFormat {
		t.Fatalf("cache format = %d, want %d", version, turnMetadataCacheFormat)
	}
	rows, err := db.QueryContext(ctx, `
SELECT t.rollout, t.position, f.ordinal
FROM turns t LEFT JOIN facts f ON f.turn = t.id
ORDER BY t.position`)
	if err != nil {
		t.Fatalf("read staged rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	type stagedRow struct {
		rollout  string
		position int64
		ordinal  *int64
	}
	var stagedRows []stagedRow
	for rows.Next() {
		var row stagedRow
		var ordinal sql.NullInt64
		if err := rows.Scan(&row.rollout, &row.position, &ordinal); err != nil {
			t.Fatalf("scan staged row: %v", err)
		}
		if ordinal.Valid {
			value := ordinal.Int64
			row.ordinal = &value
		}
		stagedRows = append(stagedRows, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read staged rows: %v", err)
	}
	if len(stagedRows) != 2 {
		t.Fatalf("staged rows = %+v, want two", stagedRows)
	}
	if stagedRows[0].rollout != good || stagedRows[0].position != 3 || stagedRows[0].ordinal == nil || *stagedRows[0].ordinal != 1 {
		t.Fatalf("published row = %+v, want %s at position 3 with fact ordinal 1", stagedRows[0], good)
	}
	if stagedRows[1].rollout != failed || stagedRows[1].position != 5 || stagedRows[1].ordinal != nil {
		t.Fatalf("discarded row = %+v, want %s at position 5 without facts", stagedRows[1], failed)
	}

	// Deleting a thread drops the cached facts with it.
	if err := cache.delete(ctx, good); err != nil {
		t.Fatalf("delete() error = %v", err)
	}
	var facts int64
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM facts`).Scan(&facts); err != nil {
		t.Fatalf("count facts: %v", err)
	}
	if facts != 0 {
		t.Fatalf("facts after delete = %d, want 0", facts)
	}
}

func TestTurnMetadataExtractionKeepsFactsSeparateLikeRust(t *testing.T) {
	// A visited URL and a result link are separate facts.
	assertTurnMetadataFacts(t, []byte(`{"type":"webSearch","id":"s","query":"unused",
  "action":{"type":"findInPage","url":"https://example.org"},
  "results":[{"url":"https://example.org/result","title":"Page","snippet":"body"}]}`), `
[{"type":"webSearch","query":null,"queries":[],"viewedUrl":"https://example.org","links":[]},
 {"type":"webSearch","query":null,"queries":[],"viewedUrl":null,
  "links":[{"url":"https://example.org/result","title":"Page"}]}]`)

	// Without a query list the action's singular query is the only record.
	assertTurnMetadataFacts(t, []byte(`{"type":"webSearch","id":"s","query":"display","action":{"type":"search","query":"original"}}`),
		`[{"type":"webSearch","query":"original","queries":[],"viewedUrl":null,"links":[]}]`)

	// Every summary section is checked; raw content is ignored.
	reasoning := func(summary string) ([]ThreadTurnMetadataRecord, bool) {
		return extractTurnMetadataFacts([]byte(`{"type":"reasoning","id":"r","summary":`+summary+`,"content":["private"]}`), false)
	}
	if facts, supported := reasoning(`[""]`); !supported || len(facts) != 0 {
		t.Fatalf("empty summary = (%v, supported=%t), want no facts and supported", facts, supported)
	}
	if facts, supported := reasoning(`["","later"]`); !supported || len(facts) != 1 || facts[0].Type != "reasoning" {
		t.Fatalf("non-empty reasoning summary = (%v, supported=%t), want a reasoning fact", facts, supported)
	}

	// Unsupported input is staged as null, an empty fact list as [].
	contributions := extractTurnMetadataItems([]turnMetadataItem{
		{ordinal: 1, itemID: "search", payload: []byte(`{"type":"webSearch","id":"search","query":"one","action":{"type":"search","queries":["one"]}}`)},
		{ordinal: 2, itemID: "sleep", payload: []byte(`{"type":"sleep","id":"sleep","durationMs":1}`)},
		{ordinal: 3, itemID: "command", payload: []byte(`{"type":"commandExecution","id":"command","command":"private","cwd":"/repo","status":"completed","aggregatedOutput":"private","commandActions":[{"type":"read","command":"private","name":"file","path":"/repo/skills/README.md"}]}`)},
		{ordinal: 4, itemID: "missing-id", payload: []byte(`{"type":"webSearch","query":"one"}`)},
		{ordinal: 5, itemID: "partial-command", payload: []byte(`{"type":"commandExecution","id":"partial-command"}`)},
	}, "turn")
	if len(contributions) != 5 {
		t.Fatalf("contributions = %d, want 5", len(contributions))
	}
	if contributions[0].records == "[]" || contributions[0].records == "null" || contributions[0].itemID != "search" {
		t.Fatalf("search contribution = %+v, want extracted facts", contributions[0])
	}
	if contributions[1].records != "[]" {
		t.Fatalf("sleep contribution = %q, want an empty fact list", contributions[1].records)
	}
	if contributions[2].records != `[{"type":"command"}]` || contributions[3].records != "null" || contributions[4].records != "null" {
		t.Fatalf("unsupported contributions = %q/%q/%q, want command/null/null", contributions[2].records, contributions[3].records, contributions[4].records)
	}

	// The cache stores the item ID on every fact, so a repeated long ID is bounded
	// without capping the number of facts.
	longID := strings.Repeat("a", 257)
	bounded := extractTurnMetadataItems([]turnMetadataItem{{
		ordinal: 1, itemID: longID,
		payload: []byte(`{"type":"webSearch","id":"` + longID + `","query":"one","action":{"type":"search","queries":["one","two"]}}`),
	}}, "turn")
	if len(bounded) != 1 || bounded[0].records != "null" {
		t.Fatalf("bounded contribution = %+v, want null for a long repeated item ID", bounded)
	}
}

func TestTurnMetadataActivityExtractionMatchesRust(t *testing.T) {
	// Reasoning checks every summary section, ignoring raw content.
	reasoning := func(summary string) ([]ThreadTurnMetadataRecord, bool) {
		return extractTurnMetadataFacts([]byte(`{"type":"reasoning","id":"r","summary":`+summary+`,"content":["private"]}`), false)
	}
	if facts, supported := reasoning(`[]`); !supported || len(facts) != 0 {
		t.Fatalf("empty summary = (%v, supported=%t), want no facts and supported", facts, supported)
	}
	if facts, supported := reasoning(`["","later"]`); !supported || len(facts) != 1 || facts[0].Type != "reasoning" {
		t.Fatalf("non-empty reasoning summary = (%v, supported=%t), want a reasoning fact", facts, supported)
	}
	if _, supported := reasoning(`[null]`); supported {
		t.Fatal("a non-string reasoning summary entry must stay unsupported")
	}

	// Commentary is distinct from reasoning and visible messages. Marker lines
	// and file citations fall back to unsupported.
	commentary := []byte(`{"type":"agentMessage","id":"message","text":"Checking Foo::new()","phase":"commentary"}`)
	assertTurnMetadataFacts(t, commentary, `[{"type":"commentary"}]`)
	for _, text := range []string{
		"::notice{title=Update}",
		"I checked 【/repo/brief.pdf†L1】",
		":codex-file-citation{path=brief.pdf}",
	} {
		payload, _ := json.Marshal(map[string]any{"type": "agentMessage", "id": "message", "text": text, "phase": "commentary"})
		if _, supported := extractTurnMetadataFacts(payload, false); supported {
			t.Fatalf("commentary marker %q unexpectedly supported", text)
		}
	}
	if facts, supported := extractTurnMetadataFacts([]byte(`{"type":"agentMessage","id":"message","text":"  ","phase":"commentary"}`), false); !supported || len(facts) != 0 {
		t.Fatalf("blank commentary = (%v, supported=%t), want no facts and supported", facts, supported)
	}
	if _, supported := extractTurnMetadataFacts([]byte(`{"type":"agentMessage","id":"message","text":"answer","phase":"final_answer"}`), false); supported {
		t.Fatal("visible agent messages must stay unsupported")
	}

	// Commands only need a marker unless they show a skill.
	command := func(path string) (bool, []ThreadTurnMetadataRecord) {
		payload, _ := json.Marshal(map[string]any{
			"type": "commandExecution", "id": "command", "command": "private",
			"cwd": "/repo", "status": "completed", "aggregatedOutput": "private",
			"commandActions": []any{map[string]any{"type": "read", "command": "private", "name": "file", "path": path}},
		})
		facts, supported := extractTurnMetadataFacts(payload, false)
		return supported, facts
	}
	if supported, facts := command("/repo/skills/README.md"); !supported || len(facts) != 1 || facts[0].Type != "command" {
		t.Fatalf("ordinary command = (%v, %v)", supported, facts)
	}
	if supported, facts := command("/repo/docs/SKILL.md"); !supported || len(facts) != 1 || facts[0].Type != "command" {
		t.Fatalf("docs skill command = (%v, %v)", supported, facts)
	}
	if supported, _ := command("/plugins/helper/SKILL.md"); supported {
		t.Fatal("plugin skill command must stay unsupported")
	}
	if supported, _ := command("/home/.codex/skills/test/SKILL.md"); supported {
		t.Fatal(".codex skill command must stay unsupported")
	}

	// Compaction is unsupported, matching Rust's activity fallback.
	if _, supported := extractTurnMetadataFacts([]byte(`{"type":"contextCompaction","id":"c"}`), false); supported {
		t.Fatal("compaction must stay unsupported")
	}
	// A non-empty reasoning summary yields the reasoning fact; raw content is ignored.
	if facts, supported := extractTurnMetadataFacts([]byte(`{"type":"reasoning","id":"r","summary":["thinking"],"content":["private"]}`), false); !supported || len(facts) != 1 || facts[0].Type != "reasoning" {
		t.Fatalf("non-empty reasoning = (%v, supported=%t), want one reasoning fact", facts, supported)
	}
}

func assertTurnMetadataFacts(t *testing.T, payload []byte, wantJSON string) {
	t.Helper()
	facts, supported := extractTurnMetadataFacts(payload, false)
	if !supported {
		t.Fatalf("extract(%s) reported unsupported", payload)
	}
	got, err := json.Marshal(facts)
	if err != nil {
		t.Fatalf("marshal extracted facts: %v", err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("decode extracted facts: %v", err)
	}
	if err := json.Unmarshal([]byte(wantJSON), &wantValue); err != nil {
		t.Fatalf("decode expected facts: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("facts = %s, want %s", got, strings.Join(strings.Fields(wantJSON), " "))
	}
}

func turnMetadataActiveRollouts(active map[string]*turnMetadataActiveTurn) []string {
	out := make([]string, 0, len(active))
	for rollout := range active {
		out = append(out, rollout)
	}
	return out
}
