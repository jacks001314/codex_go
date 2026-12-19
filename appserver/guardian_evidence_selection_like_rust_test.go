package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/agentboard"
	"codex_go/session"
	"codex_go/state"
)

// TestGuardianEvidenceSelectionRoutesUserIntentLikeRust mirrors Rust #69232
// (guardian-v3 evidence.rs): topic channels route only user messages, verified
// answers and manual approvals from root history. Assistant messages, tool
// calls, tool results, generated context, compaction output and delivered
// assistant records are excluded, while the capture's end still covers them.
func TestGuardianEvidenceSelectionRoutesUserIntentLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	root := session.ThreadID("guardian-selection-root")

	user := guardianOriginalItem("user-1", "user", "please write the report", now)
	session.MergeItemHarnessMetadata(&user, map[string]any{"user_input_order": 1})
	assistant := guardianOriginalItem("assistant-1", "assistant", "I will inspect the directory", now)
	call := session.Item{
		ID: "call-1", Type: "function_call", CallID: "call-1", Name: "shell",
		Text: `{"cmd":"pwd"}`, CreatedAt: now,
		Raw: json.RawMessage(`{"type":"function_call","call_id":"call-1","name":"shell","arguments":"{\"cmd\":\"pwd\"}"}`),
	}
	result := session.Item{
		ID: "call-1-out", Type: "function_call_output", CallID: "call-1",
		Text: "/workspace-tool-output-marker", CreatedAt: now,
		Raw: json.RawMessage(`{"type":"function_call_output","call_id":"call-1","output":"/workspace-tool-output-marker"}`),
	}
	approvalText := "The user has manually approved a specific action that was previously Rejected.\nApproved action:\n{\"action\":{\"command\":\"write /workspace/report.txt\"}}"
	approval := guardianApprovedActionSessionItem(state.Event{ID: "review-1", TurnID: "turn-1"}, approvalText, now)
	ordinaryDeveloper := guardianOriginalItem("developer-1", "developer", approvalText, now)
	generated := session.Item{
		ID: "generated-1", Type: "message", Role: "user", CreatedAt: now,
		Raw: json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"<external_environment>Generated context</external_environment>"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["additional_content.environment"]}}`),
	}
	summary := guardianOriginalItem("summary-1", "assistant", "Compacted summary", now)
	session.MergeItemHarnessMetadata(&summary, map[string]any{"compaction_output": true})
	delivered := guardianOriginalItem("delivered-1", "assistant", "I will write the draft only.", now)
	session.MergeItemHarnessMetadata(&delivered, map[string]any{"delivered_assistant_message": "I will write the draft only."})

	items := []session.Item{user, assistant, call, result, approval, ordinaryDeveloper, generated, summary, delivered}
	if err := store.Create(&session.Record{
		ID: root, SessionID: string(root), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5"},
		Items:    items,
	}); err != nil {
		t.Fatal(err)
	}

	reader := GuardianStoreEvidenceReader(store)
	start := agentboard.GuardianHistoryPosition{ThreadID: string(root)}
	snapshot, err := reader(context.Background(), start, nil)
	if err != nil {
		t.Fatalf("reader error = %v", err)
	}
	if snapshot.End.EndOrdinalExclusive != uint64(len(items)) {
		t.Fatalf("capture end = %d, want the durable end %d", snapshot.End.EndOrdinalExclusive, len(items))
	}
	if len(snapshot.Sources) != 2 {
		t.Fatalf("sources = %d, want the user message and the manual approval", len(snapshot.Sources))
	}
	if snapshot.Sources[0].ID.Ordinal != 1 || snapshot.Sources[1].ID.Ordinal != 5 {
		t.Fatalf("source ordinals = %d, %d, want 1 and 5", snapshot.Sources[0].ID.Ordinal, snapshot.Sources[1].ID.Ordinal)
	}
	encoded, err := snapshot.EncodedSources()
	if err != nil {
		t.Fatalf("EncodedSources() error = %v", err)
	}
	if !strings.Contains(encoded[0], "please write the report") {
		t.Fatalf("first source = %s, want the user message", encoded[0])
	}
	if !strings.Contains(encoded[1], "write /workspace/report.txt") {
		t.Fatalf("second source = %s, want the manual approval", encoded[1])
	}
	for _, excluded := range []string{
		"I will inspect the directory", "function_call", "/workspace-tool-output-marker",
		"Generated context", "Compacted summary", "I will write the draft only.",
	} {
		joined := strings.Join(encoded, "\n")
		if strings.Contains(joined, excluded) {
			t.Fatalf("excluded evidence %q reached the capture: %s", excluded, joined)
		}
	}
}

// TestGuardianEvidenceSelectionRejectsAmbiguousUserRecordLikeRust covers the
// capture error when a user-role record has neither host acceptance nor
// generated-context provenance, and an inherited record that must stop intake.
func TestGuardianEvidenceSelectionRejectsAmbiguousUserRecordLikeRust(t *testing.T) {
	cases := []struct {
		name    string
		item    func(string, time.Time) session.Item
		wantErr string
	}{
		{
			name: "missing acceptance provenance",
			item: func(id string, now time.Time) session.Item {
				return guardianOriginalItem(id, "user", "Do not publish.", now)
			},
			wantErr: "user evidence has no host acceptance or context provenance",
		},
		{
			name: "inherited record",
			item: func(id string, now time.Time) session.Item {
				item := guardianOriginalItem(id, "user", "Inherited request.", now)
				session.MergeItemHarnessMetadata(&item, map[string]any{
					"user_input_order":       2,
					"inherited_user_message": true,
				})
				return item
			},
			wantErr: "inherited evidence is unsupported",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			store := session.NewStore(t.TempDir())
			now := time.Now().UTC()
			root := session.ThreadID("guardian-ambiguous-root")
			if err := store.Create(&session.Record{
				ID: root, SessionID: string(root), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
				Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5"},
				Items:    []session.Item{testCase.item("ambiguous-1", now)},
			}); err != nil {
				t.Fatal(err)
			}
			reader := GuardianStoreEvidenceReader(store)
			_, err := reader(context.Background(), agentboard.GuardianHistoryPosition{ThreadID: string(root)}, nil)
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("reader error = %v, want %q", err, testCase.wantErr)
			}
		})
	}
}

// TestGuardianEvidenceSelectionStripsUserImagesLikeRust keeps captions around
// user images and drops an image-only message.
func TestGuardianEvidenceSelectionStripsUserImagesLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	root := session.ThreadID("guardian-images-root")

	captioned := session.Item{
		ID: "user-captioned", Type: "message", Role: "user", CreatedAt: now,
		Content: []session.ContentPart{
			{Type: "input_text", Text: "look at this screenshot"},
			{Type: "input_text", Text: "<image>"},
			{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
			{Type: "input_text", Text: "</image>"},
			{Type: "input_text", Text: "what is wrong here?"},
		},
		Raw: json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"look at this screenshot"},{"type":"input_text","text":"<image>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"what is wrong here?"}]}`),
	}
	session.MergeItemHarnessMetadata(&captioned, map[string]any{"user_input_order": 1})
	imageOnly := session.Item{
		ID: "user-image-only", Type: "message", Role: "user", CreatedAt: now,
		Content: []session.ContentPart{{Type: "input_image", ImageURL: "data:image/png;base64,BBBB"}},
		Raw:     json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,BBBB"}]}`),
	}
	session.MergeItemHarnessMetadata(&imageOnly, map[string]any{"user_input_order": 2})

	if err := store.Create(&session.Record{
		ID: root, SessionID: string(root), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5"},
		Items:    []session.Item{captioned, imageOnly},
	}); err != nil {
		t.Fatal(err)
	}

	reader := GuardianStoreEvidenceReader(store)
	snapshot, err := reader(context.Background(), agentboard.GuardianHistoryPosition{ThreadID: string(root)}, nil)
	if err != nil {
		t.Fatalf("reader error = %v", err)
	}
	if snapshot.End.EndOrdinalExclusive != 2 {
		t.Fatalf("capture end = %d, want the durable end 2", snapshot.End.EndOrdinalExclusive)
	}
	if len(snapshot.Sources) != 1 || snapshot.Sources[0].ID.Ordinal != 1 {
		t.Fatalf("sources = %#v, want only the captioned user message", snapshot.Sources)
	}
	original := string(snapshot.Sources[0].Original)
	if strings.Contains(original, "input_image") || strings.Contains(original, "<image") {
		t.Fatalf("image content survived: %s", original)
	}
	if !strings.Contains(original, "look at this screenshot") || !strings.Contains(original, "what is wrong here?") {
		t.Fatalf("caption text was lost: %s", original)
	}
}
