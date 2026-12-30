package tea

import (
	bubbletea "charm.land/bubbletea/v2"
	keymsg "codex_go/tui/keymsg"
	"strings"
	"testing"

	codextui "codex_go/tui"
)

func newSelectionModel(t *testing.T, options Options) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-selection")
	state.AddMessage(codextui.RoleUser, "alpha beta")
	state.AddMessage(codextui.RoleAssistant, "gamma delta\nepsilon zeta")
	model := NewModel(state, options)
	model.now = fixedTeaTime
	return model
}

// Rust #57223: the implicit `leader [` shortcut follows the configured leader
// and opens the transcript with selection active.
func TestSelectTranscriptLeaderOpensSelectionLikeRust(t *testing.T) {
	model := newSelectionModel(t, Options{Width: 60, Height: 12})
	model.Update(key(keymsg.KeyCtrlX))
	if !model.leaderChordPending {
		t.Fatal("leader prefix was not recorded")
	}
	model.Update(runes("["))
	if model.leaderChordPending {
		t.Fatal("leader chord stayed pending after `[`")
	}
	if model.overlay == nil || !model.overlay.SelectionActive() {
		t.Fatalf("selection mode did not start (overlay=%v)", model.overlay != nil)
	}
}

// Rust #57223: an explicit remap or unbind replaces the implicit shortcut.
func TestSelectTranscriptLeaderRespectsRemapAndUnbindLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("global", "select_transcript", []string{"ctrl-s"}); err != nil {
		t.Fatalf("remap: %v", err)
	}
	remapped := newSelectionModel(t, Options{Width: 60, Height: 12, KeymapConfig: config})
	remapped.Update(key(keymsg.KeyCtrlX))
	remapped.Update(runes("["))
	if remapped.overlay != nil {
		t.Fatal("implicit leader [` still opened selection after a remap")
	}
	remapped.Update(key(keymsg.KeyCtrlS))
	if remapped.overlay == nil || !remapped.overlay.SelectionActive() {
		t.Fatal("remapped select_transcript did not open selection")
	}

	unbound := codextui.NewKeymapConfig()
	if err := unbound.Set("global", "select_transcript", []string{}); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	model := newSelectionModel(t, Options{Width: 60, Height: 12, KeymapConfig: unbound})
	model.Update(key(keymsg.KeyCtrlX))
	model.Update(runes("["))
	if model.overlay != nil {
		t.Fatal("explicit unbind still installed the implicit shortcut")
	}
}

// Rust #57224: selection keystrokes never reach the composer draft, and the
// held exit key is consumed instead of submitting it.
func TestTranscriptSelectionPreservesDraftLikeRust(t *testing.T) {
	model := newSelectionModel(t, Options{Width: 60, Height: 12})
	typeText(t, model, "draft")
	model.Update(key(keymsg.KeyCtrlX))
	model.Update(runes("["))
	if model.overlay == nil || !model.overlay.SelectionActive() {
		t.Fatal("selection mode did not start")
	}
	for _, r := range "hjklvyo" {
		model.Update(runes(string(r)))
	}
	model.Update(key(keymsg.KeyEnter))
	if model.overlay != nil {
		t.Fatal("Enter without a mark did not close the selection overlay")
	}
	if got := model.composerText(); got != "draft" {
		t.Fatalf("composer draft = %q, want draft", got)
	}
	// A held/repeated exit key is consumed rather than submitting the draft.
	model.Update(key(keymsg.KeyEnter))
	if got := model.composerText(); got != "draft" {
		t.Fatalf("held exit key submitted the draft: %q", got)
	}
	if model.selectExitGuardSpec != "enter" {
		t.Fatalf("exit guard spec = %q, want enter while the key is held", model.selectExitGuardSpec)
	}
}

// Rust #57223: Enter copies the marked range and a confirmed copy-and-follow
// closes the overlay.
func TestTranscriptSelectionCopyAndFollowLikeRust(t *testing.T) {
	model := newSelectionModel(t, Options{Width: 60, Height: 12})
	var copied string
	model.clipboardWrite = func(text string) error {
		copied = text
		return nil
	}
	model.Update(key(keymsg.KeyCtrlX))
	model.Update(runes("["))
	if model.overlay == nil || !model.overlay.SelectionActive() {
		t.Fatal("selection mode did not start")
	}
	model.Update(runes("V"))
	if !model.overlay.SelectionMarked() {
		t.Fatal("V did not mark a whole line")
	}
	_, cmd := model.Update(key(keymsg.KeyEnter))
	runTeaCmd(t, model, cmd)
	if strings.TrimSpace(copied) == "" {
		t.Fatal("copy-and-follow did not write the marked text")
	}
	if model.overlay != nil {
		t.Fatal("confirmed copy-and-follow did not close the overlay")
	}
}

