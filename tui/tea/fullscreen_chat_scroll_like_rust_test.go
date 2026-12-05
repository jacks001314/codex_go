package tea

import (
	"fmt"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	mousemsg "codex_go/tui/mousemsg"
)

func fullscreenChatScrollModel(t *testing.T, configure func(*codextui.KeymapConfig)) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	for index := 0; index < 40; index++ {
		state.AddMessage(codextui.RoleSystem, fmt.Sprintf("wrapped row content %02d\nmore detail", index))
	}
	config := codextui.NewKeymapConfig()
	if configure != nil {
		configure(config)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("keymap.Validate: %v", err)
	}
	model := NewModel(state, Options{Width: 60, Height: 12, KeymapConfig: config})
	if !model.ownedScreen {
		t.Fatal("test model must run the owned fullscreen transcript")
	}
	if len(model.transcript.lines) <= model.transcript.Height {
		t.Fatalf("transcript rows = %d, visible height = %d; want a wrapped, scrollable transcript", len(model.transcript.lines), model.transcript.Height)
	}
	if model.TranscriptYOffset() <= 0 {
		t.Fatalf("initial transcript offset = %d, want the bottom", model.TranscriptYOffset())
	}
	return model
}

func configureChatScrollKeys(config *codextui.KeymapConfig) {
	if err := config.Set("chat", "scroll_up", []string{"ctrl-y"}); err != nil {
		panic(err)
	}
	if err := config.Set("chat", "scroll_down", []string{"ctrl-e"}); err != nil {
		panic(err)
	}
	// These editor defaults would otherwise conflict with the chat scroll keys.
	if err := config.Set("editor", "yank", []string{"f12"}); err != nil {
		panic(err)
	}
	if err := config.Set("editor", "move_line_end", []string{"end"}); err != nil {
		panic(err)
	}
}

// Rust #65774 chat_scroll_keys_move_one_wrapped_row_and_preserve_the_draft:
// each press moves exactly one rendered row, repeat presses keep moving, the
// view resumes following at the bottom, and the composer draft/cursor stay put.
func TestFullscreenChatScrollMovesOneWrappedRowAndPreservesDraftLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, configureChatScrollKeys)
	model.composer.SetValue("draft")
	line, column := model.composer.Line(), model.composer.Column()
	start := model.TranscriptYOffset()

	for index := 1; index <= 2; index++ {
		model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlY})
		if got, want := model.TranscriptYOffset(), start-index; got != want {
			t.Fatalf("scroll_up press %d offset = %d, want %d", index, got, want)
		}
		if model.activityFollow {
			t.Fatalf("scroll_up press %d left follow mode enabled", index)
		}
		if model.composerText() != "draft" || model.composer.Line() != line || model.composer.Column() != column {
			t.Fatalf("scroll_up press %d changed draft/cursor: %q line=%d col=%d", index, model.composerText(), model.composer.Line(), model.composer.Column())
		}
	}

	beforeRelease := model.TranscriptYOffset()
	model.Update(bubbletea.KeyReleaseMsg{Code: 'y', Mod: bubbletea.ModCtrl})
	if got := model.TranscriptYOffset(); got != beforeRelease {
		t.Fatalf("key release scrolled the transcript: %d -> %d", beforeRelease, got)
	}

	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlE})
	if got, want := model.TranscriptYOffset(), start-1; got != want || model.activityFollow {
		t.Fatalf("first scroll_down = offset %d follow=%v, want %d false", got, model.activityFollow, want)
	}
	for index := 0; index < 2; index++ {
		model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlE})
		if got, want := model.TranscriptYOffset(), start; got != want {
			t.Fatalf("bottom scroll_down %d offset = %d, want %d", index, got, want)
		}
		if !model.activityFollow {
			t.Fatalf("bottom scroll_down %d did not resume follow mode", index)
		}
	}
	if model.composerText() != "draft" || model.composer.Line() != line || model.composer.Column() != column {
		t.Fatalf("scroll keys changed draft/cursor: %q line=%d col=%d", model.composerText(), model.composer.Line(), model.composer.Column())
	}
}

