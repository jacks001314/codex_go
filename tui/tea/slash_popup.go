package tea

import (
	"sort"
	"strings"

	bubbletea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"codex_go/features"
	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	"codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
)

const slashPopupMaxRows = 8

type slashCommandPopupItem struct {
	Name        string
	Description string
	// Unavailable marks a known command that cannot run here (Rust #50756 for a
	// side conversation, #63258 while disconnected). Unavailable rows render
	// disabled, are never selected, completed or dispatched, and explain why.
	Unavailable bool
	// DisabledReason is appended to the description of an unavailable row.
	DisabledReason string
	// HiddenInMenu keeps a disabled row out of the unfiltered `/` menu, which is
	// how a side conversation hides its unavailable commands. Offline rows stay
	// visible so the connection requirement is discoverable.
	HiddenInMenu bool
}

type slashCommandPopup struct {
	Active    bool
	Query     string
	Items     []slashCommandPopupItem
	Selected  int
	ScrollTop int
	// Argument marks a popup that completes an argument of ArgumentCommand
	// instead of a command name (Rust #62343).
	Argument bool
	// ArgumentNamed marks flag and value completion from the command's named
	// settings rather than its first positional argument (Rust #63036).
	ArgumentNamed   bool
	ArgumentCommand string
	// ArgumentStart and ArgumentEnd bound the completed token in the composer.
	ArgumentStart int
	ArgumentEnd   int
}

func (m *Model) refreshSlashPopup() {
	if m == nil {
		return
	}
	// Rust #61710: an unavailable thread keeps command completion available so
	// partial input can select an eligible recovery command. The popup stays
	// closed while a Vim search query owns the composer (Rust sync_command_popup
	// checks vim_query()).
	if m.vimSearchMode {
		m.slashPopup = slashCommandPopup{}
		return
	}
	// Rust #63054: shell mode keeps its input literal, so completion popups
	// stay closed until the leading `!` is removed.
	if m.isBangShellCommand() {
		m.slashPopup = slashCommandPopup{}
		return
	}
	composerText := m.composerText()
	// Rust #62343: an argument the command's own table can complete takes the
	// popup, so `/mcp lo` lists `login` instead of closing the menu.
	if m.refreshSlashArgumentPopup() {
		return
	}
	query, ok := slashPopupQuery(composerText)
	if !ok {
		m.slashPopup = slashCommandPopup{}
		return
	}
	// Rust #63258: offline completion must not erase the rest of a draft, so the
	// popup only treats the input as a command name when nothing follows it.
	if m.appServerDisconnected && strings.TrimRight(composerText, " \t\r\n") != firstLineOfText(composerText) {
		m.slashPopup = slashCommandPopup{}
		return
	}
	sameQuery := m.slashPopup.Active && m.slashPopup.Query == query
	previous := m.selectedSlashPopupName()
	scrollTop := 0
	if sameQuery {
		scrollTop = m.slashPopup.ScrollTop
	}
	items := filterSlashPopupItems(m.slashPopupCatalog(), query)
	if query != "" && len(items) == 0 {
		m.slashPopup = slashCommandPopup{}
		return
	}
	// Rust #65034: a ranked shutdown command must be named in full or chosen
	// with explicit navigation, so a stale highlight cannot end the session.
	if slashPopupShutdownCommandRequiresSelection(items, query) {
		m.slashPopup = slashCommandPopup{
			Active:    true,
			Query:     query,
			Items:     items,
			Selected:  -1,
			ScrollTop: scrollTop,
		}
		return
	}
	// Rust #50756: default to the first selectable (non-disabled) row.
	selected := firstSelectableSlashPopupIndex(items)
	if sameQuery {
		// Rust #63419: a redraw with the same filter keeps the exact selection,
		// including an empty one. A connection change can reorder or hide rows,
		// and retargeting a pending Enter to the first row would submit a
		// different command than the user highlighted.
		selected = -1
		for i, item := range items {
			if item.Name == previous {
				selected = i
				break
			}
		}
	}
	m.slashPopup = slashCommandPopup{
		Active:    true,
		Query:     query,
		Items:     items,
		Selected:  selected,
		ScrollTop: scrollTop,
	}
}

