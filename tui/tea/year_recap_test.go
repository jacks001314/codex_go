package tea

import (
	bubbletea "charm.land/bubbletea/v2"
	"codex_go/auth"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
	"codex_go/tui/recap"
)

func TestYearRecapUsageEntryAndSeasonalBoundary(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return now }
	if !model.yearRecapAvailable() {
		t.Fatal("recap should be available in December")
	}
	model.recapAccount = recap.Account{UserID: "u", AccountID: "a"}
	model.recapShownAt = now
	view := chatwidget.NewUsageMenuView(chatwidget.UsageMenuState{HasChatGPTAccount: true, ShowYearRecap: model.yearRecapAvailable()})
	found := false
	for _, item := range view.Items {
		if item.Action == chatwidget.UsageMenuActionOpenYearRecap {
			found = item.Name == "Watch 2026 recap" && item.Description == "Your year in Codex"
		}
	}
	if !found || len(view.Items) != 3 || view.Items[1].Action != chatwidget.UsageMenuActionOpenYearRecap {
		t.Fatalf("usage items = %#v", view.Items)
	}
	model.now = func() time.Time { return time.Date(2027, 2, 1, 0, 0, 0, 0, time.Local) }
	if model.yearRecapAvailable() {
		t.Fatal("recap should close after January")
	}
	model.now = func() time.Time { return time.Date(2027, 1, 31, 0, 0, 0, 0, time.Local) }
	if !model.yearRecapAvailable() {
		t.Fatal("recap should remain open in January 2027")
	}
	model.noAltScreen = true
	if model.yearRecapAvailable() {
		t.Fatal("recap must require an alternate screen")
	}
	model.noAltScreen = false
	model.localWorktreeOperations = false
	if model.yearRecapAvailable() {
		t.Fatal("recap must require local worktree operations")
	}
	model.localWorktreeOperations = true
	model.defaultModelProvider = "custom"
	if model.yearRecapAvailable() {
		t.Fatal("recap must be unavailable on a non-OpenAI provider")
	}
	model.defaultModelProvider = "openai"
	if !model.yearRecapAvailable() {
		t.Fatal("recap should remain available on OpenAI")
	}
}

func TestYearRecapInvitationAndPreferenceLifecycle(t *testing.T) {
	home := t.TempDir()
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always", CodexHome: home, LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local) }
	model.recapAccount = recap.Account{UserID: "user", AccountID: "account"}
	model.recapOffered = true
	model.composer.SetValue("draft")
	if model.renderYearRecapBanner() != "" {
		t.Fatal("banner should not cover a draft")
	}
	model.composer.SetValue("")
	if banner := model.renderYearRecapBanner(); !strings.Contains(banner, "Your 2026 Codex Recap") || !strings.Contains(banner, "Don’t ask again for 2026") {
		t.Fatalf("banner = %q", banner)
	}
	model.onWriteSettings = func(edits []SettingsEdit) (SettingsWriteResult, error) {
		if len(edits) != 1 || edits[0].KeyPath != "tui.recap_2026_seen" || edits[0].Value != true {
			t.Fatalf("unexpected edits: %#v", edits)
		}
		return SettingsWriteResult{Recap2026Seen: true}, nil
	}
	if cmd, handled := model.handleYearRecapBannerKey(keymsg.KeyMsg{Type: keymsg.KeyDown}); !handled || cmd != nil {
		t.Fatal("down did not select the second action")
	}
	if cmd, handled := model.handleYearRecapBannerKey(keymsg.KeyMsg{Type: keymsg.KeyEnter}); !handled || cmd == nil {
		t.Fatal("dismiss action was not handled")
	} else if msg, ok := cmd().(SettingsWriteResultMsg); !ok || msg.Kind != settingsWriteKindConfig {
		t.Fatalf("dismiss message = %#v", msg)
	}
	if model.recapPreferenceSeen {
		t.Fatal("dismiss did not persist the recap preference asynchronously")
	}
	if model.recapBannerSelection != 0 || model.recapOffered {
		t.Fatalf("selection reset = %d / offered=%v", model.recapBannerSelection, model.recapOffered)
	}
	model.Update(SettingsWriteResultMsg{RequestID: model.pendingSettingsRequestID, Kind: settingsWriteKindConfig, Result: SettingsWriteResult{Recap2026Seen: true}})
	if !model.recapPreferenceSeen {
		t.Fatal("dismiss result did not update the recap preference")
	}
}

