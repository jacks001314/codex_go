package tui

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"codex_go/keymapschema"
)

const MaxFunctionKey = 24

type KeymapConfig struct {
	bindings map[string]map[string][]string
}

type KeymapEditOperation string

const (
	KeymapEditSet    KeymapEditOperation = "set"
	KeymapEditUnbind KeymapEditOperation = "unbind"
	KeymapEditUnset  KeymapEditOperation = "unset"
)

type KeymapEdit struct {
	Operation KeymapEditOperation
	Context   string
	Action    string
	Bindings  []string
}

type KeymapCommandResult struct {
	Text    string
	Config  *KeymapConfig
	Mutated bool
}

type KeymapEditApplier func(edit KeymapEdit) (*KeymapConfig, string, error)

func NewKeymapConfig() *KeymapConfig {
	return &KeymapConfig{bindings: map[string]map[string][]string{}}
}

func (c *KeymapConfig) Clone() *KeymapConfig {
	out := NewKeymapConfig()
	if c == nil {
		return out
	}
	for context, actions := range c.bindings {
		for action, bindings := range actions {
			out.setRaw(context, action, bindings)
		}
	}
	return out
}

func (c *KeymapConfig) Set(context string, action string, bindings []string) error {
	context, action, err := normalizeKeymapTarget(context, action)
	if err != nil {
		return err
	}
	normalized := make([]string, 0, len(bindings))
	seen := map[string]bool{}
	for _, binding := range bindings {
		value, err := NormalizeKeybindingSpec(binding)
		if err != nil {
			return err
		}
		if seen[value] {
			return fmt.Errorf("duplicate keybinding `%s` for %s.%s", value, context, action)
		}
		seen[value] = true
		if isPermissionModeShortcut(context, action) && permissionShortcutUsesPrintableKey(value) {
			return fmt.Errorf("tui.keymap.chat.%s: printable keys are reserved for text input", action)
		}
		normalized = append(normalized, value)
	}
	c.setRaw(context, action, normalized)
	return nil
}

func isPermissionModeShortcut(context string, action string) bool {
	return context == "chat" && (action == "previous_permission_mode" || action == "next_permission_mode")
}

func permissionShortcutUsesPrintableKey(binding string) bool {
	parts := strings.Split(binding, "-")
	key := parts[len(parts)-1]
	for _, modifier := range parts[:len(parts)-1] {
		switch modifier {
		case "ctrl", "alt", "super", "cmd", "command":
			return false
		}
	}
	if key == "space" {
		return true
	}
	runes := []rune(key)
	return len(runes) == 1 && unicode.IsPrint(runes[0])
}

func (c *KeymapConfig) Unset(context string, action string) error {
	context, action, err := normalizeKeymapTarget(context, action)
	if err != nil {
		return err
	}
	if c == nil || c.bindings == nil {
		return nil
	}
	actions := c.bindings[context]
	delete(actions, action)
	if len(actions) == 0 {
		delete(c.bindings, context)
	}
	return nil
}

func (c *KeymapConfig) Binding(context string, action string) ([]string, bool) {
	if c == nil {
		return nil, false
	}
	actions := c.bindings[strings.TrimSpace(context)]
	if actions == nil {
		return nil, false
	}
	bindings, ok := actions[strings.TrimSpace(action)]
	if !ok {
		return nil, false
	}
	return append([]string(nil), bindings...), true
}

func (c *KeymapConfig) HasCustomBinding(context string, action string) bool {
	_, ok := c.Binding(context, action)
	return ok
}

func (c *KeymapConfig) setRaw(context string, action string, bindings []string) {
	if c.bindings == nil {
		c.bindings = map[string]map[string][]string{}
	}
	if c.bindings[context] == nil {
		c.bindings[context] = map[string][]string{}
	}
	c.bindings[context][action] = append([]string(nil), bindings...)
}

func KeymapConfigFromConfigValues(values map[string]any) (*KeymapConfig, error) {
	config := NewKeymapConfig()
	configuredFrom := map[string]string{}
	keymap, ok, err := keymapTableFromValues(values)
	if err != nil || !ok {
		return config, err
	}
	for context, rawContext := range keymap {
		context = strings.TrimSpace(context)
		if _, ok := knownKeymapConfigContexts()[context]; !ok && !keymapschema.KnownContext(context) {
			// Rust #54766 removed serde's `deny_unknown_fields` from the keymap
			// structs: an unknown context (or an action misplaced at the keymap
			// root) is ignored during deserialization and left to the shared
			// strict-config policy instead of failing non-strict loads.
			continue
		}
		actionValues, ok := rawContext.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tui.keymap.%s must be a table", context)
		}
		for action, rawBinding := range actionValues {
			// Upstream action names that Go implements under a different name
			// (Rust `config/src/tui_keymap.rs`) stay valid and bind the Go
			// target, so a Rust-authored config keeps working (#54766).
			targetContext, targetAction, _ := keymapschema.ResolveAlias(context, action)
			if _, ok := knownKeymapConfigActions(targetContext)[targetAction]; !ok {
				// Unknown actions are ignored for the same reason.
				continue
			}
			bindings, err := parseKeybindingsConfigValue(rawBinding)
			if err != nil {
				return nil, fmt.Errorf("tui.keymap.%s.%s: %w", context, action, err)
			}
			targetKey := targetContext + "." + targetAction
			sourceKey := context + "." + action
			if previous, ok := configuredFrom[targetKey]; ok && previous != sourceKey {
				return nil, fmt.Errorf("tui.keymap.%s and tui.keymap.%s both configure %s", previous, sourceKey, targetKey)
			}
			configuredFrom[targetKey] = sourceKey
			config.setRaw(targetContext, targetAction, bindings)
		}
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return config, nil
}