func (m *Model) selectedSlashPopupName() string {
	if m == nil || !m.slashPopup.Active {
		return ""
	}
	if m.slashPopup.Selected < 0 || m.slashPopup.Selected >= len(m.slashPopup.Items) {
		return ""
	}
	return m.slashPopup.Items[m.slashPopup.Selected].Name
}

// slashPopupRows returns the number of rows the slash popup currently renders.
func (m *Model) slashPopupRows() int {
	if m == nil || !m.slashPopup.Active {
		return 0
	}
	if len(m.slashPopup.Items) == 0 {
		return 1 // "no matches"
	}
	return len(m.slashPopupRenderedLines())
}

func (m *Model) slashPopupMeasuredRows() int {
	if m == nil || !m.slashPopup.Active || len(m.slashPopup.Items) == 0 {
		return 0
	}
	return bottompane.MeasureGenericRowsHeight(
		m.slashPopupDisplayRows(),
		m.slashPopupScrollState(),
		slashPopupMaxRows,
		firstPositive(m.width, defaultWidth),
		slashPopupColumnWidth,
	)
}

func slashPopupQuery(text string) (string, bool) {
	if !strings.HasPrefix(text, "/") {
		return "", false
	}
	firstLine := text
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = firstLine[:idx]
	}
	query := strings.TrimPrefix(firstLine, "/")
	if strings.ContainsAny(query, " \t\r") {
		return "", false
	}
	return query, true
}

func filterSlashPopupItems(items []slashCommandPopupItem, query string) []slashCommandPopupItem {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		out := make([]slashCommandPopupItem, 0, len(items))
		for _, item := range items {
			// Rust #50756: a side conversation keeps its unavailable commands
			// out of the unfiltered `/` menu; they surface only once searched.
			// Rust #63258 shows offline rows there, sorted after the usable ones.
			if item.HiddenInMenu {
				continue
			}
			if popupAliasCommandTea(item.Name) {
				continue
			}
			out = append(out, item)
		}
		// Ranking available rows first keeps the offline menu's disabled
		// entries after everything that still works (Rust #63258).
		sort.SliceStable(out, func(i, j int) bool {
			return !out[i].Unavailable && out[j].Unavailable
		})
		return out
	}
	exact := []slashCommandPopupItem{}
	prefix := []slashCommandPopupItem{}
	for _, item := range items {
		match, ok := bottompane.MatchCommandName(item.Name, query)
		if !ok {
			continue
		}
		switch match {
		case bottompane.CommandMatchExact:
			exact = append(exact, item)
		case bottompane.CommandMatchPrefix:
			prefix = append(prefix, item)
		}
	}
	out := append(exact, prefix...)
	// Rust #50756: rank available matches before unavailable (disabled) ones.
	sort.SliceStable(out, func(i, j int) bool {
		return !out[i].Unavailable && out[j].Unavailable
	})
	return out
}

// firstSelectableSlashPopupIndex returns the index of the first row the user can
// actually select, or -1 when every row is disabled (Rust #50756).
func firstSelectableSlashPopupIndex(items []slashCommandPopupItem) int {
	for i, item := range items {
		if !item.Unavailable {
			return i
		}
	}
	return -1
}

