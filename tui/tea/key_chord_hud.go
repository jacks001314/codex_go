package tea

import (
	"sort"
	"strings"

	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

// rustKeyChordHUD mirrors Rust #60637's shared floating guide: after a short
// delay a pending chord reveals the actions that complete it, plus the Esc
// cancellation hint. It replaces the older footer notice and is shared by the
// conversation, transcript overlay, and picker surfaces.
const (
	keyChordHUDCancel = "Esc cancel"
	keyChordHUDMore   = "… more shortcuts"
)

type keyChordHUDCompletion struct {
	Completion string
	Label      string
}

type keyChordHUDGroup struct {
	Title   string
	Entries []keyChordHUDCompletion
}

// keyChordCompletions lists the configured actions whose binding starts with
// prefix. Custom bindings own the pending state, so only those are offered.
func (m *Model) keyChordCompletions(prefix string) []keyChordHUDCompletion {
	prefix = strings.TrimSpace(prefix)
	if m == nil || prefix == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []keyChordHUDCompletion
	for _, descriptor := range m.keymapActionDescriptors() {
		bindings, _, custom := codextui.ResolvedKeymapBindings(m.keymapConfig, descriptor.Context, descriptor.Action)
		if !custom {
			continue
		}
		for _, binding := range bindings {
			strokes := strings.Fields(binding)
			if len(strokes) != 2 || strokes[0] != prefix {
				continue
			}
			key := descriptor.Action + "\x00" + strokes[1]
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, keyChordHUDCompletion{
				Completion: codextui.KeybindingDisplayLabel(strokes[1]),
				Label:      descriptor.Label,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Completion == out[j].Completion {
			return out[i].Label < out[j].Label
		}
		return out[i].Completion < out[j].Completion
	})
	return out
}

func (m *Model) keymapActionDescriptors() []codextui.KeymapAction {
	fastMode := false
	if m != nil {
		fastMode = m.featureSettings["fast_mode"]
	}
	return codextui.KeymapActions(codextui.KeymapActionFilter{FastModeEnabled: fastMode})
}

// leaderChordHUDGroups mirrors workspace_hud.rs: leader completions are grouped
// into Panes, Move, and This pane, and unavailable pane actions are omitted.
// workspaceHUDOrigin names the pane the leader guide is anchored to, matching
// Rust workspace_hud.rs: Command Center, Sidebar, or Conversation.
func (m *Model) workspaceHUDOrigin() string {
	if m != nil && m.agentsOverviewCenterOwnsInput() {
		return "Command Center"
	}
	if m.workspaceSidebarFocused() {
		return "Sidebar"
	}
	return "Conversation"
}

func (m *Model) workspaceSidebarFocused() bool {
	if m == nil {
		return false
	}
	if m.sidebarChooserVisible() && m.sidebarChooserFocused {
		return true
	}
	return m.activeSide != nil && m.activeSide.ShowingSide
}

func (m *Model) leaderChordHUDGroups() []keyChordHUDGroup {
	if m == nil || len(m.leaderChordActions) == 0 {
		return nil
	}
	center := m.agentsOverviewCenterOwnsInput()
	centerOpen := m.agentsOverviewWorkspaceOpen()
	side := m.workspaceSidebarFocused() && !center
	canSize := m.sidePaneSplitAvailable()
	canResize := m.sideBarResizableSplitAvailable()
	hasSideTab := m.activeSide != nil && strings.TrimSpace(m.activeSide.ParentThreadID) != ""
	items := make([][]keyChordHUDCompletion, 3)
	for completion, action := range m.leaderChordActions {
		group, label, ok := leaderHUDEntry(action, side, center, centerOpen, canSize, canResize, hasSideTab, m.sideZoomed)
		if !ok {
			continue
		}
		items[group] = append(items[group], keyChordHUDCompletion{
			Completion: codextui.KeybindingDisplayLabel(completion),
			Label:      label,
		})
	}
	titles := []string{"Panes", "Move", "This pane"}
	groups := make([]keyChordHUDGroup, 0, len(titles))
	for index, title := range titles {
		if len(items[index]) == 0 {
			continue
		}
		sort.SliceStable(items[index], func(i, j int) bool {
			if items[index][i].Completion == items[index][j].Completion {
				return items[index][i].Label < items[index][j].Label
			}
			return items[index][i].Completion < items[index][j].Completion
		})
		groups = append(groups, keyChordHUDGroup{Title: title, Entries: items[index]})
	}
	return groups
}

// leaderHUDEntry maps a workspace leader action to its guide group and label.
// The action strings keep their keymap context prefix ("global.", "chat.").
func leaderHUDEntry(action string, side bool, center bool, centerOpen bool, canSize bool, canResize bool, hasSideTab bool, zoomed bool) (int, string, bool) {
	action = strings.TrimPrefix(action, "global.")
	action = strings.TrimPrefix(action, "chat.")
	switch action {
	case "open_agents", "focus_command_center":
		return 0, "Command Center", true
	case "focus_main_composer":
		return 0, "Main composer", true
	case "focus_sidebar_tabs":
		return 0, "Open in sidebar", true
	case "focus_sidebar_content":
		if side {
			return 0, "Hide sidebar", true
		}
		return 0, "Sidebar content", true
	case "resize_panes":
		if canSize {
			return 2, "Resize panes", true
		}
	case "minimize_pane_width":
		if canSize {
			return 2, "Minimum width", true
		}
	case "maximize_pane_width":
		if canSize {
			return 2, "Maximum width", true
		}
	case "equalize_pane_widths":
		if canSize {
			return 2, "Equal widths", true
		}
	case "move_divider_left":
		if canResize {
			return 2, "Divider left", true
		}
	case "move_divider_right":
		if canResize {
			return 2, "Divider right", true
		}
	case "toggle_pane_zoom":
		if zoomed {
			return 2, "Restore layout", true
		}
		return 2, "Zoom pane", true
	case "close_sidebar_tab":
		if hasSideTab {
			return 2, "Close tab", true
		}
	case "sidebar_up":
		return 1, "Previous tab", true
	case "sidebar_down":
		return 1, "Next tab", true
	case "hide_pane":
		if side {
			return 2, "Hide pane", true
		}
	case "mark_markdown":
		return 2, "Mark Markdown block", true
	case "focus_pane_left":
		// Rust workspace_hud.rs keeps Pane left available from the conversation
		// while the Command Center is docked beside it.
		if side || (!center && !side && centerOpen) {
			return 1, "Pane left", true
		}
	case "focus_pane_right":
		if center || !side {
			return 1, "Pane right", true
		}
	case "open_presets":
		return 2, "Presets ›", true
	case "find_transcript":
		return 2, "Find text", true
	case "select_transcript":
		return 2, "Select transcript", true
	case "focus_conversation_composer":
		return 2, "Composer", true
	default:
		return 2, strings.ReplaceAll(action, "_", " "), true
	}
	return 0, "", false
}

// pendingChordGuide reports the chord whose guide should be painted after the
// reveal delay and whether it came from an explicit two-stroke binding.
func (m *Model) pendingChordGuide() (string, bool, bool) {
	if m == nil {
		return "", false, false
	}
	if prefix := strings.TrimSpace(m.pendingKeyChordPrefix); prefix != "" && !m.pendingKeyChordStarted.IsZero() {
		return prefix, true, true
	}
	if m.leaderChordPending && !m.leaderChordStartedAt.IsZero() {
		return strings.TrimSpace(m.leaderChordPrefix), false, true
	}
	return "", false, false
}

// renderKeyChordHUD returns the floating guide, or nothing while the prefix is
// absent or still inside the reveal delay.
func (m *Model) renderKeyChordHUD() string {
	return m.renderKeyChordHUDWidth(firstPositive(m.width, 80), m.height)
}

// renderKeyChordHUDWidth lays the guide out inside a panel of the given width,
// so the overlay can paint it without clipping its entries.
func (m *Model) renderKeyChordHUDWidth(width int, height int) string {
	prefix, custom, ok := m.pendingChordGuide()
	if !ok {
		return ""
	}
	started := m.pendingKeyChordStarted
	if !custom {
		started = m.leaderChordStartedAt
	}
	if m.currentTime().Sub(started) < keyChordRevealDelay {
		return ""
	}
	if width <= 0 {
		width = 80
	}
	inner := max(width-2, 1)
	title := codextui.KeybindingDisplayLabel(prefix)
	lines := []string{}
	if custom {
		entries := m.keyChordCompletions(prefix)
		lines = append(lines, title, "")
		if len(entries) == 0 {
			lines = append(lines, "No matching shortcuts.")
		} else {
			rows := make([]string, 0, len(entries))
			for _, entry := range entries {
				rows = append(rows, entry.Completion+" · "+entry.Label)
			}
			columns := 1
			if len(rows) > 5 && inner >= 66 {
				columns = 2
			}
			lines = append(lines, layoutQuickDialEntries(rows, inner, columns)...)
		}
		lines = append(lines, "", keyChordHUDCancel)
	} else {
		lines = append(lines, title+" · "+m.workspaceHUDOrigin())
		groups := m.leaderChordHUDGroups()
		if len(groups) == 0 {
			lines = append(lines, "", "No matching shortcuts.")
		}
		for _, group := range groups {
			lines = append(lines, "", group.Title)
			keyWidth := 0
			for _, entry := range group.Entries {
				keyWidth = max(keyWidth, codextui.DisplayWidth(entry.Completion))
			}
			for _, entry := range group.Entries {
				padding := strings.Repeat(" ", max(keyWidth-codextui.DisplayWidth(entry.Completion)+1, 1))
				lines = append(lines, entry.Completion+padding+entry.Label)
			}
		}
		lines = append(lines, "", keyChordHUDCancel)
	}
	lines = clipKeyChordHUD(lines, height, inner)
	for index, line := range lines {
		lines[index] = "  " + fitTerminalLine(line, inner)
	}
	return strings.Join(lines, "\n")
}

// clipKeyChordHUD adapts the guide to short viewports. Below seven rows Rust
// merges the cancel hint into the title and clips the body to the available
// space; taller terminals keep at least the title and the hint visible.
func clipKeyChordHUD(lines []string, height int, inner int) []string {
	if height <= 0 || len(lines) <= height {
		return lines
	}
	if height < 7 {
		title := lines[0]
		body := lines[1:]
		if codextui.DisplayWidth(title)+3+len(keyChordHUDCancel) <= inner {
			title = title + " · " + keyChordHUDCancel
		}
		budget := max(height-1, 0)
		if len(body) > budget {
			body = body[:budget]
		}
		if len(body) > 0 && len(lines)-1 > budget {
			body[len(body)-1] = keyChordHUDMore
		}
		return append([]string{title}, body...)
	}
	out := append([]string(nil), lines[:height]...)
	// Rust reserves the bottom row for the caller commands, so the Esc hint
	// stays visible while the body is clipped above it.
	if height >= 2 {
		out[height-1] = lines[len(lines)-1]
		out[height-2] = keyChordHUDMore
	} else {
		out[height-1] = keyChordHUDMore
	}
	return out
}

// composeWithKeyChordHUD paints the pending guide over a full-screen surface.
// Rust renders it as a floating panel, so the base frame keeps every row.
func (m *Model) composeWithKeyChordHUD(view string) string {
	return m.overlayKeyChordHUD(view)
}

// workspaceHUDLines picks the panel Rust's workspace_hud paints: an open
// presets menu owns the overlay, otherwise the pending chord guide does.
func (m *Model) workspaceHUDLines(width int, height int) string {
	if hud := m.renderQuickDialHUDWidth(width); hud != "" {
		return hud
	}
	return m.renderKeyChordHUDWidth(width, height)
}

// overlayKeyChordHUD mirrors Rust ShortcutHud::render_overlay: the panel is
// anchored to the bottom-right, one row above the frame's last row and two
// columns from its right edge, and is half the frame wide (at least 32
// columns). Painting the guide over the frame keeps the composer in place
// instead of moving it down.
func (m *Model) overlayKeyChordHUD(view string) string {
	if m == nil || view == "" {
		return view
	}
	if m.sidePaneRendering {
		return view
	}
	m.shortcutHUDArea = shortcutHUDRect{}
	lines := strings.Split(view, "\n")
	// Rust reserves one bottom row and two right columns for the panel.
	avail := len(lines) - 1
	if avail < 1 {
		return view
	}
	viewWidth := 0
	for _, line := range lines {
		viewWidth = max(viewWidth, codextui.DisplayWidth(line))
	}
	if viewWidth < 8 {
		return view
	}
	panelWidth := (viewWidth + 1) / 2
	panelWidth = min(max(panelWidth, 32), viewWidth-2)
	if panelWidth < 8 {
		return view
	}
	hud := m.workspaceHUDLines(panelWidth, avail)
	if hud == "" {
		return view
	}
	hudLines := strings.Split(hud, "\n")
	if len(hudLines) > avail {
		hudLines = clipKeyChordHUD(hudLines, avail, max(panelWidth-2, 1))
	}
	start := len(lines) - 1 - len(hudLines)
	keep := viewWidth - 2 - panelWidth
	m.shortcutHUDArea = shortcutHUDRect{x: keep, y: start, width: panelWidth, height: len(hudLines)}
	for index, hudLine := range hudLines {
		row := start + index
		if row < 0 || row >= len(lines) {
			continue
		}
		left := codextui.TruncateToWidth(lines[row], keep)
		if padding := keep - codextui.DisplayWidth(left); padding > 0 {
			left += strings.Repeat(" ", padding)
		}
		right := codextui.TruncateToWidth(hudLine, panelWidth)
		if padding := panelWidth - codextui.DisplayWidth(right); padding > 0 {
			right += strings.Repeat(" ", padding)
		}
		lines[row] = left + right + "  "
	}
	return strings.Join(lines, "\n")
}

type shortcutHUDRect struct {
	x      int
	y      int
	width  int
	height int
}

func (m *Model) shortcutHUDContains(msg mousemsg.MouseMsg) bool {
	if m == nil || m.shortcutHUDArea.width <= 0 || m.shortcutHUDArea.height <= 0 {
		return false
	}
	area := m.shortcutHUDArea
	return msg.X >= area.x && msg.X < area.x+area.width && msg.Y >= area.y && msg.Y < area.y+area.height
}

func isMouseWheel(button mousemsg.MouseButton) bool {
	return button == mousemsg.MouseButtonWheelUp || button == mousemsg.MouseButtonWheelDown ||
		button == mousemsg.MouseButtonWheelLeft || button == mousemsg.MouseButtonWheelRight
}

func (m *Model) shouldDismissShortcutForMouse(msg mousemsg.MouseMsg) bool {
	if msg.Action == mousemsg.MouseActionMotion {
		return false
	}
	return !isMouseWheel(msg.Button) || !m.leaderChordPending
}
