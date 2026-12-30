package tea

import (
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust parity: codex-rs/tui/src/keymap.rs `RuntimeKeymap::resolve_layout`
// (#65162).
//
// A terminal that reports the Kitty base layout identifies the physical Ctrl+C
// and Ctrl+D keys even when the active layout produces another character, so a
// Russian layout no longer loses interrupting a turn, cancelling a prompt, or
// exiting. The fallback replaces the pressed rune only when nothing focuses that
// character: raw key capture keeps what was actually pressed, and a list or
// approval surface always reserves Ctrl+C for cancellation.

// BaseCommandCopy mirrors Rust text_selection::BaseCommandCopy (#71421).
// Routing and held-key guards use the original press, including its base
// layout; selection surfaces consult SelectionKey to decide whether the
// base-layout Command+C is copy or whether the active layout binding wins.
type BaseCommandCopy uint8

const (
	BaseCommandCopyAllowed BaseCommandCopy = iota
	BaseCommandCopySuppressed
)

// SelectionKey applies copy precedence to the selection input only.
func (c BaseCommandCopy) SelectionKey(message keymsg.KeyMsg) keymsg.KeyMsg {
	if c == BaseCommandCopySuppressed && keymsg.HasBaseCommandC(keymsg.Key(message)) {
		return keymsg.KeyMsg(keymsg.ClearBaseLayoutCopy(keymsg.Key(message)))
	}
	return message
}

// resolveKeyLayout rewrites one key event to the shortcut its physical key
// means and reports whether the active layout binding suppresses base-layout
// Command+C selection copy.
func (m *Model) resolveKeyLayout(message keymsg.KeyMsg) (keymsg.KeyMsg, BaseCommandCopy) {
	if keymsg.HasBaseCommandC(keymsg.Key(message)) {
		return m.resolveBaseCommandCopy(message)
	}
	fallback, ok := keymsg.BaseLayoutShortcut(keymsg.Key(message))
	if !ok {
		return message, BaseCommandCopyAllowed
	}
	if m.keymapCaptureActive() {
		return message, BaseCommandCopyAllowed
	}
	contexts := m.layoutKeymapContexts()
	if fallback.Type == keymsg.KeyCtrlC && (contexts["approval"] || contexts["list"]) {
		return keymsg.KeyMsg(fallback), BaseCommandCopyAllowed
	}
	spec := keySpecFromKeyMsg(message)
	if spec == "" {
		return keymsg.KeyMsg(fallback), BaseCommandCopyAllowed
	}
	if m.keymapClaimsKey(contexts, spec) || m.pendingChordClaimsKey(contexts, spec) {
		return message, BaseCommandCopyAllowed
	}
	return keymsg.KeyMsg(fallback), BaseCommandCopyAllowed
}

// resolveBaseCommandCopy mirrors RuntimeKeymap::resolve_layout_with_copy for
// the base-layout Command+C branch. The original press identity is retained for
// routing and held-key guards; only an otherwise unbound active layout permits
// selection copy.
func (m *Model) resolveBaseCommandCopy(message keymsg.KeyMsg) (keymsg.KeyMsg, BaseCommandCopy) {
	contexts := m.layoutKeymapContexts()
	if m.keymapCaptureActive() {
		return message, BaseCommandCopySuppressed
	}
	spec := keySpecFromKeyMsg(message)
	if spec == "" {
		return message, BaseCommandCopyAllowed
	}
	if m.keymapClaimsKey(contexts, spec) || m.pendingChordClaimsKey(contexts, spec) {
		return message, BaseCommandCopySuppressed
	}
	return message, BaseCommandCopyAllowed
}

// dispatchActiveLayoutGlobalAction executes global actions when an active
// layout binding or pending chord owns the press in a selection surface.
// Rust #71421: selection mode must not swallow a bound active key.
func (m *Model) dispatchActiveLayoutGlobalAction(msg keymsg.KeyMsg, keySpec string) (bool, bubbletea.Cmd) {
	if m == nil || keySpec == "" {
		return false, nil
	}
	if m.keyMatches("global", "toggle_raw_output", keySpec) {
		return true, m.toggleRawOutputMode()
	}
	if m.keyMatches("global", "open_transcript", keySpec) {
		return true, m.openTranscriptOverlay()
	}
	if m.keyMatches("global", "find_transcript", keySpec) {
		return true, m.openTranscriptFind()
	}
	if m.keyMatches("global", "select_transcript", keySpec) {
		return true, m.beginTranscriptSelection()
	}
	if m.keyMatches("global", "clear_terminal", keySpec) {
		return true, m.clearTerminalForCommand()
	}
	if m.keyMatches("global", "open_agents", keySpec) {
		return true, m.applyAgentsCommand()
	}
	if m.canHideAllSidebars() && m.keyMatches("global", "hide_all_sidebars", keySpec) {
		return true, m.hideAllSidebars()
	}
	if m.keyMatches("global", "copy", keySpec) {
		m.copyLastAgentResponse()
		return true, nil
	}
	return false, nil
}

// triggerConfiguredKeyChord completes an active-layout chord that was claimed
// while a selection owns the input. Rust's chord matcher completes a bound
// chord against the active key even though the selection event itself stays
// with the selection; Go stores the selected leader actions in
// leaderChordActions, so dispatch the claimed action directly.
func (m *Model) triggerConfiguredKeyChord(keySpec string) (bool, bubbletea.Cmd) {
	if m == nil || keySpec == "" {
		return false, nil
	}
	if m.leaderChordPending {
		action, ok := m.leaderChordActions[keySpec]
		if ok {
			m.clearLeaderChord()
			return true, m.dispatchLeaderAction(action)
		}
	}
	if m.pendingKeyChordPrefix != "" {
		chord := m.pendingKeyChordPrefix + " " + keySpec
		if m.keymapClaimsKey(m.layoutKeymapContexts(), chord) {
			m.activeKeyChord = ""
			m.pendingKeyChordPrefix = chord
			m.pendingKeyChordStarted = m.currentTime()
			if handled, cmd := m.handleKeyChordKey(keySpec, m.currentTime()); handled {
				return true, cmd
			}
			m.pendingKeyChordPrefix = ""
			m.pendingKeyChordStarted = time.Time{}
		}
	}
	return false, nil
}

// updateOverlaySelectionKey is the active-layout aware entry for transcript
// selection mode. Rust #71421 gives selection controls (including base-layout
// Command+C) precedence unless the active layout binding or a pending chord
// claims the press.
func (m *Model) updateOverlaySelectionKey(msg keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.overlay == nil || !m.overlay.SelectionActive() {
		return nil
	}
	keySpec := keySpecFromKeyMsg(msg)
	if handled, cmd := m.handleKeyChordKey(keySpec, m.currentTime()); handled {
		return cmd
	}
	if handled, cmd := m.handleLeaderChordKey(keySpec, markMarkdownOnly); handled {
		return cmd
	}
	// Rust KeymapContextSet::transcript() exposes only explicit selection/Find
	// actions plus pager movement; global.toggle_raw_output and other unrelated
	// global actions remain inactive while selection owns the transcript.
	if m.baseCommandCopy == BaseCommandCopySuppressed &&
		(m.keyMatches("global", "select_transcript", keySpec) || m.keyMatches("global", "find_transcript", keySpec)) {
		if handled, cmd := m.dispatchActiveLayoutGlobalAction(msg, keySpec); handled {
			return cmd
		}
	}
	return m.updateTranscriptSelectionKey(m.baseCommandCopy.SelectionKey(msg))
}

// resolveComposerEditorBinding translates an active-layout binding for the
// two grapheme deletion editor actions into the native key shape the composer
// understands. Native Backspace/Delete already take that path and are left
// untouched. Rust's editor keymap resolves these actions before textarea input
// (textarea.rs::input_with_keymap), so a remapped Command+C deletion must not
// fall through as a literal non-ASCII character or a copy key.
func (m *Model) resolveComposerEditorBinding(message keymsg.KeyMsg) keymsg.KeyMsg {
	if m == nil || message.IsRelease {
		return message
	}
	if message.Type == keymsg.KeyBackspace || message.Type == keymsg.KeyCtrlH || message.Type == keymsg.KeyDelete {
		return message
	}
	spec := keySpecFromKeyMsg(message)
	if spec == "" {
		return message
	}
	if m.keyMatches("editor", "delete_backward", spec) {
		return keymsg.KeyMsg{Type: keymsg.KeyBackspace}
	}
	if m.keyMatches("editor", "delete_forward", spec) {
		return keymsg.KeyMsg{Type: keymsg.KeyDelete}
	}
	return message
}

// keymapCaptureActive reports Rust's KeymapContextSet::captures_raw_keys: the
// remap dialog records the character the user actually pressed.
func (m *Model) keymapCaptureActive() bool {
	return m != nil && m.modal != nil && m.modal.keymapCapture != nil
}

// layoutKeymapContexts mirrors Rust App::active_keymap_contexts and the
// surface-specific additions from App::key_chord_contexts (#71421). Go's keymap
// catalog encodes the same actions; the returned context names are matched
// against KeymapConfigActions with the exclusions below.
func (m *Model) layoutKeymapContexts() map[string]bool {
	contexts := map[string]bool{"global": true}
	if m == nil {
		return contexts
	}
	// Modals and the retained warnings viewer each own input on a list
	// surface. Go's modal model covers every picker and selection view.
	if m.modal != nil || m.warningsView != nil {
		contexts["list"] = true
		if m.warningsView != nil && m.modal == nil {
			contexts["warnings"] = true
		}
		if m.modal != nil && m.modal.kind == ModalKindApproval {
			contexts["approval"] = true
		}
		return contexts
	}
	// A focused sidebar chooser/reader/document has its own surface. The
	// chooser intentionally does not expose the composer or chat contexts.
	if m.sidebarChooserVisible() && m.sidebarChooserFocused {
		contexts["list"] = true
		contexts["chooser"] = true
		return contexts
	}
	if m.sidebarDocumentVisible() && m.sidebarChooserFocused {
		if tab := m.sidebarDocumentActiveTab(); tab != nil {
			if tab.PathScroll != nil {
				contexts["list"] = true
				return contexts
			}
			if tab.Find.active() {
				delete(contexts, "global")
				contexts["editor"] = true
				return contexts
			}
			if tab.Selection.active {
				contexts["pager"] = true
				contexts["global"] = true
				return contexts
			}
		}
		contexts["pager"] = true
		return contexts
	}
	if m.sidebarReaderFocused {
		contexts["pager"] = true
		contexts["list"] = true
		return contexts
	}
	if m.agentsOverview != nil {
		if m.agentsOverviewCenterOwnsInput() {
			// Rust KeymapContextSet::command_center_navigation: list + agents +
			// pane-direction and main-composer-focus additions on the dashboard.
			contexts["list"] = true
			contexts["agents"] = true
			contexts["global"] = true
			return contexts
		}
		if m.agentsOverviewWorkspaceOpen() {
			// A docked Command Center with the conversation focused leaves the
			// agents context and returns to the normal chat composer/editor set.
			contexts["chat"] = true
			contexts["composer"] = true
			contexts["editor"] = true
			if m.vimMode {
				contexts["vim_normal"] = true
				contexts["vim_operator"] = true
				contexts["vim_text_object"] = true
			}
			return contexts
		}
		delete(contexts, "global")
		contexts["agents"] = true
		return contexts
	}
	if m.overlay != nil {
		if m.overlay.FindEditing() {
			delete(contexts, "global")
			contexts["editor"] = true
			return contexts
		}
		if m.overlay.SelectionActive() {
			contexts["pager"] = true
			contexts["global"] = true
			contexts["transcript"] = true
			return contexts
		}
		if m.backtrack.OverlayPreviewActive {
			contexts["pager"] = true
			contexts["global"] = true
			contexts["browsing"] = true
			return contexts
		}
		if m.overlayTranscript {
			contexts["pager"] = true
			contexts["global"] = true
			contexts["transcript"] = true
			return contexts
		}
		delete(contexts, "global")
		contexts["pager"] = true
		return contexts
	}
	if m.mainFind.active() {
		delete(contexts, "global")
		contexts["editor"] = true
		return contexts
	}
	if m.activityFocus.active {
		contexts["list"] = true
		contexts["global"] = true
		contexts["activity"] = true
		return contexts
	}
	if m.composerSelection.active {
		// Composer selection is an editable overlay: its chord and editor
		// bindings remain active while the highlighted draft is still owned.
		contexts["chat"] = true
		contexts["composer"] = true
		contexts["editor"] = true
		return contexts
	}

	if m.shortcutOverlay {
		contexts["list"] = true
		return contexts
	}
	if m.quickDialMenu {
		contexts["list"] = true
		return contexts
	}
	contexts["chat"] = true
	contexts["composer"] = true
	contexts["editor"] = true
	if m.vimMode {
		contexts["vim_normal"] = true
		contexts["vim_operator"] = true
		contexts["vim_text_object"] = true
	}
	return contexts
}

// keymapClaimsKey reports whether a single binding in one of the focused
// contexts already uses spec. It follows Rust KeymapContextSet::contains_action
// for the surface exclusions that affect which bindings can take a layout key.
func (m *Model) keymapClaimsKey(contexts map[string]bool, spec string) bool {
	if m == nil || m.keymapConfig == nil || spec == "" || len(contexts) == 0 {
		return false
	}
	filter := codextui.KeymapActionFilter{FastModeEnabled: m.featureSettings["fast_mode"]}
	for _, action := range codextui.KeymapConfigActions(filter) {
		if !contexts[action.Context] || !m.layoutContextContainsAction(contexts, action) {
			continue
		}
		if codextui.KeymapActionHasBinding(m.keymapConfig, action.Context, action.Action, spec) {
			return true
		}
	}
	return false
}

func (m *Model) layoutContextContainsAction(contexts map[string]bool, action codextui.KeymapAction) bool {
	ctx := action.Context
	name := action.Action
	// Activity focus admits list navigation and only these global actions.
	if contexts["activity"] && ctx != "list" && ctx != "global" {
		return false
	}
	if contexts["activity"] && ctx == "global" &&
		name != "focus_activity" && name != "find_transcript" && name != "select_transcript" {
		return false
	}
	// Transcript overlay/select contexts expose pager movements, selection and
	// Find, not unrelated global or pager-close actions.
	if contexts["transcript"] && ctx == "global" &&
		name != "open_transcript" && name != "find_transcript" && name != "select_transcript" {
		return false
	}
	if contexts["transcript"] && ctx == "chat" &&
		name != "toggle_voice" {
		return false
	}
	if contexts["transcript"] && ctx == "composer" {
		return false
	}
	if contexts["warnings"] && ctx == "list" && name == "accept" {
		return false
	}
	if contexts["warnings"] && ctx == "global" &&
		name != "open_warnings" && name != "copy" {
		return false
	}
	// Sidebar chooser has pane/list actions but not chat/composer defaults.
	if contexts["chooser"] && (ctx == "chat" || ctx == "composer" || ctx == "editor") {
		return false
	}
	return true
}

// pendingChordClaimsKey reports whether the press would advance a leader or
// explicit chord that already started, which must keep the original event.
func (m *Model) pendingChordClaimsKey(contexts map[string]bool, spec string) bool {
	if m == nil || spec == "" {
		return false
	}
	if m.leaderChordPending {
		if action, ok := m.leaderChordActions[spec]; ok {
			if m.layoutContextContainsAction(contexts, codextui.KeymapAction{Context: strings.SplitN(action, ".", 2)[0], Action: strings.SplitN(action, ".", 2)[1]}) {
				return true
			}
		}
	}
	if prefix := strings.TrimSpace(m.pendingKeyChordPrefix); prefix != "" {
		if m.keymapClaimsKey(contexts, prefix+" "+spec) {
			return true
		}
	}
	if prefix := strings.TrimSpace(m.activeKeyChord); prefix != "" {
		if m.keymapClaimsKey(contexts, prefix+" "+spec) {
			return true
		}
	}
	return false
}