func (m *Model) slashPopupCatalog() []slashCommandPopupItem {
	if m == nil {
		return nil
	}
	sideConversationActive := m.inSideConversation()
	daybreakDescription, daybreakVisible := m.daybreakCommandDescription()
	flags := bottompane.BuiltinCommandFlags{
		CollaborationModesEnabled:   features.Enabled(m.featureSettings, "collaboration_modes"),
		ConnectorsEnabled:           features.Enabled(m.featureSettings, "apps") && m.hasChatGPTAccount,
		PluginsCommandEnabled:       features.Enabled(m.featureSettings, "plugins"),
		TokenActivityCommandEnabled: m.hasChatGPTAccount,
		// Rust #51253 slash_dispatch: the tier commands are advertised when the
		// policy-filtered list is non-empty, so Fast and Ultra Fast are offered
		// independently.
		ServiceTierCommandsEnabled: len(m.serviceTierCommands) > 0,
		GoalCommandEnabled:         features.Enabled(m.featureSettings, "goals"),
		PetsCommandEnabled:         m.petsEnabled(),
		// Rust only advertises /setup-default-sandbox while the legacy
		// restricted-token sandbox is active and elevation is available
		// (chatwidget/slash_dispatch.rs builtin_command_flags).
		AllowElevateSandbox: m.windowsSandboxSetup != nil &&
			m.windowsSandboxLevel == chatwidget.WindowsSandboxLevelUnelevated &&
			chatwidget.WindowsSandboxModeAllowed(m.permissionRequirements, chatwidget.WindowsSandboxModeElevated),
		// Rust #50756: build the unfiltered catalog so side-unavailable commands
		// can be carried as disabled rows instead of being dropped, and mark
		// them here.
		SideConversationActive: false,
	}
	if daybreakVisible {
		flags.DaybreakCommandDescription = &daybreakDescription
	}
	if description := m.modelCommandDescription(); description != "" {
		flags.ModelCommandDescription = &description
	}
	commands := bottompane.CommandsForPopup(flags, m.serviceTierCommands)
	items := make([]slashCommandPopupItem, 0, len(commands))
	for _, command := range commands {
		item := slashPopupItemFromCommand(command)
		if sideConversationActive && !command.AvailableInSideConversation() {
			item.Unavailable = true
			item.DisabledReason = slashPopupDisabledReasonSideConversation
			item.HiddenInMenu = true
		}
		if m.appServerDisconnected && !command.AvailableWhenDisconnected() {
			item.Unavailable = true
			item.DisabledReason = slashPopupDisabledReasonDisconnected
			item.HiddenInMenu = false
		}
		items = append(items, item)
	}
	rankSlashPopupItemsByUsage(items, m.commandUsage.frequencies())
	return items
}

// modelCommandDescription mirrors Rust #67878: the /model row shows the
// selected model's display name so the current choice is visible without
// opening the picker. An empty selection keeps the default description, and a
// model change while the menu is open is picked up by the next catalog build.
func (m *Model) modelCommandDescription() string {
	if m == nil || m.State == nil {
		return ""
	}
	// A staged Cloud choice wins until its turn is admitted, matching Rust's
	// selected_model_and_effort (service_tiers.rs sync_model_commands).
	selected, _, _ := m.selectedModelAndEffortForStatus()
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return ""
	}
	return m.modelDisplayName(selected) + " · choose model and reasoning effort"
}

// slashCommandUsageAliases maps the hidden alias rows in the menu to the
// command whose dispatches they share (Rust #65034 ALIAS_COMMANDS).
var slashCommandUsageAliases = [][2]string{{"quit", "exit"}, {"btw", "side"}}

// rankSlashPopupItemsByUsage orders rows by recent dispatches within the
// existing order, so ties keep the menu's stable order.
func rankSlashPopupItemsByUsage(items []slashCommandPopupItem, frequencies map[string]int) {
	if len(items) == 0 || len(frequencies) == 0 {
		return
	}
	counts := make(map[string]int, len(frequencies)+len(slashCommandUsageAliases)*2)
	for name, count := range frequencies {
		counts[name] = count
	}
	for _, alias := range slashCommandUsageAliases {
		count := counts[alias[0]] + counts[alias[1]]
		if count == 0 {
			continue
		}
		counts[alias[0]] = count
		counts[alias[1]] = count
	}
	sort.SliceStable(items, func(i, j int) bool {
		return counts[items[i].Name] > counts[items[j].Name]
	})
}

// slashPopupShutdownCommandRequiresSelection reports whether the leading row is
// a shutdown command that the draft does not name exactly.
func slashPopupShutdownCommandRequiresSelection(items []slashCommandPopupItem, query string) bool {
	if len(items) == 0 {
		return false
	}
	name := strings.TrimSpace(items[0].Name)
	switch strings.ToLower(name) {
	case "exit", "quit", "logout":
		return !strings.EqualFold(strings.TrimSpace(query), name)
	default:
		return false
	}
}

func (m *Model) fastServiceTierCommand() *bottompane.ServiceTierCommand {
	if m == nil {
		return nil
	}
	for _, tier := range m.serviceTierCommands {
		if strings.EqualFold(strings.TrimSpace(tier.Name), "fast") {
			copy := tier
			return &copy
		}
	}
	return nil
}

func slashPopupItemFromCommand(command bottompane.SlashCommandItem) slashCommandPopupItem {
	description := command.Description
	if command.Kind == bottompane.SlashCommandItemServiceTier && command.ServiceTier != nil {
		description = command.ServiceTier.Description
	}
	return slashCommandPopupItem{
		Name:        command.CommandText(),
		Description: description,
	}
}

