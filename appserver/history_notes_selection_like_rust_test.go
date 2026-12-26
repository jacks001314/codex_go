package appserver

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

type historyNotesSelectionTransport struct {
	mu           sync.Mutex
	hintRequests int
	versioned    int
	modelSlugs   []string
}

func (t *historyNotesSelectionTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request != nil && request.URL != nil && strings.HasSuffix(request.URL.Path, "alpha/notes/v2/thread_hint") {
		t.mu.Lock()
		t.hintRequests++
		if request.Header.Get("x-codex-memento-version") != "" {
			t.versioned++
		}
		t.modelSlugs = append(t.modelSlugs, request.Header.Get("x-codex-model-slug"))
		t.mu.Unlock()
		payload, _ := json.Marshal(map[string]any{"text": "Recent notes: checkpoint"})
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

func (t *historyNotesSelectionTransport) Do(request *http.Request) (*http.Response, error) {
	return t.RoundTrip(request)
}

func (t *historyNotesSelectionTransport) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hintRequests = 0
	t.versioned = 0
	t.modelSlugs = nil
}

func (t *historyNotesSelectionTransport) counts() (hintRequests, versioned int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hintRequests, t.versioned
}

func newHistoryNotesSelectionRouter(t *testing.T) (*RuntimeRouter, *historyNotesSelectionTransport) {
	t.Helper()
	clearAuthEnvAppserver(t)
	home := t.TempDir()
	plan := string(auth.PlanPlus)
	if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("chatgpt-token", "account-123", &plan)); err != nil {
		t.Fatalf("Save auth error = %v", err)
	}
	transport := &historyNotesSelectionTransport{}
	router := NewRuntimeRouter(RuntimeServices{
		Config:     config.NewConfigService(home),
		HTTPClient: transport,
	})
	t.Cleanup(func() { _ = router.Close() })
	return router, transport
}

func selectionTestModelInfo() *model.ModelInfo {
	return &model.ModelInfo{
		Slug:           "harness-model",
		ContextWindow:  100_000,
		SupportedInAPI: true,
		ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
			Enabled:                         true,
			UseHistoryNotesExtension:        true,
			HistoryNotesAPIVersion:          config.HarnessV1HistoryNotesAPIVersion,
			ReminderThresholdTokens:         12000,
			ReminderMessageTemplate:         "remaining: {n_remaining}",
			GuidanceMessage:                 "keep notes",
			AutoCompactFallbackPrompt:       "summarize",
			AutoCompactFallbackBufferTokens: 8000,
		}},
	}
}

// TestHistoryNotesToolSelectionAndPreloadAreIndependentLikeRust mirrors Rust
// #70013/#70026: tools.history, tools.notes.enabled, and tools.notes.recent
// select tool registration, history ingestion, and context-window rendering
// independently of features.token_budget.
func TestHistoryNotesToolSelectionAndPreloadAreIndependentLikeRust(t *testing.T) {
	router, transport := newHistoryNotesSelectionRouter(t)
	info := selectionTestModelInfo()
	for _, history := range []bool{false, true} {
		for _, notes := range []bool{false, true} {
			for _, recent := range []string{"none", "names", "content"} {
				name := "history=" + boolName(history) + "/notes=" + boolName(notes) + "/recent=" + recent
				t.Run(name, func(t *testing.T) {
					transport.reset()
					cfg := &config.Config{Values: map[string]any{
						"tools": map[string]any{
							"history": history,
							"notes":   map[string]any{"enabled": notes, "recent": recent},
						},
					}}
					selection := router.historyNotesSelectionForTurn(cfg, nil)
					if selection.History != history || selection.Notes != notes || string(selection.RecentNotes) != recent {
						t.Fatalf("selection = %+v, want history=%v notes=%v recent=%s", selection, history, notes, recent)
					}
					tools := router.historyNotesToolsForTurn(cfg, &turn.TurnStartParams{}, "thread-"+name, info, selection)
					hasHistory, hasNotes := false, false
					for _, executor := range tools {
						name := executor.Spec().Name
						key := name.Key()
						if strings.HasPrefix(key, "history.") {
							hasHistory = true
						}
						if strings.HasPrefix(key, "notes.") {
							hasNotes = true
						}
					}
					if hasHistory != history || hasNotes != notes {
						t.Fatalf("registered history=%v notes=%v, want history=%v notes=%v", hasHistory, hasNotes, history, notes)
					}
					if got := router.historyIngestRequestedForTurn(cfg, nil); got != history {
						t.Fatalf("history_ingest_requested = %v, want %v", got, history)
					}
					budget := &config.TokenBudgetConfig{Enabled: true}
					item := router.contextWindowInputItemForTurn("thread-"+name, cfg, nil, info, budget)
					wantPreload := recent != "none"
					hintRequests, versioned := transport.counts()
					if wantPreload {
						if hintRequests != 1 {
							t.Fatalf("thread_hint requests = %d, want 1", hintRequests)
						}
						wantVersioned := recent == "content"
						if gotVersioned := versioned == 1; gotVersioned != wantVersioned {
							t.Fatalf("versioned hint = %v, want %v", gotVersioned, wantVersioned)
						}
					} else if hintRequests != 0 {
						t.Fatalf("thread_hint requests = %d, want 0", hintRequests)
					}
					object, _ := item.(map[string]any)
					wantToolOutput := history || notes || wantPreload
					if gotToolOutput := object["type"] == "function_call_output"; gotToolOutput != wantToolOutput {
						t.Fatalf("context window tool output = %v, want %v: %#v", gotToolOutput, wantToolOutput, object)
					}
				})
			}
		}
	}
}

