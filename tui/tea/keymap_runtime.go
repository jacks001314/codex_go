package tea

import (
	"fmt"
	"strings"
	"unicode"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
)

const keymapCaptureViewID = "keymap-capture"

type keymapCaptureIntent string

const (
	keymapCaptureReplaceAll      keymapCaptureIntent = "replace_all"
	keymapCaptureAdd             keymapCaptureIntent = "add_alternate"
	keymapCaptureReplaceOne      keymapCaptureIntent = "replace_one"
	keymapCaptureChordReplaceAll keymapCaptureIntent = "replace_all_chord"
	keymapCaptureChordAdd        keymapCaptureIntent = "add_alternate_chord"
	// keymapCaptureLeader captures the completion key of a leader <key> spec
	// (Rust #52273, keymap_setup/capture.rs:97-98,161-162).
	keymapCaptureLeader keymapCaptureIntent = "leader_chord"
)

type keymapCaptureState struct {
	Context      string
	Action       string
	Intent       keymapCaptureIntent
	OldKey       string
	ChordFirst   string
	ErrorMessage string
}

func (m *Model) applyKeymapCommand(args string) {
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "":
		m.openKeymapPicker("", "")
		return
	case "debug":
		m.State.AddMessage(codextui.RoleSystem, strings.TrimSpace(codextui.RenderKeymapCatalogWithConfig(codextui.KeymapActionFilter{FastModeEnabled: m.featureSettings["fast_mode"]}, m.keymapConfig)))
		m.notice = "Keymap debug"
		return
	default:
		m.notice = "Usage: /keymap [debug]"
		m.addErrorHistoryMessage(m.notice)
		return
	}
}

func (m *Model) applyKeymapEdit(edit codextui.KeymapEdit) (*codextui.KeymapConfig, string, error) {
	if m == nil {
		return nil, "", fmt.Errorf("model is nil")
	}
	// Rust #46910: keymap edits report their outcome in the transcript.
	m.activityFollow = true
	next := m.keymapConfig.Clone()
	if edit.Operation == codextui.KeymapEditUnset {
		if err := next.Unset(edit.Context, edit.Action); err != nil {
			return nil, "", err
		}
	} else if err := next.Set(edit.Context, edit.Action, edit.Bindings); err != nil {
		return nil, "", err
	}
	if err := next.Validate(); err != nil {
		return nil, "", err
	}
	if m.onKeymapEdit != nil {
		return m.onKeymapEdit(edit)
	}
	return next, "", nil
}

func (m *Model) openKeymapActionMenu(context string, action string) {
	if m == nil {
		return
	}
	descriptor, ok := codextui.FindKeymapAction(context, action)
	if !ok {
		m.notice = fmt.Sprintf("Keymap: unknown action %s.%s", context, action)
		m.openKeymapPicker("", "")
		return
	}
	m.keymapSelectedContext = context
	m.keymapSelectedAction = action
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, context, action)
	custom := m.keymapConfig.HasCustomBinding(context, action)
	leaderPrefixes, leaderErr := codextui.LeaderKeybindings(m.keymapConfig)
	m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewKeymapActionMenuView(chatwidget.KeymapActionItem{
		Context:          context,
		Action:           action,
		Description:      descriptor.Description,
		Bindings:         bindings,
		HasCustomBinding: &custom,
		LeaderAvailable:  leaderErr == nil && len(leaderPrefixes) > 0,
		IsLeaderAction:   action == "leader",
	}))
}

func (m *Model) openKeymapReplaceBindingMenu(context string, action string) {
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, context, action)
	m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewKeymapReplaceBindingMenuView(chatwidget.KeymapActionItem{
		Context:  context,
		Action:   action,
		Bindings: bindings,
	}))
}

func isKeymapModalID(id string) bool {
	switch id {
	case chatwidget.KeymapPickerViewID, chatwidget.KeymapActionMenuViewID, chatwidget.KeymapReplaceBindingMenuViewID, keymapCaptureViewID:
		return true
	default:
		return false
	}
}

