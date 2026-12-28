package tea

import (
	"fmt"
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
)

func TestViewNavigationHistoryLikeRust(t *testing.T) {
	n := newViewNavigation()
	if _, _, ok := n.next(viewNavigationBack); ok {
		t.Fatal("empty history has a back target")
	}
	for i := 0; i < maxViewNavigationVisits+5; i++ {
		n.visit(viewNavigationDestination{kind: viewDestinationConversation, root: "root", focused: fmt.Sprintf("t%d", i)})
	}
	if len(n.visits) != maxViewNavigationVisits || n.cursor != maxViewNavigationVisits-1 {
		t.Fatalf("history after 105 visits = len %d cursor %d", len(n.visits), n.cursor)
	}
	if n.visits[0].focused != "t5" || n.visits[len(n.visits)-1].focused != "t104" {
		t.Fatalf("history bounds = %q..%q", n.visits[0].focused, n.visits[len(n.visits)-1].focused)
	}
	n.visit(n.visits[n.cursor])
	if len(n.visits) != maxViewNavigationVisits {
		t.Fatalf("duplicate visit changed length to %d", len(n.visits))
	}
	n.cursor = 50
	n.visit(viewNavigationDestination{kind: viewDestinationConversation, focused: "branch"})
	if len(n.visits) != 52 || n.cursor != 51 || n.visits[51].focused != "branch" {
		t.Fatalf("branch = len %d cursor %d last %q", len(n.visits), n.cursor, n.visits[len(n.visits)-1].focused)
	}
	idx, dest, ok := n.next(viewNavigationBack)
	if !ok || idx != 50 || dest.focused != "t55" {
		t.Fatalf("back after branch = %d %q %v", idx, dest.focused, ok)
	}
	n.arrive(idx, dest)
	if n.cursor != 50 {
		t.Fatalf("arrive same cursor = %d, want 50", n.cursor)
	}
	n.cursor = 50
	n.arrive(50, viewNavigationDestination{kind: viewDestinationConversation, focused: "replaced"})
	if len(n.visits) != 53 || n.cursor != 50 || n.visits[50].focused != "replaced" {
		t.Fatalf("arrive replacement = len %d cursor %d visit %q", len(n.visits), n.cursor, n.visits[50].focused)
	}
	n.forget(10)
	if n.cursor != 49 {
		t.Fatalf("forget before cursor = %d, want 49", n.cursor)
	}
	n.forget(49)
	if n.cursor != 49 {
		t.Fatalf("forget at cursor = %d, want 49", n.cursor)
	}
}

func TestViewNavigationHistoryArrivalCapLikeRust(t *testing.T) {
	n := newViewNavigation()
	for i := 0; i < maxViewNavigationVisits; i++ {
		n.visit(viewNavigationDestination{kind: viewDestinationConversation, focused: fmt.Sprintf("v%d", i)})
	}
	// Replace index 99 with a different arrival while cursor is 99: Rust
	// inserts at cursor, then drops index 0 because the cap was exceeded.
	n.arrive(99, viewNavigationDestination{kind: viewDestinationConversation, focused: "x"})
	if len(n.visits) != maxViewNavigationVisits {
		t.Fatalf("cap after arrive = %d", len(n.visits))
	}
	if n.visits[98].focused != "x" || n.visits[len(n.visits)-1].focused != "v99" {
		t.Fatalf("arrive cap bounds = %q..%q at 98 %q", n.visits[0].focused, n.visits[len(n.visits)-1].focused, n.visits[98].focused)
	}
	// An arrival near the start drops the tail instead of shifting the head.
	n = newViewNavigation()
	for i := 0; i < maxViewNavigationVisits; i++ {
		n.visit(viewNavigationDestination{kind: viewDestinationConversation, focused: fmt.Sprintf("v%d", i)})
	}
	n.cursor = 10
	n.arrive(10, viewNavigationDestination{kind: viewDestinationConversation, focused: "early"})
	if len(n.visits) != maxViewNavigationVisits || n.visits[0].focused != "v0" || n.visits[len(n.visits)-1].focused != "v98" || n.visits[10].focused != "early" {
		t.Fatalf("early arrive bounds = len %d first %q last %q at10 %q", len(n.visits), n.visits[0].focused, n.visits[len(n.visits)-1].focused, n.visits[10].focused)
	}
}