func (c *KeymapConfig) Validate() error {
	if c == nil {
		return nil
	}
	for context, actions := range c.bindings {
		for action, bindings := range actions {
			if _, ok := knownKeymapConfigActions(context)[action]; !ok {
				return fmt.Errorf("unknown keymap action `%s` in context `%s`", action, context)
			}
			if err := validateDistinctKeymapBindings(context, action, bindings); err != nil {
				return err
			}
		}
	}
	for _, context := range orderedKeymapActionContexts() {
		seen := map[string]string{}
		for _, action := range orderedKeymapActions(context) {
			bindings, _, _ := ResolvedKeymapBindings(c, context, action)
			for _, binding := range bindings {
				if previous := seen[binding]; previous != "" && previous != action {
					return fmt.Errorf("keybinding `%s` is assigned to both %s.%s and %s.%s", binding, context, previous, context, action)
				}
				seen[binding] = action
			}
		}
	}
	// Rust #66562: plain digits 1-9 are reserved for Vim counts as action
	// bindings in the normal/operator/search contexts. Plain digit chord prefixes
	// 0-9 are reserved in those contexts, and plain `0` is reserved as a
	// text-object chord prefix. Standalone `0`, modified digits, and digit
	// completions remain available.
	if err := c.validateVimCountBindings(); err != nil {
		return err
	}
	// Rust #65774: chat row scrolling shares the main input surface with global,
	// chat, and composer actions, yields to editor/Vim editing, and reserves
	// Ctrl+Space for transcript selection. Pager shortcuts remain independent.
	if err := c.validateChatScrollBindings(); err != nil {
		return err
	}
	// Rust #70413: Back/Forward yield to existing bindings and chords, reserve
	// Ctrl+Space, and remain unique against the main input surface, the list,
	// and the agents contexts.
	if err := c.validateViewNavigationBindings(); err != nil {
		return err
	}
	// Rust #52273: an unusable leader prefix is a configuration error rather
	// than a silent fallback (tui/src/keymap/leader.rs:24-66).
	if _, err := LeaderKeybindings(c); err != nil {
		return err
	}
	return nil
}

// validateVimCountBindings mirrors Rust #66562's validate_conflicts and
// validate_reserved_strokes rules for Vim numeric prefixes.
func (c *KeymapConfig) validateVimCountBindings() error {
	for _, context := range []string{"vim_normal", "vim_operator", "vim_search", "vim_text_object"} {
		for _, action := range orderedKeymapActions(context) {
			bindings, _, _ := ResolvedKeymapBindings(c, context, action)
			path := "tui.keymap." + context + "." + action
			for _, binding := range bindings {
				if context != "vim_text_object" && isPlainVimCountDigit(binding, '1', '9') {
					return fmt.Errorf("Invalid `%s`: plain digits 1-9 are reserved for Vim counts. Choose a different binding.", path)
				}
				strokes := strings.Fields(binding)
				if len(strokes) != 2 || strokes[0] == "leader" {
					continue
				}
				prefix := strokes[0]
				reserved := false
				if context == "vim_text_object" {
					reserved = prefix == "0"
				} else {
					reserved = isPlainVimCountDigit(prefix, '0', '9')
				}
				if reserved {
					return fmt.Errorf("Invalid `%s` = `%s`: plain digit prefixes 0-9 are reserved for Vim counts. Choose a different chord prefix.", path, binding)
				}
			}
		}
	}
	return nil
}

func isPlainVimCountDigit(spec string, low byte, high byte) bool {
	return len(spec) == 1 && spec[0] >= low && spec[0] <= high
}

// validateChatScrollBindings mirrors the #65774 validation additions for the
// fullscreen chat row-scroll actions. They are evaluated in the main input
// surface and in every editor context, but not the pager, so a user may reuse a
// pager key for chat scrolling.
func (c *KeymapConfig) validateChatScrollBindings() error {
	for _, action := range []string{"scroll_up", "scroll_down"} {
		bindings, _, _ := ResolvedKeymapBindings(c, "chat", action)
		for _, binding := range bindings {
			for _, concrete := range c.concreteKeymapBindings(binding) {
				for _, stroke := range strings.Fields(concrete) {
					if stroke == "ctrl-space" {
						return fmt.Errorf("tui.keymap.chat.%s: %s is reserved for transcript selection", action, KeybindingDisplayLabel("ctrl-space"))
					}
					if chatScrollStrokeUsesPrintableKey(stroke) {
						return fmt.Errorf("tui.keymap.chat.%s: printable keys are reserved for text input", action)
					}
					if runtime.GOOS != "windows" && stroke == "ctrl-z" {
						return fmt.Errorf("tui.keymap.chat.%s: ctrl-z is reserved for suspend", action)
					}
					if reserved, ok := chatScrollReservedBinding(stroke); ok {
						return fmt.Errorf("tui.keymap.main: chat.%s uses a key reserved by `%s`", action, reserved)
					}
				}
			}
		}
		if otherContext, otherAction, binding, ok := c.chatScrollConflict(action, bindings, []string{"global", "chat", "composer"}); ok {
			return fmt.Errorf("tui.keymap.%s: keybinding `%s` is assigned to both chat.%s and %s.%s", otherContext, binding, action, otherContext, otherAction)
		}
		if otherContext, otherAction, binding, ok := c.chatScrollConflict(action, bindings, []string{"editor", "vim_normal", "vim_operator", "vim_search", "vim_text_object"}); ok {
			return fmt.Errorf("tui.keymap.%s: keybinding `%s` is assigned to both chat.%s and %s.%s", otherContext, binding, action, otherContext, otherAction)
		}
	}
	return nil
}

