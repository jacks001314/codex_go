package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	mousemsg "codex_go/tui/mousemsg"
)

// Rust #64054 rejects Open when wheel scrolling moved the keyboard selection
// outside the painted chooser window. Enter must not activate a hidden row.
func TestSidebarChooserEnterRejectsWheelHiddenSelectionLikeRust(t *testing.T) {
	model, started := newSidebarTabsModel(t)
	files := make([]SideChatChoice, 0, 40)
	for index := 0; index < cap(files); index++ {
		files = append(files, SideChatChoice{
			ThreadID: "saved-" + string(rune('a'+index%26)) + string(rune('a'+index/26)),
			Name:     "Saved chat",
		})
	}
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = files
	model.sidebarChoice = 0
	model.transcript.Height = 10
	model.wheelScrollSidebarChooser(100)
	if model.sidebarChooserSelectionVisible() {
		t.Fatal("new-chat selection stayed visible after scrolling to the end")
	}

	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmd(t, model, cmd)
	if len(*started) != 0 {
		t.Fatalf("hidden new-chat row started %d conversations, want none", len(*started))
	}
	if !model.sidebarChooserVisible() {
		t.Fatal("hidden-row Enter closed the chooser")
	}
	if model.selectExitGuardSpec != "" {
		t.Fatalf("hidden-row Enter armed key guard %q without a transition", model.selectExitGuardSpec)
	}
}

// Rust #64054 classifies Paste as chooser-consumed. Bracketed paste must not
// edit the parent composer hidden underneath a focused chooser.
func TestSidebarChooserConsumesBracketedPasteLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.composer.SetValue("keep draft")
	if cmd := model.openSidebarChooser(); cmd != nil {
		runTeaCmdChain(t, model, cmd, 0)
	}
	if !model.sidebarChooserVisible() || !model.sidebarChooserFocused {
		t.Fatal("chooser did not open focused")
	}

	updated, cmd := model.Update(bubbletea.PasteMsg{Content: " injected"})
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if got := model.composer.Value(); got != "keep draft" {
		t.Fatalf("focused chooser paste changed composer to %q", got)
	}
}

// Rust #64054 routes Paste to a focused document before the parent composer.
// When the document reader is editing Find, TranscriptView::paste_search
// appends the pasted text and refreshes its matches.
func TestSidebarDocumentFindOwnsBracketedPasteLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.composer.SetValue("keep draft")
	tab := openDocumentTabAt(t, model, SidebarDocumentView{
		Path:       "/workspace/main.go",
		Text:       "alpha\nneedle one\nbeta\nneedle two\n",
		Code:       true,
		Language:   "go",
		LineStarts: []int{0, 6, 17, 22},
	})
	model.beginSidebarDocumentFind(tab)

	updated, cmd := model.Update(bubbletea.PasteMsg{Content: "needle"})
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if got := tab.Find.query; got != "needle" {
		t.Fatalf("focused document Find paste query = %q, want needle", got)
	}
	if got := len(tab.Find.matches); got != 2 {
		t.Fatalf("focused document Find paste matches = %d, want 2", got)
	}
	if got := model.composer.Value(); got != "keep draft" {
		t.Fatalf("focused document Find paste changed composer to %q", got)
	}
}

func TestSidebarDocumentFindPasteNormalizesAndTruncatesAtGraphemeLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	tab := openDocumentTabAt(t, model, SidebarDocumentView{
		Path: "/workspace/main.go",
		Text: "first\nsecond\n",
	})
	model.beginSidebarDocumentFind(tab)
	if !model.pasteSidebarDocumentFind(tab, "first\r\nsecond\rthird") {
		t.Fatal("focused document Find did not own paste")
	}
	if got := tab.Find.query; got != "first\nsecond\nthird" {
		t.Fatalf("normalized document Find query = %q", got)
	}

	tab.Find.query = strings.Repeat("a", mainFindQueryBytes-2)
	tab.Find.truncated = false
	if !model.pasteSidebarDocumentFind(tab, "e\u0301z") {
		t.Fatal("document Find did not consume a truncated paste")
	}
	if got := len(tab.Find.query); got != mainFindQueryBytes-2 {
		t.Fatalf("partial grapheme changed query bytes to %d", got)
	}
	if !tab.Find.truncated {
		t.Fatal("partial grapheme paste did not mark query truncated")
	}
}

