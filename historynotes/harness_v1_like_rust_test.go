package historynotes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

// TestHistoryNotesHarnessContractRequestHeadersLikeRust covers Rust #69032:
// harness_v1 sends the memento version and step model slug with hosted
// requests, keeps the original contract when the version is omitted, and
// rejects an invalid model slug with the sanitized operation error.
func TestHistoryNotesHarnessContractRequestHeadersLikeRust(t *testing.T) {
	var gotVersion, gotSlug string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get(mementoVersionHeader)
		gotSlug = r.Header.Get(modelSlugHeader)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()

	harness := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do, HarnessModel: "harness-model"}
	if _, err := harness.Call(context.Background(), "alpha/history/v2/list_windows", "session-1", "root", map[string]any{}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if gotVersion != "harness_v1" || gotSlug != "harness-model" {
		t.Fatalf("harness headers = %q/%q, want harness_v1/harness-model", gotVersion, gotSlug)
	}

	gotVersion, gotSlug = "stale", "stale"
	plain := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do}
	if _, err := plain.Call(context.Background(), "alpha/history/v2/list_windows", "session-1", "root", map[string]any{}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if gotVersion != "" || gotSlug != "" {
		t.Fatalf("plain headers = %q/%q, want absent", gotVersion, gotSlug)
	}

	invalid := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do, HarnessModel: "bad\nslug"}
	_, err := invalid.Call(context.Background(), "alpha/history/v2/list_windows", "session-1", "root", map[string]any{})
	if err == nil || err.Error() != operationErrorPrefix+" Invalid model slug." {
		t.Fatalf("invalid slug error = %v, want the sanitized model-slug error", err)
	}
}

// TestHistoryNotesHarnessThreadHintLimitLikeRust covers Rust #69032: the
// harness contract allows an extra 16,000 bytes of hosted note bodies in
// agent.thread_hint and sends the matching output truncation policy.
func TestHistoryNotesHarnessThreadHintLimitLikeRust(t *testing.T) {
	if got := (&Backend{}).ThreadHintLimit(); got != MaxThreadHintBytes {
		t.Fatalf("default thread hint limit = %d, want %d", got, MaxThreadHintBytes)
	}
	harnessBackend := &Backend{HarnessModel: "harness-model"}
	if got := harnessBackend.ThreadHintLimit(); got != MaxThreadHintBytes+MaxNoteContentBytes {
		t.Fatalf("harness thread hint limit = %d, want %d", got, MaxThreadHintBytes+MaxNoteContentBytes)
	}

	serve := func(t *testing.T, text string, capture func(*http.Request)) *Backend {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if capture != nil {
				capture(r)
			}
			payload, _ := json.Marshal(map[string]any{"text": text})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		}))
		t.Cleanup(server.Close)
		return &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do}
	}

	longHint := strings.Repeat("x", MaxThreadHintBytes+MaxNoteContentBytes-1)
	var gotPolicy, gotVersion, gotSlug string
	backend := serve(t, longHint, func(r *http.Request) {
		gotPolicy = r.Header.Get(toolOutputTruncationPolicyHeader)
		gotVersion = r.Header.Get(mementoVersionHeader)
		gotSlug = r.Header.Get(modelSlugHeader)
	})
	backend.HarnessModel = "harness-model"
	got, ok := backend.ThreadHint(context.Background(), "session-1", "root")
	if !ok || got != longHint {
		t.Fatalf("long harness hint ok=%v len=%d, want the full %d-byte hint", ok, len(got), len(longHint))
	}
	if gotPolicy != `{"mode":"bytes","limit":20000}` {
		t.Fatalf("harness thread hint policy = %q, want bytes/20000", gotPolicy)
	}
	if gotVersion != "harness_v1" || gotSlug != "harness-model" {
		t.Fatalf("harness thread hint headers = %q/%q", gotVersion, gotSlug)
	}

	// The default contract keeps the original 4,000-byte budget.
	var plainPolicy string
	plain := serve(t, longHint, func(r *http.Request) {
		plainPolicy = r.Header.Get(toolOutputTruncationPolicyHeader)
	})
	if _, ok := plain.ThreadHint(context.Background(), "session-1", "root"); ok {
		t.Fatal("default contract accepted a hint above MaxThreadHintBytes")
	}
	if plainPolicy != `{"mode":"bytes","limit":4000}` {
		t.Fatalf("default thread hint policy = %q, want bytes/4000", plainPolicy)
	}

	// A harness hint above the combined limit is still omitted.
	tooLong := serve(t, strings.Repeat("x", MaxThreadHintBytes+MaxNoteContentBytes+1), nil)
	tooLong.HarnessModel = "harness-model"
	if _, ok := tooLong.ThreadHint(context.Background(), "session-1", "root"); ok {
		t.Fatal("harness contract accepted a hint above MaxThreadHintBytes + MaxNoteContentBytes")
	}
}

