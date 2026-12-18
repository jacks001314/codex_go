package recap

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codex_go/rollout"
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

func TestShouldInviteRequiresTenConsecutiveNamedThreadsOnFiveDays(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, rollout.SessionsSubdir, "2026", "12", "18")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		day := time.Date(2026, 12, 1+i%5, 12, 0, 0, 0, time.UTC)
		name := fmt.Sprintf("rollout-%s-%08d-0000-0000-0000-%012d.jsonl", day.Format("2006-01-02T15-04-05"), i, i+1)
		if err := os.WriteFile(filepath.Join(home, rollout.SessionsSubdir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The helper above flattens directories; move to the canonical nested path.
	entries, _ := os.ReadDir(filepath.Join(home, rollout.SessionsSubdir))
	for i, entry := range entries {
		targetDir := filepath.Join(home, rollout.SessionsSubdir, "2026", "12", fmt.Sprintf("%02d", 1+i%5))
		_ = os.MkdirAll(targetDir, 0o755)
		_ = os.Rename(filepath.Join(home, rollout.SessionsSubdir, entry.Name()), filepath.Join(targetDir, entry.Name()))
	}
	if !ShouldInvite(home, 2026) {
		t.Fatal("expected invitation for ten threads over five days")
	}
}

func TestShouldInviteDeduplicatesRevertedRolloutByThreadID(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, rollout.SessionsSubdir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Ten distinct threads over only two days do not satisfy the five-day gate.
	for i := 0; i < 10; i++ {
		day := "2026-12-01"
		if i >= 5 {
			day = "2026-12-02"
		}
		write(fmt.Sprintf("rollout-%sT12-00-00-thread-%d.jsonl", day, i))
	}
	// Reverted rollouts for the same thread must not add a new active day.
	write("rollout-2026-12-03T12-00-00-thread-0_reverted.jsonl")
	write("rollout-2026-12-04T12-00-00-thread-1_reverted.jsonl")
	write("rollout-2026-12-05T12-00-00-thread-2_reverted.jsonl")
	if ShouldInvite(home, 2026) {
		t.Fatal("reverted rollouts must not count as additional threads or days")
	}
}
