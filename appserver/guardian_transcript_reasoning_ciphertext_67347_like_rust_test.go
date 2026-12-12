package appserver

// Gate for Rust #67347: Guardian history keeps a reasoning item's reviewable
// fields but never the parent's encrypted reasoning payload. The projection runs
// when evidence is recorded, so the retained copy, the stored checkpoint and a
// restored legacy checkpoint all agree, and a large ciphertext no longer spends
// the per-kind byte budget.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/session"
	"codex_go/state"
)

const guardianReasoningTestCiphertext = "gAAAAABm-parent-reasoning-ciphertext"

func guardianReasoningTestItem(id, plaintext, ciphertext string) session.Item {
	data := map[string]any{
		"summary": []any{map[string]any{"type": "summary_text", "text": plaintext}},
	}
	if ciphertext != "" {
		data["encrypted_content"] = ciphertext
	}
	return session.Item{
		ID:        id,
		Type:      "reasoning",
		Role:      "assistant",
		Text:      plaintext,
		CreatedAt: fixedTime(),
		Data:      data,
	}
}

// TestGuardianReviewHistoryStripsReasoningCiphertextLikeRust covers the live
// record path: the retained copy keeps summary text but drops ciphertext from
// both the structured payload and the raw response item.
func TestGuardianReviewHistoryStripsReasoningCiphertextLikeRust(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"type":              "reasoning",
		"id":                "reasoning-raw",
		"encrypted_content": guardianReasoningTestCiphertext,
		"summary":           []any{map[string]any{"type": "summary_text", "text": "checking the diff"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := guardianReasoningTestItem("reasoning-1", "checking the diff", guardianReasoningTestCiphertext)
	item.Raw = raw
	item.Metadata = map[string]any{"turnId": "turn-1"}

	history := newGuardianReviewHistoryState([]session.Item{item})
	if len(history.items) != 1 {
		t.Fatalf("retained items = %#v, want the reasoning entry kept", history.items)
	}
	retained := history.items[0]
	if retained.Text != "checking the diff" {
		t.Fatalf("plaintext = %q, want the reasoning summary", retained.Text)
	}
	if retained.ID != "reasoning-1" {
		t.Fatalf("identity = %q, want the original id", retained.ID)
	}
	if retained.Metadata["turnId"] != "turn-1" {
		t.Fatalf("metadata = %#v, want provenance preserved", retained.Metadata)
	}
	if _, ok := retained.Data["summary"]; !ok {
		t.Fatalf("summary dropped from the retained payload: %#v", retained.Data)
	}
	if _, ok := retained.Data["encrypted_content"]; ok {
		t.Fatalf("retained payload kept the ciphertext: %#v", retained.Data)
	}
	if strings.Contains(string(retained.Raw), guardianReasoningTestCiphertext) {
		t.Fatalf("retained raw item kept the ciphertext: %s", retained.Raw)
	}
	if !strings.Contains(string(retained.Raw), "checking the diff") {
		t.Fatalf("retained raw item lost its summary: %s", retained.Raw)
	}
}

// TestGuardianReviewHistoryCheckpointOmitsReasoningCiphertextLikeRust covers the
// stored wire shape: a resumed reviewer reads the same projected evidence.
func TestGuardianReviewHistoryCheckpointOmitsReasoningCiphertextLikeRust(t *testing.T) {
	router := &RuntimeRouter{guardianReviewHistory: map[string]*guardianReviewHistoryState{
		guardianProfileTestThreadID: newGuardianReviewHistoryState([]session.Item{
			guardianReasoningTestItem("reasoning-1", "checking the diff", guardianReasoningTestCiphertext),
		}),
	}}
	wire := router.guardianReviewHistoryCheckpointWire(guardianProfileTestThreadID, time.Unix(1700000000, 0))
	if len(wire) == 0 {
		t.Fatal("checkpoint wire is empty")
	}
	if strings.Contains(string(wire), guardianReasoningTestCiphertext) {
		t.Fatalf("checkpoint leaked the parent reasoning ciphertext: %s", wire)
	}
	if !strings.Contains(string(wire), "checking the diff") {
		t.Fatalf("checkpoint dropped the reviewable summary: %s", wire)
	}
}

// TestGuardianReviewHistoryProjectsRestoredReasoningLikeRust covers a legacy
// checkpoint that still stores ciphertext: restoring it must project the entry,
// which is what Rust's reset() does by recording every restored item.
func TestGuardianReviewHistoryProjectsRestoredReasoningLikeRust(t *testing.T) {
	restored := newGuardianReviewHistoryState(nil)
	restored.append([]session.Item{
		guardianReasoningTestItem("reasoning-1", "checking the diff", guardianReasoningTestCiphertext),
	})
	if len(restored.items) != 1 {
		t.Fatalf("restored items = %#v, want the reasoning entry kept", restored.items)
	}
	if _, ok := restored.items[0].Data["encrypted_content"]; ok {
		t.Fatalf("restored entry kept the ciphertext: %#v", restored.items[0].Data)
	}
}

// TestGuardianReviewHistoryDoesNotChargeReasoningCiphertextLikeRust covers the
// budget: ciphertext is dropped before measurement, so a reasoning item carrying
// a multi-megabyte payload is retained instead of being discarded as oversized,
// and it stops counting against the per-kind limit.
func TestGuardianReviewHistoryDoesNotChargeReasoningCiphertextLikeRust(t *testing.T) {
	ciphertext := strings.Repeat("a", 3*maxGuardianReviewBytesPerKind)
	item := guardianReasoningTestItem("reasoning-1", "checking the diff", ciphertext)
	if charged := guardianReviewItemBytes(item); charged <= maxGuardianReviewBytesPerKind {
		t.Fatalf("raw item measured %d bytes, want the ciphertext charged before projection", charged)
	}

	history := newGuardianReviewHistoryState([]session.Item{item})
	if len(history.items) != 1 {
		t.Fatalf("retained items = %#v, want the projected reasoning entry kept", history.items)
	}
	if charged := guardianReviewItemBytes(history.items[0]); charged > 4096 {
		t.Fatalf("retained reasoning measured %d bytes, want the projected envelope", charged)
	}
}

// TestGuardianReviewHistoryKeepsNonReasoningCiphertextLikeRust pins the projection
// to reasoning items: Rust only clears ResponseItem::Reasoning, so native tool
// call evidence keeps the ciphertext the backend must decrypt.
func TestGuardianReviewHistoryKeepsNonReasoningCiphertextLikeRust(t *testing.T) {
	history := newGuardianReviewHistoryState([]session.Item{{
		ID:        "call-1",
		Type:      "function_call",
		Role:      "assistant",
		CallID:    "call-1",
		Name:      "send_message",
		Text:      "opaque-call-replay",
		CreatedAt: fixedTime(),
		Data:      map[string]any{"encrypted_content": "opaque-call-replay"},
	}})
	if len(history.items) != 1 {
		t.Fatalf("retained items = %#v, want the tool call kept", history.items)
	}
	if history.items[0].Data["encrypted_content"] != "opaque-call-replay" {
		t.Fatalf("tool call ciphertext = %#v, want it retained", history.items[0].Data)
	}
}

// TestGuardianTranscriptOmitsParentReasoningCiphertextLikeRust covers the render
// path: the reviewer transcript never carries the parent's ciphertext.
func TestGuardianTranscriptOmitsParentReasoningCiphertextLikeRust(t *testing.T) {
	now := fixedTime()
	router := guardianProfileTestRouter(t, []session.Item{
		guardianReasoningTestItem("reasoning-1", "checking the diff", guardianReasoningTestCiphertext),
	})
	_ = now

	profile := state.SynchronousContextProfile()
	profile.Transcript.Options.IncludeReasoning = true
	selection := router.guardianReviewTranscriptSelectionWithProfile(guardianProfileTestThreadID, profile)
	if len(selection.Entries) != 1 {
		t.Fatalf("transcript entries = %#v, want the plaintext reasoning entry", selection.Entries)
	}
	if selection.Entries[0].Text != "checking the diff" {
		t.Fatalf("reasoning entry = %#v, want its plaintext", selection.Entries[0])
	}
	for _, entry := range selection.Entries {
		if strings.Contains(entry.Text, guardianReasoningTestCiphertext) ||
			strings.Contains(string(entry.Native), guardianReasoningTestCiphertext) {
			t.Fatalf("transcript leaked the parent reasoning ciphertext: %#v", entry)
		}
	}
}