// Rust returns Unhandled when the chooser is parked on the Main focus, so the
// visible main composer continues to own paste while the panel remains open.
func TestUnfocusedSidebarChooserLeavesBracketedPasteToComposerLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.composer.SetValue("keep draft")
	if cmd := model.openSidebarChooser(); cmd != nil {
		runTeaCmdChain(t, model, cmd, 0)
	}
	model.sidebarChooserFocused = false

	updated, cmd := model.Update(bubbletea.PasteMsg{Content: " visible"})
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if got := model.composer.Value(); got != "keep draft visible" {
		t.Fatalf("unfocused chooser paste left composer %q", got)
	}
	if !model.sidebarChooserVisible() {
		t.Fatal("composer paste closed the parked chooser")
	}
}

// Rust #64054 resolves an agent Open only after the backend has confirmed the
// member and the row is no longer Starting. Observed activity alone may paint
// a row, but keyboard navigation, pointer targets, footer Open, and Enter all
// have to skip it until discovery confirms its ancestry.
func TestSidebarChooserUnconfirmedAgentIsPaintedButNotSelectableLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.observeSidebarAgentItem("parent-a", &protocol.ThreadItem{
		Type:          "subagent_activity",
		AgentThreadID: "agent-unconfirmed",
		ActivityKind:  "started",
	})
	model.mergeSidebarAgentEntries("parent-a", []codextui.AgentThreadEntry{
		{ThreadID: "parent-a", IsPrimary: true},
		{ThreadID: "agent-confirmed", ParentThreadID: "parent-a", IsRunning: true},
		{ThreadID: "agent-starting", ParentThreadID: "parent-a", IsRunning: true},
	})
	model.setSidebarAgentPhase("parent-a", "agent-starting", sidebarAgentStarting, true)
	openChooserWithFiles(t, model, nil, "")
	model.transcript.Height = 20

	unconfirmed := model.sidebarChooserAgentIndex("agent-unconfirmed")
	confirmed := model.sidebarChooserAgentIndex("agent-confirmed")
	if unconfirmed <= 0 || confirmed <= 0 || unconfirmed == confirmed {
		t.Fatalf("agent indexes unconfirmed=%d confirmed=%d", unconfirmed, confirmed)
	}
	model.sidebarChoice = 0
	if handled, _ := model.updateSidebarChooserKey(key(keymsg.KeyDown)); !handled || model.sidebarChoice != confirmed {
		t.Fatalf("down handled=%t choice=%d, want confirmed row %d", handled, model.sidebarChoice, confirmed)
	}

	model.sidebarChoice = unconfirmed
	footer := ansi.Strip(model.sidebarChooserFooter(sidebarChooserBodyWidth(80)))
	if strings.Contains(footer, "open") {
		t.Fatalf("unconfirmed agent footer = %q, want no open action", footer)
	}
	rows := model.sidebarChoiceRowsFor(model.sidebarTabStripWidth(), model.sidebarChooserPanelHeight())
	if _, ok := model.sidebarChooserChoiceAtRow(rows.choices[unconfirmed].start); ok {
		t.Fatal("unconfirmed agent row exposed a pointer target")
	}
	starting := model.sidebarChooserAgentIndex("agent-starting")
	if starting <= 0 || starting == confirmed || starting == unconfirmed {
		t.Fatalf("starting agent index = %d", starting)
	}
	if row, ok := model.sidebarChooserAgent(starting); !ok || row.Selectable {
		t.Fatalf("confirmed Starting row = %+v ok=%t, want disabled", row, ok)
	}
	if _, ok := model.sidebarChooserChoiceAtRow(rows.choices[starting].start); ok {
		t.Fatal("confirmed Starting row exposed a pointer target")
	}
	painted := strings.Split(ansi.Strip(model.renderSidebarChooser(80, 20)), "\n")
	for _, line := range painted {
		if strings.Contains(line, "agent-unconfirmed") && strings.Contains(line, "›") {
			t.Fatalf("disabled agent kept a selection marker: %q", line)
		}
	}

	var switched []string
	model.onSwitchAgent = func(threadID string) (AgentThreadSwitchResponse, error) {
		switched = append(switched, threadID)
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmdTree(t, model, cmd)
	if len(switched) != 0 {
		t.Fatalf("unconfirmed agent switched threads: %v", switched)
	}
}