func slashPopupHiddenCommand(name string) bool {
	return name == "apps" || strings.HasPrefix(name, "debug")
}

func popupAliasCommandTea(name string) bool {
	switch strings.TrimSpace(name) {
	case "quit", "btw":
		return true
	default:
		return false
	}
}

func (m *Model) updateSlashPopupKey(msg keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	if m == nil || !m.slashPopup.Active {
		return nil, false
	}
	if m.threadUnavailable || m.appServerDisconnected {
		return m.updateRestrictedSlashPopupKey(msg)
	}
	switch msg.Type {
	case keymsg.KeyUp, keymsg.KeyCtrlP:
		m.moveSlashPopupSelection(-1)
		return nil, true
	case keymsg.KeyDown, keymsg.KeyCtrlN:
		m.moveSlashPopupSelection(1)
		return nil, true
	case keymsg.KeyEsc:
		// Rust #63036: Esc dismisses the popup for this exact draft, so it
		// stays closed until the completed token or the text changes.
		if m.slashPopup.Argument {
			if target, ok := m.slashArgumentTargetFor(); ok {
				m.slashArgumentDismissed = slashArgumentIdentity(target, m.composerText())
			}
		}
		m.slashPopup = slashCommandPopup{}
		return nil, true
	case keymsg.KeyTab:
		return m.completeSelectedSlashCommand(), true
	case keymsg.KeyEnter:
		// Rust #62343: Enter submits an argument draft exactly as typed.
		if m.slashPopup.Argument {
			m.slashPopup = slashCommandPopup{}
			return nil, false
		}
		if cmd, ok := m.dispatchSelectedSlashCommand(); ok {
			return cmd, true
		}
		// Rust #65034 blocks_submit_fallback: a ranked shutdown command without
		// an explicit selection must not submit the raw draft (and end the
		// session). A list whose rows are merely unavailable still submits, so
		// the dispatch layer can explain why the command cannot run there.
		if len(m.slashPopup.Items) > 0 &&
			slashPopupShutdownCommandRequiresSelection(m.slashPopup.Items, m.slashPopup.Query) {
			return nil, true
		}
	}
	return nil, false
}

// updateRestrictedSlashPopupKey mirrors Rust #61710's restricted composer:
// navigation, Tab completion, and submission stay available, but a command that
// cannot run in the current restricted mode is neither completed nor dispatched,
// and the draft stays intact. Rust #63258 uses the same path while disconnected.
func (m *Model) updateRestrictedSlashPopupKey(msg keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	switch msg.Type {
	case keymsg.KeyUp, keymsg.KeyCtrlP:
		m.moveSlashPopupSelection(-1)
		return nil, true
	case keymsg.KeyDown, keymsg.KeyCtrlN:
		m.moveSlashPopupSelection(1)
		return nil, true
	case keymsg.KeyEsc:
		m.slashPopup = slashCommandPopup{}
		// Rust #61710 preserves Vim escape behavior even though the popup
		// consumes the key.
		if m.shouldHandleVimInsertEscape() {
			m.applyVimInsertEscape()
		}
		return nil, true
	case keymsg.KeyTab:
		if !m.restrictedPopupCommandAllowed() {
			return nil, true
		}
		return m.completeSelectedSlashCommand(), true
	case keymsg.KeyEnter:
		// Rust #61710 only accepts the highlighted row through the configured
		// submit binding or Tab; a remapped submit key leaves Enter inert.
		if !m.keyMatches("composer", "submit", keySpecFromKeyMsg(msg)) {
			return nil, true
		}
		if !m.restrictedPopupCommandAllowed() {
			return nil, true
		}
		return m.dispatchSelectedSlashCommand()
	}
	return nil, false
}

// restrictedPopupCommandAllowed reports whether the highlighted popup row may
// complete or dispatch in restricted input.
func (m *Model) restrictedPopupCommandAllowed() bool {
	if m == nil || !m.slashPopup.Active {
		return false
	}
	item, ok := m.currentSlashPopupItem()
	if !ok {
		return false
	}
	name := strings.TrimSpace(item.Name)
	if name == "" {
		return false
	}
	if m.appServerDisconnected {
		return disconnectedSlashCommand("/" + name)
	}
	return strings.EqualFold(name, "config") || unavailableThreadCommand("/"+name)
}

