package history

import (
	"os"
	"strings"
	"testing"
)

func TestMessageHistoryAppendMetadataAndLookup(t *testing.T) {
	config := NewMessageHistoryConfig(t.TempDir(), MessageHistoryPersistenceSaveAll, nil)
	if err := AppendMessageHistoryEntry("hello", "session-1", config); err != nil {
		t.Fatalf("AppendMessageHistoryEntry() error = %v", err)
	}
	logID, count := MessageHistoryMetadata(config)
	if logID == 0 || count != 1 {
		t.Fatalf("MessageHistoryMetadata() = %d, %d", logID, count)
	}
	entry, ok := LookupMessageHistoryEntry(logID, 0, config)
	if !ok || entry.Text != "hello" || entry.SessionID != "session-1" {
		t.Fatalf("LookupMessageHistoryEntry() = %+v, %v", entry, ok)
	}
}

func TestAppendSkipsPersistenceNone(t *testing.T) {
	config := NewMessageHistoryConfig(t.TempDir(), MessageHistoryPersistenceNone, nil)
	if err := AppendMessageHistoryEntry("hello", "session-1", config); err != nil {
		t.Fatalf("AppendMessageHistoryEntry() error = %v", err)
	}
	if _, err := os.Stat(config.HistoryPath()); !os.IsNotExist(err) {
		t.Fatalf("history file exists or unexpected err: %v", err)
	}
}

func TestAppendMessageHistoryLongEntryBeyondScannerDefaultLimit(t *testing.T) {
	// A single history entry can exceed bufio.Scanner's default 64KB token
	// limit. Trimming and lookup must keep working.
	maxBytes := 100
	config := NewMessageHistoryConfig(t.TempDir(), MessageHistoryPersistenceSaveAll, &maxBytes)
	longText := strings.Repeat("x", 256*1024)
	if err := AppendMessageHistoryEntry(longText, "session-1", config); err != nil {
		t.Fatalf("AppendMessageHistoryEntry() error = %v", err)
	}
	logID, count := MessageHistoryMetadata(config)
	if count != 1 {
		t.Fatalf("MessageHistoryMetadata() count = %d, want 1", count)
	}
	entry, ok := LookupMessageHistoryEntry(logID, 0, config)
	if !ok || entry.Text != longText {
		t.Fatalf("LookupMessageHistoryEntry() ok=%v textLen=%d, want %d", ok, len(entry.Text), len(longText))
	}
}

func TestTrimTargetBytes(t *testing.T) {
	if got := MessageHistoryTrimTargetBytes(100, 20); got != 80 {
		t.Fatalf("MessageHistoryTrimTargetBytes() = %d", got)
	}
	if got := MessageHistoryTrimTargetBytes(100, 120); got != 120 {
		t.Fatalf("MessageHistoryTrimTargetBytes(newest) = %d", got)
	}
}

func TestLookupMessageHistoryEntriesReadsOffsetsInOneBatch(t *testing.T) {
	config := NewMessageHistoryConfig(t.TempDir(), MessageHistoryPersistenceSaveAll, nil)
	for _, text := range []string{"zero", "one", "two", "three"} {
		if err := AppendMessageHistoryEntry(text, "session", config); err != nil {
			t.Fatal(err)
		}
	}
	logID, _ := MessageHistoryMetadata(config)
	entries := LookupMessageHistoryEntries(logID, []int{3, 1, 3, -1, 99}, config)
	if len(entries) != 2 || entries[1].Text != "one" || entries[3].Text != "three" {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestMessageHistoryMetadataMissingAndSplitBufferLikeRust(t *testing.T) {
	config := NewMessageHistoryConfig(t.TempDir(), MessageHistoryPersistenceSaveAll, nil)
	if logID, count := MessageHistoryMetadata(config); logID != 0 || count != 0 {
		t.Fatalf("missing metadata = %d, %d, want 0, 0", logID, count)
	}
	contents := make([]byte, 3*64*1024+1)
	for i := range contents {
		contents[i] = 'x'
	}
	for _, offset := range []int{0, 64*1024 - 1, 64 * 1024, 2 * 64 * 1024, len(contents) - 1} {
		contents[offset] = '\n'
	}
	if err := os.WriteFile(config.HistoryPath(), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, count := MessageHistoryMetadata(config); count != 5 {
		t.Fatalf("split-buffer metadata count = %d, want 5", count)
	}
}