// concreteKeymapBindings expands `leader <key>` specs through the resolved
// leader prefixes. Rust validates the concrete prefix and completion strokes,
// and runtime dispatch sees the same chord, so conflict checks must compare the
// expanded spelling rather than the symbolic spec.
func (c *KeymapConfig) concreteKeymapBindings(binding string) []string {
	completion, ok := LeaderSpecCompletion(binding)
	if !ok {
		return []string{binding}
	}
	prefixes, err := LeaderKeybindings(c)
	if err != nil || len(prefixes) == 0 {
		return nil
	}
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		out = append(out, prefix+" "+completion)
	}
	return out
}

// chatScrollStrokeUsesPrintableKey mirrors key_hint::is_plain_text_key_event.
// A character or space without ctrl/alt/super is text input; on Windows an
// AltGr character arrives as Ctrl+Alt and is reserved the same way.
func chatScrollStrokeUsesPrintableKey(stroke string) bool {
	parts := strings.Split(stroke, "-")
	if len(parts) == 0 {
		return false
	}
	key := parts[len(parts)-1]
	if key != "space" && len([]rune(key)) != 1 {
		return false
	}
	ctrl, alt, superMod := false, false, false
	for _, modifier := range parts[:len(parts)-1] {
		switch modifier {
		case "ctrl", "control":
			ctrl = true
		case "alt", "option":
			alt = true
		case "super", "cmd", "command":
			superMod = true
		}
	}
	if runtime.GOOS == "windows" && ctrl && alt {
		return true
	}
	return !ctrl && !alt && !superMod
}

// chatScrollReservedBinding reports the fixed TUI action that reserves a
// concrete stroke. Rust runs the printable check first, then MAIN_RESERVED_BINDINGS.
func chatScrollReservedBinding(stroke string) (string, bool) {
	for _, reserved := range leaderReservedBindings {
		if stroke == reserved.Binding {
			return reserved.Action, true
		}
	}
	return "", false
}

// chatScrollConflict finds the first active action in contexts that uses one of
// the scroll bindings. chat.scroll_up and chat.scroll_down are skipped so the
// pair cannot report each other (their shared-context duplicate check already
// runs in Validate).
func (c *KeymapConfig) chatScrollConflict(action string, scrollBindings []string, contexts []string) (string, string, string, bool) {
	if len(scrollBindings) == 0 {
		return "", "", "", false
	}
	for _, context := range contexts {
		for _, otherAction := range orderedKeymapActions(context) {
			if context == "chat" && (otherAction == "scroll_up" || otherAction == "scroll_down") {
				continue
			}
			// The default leader prefix yields to a configured binding, so it is
			// not a fixed main action. An explicit leader collision is rejected by
			// the shared-context duplicate check above when it is unambiguous.
			if context == "global" && otherAction == "leader" {
				continue
			}
			bindings, _, _ := ResolvedKeymapBindings(c, context, otherAction)
			for _, binding := range bindings {
				for _, scrollBinding := range scrollBindings {
					for _, concreteScroll := range c.concreteKeymapBindings(scrollBinding) {
						for _, concreteOther := range c.concreteKeymapBindings(binding) {
							if concreteScroll == concreteOther {
								return context, otherAction, concreteScroll, true
							}
						}
					}
				}
			}
		}
	}
	return "", "", "", false
}

// orderedKeymapActionContexts follows the shared action registry's declaration
// order so the first conflict reported is stable (Rust #41285). Any context
// present only in the compatibility schema is appended alphabetically.
func orderedKeymapActionContexts() []string {
	contexts := []string{}
	seen := map[string]bool{}
	for _, action := range KeymapActions(KeymapActionFilter{FastModeEnabled: true}) {
		if !seen[action.Context] {
			seen[action.Context] = true
			contexts = append(contexts, action.Context)
		}
	}
	extra := []string{}
	for context := range knownKeymapConfigContexts() {
		if !seen[context] {
			extra = append(extra, context)
		}
	}
	sort.Strings(extra)
	return append(contexts, extra...)
}

func orderedKeymapActions(context string) []string {
	actions := []string{}
	seen := map[string]bool{}
	for _, descriptor := range KeymapActions(KeymapActionFilter{FastModeEnabled: true}) {
		if descriptor.Context != context || seen[descriptor.Action] {
			continue
		}
		seen[descriptor.Action] = true
		actions = append(actions, descriptor.Action)
	}
	extra := []string{}
	for action := range knownKeymapConfigActions(context) {
		if !seen[action] {
			extra = append(extra, action)
		}
	}
	sort.Strings(extra)
	return append(actions, extra...)
}

func validateDistinctKeymapBindings(context string, action string, bindings []string) error {
	seen := map[string]bool{}
	for _, binding := range bindings {
		if seen[binding] {
			return fmt.Errorf("duplicate keybinding `%s` for %s.%s", binding, context, action)
		}
		seen[binding] = true
	}
	return nil
}