func historyNotesSpecsByKey(t *testing.T, backend *Backend, history *model.HistoryToolMessages, notes *model.NotesToolMessages) map[string]tool.Spec {
	t.Helper()
	specs := map[string]tool.Spec{}
	for _, executor := range ToolsWithCatalog(backend, "session-1", "root", history, notes) {
		spec := executor.Spec()
		specs[spec.Name.Key()] = spec
	}
	return specs
}

func historyNotesSchemaProperties(t *testing.T, spec tool.Spec) map[string]any {
	t.Helper()
	properties, ok := spec.InputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s input schema has no properties: %#v", spec.Name.Key(), spec.InputSchema)
	}
	return properties
}

// TestHistoryNotesHarnessToolSchemasLikeRust covers Rust #69032: catalog
// parameter overrides may predate hosted pagination, so the harness contract
// adds cursor to list and search tools and offset_chars to read_file.
func TestHistoryNotesHarnessToolSchemasLikeRust(t *testing.T) {
	const (
		readItemDescription = "Item ID from History or the value after id= in the message header."
		offsetCharsDesc     = "Zero-based character offset within the selected lines. Pass next_offset_chars with the same path and line range until absent. Concatenate text exactly. Restart if the file changes."
		cursorDescription   = "Repeat this request with next_cursor until absent."
		paginationSuffix    = " Read the results array and n_returned. Pass next_cursor as cursor to continue."
	)
	plain := historyNotesSpecsByKey(t, &Backend{}, nil, nil)
	harness := historyNotesSpecsByKey(t, &Backend{HarnessModel: "harness-model"}, nil, nil)

	// read_item gets the message-header item description.
	plainItemID, _ := historyNotesSchemaProperties(t, plain["history.read_item"])["item_id"].(map[string]any)
	if plainItemID["description"] == readItemDescription {
		t.Fatalf("default read_item description already matches harness: %#v", plainItemID)
	}
	harnessItemID, _ := historyNotesSchemaProperties(t, harness["history.read_item"])["item_id"].(map[string]any)
	if harnessItemID["description"] != readItemDescription {
		t.Fatalf("harness read_item description = %#v, want %q", harnessItemID["description"], readItemDescription)
	}

	// read_file gains offset_chars only under the harness contract.
	if _, ok := historyNotesSchemaProperties(t, plain["notes.read_file"])["offset_chars"]; ok {
		t.Fatal("default notes.read_file unexpectedly has offset_chars")
	}
	offsetChars, _ := historyNotesSchemaProperties(t, harness["notes.read_file"])["offset_chars"].(map[string]any)
	if offsetChars["type"] != "integer" || offsetChars["description"] != offsetCharsDesc {
		t.Fatalf("harness notes.read_file offset_chars = %#v", offsetChars)
	}

	for _, key := range []string{"history.list_windows", "history.list_items", "history.search_contents", "notes.list_files_by_prefix", "notes.search_contents"} {
		if _, ok := historyNotesSchemaProperties(t, plain[key])["cursor"]; ok {
			t.Fatalf("default %s unexpectedly has cursor", key)
		}
		if strings.HasSuffix(plain[key].Description, paginationSuffix) {
			t.Fatalf("default %s unexpectedly carries the pagination description", key)
		}
		cursor, _ := historyNotesSchemaProperties(t, harness[key])["cursor"].(map[string]any)
		if cursor["type"] != "string" || cursor["description"] != cursorDescription {
			t.Fatalf("harness %s cursor = %#v", key, cursor)
		}
		if !strings.HasSuffix(harness[key].Description, paginationSuffix) {
			t.Fatalf("harness %s description = %q, want pagination suffix", key, harness[key].Description)
		}
	}
	for _, key := range []string{"notes.append_to_file", "notes.write_file"} {
		if _, ok := historyNotesSchemaProperties(t, harness[key])["cursor"]; ok {
			t.Fatalf("harness %s unexpectedly has cursor", key)
		}
		if strings.HasSuffix(harness[key].Description, paginationSuffix) {
			t.Fatalf("harness %s unexpectedly carries the pagination description", key)
		}
	}

	// Catalog overrides predate hosted pagination: keep an existing cursor and
	// still append the pagination guidance, overwrite read_item's description,
	// and add offset_chars to read_file.
	catalogCursorParams := `{"type":"object","properties":{"cursor":{"type":"string","description":"catalog cursor"}}}`
	catalogItemParams := `{"type":"object","properties":{"item_id":{"type":"string","description":"catalog item"},"window_id":{"type":"string"}},"required":["item_id","window_id"]}`
	catalogReadFileParams := `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`
	catalog := historyNotesSpecsByKey(t, &Backend{HarnessModel: "harness-model"},
		&model.HistoryToolMessages{
			ListWindows: &model.ToolMessage{Parameters: &catalogCursorParams},
			ReadItem:    &model.ToolMessage{Parameters: &catalogItemParams},
		},
		&model.NotesToolMessages{
			ReadFile: &model.ToolMessage{Parameters: &catalogReadFileParams},
		})
	cursor, _ := historyNotesSchemaProperties(t, catalog["history.list_windows"])["cursor"].(map[string]any)
	if cursor["description"] != "catalog cursor" {
		t.Fatalf("harness replaced the catalog cursor: %#v", cursor)
	}
	if !strings.HasSuffix(catalog["history.list_windows"].Description, paginationSuffix) {
		t.Fatalf("catalog list_windows description = %q, want pagination suffix", catalog["history.list_windows"].Description)
	}
	itemID, _ := historyNotesSchemaProperties(t, catalog["history.read_item"])["item_id"].(map[string]any)
	if itemID["description"] != readItemDescription {
		t.Fatalf("catalog read_item description = %#v, want the harness description", itemID["description"])
	}
	if _, ok := historyNotesSchemaProperties(t, catalog["notes.read_file"])["offset_chars"]; !ok {
		t.Fatal("harness did not add offset_chars to a catalog read_file schema")
	}
}