// Rust #57223: Esc clears an active mark before it leaves selection mode.
func TestTranscriptSelectionEscapeClearsMarkThenExitsLikeRust(t *testing.T) {
	model := newSelectionModel(t, Options{Width: 60, Height: 12})
	model.Update(key(keymsg.KeyCtrlX))
	model.Update(runes("["))
	model.Update(runes("V"))
	if !model.overlay.SelectionMarked() {
		t.Fatal("V did not mark a line")
	}
	model.Update(key(keymsg.KeyEsc))
	if model.overlay == nil || model.overlay.SelectionMarked() {
		t.Fatal("Esc did not clear the mark")
	}
	model.Update(key(keymsg.KeyEsc))
	if model.overlay != nil {
		t.Fatal("second Esc did not close the selection overlay")
	}
}

// Rust #71421: on an owned transcript selection, base-layout Command+C copies
// selected text unless the active-layout key is explicitly bound.
func TestTranscriptSelectionBaseCommandCLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		binding     string
		baseCode    rune
		wantCopy    bool
		wantRawMode bool
	}{
		{name: "cmd-c binding keeps base copy", binding: "cmd-c", baseCode: 'c', wantCopy: true},
		{name: "active layout cmd-ㅊ suppresses copy", binding: "cmd-ㅊ", baseCode: 'c', wantCopy: false, wantRawMode: true},
		{name: "no base layout does not copy", binding: "cmd-c", baseCode: 0, wantCopy: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := codextui.NewKeymapConfig()
			if err := config.Set("global", "toggle_raw_output", []string{tc.binding}); err != nil {
				t.Fatalf("set keymap: %v", err)
			}
			model, copied := transcriptSelectionModel(t, Options{
				CopyOnSelect: "never",
				KeymapConfig: config,
			})
			cmd := dragTranscriptSelection(t, model, "alpha", "gamma")
			runTeaCmd(t, model, cmd)
			*copied = ""
			if !model.transcriptSelection.active {
				t.Fatal("owned transcript drag did not activate selection")
			}
			press := bubbletea.KeyPressMsg{
				Code:     'ㅊ',
				Text:     "ㅊ",
				Mod:      bubbletea.ModSuper,
				BaseCode: tc.baseCode,
			}
			_, cmd = model.Update(press)
			runTeaCmd(t, model, cmd)
			if (strings.TrimSpace(*copied) != "") != tc.wantCopy {
				t.Fatalf("copied=%q wantCopy=%v", *copied, tc.wantCopy)
			}
			if model.rawOutput != tc.wantRawMode {
				t.Fatalf("rawOutput=%v want=%v", model.rawOutput, tc.wantRawMode)
			}
		})
	}
}

