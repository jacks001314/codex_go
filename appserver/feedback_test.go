package appserver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

func TestFeedbackUploadParamsValidateRequiresClassification(t *testing.T) {
	if err := (&FeedbackUploadParams{Classification: "bug"}).Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if err := (&FeedbackUploadParams{}).Validate(); !errors.Is(err, ErrInvalidFeedbackRequest) {
		t.Fatalf("Validate(empty classification) error = %v, want ErrInvalidFeedbackRequest", err)
	}
	if err := (*FeedbackUploadParams)(nil).Validate(); !errors.Is(err, ErrInvalidFeedbackRequest) {
		t.Fatalf("Validate(nil) error = %v, want ErrInvalidFeedbackRequest", err)
	}
}

func TestFeedbackMetadataSelectsTurnContextAndHashesPromptLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	contents := strings.Join([]string{
		`{"timestamp":"2026-07-29T00:00:00Z","type":"session_meta","payload":{"id":"thread-1","base_instructions":"actual  developer\r\nprompt\t"}}`,
		`{"timestamp":"2026-07-29T00:00:00Z","type":"turn_context","payload":{"turn_id":"turn-1","model":"reported-model","effort":"high"}}`,
		`{"timestamp":"2026-07-29T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-2","model":"latest-model","effort":"xhigh"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	reportedTurn := "turn-1"
	if metadata, ok := feedbackTurnMetadataFromRollout(path, &reportedTurn); !ok || metadata.Model != "reported-model" || metadata.Effort != "Some(High)" || metadata.PromptHash != "9ae77301cc2a30e729c28661b7a0f9490c80a72e7d23277e7e74f0ac81779541" {
		t.Fatalf("reported turn = metadata %#v ok %t", metadata, ok)
	}
	if metadata, ok := feedbackTurnMetadataFromRollout(path, nil); !ok || metadata.Model != "latest-model" || metadata.Effort != "Some(XHigh)" {
		t.Fatalf("latest turn = metadata %#v ok %t", metadata, ok)
	}
	missingTurn := "missing"
	if metadata, ok := feedbackTurnMetadataFromRollout(path, &missingTurn); ok {
		t.Fatalf("missing turn substituted metadata %#v", metadata)
	}
}

func TestFeedbackModelAndEffortPreservesUnspecifiedEffort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte("{\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"turn-1\",\"model\":\"reported-model\",\"effort\":null}}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if metadata, ok := feedbackTurnMetadataFromRollout(path, nil); !ok || metadata.Model != "reported-model" || metadata.Effort != "None" {
		t.Fatalf("unspecified effort = metadata %#v ok %t", metadata, ok)
	}
}

func TestApplyFeedbackMetadataRejectsClientPromptTagsLikeRust(t *testing.T) {
	tags := applyFeedbackTurnMetadata(map[string]string{
		"custom":         "preserved",
		"prompt_hash":    "unverified",
		"prompt_version": "client-v1",
	}, feedbackTurnMetadata{}, false)
	if len(tags) != 1 || tags["custom"] != "preserved" {
		t.Fatalf("tags without rollout metadata = %#v", tags)
	}
	tags = applyFeedbackTurnMetadata(map[string]string{"prompt_hash": "unverified"}, feedbackTurnMetadata{
		Model: "reported-model", Effort: "Some(High)", PromptHash: "rollout-hash", HasModel: true,
	}, true)
	if tags["model"] != "reported-model" || tags["effort"] != "Some(High)" || tags["prompt_hash"] != "rollout-hash" {
		t.Fatalf("derived tags = %#v", tags)
	}
}

func TestFeedbackMetadataPartialScanKeepsOnlyPromptHashLikeRust(t *testing.T) {
	prompt := "actual  developer" + string(rune(13)) + string(rune(10)) + "prompt" + string(rune(9))
	promptHash := normalizedFeedbackPromptHash(prompt)
	promptJSON, err := json.Marshal(prompt)
	if err != nil {
		t.Fatalf("Marshal(prompt) error = %v", err)
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	newline := string(rune(10))
	contents := strings.Join([]string{
		`{"timestamp":"2026-07-29T00:00:00Z","type":"session_meta","payload":{"id":"thread-1","base_instructions":` + string(promptJSON) + `}}`,
		`{"timestamp":"2026-07-29T00:00:00Z","type":"turn_context","payload":{"turn_id":"turn-1","model":"reported-model","effort":"high"}}`,
		`{"timestamp":"2026-07-29T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-2","model":"latest-model","effort":"ultra"}}`,
	}, newline) + newline
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Stop midway through the second turn. Rust keeps the session prompt hash
	// and an explicitly matched turn, and cannot identify the latest turn.
	limit := int64(len(contents)) - 2
	turnOne := "turn-1"
	metadata, ok := feedbackTurnMetadataFromRolloutBounded(path, &turnOne, limit)
	if !ok || !metadata.HasModel || metadata.Model != "reported-model" || metadata.Effort != "Some(High)" || metadata.PromptHash != promptHash {
		t.Fatalf("matched partial turn = metadata %#v ok %t", metadata, ok)
	}

	turnTwo := "turn-2"
	for name, selected := range map[string]*string{"latest": nil, "partial turn": &turnTwo} {
		metadata, ok := feedbackTurnMetadataFromRolloutBounded(path, selected, limit)
		if !ok || metadata.HasModel || metadata.Model != "" || metadata.PromptHash != promptHash {
			t.Fatalf("%s partial scan = metadata %#v ok %t", name, metadata, ok)
		}
		tags := applyFeedbackTurnMetadata(map[string]string{"prompt_hash": "client"}, metadata, ok)
		if _, exists := tags["model"]; exists {
			t.Fatalf("%s partial scan wrote model tag %#v", name, tags)
		}
		if _, exists := tags["effort"]; exists {
			t.Fatalf("%s partial scan wrote effort tag %#v", name, tags)
		}
		if tags["prompt_hash"] != promptHash {
			t.Fatalf("%s partial scan prompt hash = %#v", name, tags)
		}
	}
}

func TestFeedbackUploadParamsJSONMatchesRustSchema(t *testing.T) {
	reason := "broken"
	threadID := "thread-1"
	data, err := json.Marshal(&FeedbackUploadParams{
		Classification: "bug",
		Reason:         &reason,
		ThreadID:       &threadID,
		IncludeLogs:    true,
		ExtraLogFiles:  []string{"/tmp/codex.log"},
		Tags:           map[string]string{"area": "app-server"},
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	output := string(data)
	for _, want := range []string{
		`"classification":"bug"`,
		`"reason":"broken"`,
		`"threadId":"thread-1"`,
		`"includeLogs":true`,
		`"extraLogFiles":["/tmp/codex.log"]`,
		`"tags":{"area":"app-server"}`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("JSON missing %s: %s", want, output)
		}
	}

	data, err = json.Marshal(&FeedbackUploadParams{Classification: "bug"})
	if err != nil {
		t.Fatalf("Marshal(nil optionals) error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	for _, key := range []string{"reason", "threadId", "extraLogFiles", "tags"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("optional nullable key %q omitted in %s", key, data)
		}
		if payload[key] != nil {
			t.Fatalf("key %q = %#v, want nil", key, payload[key])
		}
	}
	if _, ok := payload["includeLogs"]; ok {
		t.Fatalf("includeLogs=false should be omitted: %s", data)
	}
}

func TestDiagnosticsFromPairsAndAttachment(t *testing.T) {
	diagnostics := CollectFeedbackDiagnosticsFromPairs(map[string]string{
		"HTTPS_PROXY": "https://example.test",
		"all_proxy":   "socks5://example.test",
	})
	text := diagnostics.AttachmentText()
	if text == nil {
		t.Fatalf("AttachmentText() = nil")
	}
	want := "Connectivity diagnostics\n\n- Proxy environment variables are set and may affect connectivity.\n  - HTTPS_PROXY = https://example.test\n  - all_proxy = socks5://example.test"
	if *text != want {
		t.Fatalf("AttachmentText() = %q, want %q", *text, want)
	}
}

func TestDiagnosticsEmpty(t *testing.T) {
	diagnostics := CollectFeedbackDiagnosticsFromPairs(map[string]string{})
	if !diagnostics.IsEmpty() {
		t.Fatalf("IsEmpty() = false, want true")
	}
	if diagnostics.AttachmentText() != nil {
		t.Fatalf("AttachmentText() != nil for empty diagnostics")
	}
}

func TestUploadTagsPreserveReservedFields(t *testing.T) {
	reason := "actual"
	source := "cli"
	snapshot := &FeedbackSnapshot{
		ThreadID: "thread-1",
		Tags: map[string]string{
			"thread_id": "wrong",
			"model":     "gpt-5",
		},
	}
	tags := snapshot.UploadTags("bug", &reason, map[string]string{
		"reason":     "wrong",
		"client_tag": "yes",
	}, &source)
	if tags["thread_id"] != "thread-1" || tags["reason"] != "actual" || tags["session_source"] != "cli" {
		t.Fatalf("reserved tags = %+v", tags)
	}
	if tags["model"] != "gpt-5" || tags["client_tag"] != "yes" {
		t.Fatalf("merged tags = %+v", tags)
	}
}

// TestUploadReasonTagBoundedLikeRust covers Rust #47325: the Sentry reason tag
// is the first 200 Unicode characters with CR/LF replaced by spaces.
func TestUploadReasonTagBoundedLikeRust(t *testing.T) {
	reason := "line one\r\nline two\n" + strings.Repeat("é", 210)
	snapshot := &FeedbackSnapshot{ThreadID: "thread-1"}
	tags := snapshot.UploadTags("bug", &reason, map[string]string{"reason": "caller override"}, nil)
	preview := tags["reason"]
	if got := len([]rune(preview)); got != 200 {
		t.Fatalf("reason tag length = %d, want 200", got)
	}
	if strings.ContainsAny(preview, "\r\n") {
		t.Fatalf("reason tag contains a line break: %q", preview)
	}
	if !strings.HasPrefix(preview, "line one  line two ") {
		t.Fatalf("reason tag prefix = %q", preview)
	}
	// A short reason is preserved verbatim.
	short := "no line breaks"
	if got := snapshot.UploadTags("bug", &short, nil, nil)["reason"]; got != short {
		t.Fatalf("short reason tag = %q, want %q", got, short)
	}
}
func TestAttachmentsGateDiagnosticsOnIncludeLogs(t *testing.T) {
	snapshot := &FeedbackSnapshot{
		Logs:        []byte("logs"),
		ThreadID:    "thread-1",
		Diagnostics: CollectFeedbackDiagnosticsFromPairs(map[string]string{"HTTP_PROXY": "proxy"}),
	}
	attachments := snapshot.Attachments(true, []FeedbackAttachment{{Filename: "extra.txt", Buffer: []byte("extra")}}, []byte("override"))
	if len(attachments) != 3 {
		t.Fatalf("attachments = %+v, want 3", attachments)
	}
	if string(attachments[0].Buffer) != "override" || attachments[2].Filename != FeedbackDiagnosticsAttachmentFilename {
		t.Fatalf("attachments = %+v", attachments)
	}
	attachments = snapshot.Attachments(false, nil, nil)
	if len(attachments) != 0 {
		t.Fatalf("attachments without logs = %+v, want none", attachments)
	}
}

func TestPrepareUploadStoresLastPreparedClone(t *testing.T) {
	snapshot := &FeedbackSnapshot{
		Logs:        []byte("logs"),
		ThreadID:    "thread-1",
		Diagnostics: &FeedbackDiagnostics{},
	}
	prepared := snapshot.PrepareUpload(&FeedbackUploadOptions{
		Classification: "bug",
		IncludeLogs:    true,
		ExtraAttachmentPath: []FeedbackAttachmentPath{
			{Path: "/tmp/extra.log"},
		},
	})
	if snapshot.LastPrepared == nil || snapshot.LastPrepared.Tags["classification"] != "bug" {
		t.Fatalf("LastPrepared = %+v", snapshot.LastPrepared)
	}
	prepared.Tags["classification"] = "mutated"
	prepared.Attachments[0].Buffer[0] = 'X'
	if snapshot.LastPrepared.Tags["classification"] != "bug" || string(snapshot.LastPrepared.Attachments[0].Buffer) != "logs" {
		t.Fatalf("LastPrepared clone leaked mutation: %+v", snapshot.LastPrepared)
	}
}

func TestRingBufferKeepsTail(t *testing.T) {
	buffer := NewFeedbackRingBuffer(5)
	buffer.Write([]byte("abc"))
	buffer.Write([]byte("def"))
	if got := string(buffer.FeedbackSnapshot()); got != "bcdef" {
		t.Fatalf("FeedbackSnapshot() = %q, want bcdef", got)
	}
	buffer.Write([]byte("1234567"))
	if got := string(buffer.FeedbackSnapshot()); got != "34567" {
		t.Fatalf("FeedbackSnapshot() after large write = %q, want 34567", got)
	}
}

// Mirrors Rust #44325: the upload response carries a nullable promptHash and
// serializes it as null when there is no prompt metadata.
func TestFeedbackUploadResponseJSONMatchesRustSchema(t *testing.T) {
	data, err := json.Marshal(&FeedbackUploadResponse{ThreadID: "thread-1"})
	if err != nil {
		t.Fatalf("Marshal(nil hash) error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if value, ok := payload["promptHash"]; !ok || value != nil {
		t.Fatalf("promptHash key = %#v present=%t in %s", value, ok, data)
	}

	hash := "9ae77301cc2a30e729c28661b7a0f9490c80a72e7d23277e7e74f0ac81779541"
	data, err = json.Marshal(&FeedbackUploadResponse{ThreadID: "thread-1", PromptHash: &hash})
	if err != nil {
		t.Fatalf("Marshal(hash) error = %v", err)
	}
	if !strings.Contains(string(data), `"promptHash":"`+hash+`"`) {
		t.Fatalf("response JSON = %s", data)
	}
}

// Mirrors Rust #44325: the response reports the rollout-derived prompt hash that
// is uploaded as the `prompt_hash` tag.
func TestFeedbackUploadReturnsRolloutPromptHashLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	threadRouter := NewRouter(store)
	now := time.Date(2026, 8, 1, 8, 0, 0, 0, time.UTC)
	record := &session.Record{ID: "thread-hash", SessionID: "thread-hash", CreatedAt: now, UpdatedAt: now, Metadata: session.Metadata{CWD: home, ModelProvider: "openai"}}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	if err := threadRouter.createThreadRollout(record, record.CreatedAt); err != nil {
		t.Fatal(err)
	}
	contents := strings.Join([]string{
		`{"timestamp":"2026-08-01T08:00:00Z","type":"session_meta","payload":{"id":"thread-hash","base_instructions":"actual  developer\r\nprompt\t"}}`,
		`{"timestamp":"2026-08-01T08:00:00Z","type":"turn_context","payload":{"turn_id":"turn-1","model":"reported-model","effort":"high"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(threadRouter.threadRolloutPath(record), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: threadRouter, Feedback: &FeedbackSnapshot{Diagnostics: NewFeedbackDiagnostics(nil)}, FeedbackUpload: newFeedbackTestTransport(t)})
	response := router.Handle(requestWithParams(t, IntID(1), MethodFeedbackUpload, FeedbackUploadParams{
		Classification: "bug", ThreadID: stringPointerAppserver("thread-hash"),
	}))
	if response.Error != nil {
		t.Fatalf("feedback upload error = %+v", response.Error)
	}
	upload, ok := response.Result.(*FeedbackUploadResponse)
	if !ok || upload.PromptHash == nil {
		t.Fatalf("feedback response = %#v", response.Result)
	}
	if want := "9ae77301cc2a30e729c28661b7a0f9490c80a72e7d23277e7e74f0ac81779541"; *upload.PromptHash != want {
		t.Fatalf("prompt hash = %q, want %q", *upload.PromptHash, want)
	}
}