func ResolvedKeymapBindings(config *KeymapConfig, context string, action string) ([]string, string, bool) {
	if config != nil {
		if bindings, ok := config.Binding(context, action); ok {
			return bindings, "custom", true
		}
		if context == "composer" {
			if bindings, ok := config.Binding("global", action); ok {
				return bindings, "custom global", true
			}
		}
		// Rust #70261: the new toggle_case defaults yield individually to any
		// explicitly configured vim_normal binding or chord prefix so enabling the
		// default never makes an existing user keymap invalid.
		if context == "vim_normal" && action == "toggle_case" {
			if descriptor, ok := FindKeymapAction(context, action); ok {
				used := map[string]bool{}
				chordPrefixes := map[string]bool{}
				if config.bindings != nil {
					for otherAction, configured := range config.bindings["vim_normal"] {
						if otherAction == action {
							continue
						}
						for _, binding := range configured {
							normalized, err := NormalizeKeybindingSpec(binding)
							if err != nil {
								continue
							}
							used[normalized] = true
							strokes := strings.Fields(normalized)
							if len(strokes) == 2 && strokes[0] != "leader" {
								chordPrefixes[strokes[0]] = true
							}
						}
					}
				}
				kept := make([]string, 0, len(descriptor.DefaultBindings))
				for _, binding := range descriptor.DefaultBindings {
					if used[binding] || chordPrefixes[binding] {
						continue
					}
					kept = append(kept, binding)
				}
				return kept, "default", false
			}
		}
		// Rust #70413: the new Back/Forward defaults yield individually to
		// explicitly configured bindings or chord prefixes in overlapping
		// contexts, and to an explicitly configured leader prefix. An explicitly
		// configured (including explicitly empty) navigation binding never takes
		// this fallback path.
		if context == "global" && (action == "back" || action == "forward") {
			if descriptor, ok := FindKeymapAction(context, action); ok {
				used := config.configuredOverlapBindingStrokes("global")
				chordPrefixes := config.configuredChordPrefixes("global")
				if leader, configured := config.Binding("global", "leader"); configured {
					for _, prefix := range leader {
						if normalized, err := NormalizeKeybindingSpec(prefix); err == nil {
							used[normalized] = true
						}
					}
				}
				kept := make([]string, 0, len(descriptor.DefaultBindings))
				for _, binding := range descriptor.DefaultBindings {
					if used[binding] || chordPrefixes[binding] {
						continue
					}
					kept = append(kept, binding)
				}
				return kept, "default", false
			}
		}
		// Rust #52273: voice mute moved from ctrl-x to f9 because ctrl-x is now
		// the default leader prefix; the f9 default yields to a main-surface f9
		// binding so it never shadows a shortcut the user already relies on
		// (tui/src/keymap.rs:674-681 voice_mute_default_is_shadowed, default at :1693).
		if context == "chat" && action == "toggle_voice_mute" && config.mainSurfaceBindingExists("f9") {
			return nil, "default", false
		}
		// Rust #52273 (keymap/leader.rs:13-22): the default ctrl-x leader prefix
		// yields to an existing ctrl-x alias anywhere in the keymap.
		if context == "global" && action == "leader" && config.contextAliasConfigured(defaultLeaderBinding) {
			return nil, "default", false
		}
		// Rust #46071: the default F8 binding for the voice-conversation toggle is
		// disabled when the main surface already uses F8, so the new default never
		// shadows an existing shortcut.
		if context == "chat" && action == "toggle_voice" && config.mainSurfaceBindingExists("f8") {
			return nil, "default", false
		}
		// The F2 warnings-viewer default yields to any main-surface binding of F2,
		// so a new default never shadows a shortcut the user already relies on.
		if context == "global" && action == "open_warnings" && config.mainSurfaceBindingExists("f2") {
			return nil, "default", false
		}
		// Rust #44424/#44433/#45255/#49517 (tui/src/keymap.rs:1396-1428): each
		// agents-dashboard default binding yields individually to a matching
		// configured binding on the agents, list, or global surface, so a new
		// default never shadows a shortcut the user already relies on. #49517
		// added a second `agents.search` default (f3 and /) next to the new
		// `agents.fork` default, so the guard works per binding like Rust's
		// retain loop instead of per action.
		if context == "agents" {
			if descriptor, ok := FindKeymapAction(context, action); ok {
				kept := make([]string, 0, len(descriptor.DefaultBindings))
				for _, binding := range descriptor.DefaultBindings {
					if !config.agentsAliasConfigured(binding) {
						kept = append(kept, binding)
					}
				}
				return kept, "default", false
			}
		}
	}
	if descriptor, ok := FindKeymapAction(context, action); ok {
		return append([]string(nil), descriptor.DefaultBindings...), "default", false
	}
	return nil, "unknown", false
}

// mainSurfaceBindingExists reports whether any configured main-surface action
// already binds the key. New defaults yield to an existing binding so they never
// shadow a shortcut the user already relies on (Rust #46071).
func (c *KeymapConfig) mainSurfaceBindingExists(key string) bool {
	if c == nil || c.bindings == nil {
		return false
	}
	for _, context := range []string{"global", "chat", "composer", "editor", "vim_normal", "vim_operator", "vim_text_object"} {
		for _, bindings := range c.bindings[context] {
			for _, binding := range bindings {
				if normalized, err := NormalizeKeybindingSpec(binding); err == nil && normalized == key {
					return true
				}
			}
		}
	}
	return false
}

// contextAliasConfigured reports whether any context in the keymap already binds
// the key. Rust scans the whole serialized keymap for this predicate
// (`configured_context_alias_is_used`, tui/src/keymap.rs:2591-2594), which is
// how the default leader prefix yields to an existing ctrl-x shortcut.
func (c *KeymapConfig) contextAliasConfigured(key string) bool {
	if c == nil || c.bindings == nil {
		return false
	}
	for _, actions := range c.bindings {
		for _, bindings := range actions {
			for _, binding := range bindings {
				if normalized, err := NormalizeKeybindingSpec(binding); err == nil && normalized == key {
					return true
				}
			}
		}
	}
	return false
}

// agentsAliasConfigured reports whether the agents, list, or global surface
// already binds the alias, which would shadow a newly added agents-dashboard
// default (Rust #44424/#44433). The default yields to those existing bindings.
func (c *KeymapConfig) agentsAliasConfigured(alias string) bool {
	if c == nil || c.bindings == nil {
		return false
	}
	for _, context := range []string{"agents", "list", "global"} {
		for _, bindings := range c.bindings[context] {
			for _, binding := range bindings {
				if normalized, err := NormalizeKeybindingSpec(binding); err == nil && normalized == alias {
					return true
				}
			}
		}
	}
	return false
}

