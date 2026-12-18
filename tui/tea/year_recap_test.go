package tea

import (
	bubbletea "charm.land/bubbletea/v2"
	"strings"
	"testing"
	"time"

	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
	"codex_go/tui/recap"
)

func TestYearRecapUsageEntryAndSeasonalBoundary(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always"})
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
}

func TestYearRecapLoadsEligibleHistoryIntoPlayer(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30, HasChatGPTAccount: true, AlternateScreenMode: "always"})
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
	if view := model.View(); !view.AltScreen || !strings.Contains(view.Content, "") {
		t.Fatalf("recap view = %#v", view)
	}
}