func (m *Model) applyKeymapModalOption(viewID string, optionID string) bubbletea.Cmd {
	switch viewID {
	case chatwidget.KeymapPickerViewID:
		if optionID == "debug" {
			m.State.AddMessage(codextui.RoleSystem, strings.TrimSpace(codextui.RenderKeymapCatalogWithConfig(codextui.KeymapActionFilter{FastModeEnabled: m.featureSettings["fast_mode"]}, m.keymapConfig)))
			m.notice = "Keymap debug"
			return nil
		}
		context, action, ok := strings.Cut(optionID, ":")
		if !ok {
			m.notice = "Keymap: invalid action selection"
			return nil
		}
		m.openKeymapActionMenu(context, action)
	case chatwidget.KeymapActionMenuViewID:
		context, action := m.keymapSelectedContext, m.keymapSelectedAction
		switch optionID {
		case "set":
			m.openKeymapCapture(context, action, keymapCaptureReplaceAll, "")
		case "add":
			m.openKeymapCapture(context, action, keymapCaptureAdd, "")
		case "set_chord":
			m.openKeymapCapture(context, action, keymapCaptureChordReplaceAll, "")
		case "add_chord":
			m.openKeymapCapture(context, action, keymapCaptureChordAdd, "")
		case "replace_one":
			m.openKeymapReplaceBindingMenu(context, action)
		case "leader_set":
			m.openKeymapCapture(context, action, keymapCaptureLeader, "")
		case "leader_config":
			m.openKeymapActionMenu("global", "leader")
		case "unset":
			return m.applyKeymapUnset(context, action)
		case "back":
			m.openKeymapPicker(context, action)
		}
	case chatwidget.KeymapReplaceBindingMenuViewID:
		m.openKeymapCapture(m.keymapSelectedContext, m.keymapSelectedAction, keymapCaptureReplaceOne, optionID)
	}
	return nil
}

func (m *Model) cancelKeymapModal(viewID string) bubbletea.Cmd {
	switch viewID {
	case chatwidget.KeymapActionMenuViewID:
		m.openKeymapPicker(m.keymapSelectedContext, m.keymapSelectedAction)
	case chatwidget.KeymapReplaceBindingMenuViewID, keymapCaptureViewID:
		m.openKeymapActionMenu(m.keymapSelectedContext, m.keymapSelectedAction)
	default:
		m.notice = "Cancelled"
	}
	return nil
}

func (m *Model) openKeymapCapture(context string, action string, intent keymapCaptureIntent, oldKey string) {
	m.keymapSelectedContext = context
	m.keymapSelectedAction = action
	m.replaceModal(&modalState{
		id:    keymapCaptureViewID,
		kind:  ModalKindGeneric,
		title: "Remap Shortcut",
		keymapCapture: &keymapCaptureState{
			Context: context,
			Action:  action,
			Intent:  intent,
			OldKey:  oldKey,
		},
	})
	m.notice = ""
}