// Rust #71421: a held base-layout Command+C after a composer chord must not
// copy on Repeat/Release or change the draft; a fresh press after release deletes.
func TestComposerSelectionCommandCChordGuardsRepeatsLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("global", "toggle_raw_output", []string{"f6 cmd-ㅊ"}); err != nil {
		t.Fatalf("set chord: %v", err)
	}
	model, copied := newComposerSelectionModel(t)
	model.keymapConfig = config
	model.copyOnSelectMode = "never"
	dragComposerSelection(t, model, 0, len("hello"))
	if !model.composerSelection.active {
		t.Fatal("composer selection did not activate")
	}
	model.Update(key(keymsg.KeyF6))
	if model.pendingKeyChordPrefix != "f6" {
		t.Fatalf("F6 did not enter pending chord: %q", model.pendingKeyChordPrefix)
	}
	press := bubbletea.KeyPressMsg{Code: 'ㅊ', Text: "ㅊ", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	model.Update(press)
	if !model.rawOutput {
		t.Fatal("chord completion did not toggle raw output")
	}
	if *copied != "" {
		t.Fatalf("chord completion copied %q", *copied)
	}
	// Repeat and release must not copy or edit the draft.
	repeat := bubbletea.KeyPressMsg{Code: 'ㅊ', Text: "ㅊ", Mod: bubbletea.ModSuper, BaseCode: 'c', IsRepeat: true}
	model.Update(repeat)
	model.Update(bubbletea.KeyReleaseMsg{Code: 'ㅊ', Text: "ㅊ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if *copied != "" {
		t.Fatalf("repeat/release copied %q", *copied)
	}
	if got := model.composer.Value(); got != "hello world" {
		t.Fatalf("repeat/release changed draft %q", got)
	}
	// A fresh press after release resolves to the configured editor action.
	delConfig := codextui.NewKeymapConfig()
	if err := delConfig.Set("editor", "delete_backward", []string{"cmd-ㅊ"}); err != nil {
		t.Fatalf("set delete_backward: %v", err)
	}
	model.keymapConfig = delConfig
	model.composerSelection.clear()
	model.composer.SetValue("hello world")
	model.composer.CursorEnd()
	model.viewString()
	model.Update(bubbletea.KeyPressMsg{Code: 'ㅊ', Text: "ㅊ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if got := model.composer.Value(); got != "hello worl" {
		t.Fatalf("fresh delete_backward changed draft to %q", got)
	}
}

// Rust #71421: a configured list.cancel closes the session archive confirmation
// and holds its repeats/release so they cannot edit the restored draft.
func TestModalArchiveConfirmationCustomListCancelLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("list", "cancel", []string{"super-ย"}); err != nil {
		t.Fatalf("set list.cancel: %v", err)
	}
	if err := config.Set("editor", "delete_backward", []string{"super-ฉ"}); err != nil {
		t.Fatalf("set delete_backward: %v", err)
	}
	model := currentArchiveTestModel(t, nil)
	model.keymapConfig = config
	model.State.ThreadID = "archive-me"
	model.composer.SetValue("draft")
	model.composer.CursorEnd()
	model.openCurrentSessionActionConfirmation(codextui.SessionSelectionArchive)
	if model.modal == nil {
		t.Fatal("archive confirmation did not open")
	}
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("draft setup = %q", got)
	}
	press := bubbletea.KeyPressMsg{Code: 'ย', Text: "ย", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	model.Update(press)
	if model.modal != nil {
		t.Fatal("custom list.cancel did not close archive confirmation")
	}
	repeat := bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c', IsRepeat: true}
	model.Update(repeat)
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("repeat changed draft to %q", got)
	}
	model.Update(bubbletea.KeyReleaseMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("release changed draft to %q", got)
	}
	model.Update(bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if got := model.composer.Value(); got != "draf" {
		t.Fatalf("fresh editor.delete_backward changed draft to %q", got)
	}
}

// Rust #71421: held Command+C follows the physical base key across Shift and a
// view-transition guard must swallow its repeats until release, then a fresh
// press executes the configured editor.delete_backward binding.
func TestBaseCommandCHeldGuardAcrossShiftLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("global", "focus_main_composer", []string{"super-แ"}); err != nil {
		t.Fatalf("set focus_main_composer: %v", err)
	}
	if err := config.Set("editor", "delete_backward", []string{"super-ฉ"}); err != nil {
		t.Fatalf("set editor.delete_backward: %v", err)
	}
	model := newAgentsOverviewDockModel(t, 120)
	model.keymapConfig = config
	if model.agentsOverview == nil || !model.agentsOverviewCenterOwnsInput() {
		t.Fatal("dock center did not own input before focus transition")
	}
	model.composer.SetValue("draft")
	model.composer.CursorEnd()
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("draft setup = %q", got)
	}
	unshifted := bubbletea.KeyPressMsg{Code: 'แ', Text: "แ", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	shiftedRepeat := bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c', IsRepeat: true}
	shiftedRelease := bubbletea.KeyReleaseMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	shiftedFresh := bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	model.Update(unshifted)
	if model.agentsOverviewCenterOwnsInput() {
		t.Fatal("focus_main_composer did not move input to the conversation")
	}
	if model.activationKeyGuard == nil || !model.activationKeyGuard.isActive() {
		t.Fatal("focus transition did not arm activation guard")
	}
	model.Update(shiftedRepeat)
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("shifted repeat changed draft to %q", got)
	}
	if model.activationKeyGuard == nil || !model.activationKeyGuard.isActive() {
		t.Fatal("shifted repeat escaped the activation guard")
	}
	model.Update(shiftedRelease)
	if model.composer.Value() != "draft" {
		t.Fatalf("release changed draft to %q", model.composer.Value())
	}
	if model.activationKeyGuard != nil && model.activationKeyGuard.isActive() {
		t.Fatal("release of held Command+C did not disarm guard")
	}
	model.Update(shiftedFresh)
	if got := model.composer.Value(); got != "draf" {
		t.Fatalf("fresh press after release produced %q, want draf", got)
	}
}

