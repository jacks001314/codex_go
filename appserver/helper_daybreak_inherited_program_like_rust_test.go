package appserver

import (
	"path/filepath"
	"testing"

	"codex_go/auth"
	modelpkg "codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// helperDaybreakParentRouter builds an enrolled root thread with a saved
// Daybreak choice, so a spawned helper inherits that intent.
func helperDaybreakParentRouter(t *testing.T, choice bool) (*RuntimeRouter, string) {
	t.Helper()
	home := t.TempDir()
	writeDaybreakPropagationConfig(t, home, daybreakPropagationFeatureOn)
	router := newDaybreakPropagationRouter(t, home, session.NewStore(filepath.Join(home, "sessions")))
	router.requireAccount().ApplyAuthSnapshot(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token":    "token-1",
			"chatgpt_user_id": "user-1",
			"account_id":      "account-1",
		},
	})
	started := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if started.Error != nil {
		t.Fatalf("thread start error: %+v", started.Error)
	}
	threadID := started.Result.(*ThreadStartResponse).Thread.ID
	update := router.Handle(requestWithParams(t, IntID(2), MethodThreadMetadataUpdate, ThreadMetadataUpdateParams{
		ThreadID:        threadID,
		DaybreakEnabled: &choice,
	}))
	if update.Error != nil {
		t.Fatalf("thread metadata update error: %+v", update.Error)
	}
	return router, threadID
}

// Rust #67965: a helper that inherits the parent's saved choice keeps the
// account-bound program the parent resolved when its own model carries no
// catalog metadata, and the program is not an explicit turn override.
func TestNestedHelperKeepsInheritedProgramWithoutCatalogMetadataLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		saved  bool
		choice modelpkg.SavedDaybreakChoice
		want   modelpkg.CyberAccessProgram
	}{
		{name: "daybreak", saved: true, choice: modelpkg.SavedDaybreakChoiceOn, want: modelpkg.CyberAccessProgramDaybreakBlue},
		{name: "standard", saved: false, choice: modelpkg.SavedDaybreakChoiceOff, want: modelpkg.CyberAccessProgramStandard},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			router, parentID := helperDaybreakParentRouter(t, testCase.saved)
			// The parent turn resolved its program from the saved intent; the turn
			// request selected nothing explicitly.
			params := &turn.TurnStartParams{ThreadID: parentID, CWD: t.TempDir(), CoreCyberAccessProgram: string(testCase.want)}
			if err := router.threads.RegisterTurn(parentID, "turn-parent", nil, 0, params); err != nil {
				t.Fatalf("register turn: %v", err)
			}
			controller := &runtimeAgentController{router: router, parentID: parentID, cyberAccessProgram: string(testCase.want)}
			if err := controller.recordSpawnHelperDaybreakIntent("helper"); err != nil {
				t.Fatalf("record intent: %v", err)
			}
			intent, ok := router.helperDaybreakIntentFor("helper")
			if !ok || !intent.parentBound {
				t.Fatalf("intent = %#v, want a parent-bound inherited program", intent)
			}
			record := &session.Record{Metadata: session.Metadata{Model: "uncatalogued-helper", ModelProvider: modelpkg.OpenAIProviderID}}
			got, err := controller.resolveHelperDaybreakProgram("helper", record)
			if err != nil || got != string(testCase.want) {
				t.Fatalf("helper program = %q, %v; want %q", got, err, testCase.want)
			}
			// The program travels as the inherited core value, so the helper's turn
			// keeps no explicit selection of its own.
			if inherited := appCyberAccessProgramForTurn(&turn.TurnStartParams{CoreCyberAccessProgram: got}, modelpkg.OpenAIProviderID); inherited != string(testCase.want) {
				t.Fatalf("inherited program = %q, want %q", inherited, testCase.want)
			}
			if explicit := appCyberAccessProgramForTurn(&turn.TurnStartParams{CyberAccessProgram: nil}, modelpkg.OpenAIProviderID); explicit != "" {
				t.Fatalf("explicit program = %q, want none", explicit)
			}

			// A local choice on the helper stops the fallback. Off must send
			// Standard explicitly even when the model has no catalog metadata.
			local := !testCase.saved
			record.Metadata.DaybreakEnabled = &local
			wantAfterLocal := ""
			if !local {
				wantAfterLocal = string(modelpkg.CyberAccessProgramStandard)
			}
			if got, err := controller.resolveHelperDaybreakProgram("helper", record); err != nil || got != wantAfterLocal {
				t.Fatalf("program after a local choice = %q, %v; want %q", got, err, wantAfterLocal)
			}
		})
	}
}

// Rust #67965: an explicit program on the parent turn is turn-scoped, so it is
// not reused as the helper's fallback.
func TestExplicitParentProgramIsNotInheritedAsFallbackLikeRust(t *testing.T) {
	router, parentID := helperDaybreakParentRouter(t, true)
	explicit := turn.CyberAccessProgramDaybreakBlue
	params := &turn.TurnStartParams{ThreadID: parentID, CWD: t.TempDir(), CyberAccessProgram: &explicit}
	if err := router.threads.RegisterTurn(parentID, "turn-parent", nil, 0, params); err != nil {
		t.Fatalf("register turn: %v", err)
	}
	controller := &runtimeAgentController{router: router, parentID: parentID, cyberAccessProgram: string(modelpkg.CyberAccessProgramDaybreakBlue)}
	if err := controller.recordSpawnHelperDaybreakIntent("helper"); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	if intent, _ := router.helperDaybreakIntentFor("helper"); intent.parentBound {
		t.Fatalf("explicit parent program was marked as inherited: %#v", intent)
	}
	record := &session.Record{Metadata: session.Metadata{Model: "uncatalogued-helper", ModelProvider: modelpkg.OpenAIProviderID}}
	if got, err := controller.resolveHelperDaybreakProgram("helper", record); err != nil || got != "" {
		t.Fatalf("helper program = %q, %v; want none", got, err)
	}
}