func (m *Model) updateKeymapCapture(message keymsg.KeyMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil || m.modal.keymapCapture == nil {
		return nil
	}
	if message.Type == keymsg.KeyEsc || message.Type == keymsg.KeyCtrlC {
		m.openKeymapActionMenu(m.modal.keymapCapture.Context, m.modal.keymapCapture.Action)
		return nil
	}
	key := keySpecFromKeyMsg(message)
	if key == "" {
		m.modal.keymapCapture.ErrorMessage = "That key is not supported by `tui.keymap`."
		return nil
	}
	capture := *m.modal.keymapCapture
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, capture.Context, capture.Action)
	if capture.Intent == keymapCaptureChordReplaceAll || capture.Intent == keymapCaptureChordAdd {
		if capture.ChordFirst == "" {
			if key == "esc" {
				m.openKeymapActionMenu(capture.Context, capture.Action)
				return nil
			}
			capture.ChordFirst = key
			m.modal.keymapCapture.ChordFirst = key
			m.modal.keymapCapture.ErrorMessage = ""
			return nil
		}
		key = capture.ChordFirst + " " + key
	}
	nextBindings := []string{key}
	switch capture.Intent {
	case keymapCaptureLeader:
		// The captured key is the completion of a shared leader shortcut, so the
		// stored spec becomes leader <key> (Rust #52273, capture.rs:161-162).
		key = "leader " + key
		nextBindings = []string{key}
	case keymapCaptureAdd:
		for _, binding := range bindings {
			if binding == key {
				m.openKeymapPicker(capture.Context, capture.Action)
				m.notice = fmt.Sprintf("No change: `%s.%s` already uses `%s`.", capture.Context, capture.Action, key)
				return nil
			}
		}
		nextBindings = append(append([]string(nil), bindings...), key)
	case keymapCaptureChordAdd:
		for _, binding := range bindings {
			if binding == key {
				m.openKeymapPicker(capture.Context, capture.Action)
				m.notice = fmt.Sprintf("No change: `%s.%s` already uses `%s`.", capture.Context, capture.Action, key)
				return nil
			}
		}
		nextBindings = append(append([]string(nil), bindings...), key)
	case keymapCaptureReplaceOne:
		nextBindings = append([]string(nil), bindings...)
		replaced := false
		for index, binding := range nextBindings {
			if binding == capture.OldKey {
				nextBindings[index] = key
				replaced = true
			}
		}
		if !replaced {
			m.modal.keymapCapture.ErrorMessage = fmt.Sprintf("`%s.%s` no longer uses `%s`.", capture.Context, capture.Action, capture.OldKey)
			return nil
		}
	}
	next, messageText, err := m.applyKeymapEdit(codextui.KeymapEdit{Operation: codextui.KeymapEditSet, Context: capture.Context, Action: capture.Action, Bindings: nextBindings})
	if err != nil {
		m.modal.keymapCapture.ErrorMessage = err.Error()
		return nil
	}
	m.keymapConfig = next.Clone()
	if strings.TrimSpace(messageText) == "" {
		messageText = fmt.Sprintf("Remapped `%s.%s` to `%s`.", capture.Context, capture.Action, key)
	}
	m.openKeymapPicker(capture.Context, capture.Action)
	m.notice = messageText
	return nil
}

func (m *Model) applyKeymapUnset(context string, action string) bubbletea.Cmd {
	next, messageText, err := m.applyKeymapEdit(codextui.KeymapEdit{Operation: codextui.KeymapEditUnset, Context: context, Action: action})
	if err != nil {
		m.openKeymapActionMenu(context, action)
		m.notice = "Keymap: " + err.Error()
		return nil
	}
	m.keymapConfig = next.Clone()
	if strings.TrimSpace(messageText) == "" {
		messageText = fmt.Sprintf("Removed custom binding for `%s.%s`.", context, action)
	}
	m.openKeymapPicker(context, action)
	m.notice = messageText
	return nil
}

func (m *Model) renderKeymapCapture() string {
	if m == nil || m.modal == nil || m.modal.keymapCapture == nil {
		return ""
	}
	capture := m.modal.keymapCapture
	descriptor, _ := codextui.FindKeymapAction(capture.Context, capture.Action)
	bindings, _, _ := codextui.ResolvedKeymapBindings(m.keymapConfig, capture.Context, capture.Action)
	current := "unbound"
	if len(bindings) > 0 {
		current = strings.Join(codextui.KeymapDisplayBindings(m.keymapConfig, bindings), ", ")
	}
	prompt := "Press the new key now. Esc cancels."
	if capture.Intent == keymapCaptureLeader {
		prompt = "Press the key that follows the configured leader. Esc cancels."
	} else if capture.Intent == keymapCaptureChordReplaceAll || capture.Intent == keymapCaptureChordAdd {
		if capture.ChordFirst == "" {
			prompt = "Press the first key of the chord. Esc cancels."
		} else {
			prompt = "First key: " + capture.ChordFirst + ". Press the second key. Esc cancels."
		}
	}
	lines := []string{
		"Remap Shortcut",
		fmt.Sprintf("Action: %s  %s.%s", descriptor.Label, capture.Context, capture.Action),
		"Current: " + current,
		prompt,
	}
	if capture.ErrorMessage != "" {
		lines = append(lines, "", "Error: "+capture.ErrorMessage)
	}
	return strings.Join(lines, "\n")
}

func (m *Model) keyMatches(context string, action string, keySpec string) bool {
	if keySpec == "" {
		return false
	}
	if chord := strings.TrimSpace(m.activeKeyChord); chord != "" &&
		codextui.KeymapActionHasBinding(m.keymapConfig, context, action, chord) {
		return true
	}
	return codextui.KeymapActionHasBinding(m.keymapConfig, context, action, keySpec)
}