// Rust #71421: a configured list.cancel closes the sidebar chooser and the
// view-transition guard holds its repeats and release until a fresh editor
// binding press deletes one grapheme from the restored draft.
func TestSidebarChooserCustomListCancelGuardsDraftLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("list", "cancel", []string{"super-ย"}); err != nil {
		t.Fatalf("set list.cancel: %v", err)
	}
	if err := config.Set("editor", "delete_backward", []string{"super-ฉ"}); err != nil {
		t.Fatalf("set editor.delete_backward: %v", err)
	}
	model := newAgentsOverviewDockModel(t, 120)
	model.keymapConfig = config
	model.composer.SetValue("draft")
	model.composer.CursorEnd()
	model.agentsOverview = nil
	model.closeAgentsOverview()
	if cmd := model.openSidebarChooser(); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	if !model.sidebarChooserVisible() || !model.sidebarChooserFocused {
		t.Fatal("sidebar chooser did not become visible and focused")
	}
	press := bubbletea.KeyPressMsg{Code: 'ย', Text: "ย", Mod: bubbletea.ModSuper, BaseCode: 'c'}
	model.Update(press)
	if model.sidebarChooserVisible() {
		t.Fatal("custom list.cancel did not close the sidebar chooser")
	}
	if model.activationKeyGuard == nil || !model.activationKeyGuard.isActive() {
		t.Fatal("sidebar chooser cancel did not arm the view-transition guard")
	}
	repeat := bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c', IsRepeat: true}
	model.Update(repeat)
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("repeat changed draft to %q", got)
	}
	model.Update(bubbletea.KeyReleaseMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if got := model.composer.Value(); got != "draft" {
		t.Fatalf("release changed draft to %q", got)
	}
	model.Update(bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
	if got := model.composer.Value(); got != "draf" {
		t.Fatalf("fresh editor.delete_backward changed draft to %q", got)
	}
}

// Rust #71421: configured Back/Forward follow the physical Command+C across
// Shift; repeats/release stay guarded and a fresh editor press deletes.
func TestViewNavigationCommandCGuardsDraftAcrossShiftLikeRust(t *testing.T) {
	for _, action := range []string{"back", "forward"} {
		t.Run(action, func(t *testing.T) {
			config := codextui.NewKeymapConfig()
			if err := config.Set("global", action, []string{"super-แ"}); err != nil {
				t.Fatalf("set global.%s: %v", action, err)
			}
			if err := config.Set("editor", "delete_backward", []string{"super-ฉ"}); err != nil {
				t.Fatalf("set editor.delete_backward: %v", err)
			}
			model := testViewNavigationModel(t, func(threadID string) (AgentThreadSwitchResponse, error) {
				return AgentThreadSwitchResponse{Entry: codextui.AgentThreadEntry{ThreadID: threadID}, Status: "idle"}, nil
			})
			model.keymapConfig = config
			model.composer.SetValue("draft")
			model.composer.CursorEnd()
			press := bubbletea.KeyPressMsg{Code: 'แ', Text: "แ", Mod: bubbletea.ModSuper, BaseCode: 'c'}
			model.Update(press)
			if model.activationKeyGuard == nil || !model.activationKeyGuard.isActive() {
				t.Fatal("view navigation did not arm the held-key guard")
			}
			model.Update(bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c', IsRepeat: true})
			if got := model.composer.Value(); got != "draft" {
				t.Fatalf("repeat changed draft to %q", got)
			}
			model.Update(bubbletea.KeyReleaseMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
			if got := model.composer.Value(); got != "draft" {
				t.Fatalf("release changed draft to %q", got)
			}
			model.Update(bubbletea.KeyPressMsg{Code: 'ฉ', Text: "ฉ", Mod: bubbletea.ModSuper, BaseCode: 'c'})
			if got := model.composer.Value(); got != "draf" {
				t.Fatalf("fresh editor.delete_backward changed draft to %q", got)
			}
		})
	}
}