func KeymapActionHasBinding(config *KeymapConfig, context string, action string, binding string) bool {
	normalized, err := NormalizeKeybindingSpec(binding)
	if err != nil {
		return false
	}
	bindings, _, _ := ResolvedKeymapBindings(config, context, action)
	for _, candidate := range bindings {
		// Rust's normalize_key_parts folds uppercase letters to shift+lowercase,
		// but punctuation keeps its literal Shift modifier. Match normalized
		// specs exactly so plain `~` and `shift-~` remain distinct bindings.
		if candidate == normalized {
			return true
		}
		// A `leader <key>` spec is active through the resolved prefix, so it
		// also matches the concrete `ctrl-x <key>` spelling (Rust #52273,
		// config/src/tui_keymap.rs:589-609).
		if completion, ok := LeaderSpecCompletion(candidate); ok {
			if prefixes, err := LeaderKeybindings(config); err == nil {
				for _, prefix := range prefixes {
					if prefix+" "+completion == normalized {
						return true
					}
				}
			}
		}
	}
	return false
}

// NormalizeKeybindingSpec normalizes one user-entered key spec
// (Rust config/src/tui_keymap.rs:578-609). Rust supports the two-stroke chord
// form (`ctrl-x ctrl-t`) and, since #52273, the symbolic `leader <key>` form, so
// both parse here; the leader rules can then reject a multi-stroke prefix with
// the upstream message.
func NormalizeKeybindingSpec(raw string) (string, error) {
	original := raw
	strokes := strings.Fields(strings.ToLower(strings.TrimSpace(raw)))
	if len(strokes) == 0 {
		return normalizeKeybindingStroke(raw)
	}
	if len(strokes) > maxKeyChordStrokes {
		return "", fmt.Errorf("invalid keybinding `%s`: key chords may contain at most %d strokes (for example `ctrl-x ctrl-s`).", original, maxKeyChordStrokes)
	}
	if strokes[0] == "leader" {
		if len(strokes) != 2 {
			return "", fmt.Errorf("invalid keybinding `%s`: `leader` must be followed by one key (for example `leader c`).", original)
		}
		completion, err := normalizeKeybindingStroke(strokes[1])
		if err != nil {
			return "", err
		}
		return "leader " + completion, nil
	}
	normalized := make([]string, 0, len(strokes))
	for _, stroke := range strokes {
		value, err := normalizeKeybindingStroke(stroke)
		if err != nil {
			return "", err
		}
		normalized = append(normalized, value)
	}
	return strings.Join(normalized, " "), nil
}

// maxKeyChordStrokes is Rust MAX_KEY_CHORD_STROKES
// (config/src/tui_keymap.rs:33).
const maxKeyChordStrokes = 2

// normalizeKeybindingStroke normalizes a single stroke of a binding spec.
func normalizeKeybindingStroke(raw string) (string, error) {
	original := raw
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", fmt.Errorf("keybinding cannot be empty. Use values like `ctrl-a` or `shift-enter`")
	}
	segments := strings.Split(lower, "-")
	filtered := make([]string, 0, len(segments))
	for _, segment := range segments {
		if segment != "" {
			filtered = append(filtered, segment)
		}
	}
	if len(filtered) == 0 {
		return "", fmt.Errorf("invalid keybinding `%s`. Use values like `ctrl-a`, `shift-enter`, or `page-down`", original)
	}

	modifiers := map[string]bool{"ctrl": false, "alt": false, "shift": false, "super": false}
	keySegments := []string{}
	sawKey := false
	for _, segment := range filtered {
		modifier := ""
		switch segment {
		case "ctrl", "control":
			modifier = "ctrl"
		case "alt", "option":
			modifier = "alt"
		case "shift":
			modifier = "shift"
		case "super", "cmd", "command":
			modifier = "super"
		}
		if !sawKey && modifier != "" {
			if modifiers[modifier] {
				return "", fmt.Errorf("duplicate modifier in keybinding `%s`. Use each modifier at most once", original)
			}
			modifiers[modifier] = true
			continue
		}
		sawKey = true
		keySegments = append(keySegments, segment)
	}
	if len(keySegments) == 0 {
		return "", fmt.Errorf("missing key in keybinding `%s`. Add a key name like `a`, `enter`, or `page-down`", original)
	}
	for _, segment := range keySegments {
		switch segment {
		case "ctrl", "control", "alt", "option", "shift", "super", "cmd", "command":
			return "", fmt.Errorf("invalid keybinding `%s`: modifiers must come before the key", original)
		}
	}
	key, err := normalizeKeyName(strings.Join(keySegments, "-"), original)
	if err != nil {
		return "", err
	}
	out := []string{}
	for _, modifier := range []string{"ctrl", "alt", "shift", "super"} {
		if modifiers[modifier] {
			out = append(out, modifier)
		}
	}
	out = append(out, key)
	normalized := strings.Join(out, "-")
	// Rust normalizes Ctrl+5 to Ctrl+] for key matching and conflict detection
	// (tui/src/key_hint.rs); some terminals encode Ctrl+] as Ctrl+5.
	if normalized == "ctrl-5" {
		normalized = "ctrl-]"
	}
	return normalized, nil
}