func testViewNavigationModel(t *testing.T, switchFn func(string) (AgentThreadSwitchResponse, error)) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("a")
	model := NewModel(state, Options{
		Width:         120,
		Height:        24,
		OnSwitchAgent: switchFn,
		OnAgentsOverviewRefresh: func(string) ([]agentsoverview.Row, error) {
			return agentsOverviewTestRows(), nil
		},
	})
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	model.recordMainView()
	return model
}

func altH() keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'h'}, Alt: true}
}
func altL() keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'l'}, Alt: true}
}

func TestViewNavigationConversationAndCommandCenterLikeRust(t *testing.T) {
	model := testViewNavigationModel(t, func(threadID string) (AgentThreadSwitchResponse, error) {
		return AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: threadID}, Status: "idle"}, nil
	})
	if _, ok := model.mainNavigationDestination(); !ok || model.currentThreadID() != "a" {
		t.Fatalf("initial destination = %q", model.currentThreadID())
	}
	// A transient modal is not a main view and does not rewrite history.
	model.modal = &modalState{}
	model.recordMainView()
	if len(model.viewNavigation.visits) != 1 {
		t.Fatalf("modal recorded a visit: %d", len(model.viewNavigation.visits))
	}
	model.modal = nil

	// Open Command Center through its normal opener and record its root.
	model.applyAgentsCommand()
	model.recordMainView()
	if model.agentsOverview == nil {
		t.Fatal("Command Center did not open")
	}
	updated, _ := model.Update(altH())
	model = updated.(*Model)
	if model.agentsOverview != nil {
		t.Fatal("Alt+h did not return to the conversation")
	}
	updated, _ = model.Update(altL())
	model = updated.(*Model)
	if model.agentsOverview == nil {
		t.Fatal("Alt+l did not move forward to Command Center")
	}
	// Opening a different main view after back clears forward history.
	model.closeAgentsOverview()
	model.recordMainView()
	if len(model.viewNavigation.visits) == 0 {
		t.Fatal("conversation visit missing")
	}
	updated, _ = model.Update(altL())
	model = updated.(*Model)
	if model.agentsOverview != nil {
		t.Fatal("forward should have been cleared by a new visit")
	}
}

func TestViewNavigationNestedCommandCenterInputBlockedLikeRust(t *testing.T) {
	model := newAgentsOverviewDockModel(t, 120)
	model.recordMainView()
	model.agentsOverview.State.Searching = true
	if model.allowsViewNavigation() {
		t.Fatal("nested search input must block view navigation")
	}
	if model.requestViewNavigation("alt-h") {
		t.Fatal("back should be rejected while search owns keys")
	}
	model.agentsOverview.State.Searching = false
	if !model.requestViewNavigation("alt-h") {
		t.Fatal("back should be accepted after nested input ends")
	}
}

func TestViewNavigationDockFocusRoundTripLikeRust(t *testing.T) {
	model := newAgentsOverviewDockModel(t, 120)
	// Record the docked conversation, then the root Command Center.
	model.recordMainView()
	if model.agentsOverviewDockFocus != agentsOverviewDockCenter {
		t.Fatalf("initial dock focus = %q", model.agentsOverviewDockFocus)
	}
	// The dock model was opened by applyAgentsCommand without recording the
	// conversation first. Recreate that normal history: conversation -> center.
	model.viewNavigation = newViewNavigation()
	model.closeAgentsOverview()
	model.recordMainView()
	model.applyAgentsCommand()
	model.recordMainView()
	updated, _ := model.Update(altH())
	model = updated.(*Model)
	if model.agentsOverview == nil || !model.agentsOverviewDockConversationFocused() {
		t.Fatalf("back did not focus docked conversation: overview=%v focus=%q", model.agentsOverview != nil, model.agentsOverviewDockFocus)
	}
	updated, _ = model.Update(altL())
	model = updated.(*Model)
	if model.agentsOverview == nil || !model.agentsOverviewCenterOwnsInput() {
		t.Fatalf("forward did not restore dock center: overview=%v focus=%q", model.agentsOverview != nil, model.agentsOverviewDockFocus)
	}
}

