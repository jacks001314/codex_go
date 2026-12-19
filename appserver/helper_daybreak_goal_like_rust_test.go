package appserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
	modelpkg "codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

const daybreakGoalCatalog = `{"models":[{"slug":"goal-model","display_name":"Goal Model","priority":0,"visibility":"list","supported_in_api":true,"context_window":200000,"default_reasoning_level":"medium","supported_reasoning_levels":["low","medium","high"],"available_access_programs":{"cyber":["daybreak_blue","standard"]}}]}`
const forcedDaybreakGoalCatalog = `{"models":[{"slug":"goal-model","display_name":"Goal Model","priority":0,"visibility":"list","supported_in_api":true,"context_window":200000,"default_reasoning_level":"medium","supported_reasoning_levels":["low","medium","high"],"available_access_programs":{"cyber":["daybreak_blue"]}}]}`

func goalDaybreakTestRouter(t *testing.T, saved *bool, modelID string) (*RuntimeRouter, string, string) {
	return goalDaybreakTestRouterWithCatalog(t, saved, modelID, daybreakGoalCatalog)
}

func goalDaybreakTestRouterWithCatalog(t *testing.T, saved *bool, modelID, catalog string) (*RuntimeRouter, string, string) {
	t.Helper()
	home := t.TempDir()
	catalogPath := filepath.Join(home, "catalog.json")
	if err := os.WriteFile(catalogPath, []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "model_catalog_json = \"" + strings.ReplaceAll(catalogPath, `\`, `\\`) + "\"\n" + daybreakPropagationFeatureOn
	if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := newDaybreakPropagationRouter(t, home, store)
	router.requireAccount().ApplyAuthSnapshot(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token":    "token-1",
			"chatgpt_user_id": "user-1",
			"account_id":      "account-1",
		},
	})
	now := time.Now().UTC()
	record := &session.Record{
		ID: "goal-daybreak-thread", SessionID: "goal-daybreak-thread", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: home, Model: modelID, ModelProvider: modelpkg.OpenAIProviderID, DaybreakEnabled: saved},
	}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	router.requireThreadStatus().UpsertThread(string(record.ID), false)
	return router, string(record.ID), modelID
}

func TestUnenrolledGoalThreadPropagatesChoiceToHelperLikeRust(t *testing.T) {
	off := false
	router, threadID, _ := goalDaybreakTestRouter(t, &off, "goal-model")
	params := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: "goal-model"}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	if router.daybreakProgramPropagationEnrolled(threadID) {
		t.Fatal("fixture unexpectedly enrolled the thread")
	}
	if err := router.threads.RegisterTurn(threadID, "goal-turn", nil, 0, params); err != nil {
		t.Fatal(err)
	}
	router.threads.UpdateTurn(threadID, "goal-turn", func(active *activeRuntimeTurn) {
		copy := *resolved
		active.DaybreakResolution = &copy
	})
	controller := &runtimeAgentController{router: router, parentID: threadID, parentTurnID: "goal-turn", cyberAccessProgram: params.CoreCyberAccessProgram}
	if !controller.helperDaybreakPropagationEnabled() {
		t.Fatal("goal turn on an unenrolled thread did not enable helper propagation")
	}
	if err := controller.recordSpawnHelperDaybreakIntent("helper"); err != nil {
		t.Fatal(err)
	}
	intent, ok := router.helperDaybreakIntentFor("helper")
	if !ok || intent.inherited != string(modelpkg.CyberAccessProgramStandard) || !intent.parentBound {
		t.Fatalf("helper intent = %#v, ok=%v", intent, ok)
	}
}

func TestAutomaticGoalResolvesCurrentSavedDaybreakLikeRust(t *testing.T) {
	off := false
	router, threadID, modelID := goalDaybreakTestRouter(t, &off, "goal-model")
	params := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: modelID}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == nil || resolved.choice != modelpkg.SavedDaybreakChoiceOff || params.CoreCyberAccessProgram != string(modelpkg.CyberAccessProgramStandard) {
		t.Fatalf("goal resolution = %#v, core program = %q", resolved, params.CoreCyberAccessProgram)
	}
	if params.CyberAccessProgram != nil {
		t.Fatal("automatic goal turned its saved choice into an explicit override")
	}

	// Change the persisted choice without restarting the router: the next
	// continuation reads it again.
	on := true
	record, err := router.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil {
		t.Fatal(err)
	}
	record.Metadata.DaybreakEnabled = &on
	if err := router.services.ThreadRouter.store.Save(record); err != nil {
		t.Fatal(err)
	}
	params = &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: modelID}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	if _, err := router.resolveGoalDaybreakTurn(params); err != nil {
		t.Fatal(err)
	}
	if params.CoreCyberAccessProgram != string(modelpkg.CyberAccessProgramDaybreakBlue) || params.CyberAccessProgram != nil {
		t.Fatalf("second goal program = %q, explicit = %#v", params.CoreCyberAccessProgram, params.CyberAccessProgram)
	}

	cold := newDaybreakPropagationRouter(t, router.services.Config.CodexHome(), router.services.ThreadRouter.store)
	cold.requireAccount().ApplyAuthSnapshot(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token":    "token-1",
			"chatgpt_user_id": "user-1",
			"account_id":      "account-1",
		},
	})
	cold.requireThreadStatus().UpsertThread(threadID, false)
	coldParams := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: modelID}
	if err := cold.prepareTurnStartParams(coldParams); err != nil {
		t.Fatal(err)
	}
	if _, err := cold.resolveGoalDaybreakTurn(coldParams); err != nil {
		t.Fatal(err)
	}
	if coldParams.CoreCyberAccessProgram != string(modelpkg.CyberAccessProgramDaybreakBlue) {
		t.Fatalf("cold goal program = %q", coldParams.CoreCyberAccessProgram)
	}
}

func TestGoalDaybreakUnsetLeavesSelectionToServerLikeRust(t *testing.T) {
	router, threadID, modelID := goalDaybreakTestRouter(t, nil, "goal-model")
	params := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: modelID}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == nil || resolved.choice != modelpkg.SavedDaybreakChoiceUnset || params.CoreCyberAccessProgram != "" {
		t.Fatalf("unset resolution = %#v, program = %q", resolved, params.CoreCyberAccessProgram)
	}
}

func TestGoalDaybreakDisabledFeatureLeavesSelectionAloneLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\ndaybreak_program_propagation = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := newDaybreakPropagationRouter(t, home, store)
	on := true
	now := time.Now().UTC()
	record := &session.Record{ID: "goal-disabled", SessionID: "goal-disabled", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: home, Model: "goal-model", ModelProvider: modelpkg.OpenAIProviderID, DaybreakEnabled: &on}}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	router.requireThreadStatus().UpsertThread(string(record.ID), false)
	params := &turn.TurnStartParams{ThreadID: string(record.ID), TurnTrigger: "goal", Model: "goal-model"}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil || resolved != nil || params.CoreCyberAccessProgram != "" {
		t.Fatalf("disabled feature resolution = %#v, program = %q, err = %v", resolved, params.CoreCyberAccessProgram, err)
	}
}

func TestForcedDaybreakGoalDoesNotPersistOverrideLikeRust(t *testing.T) {
	off := false
	router, threadID, _ := goalDaybreakTestRouterWithCatalog(t, &off, "goal-model", forcedDaybreakGoalCatalog)
	params := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: "goal-model"}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == nil || resolved.choice != modelpkg.SavedDaybreakChoiceOn || params.CoreCyberAccessProgram != string(modelpkg.CyberAccessProgramDaybreakBlue) || params.CyberAccessProgram != nil {
		t.Fatalf("forced resolution = %#v, explicit = %#v", resolved, params.CyberAccessProgram)
	}
	record, err := router.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if record.Metadata.DaybreakEnabled == nil || *record.Metadata.DaybreakEnabled {
		t.Fatalf("goal changed saved Daybreak preference: %#v", record.Metadata.DaybreakEnabled)
	}
}

func TestGoalDaybreakResolutionIsTurnScopedForSpawnedHelper(t *testing.T) {
	off := false
	router, threadID, _ := goalDaybreakTestRouter(t, &off, "goal-model")
	params := &turn.TurnStartParams{ThreadID: threadID, TurnTrigger: "goal", Model: "goal-model"}
	if err := router.prepareTurnStartParams(params); err != nil {
		t.Fatal(err)
	}
	resolved, err := router.resolveGoalDaybreakTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := router.threads.RegisterTurn(threadID, "goal-turn", nil, 0, params); err != nil {
		t.Fatal(err)
	}
	router.threads.UpdateTurn(threadID, "goal-turn", func(active *activeRuntimeTurn) {
		copy := *resolved
		active.DaybreakResolution = &copy
	})
	controller := &runtimeAgentController{router: router, parentID: threadID, parentTurnID: "goal-turn", cyberAccessProgram: params.CoreCyberAccessProgram}
	if err := controller.recordSpawnHelperDaybreakIntent("goal-helper"); err != nil {
		t.Fatal(err)
	}
	intent, ok := router.helperDaybreakIntentFor("goal-helper")
	if !ok || intent.choice != modelpkg.SavedDaybreakChoiceOff || intent.inherited != string(modelpkg.CyberAccessProgramStandard) || !intent.parentBound {
		t.Fatalf("helper intent = %#v, ok=%v", intent, ok)
	}
	if got, err := controller.resolveHelperDaybreakProgram("goal-helper", &session.Record{Metadata: session.Metadata{Model: "goal-model", ModelProvider: modelpkg.OpenAIProviderID}}); err != nil || got != string(modelpkg.CyberAccessProgramStandard) {
		t.Fatalf("helper program = %q, %v", got, err)
	}
	if got, err := (&runtimeAgentController{router: router, parentID: threadID, parentTurnID: "foreground-turn"}).resolveHelperDaybreakProgram("other", &session.Record{Metadata: session.Metadata{Model: "goal-model", ModelProvider: modelpkg.OpenAIProviderID}}); err != nil || got != "" {
		t.Fatalf("unrelated helper received goal choice: %q, %v", got, err)
	}
}

func TestAPIKeyCanOwnGoalDaybreakChoiceWhenEnabledLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := newDaybreakPropagationRouter(t, home, store)
	router.requireAccount().ApplyAuthSnapshot(&auth.AuthDotJSON{AuthMode: "api-key", OpenAIAPIKey: "sk-test"})
	router.services.Config = config.NewConfigService(home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\ndaybreak_program_propagation = true\napi_key_cyber_access_programs = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, ok := router.helperDaybreakOwnerForParams(&turn.TurnStartParams{ThreadID: "thread-api-key"})
	if !ok || owner == "" || strings.Contains(owner, "sk-test") {
		t.Fatalf("api-key owner = %q, %v", owner, ok)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\ndaybreak_program_propagation = true\napi_key_cyber_access_programs = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := router.helperDaybreakOwnerForParams(&turn.TurnStartParams{ThreadID: "thread-api-key"}); ok {
		t.Fatal("API key qualified while api_key_cyber_access_programs was disabled")
	}
}
