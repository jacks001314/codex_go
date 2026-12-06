package agentboard

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/utils"
)

// TestGuardianFitRecordRanksTextsBySerializedSizeLikeRust covers Rust #65352:
// a quote-heavy part shorter than the build log still consumes more serialized
// bytes, so it is the part that gets trimmed.
func TestGuardianFitRecordRanksTextsBySerializedSizeLikeRust(t *testing.T) {
	buildLog := strings.Repeat("a", 300)
	quoteHeavy := strings.Repeat(`"`, 200)
	record := json.RawMessage(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[` +
		`{"type":"output_text","text":"` + buildLog + `"},` +
		`{"type":"output_text","text":` + mustMarshalString(t, quoteHeavy) + `}]}}`)

	fit, err := guardianFitRecord(record, guardianSerializedJSONBytes(mustDecodeJSON(t, record))-10)
	if err != nil {
		t.Fatalf("guardianFitRecord() error = %v", err)
	}
	payload := fit.(map[string]any)["payload"].(map[string]any)
	parts := payload["content"].([]any)
	first := parts[0].(map[string]any)["text"].(string)
	second := parts[1].(map[string]any)["text"].(string)
	if first != buildLog {
		t.Fatalf("build log was trimmed: %q", first)
	}
	if !strings.Contains(second, guardianEvidenceTruncationMarker) {
		t.Fatalf("quote-heavy part was not trimmed: %q", second)
	}
	if got, want := guardianSerializedJSONBytes(fit), guardianSerializedJSONBytes(mustDecodeJSON(t, record))-10; got > want {
		t.Fatalf("fitted record = %d bytes, want at most %d", got, want)
	}
}

// TestGuardianEvidenceBatchDeliversOversizedOriginalAsTruncatedEvidence covers
// Rust #65351: a post larger than the batch budget is still delivered, with the
// truncation flag and the post id so the reviewer can retrieve it.
func TestGuardianEvidenceBatchDeliversOversizedOriginalAsTruncatedEvidence(t *testing.T) {
	original := json.RawMessage(`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"` +
		strings.Repeat("x", 400) + `"}}`)
	text, err := EncodeGuardianRoutedOriginal(GuardianEvidenceID{Ordinal: 7}, original)
	if err != nil {
		t.Fatalf("EncodeGuardianRoutedOriginal() error = %v", err)
	}
	item, count, err := guardianEvidenceBatch(
		[]guardianPendingEvidence{{Ordinal: 7, MessageID: "message-1", Text: text}},
		utils.BytesPolicy(300),
	)
	if err != nil {
		t.Fatalf("guardianEvidenceBatch() error = %v", err)
	}
	if count != 1 || item.Name != GuardianEvidenceContextName || item.Namespace != GuardianEvidenceNamespace {
		t.Fatalf("item = %+v count = %d", item, count)
	}
	for _, want := range []string{`"truncated":true`, `"message_id":"message-1"`, guardianEvidenceTruncationMarker} {
		if !strings.Contains(item.Text, want) {
			t.Fatalf("evidence missing %q:\n%s", want, item.Text)
		}
	}
	if len(item.Text) > 300 {
		t.Fatalf("evidence = %d bytes, want at most 300", len(item.Text))
	}
}

// A post that is not the one it was queued for is still refused instead of
// being delivered truncated.
func TestGuardianEvidenceBatchRefusesMismatchedOrdinalLikeRust(t *testing.T) {
	original := json.RawMessage(`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"` +
		strings.Repeat("x", 400) + `"}}`)
	text, err := EncodeGuardianRoutedOriginal(GuardianEvidenceID{Ordinal: 7}, original)
	if err != nil {
		t.Fatalf("EncodeGuardianRoutedOriginal() error = %v", err)
	}
	if _, _, err := guardianEvidenceBatch(
		[]guardianPendingEvidence{{Ordinal: 8, MessageID: "message-1", Text: text}},
		utils.BytesPolicy(300),
	); err == nil {
		t.Fatal("a post with a different source ordinal must be refused")
	}
}

func mustMarshalString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return string(encoded)
}

func mustDecodeJSON(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	return value
}