// Rust #64054 carries SidebarInputState across both halves of a click. A row
// refresh between press and release must invalidate the captured pointer target
// even when the replacement row occupies the same terminal cells.
func TestSidebarChooserClickRejectsRetargetedRowLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-a", Name: "Saved A"}}
	model.sidebarChoice = 1
	model.transcript.Height = 20
	model.refreshTranscript()
	_ = model.viewString()

	opened := ""
	model.onOpenSideChat = func(_ string, sideThreadID string) (AgentThreadSwitchResponse, error) {
		opened = sideThreadID
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	left, _, _, ok := model.sidePaneLayout(model.width)
	if !ok {
		t.Fatal("split layout unavailable")
	}
	x := left + ansi.StringWidth(sideWorkspaceDivider)
	row := model.sidebarChoiceRowsFor(model.sidebarTabStripWidth(), model.sidebarChooserPanelHeight()).choices[1].start
	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: x, Y: row,
	})
	if !handled || model.sidebarPress == nil {
		t.Fatalf("press handled=%t capture=%#v", handled, model.sidebarPress)
	}
	runTeaCmd(t, model, cmd)

	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-b", Name: "Saved B"}}
	handled, cmd = model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: x, Y: row,
	})
	if !handled {
		t.Fatal("release on refreshed row was not consumed")
	}
	runTeaCmdChain(t, model, cmd, 0)
	if opened != "" {
		t.Fatalf("retargeted click opened %q, want no target", opened)
	}
}

// Rust #64054 compares the chooser state that painted the terminal with the
// current state before resolving a keyboard Open. An async refresh must not
// turn the row the user saw into a different chat at the same numeric index.
func TestSidebarChooserEnterRejectsStalePaintedSelectionLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-a", Name: "Saved A"}}
	model.sidebarChoice = 1
	model.transcript.Height = 20
	_ = model.renderSidebarChooser(40, 20)

	opened := ""
	model.onOpenSideChat = func(_ string, sideThreadID string) (AgentThreadSwitchResponse, error) {
		opened = sideThreadID
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	// Simulate a discovery completion after the frame was painted but before
	// the terminal receives another draw.
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-b", Name: "Saved B"}}

	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmdChain(t, model, cmd, 0)
	if opened != "" {
		t.Fatalf("stale painted row opened %q, want no target", opened)
	}
	if !model.sidebarChooserVisible() {
		t.Fatal("stale Enter closed the chooser")
	}
	if model.selectExitGuardSpec != "" {
		t.Fatalf("stale Enter armed key guard %q without a transition", model.selectExitGuardSpec)
	}
}

// Rust #64054 permits fast keyboard navigation before a repaint as long as
// the row inventory itself did not change.
func TestSidebarChooserEnterAcceptsFastKeyboardNavigationLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = []SideChatChoice{
		{ThreadID: "saved-a", Name: "Saved A"},
		{ThreadID: "saved-b", Name: "Saved B"},
	}
	model.sidebarChoice = 1
	model.transcript.Height = 20
	_ = model.renderSidebarChooser(40, 20)

	opened := ""
	model.onOpenSideChat = func(_ string, sideThreadID string) (AgentThreadSwitchResponse, error) {
		opened = sideThreadID
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	if handled, _ := model.updateSidebarChooserKey(key(keymsg.KeyDown)); !handled || model.sidebarChoice != 2 {
		t.Fatalf("fast navigation handled=%t choice=%d", handled, model.sidebarChoice)
	}
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmdChain(t, model, cmd, 0)
	if opened != "saved-b" {
		t.Fatalf("fast navigation opened %q, want saved-b", opened)
	}
}

// Rust compares both the revision and semantic selection: an unrelated list
// update may change the revision while preserving the row Enter will open.
func TestSidebarChooserEnterAcceptsPreservedSelectionAcrossRevisionLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sidebarChooserOpen = true
	model.sidebarChooserParent = "parent-a"
	model.sidebarChooserFocused = true
	model.sidebarChoices = []SideChatChoice{{ThreadID: "saved-a", Name: "Saved A"}}
	model.sidebarChoice = 1
	model.transcript.Height = 20
	_ = model.renderSidebarChooser(40, 20)

	opened := ""
	model.onOpenSideChat = func(_ string, sideThreadID string) (AgentThreadSwitchResponse, error) {
		opened = sideThreadID
		return AgentThreadSwitchResponse{Status: "idle"}, nil
	}
	model.sidebarChoices = append(model.sidebarChoices, SideChatChoice{ThreadID: "saved-b", Name: "Saved B"})
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmdChain(t, model, cmd, 0)
	if opened != "saved-a" {
		t.Fatalf("preserved selection opened %q, want saved-a", opened)
	}
}
