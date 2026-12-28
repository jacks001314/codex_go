package keymapschema

import "strings"

// ContextActions is the set of keymap contexts and actions the TUI accepts.
// It mirrors the strongly typed Rust keymap structs (`config/src/tui_keymap.rs`).
// Unknown keys are ignored during deserialization and reported by the shared
// strict-config policy (Rust #54766), so both the TUI parser and the strict
// validator read this one table.
var ContextActions = map[string]map[string]struct{}{
	"global": {
		"open_transcript":          {},
		"find_transcript":          {},
		"select_transcript":        {},
		"focus_activity":           {},
		"open_agents":              {},
		"open_warnings":            {},
		"open_external_editor":     {},
		"copy":                     {},
		"clear_terminal":           {},
		"toggle_vim_mode":          {},
		"toggle_fast_mode":         {},
		"toggle_raw_output":        {},
		"toggle_side_conversation": {},
		"close_sidebar_tab":        {},
		"sidebar_up":               {},
		"sidebar_down":             {},
		"focus_main_composer":      {},
		"focus_sidebar_content":    {},
		"focus_sidebar_tabs":       {},
		"focus_pane_left":          {},
		"focus_pane_right":         {},
		"hide_pane":                {},
		"hide_all_sidebars":        {},
		"toggle_pane_zoom":         {},
		"back":                     {},
		"forward":                  {},
		"minimize_pane_width":      {},
		"maximize_pane_width":      {},
		"equalize_pane_widths":     {},
		"resize_panes":             {},
		"move_divider_left":        {},
		"move_divider_right":       {},
		"leader":                   {},
		"submit":                   {},
		"queue":                    {},
		"toggle_shortcuts":         {},
	},
	"chat": {
		"interrupt_turn":            {},
		"toggle_voice":              {},
		"toggle_voice_mute":         {},
		"decrease_reasoning_effort": {},
		"increase_reasoning_effort": {},
		"previous_permission_mode":  {},
		"next_permission_mode":      {},
		"edit_queued_message":       {},
		"prompt_stack_back":         {},
		"skip_question":             {},
		"open_presets":              {},
		"scroll_up":                 {},
		"scroll_down":               {},
	},
	"composer": {
		"submit":                  {},
		"queue":                   {},
		"toggle_shortcuts":        {},
		"history_search_previous": {},
		"history_search_next":     {},
		"undo":                    {},
		"redo":                    {},
	},
	"editor": {
		"insert_newline":       {},
		"move_left":            {},
		"move_right":           {},
		"move_up":              {},
		"move_down":            {},
		"move_word_left":       {},
		"move_word_right":      {},
		"move_line_start":      {},
		"move_line_end":        {},
		"delete_backward":      {},
		"delete_forward":       {},
		"delete_backward_word": {},
		"delete_forward_word":  {},
		"kill_line_start":      {},
		"kill_whole_line":      {},
		"kill_line_end":        {},
		"yank":                 {},
	},
	"vim_normal": {
		"enter_insert":          {},
		"append_after_cursor":   {},
		"append_line_end":       {},
		"insert_line_start":     {},
		"open_line_below":       {},
		"open_line_above":       {},
		"enter_replace_mode":    {},
		"move_left":             {},
		"move_right":            {},
		"move_up":               {},
		"move_down":             {},
		"move_word_forward":     {},
		"move_word_backward":    {},
		"move_word_end":         {},
		"move_line_start":       {},
		"move_line_end":         {},
		"find_forward":          {},
		"find_backward":         {},
		"till_forward":          {},
		"till_backward":         {},
		"jump_top":              {},
		"jump_bottom":           {},
		"delete_char":           {},
		"replace_char":          {},
		"toggle_case":           {},
		"repeat_last_change":    {},
		"substitute_char":       {},
		"delete_to_line_end":    {},
		"change_to_line_end":    {},
		"yank_line":             {},
		"paste_after":           {},
		"paste_before":          {},
		"delete_char_backward":  {},
		"substitute_line":       {},
		"start_delete_operator": {},
		"start_yank_operator":   {},
		"start_change_operator": {},
		"undo":                  {},
		"redo":                  {},
		"cancel_operator":       {},
	},
	"vim_search": {
		"forward":  {},
		"backward": {},
		"next":     {},
		"previous": {},
	},
	"vim_operator": {
		"delete_line":               {},
		"yank_line":                 {},
		"motion_left":               {},
		"motion_right":              {},
		"motion_up":                 {},
		"motion_down":               {},
		"motion_word_forward":       {},
		"motion_word_backward":      {},
		"motion_word_end":           {},
		"motion_line_start":         {},
		"motion_line_end":           {},
		"motion_jump_top":           {},
		"motion_jump_bottom":        {},
		"motion_find_forward":       {},
		"motion_find_backward":      {},
		"motion_till_forward":       {},
		"motion_till_backward":      {},
		"select_inner_text_object":  {},
		"select_around_text_object": {},
		"cancel":                    {},
	},
	"vim_text_object": {
		"word":         {},
		"big_word":     {},
		"parentheses":  {},
		"brackets":     {},
		"braces":       {},
		"double_quote": {},
		"single_quote": {},
		"backtick":     {},
		"cancel":       {},
	},
	"pager": {
		"scroll_up":        {},
		"scroll_down":      {},
		"page_up":          {},
		"page_down":        {},
		"half_page_up":     {},
		"half_page_down":   {},
		"jump_top":         {},
		"jump_bottom":      {},
		"close":            {},
		"close_transcript": {},
		"find":             {},
		"mark_markdown":    {},
	},
	"list": {
		"move_up":     {},
		"move_down":   {},
		"move_left":   {},
		"move_right":  {},
		"page_up":     {},
		"page_down":   {},
		"jump_top":    {},
		"jump_bottom": {},
		"accept":      {},
		"cancel":      {},
	},
	"agents": {
		"next_group":      {},
		"previous_group":  {},
		"resume":          {},
		"search":          {},
		"new_task":        {},
		"new_worktree":    {},
		"fork":            {},
		"rename":          {},
		"stop":            {},
		"hide":            {},
		"archive":         {},
		"delete":          {},
		"toggle_pin":      {},
		"toggle_grouping": {},
	},
	"approval": {
		"open_fullscreen":     {},
		"open_thread":         {},
		"approve":             {},
		"approve_for_session": {},
		"approve_for_prefix":  {},
		"deny":                {},
		"decline":             {},
		"cancel":              {},
	},
}