// TestHistoryNotesWindowIdentityWithoutTokenBudgetLikeRust mirrors Rust
// #70036: History and Notes still receive a current agent.thread_hint when
// token budgeting is off, but no context window is emitted when all three
// settings are off.
func TestHistoryNotesWindowIdentityWithoutTokenBudgetLikeRust(t *testing.T) {
	router, transport := newHistoryNotesSelectionRouter(t)
	info := selectionTestModelInfo()
	budget := &config.TokenBudgetConfig{Enabled: false}

	enabled := &config.Config{Values: map[string]any{"tools": map[string]any{
		"history": false,
		"notes":   map[string]any{"enabled": false, "recent": "names"},
	}}}
	item := router.contextWindowInputItemForTurn("thread-hint-no-budget", enabled, nil, info, budget)
	object, _ := item.(map[string]any)
	if object["type"] != "function_call_output" || object["namespace"] != "agent" || object["name"] != "thread_hint" {
		t.Fatalf("context window hint without token budget = %#v", item)
	}
	if hintRequests, versioned := transport.counts(); hintRequests != 1 || versioned != 0 {
		t.Fatalf("thread_hint requests/versioned = %d/%d, want 1/0", hintRequests, versioned)
	}
	if item := router.contextWindowInputItemForTurn("thread-disabled-no-budget", &config.Config{Values: map[string]any{}}, nil, info, budget); item != nil {
		t.Fatalf("disabled history/notes emitted a context window without token budget: %#v", item)
	}
}

func selectionTestCatalogPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	catalog, err := json.Marshal(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug:                        "experimental-model",
		DisplayName:                 "Experimental Model",
		Visibility:                  model.VisibilityList,
		SupportedInAPI:              true,
		Priority:                    1,
		ContextWindow:               100_000,
		SupportsExperimentalContext: true,
		ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
			Enabled:                  true,
			UseHistoryNotesExtension: true,
		}},
	}}})
	if err != nil {
		t.Fatalf("marshal model catalog: %v", err)
	}
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, catalog, 0o600); err != nil {
		t.Fatalf("write model catalog: %v", err)
	}
	return path
}