// TestHistoryNotesForStepFollowsModelTokenBudgetLikeRust covers Rust #69032:
// HttpBackend::for_step copies the step's model settings without mutating the
// thread backend.
func TestHistoryNotesForStepFollowsModelTokenBudgetLikeRust(t *testing.T) {
	base := &Backend{BaseURL: "https://chatgpt.com/backend-api"}
	harness := base.ForStep(&model.ModelInfo{
		Slug: "step-model",
		ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
			HistoryNotesToolsInCodeMode: true,
			HistoryNotesAPIVersion:      "harness_v1",
		}},
	})
	if harness == base || !harness.CodeModeOnly || harness.HarnessModel != "step-model" {
		t.Fatalf("harness step backend = %#v", harness)
	}
	if base.CodeModeOnly || base.HarnessModel != "" {
		t.Fatalf("ForStep mutated the thread backend: %#v", base)
	}

	plain := base.ForStep(&model.ModelInfo{
		Slug: "step-model",
		ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
			HistoryNotesToolsInCodeMode: true,
		}},
	})
	if !plain.CodeModeOnly || plain.HarnessModel != "" {
		t.Fatalf("original-contract step backend = %#v", plain)
	}

	noBudget := base.ForStep(&model.ModelInfo{Slug: "step-model"})
	if noBudget.CodeModeOnly || noBudget.HarnessModel != "" {
		t.Fatalf("budget-less step backend = %#v", noBudget)
	}
	if (*Backend)(nil).ForStep(&model.ModelInfo{Slug: "step-model"}) != nil {
		t.Fatal("nil backend ForStep did not return nil")
	}
}

// TestHistoryNotesLogsKeepOnlyCiphertextOrNullLikeRust covers Rust #69032:
// only the model receives plaintext; logs and hooks retain the encrypted
// output or null for every contract version.
func TestHistoryNotesLogsKeepOnlyCiphertextOrNullLikeRust(t *testing.T) {
	encrypted, err := historyNotesToolOutput(json.RawMessage(`{
		"encrypted_output": "enc_payload",
		"content": "private text",
		"images": [{"data": "cG5n", "mime_type": "image/png", "detail": "original"}]
	}`))
	if err != nil {
		t.Fatalf("historyNotesToolOutput() error = %v", err)
	}
	if encrypted.LogResult == nil || encrypted.LogResult.String() != `{"encrypted_output":"enc_payload"}` {
		t.Fatalf("encrypted log result = %v, want the ciphertext only", encrypted.LogResult)
	}
	if strings.Contains(encrypted.LogResult.String(), "private text") || strings.Contains(encrypted.LogResult.String(), "cG5n") {
		t.Fatalf("encrypted log result leaked private content: %v", encrypted.LogResult)
	}

	plaintext, err := historyNotesToolOutput(json.RawMessage(`{"content":"private text"}`))
	if err != nil {
		t.Fatalf("historyNotesToolOutput() error = %v", err)
	}
	if plaintext.LogResult == nil || plaintext.LogResult.String() != "null" {
		t.Fatalf("plaintext log result = %v, want null", plaintext.LogResult)
	}
	if !strings.Contains(plaintext.Body, "private text") {
		t.Fatalf("model-facing body = %q, want the plaintext result", plaintext.Body)
	}

	codeMode, err := (&Backend{CodeModeOnly: true}).ToolOutput(json.RawMessage(`{"content":"private text"}`))
	if err != nil {
		t.Fatalf("ToolOutput() error = %v", err)
	}
	if codeMode.LogResult == nil || codeMode.LogResult.String() != "null" {
		t.Fatalf("code mode log result = %v, want null", codeMode.LogResult)
	}
}
