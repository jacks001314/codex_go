package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/model"
	"codex_go/tool"
	"codex_go/turn"
)

// TestHistoryNotesCodeModeOptInExposureLikeRust covers Rust #69018: a model
// whose token budget sets `history_notes_tools_in_code_mode` moves the hosted
// history and notes tools off the direct model surface and into Code Mode.
func TestHistoryNotesCodeModeOptInExposureLikeRust(t *testing.T) {
	clearAuthEnvAppserver(t)
	const historyToolName = "history.list_windows"
	for _, tc := range []struct {
		name        string
		codeMode    bool
		want        tool.Exposure
		wantVisible bool
	}{
		{name: "default direct", codeMode: false, want: tool.ExposureDirectModelOnly, wantVisible: true},
		{name: "model opts in to Code Mode", codeMode: true, want: tool.ExposureCodeModeOnly, wantVisible: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			catalog, err := json.Marshal(model.ModelsResponse{Models: []model.ModelInfo{{
				Slug:           "notes-step-model",
				DisplayName:    "Notes Step Model",
				Visibility:     model.VisibilityList,
				SupportedInAPI: true,
				Priority:       1,
				ModelMessages: &model.ModelMessages{TokenBudget: &model.ModelTokenBudgetConfig{
					Enabled:                         true,
					UseHistoryNotesExtension:        true,
					HistoryNotesToolsInCodeMode:     tc.codeMode,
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
			router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
			t.Cleanup(func() { _ = router.Close() })
			params := &turn.TurnStartParams{
				ThreadID: "thread-notes-code-mode",
				Model:    "notes-step-model",
				Config: map[string]any{
					"model_catalog_json": catalogPath,
					"features": map[string]any{"token_budget": map[string]any{
						"enabled": true, "use_history_notes_extension": true,
					}},
				},
			}
			toolRouter, err := router.toolRouterForTurn(dir, params, "turn-notes-code-mode")
			if err != nil {
				t.Fatalf("toolRouterForTurn() error = %v", err)
			}
			spec, ok := toolRouter.Registry().Spec(tool.NamespacedName("history", "list_windows"))
			if !ok {
				t.Fatalf("history notes tools are not registered for the turn")
			}
			if spec.Exposure != tc.want {
				t.Fatalf("exposure = %q, want %q", spec.Exposure, tc.want)
			}
			visible := toolSpecKeySetForTest(toolRouter.ModelVisibleSpecs())
			if visible[historyToolName] != tc.wantVisible {
				t.Fatalf("model-visible specs include %s = %v, want %v", historyToolName, visible[historyToolName], tc.wantVisible)
			}
		})
	}
}