// KeySpecFromKeyMsg normalizes a key event into the canonical binding spec
// form (`ctrl-f`, `alt-enter`, `f`, ...) used by the keymap tables.
func KeySpecFromKeyMsg(message keymsg.KeyMsg) string {
	return keySpecFromKeyMsg(message)
}

func keySpecFromKeyMsg(message keymsg.KeyMsg) string {
	spec := baseKeySpecFromKeyMsg(message)
	key := keymsg.Key(message)
	// Bubble Tea v2 carries the super/cmd modifier, which the keymap runtime can
	// now route: Rust honours `super` bindings end to end (#53754).
	if spec == "" || !key.Super {
		return spec
	}
	return addSuperModifier(spec)
}

// addSuperModifier inserts `super` in front of each stroke's key name, after
// the other modifiers (ctrl-alt-shift-super order).
func addSuperModifier(spec string) string {
	strokes := strings.Split(spec, " ")
	for index, stroke := range strokes {
		if stroke == "" || stroke == "leader" {
			continue
		}
		parts := strings.Split(stroke, "-")
		last := parts[len(parts)-1]
		parts = append(parts[:len(parts)-1], "super", last)
		strokes[index] = strings.Join(parts, "-")
	}
	return strings.Join(strokes, " ")
}

func baseKeySpecFromKeyMsg(message keymsg.KeyMsg) string {
	key := keymsg.Key(message)
	// Ctrl+/ is commonly encoded as the C0 unit-separator byte (0x1f).
	// Bubble Tea exposes that byte as Ctrl+_, while Rust/crossterm normalizes
	// the same byte to Ctrl+7 for Ctrl+/ compatibility.
	if key.Type == keymsg.KeyCtrlUnderscore && !key.Alt {
		return "ctrl-7"
	}
	// Ctrl+Space is delivered as the NUL byte/character. On the ANSI byte path
	// bubbletea surfaces a lone NUL as KeyCtrlAt (keyNUL) with no runes; on the
	// Windows console path (VK_SPACE with Ctrl) conhost reports a KEY_EVENT_RECORD
	// whose Char is NUL, which bubbletea's coninput reader surfaces as KeyRunes
	// with a single NUL rune. Rust normalizes a NUL character to Ctrl+Space
	// (tui/src/key_hint.rs: `0x00 => Some(' ')`), so both shapes must resolve to
	// `ctrl-space` instead of the `ctrl-@` spelling that Key.String() would
	// otherwise produce. Ctrl+/ is the 0x1f byte handled above, not this path.
	if key.Type == keymsg.KeyCtrlAt && !key.Alt {
		return "ctrl-space"
	}
	if key.Type == keymsg.KeyRunes && len(key.Runes) == 1 && key.Runes[0] == 0 && !key.Alt && !key.Paste {
		return "ctrl-space"
	}
	if key.Type == keymsg.KeyRunes {
		if len(key.Runes) != 1 || key.Paste {
			return ""
		}
		r := key.Runes[0]
		parts := []string{}
		// Terminals that honour modifyOtherKeys or the Kitty keyboard protocol
		// report Ctrl+/ as the printable '/' rune carrying the ctrl modifier
		// instead of the C0 unit-separator byte. Rust matches the physical key,
		// so keep the modifier here or `ctrl+/` bindings never fire.
		if key.Mod.Contains(bubbletea.ModCtrl) {
			parts = append(parts, "ctrl")
		}
		if key.Alt {
			parts = append(parts, "alt")
		}
		if key.Mod.Contains(bubbletea.ModShift) || unicode.IsUpper(r) {
			parts = append(parts, "shift")
			r = unicode.ToLower(r)
		}
		if r == ' ' {
			parts = append(parts, "space")
		} else if r == '-' {
			parts = append(parts, "minus")
		} else {
			parts = append(parts, string(r))
		}
		normalized, err := codextui.NormalizeKeybindingSpec(strings.Join(parts, "-"))
		if err != nil {
			return ""
		}
		return normalized
	}
	raw := strings.ReplaceAll(message.String(), "+", "-")
	switch raw {
	case "pgup":
		raw = "page-up"
	case "pgdown":
		raw = "page-down"
	case " ":
		raw = "space"
	}
	normalized, err := codextui.NormalizeKeybindingSpec(raw)
	if err != nil {
		return ""
	}
	return normalized
}
