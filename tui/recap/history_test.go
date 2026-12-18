package recap

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCollectExcludesNonInteractiveHistoryAndDeduplicatesLikeRust(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	write := func(sub, id string, extra, events string) {
		t.Helper()
		dir := filepath.Join(home, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		meta := `{"timestamp":"2026-03-03T13:00:00Z","type":"session_meta","payload":{"id":"` + id + `","session_id":"` + id + `","timestamp":"2026-03-03T13:00:00Z","cwd":".","source":"cli","originator":"codex-tui","cli_version":"0.0.0"` + extra + `}}`
		before := `{"timestamp":"2026-03-03T13:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"ignored"}}`
		data := before + "\n" + meta + "\n" + events
		if err := os.WriteFile(filepath.Join(dir, "rollout-2026-03-03T13-00-00-"+id+".jsonl"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	common := `{"timestamp":"2026-03-03T13:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"hello"}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"hello"}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"one","content":[{"type":"text","text":"hello"}]}}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"two","content":[{"type":"text","text":"hello"}]}}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"two","content":[{"type":"text","text":"hello"}]}}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":100}}}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"event_msg","payload":{"type":"mcp_tool_call_end","call_id":"nested"}}` + "\n" +
		`{"timestamp":"2026-03-04T13:00:00Z","type":"response_item","payload":{"type":"tool_search_call","execution":"server"}}` + "\n"
	write("sessions", "first", "", common)
	write("archived_sessions", "archived", "", common)
	write("sessions", "fork", `,"forked_from_id":"first","forked_from_ordinal_exclusive":3`, common)
	write("sessions", "side", `,"thread_source":"tui_side_chat"`, common)
	write("sessions", "other", `,"account_scoped":true,"creator_account_id":"other"`, common)
	stats, err := Collect(home, Account{UserID: "user", AccountID: "workspace"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Conversations != 3 || stats.Prompts != 12 || stats.Tokens != 300 || stats.Tools != 6 || stats.Streak() != 2 {
		t.Fatalf("stats = %+v, streak=%d", stats, stats.Streak())
	}
	if !stats.Eligible() {
		t.Fatal("expected eligible stats")
	}
}