func HandleKeymapCommand(args string, config *KeymapConfig, apply KeymapEditApplier) (*KeymapCommandResult, error) {
	args = strings.TrimSpace(args)
	switch {
	case args == "", args == "list", args == "catalog":
		return &KeymapCommandResult{Text: strings.TrimSpace(RenderKeymapCatalogWithConfig(KeymapActionFilter{}, config)), Config: config.Clone()}, nil
	case args == "help":
		return &KeymapCommandResult{Text: strings.TrimSpace(RenderKeymapCommandHelp()), Config: config.Clone()}, nil
	}

	fields := strings.Fields(args)
	if len(fields) == 0 {
		return &KeymapCommandResult{Text: strings.TrimSpace(RenderKeymapCatalogWithConfig(KeymapActionFilter{}, config)), Config: config.Clone()}, nil
	}
	switch fields[0] {
	case "show":
		context, action, err := parseKeymapTargetFields(fields[1:])
		if err != nil {
			return nil, err
		}
		return &KeymapCommandResult{Text: strings.TrimSpace(RenderKeymapAction(context, action, config)), Config: config.Clone()}, nil
	case "set", "bind":
		if len(fields) < 3 {
			return nil, fmt.Errorf("usage: /keymap set <context.action> <key> [key...]")
		}
		context, action, err := parseKeymapTarget(fields[1])
		if err != nil {
			return nil, err
		}
		bindings, err := ParseKeybindingList(strings.Join(fields[2:], " "))
		if err != nil {
			return nil, err
		}
		edit := KeymapEdit{Operation: KeymapEditSet, Context: context, Action: action, Bindings: bindings}
		return applyKeymapEditCommand(edit, config, apply)
	case "unbind":
		context, action, err := parseKeymapTargetFields(fields[1:])
		if err != nil {
			return nil, err
		}
		edit := KeymapEdit{Operation: KeymapEditUnbind, Context: context, Action: action}
		return applyKeymapEditCommand(edit, config, apply)
	case "unset", "reset":
		context, action, err := parseKeymapTargetFields(fields[1:])
		if err != nil {
			return nil, err
		}
		edit := KeymapEdit{Operation: KeymapEditUnset, Context: context, Action: action}
		return applyKeymapEditCommand(edit, config, apply)
	default:
		return nil, fmt.Errorf("unknown /keymap command `%s`. Try `/keymap help`", fields[0])
	}
}

func RenderKeymapCommandHelp() string {
	return strings.Join([]string{
		"Codex TUI keymap commands:",
		"  /keymap                         open the shortcut picker",
		"  /keymap list                    show active key bindings",
		"  /keymap show CONTEXT.ACTION     show one action",
		"  /keymap set CONTEXT.ACTION KEY  set custom binding(s)",
		"  /keymap unbind CONTEXT.ACTION   explicitly unbind an action",
		"  /keymap unset CONTEXT.ACTION    remove custom binding and use defaults",
		"Examples:",
		"  /keymap set global.open_external_editor ctrl-e",
		"  /keymap set composer.submit ctrl-s alt-enter",
		"  /keymap unbind global.open_external_editor",
	}, "\n") + "\n"
}

func RenderKeymapAction(context string, action string, config *KeymapConfig) string {
	descriptor, ok := FindKeymapAction(context, action)
	if !ok {
		return ""
	}
	bindings, source, custom := ResolvedKeymapBindings(config, context, action)
	summary := "unbound"
	if len(bindings) > 0 {
		summary = strings.Join(KeymapDisplayBindings(config, bindings), ", ")
	}
	customLabel := "default"
	if custom {
		customLabel = source
	}
	return fmt.Sprintf("%s.%s\n  %s | %s | %s\n  %s\n", context, action, descriptor.Label, summary, customLabel, descriptor.Description)
}

func ParseKeybindingList(raw string) ([]string, error) {
	parts := groupLeaderSpecParts(splitKeybindingList(raw))
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		normalized, err := NormalizeKeybindingSpec(part)
		if err != nil {
			return nil, err
		}
		if seen[normalized] {
			return nil, fmt.Errorf("duplicate keybinding `%s`", normalized)
		}
		seen[normalized] = true
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one keybinding is required")
	}
	return out, nil
}

func (e KeymapEdit) KeyPath() string {
	return "tui.keymap." + e.Context + "." + e.Action
}

func (e KeymapEdit) ConfigValue() any {
	if e.Operation == KeymapEditUnset {
		return nil
	}
	if len(e.Bindings) == 1 {
		return e.Bindings[0]
	}
	out := make([]string, len(e.Bindings))
	copy(out, e.Bindings)
	return out
}

func (e *KeymapEdit) Validate() error {
	if e == nil {
		return fmt.Errorf("keymap edit is nil")
	}
	context, action, err := normalizeKeymapTarget(e.Context, e.Action)
	if err != nil {
		return err
	}
	switch e.Operation {
	case KeymapEditSet:
		if len(e.Bindings) == 0 {
			return fmt.Errorf("set requires at least one keybinding")
		}
	case KeymapEditUnbind, KeymapEditUnset:
	default:
		return fmt.Errorf("unknown keymap edit operation `%s`", e.Operation)
	}
	e.Context = context
	e.Action = action
	return nil
}

func keymapTableFromValues(values map[string]any) (map[string]any, bool, error) {
	if values == nil {
		return nil, false, nil
	}
	tuiValue, ok := values["tui"]
	if !ok {
		return nil, false, nil
	}
	tuiTable, ok := tuiValue.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("tui must be a table")
	}
	keymapValue, ok := tuiTable["keymap"]
	if !ok {
		return nil, false, nil
	}
	keymapTable, ok := keymapValue.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("tui.keymap must be a table")
	}
	return keymapTable, true, nil
}

func parseKeybindingsConfigValue(value any) ([]string, error) {
	switch typed := value.(type) {
	case string:
		normalized, err := NormalizeKeybindingSpec(typed)
		if err != nil {
			return nil, err
		}
		return []string{normalized}, nil
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			normalized, err := NormalizeKeybindingSpec(item)
			if err != nil {
				return nil, err
			}
			out = append(out, normalized)
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("keybinding arrays must contain only strings")
			}
			normalized, err := NormalizeKeybindingSpec(value)
			if err != nil {
				return nil, err
			}
			out = append(out, normalized)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("keybinding must be a string or array of strings")
	}
}

