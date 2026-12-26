package appserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/historynotes"
	"codex_go/model"
	"codex_go/tool"
	"codex_go/turn"
)

type historyNotesHarnessRequest struct {
	path       string
	version    string
	modelSlug  string
	truncation string
}

type historyNotesHarnessTransport struct {
	mu       sync.Mutex
	requests []historyNotesHarnessRequest
	hintText string
}

func (t *historyNotesHarnessTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	path := ""
	if request != nil && request.URL != nil {
		path = request.URL.Path
	}
	if request != nil {
		t.mu.Lock()
		t.requests = append(t.requests, historyNotesHarnessRequest{
			path:       path,
			version:    request.Header.Get("x-codex-memento-version"),
			modelSlug:  request.Header.Get("x-codex-model-slug"),
			truncation: request.Header.Get("x-openai-tool-output-truncation-policy"),
		})
		t.mu.Unlock()
	}
	body := `{"results":[]}`
	switch {
	case strings.HasSuffix(path, "/alpha/notes/v2/thread_hint"):
		payload, _ := json.Marshal(map[string]any{"text": t.hintText})
		body = string(payload)
	case strings.HasSuffix(path, "/alpha/notes/v2/read_file"):
		body = `{"content":"note body","n_chars":9}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}, nil
}

func (t *historyNotesHarnessTransport) requestsFor(suffix string) []historyNotesHarnessRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []historyNotesHarnessRequest
	for _, request := range t.requests {
		if strings.HasSuffix(request.path, suffix) {
			out = append(out, request)
		}
	}
	return out
}

// TestHistoryNotesHarnessV1LikeRust covers Rust #69032: a model whose token
// budget selects harness_v1 sends the contract version and model slug with
// hosted history/notes requests, adds the hosted pagination parameters, allows
// the extra 16,000-byte note body in agent.thread_hint, and renders the context
// window as tool output even with custom token budget prompts. Omitting the
// version keeps the original contract.
func TestHistoryNotesHarnessV1LikeRust(t *testing.T) {
	clearAuthEnvAppserver(t)
	longNote := strings.Repeat("n", historynotes.MaxThreadHintBytes+historynotes.MaxNoteContentBytes-1)
	for index, tc := range []struct {
		name       string
		apiVersion string
		harness    bool
	}{
		{name: "harness_v1", apiVersion: "harness_v1", harness: true},
		{name: "omitted api version", apiVersion: "", harness: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			catalog, err := json.Marshal(model.ModelsResponse{Models: []model.ModelInfo{{
				Slug:           "harness-step-model",
				DisplayName:    "Harness Step Model",
				Visibility:     model.VisibilityList,
				SupportedInAPI: true,
				Priority:       1,
				ContextWindow:  100_000,
				ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
					Enabled:                         true,
					UseHistoryNotesExtension:        true,
					HistoryNotesAPIVersion:          tc.apiVersion,
					ReminderThresholdTokens:         12000,
					ReminderMessageTemplate:         "remaining: {n_remaining}",
					GuidanceMessage:                 "keep notes",
					AutoCompactFallbackPrompt:       "summarize",
					AutoCompactFallbackBufferTokens: 8000,
				}},
			}}})
			if err != nil {
				t.Fatalf("marshal model catalog: %v", err)
			}
			catalogPath := filepath.Join(dir, "models.json")
			if err := os.WriteFile(catalogPath, catalog, 0o600); err != nil {
				t.Fatalf("write model catalog: %v", err)
			}
			home := t.TempDir()
			if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("chatgpt-token", "account-123", nil)); err != nil {
				t.Fatalf("Save auth error = %v", err)
			}
			transport := &historyNotesHarnessTransport{hintText: longNote}
			router := NewRuntimeRouter(RuntimeServices{
				Config:     config.NewConfigService(home),
				HTTPClient: &http.Client{Transport: transport},
			})
			t.Cleanup(func() { _ = router.Close() })
			params := &turn.TurnStartParams{
				ThreadID: "thread-harness-" + string(rune('a'+index)),
				Model:    "harness-step-model",
				Config: map[string]any{
					"model_catalog_json": catalogPath,
					"features": map[string]any{"token_budget": map[string]any{
						"enabled":                     true,
						"use_history_notes_extension": true,
						// Custom prompts disable model budget defaults; the
						// harness contract still renders the context window as
						// tool output.
						"reminder_message_template": "custom reminder",
						"guidance_message":          "custom guidance",
					}},
				},
			}
			toolRouter, err := router.toolRouterForTurn(dir, params, "turn-harness")
			if err != nil {
				t.Fatalf("toolRouterForTurn() error = %v", err)
			}

			listWindows, ok := toolRouter.Registry().Spec(tool.NamespacedName("history", "list_windows"))
			if !ok {
				t.Fatal("history.list_windows is not registered")
			}
			listWindowsProps, _ := listWindows.InputSchema["properties"].(map[string]any)
			if _, hasCursor := listWindowsProps["cursor"]; hasCursor != tc.harness {
				t.Fatalf("history.list_windows cursor present = %v, want %v", hasCursor, tc.harness)
			}
			readFile, ok := toolRouter.Registry().Spec(tool.NamespacedName("notes", "read_file"))
			if !ok {
				t.Fatal("notes.read_file is not registered")
			}
			readFileProps, _ := readFile.InputSchema["properties"].(map[string]any)
			if _, hasOffset := readFileProps["offset_chars"]; hasOffset != tc.harness {
				t.Fatalf("notes.read_file offset_chars present = %v, want %v", hasOffset, tc.harness)
			}

			executor, ok := toolRouter.Executor(tool.NamespacedName("notes", "read_file"))
			if !ok {
				t.Fatal("notes.read_file executor is not registered")
			}
			output, err := executor.Execute(context.Background(), &tool.Invocation{
				CallID:   "call-harness",
				ToolName: tool.NamespacedName("notes", "read_file"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"path":"notes.md"}`},
			})
			if err != nil {
				t.Fatalf("notes.read_file Execute() error = %v", err)
			}
			if output.LogResult == nil || output.LogResult.String() != "null" {
				t.Fatalf("plaintext log result = %v, want null", output.LogResult)
			}
			if !strings.Contains(output.Body, "note body") {
				t.Fatalf("model-facing body = %q, want the note body", output.Body)
			}
			readRequests := transport.requestsFor("/alpha/notes/v2/read_file")
			if len(readRequests) != 1 {
				t.Fatalf("read_file requests = %d, want 1", len(readRequests))
			}
			if tc.harness {
				if readRequests[0].version != "harness_v1" || readRequests[0].modelSlug != "harness-step-model" {
					t.Fatalf("read_file harness headers = %q/%q", readRequests[0].version, readRequests[0].modelSlug)
				}
			} else if readRequests[0].version != "" || readRequests[0].modelSlug != "" {
				t.Fatalf("read_file unexpected harness headers = %q/%q", readRequests[0].version, readRequests[0].modelSlug)
			}

			cfg, err := router.effectiveConfigForTurn(params)
			if err != nil {
				t.Fatalf("effectiveConfigForTurn() error = %v", err)
			}
			info := router.modelInfoForRuntimeWithConfig("harness-step-model", cfg)
			if info == nil {
				t.Fatal("model info is missing for the harness step model")
			}
			configured, err := cfg.TokenBudgetConfig()
			if err != nil {
				t.Fatalf("TokenBudgetConfig() error = %v", err)
			}
			modelDefaults := modelTokenBudgetDefaults(info)
			featureEnabled := configured.Enabled
			useModelDefaults := cfg.UseModelTokenBudgetDefaults(modelDefaults, featureEnabled)
			if useModelDefaults {
				t.Fatal("custom budget prompts unexpectedly enabled model defaults")
			}
			budget := config.ResolveTokenBudgetConfig(configured, useModelDefaults, modelDefaults, featureEnabled)
			if budget.ContextWindowAsToolOutput != tc.harness {
				t.Fatalf("context_window_as_tool_output = %v, want %v", budget.ContextWindowAsToolOutput, tc.harness)
			}

			item := router.contextWindowInputItemForTurn(params.ThreadID, cfg, params, info, budget)
			hintRequests := transport.requestsFor("/alpha/notes/v2/thread_hint")
			if len(hintRequests) != 1 {
				t.Fatalf("thread_hint requests = %d, want 1", len(hintRequests))
			}
			if tc.harness {
				if !renderedItemContains(t, item, longNote) {
					t.Fatal("the long harness note did not reach the context window intact")
				}
				object, _ := item.(map[string]any)
				if object["type"] != "function_call_output" || object["namespace"] != "agent" || object["name"] != "thread_hint" {
					t.Fatalf("context window tool output shape = %#v", object)
				}
				if hintRequests[0].version != "harness_v1" || hintRequests[0].modelSlug != "harness-step-model" {
					t.Fatalf("thread_hint harness headers = %q/%q", hintRequests[0].version, hintRequests[0].modelSlug)
				}
				if hintRequests[0].truncation != `{"mode":"bytes","limit":20000}` {
					t.Fatalf("thread_hint truncation policy = %q, want bytes/20000", hintRequests[0].truncation)
				}
			} else {
				// Rust #70026: whenever history-notes tools are enabled the
				// context window renders as agent.thread_hint tool output even
				// without the harness_v1 contract.
				if renderedItemContains(t, item, longNote) {
					t.Fatal("the default contract carried a hint above MaxThreadHintBytes")
				}
				object, _ := item.(map[string]any)
				if object["type"] != "function_call_output" || object["namespace"] != "agent" || object["name"] != "thread_hint" {
					t.Fatalf("default contract context window tool output shape = %#v", object)
				}
				if hintRequests[0].version != "" || hintRequests[0].modelSlug != "" {
					t.Fatalf("thread_hint unexpected harness headers = %q/%q", hintRequests[0].version, hintRequests[0].modelSlug)
				}
				if hintRequests[0].truncation != `{"mode":"bytes","limit":4000}` {
					t.Fatalf("thread_hint truncation policy = %q, want bytes/4000", hintRequests[0].truncation)
				}
			}
		})
	}
}

// TestHistoryNotesToolResultEventLogsOnlyLogResultLikeRust covers Rust #69032:
// the app-server tool-result log record carries the hosted ciphertext or null,
// never the model-facing plaintext.
func TestHistoryNotesToolResultEventLogsOnlyLogResultLikeRust(t *testing.T) {
	invocation := &tool.Invocation{ToolName: tool.NamespacedName("history", "list_windows")}
	encrypted := toolResultEventForExecution(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			Success:   true,
			Body:      `{"content":"private text"}`,
			LogResult: &tool.LogResult{Value: map[string]any{"encrypted_output": "enc_payload"}},
		},
	})
	if encrypted.Output != `{"encrypted_output":"enc_payload"}` {
		t.Fatalf("encrypted tool result log = %q, want the ciphertext", encrypted.Output)
	}
	plaintext := toolResultEventForExecution(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			Success:   true,
			Body:      `{"content":"private text"}`,
			LogResult: &tool.LogResult{},
		},
	})
	if plaintext.Output != "null" {
		t.Fatalf("plaintext tool result log = %q, want null", plaintext.Output)
	}
}