func TestFullscreenChatScrollSupportsConfiguredChordsLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, func(config *codextui.KeymapConfig) {
		if err := config.Set("chat", "scroll_up", []string{"f10 f11"}); err != nil {
			panic(err)
		}
	})
	start := model.TranscriptYOffset()
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF10})
	if got := model.TranscriptYOffset(); got != start {
		t.Fatalf("chord prefix moved the transcript: %d, want %d", got, start)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF11})
	if got, want := model.TranscriptYOffset(), start-1; got != want {
		t.Fatalf("completed chord offset = %d, want %d", got, want)
	}
}

func TestFullscreenChatScrollRequiresOwnedTranscriptLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	for index := 0; index < 40; index++ {
		state.AddMessage(codextui.RoleSystem, fmt.Sprintf("wrapped row content %02d\nmore detail", index))
	}
	config := codextui.NewKeymapConfig()
	configureChatScrollKeys(config)
	model := NewModel(state, Options{Width: 60, Height: 12, NoAltScreen: true, KeymapConfig: config})
	if model.ownedScreen {
		t.Fatal("inline test model unexpectedly owns the screen")
	}
	model.transcript.YOffset = 5
	model.activityFollow = false
	before := model.TranscriptYOffset()
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlY})
	if got := model.TranscriptYOffset(); got != before {
		t.Fatalf("inline chat scroll moved the transcript: %d -> %d", before, got)
	}
}

func TestFullscreenChatScrollYieldsToActiveInteractionLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, configureChatScrollKeys)
	before := model.TranscriptYOffset()
	model.activityFocus.active = true
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlY})
	if got := model.TranscriptYOffset(); got != before {
		t.Fatalf("active activity focus allowed chat scroll: %d -> %d", before, got)
	}
}

// Rust #65774 routes chat scrolling only through the owned fullscreen
// transcript. Lists and completion menus keep their input ownership.
func TestFullscreenChatScrollYieldsToListsLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, configureChatScrollKeys)
	before := model.TranscriptYOffset()
	model.slashPopup.Active = true
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlY})
	if got := model.TranscriptYOffset(); got != before {
		t.Fatalf("slash popup allowed chat scroll: %d -> %d", before, got)
	}
}

// Rust #65774 expands leader specs like every other keymap action.
func TestFullscreenChatScrollSupportsLeaderBindingsLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, func(config *codextui.KeymapConfig) {
		if err := config.Set("chat", "scroll_up", []string{"leader f12"}); err != nil {
			panic(err)
		}
	})
	start := model.TranscriptYOffset()
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlX})
	if !model.leaderChordPending {
		t.Fatal("leader prefix did not start a pending chord")
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF12})
	if got, want := model.TranscriptYOffset(), start-1; got != want {
		t.Fatalf("leader-bound chat scroll offset = %d, want %d", got, want)
	}
}

// An explicit chat-scroll leader completion claims the key ahead of an implicit
// workspace leader default, matching Rust's leader-default resolution.
func TestFullscreenChatScrollLeaderCompletionYieldsImplicitWorkspaceShortcutLikeRust(t *testing.T) {
	model := fullscreenChatScrollModel(t, func(config *codextui.KeymapConfig) {
		if err := config.Set("chat", "scroll_up", []string{"leader up"}); err != nil {
			panic(err)
		}
	})
	start := model.TranscriptYOffset()
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyCtrlX})
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyUp})
	if got, want := model.TranscriptYOffset(), start-1; got != want {
		t.Fatalf("leader up chat scroll offset = %d, want %d", got, want)
	}
}

