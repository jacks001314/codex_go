package rollout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

func externalColdReplayFixture(t *testing.T, mode string) (session.Record, string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jsonl")
	body := `{"type":"user","cwd":"/repo","timestamp":"2026-08-01T01:00:00Z","message":{"content":"first request"}}
{"type":"assistant","cwd":"/repo","timestamp":"2026-08-01T01:00:01Z","message":{"content":"first answer"}}
{"type":"system","subtype":"compact_boundary"}
{"type":"user","cwd":"/repo","timestamp":"2026-08-01T01:00:02Z","isCompactSummary":true,"message":{"content":"summary one"}}
{"type":"user","cwd":"/repo","timestamp":"2026-08-01T01:00:03Z","message":{"content":"later request"}}
`
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := ExternalAgentSessionRecord(src, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	// Mirror prepareExternalAgentImportedItems in appserver: visible turns get
	// explicit IDs, the hidden model summary shares its display turn.
	turn := 0
	for idx := range rec.Items {
		if rec.Items[idx].Metadata == nil {
			rec.Items[idx].Metadata = map[string]any{}
		}
		hidden, _ := rec.Items[idx].Metadata["hiddenFromThread"].(bool)
		if !hidden && (strings.EqualFold(rec.Items[idx].Role, "user") || turn == 0) {
			turn++
		}
		if turn == 0 {
			turn = 1
		}
		id := "external-import-turn-" + string(rune('0'+turn))
		rec.Items[idx].Metadata["turn_id"] = id
		rec.Items[idx].Metadata["turnId"] = id
	}
	last := rec.Items[len(rec.Items)-1]
	rec.Items = append(rec.Items, session.Item{
		ID: "external-import-marker", Type: ExternalSessionImportedMarkerType, Role: "assistant",
		Text: ExternalSessionImportedMarker, CreatedAt: last.CreatedAt,
		Metadata: map[string]any{"kind": "external_session_import_marker", "displayOnly": true, "turnId": "external-import-turn-3"},
	})
	home := filepath.Join(dir, "home")
	recorder, err := NewRecorder(&CreateParams{
		CodexHome: home, ThreadID: "thread-" + mode, SessionID: "thread-" + mode, CWD: "/repo",
		ModelProvider: "openai", HistoryMode: mode, Now: time.Unix(1700000000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendSessionItems(recorder, rec.Items, time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("AppendSessionItems(%s) error = %v", mode, err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(recorder.Path())
	if err != nil {
		t.Fatal(err)
	}
	var markerEvents int
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		if row.Type == "event_msg" && row.Payload["type"] == "agent_message" && row.Payload["message"] == ExternalSessionImportedMarker {
			markerEvents++
		}
		if row.Type == "response_item" && strings.Contains(line, ExternalSessionImportedMarker) {
			t.Fatalf("%s persisted the import marker as a response_item: %s", mode, line)
		}
	}
	if markerEvents != 1 {
		t.Fatalf("%s event_msg import marker count = %d, want 1\n%s", mode, markerEvents, raw)
	}
	cold, err := RecordFromPath(recorder.Path(), false)
	if err != nil {
		t.Fatal(err)
	}
	return *cold, recorder.Path()
}

func TestExternalAgentImportColdReplayPreservesScrollbackAndModelCut(t *testing.T) {
	for _, mode := range []string{"legacy", "paginated"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			record, _ := externalColdReplayFixture(t, mode)
			var visible []string
			var summaries, markers int
			for i := range record.Items {
				item := &record.Items[i]
				if item.Text == ExternalSessionImportedMarker {
					markers++
					if !strings.EqualFold(item.Type, ExternalSessionImportedMarkerType) {
						t.Fatalf("cold marker type = %q", item.Type)
					}
				}
				if session.ImportedCompactionMarker(item) {
					summaries++
					if item.Raw == nil || !strings.Contains(string(item.Raw), "compaction.summary") {
						t.Fatalf("cold model summary lost raw payload: %#v", item)
					}
					if !strings.Contains(string(item.Raw), `"input_text"`) || strings.Contains(string(item.Raw), `"turn_id"`) || strings.Contains(string(item.Raw), `"create_time"`) {
						t.Fatalf("cold model summary raw shape = %s", item.Raw)
					}
				}
				hidden, _ := item.Metadata["hiddenFromThread"].(bool)
				if hidden {
					continue
				}
				if item.Text == ExternalSessionImportedMarker {
					continue
				}
				if item.Role == "user" || item.Role == "assistant" {
					visible = append(visible, item.Role+":"+item.Text)
				}
			}
			if summaries != 1 || markers != 1 {
				t.Fatalf("summaries=%d markers=%d items=%#v", summaries, markers, record.Items)
			}
			wantVisible := []string{"user:first request", "assistant:first answer", "user:summary one", "user:later request"}
			if strings.Join(visible, "|") != strings.Join(wantVisible, "|") {
				t.Fatalf("cold visible scrollback = %#v, want %#v", visible, wantVisible)
			}
			history := session.InputItemsFromRecord(&record, &session.HistoryBuildOptions{IncludeToolOutputs: true})
			encoded, _ := json.Marshal(history)
			for _, omitted := range []string{"first request", "first answer", "\"summary one\""} {
				if omitted == "\"summary one\"" {
					// The latest summary must appear once, earlier turns must not.
					if strings.Count(string(encoded), "summary one") != 1 {
						t.Fatalf("summary count = %d: %s", strings.Count(string(encoded), "summary one"), encoded)
					}
					continue
				}
				if strings.Contains(string(encoded), omitted) {
					t.Fatalf("model history replayed %q: %s", omitted, encoded)
				}
			}
			if !strings.Contains(string(encoded), "later request") {
				t.Fatalf("model history missing later request: %s", encoded)
			}
			if len(history) != 2 {
				t.Fatalf("model history len = %d, want summary + later request: %s", len(history), encoded)
			}
			first, _ := json.Marshal(history[0])
			if !strings.Contains(string(first), `"content_item_kinds":["compaction.summary"]`) || !strings.Contains(string(first), `"provenance":{"hook":false,"type":"harness"}`) {
				t.Fatalf("model summary payload = %s", first)
			}
			// The rollout package fast path must agree with session history.
			var rolloutItems []Item
			for i := range record.Items {
				rolloutItems = append(rolloutItems, *ItemFromSessionItem(&record.Items[i]))
			}
			if got := InputItemsFromItems(rolloutItems, true); len(got) != 2 {
				t.Fatalf("rollout model history len = %d: %#v", len(got), got)
			}
		})
	}
}
