package rollout

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPaginatedMCPArgumentsBoundLikeRust covers Rust #66519: arguments whose
// encoded size exceeds 256 KiB persist as JSON null, and a dropped request whose
// `link_id` differs from the resolved account also drops the Codex Apps widget
// origin so replay cannot restore it under the wrong account.
func TestPaginatedMCPArgumentsBoundLikeRust(t *testing.T) {
	persist := func(item map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(applyPersistedItemTruncation(raw), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out
	}
	base := func(query string) map[string]any {
		return map[string]any{
			"type":              "McpToolCall",
			"id":                "call",
			"server":            "codex_apps",
			"tool":              "show",
			"status":            "completed",
			"mcpAppResourceUri": "ui://widget",
			"mcpAppUi":          map[string]any{"resourceUri": "ui://widget"},
			"linkId":            "requested",
			"arguments":         map[string]any{"link_id": "requested", "q": query},
			"result":            map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}},
		}
	}

	small := base(strings.Repeat("x", 1024))
	if got := persist(small); mapFromAny(got["arguments"]) == nil {
		t.Fatalf("arguments = %#v, want the small payload preserved", got["arguments"])
	}

	// The boundary is the encoded argument size: exactly 256 KiB survives.
	arguments := map[string]any{"link_id": "requested", "q": ""}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatalf("marshal arguments: %v", err)
	}
	exact := base(strings.Repeat("x", persistedMCPArgumentsMaxBytes-len(encoded)))
	if got := persist(exact); mapFromAny(got["arguments"]) == nil {
		t.Fatalf("arguments = %#v, want the boundary payload preserved", got["arguments"])
	}

	over := base(strings.Repeat("x", persistedMCPArgumentsMaxBytes-len(encoded)+1))
	got := persist(over)
	if arguments, present := got["arguments"]; !present || arguments != nil {
		t.Fatalf("arguments = %#v, want JSON null", got["arguments"])
	}
	if got["mcpAppResourceUri"] != "ui://widget" || mapFromAny(got["mcpAppUi"]) == nil {
		t.Fatalf("widget origin = %#v, want it preserved when the account matches", got)
	}

	ambiguous := base(strings.Repeat("x", persistedMCPArgumentsMaxBytes-len(encoded)+1))
	ambiguous["linkId"] = "other"
	got = persist(ambiguous)
	for _, key := range []string{"mcpAppResourceUri", "mcpAppUi"} {
		if value, present := got[key]; present && value != nil {
			t.Fatalf("%s = %#v, want the widget origin dropped", key, value)
		}
	}
	// Rust #70172: an ambiguous call retains its requested link_id selector so
	// replay can still detect the mismatch.
	if selector := mapFromAny(got["arguments"]); selector == nil || selector["link_id"] != "requested" || len(selector) != 1 {
		t.Fatalf("ambiguous arguments = %#v, want link_id selector", got["arguments"])
	}

	otherServer := base(strings.Repeat("x", persistedMCPArgumentsMaxBytes-len(encoded)+1))
	otherServer["server"] = "test"
	otherServer["linkId"] = "other"
	got = persist(otherServer)
	if got["mcpAppResourceUri"] != "ui://widget" {
		t.Fatalf("non codex_apps widget origin = %#v, want it untouched", got["mcpAppResourceUri"])
	}
}