// Rust #65774 leaves pager shortcuts independent. While a parent-owned docked
// agent reader owns input, F11 scrolls that pager and F10 does not become the
// main chat's chord prefix even though chat.scroll_up also uses F11.
func TestFullscreenChatScrollLeavesDockedPagerBindingsLikeRust(t *testing.T) {
	model := newSidebarReaderFocusModel(t)
	config := codextui.NewKeymapConfig()
	if err := config.Set("chat", "scroll_up", []string{"f11", "f10 f11"}); err != nil {
		t.Fatalf("set chat.scroll_up: %v", err)
	}
	if err := config.Set("pager", "scroll_down", []string{"down", "f11"}); err != nil {
		t.Fatalf("set pager.scroll_down: %v", err)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("validate overlapping chat/pager bindings: %v", err)
	}
	model.keymapConfig = config.Clone()
	runTeaCmd(t, model, model.switchToSidebarAgent("agent-1"))
	side := model.activeSide
	if side == nil || !side.WatchOnly {
		t.Fatalf("active side = %#v, want the watch-only reader", side)
	}
	_ = model.viewString()
	top := side.SideViewMax
	if top <= 1 {
		t.Fatalf("reader transcript never scrolled: SideViewMax = %d", top)
	}
	side.SideScroll = top - 2
	side.SideInteractionSaved = true
	mainBefore := model.TranscriptYOffset()

	left, _, _, ok := model.sidePaneLayout(model.width)
	if !ok {
		t.Fatal("split layout unavailable")
	}
	headingRow := 0
	if model.sidebarTabStripVisible() {
		headingRow = 1
	}
	handled, cmd := model.handleSidePaneMouse(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft,
		X: left + sideWorkspaceDividerWidth, Y: headingRow,
	})
	if !handled {
		t.Fatal("press on the reader was not handled")
	}
	runTeaCmd(t, model, cmd)
	if !model.sidebarReaderFocused {
		t.Fatal("press on the reader did not give it focus")
	}

	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF10})
	if model.pendingKeyChordPrefix != "" {
		t.Fatalf("docked pager leaked a main chat chord prefix %q", model.pendingKeyChordPrefix)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF11})
	if side.SideScroll != top-1 {
		t.Fatalf("docked pager scroll = %d, want %d", side.SideScroll, top-1)
	}
	if got := model.TranscriptYOffset(); got != mainBefore {
		t.Fatalf("docked pager scroll moved the main transcript: %d -> %d", mainBefore, got)
	}
}

// A displayed parent-owned docked agent disables main chat row scrolling even
// before the reader takes focus, matching Rust's active_keymap_contexts gate.
func TestFullscreenChatScrollDisabledWhileDockedAgentDisplayedLikeRust(t *testing.T) {
	model := newSidebarReaderFocusModel(t)
	for index := 0; index < 40; index++ {
		model.State.AddMessage(codextui.RoleSystem, fmt.Sprintf("main event %02d\nmore detail", index))
	}
	config := codextui.NewKeymapConfig()
	if err := config.Set("chat", "scroll_up", []string{"f10 f11"}); err != nil {
		t.Fatalf("set chat.scroll_up: %v", err)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("validate chat scroll chord: %v", err)
	}
	model.keymapConfig = config.Clone()
	runTeaCmd(t, model, model.switchToSidebarAgent("agent-1"))
	if model.activeSide == nil || !model.activeSide.WatchOnly {
		t.Fatalf("active side = %#v, want the watch-only reader", model.activeSide)
	}
	model.refreshTranscript()
	_ = model.viewString()
	mainBefore := model.TranscriptYOffset()
	if mainBefore <= 0 {
		t.Fatalf("main transcript offset = %d, want a scrollable transcript", mainBefore)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF10})
	if model.pendingKeyChordPrefix != "" {
		t.Fatalf("displayed docked agent leaked a main chat chord prefix %q", model.pendingKeyChordPrefix)
	}
	model.Update(keymsg.KeyMsg{Type: keymsg.KeyF11})
	if got := model.TranscriptYOffset(); got != mainBefore {
		t.Fatalf("displayed docked agent allowed chat scroll: %d -> %d", mainBefore, got)
	}
}
