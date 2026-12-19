package appserver

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"codex_go/auth"
	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/model"
	"codex_go/turn"
)

// historyNotesHintRoundTripper answers the history-notes thread-hint endpoint
// and counts the backend requests the router makes for it.
type historyNotesHintRoundTripper struct {
	hint     string
	requests int
}

func (t *historyNotesHintRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request != nil && request.URL != nil && strings.HasSuffix(request.URL.Path, "alpha/notes/v2/thread_hint") {
		t.requests++
		payload, _ := json.Marshal(map[string]any{"text": t.hint})
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(payload))),
			Request:    request,
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Status:     "404 Not Found",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    request,
	}, nil
}

func (t *historyNotesHintRoundTripper) Do(request *http.Request) (*http.Response, error) {
	return t.RoundTrip(request)
}

// TestHistoryNotesGateFollowsStepCapturedConfigLikeRust mirrors Rust #69017:
// the turn configuration captured with each step decides whether the
// history-notes tools and prompt context are exposed. Disabled and unconfigured
// steps receive neither, and an enabled step keeps its surface after the thread
// configuration disables history notes.
func TestHistoryNotesGateFollowsStepCapturedConfigLikeRust(t *testing.T) {
	clearAuthEnvAppserver(t)
	const (
		historyToolName = "history.list_windows"
		hintText        = "history-notes step hint"
	)
	enabledConfig := "[features.token_budget]\nenabled = true\nuse_history_notes_extension = true\n"
	disabledConfig := "[features.token_budget]\nenabled = true\nuse_history_notes_extension = false\n"

	newRouter := func(t *testing.T, body string) (*RuntimeRouter, *historyNotesHintRoundTripper) {
		t.Helper()
		home := t.TempDir()
		if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("chatgpt-token", "account-123", nil)); err != nil {
			t.Fatalf("Save auth error = %v", err)
		}
		if body != "" {
			if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
		}
		transport := &historyNotesHintRoundTripper{hint: hintText}
		router := NewRuntimeRouter(RuntimeServices{
			Config:     config.NewConfigService(home),
			HTTPClient: transport,
		})
		t.Cleanup(func() { _ = router.Close() })
		return router, transport
	}
	t.Run("disabled and unconfigured steps receive neither tools nor context", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "disabled", body: disabledConfig},
			{name: "unconfigured", body: "[features]\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				router, transport := newRouter(t, tc.body)
				params := &turn.TurnStartParams{ThreadID: "thread-notes-" + tc.name}
				toolRouter, err := router.toolRouterForTurn(t.TempDir(), params, "turn-notes-"+tc.name)
				if err != nil {
					t.Fatalf("toolRouterForTurn() error = %v", err)
				}
				visible := toolSpecKeySetForTest(toolRouter.ModelVisibleSpecs())
				if visible[historyToolName] {
					t.Fatalf("model-visible specs include %s for a %s step: %#v", historyToolName, tc.name, visible)
				}
				cfg, err := router.effectiveConfigForTurn(params)
				if err != nil {
					t.Fatalf("effectiveConfigForTurn() error = %v", err)
				}
				if router.historyNotesEnabledForTurn(cfg, params) {
					t.Fatalf("history notes gate open for a %s step", tc.name)
				}
				budget, err := cfg.TokenBudgetConfig()
				if err != nil {
					t.Fatalf("TokenBudgetConfig() error = %v", err)
				}
				info := &model.ModelInfo{Slug: "notes-step", ContextWindow: 100000}
				item := router.contextWindowInputItemForTurn(params.ThreadID, cfg, params, info, budget)
				if item != nil && renderedItemContains(t, item, hintText) {
					t.Fatalf("context window item carried the history-notes hint for a %s step", tc.name)
				}
				if transport.requests != 0 {
					t.Fatalf("history-notes thread hint requests = %d, want none for a %s step", transport.requests, tc.name)
				}
			})
		}
	})

	t.Run("enabled step keeps its tools and context after the thread disables history notes", func(t *testing.T) {
		router, transport := newRouter(t, enabledConfig)
		params := &turn.TurnStartParams{ThreadID: "thread-notes-enabled"}
		toolRouter, err := router.toolRouterForTurn(t.TempDir(), params, "turn-notes-enabled")
		if err != nil {
			t.Fatalf("toolRouterForTurn() error = %v", err)
		}
		visible := toolSpecKeySetForTest(toolRouter.ModelVisibleSpecs())
		if !visible[historyToolName] {
			t.Fatalf("model-visible specs = %#v, missing %s for an enabled step", visible, historyToolName)
		}
		captured, err := router.effectiveConfigForTurn(params)
		if err != nil {
			t.Fatalf("effectiveConfigForTurn() error = %v", err)
		}
		budget, err := captured.TokenBudgetConfig()
		if err != nil {
			t.Fatalf("TokenBudgetConfig() error = %v", err)
		}
		info := &model.ModelInfo{Slug: "notes-step", ContextWindow: 100000}
		item := router.contextWindowInputItemForTurn(params.ThreadID, captured, params, info, budget)
		if item == nil || !renderedItemContains(t, item, hintText) {
			t.Fatalf("context window item = %#v, want the history-notes hint", item)
		}
		if transport.requests != 1 {
			t.Fatalf("history-notes thread hint requests = %d, want 1 for an enabled step", transport.requests)
		}
		inputs, ok := router.rememberedTurnToolInputs(params.ThreadID, "turn-notes-enabled")
		if !ok {
			t.Fatal("turn tool options were not remembered for the step rebuild")
		}
		if !router.historyNotesEnabledForTurn(inputs.cfg, &inputs.params) {
			t.Fatal("captured step config lost the history-notes gate")
		}

		// Thread configuration change: history notes are disabled for later
		// steps, but the step that already captured an enabled configuration
		// keeps its tools and its history ingestion request.
		if err := os.WriteFile(config.ConfigPath(router.services.Config.CodexHome()), []byte(disabledConfig), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		fresh, err := router.effectiveConfigForTurn(params)
		if err != nil {
			t.Fatalf("effectiveConfigForTurn() error = %v", err)
		}
		if router.historyNotesEnabledForTurn(fresh, params) {
			t.Fatal("thread configuration change did not disable history notes for later steps")
		}
		freshRouter, err := router.toolRouterForTurn(t.TempDir(), &turn.TurnStartParams{ThreadID: "thread-notes-later"}, "turn-notes-later")
		if err != nil {
			t.Fatalf("toolRouterForTurn() error = %v", err)
		}
		if toolSpecKeySetForTest(freshRouter.ModelVisibleSpecs())[historyToolName] {
			t.Fatal("later step exposed the history-notes tools after the thread disabled them")
		}

		if !router.historyNotesEnabledForTurn(inputs.cfg, &inputs.params) {
			t.Fatal("captured step config lost the history-notes gate after the thread configuration change")
		}
		capturedTools := map[string]bool{}
		for _, executor := range inputs.options.ExtraTools {
			name := executor.Spec().Name
			capturedTools[name.Key()] = true
		}
		if !capturedTools[historyToolName] {
			t.Fatalf("captured step tools = %#v, missing %s", capturedTools, historyToolName)
		}
		if err := router.threads.RegisterTurn(params.ThreadID, "turn-notes-enabled", nil, 0, params); err != nil {
			t.Fatalf("RegisterTurn() error = %v", err)
		}
		router.threads.UpdateTurn(params.ThreadID, "turn-notes-enabled", func(active *activeRuntimeTurn) {
			active.RunConfig = &appTurnRunConfig{Config: inputs.cfg}
		})
		metadata := router.activeTurnClientMetadata(params.ThreadID, "turn-notes-enabled", nil)
		document := decodeCompactionTurnMetadata(t, metadata[codexapi.ClientCodexTurnMetadataHeader])
		if value, ok := document[codexapi.HistoryIngestRequestedKey]; !ok || value != true {
			t.Fatalf("history_ingest_requested = %#v (present=%v), want the captured step to keep requesting ingestion", value, ok)
		}
	})
}

func renderedItemContains(t *testing.T, item any, text string) bool {
	t.Helper()
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal context window item: %v", err)
	}
	return strings.Contains(string(encoded), text)
}