func applyKeymapEditCommand(edit KeymapEdit, config *KeymapConfig, apply KeymapEditApplier) (*KeymapCommandResult, error) {
	if err := edit.Validate(); err != nil {
		return nil, err
	}
	if apply != nil {
		next, message, err := apply(edit)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(message) == "" {
			message = keymapEditMessage(edit)
		}
		return &KeymapCommandResult{
			Text:    strings.TrimSpace(message + "\n\n" + RenderKeymapAction(edit.Context, edit.Action, next)),
			Config:  next.Clone(),
			Mutated: true,
		}, nil
	}

	next := config.Clone()
	if edit.Operation == KeymapEditUnset {
		if err := next.Unset(edit.Context, edit.Action); err != nil {
			return nil, err
		}
	} else {
		if err := next.Set(edit.Context, edit.Action, edit.Bindings); err != nil {
			return nil, err
		}
	}
	return &KeymapCommandResult{
		Text:    strings.TrimSpace(keymapEditMessage(edit) + "\n\n" + RenderKeymapAction(edit.Context, edit.Action, next)),
		Config:  next,
		Mutated: true,
	}, nil
}

func keymapEditMessage(edit KeymapEdit) string {
	switch edit.Operation {
	case KeymapEditUnbind:
		return "Unbound " + edit.Context + "." + edit.Action + "."
	case KeymapEditUnset:
		return "Reset " + edit.Context + "." + edit.Action + " to defaults."
	default:
		return "Updated " + edit.Context + "." + edit.Action + " to " + strings.Join(edit.Bindings, ", ") + "."
	}
}

func normalizeKeyName(key string, original string) (string, error) {
	switch key {
	case "escape":
		key = "esc"
	case "return":
		key = "enter"
	case "spacebar":
		key = "space"
	case "pgup", "pageup":
		key = "page-up"
	case "pgdn", "pagedown":
		key = "page-down"
	case "del":
		key = "delete"
	}
	// A single printable character is its own binding spec, including non-ASCII
	// ones (Rust #65176). Control characters stay rejected, and `-` keeps its
	// named `minus` spelling because it separates modifiers from the key.
	if runes := []rune(key); len(runes) == 1 {
		if ch := runes[0]; unicode.IsPrint(ch) && ch != '-' {
			return key, nil
		}
	}
	switch key {
	case "enter", "tab", "backspace", "esc", "delete", "up", "down", "left", "right", "home", "end", "page-up", "page-down", "space", "minus", "insert":
		return key, nil
	}
	if number, ok := strings.CutPrefix(key, "f"); ok {
		parsed, err := strconv.Atoi(number)
		if err == nil && parsed >= 1 && parsed <= MaxFunctionKey {
			return key, nil
		}
	}
	return "", fmt.Errorf("unknown key `%s` in keybinding `%s`", key, original)
}

// groupLeaderSpecParts keeps a `leader <key>` pair together when the CLI form
// (`/keymap set chat.interrupt_turn leader c`) is used. `leader` is not a key
// name, so the pair is unambiguous (Rust #52273, config/src/tui_keymap.rs:589-609).
func groupLeaderSpecParts(parts []string) []string {
	out := make([]string, 0, len(parts))
	for i := 0; i < len(parts); i++ {
		if strings.EqualFold(parts[i], "leader") && i+1 < len(parts) {
			out = append(out, parts[i]+" "+parts[i+1])
			i++
			continue
		}
		out = append(out, parts[i])
	}
	return out
}

func splitKeybindingList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field != "" {
			out = append(out, field)
		}
	}
	return out
}

func parseKeymapTargetFields(fields []string) (string, string, error) {
	if len(fields) == 1 {
		return parseKeymapTarget(fields[0])
	}
	if len(fields) == 2 {
		return normalizeKeymapTarget(fields[0], fields[1])
	}
	return "", "", fmt.Errorf("usage: /keymap show <context.action>")
}

func parseKeymapTarget(value string) (string, string, error) {
	context, action, ok := strings.Cut(strings.TrimSpace(value), ".")
	if !ok {
		return "", "", fmt.Errorf("keymap target must be CONTEXT.ACTION")
	}
	return normalizeKeymapTarget(context, action)
}

func normalizeKeymapTarget(context string, action string) (string, string, error) {
	context = strings.TrimSpace(context)
	action = strings.TrimSpace(action)
	if context == "" || action == "" {
		return "", "", fmt.Errorf("keymap target must include context and action")
	}
	if targetContext, targetAction, ok := keymapschema.ResolveAlias(context, action); ok {
		return targetContext, targetAction, nil
	}
	if _, ok := knownKeymapConfigActions(context)[action]; !ok {
		if _, contextOK := knownKeymapConfigContexts()[context]; !contextOK {
			return "", "", fmt.Errorf("unknown keymap context `%s`", context)
		}
		return "", "", fmt.Errorf("unknown keymap action `%s` in context `%s`", action, context)
	}
	return context, action, nil
}

func knownKeymapConfigContexts() map[string]struct{} {
	out := map[string]struct{}{}
	for _, action := range keymapActionCatalog {
		out[action.Context] = struct{}{}
	}
	return out
}

func knownKeymapConfigActions(context string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, action := range KeymapConfigActions(KeymapActionFilter{FastModeEnabled: true}) {
		if action.Context == context {
			out[action.Action] = struct{}{}
		}
	}
	if context == "global" {
		for _, action := range []string{"submit", "queue", "toggle_shortcuts"} {
			out[action] = struct{}{}
		}
	}
	return out
}

func sortedKeymapContexts() []string {
	contexts := make([]string, 0, len(knownKeymapConfigContexts()))
	for context := range knownKeymapConfigContexts() {
		contexts = append(contexts, context)
	}
	sort.Strings(contexts)
	return contexts
}

