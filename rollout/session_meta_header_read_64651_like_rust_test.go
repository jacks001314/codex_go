package rollout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// A compressed rollout whose tail cannot be decoded still yields its header, so
// the metadata read never depends on the rest of the history being readable.
// Load keeps reporting the decode failure, which is what the header-only read
// removes from the metadata path.
func TestFirstSessionMetaReadsHeaderFromDamagedCompressedRolloutLikeRust(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "rollout-2025-01-01T00-00-00-thread-damaged.jsonl")
	var builder strings.Builder
	builder.WriteString(string(mustJSON(t, map[string]any{
		"type": "session_meta",
		"payload": map[string]any{
			"id":          "thread-damaged",
			"session_id":  "thread-damaged",
			"timestamp":   "2025-01-01T00:00:00Z",
			"cwd":         "/workspace",
			"originator":  "test",
			"cli_version": "0.0.0-test",
		},
	})) + "\n")
	item := string(mustJSON(t, map[string]any{
		"type": "item",
		"payload": map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": strings.Repeat("history ", 200)}},
		},
	}))
	// Enough history to span several zstd blocks, so the header survives a
	// truncated tail.
	for range 4000 {
		builder.WriteString(item + "\n")
	}
	if err := os.WriteFile(plain, []byte(builder.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", plain, err)
	}
	compressed := plain + ".zst"
	writeCompressedTestRollout(t, plain, compressed)
	if err := os.Remove(plain); err != nil {
		t.Fatalf("remove %s: %v", plain, err)
	}
	info, err := os.Stat(compressed)
	if err != nil {
		t.Fatalf("Stat(%s): %v", compressed, err)
	}
	damaged := info.Size() * 2 / 3
	if err := os.Truncate(compressed, damaged); err != nil {
		t.Fatalf("truncate %s: %v", compressed, err)
	}

	if _, _, err := Load(compressed); err == nil {
		t.Fatal("Load() read a truncated rollout, so the damage does not discriminate")
	}
	meta, err := FirstSessionMeta(compressed)
	if err != nil {
		t.Fatalf("FirstSessionMeta() error = %v", err)
	}
	if meta.ID != "thread-damaged" {
		t.Fatalf("meta.ID = %q, want the rollout header", meta.ID)
	}
	if _, err := json.Marshal(meta); err != nil {
		t.Fatalf("Marshal(meta): %v", err)
	}
}