// TestExperimentalContextRespectsTokenBudgetOptOutLikeRust mirrors Rust
// #70026 token_budget::apply_experimental_context: explicit
// features.token_budget=false blocks the experimental activation.
func TestExperimentalContextRespectsTokenBudgetOptOutLikeRust(t *testing.T) {
	router, _ := newHistoryNotesSelectionRouter(t)
	catalogPath := selectionTestCatalogPath(t)
	params := &turn.TurnStartParams{ThreadID: "thread-experimental", Model: "experimental-model"}
	base := func(tokenBudget any) *config.Config {
		features := map[string]any{
			"context_management": map[string]any{"experimental_mode": true, "enabled": true},
		}
		if tokenBudget != nil {
			features["token_budget"] = tokenBudget
		}
		return &config.Config{Values: map[string]any{
			"model":              "experimental-model",
			"model_catalog_json": catalogPath,
			"features":           features,
		}}
	}

	disabled := base(false)
	if router.experimentalContextManagementEligible(disabled, params) {
		t.Fatal("experimental context reactivated an explicit token_budget=false opt-out")
	}
	if got := router.historyNotesSelectionForTurn(disabled, params); got.Enabled() {
		t.Fatalf("explicit token-budget opt-out history/notes = %+v, want disabled", got)
	}

	enabled := base(nil)
	if !router.experimentalContextManagementEligible(enabled, params) {
		t.Fatal("experimental context is not eligible with the expected fixture")
	}
	selection := router.historyNotesSelectionForTurn(enabled, params)
	if !selection.History || !selection.Notes || selection.RecentNotes != config.RecentNotesContent {
		t.Fatalf("experimental context selection = %+v, want history+notes+content", selection)
	}
}

// TestIsolatedGuardianAndTemporaryRequestsDisableHistoryNotesLikeRust mirrors
// Rust #70013: isolated sessions, Guardian reviewers, and temporary TUI
// requests explicitly disable both tools and automatic recent-note preloading.
func TestIsolatedGuardianAndTemporaryRequestsDisableHistoryNotesLikeRust(t *testing.T) {
	parent := &config.Config{Values: map[string]any{"tools": map[string]any{
		"history": true,
		"notes":   map[string]any{"enabled": true, "recent": "content"},
	}}}
	reviewer := guardianReviewerIsolatedConfig(guardianReviewerPrepareInput{
		ParentConfig:  parent,
		ParentModel:   "parent",
		ReviewerModel: "reviewer",
	})
	if got := reviewer.HistoryNotes(); got != (config.HistoryNotesConfig{RecentNotes: config.RecentNotesNone}) {
		t.Fatalf("Guardian reviewer HistoryNotes() = %+v, want all disabled", got)
	}

	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC()
	record := &session.Record{
		ID:        session.ThreadID("thread-isolated-history"),
		SessionID: "thread-isolated-history",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD: t.TempDir(),
			Extra: map[string]any{
				threadStartIsolatedDynamicToolsExtraKey: true,
			},
		},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	params := &turn.TurnStartParams{
		ThreadID: string(record.ID),
		Config: map[string]any{"tools": map[string]any{
			"history": true,
			"notes":   map[string]any{"enabled": true, "recent": "content"},
		}},
	}
	cfg, err := router.effectiveConfigForTurn(params)
	if err != nil {
		t.Fatalf("effectiveConfigForTurn() error = %v", err)
	}
	if got := cfg.HistoryNotes(); got != (config.HistoryNotesConfig{RecentNotes: config.RecentNotesNone}) {
		t.Fatalf("isolated session HistoryNotes() = %+v, want all disabled", got)
	}
}

// TestModelTokenBudgetGuidanceOmittedWhenHistoryDisabledLikeRust mirrors Rust
// #70026 world_state.rs: model-provided recovery guidance is omitted when model
// token-budget defaults are used and tools.history is disabled. Custom guidance
// remains intact.
func TestModelTokenBudgetGuidanceOmittedWhenHistoryDisabledLikeRust(t *testing.T) {
	disabled := &config.Config{Values: map[string]any{"tools": map[string]any{"history": false}}}
	if modelTokenBudgetGuidanceAllowed(true, disabled) {
		t.Fatal("model guidance allowed with tools.history=false")
	}
	if !modelTokenBudgetGuidanceAllowed(false, disabled) {
		t.Fatal("custom guidance was dropped with tools.history=false")
	}
	if !modelTokenBudgetGuidanceAllowed(true, &config.Config{Values: map[string]any{}}) {
		t.Fatal("model guidance dropped when tools.history is omitted")
	}
}

func boolName(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