// viewNavigationOverlapContexts are the keymap contexts whose active bindings
// can conflict with global Back/Forward. Rust's KeymapActionId::overlaps gives
// view navigation the root Command Center and conversation input surfaces:
// global/chat/voice/composer and every editor/Vim context, plus list and agents.
// Pager and approval overlays do not overlap view navigation.
var viewNavigationOverlapContexts = []string{
	"global", "chat", "voice", "composer",
	"editor", "vim_normal", "vim_operator", "vim_search", "vim_text_object",
	"list", "agents",
}

// configuredOverlapBindingStrokes returns normalized single-stroke bindings
// explicitly configured in the given context or in another context that
// overlaps view navigation. Multi-stroke chords are handled separately as
// prefixes.
func (c *KeymapConfig) configuredOverlapBindingStrokes(context string) map[string]bool {
	used := map[string]bool{}
	if c == nil || c.bindings == nil {
		return used
	}
	for _, candidate := range viewNavigationOverlapContexts {
		for _, bindings := range c.bindings[candidate] {
			for _, binding := range bindings {
				normalized, err := NormalizeKeybindingSpec(binding)
				if err != nil {
					continue
				}
				if candidate == context && strings.Contains(normalized, " ") {
					continue
				}
				used[normalized] = true
			}
		}
	}
	return used
}

// configuredChordPrefixes returns the first strokes of explicitly configured
// two-stroke chords in overlapping contexts. A new single-key default must not
// steal the first stroke from an existing chord.
func (c *KeymapConfig) configuredChordPrefixes(context string) map[string]bool {
	prefixes := map[string]bool{}
	if c == nil || c.bindings == nil {
		return prefixes
	}
	for _, candidate := range viewNavigationOverlapContexts {
		for _, bindings := range c.bindings[candidate] {
			for _, binding := range bindings {
				normalized, err := NormalizeKeybindingSpec(binding)
				if err != nil {
					continue
				}
				strokes := strings.Fields(normalized)
				if len(strokes) == 2 && strokes[0] != "leader" {
					prefixes[strokes[0]] = true
				}
			}
		}
	}
	return prefixes
}

// strokeUsesPrintableKey reports whether one resolved stroke is literal text
// input. On Windows, Ctrl+Alt characters are AltGr input and therefore
// reserved for the composer.
func strokeUsesPrintableKey(stroke string) bool {
	if strings.Contains(stroke, " ") {
		return false
	}
	return chatScrollStrokeUsesPrintableKey(stroke)
}

// viewNavigationTranscriptJump reports whether a stroke is a direct transcript
// jump target in Rust's JumpTarget::from_key: Ctrl+Home/End and the four
// Alt+Shift bracket/angle variants (Shift is optional for < and > after Rust
// removes SHIFT for those symbols).
func viewNavigationTranscriptJump(stroke string) bool {
	parts := strings.Split(strings.ToLower(stroke), "-")
	if len(parts) < 2 {
		return false
	}
	key := parts[len(parts)-1]
	mods := map[string]bool{}
	for _, modifier := range parts[:len(parts)-1] {
		mods[modifier] = true
	}
	ctrl, alt, shift := mods["ctrl"] || mods["control"], mods["alt"] || mods["option"], mods["shift"]
	if ctrl && !alt && (key == "home" || key == "end") {
		return true
	}
	if !alt {
		return false
	}
	switch key {
	case "<", ">":
		return true
	case ",", ".":
		return shift
	default:
		return false
	}
}

// validateViewNavigationBindings implements Rust #70413's validation additions
// for global Back/Forward. Navigation binds the main conversation and the root
// Command Center, so it reserves direct transcript jumps and fixed bindings,
// rejects printable/AltGr input and Unix Ctrl+Z, and conflicts with the main
// input surface, editor/Vim contexts, list, and agents.
func (c *KeymapConfig) validateViewNavigationBindings() error {
	for _, action := range []string{"back", "forward"} {
		bindings, _, _ := ResolvedKeymapBindings(c, "global", action)
		for _, binding := range bindings {
			for _, concrete := range c.concreteKeymapBindings(binding) {
				for _, stroke := range strings.Fields(concrete) {
					if stroke == "ctrl-space" {
						return fmt.Errorf("tui.keymap.global.%s: %s is reserved for transcript selection", action, KeybindingDisplayLabel("ctrl-space"))
					}
					if strokeUsesPrintableKey(stroke) {
						return fmt.Errorf("tui.keymap.global.%s: printable keys are reserved for text input", action)
					}
					if runtime.GOOS != "windows" && stroke == "ctrl-z" {
						return fmt.Errorf("tui.keymap.global.%s: ctrl-z is reserved for suspend", action)
					}
					if reserved, ok := chatScrollReservedBinding(stroke); ok {
						return fmt.Errorf("tui.keymap.global.%s uses a key reserved by `%s`", action, reserved)
					}
					if viewNavigationTranscriptJump(stroke) {
						return fmt.Errorf("tui.keymap.global.%s: %s is reserved for transcript jumps", action, KeybindingDisplayLabel(stroke))
					}
				}
			}
		}
	}
	for _, action := range []string{"back", "forward"} {
		bindings, _, _ := ResolvedKeymapBindings(c, "global", action)
		for _, binding := range bindings {
			for _, concrete := range c.concreteKeymapBindings(binding) {
				for _, otherContext := range viewNavigationOverlapContexts {
					for _, otherAction := range orderedKeymapActions(otherContext) {
						if otherContext == "global" && (otherAction == "back" || otherAction == "forward") {
							continue
						}
						otherBindings, _, _ := ResolvedKeymapBindings(c, otherContext, otherAction)
						for _, otherBinding := range otherBindings {
							for _, concreteOther := range c.concreteKeymapBindings(otherBinding) {
								if concrete == concreteOther {
									return fmt.Errorf("tui.keymap.%s: keybinding `%s` is assigned to both global.%s and %s.%s", otherContext, concrete, action, otherContext, otherAction)
								}
							}
						}
					}
				}
			}
		}
	}
	return nil
}