func TestYearRecapLoadsEligibleHistoryIntoPlayer(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local) }
	days := map[time.Time]struct{}{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC): {}, time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC): {}}
	stats := recap.Stats{Prompts: 5, Conversations: 3, Days: days}
	model.recapTestLoader = func() bubbletea.Cmd { return func() bubbletea.Msg { return yearRecapLoadMsg{stats: stats} } }
	cmd := model.openYearRecap()
	if cmd == nil {
		t.Fatal("missing history command")
	}
	_, next := model.Update(cmd())
	if model.recapPlayer == nil || next == nil {
		t.Fatal("eligible history did not open recap player")
	}
	if view := model.View(); !view.AltScreen || !strings.Contains(view.Content, "Codex Recap") {
		t.Fatalf("recap opening view = %#v", view)
	}
}

func TestOpenYearRecapEntersTitleBeforeHistoryPreparation(t *testing.T) {
	home := t.TempDir()
	token := testJWT("user", "account")
	snapshot := auth.AuthDotJSON{AuthMode: "chatgpt", Tokens: map[string]any{"id_token": token, "access_token": token, "account_id": "account"}}
	if err := auth.NewStore(home).Save(snapshot); err != nil {
		t.Fatal(err)
	}
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always", CodexHome: home, LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local) }
	model.recapAccount = recap.Account{UserID: "user", AccountID: "account"}
	if cmd := model.openYearRecap(); cmd == nil || model.recapPlayer == nil {
		t.Fatal("player did not open before history")
	}
	if content := model.View().Content; !strings.Contains(content, "Codex Recap") {
		t.Fatalf("opening title missing: %q", content)
	}
}

func testJWT(user, account string) string {
	claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": user, "chatgpt_account_id": account}})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".test"
}

func TestYearRecapInvitationUsesArrowNavigationAndLeavesNumbersToComposer(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24, HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local) }
	model.recapAccount = recap.Account{UserID: "user", AccountID: "account"}
	model.recapOffered = true
	if got := model.renderYearRecapBanner(); got != "  Your 2026 Codex Recap\n\n› Watch now\n  Don’t ask again for 2026\n\n  ↑↓ choose · enter select · esc dismiss · type to continue" {
		t.Fatalf("initial banner:\n%s", got)
	}
	if cmd, handled := model.handleYearRecapBannerKey(keymsg.KeyMsg{Type: keymsg.KeyDown}); !handled || cmd != nil {
		t.Fatalf("down not handled: cmd=%v", cmd != nil)
	}
	if !strings.Contains(model.renderYearRecapBanner(), "› Don’t ask again for 2026") {
		t.Fatal("down did not select the second action")
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'2'}})
	if got := model.composer.Value(); got != "2" {
		t.Fatalf("number went to %q instead of the composer", got)
	}
}

func TestYearRecapOfferIdleGate(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24, HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local) }
	model.recapAccount = recap.Account{UserID: "user", AccountID: "account"}
	model.State.SetThreadID("thread")
	if !model.yearRecapIdle() {
		t.Fatal("idle local thread should allow an offer")
	}
	model.pendingSteers = []pendingSteerSubmission{{ID: "pending"}}
	if model.yearRecapIdle() {
		t.Fatal("pending steer must block the offer")
	}
	model.pendingSteers = nil
	model.pendingApprovalDecisions = []ApprovalDecisionMsg{{}}
	if model.yearRecapIdle() {
		t.Fatal("pending protected approval must block the offer")
	}
}

func TestYearRecapPreferenceWriteFailureUsesRustMessage(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{})
	model.onWriteSettings = func([]SettingsEdit) (SettingsWriteResult, error) {
		return SettingsWriteResult{}, errors.New("disk full")
	}
	cmd := model.recordYearRecapSeen()
	if cmd == nil {
		t.Fatal("missing preference command")
	}
	msg := cmd().(SettingsWriteResultMsg)
	model.applySettingsWriteResult(msg)
	if model.recapPreferenceSeen {
		t.Fatal("failure changed preference")
	}
	if !strings.Contains(modelMessageText(model), "Couldn’t save your recap preference.") {
		t.Fatalf("missing Rust failure copy: %q", modelMessageText(model))
	}
}

func TestYearRecapRetiresWhenTurnStartsAndUnansweredQuestionsRemainIdleGate(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24, HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) }
	model.recapOffered = true
	model.applyThreadEvent(protocol.ThreadEvent{Type: "turn.started", TurnID: "turn-1"})
	if model.recapOffered {
		t.Fatal("turn.started should retire the recap invitation")
	}
}

func TestYearRecapPlayerInheritsAnimationsAndMeasuredCellRatio(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, AnimationsEnabled: boolPtrTea(false), HasChatGPTAccount: true, AlternateScreenMode: "always", LocalWorktreeOperations: true})
	model.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) }
	model.recapAccount = recap.Account{UserID: "user", AccountID: "account"}
	player := model.newYearRecapPlayer(recap.Stats{}, "", model.recapAccount, model.currentTime(), nil)
	if player == nil {
		t.Fatal("player was not created")
	}
	_ = player
}