// restoreSlashPopupSelection keeps the highlighted command across a catalog
// change and clears the selection when it disappears, so a pending Enter cannot
// retarget another row (Rust #63419 restore_selection).
func (m *Model) restoreSlashPopupSelection(name string) {
	if m == nil || !m.slashPopup.Active {
		return
	}
	m.slashPopup.Selected = -1
	if name == "" {
		return
	}
	for index, item := range m.slashPopup.Items {
		if item.Name != name {
			continue
		}
		m.slashPopup.Selected = index
		m.slashPopup.ScrollTop = popupVisibleRange(len(m.slashPopup.Items), index, m.slashPopup.ScrollTop, slashPopupMaxRows).start
		return
	}
}

func (m *Model) moveSlashPopupSelection(delta int) {
	if m == nil || delta == 0 || len(m.slashPopup.Items) == 0 {
		return
	}
	items := m.slashPopup.Items
	index := m.slashPopup.Selected
	// Rust #50756: keyboard navigation walks past disabled rows.
	for range len(items) {
		if index < 0 {
			// Rust #63419: an empty selection resumes at the edge the gesture
			// moves from (Down selects the first row, Up the last).
			if delta > 0 {
				index = 0
			} else {
				index = len(items) - 1
			}
		} else {
			index += delta
			if index < 0 {
				index = len(items) - 1
			}
			if index >= len(items) {
				index = 0
			}
		}
		if !items[index].Unavailable {
			m.slashPopup.Selected = index
			m.slashPopup.ScrollTop = popupVisibleRange(len(items), index, m.slashPopup.ScrollTop, slashPopupMaxRows).start
			return
		}
	}
	m.slashPopup.Selected = -1
}

func (m *Model) completeSelectedSlashCommand() bubbletea.Cmd {
	if m == nil || !m.slashPopup.Active {
		return nil
	}
	item, ok := m.currentSlashPopupItem()
	if !ok {
		return nil
	}
	if m.slashPopup.Argument {
		return m.completeSlashArgument()
	}
	firstLine := m.composerText()
	if index := strings.IndexByte(firstLine, '\n'); index >= 0 {
		firstLine = firstLine[:index]
	}
	selected := "/" + item.Name
	// Rust #50756: an exact match has nothing to complete. While a turn runs,
	// Tab queues the typed command instead of rewriting the composer; an idle
	// composer keeps the text as-is.
	if strings.HasPrefix(strings.TrimLeft(firstLine, " \t"), selected) {
		m.slashPopup = slashCommandPopup{}
		// Rust #63419: a restricted composer completes without queuing, so Tab
		// cannot smuggle the draft into the next turn while offline.
		if m.isUserTurnPendingOrRunning() && !m.threadUnavailable && !m.appServerDisconnected {
			return m.queueComposer(true)
		}
		return nil
	}
	m.setComposerPrompt(selected + " ")
	m.slashPopup = slashCommandPopup{}
	return nil
}

func (m *Model) dispatchSelectedSlashCommand() (bubbletea.Cmd, bool) {
	if m == nil || !m.slashPopup.Active {
		return nil, false
	}
	item, ok := m.currentSlashPopupItem()
	if !ok {
		return nil, false
	}
	invocation, parsed := codextui.ParseCommand("/" + item.Name)
	// Rust #58767: the composer keeps the draft for commands that validate the
	// thread state first, so a busy rejection leaves /fork's text and
	// attachments intact.
	if parsed && m.slashCommandBlockedBeforeDraftConsumption(invocation) {
		m.slashPopup = slashCommandPopup{}
		m.showSlashCommandBusyError(invocation.Name)
		return nil, true
	}
	if m.isUserTurnPendingOrRunning() {
		commandText := strings.TrimSpace(m.composerText())
		fullInvocation := invocation
		if full, ok := codextui.ParseCommand(commandText); ok {
			fullInvocation = full
		}
		if fullInvocation.Command.QueuesDuringTask() {
			// Rust #70205: a highlighted running-turn command queues an exact copy
			// of the composer draft, keeping images for the next draft.
			if commandText == "" {
				commandText = "/" + item.Name
			}
			return m.planQueueComposer(fullInvocation, commandText), true
		}
	}
	m.resetComposer()
	// Rust #41921: slash-command dispatch returns the composer to Vim Insert.
	m.enterVimInsertAfterSubmission()
	m.slashPopup = slashCommandPopup{}
	// Rust #50472: a catalog service-tier row dispatches as a tier selection
	// rather than a builtin command.
	if tier, ok := m.serviceTierCommandForInput("/" + item.Name); ok {
		return m.applyServiceTierCommand(*tier), true
	}
	if !parsed {
		return nil, true
	}
	return m.applyCommand(invocation), true
}

