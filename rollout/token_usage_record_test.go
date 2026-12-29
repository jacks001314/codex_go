package rollout

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCompactionCheckpointCarriesTokenUsageRecordLikeRust(t *testing.T) {
	recorder, err := NewRecorder(&CreateParams{
		CodexHome:     t.TempDir(),
		SessionID:     "session-usage",
		ThreadID:      "thread-usage",
		Source:        "cli",
		CWD:           "/workspace",
		ModelProvider: "openai",
		HistoryMode:   "legacy",
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	defer recorder.Close()
	now := time.Now().UTC()
	usage := TokenUsageRecord{
		ThreadID: "thread-usage", TurnID: "turn-1", SessionID: "session-usage",
		RootTurnID: "turn-1", ResponseID: "resp-1",
		Usage: map[string]any{"total_tokens": 12}, TurnTokenUsage: map[string]any{"total_tokens": 12},
		ThreadTokenUsage: map[string]any{"total_tokens": 12},
	}
	if err := recorder.AppendTokenUsageRecord(usage, now); err != nil {
		t.Fatalf("AppendTokenUsageRecord() error = %v", err)
	}
	window := uint64(2)
	if err := recorder.AppendCompactedWithCheckpoint("summary", nil, nil, nil, &window, "compact-response-1", &usage, nil, now.Add(time.Second)); err != nil {
		t.Fatalf("AppendCompactedWithCheckpoint() error = %v", err)
	}

	lines, _, err := Load(recorder.Path())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	latest := LatestTokenUsageRecord(lines)
	if latest == nil || latest.ResponseID != "resp-1" {
		t.Fatalf("latest token usage = %#v", latest)
	}
	var compacted *CompactedEvent
	for i := range lines {
		if lines[i].Type != "compacted" {
			continue
		}
		compacted = compactedEventFromPayload(lines[i].Payload)
	}
	if compacted == nil || compacted.CompactionResponseID == nil || *compacted.CompactionResponseID != "compact-response-1" {
		t.Fatalf("compacted response id = %#v", compacted)
	}
	if compacted.LatestTokenUsageRecord == nil || compacted.LatestTokenUsageRecord.ResponseID != "resp-1" {
		t.Fatalf("compacted latest usage = %#v", compacted.LatestTokenUsageRecord)
	}
	payload, err := json.Marshal(compacted)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(payload, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["compaction_response_id"]; !ok {
		t.Fatalf("checkpoint wire missing compaction_response_id: %s", payload)
	}
	if _, ok := wire["latest_token_usage_record"]; !ok {
		t.Fatalf("checkpoint wire missing latest_token_usage_record: %s", payload)
	}
}

// TestCompactionCheckpointCarriesMcpResourceOriginsLikeRust covers Rust
// #39192/#70172: mcp_resource_origins persists beside the compaction fields and
// is readable from the newest compacted line.
func TestCompactionCheckpointCarriesMcpResourceOriginsLikeRust(t *testing.T) {
	recorder, err := NewRecorder(&CreateParams{
		CodexHome: t.TempDir(),
		SessionID: "session-origins",
		ThreadID:  "thread-origins",
		Source:    "cli",
		CWD:       "/workspace",
	})
	if err != nil {
		t.Fatalf("NewRecorder() error = %v", err)
	}
	defer recorder.Close()
	now := time.Unix(100, 0).UTC()
	origins := json.RawMessage(`{"origins":[{"call_id":"call-1","tool":"export","connector_id":"app","link_id":"work","uri":"ui://widget"}],"turns":["turn-1"],"current_turn_id":"turn-1"}`)
	if err := recorder.AppendCompactedWithCheckpointAndOrigins("summary", nil, nil, nil, nil, "", nil, nil, origins, now); err != nil {
		t.Fatalf("AppendCompactedWithCheckpointAndOrigins() error = %v", err)
	}
	lines, _, err := Load(recorder.Path())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	got := LatestCompactionMcpResourceOrigins(lines)
	if len(got) == 0 || !strings.Contains(string(got), `"call_id":"call-1"`) || !strings.Contains(string(got), `"link_id":"work"`) {
		t.Fatalf("LatestCompactionMcpResourceOrigins() = %s", got)
	}
}

// TestLatestCompactionMcpResourceOriginsSkipsNullLikeRust pins Rust #39192:
// a compacted payload with mcp_resource_origins: null has no checkpoint and
// must not mask an earlier non-null checkpoint.
func TestLatestCompactionMcpResourceOriginsSkipsNullLikeRust(t *testing.T) {
	lines := []Line{
		{Type: "compacted", Payload: json.RawMessage(`{"message":"a","mcp_resource_origins":{"origins":[],"turns":[]}}`)},
		{Type: "compacted", Payload: json.RawMessage(`{"message":"b","mcp_resource_origins":null}`)},
	}
	got := LatestCompactionMcpResourceOrigins(lines)
	if string(got) != `{"origins":[],"turns":[]}` {
		t.Fatalf("LatestCompactionMcpResourceOrigins() = %q", got)
	}
}

// TestPersistedMcpResultRedactsAuthChallengeAndKeepsLinksLikeRust pins Rust
// #70172: mcp/www_authenticate is removed from persisted metadata, and small
// resource_link blocks survive truncation with raw link_accounts matching.
func TestPersistedMcpResultRedactsAuthChallengeAndKeepsLinksLikeRust(t *testing.T) {
	huge := strings.Repeat("x", persistedMCPResultMaxBytes)
	result := map[string]any{
		"_meta": map[string]any{"mcp/www_authenticate": `Bearer realm="x"`, "keep": "yes"},
		"content": []any{
			map[string]any{"type": "text", "text": huge},
			map[string]any{"type": "resource_link", "uri": "package://one <a&b>", "name": "one"},
		},
	}
	sanitized, changed := withoutMCPAuthChallenge(result)
	if !changed {
		t.Fatal("withoutMCPAuthChallenge() = false, want redaction")
	}
	meta := mapFromAny(mapFromAny(sanitized)["_meta"])
	if _, present := meta["mcp/www_authenticate"]; present || meta["keep"] != "yes" {
		t.Fatalf("sanitized meta = %#v", meta)
	}
	truncated, ok := truncateMCPResultValue(sanitized, persistedMCPResultMaxBytes)
	if !ok {
		t.Fatal("oversized result was not truncated")
	}
	content := contentBlocksOf(truncated)
	if len(content) != 2 || mapFromAny(content[1])["uri"] != "package://one <a&b>" {
		t.Fatalf("truncated content = %#v", content)
	}
	encoded, err := marshalJSONNoEscape(truncated)
	if err != nil || len(encoded) > persistedMCPResultMaxBytes {
		t.Fatalf("truncated len=%d err=%v", len(encoded), err)
	}
	if strings.Contains(string(encoded), "\\u003c") {
		t.Fatalf("encoded output must not HTML-escape resource URI: %s", encoded)
	}
}

// TestPersistedAmbiguousAccountRawComparisonLikeRust pins Rust #70172:
// requested link_id only trim-checks for blankness and compares verbatim with
// the resolved account; non-string values are never ambiguous.
func TestPersistedAmbiguousAccountRawComparisonLikeRust(t *testing.T) {
	cases := []struct {
		name      string
		requested any
		resolved  any
		want      bool
	}{
		{name: "same raw", requested: "work", resolved: "work"},
		{name: "padded requested is ambiguous", requested: " work ", resolved: "work", want: true},
		{name: "padded resolved is ambiguous", requested: "work", resolved: " work ", want: true},
		{name: "blank requested ignored", requested: "   ", resolved: "work"},
		{name: "missing resolved ambiguous", requested: "work", resolved: nil, want: true},
		{name: "non-string ignored", requested: 42, resolved: "work"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := map[string]any{"server": "codex_apps"}
			if tc.resolved != nil {
				item["linkId"] = tc.resolved
			}
			got := mcpCallHasAmbiguousAccount(item, map[string]any{"link_id": tc.requested})
			if got != tc.want {
				t.Fatalf("mcpCallHasAmbiguousAccount() = %v, want %v", got, tc.want)
			}
		})
	}
}