// ActionAliases maps a superseded Go keymap action name to the catalog entry
// that now carries upstream's name. The Vim actions use upstream spellings
// (`enter_replace_mode`, `find_forward`, and a separate `vim_search` context),
// so a config written against an older Go build keeps binding the same
// behavior. The TUI loader applies the alias, and the shared strict-config
// policy accepts the legacy spelling instead of reporting it as an unknown
// field (Rust #54766).
var ActionAliases = map[string]string{
	// Go's original spellings for the Vim actions above stay valid so a
	// config written for an older Go build keeps binding the same behavior.
	"vim_normal.replace_mode":       "vim_normal.enter_replace_mode",
	"vim_normal.find_char_forward":  "vim_normal.find_forward",
	"vim_normal.find_char_backward": "vim_normal.find_backward",
	"vim_normal.till_char_forward":  "vim_normal.till_forward",
	"vim_normal.till_char_backward": "vim_normal.till_backward",
	"vim_normal.search_forward":     "vim_search.forward",
	"vim_normal.search_backward":    "vim_search.backward",
	"vim_normal.search_next":        "vim_search.next",
	"vim_normal.search_prev":        "vim_search.previous",
}

// KnownContext reports whether the keymap context is part of the schema.
func KnownContext(context string) bool {
	if _, ok := ContextActions[context]; ok {
		return true
	}
	for key := range ActionAliases {
		if aliasContext, _, _ := strings.Cut(key, "."); aliasContext == context {
			return true
		}
	}
	return false
}

// KnownAction reports whether the action belongs to the context, either
// directly or through an upstream action alias.
func KnownAction(context, action string) bool {
	if actions, ok := ContextActions[context]; ok {
		if _, ok := actions[action]; ok {
			return true
		}
	}
	_, ok := ActionAliases[context+"."+action]
	return ok
}

// ResolveAlias maps an upstream action name to the Go catalog target.
func ResolveAlias(context, action string) (string, string, bool) {
	target, ok := ActionAliases[context+"."+action]
	if !ok {
		return context, action, false
	}
	goContext, goAction, _ := strings.Cut(target, ".")
	return goContext, goAction, true
}