func (m *Model) currentSlashPopupItem() (slashCommandPopupItem, bool) {
	if m == nil || m.slashPopup.Selected < 0 || m.slashPopup.Selected >= len(m.slashPopup.Items) {
		return slashCommandPopupItem{}, false
	}
	item := m.slashPopup.Items[m.slashPopup.Selected]
	// Rust #50756: a disabled row is never selectable for completion or dispatch.
	if item.Unavailable {
		return slashCommandPopupItem{}, false
	}
	return item, true
}

func (m *Model) renderSlashPopup() string {
	if m == nil || !m.slashPopup.Active {
		return ""
	}
	if len(m.slashPopup.Items) == 0 {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render("  no matches")
	}
	lines := m.slashPopupRenderedLines()
	return lipgloss.JoinVertical(lipgloss.Left, lines...)
}

func (m *Model) slashPopupRenderedLines() []string {
	if m == nil || !m.slashPopup.Active || len(m.slashPopup.Items) == 0 {
		return nil
	}
	width := firstPositive(m.width, defaultWidth)
	lines := bottompane.RenderGenericRows(
		m.slashPopupDisplayRows(),
		m.slashPopupScrollState(),
		slashPopupMaxRows,
		"no matches",
		width,
		slashPopupColumnWidth,
	)
	if budget := m.slashPopupVisualRowBudget(); len(lines) > budget {
		lines = lines[:budget]
	}
	return lines
}

// slashPopupVisualRowBudget returns the actual popup paint area left above the
// composer stack. Rust's row renderer clips at that area; letting an over-tall
// string reach the terminal instead scrolls away the selected first rows.
func (m *Model) slashPopupVisualRowBudget() int {
	if m == nil || m.height <= 0 {
		return slashPopupMaxRows
	}
	reserved := 1 // ChatWidget's inset above the entire bottom pane.
	if bottom := m.renderBottomPane(); bottom != "" {
		reserved += sectionHeight(bottom)
	}
	if working := m.renderWorkingIndicator(); working != "" {
		reserved += sectionHeight(working)
	}
	if hook := m.renderHookStatus(m.currentTime()); hook != "" && !m.statusRowVisible() {
		reserved += sectionHeight(hook)
	}
	reserved += m.composerSectionRowsExceptVoice()
	reserved += m.voiceStripRows(m.width)
	reserved += m.statusLineSectionRows()
	reserved += m.trailingBottomRowsExceptVoice()
	budget := max(m.height-reserved, 1)
	if m.ownedScreen {
		// Rust's owned popup rectangle reuses the bottom-pane inset row as its
		// first paint row and allocates one more row before the composer; the
		// terminal-transcript layout keeps both rows separate.
		budget += 2
	}
	return budget
}

var slashPopupColumnWidth = bottompane.NewColumnWidthConfig(bottompane.ColumnWidthAutoAllRows, nil).WithFullWidthSelection()

func (m *Model) slashPopupScrollState() bottompane.ScrollState {
	return bottompane.ScrollState{
		SelectedIdx:  m.slashPopup.Selected,
		ScrollTop:    m.slashPopup.ScrollTop,
		HasSelection: m.slashPopup.Selected >= 0,
	}
}

func (m *Model) slashPopupDisplayRows() []bottompane.GenericDisplayRow {
	rows := make([]bottompane.GenericDisplayRow, 0, len(m.slashPopup.Items))
	for index, item := range m.slashPopup.Items {
		row := bottompane.GenericDisplayRow{
			Name:        "/" + item.Name,
			NamePrefix:  codextui.SelectionPrefix(index == m.slashPopup.Selected && !item.Unavailable),
			Description: item.Description,
			IsDisabled:  item.Unavailable,
		}
		if item.Unavailable {
			row.DisabledReason = firstNonEmpty(item.DisabledReason, slashPopupDisabledReasonSideConversation)
		}
		rows = append(rows, row)
	}
	return rows
}