// TestPaginatedMCPErrorBoundedWithoutResultLikeRust covers Rust #66519: a failed
// call without a result keeps its error, but the message is truncated in the
// middle with the persistence marker even for multibyte content.
func TestPaginatedMCPErrorBoundedWithoutResultLikeRust(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"type":      "McpToolCall",
		"id":        "call",
		"server":    "test",
		"tool":      "update",
		"status":    "failed",
		"arguments": map[string]any{},
		"error":     map[string]any{"message": "head" + strings.Repeat("🌊", 20000) + "tail"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var item map[string]any
	if err := json.Unmarshal(applyPersistedItemTruncation(raw), &item); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	message := anyString(mapFromAny(item["error"]), "message")
	if len(message) > persistedMCPErrorMaxBytes {
		t.Fatalf("error message len = %d, want <= %d", len(message), persistedMCPErrorMaxBytes)
	}
	if !strings.HasPrefix(message, "head") || !strings.HasSuffix(message, "tail") {
		t.Fatalf("error message lost its ends: %q", message)
	}
	if !strings.Contains(message, "MCP error truncated for persistence") {
		t.Fatalf("error message missing the persistence marker: %q", message)
	}

	// A bounded error and a bounded result stay independent.
	both := map[string]any{
		"type":      "McpToolCall",
		"id":        "call",
		"server":    "test",
		"tool":      "update",
		"status":    "failed",
		"arguments": map[string]any{"rows": []any{strings.Repeat("x", 256*1024)}},
		"result":    map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("y", 128*1024)}}},
		"error":     map[string]any{"message": strings.Repeat("z", 64*1024+1)},
	}
	encoded, err := json.Marshal(both)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(applyPersistedItemTruncation(encoded), &item); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if item["arguments"] != nil {
		t.Fatalf("arguments = %#v, want JSON null", item["arguments"])
	}
	result := mapFromAny(item["result"])
	if result == nil {
		t.Fatal("result missing after truncation")
	}
	if encoded, err := json.Marshal(result); err != nil || len(encoded) > persistedMCPResultMaxBytes {
		t.Fatalf("serialized result len = %d (err %v), want <= %d", len(encoded), err, persistedMCPResultMaxBytes)
	}
	if message := anyString(mapFromAny(item["error"]), "message"); len(message) > persistedMCPErrorMaxBytes {
		t.Fatalf("error message len = %d, want independently bounded", len(message))
	}
}

// TestPaginatedMCPAmbiguousSelectorOversizeClearsConnectorLikeRust covers Rust
// #70172: when the link_id selector itself exceeds the persisted bound, the
// connector is cleared so replay cannot restore the widget under the wrong
// account.
func TestPaginatedMCPAmbiguousSelectorOversizeClearsConnectorLikeRust(t *testing.T) {
	hugeLink := strings.Repeat("l", persistedMCPArgumentsMaxBytes+10)
	item := map[string]any{
		"type":              "McpToolCall",
		"id":                "call",
		"server":            "codex_apps",
		"tool":              "show",
		"status":            "completed",
		"mcpAppResourceUri": "ui://widget",
		"connectorId":       "app",
		"linkId":            "other",
		"arguments":         map[string]any{"link_id": hugeLink, "q": strings.Repeat("x", persistedMCPArgumentsMaxBytes)},
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(applyPersistedItemTruncation(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["arguments"] != nil {
		t.Fatalf("arguments = %#v, want null when selector is oversized", got["arguments"])
	}
	if connector, present := got["connectorId"]; present && connector != nil {
		t.Fatalf("connectorId = %#v, want cleared", connector)
	}
	if value, present := got["mcpAppResourceUri"]; present && value != nil {
		t.Fatalf("mcpAppResourceUri = %#v, want widget origin dropped", value)
	}
}

// TestPaginatedMCPAmbiguousNonStringLinkSelectorLikeRust covers Rust #70172's
// selector projection for a non-string link_id: the JSON value is preserved
// when it fits instead of being normalized away.
func TestPaginatedMCPAmbiguousNonStringLinkSelectorLikeRust(t *testing.T) {
	item := map[string]any{
		"type":              "McpToolCall",
		"id":                "call",
		"server":            "codex_apps",
		"tool":              "show",
		"status":            "completed",
		"mcpAppResourceUri": "ui://widget",
		"linkId":            "other",
		"arguments":         map[string]any{"link_id": 42, "q": strings.Repeat("x", persistedMCPArgumentsMaxBytes)},
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(applyPersistedItemTruncation(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["arguments"] != nil {
		t.Fatalf("arguments = %#v, want null for non-string selector", got["arguments"])
	}
}
