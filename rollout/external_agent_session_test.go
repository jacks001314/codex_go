package rollout

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

func TestExternalAgentSessionRecordPreservesSourceTimestamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	body := `{"type":"user","cwd":"/repo","timestamp_ms":1704164645000,"message":{"content":"<user_query>hello</user_query>"}}
{"type":"user","cwd":"/repo","timestamp":"2023-01-01T00:00:00Z","isMeta":true,"message":{"content":"hidden"}}
{"type":"assistant","cwd":"/repo","timestamp":"2024-03-01T04:05:06Z","message":{"content":[{"type":"text","text":"world"}]}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := ExternalAgentSessionRecord(path, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if record.CreatedAt.Format(time.RFC3339) != "2024-01-02T03:04:05Z" ||
		record.UpdatedAt.Format(time.RFC3339) != "2024-03-01T04:05:06Z" ||
		!record.RecencyAt.Equal(record.UpdatedAt) {
		t.Fatalf("timestamps = %v %v %v", record.CreatedAt, record.UpdatedAt, record.RecencyAt)
	}
	if len(record.Items) != 2 || record.Items[0].Text != "hello" || record.Items[1].Text != "world" {
		t.Fatalf("items = %#v", record.Items)
	}
}

func TestExternalAgentSessionRecordPairsCompactionSummariesLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	boundary := `{"type":"system","subtype":"compact_boundary"}`
	contents := []string{
		`{"type":"user","isCompactSummary":true,"message":{"content":"unpaired"}}`,
		boundary,
		`{"type":"user","message":{"content":"ordinary request"}}`,
		boundary,
		`{"type":"user","isCompactSummary":true,"message":{"content":"  "}}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"unpaired again"}}`,
		`{"type":"system","subtype":"compact_boundary","isSidechain":true}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"wrong branch"}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"boundary"}`,
		`{"type":"user","parentUuid":"other","isCompactSummary":true,"message":{"content":"unrelated"}}`,
		`{"type":"system","subtype":"compact_boundary","compactMetadata":{"preservedSegment":{}}}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"partial"}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"next"}`,
		`{"type":"user","parentUuid":"next","isCompactSummary":true,"message":{"content":[{"type":"text","text":"summary"}]}}`,
		`not json`,
		boundary,
		`{"type":"user","isCompactSummary":true,"message":{"content":"latest summary"}}`,
		boundary,
	}
	if err := os.WriteFile(path, []byte(strings.Join(contents, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := ExternalAgentSessionRecord(path, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var visible []session.Item
	for _, item := range record.Items {
		if hidden, _ := item.Metadata["hiddenFromThread"].(bool); !hidden {
			visible = append(visible, item)
		}
	}
	var got []string
	for _, item := range visible {
		if item.Role == "user" || item.Role == "assistant" {
			got = append(got, item.Text)
		}
	}
	want := []string{"unpaired", "ordinary request", "unpaired again", "wrong branch", "unrelated", "partial", "summary", "latest summary"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("visible summary texts = %#v, want %#v", got, want)
	}
	summaries := 0
	for _, item := range record.Items {
		if session.ImportedCompactionMarker(&item) {
			summaries++
			if item.Metadata["hiddenFromThread"] != true || item.Metadata["responseOnly"] != true {
				t.Fatalf("summary model metadata = %#v", item.Metadata)
			}
			if item.Metadata["externalImportWindowNumber"] != uint64(summaries) {
				t.Fatalf("summary window = %#v, want %d", item.Metadata["externalImportWindowNumber"], summaries)
			}
		}
	}
	if summaries != 2 {
		t.Fatalf("summary model count = %d, want 2", summaries)
	}
}

func TestExternalAgentExtractMessageTextMatchesRustRecordsCommon(t *testing.T) {
	// tool_use with a descriptive input; Rust falls back to input: only when
	// none of description/command/file_path/file were present (even empty).
	text, only, ok := externalAgentExtractMessageText([]any{
		map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{
			"description": "Check repo status", "command": "git status --short",
		}},
	})
	if !ok || only {
		t.Fatalf("tool_use extraction = %q only=%v ok=%v", text, only, ok)
	}
	want := "[external_agent_tool_call: Bash]\ndescription: Check repo status\ncommand: git status --short\n[/external_agent_tool_call]"
	if text != want {
		t.Fatalf("tool_use note = %q, want %q", text, want)
	}
	// Missing name stays literal "unknown"; null input is serialized because
	// Rust only skips the non-object branch when the key is absent.
	text, _, ok = externalAgentExtractMessageText([]any{
		map[string]any{"type": "tool_use", "input": nil},
	})
	if !ok {
		t.Fatal("tool_use with null input should still produce a note")
	}
	if !strings.Contains(text, "[external_agent_tool_call: unknown]") || !strings.Contains(text, "input: null") {
		t.Fatalf("tool_use null input note = %q", text)
	}
	// A file block suppresses the input fallback even when the file value is
	// an empty string, matching Rust's Option<String> presence check.
	text, _, _ = externalAgentExtractMessageText([]any{
		map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file": ""}},
	})
	if !strings.Contains(text, "file: \n") || strings.Contains(text, "input:") {
		t.Fatalf("tool_use empty file note = %q", text)
	}
	// only_tool_result is computed after non-object blocks are filtered out.
	text, only, ok = externalAgentExtractMessageText([]any{
		"not-an-object",
		map[string]any{"type": "tool_result", "content": "done"},
	})
	if !ok || !only || !strings.Contains(text, "external_agent_tool_result") {
		t.Fatalf("tool_result only extraction = %q only=%v ok=%v", text, only, ok)
	}
	// Truncation counts Unicode scalar values, not UTF-8 bytes.
	long := strings.Repeat("界", 2100)
	note, _, _ := externalAgentExtractMessageText([]any{
		map[string]any{"type": "tool_use", "name": "X", "input": map[string]any{"value": long}},
	})
	inputLine := note[strings.Index(note, "input: ")+len("input: "):]
	inputLine = inputLine[:strings.Index(inputLine, "\n[/external_agent_tool_call]")]
	if got, wantLen := inputLine, 2000; len([]rune(got)) != wantLen || !strings.HasSuffix(got, "...") {
		t.Fatalf("truncated note rune count = %d (want %d), suffix ok=%v", len([]rune(got)), wantLen, strings.HasSuffix(got, "..."))
	}
}