type slashPopupRange struct {
	start int
	end   int
}

// popupVisibleRange mirrors Rust's ScrollState + render_rows window arithmetic
// (bottom_pane/scroll_state.rs and selection_popup_common.rs:572-586): the
// viewport keeps its scroll_top until the selection leaves the window, so
// scrolling back from the end of a long list does not drag the window along.
func popupVisibleRange(length int, selected int, scrollTop int, maxRows int) slashPopupRange {
	if length == 0 || maxRows <= 0 {
		return slashPopupRange{}
	}
	visible := min(maxRows, length)
	start := scrollTop
	if limit := length - visible; start > limit {
		start = limit
	}
	if start < 0 {
		start = 0
	}
	if selected >= 0 {
		switch {
		case selected < start:
			start = selected
		case selected > start+visible-1:
			start = selected + 1 - visible
		}
	}
	return slashPopupRange{start: start, end: start + visible}
}

// Row reasons Rust shows for a command that is known but cannot run here.
const (
	slashPopupDisabledReasonSideConversation = "not available in a side conversation"
	slashPopupDisabledReasonDisconnected     = "requires a server connection"
)

// slashPopupNameWidth mirrors Rust's compute_desc_col with
// ColumnWidthMode::AutoAllRows (selection_popup_common.rs:150-170): the column
// is sized from every row of the filtered list, so scrolling never shifts it,
// and the description column is clamped to min(content_width-1, 70% of
// content_width).
func slashPopupNameWidth(items []slashCommandPopupItem, contentWidth int) int {
	width := 0
	for _, item := range items {
		if n := codextui.DisplayWidth(slashPopupDisplayName(item)); n > width {
			width = n
		}
	}
	if contentWidth <= 0 {
		return width
	}
	maxDescCol := contentWidth - 1
	if auto := contentWidth * 70 / 100; auto > 1 && auto < maxDescCol {
		maxDescCol = auto
	}
	// The row prefix (2 columns) and the 2-column gap sit between the name and
	// the description column.
	if limit := maxDescCol - 4; width > limit {
		width = limit
	}
	if width < 0 {
		return 0
	}
	return width
}

// slashPopupDisplayName renders the name column, marking disabled rows the way
// Rust #50756 does.
func slashPopupDisplayName(item slashCommandPopupItem) string {
	name := "/" + item.Name
	if item.Unavailable {
		name += " (disabled)"
	}
	return name
}

// slashPopupDisplayDescription appends the disabled reason Rust #50756 shows.
func slashPopupDisplayDescription(item slashCommandPopupItem) string {
	if !item.Unavailable {
		return item.Description
	}
	reason := item.DisabledReason
	if reason == "" {
		reason = slashPopupDisabledReasonSideConversation
	}
	if item.Description == "" {
		return "(disabled: " + reason + ")"
	}
	return item.Description + " (disabled: " + reason + ")"
}

func slashPopupRenderLine(item slashCommandPopupItem, selected bool, nameWidth int, width int) string {
	prefix := codextui.SelectionPrefix(selected)
	// Rust's selection popups place descriptions two columns past the widest
	// name (`compute_desc_col` adds 2).
	availableDescription := width - codextui.DisplayWidth(prefix) - nameWidth - 2
	if availableDescription < 0 {
		availableDescription = 0
	}
	name := codextui.TruncateWithEllipsis(slashPopupDisplayName(item), nameWidth)
	description := codextui.TruncateWithEllipsis(slashPopupDisplayDescription(item), availableDescription)
	rawName := padRightDisplay(name, nameWidth)
	if item.Unavailable {
		// Rust #50756 dims the disabled row and never draws the selection marker.
		dim := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
		return prefix + dim.Render(rawName+"  "+description)
	}
	if selected {
		return codextui.RenderSelectedRow(prefix + rawName + "  " + description)
	}
	nameStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("15"))
	descriptionStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	return prefix + nameStyle.Render(rawName) + "  " + descriptionStyle.Render(description)
}

func padRightDisplay(value string, width int) string {
	if width <= 0 {
		return ""
	}
	padding := width - codextui.DisplayWidth(value)
	if padding <= 0 {
		return value
	}
	return value + strings.Repeat(" ", padding)
}