func TestViewNavigationAsyncSwitchArrivesAndFailureKeepsHistoryLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("a")
	fail := false
	model := NewModel(state, Options{
		Width:                  120,
		Height:                 24,
		AgentsOverviewEmbedded: true,
		OnSwitchAgent: func(threadID string) (AgentThreadSwitchResponse, error) {
			if fail {
				return AgentThreadSwitchResponse{}, fmt.Errorf("boom")
			}
			return AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: threadID}, Status: "idle"}, nil
		},
	})
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	model.recordMainView()
	// Switch to b through the normal picker, record it, and return to the
	// conversation that was just displayed by navigating back to it.
	updated, cmd := model.Update(AgentSwitchResultMsg{ThreadID: "b", Response: AgentThreadSwitchResponse{
		Entry: codextui.AgentThreadEntry{ThreadID: "b"}, Status: "idle",
	}})
	model = updated.(*Model)
	if model.currentThreadID() != "b" {
		t.Fatalf("direct switch = %q", model.currentThreadID())
	}
	model.recordMainView()
	model.agentsOverview = nil
	// Back to a uses the async switcher; do not execute scheduled refresh/frame
	// callbacks, only the command that returns AgentSwitchResultMsg.
	updated, cmd = model.Update(altH())
	model = updated.(*Model)
	if model.currentThreadID() != "a" && cmd == nil {
		t.Fatal("back to a returned no async command")
	}
	if len(model.viewNavigation.visits) != 2 || model.viewNavigation.cursor != 1 {
		t.Fatalf("cursor moved before arrival: visits=%d cursor=%d", len(model.viewNavigation.visits), model.viewNavigation.cursor)
	}
	if model.viewNavigation.pendingArrival == nil {
		t.Fatal("async back did not record a pending arrival")
	}
	fail = true
	updated, _ = model.Update(AgentSwitchResultMsg{ThreadID: "a", Err: fmt.Errorf("boom")})
	model = updated.(*Model)
	if model.viewNavigation.pendingArrival != nil || model.viewNavigation.cursor != 1 {
		t.Fatalf("failed arrival changed history: pending=%v cursor=%d", model.viewNavigation.pendingArrival != nil, model.viewNavigation.cursor)
	}
}

func TestViewNavigationRejectsDisabledSurfacesLikeRust(t *testing.T) {
	model := testViewNavigationModel(t, nil)
	model.forkInProgress = true
	if model.allowsViewNavigation() {
		t.Fatal("fork in progress should disable view navigation")
	}
	model.forkInProgress = false
	model.appServerDisconnected = true
	if model.allowsViewNavigation() {
		t.Fatal("offline session should disable view navigation")
	}
	model.appServerDisconnected = false
	model.modal = &modalState{}
	if model.allowsViewNavigation() {
		t.Fatal("modal should disable view navigation")
	}
	model.modal = nil
	model.overlay = &chatwidget.TranscriptOverlay{}
	if model.allowsViewNavigation() {
		t.Fatal("transcript overlay should disable view navigation")
	}
}

func TestViewNavigationCustomBindingLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("global", "back", []string{"ctrl-b"}); err != nil {
		t.Fatal(err)
	}
	if err := config.Set("global", "forward", []string{"ctrl-k"}); err != nil {
		t.Fatal(err)
	}
	state := codextui.NewState(nil)
	state.SetThreadID("a")
	model := NewModel(state, Options{Width: 120, Height: 24, AgentsOverviewEmbedded: true, KeymapConfig: config})
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	model.recordMainView()
	model.applyAgentsCommand()
	model.recordMainView()
	updated, _ := model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlB})
	model = updated.(*Model)
	if model.agentsOverview != nil {
		t.Fatal("custom ctrl-b did not navigate back")
	}
	// Ctrl+f is also the fixed composer forward motion, so bind a distinct key.
	updated, _ = model.Update(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'k'}, Mod: bubbletea.ModCtrl})
	model = updated.(*Model)
	if model.agentsOverview == nil {
		t.Fatal("custom ctrl-f did not navigate forward")
	}
}
