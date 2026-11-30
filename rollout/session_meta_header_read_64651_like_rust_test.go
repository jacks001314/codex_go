package rollout

import (
	"os"
	"path/filepath"
	"testing"
)

// Rust #64651 (thread-store/src/local/read_thread.rs): a metadata read parses
// only the selected rollout's session header, so invalid bytes after that header
// cannot fail the lookup. Go's counterpart is FirstSessionMeta, which stops at
// the first metadata record instead of loading the whole JSONL.
func TestFirstSessionMetaIgnoresHistoryAfterHeaderLikeRust(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-2025-01-01T00-00-00-thread-meta.jsonl")
	header := string(mustJSON(t, map[string]any{
		"type": "session_meta",
		"payload": map[string]any{
			"id":           "thread-meta",
			"session_id":   "root-meta",
			"timestamp":    "2025-01-01T00:00:00Z",
			"cwd":          "/workspace",
			"originator":   "test",
			"cli_version":  "0.0.0-test",
			"history_mode": "paginated",
		},
	})) + "\n"
	contents := header + "{\"type\":\"item\",\"payload\":{broken\n" + string([]byte{0x00, 0xff, 0xfe}) + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	meta, err := FirstSessionMeta(path)
	if err != nil {
		t.Fatalf("FirstSessionMeta() error = %v", err)
	}
	if meta.ID != "thread-meta" || meta.SessionID != "root-meta" {
		t.Fatalf("meta = %#v, want the rollout header", meta)
	}
	if meta.HistoryMode != "paginated" {
		t.Fatalf("history_mode = %q, want paginated", meta.HistoryMode)
	}
}

// A rollout whose header is missing still reports the metadata-read failure, so
// the header-only read does not silently accept history-only rollouts.
func TestFirstSessionMetaRequiresHeaderLikeRust(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-2025-01-01T00-00-00-thread-history.jsonl")
	contents := string(mustJSON(t, map[string]any{
		"type":    "item",
		"payload": map[string]any{"type": "message", "role": "user"},
	})) + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if _, err := FirstSessionMeta(path); err == nil {
		t.Fatal("FirstSessionMeta() accepted a rollout without a session header")
	}
}
